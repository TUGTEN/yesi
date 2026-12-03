//go:build !linux

package guestbuild

import "syscall"

// guestAttributes isolates the guest in its own process group. Only the Linux
// deployment can start the pinned image; other systems run unit tests.
func guestAttributes() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
