package nixos_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/build"
	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/control"
	"github.com/yesi-dev/yesi/internal/linuxhost"
	"github.com/yesi-dev/yesi/internal/statedb"
)

func recoveryApp() contract.App {
	return contract.App{Slug: "notes", Repository: contract.Repository{ID: 1, InstallationID: 2, Name: "fixture/notes"},
		StagingURL: "https://notes.example.test", TargetSystem: map[string]string{"arm64": "aarch64-linux", "amd64": "x86_64-linux"}[runtime.GOARCH]}
}

type controllerConfig struct{ Root, GuestDir, Head string }

func (c controllerConfig) hostConfig(d linuxhost.GuestDriver) linuxhost.Config {
	return linuxhost.Config{Root: filepath.Join(c.Root, "runtime"), ArtifactDir: filepath.Join(c.Root, "artifacts"), App: recoveryApp(), Driver: d, VolumeID: volumeID}
}

type controllerCommand struct {
	Verb, Commit string
	Receipt      contract.Receipt
	Artifact     contract.Artifact
}

type jobState struct{ State, Operation, Location, Failure string }

type controllerResult struct {
	PID     int
	Reply   contract.Reply
	Receipt contract.Receipt
	Ready   bool
	Problem *contract.Problem
	Job     jobState
}

// The controller is a real child process: stdin is a private command pipe,
// fd 3 is the loopback listener, and fd 4 carries replies back to the test.
// No control options are added to the yesi executable or served on the route.
func TestLocalRecoveryController(t *testing.T) {
	raw := os.Getenv("YESI_RECOVERY_CHILD")
	if os.Getenv("YESI_LOCAL_STAGING") != "1" || raw == "" {
		t.Skip("only started by TestLocalStagingUpgradeRecovery")
	}
	var cfg controllerConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	app := recoveryApp()
	a := os.Getenv("YESI_NOTES_COMMIT")
	dir := filepath.Dir(os.Getenv("YESI_NOTES_SOURCE"))
	source := &archiveSource{fixtureSource: fixtureSource{revision: contract.Revision{Repository: app.Repository}}, dirs: make(map[string]string)}
	for _, sha := range []string{a, os.Getenv("YESI_NOTES_B"), os.Getenv("YESI_NOTES_C")} {
		if !contract.ValidCommit(sha) || source.dirs[sha] != "" || !filepath.IsAbs(dir) {
			t.Fatal("expected three distinct local archive commits")
		}
		source.dirs[sha] = filepath.Join(dir, sha)
	}
	if err := source.selectHead(cfg.Head); err != nil {
		t.Fatal(err)
	}
	guest := &runtimeGuest{socket: filepath.Join(cfg.GuestDir, "agent.sock"), handoff: filepath.Join(cfg.GuestDir, "handoff"), lifecycle: filepath.Join(cfg.GuestDir, "lifecycle.sock"), fixtureWrite: true, t: t}
	hostCfg := cfg.hostConfig(guest)
	builderExe := os.Getenv("YESI_BUILDER_VM")
	if !filepath.IsAbs(builderExe) {
		t.Fatal("missing pinned builder VM")
	}
	builder, err := build.NewLinux(build.LinuxConfig{Repo: app.Repository, TargetSystem: app.TargetSystem, ArtifactDir: hostCfg.ArtifactDir,
		Runner: tracedBuild{builderVM{builderExe}, filepath.Join(cfg.Root, "build-trace.jsonl")}, Timeout: 28 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	host, err := linuxhost.Open(hostCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	db, err := statedb.Open(filepath.Join(cfg.Root, "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := control.NewStaging(db, source, builder, host, app)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(3, "fixture-loopback")
	listener, err := net.FileListener(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	replies := os.NewFile(4, "fixture-replies")
	defer replies.Close()
	writer := json.NewEncoder(replies)
	reader := json.NewDecoder(os.Stdin)
	// Observe persisted state and independently probe the real writer before
	// accepting any HTTP connection. Each later routed request checks it again.
	startup := controllerResult{PID: os.Getpid()}
	startup.Receipt, err = host.Current(ctx, app, contract.Staging)
	if err == nil && startup.Receipt.Phase == contract.Active {
		started := time.Now()
		o, e := host.Probe(ctx, startup.Receipt)
		err = e
		startup.Ready = err == nil && o.Receipt == startup.Receipt && o.Ready && !o.CheckedAt.Before(started)
	}
	startup.Problem = fixtureProblem(err)
	srv := &http.Server{Handler: host, ReadHeaderTimeout: 2 * time.Second}
	go srv.Serve(listener)
	defer srv.Close()
	worker := make(chan error, 1)
	go func() { worker <- c.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-worker; err != nil {
			t.Error(err)
		}
	}()
	if err := writer.Encode(startup); err != nil {
		t.Fatal(err)
	}
	for {
		var req controllerCommand
		if err := reader.Decode(&req); err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			t.Fatal(err)
		}
		var out controllerResult
		var err error
		switch req.Verb {
		case "enroll":
			out.Reply = c.Handle(ctx, contract.Admin, contract.Request{Version: 1, Verb: contract.Enroll, Repo: app.Repository.Name})
		case "enqueue":
			err = source.selectHead(req.Commit)
			if err == nil {
				err = c.Enqueue(ctx, contract.Event{DeliveryID: "local-" + req.Commit, Kind: contract.Push, RepoID: app.Repository.ID,
					InstallationID: app.Repository.InstallationID, Ref: "refs/heads/main", Commit: req.Commit})
			}
		case "wait-build", "wait-ready":
			r := contract.Request{Version: 1, Verb: contract.WaitBuild, App: app.Slug, Commit: req.Commit, TimeoutMS: (29 * time.Minute).Milliseconds()}
			if req.Verb == "wait-ready" {
				r.Verb, r.Env, r.TimeoutMS = contract.WaitReady, contract.Staging, (3 * time.Minute).Milliseconds()
			}
			out.Reply = c.Handle(ctx, contract.Observe, r)
		case "status":
			out.Reply = c.Handle(ctx, contract.Observe, contract.Request{Version: 1, Verb: contract.Status, App: app.Slug})
		case "job":
			err = db.QueryRowContext(ctx, `SELECT state,operation,location,failure FROM jobs WHERE commit_sha=?`, req.Commit).
				Scan(&out.Job.State, &out.Job.Operation, &out.Job.Location, &out.Job.Failure)
		case "stop":
			err = host.StopForReattach(ctx, req.Receipt)
		case "reattach":
			err = host.Reattach(ctx, req.Artifact)
		default:
			err = fmt.Errorf("unknown test command")
		}
		out.Problem = fixtureProblem(err)
		if err := writer.Encode(out); err != nil {
			t.Fatal(err)
		}
	}
}

func fixtureProblem(err error) *contract.Problem {
	if err == nil {
		return nil
	}
	var p *contract.Problem
	if errors.As(err, &p) {
		return p
	}
	return &contract.Problem{Reason: contract.InternalError, Message: err.Error()}
}

type buildTrace struct{ Event, Detail string }

type tracedBuild struct {
	builderVM
	trace string
}

func (b tracedBuild) Run(ctx context.Context, job build.GuestJob) (build.GuestResult, error) {
	f, err := os.OpenFile(b.trace, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return build.GuestResult{}, err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	if err := enc.Encode(buildTrace{Event: "builder-start"}); err != nil {
		return build.GuestResult{}, err
	}
	r, err := b.builderVM.Run(ctx, job)
	end := buildTrace{Event: "builder-reaped", Detail: r.Root}
	if err != nil {
		end.Detail = err.Error()
	}
	return r, errors.Join(err, enc.Encode(end), f.Sync())
}

type controllerProcess struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	pipe    *os.File
	request *json.Encoder
	reply   *json.Decoder
}

func startController(t *testing.T, ctx context.Context, listener *net.TCPListener, cfg controllerConfig) (*controllerProcess, controllerResult) {
	t.Helper()
	exe, err := os.Executable()
	mustOK(t, err)
	route, err := listener.File()
	mustOK(t, err)
	defer route.Close()
	read, write, err := os.Pipe()
	mustOK(t, err)
	defer write.Close()
	data, err := json.Marshal(cfg)
	mustOK(t, err)
	cmd := exec.CommandContext(ctx, exe, "-test.v", "-test.run=^TestLocalRecoveryController$", "-test.timeout=94m")
	cmd.Env = append(os.Environ(), "YESI_RECOVERY_CHILD="+string(data))
	cmd.ExtraFiles = []*os.File{route, write}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	stdin, err := cmd.StdinPipe()
	mustOK(t, err)
	if err := cmd.Start(); err != nil {
		stdin.Close()
		read.Close()
		t.Fatal(err)
	}
	write.Close()
	p := &controllerProcess{cmd, stdin, read, json.NewEncoder(stdin), json.NewDecoder(read)}
	t.Cleanup(func() {
		if p.cmd != nil {
			if err := p.finish(); err != nil {
				t.Errorf("controller cleanup: %v", err)
			}
			assertWriterLease(t, cfg, false)
		}
	})
	var startup controllerResult
	mustOK(t, p.reply.Decode(&startup))
	if startup.PID != cmd.Process.Pid {
		t.Fatalf("wrong controller process: %+v", startup)
	}
	assertWriterLease(t, cfg, true)
	return p, startup
}

func (p *controllerProcess) call(t *testing.T, c controllerCommand) controllerResult {
	t.Helper()
	mustOK(t, p.request.Encode(c))
	var out controllerResult
	mustOK(t, p.reply.Decode(&out))
	return out
}

func (p *controllerProcess) stop(t *testing.T, cfg controllerConfig) {
	t.Helper()
	mustOK(t, p.finish())
	assertWriterLease(t, cfg, false)
}

func (p *controllerProcess) finish() error {
	closeErr := p.stdin.Close()
	done := make(chan error, 1)
	go func() { done <- p.cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-time.After(15 * time.Second):
		p.cmd.Process.Kill()
		err = fmt.Errorf("controller did not stop: %v", <-done)
	}
	p.cmd = nil
	return errors.Join(closeErr, err, p.pipe.Close())
}

func assertWriterLease(t *testing.T, cfg controllerConfig, held bool) {
	t.Helper()
	h, err := linuxhost.Open(cfg.hostConfig(nil))
	if h != nil {
		defer h.Close()
	}
	if held {
		if err == nil || !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Errorf("controller writer lease was not held: %v", err)
		}
	} else if err != nil {
		t.Errorf("controller writer lease not released: %v", err)
	}
}
