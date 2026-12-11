package main

import (
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// The session-end path for a graph-workflow job must leave exactly one
// claimable item: the workflow's step. A mol-do-work worker holds both the
// step and the work bead it claimed; when its session ends, both are
// released. Before the fix the release stamped a fallback gc.run_target on
// the work bead (it carries no gc.routed_to after the sling restamp), and the
// route-recovery backstop then restored gc.routed_to from that run_target, so
// the pool saw two demand items for one job and two seats claimed it
// (gc-snsf.263: gc-snsf.247 and gc-snsf.254 on 2026-12-11).
func TestSessionEndLeavesOneClaimableItemPerGraphJob(t *testing.T) {
	const pool = "pi"
	const session = "gc-wisp-dead"
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		// The work bead a graph workflow took over: the sling restamp moved its
		// route to gc.execution_routed_to and cleared gc.routed_to/gc.run_target.
		{ID: "W-1", Title: "work", Type: "task", Status: "in_progress", Assignee: session, Metadata: map[string]string{
			beadmeta.ExecutionRoutedToMetadataKey: pool,
		}},
		// Its mol-do-work step, a workflow member routed to the pool.
		{ID: "S-1", Title: "do-work", Type: "task", Status: "in_progress", Assignee: session, Metadata: map[string]string{
			beadmeta.RoutedToMetadataKey:   pool,
			beadmeta.RootBeadIDMetadataKey: "R-1",
		}},
	}, nil)
	wa := workAssignmentForStore(beads.WorkStore{Store: store})
	for _, id := range []string{"W-1", "S-1"} {
		b, err := store.Get(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if err := wa.ReleaseWorkBead(b, pool); err != nil {
			t.Fatalf("release %s: %v", id, err)
		}
	}
	if _, err := scanOneRouteRecoveryLeg(store); err != nil {
		t.Fatalf("route recovery: %v", err)
	}

	var claimable []string
	for _, id := range []string{"W-1", "S-1"} {
		b, err := store.Get(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if b.Status == "open" && b.Assignee == "" && b.Metadata[beadmeta.RoutedToMetadataKey] == pool {
			claimable = append(claimable, id)
		}
	}
	if len(claimable) != 1 || claimable[0] != "S-1" {
		t.Fatalf("claimable items after session end = %v, want only the step S-1", claimable)
	}
	w, _ := store.Get("W-1")
	if got := w.Metadata[beadmeta.RunTargetMetadataKey]; got != "" {
		t.Fatalf("work bead gc.run_target = %q, want none: a fallback route makes it pool demand", got)
	}
}

// A work bead a graph workflow took over keeps no recoverable pool route, even
// when an earlier release already left gc.run_target on it (the beads polluted
// before the fix), while a plain bead and a workflow member keep theirs.
func TestCarriedPoolRouteSkipsAGraphTakeover(t *testing.T) {
	takeover := beads.Bead{Metadata: map[string]string{
		beadmeta.ExecutionRoutedToMetadataKey: "pi",
		beadmeta.RunTargetMetadataKey:         "pi",
	}}
	if got := carriedPoolRoute(takeover); got != "" {
		t.Fatalf("graph takeover's carried route = %q, want none: its workflow step is the demand unit", got)
	}
	plain := beads.Bead{Metadata: map[string]string{beadmeta.RunTargetMetadataKey: "pi"}}
	if got := carriedPoolRoute(plain); got != "pi" {
		t.Fatalf("plain bead's carried route = %q, want pi", got)
	}
	member := beads.Bead{Metadata: map[string]string{
		beadmeta.ExecutionRoutedToMetadataKey: "pi",
		beadmeta.RunTargetMetadataKey:         "pi",
		beadmeta.RootBeadIDMetadataKey:        "R-1",
	}}
	if got := carriedPoolRoute(member); got != "pi" {
		t.Fatalf("workflow member's carried route = %q, want pi: its own route is still lost", got)
	}
}

// The release fallback route is withheld from a graph takeover, and still
// stamped on a plain bead with no route.
func TestReleaseWorkBeadWithholdsFallbackFromAGraphTakeover(t *testing.T) {
	rec := newRecordingWriteWorkStore()
	wa := workAssignmentForStore(beads.WorkStore{Store: rec})
	item := beads.Bead{ID: "w-takeover", Status: "in_progress", Assignee: "agent-1", Metadata: map[string]string{
		beadmeta.ExecutionRoutedToMetadataKey: "worker",
	}}
	seedWriteWorkBead(t, rec, item)
	if err := wa.ReleaseWorkBead(item, "worker"); err != nil {
		t.Fatalf("ReleaseWorkBead: %v", err)
	}
	if len(rec.updates) == 0 {
		t.Fatal("no release write")
	}
	for _, u := range rec.updates {
		if _, ok := u.opts.Metadata[beadmeta.RunTargetMetadataKey]; ok {
			t.Fatalf("release wrote gc.run_target on a graph takeover: %#v", u.opts.Metadata)
		}
	}
}
