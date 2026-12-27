//go:build (integration || dolt_integration) && linux

package dolt_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/bazeltest"
)

// TestCompactRealDoltKilledRunLeavesNoServer pins that a killed real-Dolt
// compactor test run leaves no dolt sql-server behind. A harness copy of this
// test binary starts the same managed server the compactor tests use, reports
// its pid, then blocks; the parent kills the harness with SIGKILL (no defer,
// t.Cleanup or signal handler runs) and checks the server dies with it.
func TestCompactRealDoltKilledRunLeavesNoServer(t *testing.T) {
	if _, err := exec.LookPath("dolt"); err != nil {
		t.Skipf("dolt not found: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "dolt.pid")
	dataDir := filepath.Join(dir, "data")
	cmd := exec.Command(exe, "-test.run=^TestCompactRealDoltKilledRunHarness$", "--")
	cmd.Env = append(bazeltest.HelperProcessEnv(os.Environ()),
		"GC_COMPACT_KILL_HARNESS=1",
		"GC_COMPACT_KILL_DATADIR="+dataDir,
		"GC_COMPACT_KILL_PIDFILE="+pidFile,
	)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start harness: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	pid := waitForCompactPidFile(t, pidFile, done, &out)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill harness: %v", err)
	}
	<-done

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL) // never leak the reproduction
	t.Fatalf("dolt sql-server pid %d still alive 5s after the compactor test process was killed", pid)
}

func waitForCompactPidFile(t *testing.T, pidFile string, done <-chan error, out *bytes.Buffer) int {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		data, err := os.ReadFile(pidFile)
		if err == nil && len(data) > 0 {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
			if parseErr != nil {
				t.Fatalf("parse pidfile %q: %v", data, parseErr)
			}
			return pid
		}
		select {
		case err := <-done:
			t.Fatalf("harness exited before reporting its dolt server: %v\n%s", err, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("harness did not report its dolt server within 60s:\n%s", out.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// TestCompactRealDoltKilledRunHarness is the re-exec target above. It starts
// the managed server the real-Dolt compactor tests use and blocks until the
// parent kills it.
func TestCompactRealDoltKilledRunHarness(t *testing.T) {
	if os.Getenv("GC_COMPACT_KILL_HARNESS") != "1" {
		t.Skip("harness process")
	}
	dataDir := os.Getenv("GC_COMPACT_KILL_DATADIR")
	pidFile := os.Getenv("GC_COMPACT_KILL_PIDFILE")
	if dataDir == "" || pidFile == "" {
		t.Fatal("GC_COMPACT_KILL_DATADIR and GC_COMPACT_KILL_PIDFILE must be set")
	}
	doltPath, err := exec.LookPath("dolt")
	if err != nil {
		t.Fatalf("dolt not found: %v", err)
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir data dir: %v", err)
	}
	_, pid := startRealDoltServerForCompactTest(t, doltPath, dataDir)
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(pid)), 0o600); err != nil {
		t.Fatalf("write pidfile: %v", err)
	}
	for {
		time.Sleep(time.Hour)
	}
}
