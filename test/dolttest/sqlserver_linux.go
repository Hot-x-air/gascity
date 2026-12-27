//go:build linux

package dolttest

import "syscall"

// sqlServerSysProcAttr returns the process attributes for a test-owned
// sql-server. Pdeathsig is kernel-enforced: it fires however the test process
// ends, including a SIGKILL from a timeout or an interrupted run that runs no
// t.Cleanup, so the server does not outlive the run that started it. Caller
// attributes are kept (for a caller that also leads or isolates the process
// group).
func sqlServerSysProcAttr(extra *syscall.SysProcAttr) *syscall.SysProcAttr {
	attr := &syscall.SysProcAttr{}
	if extra != nil {
		*attr = *extra
	}
	attr.Pdeathsig = syscall.SIGKILL
	return attr
}
