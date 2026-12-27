package main

import (
	"bytes"
	"context"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

// gc-snsf.109: config.Agent.RoutedClaimAllow keeps a pool from claiming routed
// work it is not for (the gastown dog must never take code delivery). The
// generated work query pre-filters it (internal/config/routed_claim_filter_test.go);
// these tests pin the claim-time backstop, so a custom or stale query, or a
// reader that fails open, still cannot hand the seat a refused bead.

const routedFilterTestPool = "gastown.dog"

func routedFilterTestRow(id string, labels string) string {
	return `{"id":"` + id + `","status":"open","issue_type":"bug","assignee":"","labels":` + labels +
		`,"metadata":{"gc.routed_to":"` + routedFilterTestPool + `"}}`
}

func routedFilterTestOptions(t *testing.T) hookClaimOptions {
	t.Helper()
	filter, err := config.ParseRoutedClaimAllow([]string{"label:warrant", "label:dog-ok", "formula:mol-dog-*"})
	if err != nil {
		t.Fatalf("ParseRoutedClaimAllow: %v", err)
	}
	return hookClaimOptions{
		Assignee:           "gastown.dog-1",
		IdentityCandidates: hookClaimIdentityCandidates("gastown.dog-1"),
		RouteTargets:       hookClaimRouteTargets(routedFilterTestPool),
		RoutedClaimFilter:  filter,
		JSON:               true,
	}
}

// Both ways in one result: the routed bug at the head is never claimed, the
// warrant behind it is.
func TestHookClaimRoutedFilterSkipsBugAndClaimsWarrant(t *testing.T) {
	output := `[` + routedFilterTestRow("bug-1", `[]`) + `,` + routedFilterTestRow("warrant-2", `["warrant"]`) + `]`
	rec := &excludeTestRecorder{}
	var stdout, stderr bytes.Buffer
	doHookClaim("query", "/city", routedFilterTestOptions(t), rec.ops(t, output), &stdout, &stderr)
	if len(rec.claims) != 1 || rec.claims[0] != "warrant-2" {
		t.Fatalf("claims = %v, want only warrant-2 (stderr %q)", rec.claims, stderr.String())
	}
	if got := decodeExcludeTestResult(t, stdout.String()); got.Action != "work" || got.BeadID != "warrant-2" {
		t.Fatalf("got action=%q bead=%q, want work warrant-2", got.Action, got.BeadID)
	}
}

func TestHookClaimRoutedFilterDrainsOnRefusedBugAlone(t *testing.T) {
	output := `[` + routedFilterTestRow("bug-1", `["lane:ask"]`) + `]`
	rec := &excludeTestRecorder{}
	var stdout, stderr bytes.Buffer
	doHookClaim("query", "/city", routedFilterTestOptions(t), rec.ops(t, output), &stdout, &stderr)
	if len(rec.claims) != 0 {
		t.Fatalf("claims = %v, want none: the filter refuses a routed bug without dog-ok", rec.claims)
	}
	if got := decodeExcludeTestResult(t, stdout.String()); got.Action != "drain" || got.Reason != hookClaimReasonNoWork {
		t.Fatalf("got action=%q reason=%q, want drain/%s", got.Action, got.Reason, hookClaimReasonNoWork)
	}
}

func TestHookClaimRoutedFilterClaimsDogOKBug(t *testing.T) {
	output := `[` + routedFilterTestRow("bug-1", `["dog-ok"]`) + `]`
	rec := &excludeTestRecorder{}
	var stdout, stderr bytes.Buffer
	doHookClaim("query", "/city", routedFilterTestOptions(t), rec.ops(t, output), &stdout, &stderr)
	if len(rec.claims) != 1 || rec.claims[0] != "bug-1" {
		t.Fatalf("claims = %v, want bug-1: dog-ok admits it (stderr %q)", rec.claims, stderr.String())
	}
}

// Without a filter the same bug is claimed: the default is unchanged.
func TestHookClaimWithoutRoutedFilterClaimsBug(t *testing.T) {
	output := `[` + routedFilterTestRow("bug-1", `[]`) + `]`
	opts := routedFilterTestOptions(t)
	opts.RoutedClaimFilter = config.RoutedClaimFilter{}
	rec := &excludeTestRecorder{}
	var stdout, stderr bytes.Buffer
	doHookClaim("query", "/city", opts, rec.ops(t, output), &stdout, &stderr)
	if len(rec.claims) != 1 || rec.claims[0] != "bug-1" {
		t.Fatalf("claims = %v, want bug-1 with no filter", rec.claims)
	}
}

func TestPreassignHookContinuationGroupSkipsRoutedFilterRefusedSibling(t *testing.T) {
	rec := &excludeTestRecorder{}
	ops := rec.ops(t, "[]")
	ops.ListContinuation = func(context.Context, string, []string, string, string) ([]beads.Bead, error) {
		return []beads.Bead{
			{ID: "step-2", Status: "open", Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey: routedFilterTestPool,
				beadmeta.StepIDMetadataKey:   "mol-polecat-work.implement",
			}},
			{ID: "step-3", Status: "open", Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey: routedFilterTestPool,
				beadmeta.StepIDMetadataKey:   "mol-dog-reaper.scan",
			}},
		}, nil
	}
	claimed := beads.Bead{ID: "step-1", Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey:        "root-1",
		beadmeta.ContinuationGroupMetadataKey: "main",
	}}
	assigned, err := preassignHookContinuationGroup(claimed, routedFilterTestOptions(t), ops, ".")
	if err != nil {
		t.Fatalf("preassignHookContinuationGroup() error = %v", err)
	}
	if len(assigned) != 1 || assigned[0] != "step-3" {
		t.Fatalf("assigned = %v, want only step-3: step-2 belongs to a code formula", assigned)
	}
}

// The controller counts as demand only rows the template's filter admits, so a
// mis-routed bug does not spawn dog seats that read empty and drain.
func TestDemandServableForTemplatesAppliesRoutedClaimFilter(t *testing.T) {
	cfg := &config.City{Agents: []config.Agent{{
		Name:             "dog",
		BindingName:      "gastown",
		RoutedClaimAllow: []string{"label:warrant"},
	}}}
	templates := map[string]struct{}{routedFilterTestPool: {}}
	bug := beads.Bead{ID: "bug-1", Status: "open", Type: "bug", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: routedFilterTestPool}}
	if _, ok := demandServableForTemplates(cfg, bug, templates); ok {
		t.Fatal("a routed bug the dog filter refuses must not count as dog demand")
	}
	warrant := bug
	warrant.ID, warrant.Labels = "warrant-2", []string{"warrant"}
	if tmpl, ok := demandServableForTemplates(cfg, warrant, templates); !ok || tmpl != routedFilterTestPool {
		t.Fatalf("warrant demand = %q, %v; want %s, true", tmpl, ok, routedFilterTestPool)
	}
	cfg.Agents[0].RoutedClaimAllow = nil
	if _, ok := demandServableForTemplates(cfg, bug, templates); !ok {
		t.Fatal("without a filter the routed bug is dog demand, as before")
	}
}
