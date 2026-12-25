package dolt_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// systemToolDirs are the only host directories the dolt script tests search.
// A developer's or a city's gc sits outside them (~/go/bin, ~/.local/bin).
var systemToolDirs = []string{"/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin", "/opt/homebrew/bin"}

// linkedTools are the tools the tests use that may live outside systemToolDirs:
// a per-user install, or the integration build's pinned binaries. Each is linked
// by itself into toolLinkDir, so its neighbors stay off PATH.
var linkedTools = []string{"bd", "dolt", "jq"}

// toolLinkDir holds the linkedTools links. TestMain creates it.
var toolLinkDir string

func TestMain(m *testing.M) {
	// Prevent dolt's event-flush goroutine from blocking subprocess exit
	// for up to 10 minutes. filteredEnv() passes through env vars not in
	// its blocklist, so this propagates to all subprocess dolt invocations.
	if err := os.Setenv("DOLT_DISABLE_EVENT_FLUSH", "true"); err != nil {
		panic(err)
	}
	os.Exit(runWithIsolatedPath(m))
}

// runWithIsolatedPath runs the tests with a PATH on which no gc resolves, so the
// only gc a script under test can run is the fake its test puts first
// (gc-snsf.397). It stops before the first test if it cannot build that PATH.
func runWithIsolatedPath(m *testing.M) int {
	if runtime.GOOS == "windows" {
		return m.Run()
	}
	dir, err := os.MkdirTemp("", "dolt-test-tools-")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	toolLinkDir = dir
	for _, name := range linkedTools {
		found, err := exec.LookPath(name)
		if err != nil {
			continue // Absent: the tests that need it skip.
		}
		if found, err = filepath.Abs(found); err != nil {
			panic(err)
		}
		if err := os.Symlink(found, filepath.Join(toolLinkDir, name)); err != nil {
			panic(err)
		}
	}
	path, err := isolatedToolPath(os.Getenv("PATH"), toolLinkDir, systemToolDirs)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.Setenv("PATH", path); err != nil {
		panic(err)
	}
	return m.Run()
}

// isolatedToolPath returns a PATH of linkDir and the entries of hostPath that
// are in systemDirs. It fails if any of those holds a gc: execvp (timeout, env)
// skips a fake that cannot run and runs the next gc on PATH.
func isolatedToolPath(hostPath, linkDir string, systemDirs []string) (string, error) {
	kept := []string{linkDir}
	for _, dir := range filepath.SplitList(hostPath) {
		if slices.Contains(systemDirs, filepath.Clean(dir)) {
			kept = append(kept, dir)
		}
	}
	for _, dir := range kept {
		gc := filepath.Join(dir, "gc")
		if _, err := os.Lstat(gc); err == nil {
			return "", fmt.Errorf("dolt script tests: %s is on the test PATH; a fake gc that cannot run would fall through to it", gc)
		}
	}
	return strings.Join(kept, string(os.PathListSeparator)), nil
}

// TestDoltEventFlushDisabledInTestProcess pins the TestMain contract:
// DOLT_DISABLE_EVENT_FLUSH must be true in the test process so dolt
// subprocesses do not block on event-flush goroutine exit.
func TestDoltEventFlushDisabledInTestProcess(t *testing.T) {
	if os.Getenv("DOLT_DISABLE_EVENT_FLUSH") != "true" {
		t.Fatal("DOLT_DISABLE_EVENT_FLUSH not set to true by TestMain — dolt subprocesses will hang for up to 10 min on event flush")
	}
}
