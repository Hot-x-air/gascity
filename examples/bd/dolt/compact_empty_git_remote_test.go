//go:build unix

package dolt_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A configured git remote whose repository carries no refs/dolt/data has no
// Dolt history to share. The compactor may flatten locally without fetching or
// pushing to it; a remote that does carry refs/dolt/data still stays guarded.
func TestCompactScriptGitRemoteWithoutDoltHistoryFlattensLocally(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	writeCompactFakeGit(t, fixture.binDir)

	out, err := fixture.run(t, "remote_success",
		"GC_DOLT_COMPACT_THRESHOLD_COMMITS=500",
		"GC_FAKE_DOLT_REMOTE_URL=git+https://example.invalid/beads.git",
		"GC_FAKE_GIT_LS_REMOTE_MODE=empty")
	if err != nil {
		t.Fatalf("empty git remote should allow local flatten: %v\n%s", err, out)
	}
	if !strings.Contains(out, "remote has no Dolt history") {
		t.Fatalf("output did not announce empty remote history:\n%s", out)
	}
	log := readCompactDoltLog(t, fixture)
	if !strings.Contains(log, "DOLT_RESET") || !strings.Contains(log, "DOLT_GC") {
		t.Fatalf("local flatten and GC did not run:\n%s", log)
	}
	if strings.Contains(log, "DOLT_FETCH") || strings.Contains(log, "DOLT_PUSH") {
		t.Fatalf("empty remote must not be fetched or pushed:\n%s", log)
	}
}

func TestCompactScriptGitRemoteWithDoltRefStaysGuarded(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	writeCompactFakeGit(t, fixture.binDir)

	out, err := fixture.run(t, "remote_success",
		"GC_DOLT_COMPACT_THRESHOLD_COMMITS=500",
		"GC_FAKE_DOLT_REMOTE_URL=git+https://example.invalid/beads.git",
		"GC_FAKE_GIT_LS_REMOTE_MODE=present")
	if err != nil {
		t.Fatalf("guarded bare GC run failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "skipping flatten and remote push") {
		t.Fatalf("remote with Dolt data must stay under the shared-history guard:\n%s", out)
	}
	log := readCompactDoltLog(t, fixture)
	if strings.Contains(log, "DOLT_RESET") {
		t.Fatalf("guarded database was flattened:\n%s", log)
	}
}

func writeCompactFakeGit(t *testing.T, binDir string) {
	t.Helper()
	script := `#!/bin/sh
set -eu
case "${GC_FAKE_GIT_LS_REMOTE_MODE:-}" in
  empty)
    exit 0
    ;;
  present)
    printf '0123456789abcdef0123456789abcdef01234567\trefs/dolt/data\n'
    exit 0
    ;;
  *)
    exit 1
    ;;
esac
`
	path := filepath.Join(binDir, "git")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake git: %v", err)
	}
}
