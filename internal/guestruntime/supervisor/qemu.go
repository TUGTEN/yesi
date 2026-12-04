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
	descriptors, err := diskDescriptors(v.cfg, v.disk)
	if err != nil {
		return err
	}
	defer descriptors[len(descriptors)-1].Close()
	cmd := exec.Command(filepath.Join(v.cfg.Image, "bin", runnerName), v.runnerArgs()...)
	cmd.Dir = v.tmp
	cmd.Env = []string{"TMPDIR=" + v.tmp, "USE_TMPDIR=1", "QEMU_KERNEL_PARAMS=panic=1"}
	cmd.ExtraFiles = descriptors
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

// The bound app disk crosses the exec boundary as inherited descriptors, so
// QEMU never re-resolves the operator path. QEMU resolves /dev/fdset/N by access
// mode (O_ACCMODE): its block layer opens the image read-only first and then
// reopens it read-write, so the set must hold one descriptor per mode.
const (
	diskReadWriteFD = 3
	diskReadOnlyFD  = 4
	diskFDSet       = 1
)

// diskDescriptors returns what QEMU inherits for the app disk: the supervisor's
// read-write handle and a read-only descriptor of the same file.
func diskDescriptors(cfg Config, disk *os.File) ([]*os.File, error) {
	readOnly, err := openReadOnlyDisk(cfg.Disk, disk)
	if err != nil {
		return nil, err
	}
	return []*os.File{disk, readOnly}, nil
}

// openReadOnlyDisk adds the read-only descriptor of the bound disk. The reopen
// must not follow a replaced path, so the result has to be the same file the
// supervisor already holds.
func openReadOnlyDisk(path string, disk *os.File) (*os.File, error) {
	info, err := disk.Stat()
	if err != nil {
		return nil, fmt.Errorf("app disk identity is unavailable")
	}
	readOnly, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("app disk cannot be opened read-only")
	}
	opened, err := readOnly.Stat()
	if err != nil || !os.SameFile(info, opened) {
		readOnly.Close()
		return nil, fmt.Errorf("app disk changed while the guest was starting")
	}
	return readOnly, nil
}

// runnerArgs is everything the supervisor adds to the pinned runner's own QEMU
// configuration. The image owns the machine, CPU, memory, system disk and KVM,
// and adds no NIC; the supervisor adds only the bound app disk, the read-only
// handoff and the guest agent socket.
func (v *qemuVM) runnerArgs() []string {
	args := []string{"-no-user-config", "-no-reboot", "-cpu", "host", "-display", "none", "-monitor", "none", "-serial", "stdio"}
	if runtime.GOARCH == "arm64" {
		args = append(args, "-machine", "gic-version=3,its=off")
	}
	return append(args,
		"-add-fd", fmt.Sprintf("fd=%d,set=%d,opaque=yesiapp-rdwr", diskReadWriteFD, diskFDSet),
		"-add-fd", fmt.Sprintf("fd=%d,set=%d,opaque=yesiapp-rdonly", diskReadOnlyFD, diskFDSet),
		"-drive", fmt.Sprintf("file=/dev/fdset/%d,format=raw,if=none,id=yesiapp", diskFDSet),
		"-device", "virtio-blk-pci,drive=yesiapp",
		"-virtfs", "local,path="+v.handoffDir+",mount_tag="+guestruntime.GuestHandoffTag+",security_model=none,readonly=on",
		"-device", "virtio-serial-pci",
		"-chardev", "socket,id=qga,server=on,wait=off,path="+v.agentSocket,
		"-device", "virtserialport,chardev=qga,name=org.qemu.guest_agent.0",
	)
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
