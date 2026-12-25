package acceptancehelpers

import (
	"strings"
	"testing"
)

func TestRecordedScopeCallsUnderIgnoresACityCreateWhoseDescriptionNamesTheRig(t *testing.T) {
	rig := "/tmp/gc-acceptance-1/testrig"
	city := "/tmp/gc-acceptance-2/at-city"
	log := strings.Join([]string{
		"ts=1 beads_dir=" + city + "/.beads pwd=" + city + " argv=create --json ESCALATION: Reaper anomalies detected --description testrig: stale non-closed wisp count failed for testrig: gc bd: " + rig + " is suspended",
		"testrig: workflow wisp roots skipped by root store ref count failed for testrig: gc bd: " + rig + " is suspended",
		"testrig: op row count failed for testrig: gc bd: " + rig + " is suspended callers= [gc]",
		"ts=2 beads_dir=" + city + "/.beads pwd=" + city + " argv=list --json callers= [gc]",
	}, "\n")

	if hits := RecordedScopeCallsUnder(log, rig); len(hits) != 0 {
		t.Fatalf("city-store create whose description names %s counted as %d rig touch(es):\n%s", rig, len(hits), strings.Join(hits, "\n"))
	}
	if hits := RecordedScopeCallsUnder(log, city); len(hits) != 2 {
		t.Fatalf("city calls = %d, want 2 (the create and the list):\n%s", len(hits), strings.Join(hits, "\n"))
	}
}

func TestRecordedScopeCallsUnderCountsAForkWhoseBeadsDirIsTheRig(t *testing.T) {
	rig := "/tmp/gc-acceptance-1/testrig"
	city := "/tmp/gc-acceptance-2/at-city"
	log := strings.Join([]string{
		"ts=1 beads_dir=" + city + "/.beads pwd=" + city + " argv=list --json callers= [gc]",
		"ts=2 beads_dir=" + rig + "/.beads pwd=" + city + " argv=list --json callers= [gc bd]",
		"ts=3 beads_dir= pwd=" + rig + " argv=sql --csv SELECT 1 callers= [gc]",
	}, "\n")

	hits := RecordedScopeCallsUnder(log, rig)
	if len(hits) != 2 {
		t.Fatalf("rig calls = %d, want 2 (beads_dir and pwd):\n%s", len(hits), strings.Join(hits, "\n"))
	}
}

func TestRecordedScopeCallsUnderDoesNotMatchAPathPrefixOfAnotherScope(t *testing.T) {
	log := "ts=1 beads_dir=/tmp/testrig-extra/.beads pwd=/tmp/testrig-extra argv=list --json callers= [gc]\n"
	if hits := RecordedScopeCallsUnder(log, "/tmp/testrig"); len(hits) != 0 {
		t.Fatalf("prefix path counted as a touch of /tmp/testrig:\n%s", strings.Join(hits, "\n"))
	}
}
