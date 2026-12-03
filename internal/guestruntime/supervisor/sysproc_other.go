//go:build !linux

package supervisor

import "syscall"

// The packaged supervisor only runs on Linux. This fallback keeps the package
// testable on a developer host without the Linux parent-death signal.
func vmSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
