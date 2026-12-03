package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/guestruntime"
)

const (
	testVolume  = "db78badf-7fe7-402b-8cb0-48ccdb29db3e"
	bootIDFirst = "0b8f0a2e-4f3c-4a40-9d0e-7d5f4a0b1c2d"
	bootIDNext  = "1c9f0b3f-5a4d-4b51-8e1f-8e6a5b1c2d3e"
)

func testTarget() string {
	if runtime.GOARCH == "arm64" {
		return "aarch64-linux"
	}
	return "x86_64-linux"
}

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "yesi-supervisor-")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(resolved) })
	return resolved
}

type stubRunner struct {
	export []byte
	root   string
}

func (s stubRunner) Run(_ context.Context, job build.GuestJob) (build.GuestResult, error) {
	if err := os.WriteFile(job.ExportPath, s.export, 0600); err != nil {
		return build.GuestResult{}, err
	}
	return build.GuestResult{Root: s.root, Entrypoint: "bin/notes"}, nil
}

func testArtifact(t *testing.T, base string, repo contract.Repository, target string) contract.Artifact {
	t.Helper()
	artifactDir := filepath.Join(base, "artifacts")
	source := filepath.Join(base, "source")
	if err := os.MkdirAll(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "flake.lock"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	builder, err := build.NewLinux(build.LinuxConfig{
		Repo: repo, TargetSystem: target, ArtifactDir: artifactDir,
		Runner: stubRunner{export: []byte("verified-export"), root: "/nix/store/" + strings.Repeat("0", 32) + "-notes"},
	})
	if err != nil {
		t.Fatal(err)
	}
	app := contract.App{Slug: "notes", Repository: repo, TargetSystem: target}
	artifact, err := builder.Build(context.Background(), contract.BuildRequest{
		App: app, Revision: contract.Revision{Repository: repo, Commit: strings.Repeat("a", 40)}, SourceDir: source,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return artifact
}

func testConfig(t *testing.T, base string, artifactDir string, repo contract.Repository, target string) Config {
	t.Helper()
	image := filepath.Join(base, "image")
	if err := os.MkdirAll(filepath.Join(image, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	runner := "#!/bin/sh\nexit 0\n"
	if err := os.WriteFile(filepath.Join(image, "bin", runnerName), []byte(runner), 0555); err != nil {
		t.Fatal(err)
	}
	meta := map[string]any{
		"version": 1, "system": target, "cores": 2, "memory_mib": 2048, "system_disk_mib": 1024,
		"volume_mount": guestruntime.GuestVolumeMount, "agent": guestruntime.GuestAgentPath, "agent_version": 1,
	}
	raw, _ := json.Marshal(meta)
	if err := os.WriteFile(filepath.Join(image, "image.json"), raw, 0444); err != nil {
		t.Fatal(err)
	}
	volume := filepath.Join(base, "volume")
	if err := os.Mkdir(volume, 0700); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(volume, "notes.ext4")
	f, err := os.OpenFile(disk, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(2 << 20); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := os.Mkdir(filepath.Join(base, "run"), 0700); err != nil {
		t.Fatal(err)
	}
	return Config{
		Version: 1, StateDir: filepath.Join(base, "state"), Socket: filepath.Join(base, "run", "runtime.sock"),
		Image: image, Disk: disk, VolumeID: testVolume, ArtifactDir: artifactDir,
		App: "notes", Env: contract.Staging, RepositoryID: repo.ID, TargetSystem: target,
		Limits: Limits{
			Cores: 2, MemoryMiB: 2048, MaxDiskBytes: 8 << 20, MaxExportBytes: 8 << 20,
			MaxForwardResponseBytes: 64 << 10, BootTimeoutSeconds: 30, OperationTimeoutSeconds: 30,
			ForwardTimeoutSeconds: 5,
		},
	}
}

type fakeVM struct {
	running  bool
	bootID   string
	report   guestruntime.Report
	ops      []string
	reaped   bool
	startErr error
	onExec   func(op string)
	disk     *os.File
	console  string
	forward  guestruntime.ForwardResponse
	timing   *guestruntime.Timing
	// failOp names the one lifecycle operation the fake guest refuses.
	failOp      string
	execFailure error
	// reapErr keeps the fake guest running, like a QEMU process that survives
	// its termination sequence.
	reapErr error
}

func (f *fakeVM) Start(context.Context) error {
	if f.startErr != nil {
		return f.startErr
	}
	f.running = true
	return nil
}

func (f *fakeVM) Exec(_ context.Context, op string, _ int64) (guestruntime.Operation, error) {
	f.ops = append(f.ops, op)
	if op == "inspect" {
		report := f.report
		report.BootID = f.bootID
		report.VolumeID = testVolume
		output, err := json.Marshal(report)
		return guestruntime.Operation{Output: output}, err
	}
	if f.onExec != nil {
		f.onExec(op)
	}
	if op == "forward" {
		reply := f.forward
		if reply.Status == 0 {
			reply = guestruntime.ForwardResponse{Status: http.StatusOK}
		}
		output, err := json.Marshal(reply)
		return guestruntime.Operation{Output: output}, err
	}
	if op == f.failOp && f.execFailure != nil {
		return guestruntime.Operation{Timing: f.timing}, f.execFailure
	}
	if op == "prepare" || op == "resume" {
		return guestruntime.Operation{Timing: f.timing}, nil
	}
	return guestruntime.Operation{}, nil
}

func (f *fakeVM) Reap(context.Context) error {
	if f.reapErr != nil {
		return f.reapErr
	}
	f.running = false
	f.reaped = true
	return nil
}

func (f *fakeVM) Running() bool       { return f.running }
func (f *fakeVM) ConsoleTail() string { return f.console }

func newTestSupervisor(t *testing.T) (*Supervisor, *fakeVM, Config, contract.Artifact) {
	t.Helper()
	base := realTempDir(t)
	repo := contract.Repository{ID: 7, InstallationID: 9, Name: "fixture/notes"}
	target := testTarget()
	artifact := testArtifact(t, base, repo, target)
	cfg := testConfig(t, base, filepath.Dir(artifact.Location), repo, target)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeVM{bootID: bootIDFirst}
	s.newVM = func(disk *os.File) vmControl { fake.disk = disk; return fake }
	t.Cleanup(func() { s.Close() })
	return s, fake, cfg, artifact
}

func call(t *testing.T, s *Supervisor, method, path string, body any) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func bootFirstGuest(t *testing.T, s *Supervisor, fake *fakeVM) {
	t.Helper()
	fake.bootID = bootIDFirst
	fake.report = guestruntime.Report{}
	if code, body := call(t, s, http.MethodPost, "/v1/boot", nil); code != http.StatusNoContent {
		t.Fatalf("boot: %d %s", code, body)
	}
}

func artifactRoot(t *testing.T, cfg Config, artifact contract.Artifact) string {
	t.Helper()
	app := contract.App{Slug: cfg.App, Repository: contract.Repository{ID: cfg.RepositoryID}, TargetSystem: cfg.TargetSystem}
	root, ok := build.VerifyLinuxArtifact(cfg.ArtifactDir, app, artifact)
	if !ok {
		t.Fatal("test artifact does not verify")
	}
	return root
}

func candidate(generation uint64, artifact contract.Artifact) contract.Receipt {
	return contract.Receipt{
		OperationID: fmt.Sprintf("operation-%04d", generation), App: "notes", Env: contract.Staging,
		Commit: artifact.Manifest.Commit, Digest: artifact.Manifest.Digest,
		Generation: generation, Phase: contract.Candidate,
	}
}

func wireLifecycle(fake *fakeVM, receipt contract.Receipt) {
	fake.onExec = func(op string) {
		switch op {
		case "prepare":
			fake.report = guestruntime.Report{Receipt: receipt, Ready: true, PID: 100}
		case "confirm":
			active := receipt
			active.Phase = contract.Active
			fake.report = guestruntime.Report{Receipt: active, Ready: true, PID: 100}
		case "abort":
			aborted := receipt
			aborted.Phase = contract.Aborted
			fake.report = guestruntime.Report{Receipt: aborted}
		case "stop":
			fake.report = guestruntime.Report{Receipt: receipt}
		case "resume":
			fake.report = guestruntime.Report{Receipt: receipt, Ready: true, PID: 100}
		}
	}
}

func activate(t *testing.T, s *Supervisor, fake *fakeVM, cfg Config, artifact contract.Artifact) contract.Receipt {
	t.Helper()
	bootFirstGuest(t, s, fake)
	r := candidate(1, artifact)
	wireLifecycle(fake, r)
	request := guestruntime.PrepareRequest{
		Receipt: r,
		Artifact: guestruntime.Artifact{
			Manifest: artifact.Manifest, Location: artifact.Location, Root: artifactRoot(t, cfg, artifact),
		},
	}
	if code, body := call(t, s, http.MethodPost, "/v1/prepare", request); code != http.StatusNoContent {
		t.Fatalf("prepare: %d %s", code, body)
	}
	if code, body := call(t, s, http.MethodPost, "/v1/confirm", guestruntime.ReceiptRequest{Receipt: r}); code != http.StatusNoContent {
		t.Fatalf("confirm: %d %s", code, body)
	}
	active := r
	active.Phase = contract.Active
	return active
}

func TestBootInspectAndSingleGuest(t *testing.T) {
	s, fake, _, _ := newTestSupervisor(t)
	if code, _ := call(t, s, http.MethodPost, "/v1/inspect", nil); code != http.StatusConflict {
		t.Fatalf("inspect before boot: %d", code)
	}
	bootFirstGuest(t, s, fake)
	code, body := call(t, s, http.MethodPost, "/v1/inspect", nil)
	if code != http.StatusOK {
		t.Fatalf("inspect: %d %s", code, body)
	}
	var report guestruntime.Report
	if err := json.Unmarshal(body, &report); err != nil {
		t.Fatal(err)
	}
	if report.BootID != bootIDFirst || report.VolumeID != testVolume || report.Ready {
		t.Fatalf("unexpected report: %+v", report)
	}
	if code, body := call(t, s, http.MethodPost, "/v1/boot", nil); code != http.StatusConflict {
		t.Fatalf("second boot: %d %s", code, body)
	}
}

func TestBootRefusesMismatchedStoppedReceipt(t *testing.T) {
	base := realTempDir(t)
	repo := contract.Repository{ID: 7, InstallationID: 9, Name: "fixture/notes"}
	target := testTarget()
	artifact := testArtifact(t, base, repo, target)
	cfg := testConfig(t, base, filepath.Dir(artifact.Location), repo, target)
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		t.Fatal(err)
	}
	stored := contract.Receipt{
		OperationID: "operation-0001", App: "notes", Env: contract.Staging,
		Commit: artifact.Manifest.Commit, Digest: artifact.Manifest.Digest, Generation: 1, Phase: contract.Active,
	}
	if err := saveState(cfg.StateDir, state{Version: 1, VM: "stopped", BootID: bootIDFirst, VolumeID: testVolume, Receipt: stored, Clean: true}); err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fake := &fakeVM{bootID: bootIDNext}
	s.newVM = func(disk *os.File) vmControl { fake.disk = disk; return fake }
	if code, body := call(t, s, http.MethodPost, "/v1/boot", nil); code != http.StatusConflict {
		t.Fatalf("boot accepted an empty disk against a stopped receipt: %d %s", code, body)
	}
	if !fake.reaped {
		t.Fatal("mismatched guest was not reaped")
	}
}

func TestDiskLockAcrossStateDirectories(t *testing.T) {
	s, fake, cfg, _ := newTestSupervisor(t)
	bootFirstGuest(t, s, fake)

	secondState := cfg
	secondState.StateDir = filepath.Join(filepath.Dir(cfg.StateDir), "other-state")
	secondState.Socket = filepath.Join(filepath.Dir(filepath.Dir(cfg.Socket)), "run2", "runtime.sock")
	if err := os.MkdirAll(filepath.Dir(secondState.Socket), 0700); err != nil {
		t.Fatal(err)
	}
	other, err := New(secondState)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	otherFake := &fakeVM{bootID: bootIDNext}
	other.newVM = func(disk *os.File) vmControl { otherFake.disk = disk; return otherFake }
	if code, body := call(t, other, http.MethodPost, "/v1/boot", nil); code != http.StatusConflict {
		t.Fatalf("second supervisor booted the same disk: %d %s", code, body)
	}
}

func TestBootRefusesUncleanStop(t *testing.T) {
	base := realTempDir(t)
	repo := contract.Repository{ID: 7, InstallationID: 9, Name: "fixture/notes"}
	target := testTarget()
	artifact := testArtifact(t, base, repo, target)
	cfg := testConfig(t, base, filepath.Dir(artifact.Location), repo, target)
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveState(cfg.StateDir, state{Version: 1, VM: "stopped", VolumeID: testVolume, Clean: false}); err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fake := &fakeVM{bootID: bootIDFirst}
	s.newVM = func(disk *os.File) vmControl { fake.disk = disk; return fake }
	if code, body := call(t, s, http.MethodPost, "/v1/boot", nil); code != http.StatusConflict {
		t.Fatalf("boot after an unclean stop: %d %s", code, body)
	}
	if fake.running {
		t.Fatal("unclean stop still booted a guest")
	}
}

func TestReplacedDiskBlocksBootAndInspect(t *testing.T) {
	s, fake, cfg, _ := newTestSupervisor(t)
	bootFirstGuest(t, s, fake)
	recorded, err := loadState(cfg.StateDir)
	if err != nil || recorded.DiskInode == 0 || recorded.DiskDevice == 0 {
		t.Fatalf("disk identity was not recorded: %+v %v", recorded, err)
	}

	// Replace the path with a new file of the same size while the guest runs.
	original, err := os.ReadFile(cfg.Disk)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(cfg.Disk, cfg.Disk+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Disk, original, 0600); err != nil {
		t.Fatal(err)
	}
	if code, body := call(t, s, http.MethodPost, "/v1/inspect", nil); code != http.StatusConflict {
		t.Fatalf("inspect accepted a replaced active disk: %d %s", code, body)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	restarted, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	next := &fakeVM{bootID: bootIDNext, report: guestruntime.Report{}}
	restarted.newVM = func(disk *os.File) vmControl { next.disk = disk; return next }
	if code, body := call(t, restarted, http.MethodPost, "/v1/boot", nil); code != http.StatusConflict {
		t.Fatalf("boot accepted a replaced disk with the recorded identity: %d %s", code, body)
	}
}

func TestPrepareConfirmStopResume(t *testing.T) {
	s, fake, cfg, artifact := newTestSupervisor(t)
	active := activate(t, s, fake, cfg, artifact)

	state, err := loadState(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if state.Receipt != active || state.VM != "running" || state.BootID != bootIDFirst {
		t.Fatalf("unexpected state after activation: %+v", state)
	}
	if _, err := os.Stat(filepath.Join(s.handoffDir(), guestruntime.GuestJobFile)); !os.IsNotExist(err) {
		t.Fatal("staged job was not cleared after prepare")
	}

	if code, body := call(t, s, http.MethodPost, "/v1/stop", guestruntime.ReceiptRequest{Receipt: active}); code != http.StatusNoContent {
		t.Fatalf("stop: %d %s", code, body)
	}
	if !fake.reaped {
		t.Fatal("planned stop did not reap the guest")
	}
	state, err = loadState(cfg.StateDir)
	if err != nil || state.VM != "stopped" || !state.Clean || state.Receipt != active {
		t.Fatalf("unexpected stopped state: %+v %v", state, err)
	}

	fake.bootID = bootIDNext
	fake.report = guestruntime.Report{Receipt: active}
	if code, body := call(t, s, http.MethodPost, "/v1/boot", nil); code != http.StatusNoContent {
		t.Fatalf("reattach boot: %d %s", code, body)
	}
	wireLifecycle(fake, active)
	request := guestruntime.ResumeRequest{
		Receipt: active,
		Artifact: guestruntime.Artifact{
			Manifest: artifact.Manifest, Location: artifact.Location, Root: artifactRoot(t, cfg, artifact),
		},
	}
	if code, body := call(t, s, http.MethodPost, "/v1/resume", request); code != http.StatusNoContent {
		t.Fatalf("resume: %d %s", code, body)
	}
	state, err = loadState(cfg.StateDir)
	if err != nil || state.Receipt != active || state.BootID != bootIDNext || state.VM != "running" {
		t.Fatalf("unexpected resumed state: %+v %v", state, err)
	}
}

func TestPrepareRejectsTamperedArtifactBeforeGuest(t *testing.T) {
	s, fake, cfg, artifact := newTestSupervisor(t)
	bootFirstGuest(t, s, fake)
	r := candidate(1, artifact)
	wireLifecycle(fake, r)

	root := artifactRoot(t, cfg, artifact)
	original, err := os.ReadFile(artifact.Location)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(artifact.Location, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artifact.Location, append(original, []byte("tamper")...), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(artifact.Location, 0400); err != nil {
		t.Fatal(err)
	}

	request := guestruntime.PrepareRequest{
		Receipt:  r,
		Artifact: guestruntime.Artifact{Manifest: artifact.Manifest, Location: artifact.Location, Root: root},
	}
	if code, body := call(t, s, http.MethodPost, "/v1/prepare", request); code != http.StatusConflict {
		t.Fatalf("tampered artifact accepted: %d %s", code, body)
	}
	for _, op := range fake.ops {
		if op == "prepare" {
			t.Fatal("guest received a tampered activation")
		}
	}
}

func TestForwardRequiresExactActiveReadyGuest(t *testing.T) {
	s, fake, cfg, artifact := newTestSupervisor(t)
	active := activate(t, s, fake, cfg, artifact)

	fake.onExec = func(op string) {
		if op == "forward" {
			fake.report = guestruntime.Report{Receipt: active, Ready: true, PID: 100}
		}
	}
	fake.report = guestruntime.Report{Receipt: active, Ready: true, PID: 100}
	fake.forward = guestruntime.ForwardResponse{Status: http.StatusOK, Body: []byte(`{"commit":"` + active.Commit + `"}`),
		Headers: map[string][]string{"Content-Type": {"application/json"}}}
	body := guestruntime.ForwardRequest{
		BootID: bootIDFirst, VolumeID: testVolume, Receipt: active, Method: http.MethodGet, Path: "/version",
	}
	code, reply := call(t, s, http.MethodPost, "/v1/forward", body)
	if code != http.StatusOK {
		t.Fatalf("forward: %d %s", code, reply)
	}
	var forwarded guestruntime.ForwardResponse
	if err := json.Unmarshal(reply, &forwarded); err != nil || forwarded.Status != http.StatusOK || forwarded.Body == nil {
		t.Fatalf("unexpected forward reply: %s %v", reply, err)
	}

	wrong := active
	wrong.OperationID = "other-operation"
	body.Receipt = wrong
	if code, _ := call(t, s, http.MethodPost, "/v1/forward", body); code != http.StatusConflict {
		t.Fatalf("forward accepted a mismatched receipt: %d", code)
	}
	body.Receipt = active
	body.Path = "/admin"
	if code, _ := call(t, s, http.MethodPost, "/v1/forward", body); code != http.StatusConflict {
		t.Fatalf("forward accepted an unreviewed route: %d", code)
	}
	body.Path = "/notes"
	body.Headers = nil
	if code, _ := call(t, s, http.MethodPost, "/v1/forward", body); code != http.StatusConflict {
		t.Fatalf("forward accepted /notes without a credential: %d", code)
	}
}

func TestHealthReportsRecordedVM(t *testing.T) {
	s, fake, _, _ := newTestSupervisor(t)
	code, body := call(t, s, http.MethodGet, "/v1/health", nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"vm":"stopped"`) {
		t.Fatalf("health before boot: %d %s", code, body)
	}
	bootFirstGuest(t, s, fake)
	code, body = call(t, s, http.MethodGet, "/v1/health", nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"vm":"running"`) || !strings.Contains(string(body), bootIDFirst) {
		t.Fatalf("health after boot: %d %s", code, body)
	}
}

func TestLoadConfigRejectsUnsafeInput(t *testing.T) {
	base := realTempDir(t)
	repo := contract.Repository{ID: 7, InstallationID: 9, Name: "fixture/notes"}
	target := testTarget()
	artifact := testArtifact(t, base, repo, target)
	cfg := testConfig(t, base, filepath.Dir(artifact.Location), repo, target)
	raw, _ := json.Marshal(cfg)

	write := func(name string, data []byte, mode os.FileMode) string {
		path := filepath.Join(base, name)
		if err := os.WriteFile(path, data, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if _, err := LoadConfig(write("good.json", raw, 0600)); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if _, err := LoadConfig(write("public.json", raw, 0644)); err == nil {
		t.Fatal("world-readable config accepted")
	}
	var unknown map[string]any
	_ = json.Unmarshal(raw, &unknown)
	unknown["extra"] = true
	bad, _ := json.Marshal(unknown)
	if _, err := LoadConfig(write("unknown.json", bad, 0600)); err == nil {
		t.Fatal("unknown config field accepted")
	}
	if _, err := LoadConfig(write("target.json", raw, 0400)); err != nil {
		t.Fatalf("read-only 0400 credential config rejected: %v", err)
	}
}

func TestEnvironmentFileAllowlist(t *testing.T) {
	dir := realTempDir(t)
	path := filepath.Join(dir, "app.env")
	if err := os.WriteFile(path, []byte("YESI_FIXTURE_WRITE=1\nYESI_FIXTURE_PASSWORD=local-test-only\n"), 0600); err != nil {
		t.Fatal(err)
	}
	entries, err := loadEnvironment(path)
	if err != nil || len(entries) != 2 {
		t.Fatalf("valid environment rejected: %v %v", entries, err)
	}
	if err := os.WriteFile(path, []byte("DATA_DIR=/tmp\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadEnvironment(path); err == nil {
		t.Fatal("reserved environment key accepted")
	}
	if entries, err := loadEnvironment(""); err != nil || len(entries) != 0 {
		t.Fatalf("empty environment path: %v %v", entries, err)
	}
}

func TestQEMUReapIsBoundedAndAcceptsExpectedSignal(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "sleep 30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start a process: %v", err)
	}
	vm := &qemuVM{cmd: cmd, done: make(chan struct{}), console: &consoleBuffer{max: 1024}}
	go func() {
		vm.waitErr = cmd.Wait()
		vm.exited.Store(true)
		close(vm.done)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started := time.Now()
	if err := vm.Reap(ctx); err != nil {
		t.Fatalf("planned TERM/KILL reap reported an error: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("reap was not bounded: %v", elapsed)
	}
	if vm.Running() {
		t.Fatal("reap left the guest process recorded as running")
	}
}
