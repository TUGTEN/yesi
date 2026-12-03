package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/maintenance"
	"github.com/yesi-dev/yesi/internal/transport"
)

// shortStateDir keeps the maintenance socket inside the platform path limit.
func shortStateDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "yesi-state-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

type fakeController struct {
	mu         sync.Mutex
	stops      int
	reattaches int
	err        error
}

func (f *fakeController) Handle(context.Context, contract.Grant, contract.Request) contract.Reply {
	return contract.Failure(contract.InvalidRequest, "not a control endpoint")
}
func (f *fakeController) Run(context.Context) error                     { return nil }
func (f *fakeController) Enqueue(context.Context, contract.Event) error { return nil }

func (f *fakeController) PlannedStop(context.Context) (contract.Receipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return contract.Receipt{}, f.err
	}
	f.stops++
	return runtimeReceipt(), nil
}

func (f *fakeController) PlannedReattach(context.Context) (contract.Receipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return contract.Receipt{}, f.err
	}
	f.reattaches++
	return runtimeReceipt(), nil
}

func (f *fakeController) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stops, f.reattaches
}

// plainController has no runtime seam, so the operator socket must stay off.
type plainController struct{}

func (*plainController) Handle(context.Context, contract.Grant, contract.Request) contract.Reply {
	return contract.Failure(contract.InvalidRequest, "not a control endpoint")
}
func (*plainController) Run(context.Context) error                     { return nil }
func (*plainController) Enqueue(context.Context, contract.Event) error { return nil }

func runtimeReceipt() contract.Receipt {
	return contract.Receipt{OperationID: "job-7", App: "notes", Env: contract.Staging,
		Commit: strings.Repeat("b", 40), Digest: "sha256:" + strings.Repeat("c", 64), Generation: 2, Phase: contract.Active}
}

func serveOperator(t *testing.T, cfg linuxConfig, controller devController) string {
	t.Helper()
	listener, runtime, err := openMaintenanceListener(cfg, controller)
	if err != nil {
		t.Fatal(err)
	}
	if listener == nil || runtime == nil {
		t.Fatal("maintenance socket was not enabled")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- maintenance.Serve(ctx, listener, runtime) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("maintenance server: %v", err)
		}
	})
	return filepath.Join(cfg.StateDir, maintenance.SocketName)
}

func TestRuntimeCommandRequiresOnlyAStateDirectory(t *testing.T) {
	for _, args := range [][]string{
		{"runtime-stop"},
		{"runtime-reattach"},
		{"runtime-stop", "--state-dir", "relative/state"},
		{"runtime-stop", "--state-dir", "/tmp/state", "extra"},
		{"runtime-reattach", "--socket", "/tmp/control.sock", "--state-dir", "/tmp/state"},
		{"runtime-stop", "--state-dir", "/tmp/state", "--receipt", "job-7"},
	} {
		if err := run(t.Context(), args, &bytes.Buffer{}); err == nil {
			t.Fatalf("%v was accepted", args)
		}
	}
}

func TestRuntimeStopAndReattachReachThePrivateSocket(t *testing.T) {
	dir := shortStateDir(t)
	controller := &fakeController{}
	serveOperator(t, linuxConfig{StateDir: dir, GuestVolumeID: "notes-volume"}, controller)
	info, err := os.Lstat(filepath.Join(dir, maintenance.SocketName))
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		t.Fatalf("maintenance socket is not private: %v (%v)", info, err)
	}
	for _, tc := range []struct {
		command, prefix string
		stops, reattach int
	}{
		{"runtime-stop", "stop notes/staging", 1, 0},
		{"runtime-reattach", "reattach notes/staging", 1, 1},
	} {
		var out bytes.Buffer
		if err := run(t.Context(), []string{tc.command, "--state-dir", dir}, &out); err != nil {
			t.Fatalf("%s: %v", tc.command, err)
		}
		line := out.String()
		if !strings.HasPrefix(line, tc.prefix) || !strings.Contains(line, "generation=2") || !strings.Contains(line, "operation=job-7") {
			t.Fatalf("%s output: %q", tc.command, line)
		}
		if strings.Contains(line, "/tmp") || strings.Contains(line, "artifacts") {
			t.Fatalf("%s leaked a local path: %q", tc.command, line)
		}
		if stops, reattaches := controller.counts(); stops != tc.stops || reattaches != tc.reattach {
			t.Fatalf("%s reached the runtime %d/%d times", tc.command, stops, reattaches)
		}
	}
}

func TestRuntimeCommandReportsRefusal(t *testing.T) {
	dir := shortStateDir(t)
	controller := &fakeController{err: &contract.Problem{Reason: contract.Blocked, Message: "the deployment queue is not idle"}}
	serveOperator(t, linuxConfig{StateDir: dir, GuestVolumeID: "notes-volume"}, controller)
	var out bytes.Buffer
	err := run(t.Context(), []string{"runtime-stop", "--state-dir", dir}, &out)
	if err == nil || !strings.Contains(err.Error(), "refused (blocked): the deployment queue is not idle") {
		t.Fatalf("wrong refusal: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("a refused action printed a receipt: %q", out.String())
	}
}

func TestMaintenanceSocketDisabledWithoutGuestPolicy(t *testing.T) {
	dir := shortStateDir(t)
	listener, runtime, err := openMaintenanceListener(linuxConfig{StateDir: dir}, &fakeController{})
	if listener != nil || runtime != nil || err != nil {
		t.Fatalf("maintenance socket enabled without an authorized guest: %v %v %v", listener, runtime, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, maintenance.SocketName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a socket was created without an authorized guest: %v", err)
	}
	var out bytes.Buffer
	if err := run(t.Context(), []string{"runtime-stop", "--state-dir", dir}, &out); err == nil ||
		!strings.Contains(err.Error(), "cannot reach the private maintenance socket") {
		t.Fatalf("wrong disabled-service error: %v", err)
	}
}

func TestMaintenanceSocketRequiresTheRuntimeSeam(t *testing.T) {
	dir := shortStateDir(t)
	plain := &plainController{}
	listener, runtime, err := openMaintenanceListener(linuxConfig{StateDir: dir, GuestVolumeID: "notes-volume"}, plain)
	if listener != nil || runtime != nil || err == nil {
		t.Fatalf("maintenance socket accepted a composition without the runtime seam: %v %v %v", listener, runtime, err)
	}
}

func TestControlBridgeCannotUseTheMaintenanceSocket(t *testing.T) {
	dir := shortStateDir(t)
	controller := &fakeController{}
	socket := serveOperator(t, linuxConfig{StateDir: dir, GuestVolumeID: "notes-volume"}, controller)
	var out bytes.Buffer
	if err := transport.Bridge(t.Context(), socket, strings.NewReader(`{"version":1,"verb":"status","app":"notes"}`), &out); err == nil {
		t.Fatalf("the control bridge served a request from the maintenance socket: %q", out.String())
	}
	if stops, reattaches := controller.counts(); stops != 0 || reattaches != 0 {
		t.Fatalf("the control bridge reached the runtime: %d/%d", stops, reattaches)
	}
}
