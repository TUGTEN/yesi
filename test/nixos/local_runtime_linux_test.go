package nixos_test

import (
	"bufio"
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
	"sync"
	"testing"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/linuxhost"
)

// The fixture's virtual block device is provisioned once, separately from Boot.
const volumeID = "db78badf-7fe7-402b-8cb0-48ccdb29db3e"

type runtimeVM struct {
	executable, dir, volume string
	disk                    os.FileInfo
	stop                    context.CancelFunc
	done                    chan error
	console                 limitedConsole
	*runtimeGuest
}

type runtimeGuest struct {
	handoff, socket, lifecycle string
	fixtureWrite               bool
	t                          *testing.T
}

func newRuntimeVM(ctx context.Context, t *testing.T, executable, mkfs string) (*runtimeVM, error) {
	dir, err := os.MkdirTemp("", "yesi-runtime-")
	if err != nil {
		return nil, err
	}
	v := &runtimeVM{executable: executable, dir: dir, volume: filepath.Join(dir, "notes.ext4"),
		runtimeGuest: &runtimeGuest{handoff: filepath.Join(dir, "handoff"), socket: filepath.Join(dir, "agent.sock"), t: t}}
	t.Cleanup(func() { v.Close(); os.RemoveAll(dir) })
	if err := os.Mkdir(v.handoff, 0700); err != nil {
		return nil, err
	}
	disk, err := os.OpenFile(v.volume, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(disk.Truncate(96<<20), disk.Close()); err != nil {
		return nil, err
	}
	if b, err := exec.CommandContext(ctx, mkfs, "-q", "-U", volumeID, v.volume).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("provision notes volume: %w: %s", err, b)
	}
	v.disk, err = os.Lstat(v.volume)
	if err != nil {
		return nil, err
	}
	return v, nil
}

func (v *runtimeVM) Boot(ctx context.Context) error {
	if v.done != nil {
		return fmt.Errorf("runtime already booted")
	}
	if info, err := os.Lstat(v.volume); err != nil || !info.Mode().IsRegular() || !os.SameFile(v.disk, info) {
		return fmt.Errorf("authorized notes volume missing or replaced")
	}
	if err := os.Remove(v.socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	boot, err := os.MkdirTemp(v.dir, "boot-")
	if err != nil {
		return err
	}
	v.console = nil
	lifetime, stop := context.WithCancel(context.Background())
	v.stop = stop
	cmd := vmCommand(lifetime, v.executable, boot,
		"-drive", "file="+v.volume+",format=raw,if=none,id=notes",
		"-device", "virtio-blk-pci,drive=notes",
		"-virtfs", "local,path="+v.handoff+",mount_tag=yesihandoff,security_model=none,readonly=on",
		"-device", "virtio-serial-pci", "-chardev", "socket,id=qga,server=on,wait=off,path="+v.socket,
		"-device", "virtserialport,chardev=qga,name=org.qemu.guest_agent.0")
	var output io.Writer = &v.console
	if os.Getenv("YESI_VM_CONSOLE") == "1" {
		output = io.MultiWriter(output, os.Stderr)
	}
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		stop()
		return err
	}
	v.done = make(chan error, 1)
	go func() { v.done <- cmd.Wait() }()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for ctx.Err() == nil {
		probe, cancel := context.WithTimeout(ctx, time.Second)
		err := v.withAgent(probe, func(a agent) error { return a.call("guest-ping", nil, nil) })
		cancel()
		if err == nil {
			return nil
		}
		select {
		case err := <-v.done:
			v.done = nil
			v.t.Logf("runtime exited before becoming available: %v\n%s", err, v.console)
			return fmt.Errorf("runtime did not boot")
		case <-time.After(200 * time.Millisecond):
		}
	}
	v.Close()
	v.t.Logf("runtime boot timed out:\n%s", v.console)
	return ctx.Err()
}

func (v *runtimeGuest) Inspect(ctx context.Context) (linuxhost.GuestReport, error) {
	var report linuxhost.GuestReport
	b, err := v.run(ctx, "inspect")
	if err == nil {
		err = json.Unmarshal(b, &report)
	}
	return report, err
}

func (v *runtimeGuest) Prepare(ctx context.Context, previous, r contract.Receipt, a contract.Artifact, root string) error {
	return v.transfer(ctx, "prepare", previous, r, a, root)
}

func (v *runtimeGuest) transfer(ctx context.Context, op string, previous, r contract.Receipt, a contract.Artifact, root string) error {
	if err := os.Link(a.Location, filepath.Join(v.handoff, "export")); err != nil {
		return err
	}
	defer os.Remove(filepath.Join(v.handoff, "export"))
	b, err := json.Marshal(struct {
		Receipt      contract.Receipt `json:"receipt"`
		Previous     contract.Receipt `json:"previous"`
		FixtureWrite bool             `json:"fixture_write"`
		Root         string           `json:"root"`
		Entrypoint   string           `json:"entrypoint"`
	}{r, previous, v.fixtureWrite, root, a.Manifest.Entrypoint})
	if err != nil {
		return err
	}
	path := filepath.Join(v.handoff, "job.json")
	if err := os.WriteFile(path, b, 0400); err != nil {
		return err
	}
	defer os.Remove(path)
	_, err = v.run(ctx, op)
	return err
}

func (v *runtimeGuest) Confirm(ctx context.Context) error {
	_, err := v.run(ctx, "confirm")
	return err
}

func (v *runtimeGuest) Abort(ctx context.Context) error {
	_, err := v.run(ctx, "abort")
	return err
}

// Curl in the guest obtains the response from the real app on guest loopback.
func (v *runtimeGuest) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	op, status := "version", http.StatusOK
	switch {
	case r.URL.RawQuery != "":
		http.NotFound(w, r)
		return
	case r.Method == http.MethodGet && r.URL.Path == "/version":
	case v.fixtureWrite && r.URL.Path == "/notes" && (r.Method == http.MethodGet || r.Method == http.MethodPost):
		u, p, ok := r.BasicAuth()
		if !ok || u != "fixture" || p != "local-test-only" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		op = "notes"
		if r.Method == http.MethodPost {
			if r.ContentLength != 0 {
				http.Error(w, "unexpected request body", http.StatusBadRequest)
				return
			}
			op, status = "write-note", http.StatusCreated
		}
	default:
		http.NotFound(w, r)
		return
	}
	b, err := v.run(r.Context(), op)
	if err != nil {
		http.Error(w, "runtime unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func (v *runtimeVM) Close() error {
	if v.stop != nil {
		v.stop()
	}
	if v.done != nil {
		<-v.done
		v.done = nil
	}
	return nil
}

func (v *runtimeGuest) Close() error { return nil } // Detach; the test owns QEMU.

func (v *runtimeGuest) Boot(ctx context.Context) error { return v.lifecycleCall(ctx, "boot") }
func (v *runtimeGuest) Stop(ctx context.Context) error { return v.lifecycleCall(ctx, "stop") }
func (v *runtimeGuest) Resume(ctx context.Context, r contract.Receipt, a contract.Artifact, root string) error {
	return v.transfer(ctx, "resume", contract.Receipt{}, r, a, root)
}

func (v *runtimeGuest) lifecycleCall(ctx context.Context, op string) error {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", v.lifecycle)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Minute}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://fixture/"+op, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return fmt.Errorf("fixture %s: %s", op, b)
	}
	return nil
}

// The controller can request lifecycle actions on just this VM, not run QEMU
// itself. A successful stop reply means the owner has reaped it.
type vmLifecycle struct {
	mu                     sync.Mutex
	vm                     *runtimeVM
	bootRequests, launches int
}

func (v *runtimeVM) serveLifecycle(t *testing.T) *vmLifecycle {
	t.Helper()
	v.lifecycle = filepath.Join(v.dir, "lifecycle.sock")
	listener, err := net.Listen("unix", v.lifecycle)
	if err != nil {
		t.Fatal(err)
	}
	l := &vmLifecycle{vm: v}
	srv := &http.Server{Handler: l, ReadHeaderTimeout: 2 * time.Second}
	go srv.Serve(listener)
	t.Cleanup(func() {
		srv.Close()
		l.mu.Lock()
		defer l.mu.Unlock()
		v.Close()
		if v.done != nil {
			t.Error("runtime not reaped at cleanup")
		}
	})
	return l
}

func (l *vmLifecycle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	v := l.vm
	var err error
	switch r.URL.Path {
	case "/boot":
		l.bootRequests++
		err = v.Boot(r.Context())
		if err == nil {
			l.launches++
		}
	case "/stop":
		if _, err = v.run(r.Context(), "stop"); err == nil {
			err = v.Close()
		}
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		v.t.Logf("VM owner %s: %v", r.URL.Path, err)
		http.Error(w, "fixture lifecycle action failed", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (l *vmLifecycle) counts() (requests, launches int, running bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bootRequests, l.launches, l.vm.done != nil
}
func (v *runtimeGuest) run(ctx context.Context, op string) ([]byte, error) {
	duration := 4 * time.Second
	switch op {
	case "prepare":
		duration = 2 * time.Minute
	case "resume":
		// A replacement has an empty guest store and must import the full export.
		duration = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
	var data []byte
	err := v.withAgent(ctx, func(a agent) error {
		var result struct{ PID int }
		if err := a.call("guest-exec", map[string]any{
			"path": "/run/current-system/sw/bin/yesi-local-runtime", "arg": []string{op, volumeID}, "capture-output": true,
		}, &result); err != nil {
			return err
		}
		for {
			var status struct {
				Exited    bool
				ExitCode  *int
				OutData   []byte `json:"out-data"`
				ErrData   []byte `json:"err-data"`
				Truncated bool   `json:"out-truncated"`
			}
			if err := a.call("guest-exec-status", map[string]any{"pid": result.PID}, &status); err != nil {
				return err
			}
			if status.Exited {
				if status.ExitCode == nil || *status.ExitCode != 0 || status.Truncated {
					return fmt.Errorf("guest %s failed: %s", op, status.ErrData)
				}
				data = status.OutData
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(75 * time.Millisecond):
			}
		}
	})
	if err != nil {
		v.t.Logf("runtime %s: %v", op, err)
	}
	return data, err
}

type agent struct {
	enc *json.Encoder
	dec *json.Decoder
}

func (v *runtimeGuest) withAgent(ctx context.Context, fn func(agent) error) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", v.socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	// A QGA virtio stream can retain partial or delayed output after a host
	// connection times out. Discard it until our delimited sync reply arrives.
	r := bufio.NewReader(io.LimitReader(conn, 256<<10))
	enc := json.NewEncoder(conn)
	token := time.Now().UnixNano()
	if _, err := conn.Write([]byte{0xff}); err != nil {
		return err
	}
	if err := enc.Encode(map[string]any{"execute": "guest-sync-delimited", "arguments": map[string]int64{"id": token}}); err != nil {
		return err
	}
	for {
		if _, err := r.ReadBytes(0xff); err != nil {
			return err
		}
		line, err := r.ReadBytes('\n')
		if err != nil {
			return err
		}
		var reply struct{ Return int64 }
		if json.Unmarshal(line, &reply) == nil && reply.Return == token {
			return fn(agent{enc, json.NewDecoder(r)})
		}
	}
}

func (a agent) call(command string, args map[string]any, result any) error {
	if err := a.enc.Encode(struct {
		Execute   string         `json:"execute"`
		Arguments map[string]any `json:"arguments,omitempty"`
	}{command, args}); err != nil {
		return err
	}
	var reply struct {
		Return json.RawMessage
		Error  *struct{ Desc string }
	}
	if err := a.dec.Decode(&reply); err != nil {
		return err
	}
	if reply.Error != nil {
		return fmt.Errorf("guest agent %s: %s", command, reply.Error.Desc)
	}
	if result != nil {
		return json.Unmarshal(reply.Return, result)
	}
	if len(reply.Return) == 0 {
		return fmt.Errorf("guest agent %s missing reply", command)
	}
	return nil
}
