package config

import (
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
)

// A claim sends one ready read, not one per identity and route: the reads that
// have nothing to find stay behind a `bd list` gate.
func TestEffectiveWorkQuerySendsOneReadyRead(t *testing.T) {
	legacy := fakeReaderRow{ID: "legacy", Status: "open", Type: "task", Metadata: map[string]string{
		beadmeta.RunTargetMetadataKey: assignedHoldTestAlias,
		beadmeta.KindMetadataKey:      beadmeta.KindWorkflow,
	}}
	for _, tc := range []struct {
		name string
		rows []fakeReaderRow
		want string
	}{
		{"no work", nil, ""},
		{"routed work", []fakeReaderRow{routedOpenRow()}, "routed"},
		{"assigned work", []fakeReaderRow{assignedOpenRow("mine", assignedHoldTestSessionID), routedOpenRow()}, "mine"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, log := runFilteredQuery(t, assignedHoldPoolAgent().EffectiveWorkQuery(), assignedHoldSeatEnv(), tc.rows)
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("query served %+v, want nothing", got)
				}
			} else {
				assertServed(t, got, tc.want)
			}
			if n := strings.Count(log, "bd ready "); n != 1 {
				t.Errorf("query sent %d ready reads, want 1:\n%s", n, log)
			}
		})
	}
	t.Run("legacy workflow", func(t *testing.T) {
		got, log := runFilteredQuery(t, assignedHoldPoolAgent().EffectiveWorkQuery(), assignedHoldSeatEnv(), []fakeReaderRow{legacy})
		assertServed(t, got, "legacy")
		if !strings.Contains(log, "bd ready --metadata-field "+beadmeta.RunTargetMetadataKey+"=") {
			t.Errorf("an open legacy workflow did not reach its ready read:\n%s", log)
		}
	})
}

// `bd ready` reopens a deferred bead whose date has passed before it reads, so
// a seat whose only assignment is deferred must still reach that read.
func TestEffectiveWorkQueryReadsReadyForADeferredAssignment(t *testing.T) {
	row := assignedOpenRow("mine", assignedHoldTestSessionID)
	row.Status = "deferred"
	row.DeferUntil = "2026-01-01T00:00:00Z"
	_, log := runFilteredQuery(t, assignedHoldPoolAgent().EffectiveWorkQuery(), assignedHoldSeatEnv(), []fakeReaderRow{row})
	if !strings.Contains(log, "bd ready --assignee="+assignedHoldTestSessionID+" ") {
		t.Errorf("a deferred assignment did not reach its ready read:\n%s", log)
	}
}

// The ready read stays the authority: a gate that fails must not hide work.
func TestEffectiveWorkQueryReadsReadyWhenTheGateFails(t *testing.T) {
	out := runEffectiveWorkQuery(t, Agent{Name: "worker"}, map[string]string{"GC_SESSION_ID": "gc-1"}, `#!/bin/sh
case "$*" in
  "list --status open,deferred "*) exit 1 ;;
  "ready --assignee=gc-1 "*) printf '[{"id":"mine"}]' ;;
  *) printf '[]' ;;
esac
`)
	if !strings.Contains(out, `"mine"`) {
		t.Fatalf("work query = %q, want the assigned row the failed gate did not rule out", out)
	}
}
