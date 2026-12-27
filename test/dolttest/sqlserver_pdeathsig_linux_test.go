//go:build linux

package dolttest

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

// TestStartSQLServerChildDiesWithKilledTestProcess pins that a test-owned
// sql-server does not outlive a test process that is killed without running
// any cleanup. The harness starts a stand-in server through StartSQLServer,
// reports its pid, and blocks; the parent kills the harness with SIGKILL and
// checks the server is gone.
func TestStartSQLServerChildDiesWithKilledTestProcess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "server.pid")
	cmd := exec.Command(exe, "-test.run=^TestStartSQLServerKilledTestProcessHarness$", "--")
	cmd.Env = append(bazeltest.HelperProcessEnv(os.Environ()),
		"GC_DOLTTEST_KILL_HARNESS=1",
		"GC_DOLTTEST_KILL_DIR="+dir,
		"GC_DOLTTEST_KILL_PIDFILE="+pidFile,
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

	pid := waitForPidFile(t, pidFile, done, &out)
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
	t.Fatalf("server pid %d still alive 5s after its test process was killed", pid)
}

func waitForPidFile(t *testing.T, pidFile string, done <-chan error, out *bytes.Buffer) int {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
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
			t.Fatalf("harness exited before reporting its server pid: %v\n%s", err, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("harness did not report its server pid within 30s:\n%s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestStartSQLServerKilledTestProcessHarness is the re-exec target above. It
// starts a sleeping stand-in through StartSQLServer and reports its pid.
func TestStartSQLServerKilledTestProcessHarness(t *testing.T) {
	if os.Getenv("GC_DOLTTEST_KILL_HARNESS") != "1" {
		t.Skip("harness process")
	}
	dir := os.Getenv("GC_DOLTTEST_KILL_DIR")
	pidFile := os.Getenv("GC_DOLTTEST_KILL_PIDFILE")
	if dir == "" || pidFile == "" {
		t.Fatal("GC_DOLTTEST_KILL_DIR and GC_DOLTTEST_KILL_PIDFILE must be set")
	}
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatalf("looking up sleep: %v", err)
	}
	// The stand-in listens on nothing; report its pid as the listener so
	// StartSQLServer returns the running child.
	useListenerPID(t, func(_ int, candidates ...int) (int, bool) {
		return candidates[0], true
	})
	srv := StartSQLServer(t, SQLServerSpec{
		Dolt:    sleep,
		Args:    func(int) []string { return []string{"300"} },
		LogPath: filepath.Join(dir, "sql-server.log"),
	})
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(srv.PID)), 0o600); err != nil {
		t.Fatalf("write pidfile: %v", err)
	}
	for {
		time.Sleep(time.Hour)
	}
}
