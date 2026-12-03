//go:build linux

package guestbuild

import "syscall"

// guestAttributes puts the guest in its own process group so teardown can kill
// the whole VM, and asks the kernel to kill the guest if the launcher dies. A
// killed or crashed launcher therefore cannot leave a running VM behind.
func guestAttributes() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}
