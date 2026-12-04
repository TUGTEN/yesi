package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/guestruntime"
)

// Supervisor owns exactly one guest for one operator-authorized app disk. All
// lifecycle calls are serialized; a second supervisor for the same state
// directory or the same disk cannot start.
type Supervisor struct {
	cfg         Config
	meta        imageMeta
	environment []string

	mu     sync.Mutex
	lock   *os.File
	state  state
	disk   *os.File
	vm     vmControl
	closed bool

	newVM func(disk *os.File) vmControl
	logf  func(format string, args ...any)
}

// New validates the operator policy and takes the exclusive supervisor and
// state locks. It does not boot the guest.
func New(cfg Config) (*Supervisor, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if err := ensurePrivateDir(cfg.StateDir); err != nil {
		return nil, err
	}
	artifact, err := os.Lstat(cfg.ArtifactDir)
	if err != nil || !artifact.IsDir() || artifact.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("artifact directory must be a private directory")
	}
	if resolved, err := filepath.EvalSymlinks(cfg.ArtifactDir); err != nil || resolved != filepath.Clean(cfg.ArtifactDir) {
		return nil, fmt.Errorf("artifact directory must not contain symlinks")
	}
	parent, err := os.Lstat(filepath.Dir(cfg.Socket))
	if err != nil || !parent.IsDir() {
		return nil, fmt.Errorf("runtime socket directory is unavailable")
	}
	meta, err := loadImage(cfg.Image, cfg.Limits)
	if err != nil {
		return nil, err
	}
	if meta.System != cfg.TargetSystem {
		return nil, fmt.Errorf("runtime image architecture does not match the operator target")
	}
	environment, err := loadEnvironment(cfg.AppEnvironmentFile)
	if err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(cfg.StateDir, lockFile), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("runtime is already supervised for this state directory")
	}
	st, err := loadState(cfg.StateDir)
	if err != nil {
		lock.Close()
		return nil, err
	}
	if st.VolumeID != "" && st.VolumeID != cfg.VolumeID {
		lock.Close()
		return nil, fmt.Errorf("runtime state belongs to a different volume identity")
	}
	if st.VM == "running" {
		// The packaged unit runs QEMU in its own cgroup, so a supervisor restart
		// reaps the VM. Anything still marked running is an unplanned stop and
		// must not be reported as a live writer.
		st.VM, st.Clean = "stopped", false
	}
	if err := saveState(cfg.StateDir, st); err != nil {
		lock.Close()
		return nil, err
	}
	for _, dir := range []string{filepath.Join(cfg.StateDir, handoff), filepath.Join(cfg.StateDir, tmpDir)} {
		if err := ensurePrivateDir(dir); err != nil {
			lock.Close()
			return nil, err
		}
	}
	for _, name := range []string{guestruntime.GuestJobFile, guestruntime.GuestForwardFile, "export"} {
		if err := os.Remove(filepath.Join(cfg.StateDir, handoff, name)); err != nil && !os.IsNotExist(err) {
			lock.Close()
			return nil, err
		}
	}
	s := &Supervisor{cfg: cfg, meta: meta, environment: environment, lock: lock, state: st}
	s.newVM = func(disk *os.File) vmControl {
		return newQEMU(cfg, meta, disk, s.handoffDir(), s.agentSocket(), s.tmpDir())
	}
	return s, nil
}

func (s *Supervisor) SetLogger(logf func(format string, args ...any)) { s.logf = logf }

func (s *Supervisor) log(format string, args ...any) {
	if s.logf != nil {
		s.logf(format, args...)
	}
}

func (s *Supervisor) handoffDir() string  { return filepath.Join(s.cfg.StateDir, handoff) }
func (s *Supervisor) agentSocket() string { return filepath.Join(s.cfg.StateDir, agentSock) }
func (s *Supervisor) tmpDir() string      { return filepath.Join(s.cfg.StateDir, tmpDir) }

// Serve exposes the private unix socket until ctx is cancelled, then stops the
// guest writer and reaps QEMU. The socket and guest are not tied to the yesid
// controller's lifetime.
func (s *Supervisor) Serve(ctx context.Context) error {
	if info, err := os.Lstat(s.cfg.Socket); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("runtime socket path is occupied")
		}
		if err := os.Remove(s.cfg.Socket); err != nil {
			return err
		}
	}
	listener, err := net.Listen("unix", s.cfg.Socket)
	if err != nil {
		return err
	}
	if err := os.Chmod(s.cfg.Socket, 0600); err != nil {
		listener.Close()
		return err
	}
	server := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			_ = s.Close()
			return err
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdown)
	err = s.Close()
	_ = os.Remove(s.cfg.Socket)
	return err
}

// Close performs a clean guest stop, sync and unmount when possible, then reaps
// QEMU. An unconfirmed stop is recorded as unclean; the next boot still has to
// match the exact prior receipt.
func (s *Supervisor) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var errs []error
	if s.vm != nil {
		clean := false
		if s.vm.Running() {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			if _, err := s.vm.Exec(ctx, "stop", 64<<10); err != nil {
				errs = append(errs, fmt.Errorf("guest stop was not confirmed: %w", err))
			} else {
				clean = true
			}
			cancel()
		}
		reapCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := s.vm.Reap(reapCtx); err != nil {
			errs = append(errs, fmt.Errorf("guest reap failed: %w", err))
			clean = false
		}
		cancel()
		s.vm = nil
		_ = s.closeDisk()
		s.state.VM, s.state.Clean = "stopped", clean
		if err := saveState(s.cfg.StateDir, s.state); err != nil {
			errs = append(errs, err)
		}
	}
	if s.lock != nil {
		_ = syscall.Flock(int(s.lock.Fd()), syscall.LOCK_UN)
		if err := s.lock.Close(); err != nil {
			errs = append(errs, err)
		}
		s.lock = nil
	}
	return errors.Join(errs...)
}

// refusal is an expected, fail-closed condition reported as HTTP 409.
type refusal struct{ message string }

func (r *refusal) Error() string { return r.message }

func refuse(message string) error { return &refusal{message} }

func asRefusal(err error) (*refusal, bool) {
	var r *refusal
	ok := errors.As(err, &r)
	return r, ok
}

func (s *Supervisor) boot(ctx context.Context) error {
	if s.closed {
		return refuse("runtime is shutting down")
	}
	if s.vm != nil && s.vm.Running() {
		return refuse("guest is already running")
	}
	if s.state.VM == "running" {
		return refuse("previous guest lifetime has no recorded stop")
	}
	if !s.state.Clean {
		return refuse("previous guest stop was not clean")
	}
	expected := s.state.Receipt
	disk, identity, err := s.openDisk()
	if err != nil {
		return err
	}
	vm := s.newVM(disk)
	startCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.Limits.BootTimeoutSeconds)*time.Second)
	defer cancel()
	// The boot record covers QEMU start to the QGA handshake on this process's
	// monotonic clock, and is written once per attempt, including failures.
	bootStarted := time.Now()
	startErr := vm.Start(startCtx)
	s.logBoot(time.Since(bootStarted), startErr != nil)
	if startErr != nil {
		// Keep the QEMU diagnostic in the operator journal before discarding the
		// guest; the control socket still returns a generic refusal.
		s.log("runtime guest start failed: %q", startErr.Error())
		if reapErr := s.discard(vm, disk); reapErr != nil {
			return refuse("guest did not start and could not be reaped")
		}
		return refuse("guest did not start")
	}
	report, err := s.inspectVM(ctx, vm)
	if err != nil {
		if reapErr := s.discard(vm, disk); reapErr != nil {
			return refuse("guest did not report a usable identity and could not be reaped")
		}
		return refuse("guest did not report a usable identity")
	}
	if report.VolumeID != s.cfg.VolumeID || !guestruntime.ValidBootID(report.BootID) ||
		report.Receipt != expected || report.Ready || report.PID != 0 ||
		(s.state.BootID != "" && report.BootID == s.state.BootID) {
		if reapErr := s.discard(vm, disk); reapErr != nil {
			return refuse("guest boot conflicts with the recorded stopped state and the guest could not be reaped")
		}
		return refuse("guest boot, volume or receipt conflicts with the recorded stopped state")
	}
	next := state{
		Version: 1, VM: "running", BootID: report.BootID, VolumeID: s.cfg.VolumeID,
		Receipt: report.Receipt, Clean: true,
		DiskDevice: identity.Device, DiskInode: identity.Inode, DiskSize: identity.Size,
	}
	if err := saveState(s.cfg.StateDir, next); err != nil {
		if reapErr := s.discard(vm, disk); reapErr != nil {
			return refuse("could not record the guest boot and the guest could not be reaped")
		}
		return refuse("could not record the guest boot")
	}
	s.vm, s.disk, s.state = vm, disk, next
	return nil
}

type diskIdentity struct {
	Device uint64
	Inode  uint64
	Size   int64
}

// openDisk binds the operator path to one dev/inode and size, rejects symlink
// components, takes the exclusive cross-supervisor lock, and compares the
// result with the identity recorded at the first verified boot.
func (s *Supervisor) openDisk() (*os.File, diskIdentity, error) {
	var identity diskIdentity
	if resolved, err := filepath.EvalSymlinks(s.cfg.Disk); err != nil || resolved != filepath.Clean(s.cfg.Disk) {
		return nil, identity, refuse("authorized app disk path must not contain symlinks")
	}
	disk, err := os.OpenFile(s.cfg.Disk, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, identity, refuse("authorized app disk is unavailable")
	}
	info, err := disk.Stat()
	device, inode, ok := diskIdentityOf(info)
	if err != nil || !ok || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 ||
		info.Size() <= 0 || info.Size() > s.cfg.Limits.MaxDiskBytes {
		disk.Close()
		return nil, identity, refuse("authorized app disk failed its identity or size check")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Geteuid() {
		disk.Close()
		return nil, identity, refuse("authorized app disk is not owned by the runtime user")
	}
	pathInfo, err := os.Lstat(s.cfg.Disk)
	if err != nil || !os.SameFile(pathInfo, info) {
		disk.Close()
		return nil, identity, refuse("authorized app disk path does not match the opened file")
	}
	if s.state.DiskInode != 0 && (s.state.DiskDevice != device || s.state.DiskInode != inode) {
		disk.Close()
		return nil, identity, refuse("authorized app disk was replaced since the verified boot")
	}
	if s.state.DiskSize != 0 && s.state.DiskSize != info.Size() {
		disk.Close()
		return nil, identity, refuse("authorized app disk size changed since the verified boot")
	}
	if err := syscall.Flock(int(disk.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		disk.Close()
		return nil, identity, refuse("authorized app disk is already in use by another runtime supervisor")
	}
	return disk, diskIdentity{Device: device, Inode: inode, Size: info.Size()}, nil
}

func diskIdentityOf(info os.FileInfo) (uint64, uint64, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(stat.Dev), uint64(stat.Ino), true
}

// verifyDisk re-checks the bound identity on every guest observation. A
// replacement file with a cloned UUID/receipt, or an unlinked active disk,
// blocks instead of continuing.
func (s *Supervisor) verifyDisk() error {
	if s.disk == nil {
		return refuse("authorized app disk is not open")
	}
	if resolved, err := filepath.EvalSymlinks(s.cfg.Disk); err != nil || resolved != filepath.Clean(s.cfg.Disk) {
		return refuse("authorized app disk path now contains a symlink")
	}
	pathInfo, err := os.Lstat(s.cfg.Disk)
	if err != nil {
		return refuse("authorized app disk path was removed")
	}
	openInfo, err := s.disk.Stat()
	if err != nil || !os.SameFile(pathInfo, openInfo) {
		return refuse("authorized app disk was replaced or unlinked while in use")
	}
	device, inode, ok := diskIdentityOf(openInfo)
	if !ok || (s.state.DiskInode != 0 && (s.state.DiskDevice != device || s.state.DiskInode != inode)) ||
		(s.state.DiskSize != 0 && s.state.DiskSize != openInfo.Size()) {
		return refuse("authorized app disk identity changed while in use")
	}
	return nil
}

func (s *Supervisor) closeDisk() error {
	if s.disk == nil {
		return nil
	}
	err := s.disk.Close()
	s.disk = nil
	return err
}

// discard ends a boot attempt that must not serve. A confirmed reap closes the
// disk and leaves the recorded state untouched, so a retry is a clean boot. An
// unconfirmed reap keeps the guest and its disk bound to this supervisor and
// records an unplanned guest lifetime: a later boot then refuses instead of
// opening a disk that QEMU may still be writing.
func (s *Supervisor) discard(vm vmControl, disk *os.File) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	reapErr := vm.Reap(ctx)
	cancel()
	if reapErr != nil {
		s.vm, s.disk = vm, disk
		s.state.VM, s.state.Clean = "running", false
		_ = saveState(s.cfg.StateDir, s.state)
		return reapErr
	}
	s.vm, s.disk = nil, nil
	_ = disk.Close()
	return nil
}

func (s *Supervisor) inspectVM(ctx context.Context, vm vmControl) (guestruntime.Report, error) {
	reply, err := vm.Exec(ctx, "inspect", 64<<10)
	if err != nil {
		return guestruntime.Report{}, err
	}
	var report guestruntime.Report
	decoder := json.NewDecoder(bytes.NewReader(reply.Output))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&report); err != nil {
		return guestruntime.Report{}, fmt.Errorf("guest inspection was not understood")
	}
	if !guestruntime.ValidBootID(report.BootID) || !guestruntime.ValidVolumeID(report.VolumeID) || report.PID < 0 {
		return guestruntime.Report{}, fmt.Errorf("guest inspection was incomplete")
	}
	return report, nil
}

func (s *Supervisor) inspect(ctx context.Context) (guestruntime.Report, error) {
	if s.closed {
		return guestruntime.Report{}, refuse("runtime is shutting down")
	}
	if s.vm == nil || !s.vm.Running() {
		return guestruntime.Report{}, refuse("guest is not running")
	}
	if err := s.verifyDisk(); err != nil {
		return guestruntime.Report{}, err
	}
	report, err := s.inspectVM(ctx, s.vm)
	if err != nil {
		return guestruntime.Report{}, refuse("guest inspection failed")
	}
	if report.BootID != s.state.BootID || report.VolumeID != s.cfg.VolumeID {
		return guestruntime.Report{}, refuse("guest identity or volume changed")
	}
	return report, nil
}

func (s *Supervisor) verifyArtifact(a guestruntime.Artifact) (string, error) {
	if err := guestruntime.ValidateArtifact(a, s.cfg.RepositoryID, s.cfg.TargetSystem); err != nil {
		return "", refuse(err.Error())
	}
	app := contract.App{Slug: s.cfg.App, Repository: contract.Repository{ID: s.cfg.RepositoryID}, TargetSystem: s.cfg.TargetSystem}
	root, ok := build.VerifyLinuxArtifact(s.cfg.ArtifactDir, app, contract.Artifact{Manifest: a.Manifest, Location: a.Location})
	if !ok {
		return "", refuse("artifact handoff could not be verified")
	}
	if root != a.Root {
		return "", refuse("artifact root does not match the verified export")
	}
	info, err := os.Lstat(a.Location)
	if err != nil || !info.Mode().IsRegular() || info.Size() > s.cfg.Limits.MaxExportBytes {
		return "", refuse("artifact export exceeds the runtime limit")
	}
	return root, nil
}

func (s *Supervisor) prepare(ctx context.Context, req guestruntime.PrepareRequest) error {
	report, err := s.inspect(ctx)
	if err != nil {
		return err
	}
	r := req.Receipt
	if r.App != s.cfg.App || r.Env != s.cfg.Env || r.Phase != contract.Candidate ||
		!guestruntime.ValidOperationID(r.OperationID) || !contract.ValidCommit(r.Commit) ||
		!contract.ValidDigest(r.Digest) || r.Commit != req.Artifact.Manifest.Commit || r.Digest != req.Artifact.Manifest.Digest {
		return refuse("candidate receipt rejected")
	}
	if req.Previous == nil {
		if r.Generation != 1 || report.Receipt != (contract.Receipt{}) || report.Ready || report.PID != 0 {
			return refuse("first activation requires an empty, stopped volume")
		}
	} else {
		previous := *req.Previous
		if previous.Phase != contract.Active || report.Receipt != previous || !report.Ready ||
			r.Generation != previous.Generation+1 || previous.Generation == math.MaxUint64 ||
			r.Commit == previous.Commit || r.OperationID == previous.OperationID {
			return refuse("previous active receipt does not match the running guest")
		}
	}
	root, err := s.verifyArtifact(req.Artifact)
	if err != nil {
		return err
	}
	job := guestruntime.Job{
		Version: guestruntime.ProtocolVersion, Op: "prepare", VolumeID: s.cfg.VolumeID,
		App: s.cfg.App, Env: s.cfg.Env, Root: root, Entrypoint: req.Artifact.Manifest.Entrypoint,
		Digest: req.Artifact.Manifest.Digest, MaxExportBytes: s.cfg.Limits.MaxExportBytes,
		Environment: s.environment, Receipt: r, Previous: req.Previous,
	}
	if err := guestruntime.ValidateJob(job, s.cfg.VolumeID); err != nil {
		return refuse(err.Error())
	}
	if err := s.stageJob(job, req.Artifact.Location); err != nil {
		return refuse("could not stage the guest activation")
	}
	defer s.clearHandoff()
	if err := s.execGuest(ctx, "prepare"); err != nil {
		s.recordObserved()
		return refuse("guest preparation failed")
	}
	after, err := s.inspect(ctx)
	if err != nil || after.Receipt != r || !after.Ready || after.PID <= 0 {
		s.recordObserved()
		return refuse("guest did not report the exact candidate")
	}
	s.state.Receipt = after.Receipt
	if err := saveState(s.cfg.StateDir, s.state); err != nil {
		return refuse("could not record the candidate")
	}
	return nil
}

func (s *Supervisor) confirm(ctx context.Context, req guestruntime.ReceiptRequest) error {
	report, err := s.inspect(ctx)
	if err != nil {
		return err
	}
	if req.Receipt != report.Receipt || req.Receipt.Phase != contract.Candidate || !report.Ready {
		return refuse("confirm requires the exact ready candidate")
	}
	expected := req.Receipt
	expected.Phase = contract.Active
	if err := s.execGuest(ctx, "confirm"); err != nil {
		s.recordObserved()
		return refuse("guest confirmation failed")
	}
	after, err := s.inspect(ctx)
	if err != nil || after.Receipt != expected || !after.Ready || after.PID <= 0 {
		s.recordObserved()
		return refuse("guest did not report the exact active receipt")
	}
	s.state.Receipt = after.Receipt
	if err := saveState(s.cfg.StateDir, s.state); err != nil {
		return refuse("could not record the active receipt")
	}
	return nil
}

func (s *Supervisor) abort(ctx context.Context, req guestruntime.ReceiptRequest) error {
	report, err := s.inspect(ctx)
	if err != nil {
		return err
	}
	if req.Receipt != report.Receipt || req.Receipt.Phase != contract.Candidate {
		return refuse("abort requires the exact observed candidate")
	}
	expected := req.Receipt
	expected.Phase = contract.Aborted
	if err := s.execGuest(ctx, "abort"); err != nil {
		s.recordObserved()
		return refuse("guest abort failed")
	}
	after, err := s.inspect(ctx)
	if err != nil || after.Receipt != expected || after.Ready || after.PID != 0 {
		s.recordObserved()
		return refuse("guest did not report the aborted candidate")
	}
	s.state.Receipt = after.Receipt
	if err := saveState(s.cfg.StateDir, s.state); err != nil {
		return refuse("could not record the aborted candidate")
	}
	return nil
}

func (s *Supervisor) stop(ctx context.Context, req guestruntime.ReceiptRequest) error {
	report, err := s.inspect(ctx)
	if err != nil {
		return err
	}
	if req.Receipt != report.Receipt || req.Receipt.Phase != contract.Active || !report.Ready {
		return refuse("planned stop requires the exact active guest")
	}
	if err := s.execGuest(ctx, "stop"); err != nil {
		s.recordObserved()
		return refuse("guest stop could not be confirmed")
	}
	vm := s.vm
	if vm == nil {
		return refuse("guest was already abandoned")
	}
	if err := s.verifyDisk(); err != nil {
		reapCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = vm.Reap(reapCtx)
		cancel()
		s.vm = nil
		_ = s.closeDisk()
		s.state.VM, s.state.Clean = "stopped", false
		_ = saveState(s.cfg.StateDir, s.state)
		return refuse("authorized app disk changed during the planned stop")
	}
	reapCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	reapErr := vm.Reap(reapCtx)
	cancel()
	s.vm = nil
	_ = s.closeDisk()
	if reapErr != nil {
		s.state.VM, s.state.Clean = "stopped", false
		_ = saveState(s.cfg.StateDir, s.state)
		return refuse("guest could not be reaped")
	}
	s.state.VM, s.state.Clean = "stopped", true
	if err := saveState(s.cfg.StateDir, s.state); err != nil {
		return refuse("could not record the planned stop")
	}
	return nil
}

func (s *Supervisor) resume(ctx context.Context, req guestruntime.ResumeRequest) error {
	report, err := s.inspect(ctx)
	if err != nil {
		return err
	}
	expected := s.state.Receipt
	if req.Receipt != expected || req.Receipt != report.Receipt || req.Receipt.Phase != contract.Active ||
		report.Ready || report.PID != 0 || report.BootID == "" {
		return refuse("resume requires the exact stopped receipt on a fresh boot")
	}
	if req.Receipt.Commit != req.Artifact.Manifest.Commit || req.Receipt.Digest != req.Artifact.Manifest.Digest {
		return refuse("reattach artifact conflicts with the stopped receipt")
	}
	root, err := s.verifyArtifact(req.Artifact)
	if err != nil {
		return err
	}
	job := guestruntime.Job{
		Version: guestruntime.ProtocolVersion, Op: "resume", VolumeID: s.cfg.VolumeID,
		App: s.cfg.App, Env: s.cfg.Env, Root: root, Entrypoint: req.Artifact.Manifest.Entrypoint,
		Digest: req.Artifact.Manifest.Digest, MaxExportBytes: s.cfg.Limits.MaxExportBytes,
		Environment: s.environment, Receipt: req.Receipt,
	}
	if err := guestruntime.ValidateJob(job, s.cfg.VolumeID); err != nil {
		return refuse(err.Error())
	}
	if err := s.stageJob(job, req.Artifact.Location); err != nil {
		return refuse("could not stage the guest reattach")
	}
	defer s.clearHandoff()
	if err := s.execGuest(ctx, "resume"); err != nil {
		s.recordObserved()
		return refuse("guest could not resume the exact export")
	}
	after, err := s.inspect(ctx)
	if err != nil || after.Receipt != req.Receipt || !after.Ready || after.PID <= 0 {
		s.recordObserved()
		return refuse("replacement guest did not report the exact active receipt")
	}
	s.state.Receipt = after.Receipt
	if err := saveState(s.cfg.StateDir, s.state); err != nil {
		return refuse("could not record the replacement guest")
	}
	return nil
}

func (s *Supervisor) forward(ctx context.Context, req guestruntime.ForwardRequest) (guestruntime.ForwardResponse, error) {
	var zero guestruntime.ForwardResponse
	if err := guestruntime.ValidateForward(req, s.cfg.Limits.MaxForwardResponseBytes); err != nil {
		return zero, refuse(err.Error())
	}
	if req.BootID != s.state.BootID || req.VolumeID != s.cfg.VolumeID {
		return zero, refuse("forward boot or volume identity does not match the running guest")
	}
	report, err := s.inspect(ctx)
	if err != nil {
		return zero, err
	}
	if report.Receipt != req.Receipt || req.Receipt.Phase != contract.Active || !report.Ready || report.PID <= 0 {
		return zero, refuse("forward requires the exact active, ready receipt")
	}
	job := guestruntime.ForwardJob{
		Version: guestruntime.ProtocolVersion, Op: "forward", VolumeID: s.cfg.VolumeID,
		Receipt: req.Receipt, Method: req.Method, Path: req.Path,
		MaxResponseBytes: s.cfg.Limits.MaxForwardResponseBytes,
	}
	if len(req.Headers["Authorization"]) == 1 {
		job.Authorization = req.Headers["Authorization"][0]
	}
	if err := guestruntime.ValidateForwardJob(job, s.cfg.VolumeID, s.cfg.Limits.MaxForwardResponseBytes); err != nil {
		return zero, refuse(err.Error())
	}
	if err := s.stageForward(job); err != nil {
		return zero, refuse("could not stage the guest request")
	}
	defer s.clearHandoff()
	opCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.Limits.ForwardTimeoutSeconds)*time.Second)
	defer cancel()
	reply, err := s.vm.Exec(opCtx, "forward", s.cfg.Limits.MaxForwardResponseBytes+64<<10)
	if err != nil {
		return zero, refuse("guest request failed")
	}
	var relay guestruntime.ForwardResponse
	decoder := json.NewDecoder(bytes.NewReader(reply.Output))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&relay); err != nil {
		return zero, refuse("guest returned an invalid response")
	}
	if relay.Status < 100 || relay.Status > 599 || int64(len(relay.Body)) > s.cfg.Limits.MaxForwardResponseBytes {
		return zero, refuse("guest returned an out-of-bounds response")
	}
	headers := make(map[string][]string)
	for name, values := range relay.Headers {
		if !guestruntime.ResponseHeaderAllowed(name) || len(values) > 16 {
			continue
		}
		for _, value := range values {
			if len(value) > 4096 || strings.ContainsAny(value, "\x00\r\n") {
				return zero, refuse("guest returned an invalid response header")
			}
			headers[name] = append(headers[name], value)
		}
	}
	relay.Headers = headers
	return relay, nil
}

func (s *Supervisor) execGuest(ctx context.Context, op string) error {
	if s.vm == nil || !s.vm.Running() {
		return refuse("guest is not running")
	}
	opCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.Limits.OperationTimeoutSeconds)*time.Second)
	defer cancel()
	reply, err := s.vm.Exec(opCtx, op, 64<<10)
	s.logTiming(reply.Timing)
	if err != nil && opCtx.Err() != nil {
		// An operation that outlives its bound cannot be left running: reap the
		// guest and record an unplanned stop so the next boot must match the disk.
		s.abandon()
		return fmt.Errorf("guest operation exceeded its bound")
	}
	return err
}

func (s *Supervisor) abandon() {
	if s.vm == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	_ = s.vm.Reap(ctx)
	cancel()
	s.vm = nil
	_ = s.closeDisk()
	s.state.VM, s.state.Clean = "stopped", false
	_ = saveState(s.cfg.StateDir, s.state)
}

// recordObserved keeps the durable receipt aligned with the guest after a
// failed operation, without inventing or clearing state.
func (s *Supervisor) recordObserved() {
	if s.vm == nil || !s.vm.Running() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	report, err := s.inspectVM(ctx, s.vm)
	if err != nil || report.BootID != s.state.BootID || report.VolumeID != s.cfg.VolumeID {
		return
	}
	if report.Receipt != s.state.Receipt {
		s.state.Receipt = report.Receipt
		_ = saveState(s.cfg.StateDir, s.state)
	}
}

func (s *Supervisor) stageJob(job guestruntime.Job, export string) error {
	data, err := json.Marshal(job)
	if err != nil {
		return err
	}
	if err := s.stageFile(guestruntime.GuestJobFile, data); err != nil {
		return err
	}
	link := filepath.Join(s.handoffDir(), "export")
	if err := os.Link(export, link); err != nil {
		if !errors.Is(err, syscall.EXDEV) {
			return fmt.Errorf("could not stage the verified export")
		}
		if err := copyBounded(export, link, s.cfg.Limits.MaxExportBytes); err != nil {
			return fmt.Errorf("could not stage the verified export")
		}
	}
	return nil
}

func copyBounded(source, target string, max int64) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	n, err := io.CopyN(out, in, max+1)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if n > max {
		return fmt.Errorf("export exceeds the runtime limit")
	}
	f, err := os.Open(target)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (s *Supervisor) stageForward(job guestruntime.ForwardJob) error {
	data, err := json.Marshal(job)
	if err != nil {
		return err
	}
	return s.stageFile(guestruntime.GuestForwardFile, data)
}

func (s *Supervisor) stageFile(name string, data []byte) error {
	target := filepath.Join(s.handoffDir(), name)
	tmp, err := os.CreateTemp(s.handoffDir(), ".stage-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}

func (s *Supervisor) clearHandoff() {
	for _, name := range []string{guestruntime.GuestJobFile, guestruntime.GuestForwardFile, "export"} {
		_ = os.Remove(filepath.Join(s.handoffDir(), name))
	}
}

func ensurePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("runtime directory must be private")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != filepath.Clean(path) {
		return fmt.Errorf("runtime directory must not contain symlinks")
	}
	return nil
}
