package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// beads v1.3.4 and v1.4.0 keep each Dolt server's circuit-breaker state in a
// JSON file under os.TempDir()/beads-circuit, and DoltStore.withCircuitWrite
// rewrites it through a temporary file and a rename after every successful
// write, even when the closed state is unchanged. A running city does that
// about 40 to 60 times a second from the supervisor, the nudge pollers and
// every bd child (gc-snsf.287, measured 835 renames in 20 s). On a disk-backed
// /tmp each rename allocates fresh blocks, which is the churn that re-grows
// the sparse ext4.vhdx on cachyos.
//
// The breaker state is only a fail-fast hint between processes that share a
// Dolt server and a reboot discards it anyway, so it belongs in memory. beads
// reads an absolute BEADS_TEST_CIRCUIT_DIR for both the live and the legacy
// path whether or not it runs under test. Point it at the user's runtime
// directory (tmpfs by the XDG spec) before anything opens a store: every
// process gc starts inherits it, so the supervisor, nudge pollers and bd
// children write to RAM. beads still rewrites an unchanged file; this only
// moves where.
const beadsCircuitDirEnv = "BEADS_TEST_CIRCUIT_DIR"

// beadsCircuitDirName is the directory under XDG_RUNTIME_DIR.
var beadsCircuitDirName = filepath.Join("gc", "beads-circuit")

// beadsCircuitDirFor returns the directory to export, or "" when the
// environment already chooses one or no tmpfs-backed directory is available.
func beadsCircuitDirFor(goos string, getenv func(string) string) string {
	if goos != "linux" || strings.TrimSpace(getenv(beadsCircuitDirEnv)) != "" {
		return ""
	}
	runtimeDir := strings.TrimSpace(getenv("XDG_RUNTIME_DIR"))
	if !filepath.IsAbs(runtimeDir) {
		return ""
	}
	if info, err := os.Stat(runtimeDir); err != nil || !info.IsDir() {
		return ""
	}
	return filepath.Join(runtimeDir, beadsCircuitDirName)
}

// redirectBeadsCircuitDir exports the directory. A test binary keeps the
// suite-owned directory beads' own tests choose.
func redirectBeadsCircuitDir() {
	if testing.Testing() {
		return
	}
	if dir := beadsCircuitDirFor(runtime.GOOS, os.Getenv); dir != "" {
		_ = os.Setenv(beadsCircuitDirEnv, dir)
	}
}
