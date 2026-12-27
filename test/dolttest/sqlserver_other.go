//go:build !linux

package dolttest

import "syscall"

// sqlServerSysProcAttr keeps the caller's attributes. Pdeathsig is Linux-only;
// other platforms have no equivalent signal for a test-owned server.
func sqlServerSysProcAttr(extra *syscall.SysProcAttr) *syscall.SysProcAttr {
	if extra == nil {
		return nil
	}
	attr := *extra
	return &attr
}
