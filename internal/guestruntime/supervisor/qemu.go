package supervisor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/yesi-dev/yesi/internal/guestruntime"
)

// vmControl is the supervisor's only handle on guest lifetime. Tests replace it
// with a fake guest; the packaged implementation is qemuVM.
type vmControl interface {
	Start(ctx context.Context) error
	Exec(ctx context.Context, op string, maxOutput int64) (guestruntime.Operation, error)
	Reap(ctx context.Context) error
	Running() bool
	ConsoleTail() string
}

type qemuVM struct {
	cfg                     Config
	meta                    imageMeta
	disk                    *os.File
	handoffDir, agentSocket string
	tmp                     string
	agent                   *guestruntime.AgentClient

	mu      sync.Mutex
	cmd     *exec.Cmd
	done    chan struct{}
	waitErr error
	exited  atomic.Bool
	console *consoleBuffer
}

func newQEMU(cfg Config, meta imageMeta, disk *os.File, handoffDir, agentSocket, tmp string) *qemuVM {
	return &qemuVM{
		cfg: cfg, meta: meta, disk: disk, handoffDir: handoffDir, agentSocket: agentSocket, tmp: tmp,
		agent: guestruntime.NewAgentClient(agentSocket), console: &consoleBuffer{max: 32 << 10},
	}
}

func (v *qemuVM) Start(ctx context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.cmd != nil {
		return fmt.Errorf("guest already started")
	}
	if err := os.Remove(v.agentSocket); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("cannot clear the guest agent socket")
	}
	args := []string{"-no-user-config", "-no-reboot", "-cpu", "host", "-display", "none", "-monitor", "none", "-serial", "stdio"}
	if runtime.GOARCH == "arm64" {
		args = append(args, "-machine", "gic-version=3,its=off")
	}
	args = append(args,
		// The disk is opened by the supervisor and passed as an inherited fd, so
		// QEMU never re-resolves the operator path.
		"-add-fd", "fd=3,set=1,opaque=yesiapp",
		"-drive", "file=/dev/fdset/1,format=raw,if=none,id=yesiapp",
		"-device", "virtio-blk-pci,drive=yesiapp",
		"-virtfs", "local,path="+v.handoffDir+",mount_tag="+guestruntime.GuestHandoffTag+",security_model=none,readonly=on",
		"-device", "virtio-serial-pci",
		"-chardev", "socket,id=qga,server=on,wait=off,path="+v.agentSocket,
		"-device", "virtserialport,chardev=qga,name=org.qemu.guest_agent.0",
	)
	cmd := exec.Command(filepath.Join(v.cfg.Image, "bin", runnerName), args...)
	cmd.Dir = v.tmp
	cmd.Env = []string{"TMPDIR=" + v.tmp, "USE_TMPDIR=1", "QEMU_KERNEL_PARAMS=panic=1"}
	cmd.ExtraFiles = []*os.File{v.disk}
	cmd.Stdout, cmd.Stderr = v.console, v.console
	cmd.SysProcAttr = vmSysProcAttr()
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	v.cmd = cmd
	v.done = make(chan struct{})
	go func() {
		v.waitErr = cmd.Wait()
		v.exited.Store(true)
		close(v.done)
	}()
	for {
		ping, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := v.agent.Ping(ping)
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-v.done:
			return fmt.Errorf("guest exited before the agent was available: %v: %s", v.waitErr, v.console.Tail())
		case <-ctx.Done():
			return fmt.Errorf("guest did not become available: %w: %s", ctx.Err(), v.console.Tail())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (v *qemuVM) Exec(ctx context.Context, op string, maxOutput int64) (guestruntime.Operation, error) {
	return v.agent.Exec(ctx, v.meta.Agent, []string{"agent", op, v.cfg.VolumeID}, maxOutput)
}

func (v *qemuVM) Running() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.cmd != nil && !v.exited.Load()
}

func (v *qemuVM) ConsoleTail() string { return v.console.Tail() }

// Reap stops QEMU with a bounded TERM/KILL sequence. A signal the supervisor
// sent itself is the expected result of a planned reap, not a failure; an
// already-crashed guest or a process that refuses to die is reported. The
// supervisor owns the disk file and closes it exactly once, after Reap.
func (v *qemuVM) Reap(ctx context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.cmd == nil {
		return nil
	}
	pid := v.cmd.Process.Pid
	signalled := false
	if !v.exited.Load() {
		signalled = true
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		if !v.waitDone(ctx, 20*time.Second) {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			if !v.waitDone(ctx, 10*time.Second) {
				return fmt.Errorf("guest process did not exit after SIGKILL")
			}
		}
	}
	if !v.exited.Load() {
		return fmt.Errorf("guest process was not reaped")
	}
	err := v.waitErr
	v.cmd = nil
	if signalled {
		if exit, ok := err.(*exec.ExitError); ok {
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				err = nil
			}
		}
	}
	return err
}

func (v *qemuVM) waitDone(ctx context.Context, limit time.Duration) bool {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-v.done:
		return true
	case <-ctx.Done():
		select {
		case <-v.done:
			return true
		default:
			return false
		}
	case <-timer.C:
		return false
	}
}

type consoleBuffer struct {
	mu   sync.Mutex
	data []byte
	max  int
}

func (b *consoleBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if len(b.data) > b.max {
		b.data = append([]byte(nil), b.data[len(b.data)-b.max:]...)
	}
	return len(p), nil
}

func (b *consoleBuffer) Tail() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}
