package guestbuild

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// guestCommandTimeout bounds how long Wait may block after the guest was asked
// to stop. The guest image powers off on its own after a build.
const guestCommandTimeout = 5 * time.Second

// guestProcess is one running pinned image. Wait runs in the background so the
// stream receiver can observe a guest that exits early.
type guestProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

// startGuest runs the pinned runner with an empty, launcher-supplied
// environment: no PATH, home, credentials or host configuration is inherited.
func startGuest(ctx context.Context, runner string, args, env []string, dir string, console io.Writer) (*guestProcess, error) {
	cmd := exec.CommandContext(ctx, runner, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout = console
	cmd.Stderr = console
	cmd.WaitDelay = guestCommandTimeout
	cmd.SysProcAttr = guestAttributes()
	cmd.Cancel = func() error { return killGroup(cmd.Process) }
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &guestProcess{cmd: cmd, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// finished reports whether the guest exited on its own and, if so, its error.
func (p *guestProcess) finished() (bool, error) {
	select {
	case <-p.done:
		return true, p.err
	default:
		return false, nil
	}
}

// stop terminates the whole guest process group, reaps the leader and removes
// any surviving group member before a build may return.
func (p *guestProcess) stop() error {
	select {
	case <-p.done:
	default:
		_ = killGroup(p.cmd.Process)
		<-p.done
	}
	_ = killGroup(p.cmd.Process)
	return nil
}

func killGroup(process *os.Process) error {
	if process == nil || process.Pid <= 0 {
		return errors.New("no guest process")
	}
	if err := syscall.Kill(-process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// runnerArgs appends only what the launcher owns to the pinned runner's own
// QEMU configuration: the read-only source export and the two stream devices.
// The image supplies CPU, memory, disk, KVM and '-nic none'; the launcher never
// adds a writable host path, a guest network interface or an emulation fallback.
func runnerArgs(s *guestStreams, sourceDir, target string) []string {
	args := []string{
		"-no-user-config", "-no-reboot", "-cpu", "host",
		"-display", "none", "-monitor", "none", "-serial", "stdio", "-nic", "none",
	}
	if target == "aarch64-linux" {
		args = append(args, "-machine", "gic-version=3,its=off")
	}
	return append(args,
		"-virtfs", "local,path="+sourceDir+",mount_tag=yesisource,security_model=none,readonly=on",
		"-device", "virtio-serial-pci",
		"-chardev", "socket,id=export,path="+s.exportPath,
		"-device", "virtserialport,chardev=export,name="+exportPort,
		"-chardev", "socket,id=meta,path="+s.metaPath,
		"-device", "virtserialport,chardev=meta,name="+metaPort,
	)
}

// guestEnv is the complete guest environment. TMPDIR keeps the disposable disk
// image inside the launcher's private workspace.
func guestEnv(workspace string) []string {
	return []string{"TMPDIR=" + workspace, "USE_TMPDIR=1", "QEMU_KERNEL_PARAMS=earlycon"}
}
