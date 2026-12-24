//go:build unix

package dolt_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	emptyRemoteURL     = "git+https://example.invalid/empty.git"
	populatedRemoteURL = "git+https://example.invalid/populated.git"
	overThreshold      = "GC_DOLT_COMPACT_THRESHOLD_COMMITS=500"
)

// writeCompactFakeGitByURL answers ls-remote with a Dolt data ref only for
// URLs that name a populated repository.
func writeCompactFakeGitByURL(t *testing.T, binDir string) {
	t.Helper()
	writeExecutable(t, filepath.Join(binDir, "git"), `#!/bin/sh
case "$*" in
  *populated*) printf '0123456789abcdef0123456789abcdef01234567\trefs/dolt/data\n' ;;
esac
`)
}

func assertNeverRewrittenOrPushed(t *testing.T, out, log string) {
	t.Helper()
	for _, call := range []string{"DOLT_RESET", "DOLT_COMMIT", "DOLT_PUSH", "DOLT_FETCH"} {
		if strings.Contains(log, call) {
			t.Fatalf("%s must not run:\n%s\n%s", call, out, log)
		}
	}
}

func TestCompactScriptOneRemoteWithDataAmongSeveralStaysGuarded(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	writeCompactFakeGitByURL(t, fixture.binDir)
	out, err := fixture.run(t, "remote_success", overThreshold,
		"GC_FAKE_DOLT_REMOTE_URL="+emptyRemoteURL, "GC_FAKE_DOLT_REMOTE2_URL="+populatedRemoteURL)
	if err != nil {
		t.Fatalf("guarded run failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "skipping flatten and remote push") {
		t.Fatalf("second remote's data was not protected:\n%s", out)
	}
	assertNeverRewrittenOrPushed(t, out, readCompactDoltLog(t, fixture))
}

func TestCompactScriptSeveralEmptyRemotesFlattenLocally(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	writeCompactFakeGitByURL(t, fixture.binDir)
	out, err := fixture.run(t, "remote_success", overThreshold,
		"GC_FAKE_DOLT_REMOTE_URL="+emptyRemoteURL, "GC_FAKE_DOLT_REMOTE2_URL="+emptyRemoteURL)
	if err != nil {
		t.Fatalf("run failed: %v\n%s", err, out)
	}
	log := readCompactDoltLog(t, fixture)
	if !strings.Contains(log, "DOLT_RESET") || strings.Contains(log, "DOLT_PUSH") {
		t.Fatalf("want a local flatten without push:\n%s\n%s", out, log)
	}
}

func TestCompactScriptCustomDataRefStaysGuarded(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	writeCompactFakeGitByURL(t, fixture.binDir)
	out, err := fixture.run(t, "remote_success", overThreshold,
		"GC_FAKE_DOLT_REMOTE_URL="+emptyRemoteURL, "GC_FAKE_DOLT_CUSTOM_DATA_REFS=1")
	if err != nil {
		t.Fatalf("guarded run failed: %v\n%s", err, out)
	}
	assertNeverRewrittenOrPushed(t, out, readCompactDoltLog(t, fixture))
}

func TestCompactScriptEmptyRemoteNeverReplaysDeferredPush(t *testing.T) {
	for _, kind := range []string{"compact-pending-gc", "compact-pending-push"} {
		t.Run(kind, func(t *testing.T) {
			fixture := newCompactScriptFixture(t)
			writeCompactFakeGitByURL(t, fixture.binDir)
			writeCompactStateMarker(t, fixture, kind,
				"reason=deferred\nremote=origin\nexpected_remote_head=headcommit\nexpected_remote_head_verified=1\ncompacted_from_head=headcommit\n")
			out, err := fixture.run(t, "remote_success", overThreshold, "GC_FAKE_DOLT_REMOTE_URL="+emptyRemoteURL)
			if err != nil {
				t.Fatalf("run failed: %v\n%s", err, out)
			}
			if !strings.Contains(out, "handling as shared history") {
				t.Fatalf("marker was not handled by the guard:\n%s", out)
			}
			assertNeverRewrittenOrPushed(t, out, readCompactDoltLog(t, fixture))
		})
	}
}

func TestCompactScriptBacksUpAndVerifiesBeforeTheFirstFlatten(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	out, err := fixture.run(t, "success", overThreshold)
	if err != nil {
		t.Fatalf("run failed: %v\n%s", err, out)
	}
	log := readCompactDoltLog(t, fixture)
	sync := strings.Index(log, "DOLT_BACKUP('sync-url'")
	restore := strings.Index(log, "query=backup restore file:")
	reset := strings.Index(log, "DOLT_RESET")
	if sync < 0 || restore < sync || reset < restore {
		t.Fatalf("want backup, restore check, then flatten (at %d, %d, %d):\n%s", sync, restore, reset, log)
	}
	if _, err := os.Stat(compactStateMarkerPath(fixture, "compact-verified-backup")); err != nil {
		t.Fatalf("verified backup not recorded: %v\n%s", err, out)
	}

	// The record stands while the backup is there: no second sync.
	if err := os.WriteFile(fixture.stateFile, []byte("headcommit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := fixture.run(t, "success", overThreshold); err != nil {
		t.Fatalf("second run failed: %v\n%s", err, out)
	}
	if n := strings.Count(readCompactDoltLog(t, fixture), "DOLT_BACKUP("); n != 1 {
		t.Fatalf("backup synced %d times, want 1", n)
	}
}

func TestCompactScriptRefusesToFlattenWithoutVerifiedBackup(t *testing.T) {
	for name, env := range map[string]string{
		"sync fails":            "GC_FAKE_DOLT_BACKUP_MODE=sync_failure",
		"restore fails":         "GC_FAKE_DOLT_BACKUP_MODE=restore_failure",
		"restored head unknown": "GC_FAKE_DOLT_BACKUP_HEAD_IN_LOG=0",
		"relative directory":    "GC_DOLT_COMPACT_BACKUP_DIR=backups",
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newCompactScriptFixture(t)
			out, err := fixture.run(t, "success", overThreshold, env)
			if err == nil || !strings.Contains(out, "refusing flatten") {
				t.Fatalf("want a refusal, err=%v:\n%s", err, out)
			}
			assertNeverRewrittenOrPushed(t, out, readCompactDoltLog(t, fixture))
			if _, err := os.Stat(compactStateMarkerPath(fixture, "compact-verified-backup")); !os.IsNotExist(err) {
				t.Fatalf("unverified backup was recorded: %v", err)
			}
		})
	}
}

func TestCompactScriptIntegrityFailureRestoresThePreFlattenHead(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	out, err := fixture.run(t, "row_count_decreases", overThreshold)
	if err == nil {
		t.Fatalf("integrity failure reported success:\n%s", out)
	}
	log := readCompactDoltLog(t, fixture)
	if !strings.Contains(log, "DOLT_RESET('--soft', 'headcommit')") || strings.Contains(log, "DOLT_GC") {
		t.Fatalf("want the head moved back and no GC:\n%s\n%s", out, log)
	}
	marker, err := os.ReadFile(compactStateMarkerPath(fixture, "compact-quarantine"))
	if err != nil || !strings.Contains(string(marker), "restored_head=headcommit") {
		t.Fatalf("quarantine marker does not record the restore: %v\n%s", err, marker)
	}
}

func TestCompactScriptFlattenWaitsForAWriterToGoQuiet(t *testing.T) {
	fixture := newCompactScriptFixture(t)
	out, err := fixture.run(t, "success", overThreshold,
		"GC_FAKE_DOLT_BUSY_PROBES=2", "GC_DOLT_COMPACT_QUIESCE_DELAY_SECS=0")
	if err != nil {
		t.Fatalf("run failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "quiet window reached after 3 attempt(s)") {
		t.Fatalf("gate did not wait for the writer:\n%s", out)
	}
}
