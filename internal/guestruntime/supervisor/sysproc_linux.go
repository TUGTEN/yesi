//go:build linux

package supervisor

import "syscall"

// vmSysProcAttr puts QEMU in its own process group so the supervisor can signal
// the whole group, and makes the kernel kill it if the supervisor dies without
// running its shutdown path.
func vmSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}
