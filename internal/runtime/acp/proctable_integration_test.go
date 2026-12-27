//go:build integration && linux

package acp

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/testutil"
)

// childPIDs returns pid's direct children from procfs.
func childPIDs(t *testing.T, pid int) []int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "task", strconv.Itoa(pid), "children"))
	if err != nil {
		t.Fatalf("read children of %d: %v", pid, err)
	}
	var out []int
	for _, field := range strings.Fields(string(data)) {
		child, err := strconv.Atoi(field)
		if err != nil {
			t.Fatalf("parse child pid %q: %v", field, err)
		}
		out = append(out, child)
	}
	return out
}

// TestACPOrphanReapedAfterProviderRestart runs the real fakeacp agent through
// the production (seam-backed) provider, drops the provider's in-process state
// and control-socket listener the way a supervisor death does, and proves a fresh provider on the same
// state directory reports the surviving runtime as an untracked orphan and
// terminates its whole process group.
func TestACPOrphanReapedAfterProviderRestart(t *testing.T) {
	var fixture acpConformanceFixture
	if err := prepareACPConformanceFixture(t, &fixture); err != nil {
		t.Fatal(err)
	}
	raw := NewProviderWithDir(fixture.dir, Config{})
	name := testName()
	sessionID := "sid-" + name
	city := t.TempDir()
	// Keep the shell as the group leader, with fakeacp as its child. Whether
	// `sh -c <one command>` execs the command or forks it depends on the shell
	// (bash execs; the CI runner's sh left a child), so pin the shape that has a
	// group member besides the leader. The handshake proves fakeacp is running.
	if err := seamBack(raw).Start(context.Background(), name, runtime.Config{
		Command: runtime.ShellQuote(fixture.command) + "; exit $?",
		WorkDir: t.TempDir(),
		Env:     map[string]string{"GC_SESSION_ID": sessionID, "GC_CITY_PATH": city},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = raw.Stop(name) })

	raw.mu.Lock()
	leaderPID := raw.conns[name].cmd.Process.Pid
	raw.mu.Unlock()
	children := childPIDs(t, leaderPID)
	if len(children) == 0 {
		t.Fatalf("shell pid %d has no fakeacp child to check", leaderPID)
	}
	pids := append([]int{leaderPID}, children...)

	var found []runtime.LiveRuntime
	scanSnapshot(t, func() { found = findOnly(t, seamBack(raw), sessionID) }, pids...)
	if len(found) != 1 || found[0].PID != leaderPID || !found[0].IsTracked || found[0].City != city {
		t.Fatalf("live session found = %+v, want tracked root pid %d in city %s", found, leaderPID, city)
	}

	simulateOwnerDeath(t, raw, name)
	restarted := NewSeamBackedWithDir(fixture.dir, Config{}).(runtime.ProcessTableScanner)
	scanSnapshot(t, func() { found = findOnly(t, restarted, sessionID) }, pids...)
	if len(found) != 1 || found[0].PID != leaderPID || found[0].IsTracked {
		t.Fatalf("after restart found = %+v, want untracked root pid %d", found, leaderPID)
	}
	if err := restarted.TerminateRuntime(found[0]); err != nil {
		t.Fatalf("TerminateRuntime: %v", err)
	}
	// TerminateRuntime signals the whole group but confirms only the leader's
	// exit. The shell dies on SIGTERM at once, so the call can return while
	// fakeacp is still exiting; reparented, it then reads as an untracked root
	// of the same session. Wait, bounded, for the group to empty.
	// The process table offers no completion signal for a reparented process.
	ctx, cancel := context.WithTimeout(context.Background(), testutil.ExecRaceTimeout)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		scanSnapshot(t, func() { found = findOnly(t, restarted, sessionID) }, pids...)
		if len(found) == 0 {
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("after terminate found = %+v after %s, want the whole process group gone", found, testutil.ExecRaceTimeout)
		}
	}
}
