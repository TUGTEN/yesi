package nixos_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/control"
	"github.com/yesi-dev/yesi/internal/linuxhost"
	"github.com/yesi-dev/yesi/internal/statedb"
)

// The only substitute for GitHub: an exact, local, credential-free snapshot.
type fixtureSource struct {
	revision contract.Revision
	dir      string
}

func (s fixtureSource) Authenticate(http.Header, []byte) (contract.Event, error) {
	return contract.Event{}, fmt.Errorf("fixture accepts no webhooks")
}
func (s fixtureSource) Enroll(_ context.Context, name string, id int64) (contract.Repository, error) {
	repo := s.revision.Repository
	if name != repo.Name || id != 0 && id != repo.InstallationID {
		return contract.Repository{}, fmt.Errorf("not the fixture repository")
	}
	return repo, nil
}
func (s fixtureSource) Head(_ context.Context, repo contract.Repository) (contract.Revision, error) {
	if repo != s.revision.Repository {
		return contract.Revision{}, fmt.Errorf("not the fixture repository")
	}
	return s.revision, nil
}
func (s fixtureSource) Resolve(ctx context.Context, repo contract.Repository, e contract.Event) (contract.Revision, error) {
	if e.Ref != "refs/heads/main" || e.Commit != s.revision.Commit || e.RepoID != repo.ID || e.InstallationID != repo.InstallationID {
		return contract.Revision{}, &contract.Problem{Reason: contract.Ineligible, Message: "not the fixture push"}
	}
	return s.Head(ctx, repo)
}
func (s fixtureSource) Fetch(_ context.Context, rev contract.Revision, dest string) error {
	if rev != s.revision {
		return fmt.Errorf("not the fixture revision")
	}
	return os.CopyFS(dest, os.DirFS(s.dir))
}

// archiveSource selects the protected head independently of the exact archive
// fetched by the worker. Only A, B and C can be selected or transferred.
type archiveSource struct {
	fixtureSource
	dirs map[string]string
	head atomic.Pointer[fixtureSource]
}

func (s *archiveSource) selectHead(commit string) error {
	dir, ok := s.dirs[commit]
	if !ok {
		return fmt.Errorf("unknown fixture snapshot %q", commit)
	}
	s.head.Store(&fixtureSource{contract.Revision{Repository: s.revision.Repository, Commit: commit}, dir})
	return nil
}

func (s *archiveSource) Head(ctx context.Context, repo contract.Repository) (contract.Revision, error) {
	return s.head.Load().Head(ctx, repo)
}

func (s *archiveSource) Resolve(ctx context.Context, repo contract.Repository, e contract.Event) (contract.Revision, error) {
	return s.head.Load().Resolve(ctx, repo, e)
}

func (s *archiveSource) Fetch(ctx context.Context, rev contract.Revision, dest string) error {
	dir, ok := s.dirs[rev.Commit]
	if !ok || rev.Repository != s.revision.Repository {
		return fmt.Errorf("not an exact fixture snapshot")
	}
	return (fixtureSource{rev, dir}).Fetch(ctx, rev, dest)
}

// QEMU only receives this job's source (read-only), an isolated guest image and
// an outbound stream. No credential, app volume, network or store is shared.
type builderVM struct{ executable string }

func (vm builderVM) Run(parent context.Context, job build.GuestJob) (build.GuestResult, error) {
	var zero build.GuestResult
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	dir, err := os.MkdirTemp("", "yesi-build-")
	if err != nil {
		return zero, err
	}
	defer os.RemoveAll(dir)
	if strings.ContainsAny(job.SourceDir+dir, ",\n") {
		return zero, fmt.Errorf("invalid QEMU path")
	}
	sock := filepath.Join(dir, "export.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return zero, err
	}
	defer listener.Close()
	export, err := os.OpenFile(job.ExportPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return zero, err
	}
	defer export.Close()
	cmd := vmCommand(ctx, vm.executable, dir,
		"-virtfs", "local,path="+job.SourceDir+",mount_tag=yesisource,security_model=none,readonly=on",
		"-device", "virtio-serial-pci", "-chardev", "socket,id=export,path="+sock,
		"-device", "virtserialport,chardev=export,name=yesi.export")
	var console limitedConsole
	var output io.Writer = &console
	if os.Getenv("YESI_VM_CONSOLE") == "1" {
		output = io.MultiWriter(&console, os.Stderr)
	}
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		return zero, err
	}
	transferred := make(chan error, 1)
	go func() {
		conn, err := listener.AcceptUnix()
		if err == nil {
			defer conn.Close()
			n, copyErr := io.Copy(export, io.LimitReader(conn, job.MaxExportBytes))
			err = copyErr
			if err == nil && n == job.MaxExportBytes {
				var extra [1]byte
				if count, readErr := io.ReadFull(conn, extra[:]); count != 0 {
					err = fmt.Errorf("guest export exceeded %d bytes", job.MaxExportBytes)
				} else if readErr != io.EOF {
					err = readErr
				}
			}
			if err != nil {
				cancel()
			}
		}
		transferred <- err
	}()
	waitErr := cmd.Wait() // reaps the builder before returning any artifact
	_ = listener.Close()
	copyErr := <-transferred
	for _, raw := range strings.Split(string(console), "\n") {
		line := strings.Fields(raw)
		if len(line) == 3 && line[0] == "YESI_BUILD_COMPLETE" && waitErr == nil && copyErr == nil {
			if err := export.Sync(); err != nil {
				return zero, err
			}
			return build.GuestResult{Root: line[1], Entrypoint: line[2]}, nil
		}
	}
	return zero, fmt.Errorf("builder did not complete (VM: %v; export: %v):\n%s", waitErr, copyErr, console)
}

func vmCommand(ctx context.Context, executable, dir string, params ...string) *exec.Cmd {
	flags := []string{"-no-user-config", "-no-reboot", "-cpu", "host", "-display", "none", "-monitor", "none", "-serial", "stdio"}
	if runtime.GOARCH == "arm64" {
		flags = append(flags, "-machine", "gic-version=3,its=off")
	}
	cmd := exec.CommandContext(ctx, executable, append(flags, params...)...)
	cmd.Dir = dir
	kernelParams := "earlycon"
	if os.Getenv("YESI_VM_CONSOLE") == "1" {
		kernelParams += " yesi.fixture-console"
	}
	cmd.Env = []string{"TMPDIR=" + dir, "USE_TMPDIR=1", "QEMU_KERNEL_PARAMS=" + kernelParams}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

type limitedConsole []byte

func (b *limitedConsole) Write(p []byte) (int, error) {
	const limit = 32 << 10
	*b = append(*b, p...)
	if len(*b) > limit {
		*b = bytes.Clone((*b)[len(*b)-limit:])
	}
	return len(p), nil
}

func TestLocalStagingNotes(t *testing.T) {
	if os.Getenv("YESI_LOCAL_STAGING") != "1" {
		t.Skip("use the disposable NixOS controller VM")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 32*time.Minute)
	defer cancel()
	repo := contract.Repository{ID: 1, InstallationID: 2, Name: "fixture/notes"}
	commit, source := os.Getenv("YESI_NOTES_COMMIT"), os.Getenv("YESI_NOTES_SOURCE")
	builderExe := os.Getenv("YESI_BUILDER_VM")
	if !contract.ValidCommit(commit) || !filepath.IsAbs(source) || !filepath.IsAbs(builderExe) {
		t.Fatal("missing exact source snapshot or pinned builder VM")
	}
	app := contract.App{Slug: "notes", Repository: repo, StagingURL: "https://notes.example.test", TargetSystem: map[string]string{"arm64": "aarch64-linux", "amd64": "x86_64-linux"}[runtime.GOARCH]}
	root := t.TempDir()
	artifacts := filepath.Join(root, "artifacts")
	runner := builderVM{builderExe}
	var buildErr error
	builder, err := build.NewLinux(build.LinuxConfig{Repo: repo, TargetSystem: app.TargetSystem, ArtifactDir: artifacts, Runner: reportBuild{runner, &buildErr}, Timeout: 28 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	runtimeDir := filepath.Join(root, "runtime")
	if err := os.Mkdir(runtimeDir, 0700); err != nil {
		t.Fatal(err)
	}
	runtimeExe, mkfs := os.Getenv("YESI_RUNTIME_VM"), os.Getenv("YESI_MKFS")
	if !filepath.IsAbs(runtimeExe) || !filepath.IsAbs(mkfs) {
		t.Fatal("missing pinned runtime VM or volume provisioning tool")
	}
	guest, err := newRuntimeVM(ctx, t, runtimeExe, mkfs)
	if err != nil {
		t.Fatal(err)
	}
	host, err := linuxhost.Open(linuxhost.Config{Root: runtimeDir, ArtifactDir: artifacts, App: app, Driver: guest, VolumeID: volumeID})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	db, err := statedb.Open(filepath.Join(root, "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fixture := fixtureSource{contract.Revision{Repository: repo, Commit: commit}, source}
	c, err := control.NewStaging(db, fixture, builder, host, app)
	if err != nil {
		t.Fatal(err)
	}
	if r := c.Handle(ctx, contract.Admin, contract.Request{Version: 1, Verb: contract.Enroll, Repo: repo.Name}); !r.OK {
		t.Fatal(r.Problem)
	}
	if err := c.Enqueue(ctx, contract.Event{DeliveryID: "fixture-a", Kind: contract.Push, RepoID: repo.ID, InstallationID: repo.InstallationID, Ref: "refs/heads/main", Commit: commit}); err != nil {
		t.Fatal(err)
	}
	workerCtx, stopWorker := context.WithCancel(ctx)
	worker := make(chan error, 1)
	go func() { worker <- c.Run(workerCtx) }()
	defer func() {
		stopWorker()
		if err := <-worker; err != nil {
			t.Error(err)
		}
		if buildErr != nil {
			t.Log(buildErr)
		}
	}()
	wait := contract.Request{Version: 1, Verb: contract.WaitBuild, App: app.Slug, Commit: commit, TimeoutMS: (29 * time.Minute).Milliseconds()}
	built := c.Handle(ctx, contract.Observe, wait)
	if built.Artifact == nil || !built.OK || built.Artifact.Class != contract.LinuxGuest || !built.Artifact.TestsPassed || built.Artifact.Commit != commit {
		t.Fatalf("same-commit guest build not available: %+v", built)
	}
	t.Logf("builder exited after exporting %s (%s)", commit, built.Artifact.Digest)
	wait.Verb, wait.Env = contract.WaitReady, contract.Staging
	ready := c.Handle(ctx, contract.Observe, wait)
	if !ready.OK || ready.Ready == nil || !ready.Ready.Ready {
		t.Fatalf("guest did not become active: %v", ready.Problem)
	}
	receipt := ready.Ready.Receipt
	if receipt.Phase != contract.Active || receipt.OperationID == "" || receipt.Commit != commit || receipt.Digest != built.Artifact.Digest || receipt.Generation != 1 {
		t.Fatalf("receipt mismatch: %+v", receipt)
	}
	controllerBoot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatal(err)
	}
	observedGuest, err := guest.Inspect(ctx)
	if err != nil || observedGuest.BootID == strings.TrimSpace(string(controllerBoot)) || observedGuest.BootID == "" || observedGuest.VolumeID != volumeID || observedGuest.Receipt != receipt || !observedGuest.Ready {
		t.Fatalf("live runtime identity or receipt mismatch: %+v (%v)", observedGuest, err)
	}
	rootDescriptor := filepath.Join(artifacts, strings.TrimPrefix(receipt.Digest, "sha256:")+".root")
	storeRoot, err := os.ReadFile(rootDescriptor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(strings.TrimSpace(string(storeRoot))); !os.IsNotExist(err) {
		t.Fatalf("app store root must not be present on the controller: %v", err)
	}
	t.Logf("runtime boot=%s volume=%s", observedGuest.BootID, observedGuest.VolumeID)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: host, ReadHeaderTimeout: 2 * time.Second}
	defer server.Close()
	go server.Serve(listener)
	client := &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	res, err := client.Get("http://" + listener.Addr().String() + "/version")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var version struct{ Commit string }
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&version) != nil || version.Commit != commit {
		t.Fatalf("private /version: status %s, commit %q; want %q", res.Status, version.Commit, commit)
	}
	t.Logf("private /version=%s, operation=%s generation=%d digest=%s", commit, receipt.OperationID, receipt.Generation, receipt.Digest)
}

type reportBuild struct {
	builderVM
	err *error
}

func (b reportBuild) Run(ctx context.Context, job build.GuestJob) (build.GuestResult, error) {
	r, err := b.builderVM.Run(ctx, job)
	*b.err = err
	return r, err
}
