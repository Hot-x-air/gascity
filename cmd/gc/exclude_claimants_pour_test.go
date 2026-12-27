package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/dispatch"
	"github.com/gastownhall/gascity/internal/molecule"
	"github.com/gastownhall/gascity/internal/sling"
)

// The claim check reads the bead it claims, and a pool claims a poured step,
// not the work bead. So an exclusion on the work bead must hold on the poured
// step and on an attempt the retry control pours later, while another seat of
// the same pool still gets both.
func TestHookClaimRefusesPouredStepsToAnExcludedSession(t *testing.T) {
	enableFormulaV2ForOneShotTest(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "reviewed.toml"), []byte(`formula = "reviewed"
version = 2
contract = "graph.v2"

[[steps]]
id = "plain"
title = "Plain"

[[steps]]
id = "retried"
title = "Retried"

[steps.retry]
max_attempts = 3
on_exhausted = "hard_fail"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	store := beads.NewMemStore()
	work, err := store.Create(beads.Bead{Title: "review", Type: "task", Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: excludeTestReviewer}})
	if err != nil {
		t.Fatal(err)
	}
	excluded, _, err := sling.BeadExcludedClaimants(store, beadstest.Work(store), work.ID)
	if err != nil {
		t.Fatal(err)
	}
	poured, err := molecule.Cook(context.Background(), beadstest.GraphMolecule(store), "reviewed", []string{dir}, molecule.Options{ExcludeClaimants: excluded})
	if err != nil {
		t.Fatalf("Cook: %v", err)
	}
	step := func(ref string) beads.Bead {
		t.Helper()
		found, err := store.List(beads.ListQuery{Metadata: map[string]string{
			beadmeta.RootBeadIDMetadataKey: poured.RootID,
			beadmeta.StepRefMetadataKey:    ref,
		}, IncludeClosed: true})
		if err != nil || len(found) != 1 {
			t.Fatalf("step %s: %d beads, %v", ref, len(found), err)
		}
		return found[0]
	}

	first := step("reviewed.retried.attempt.1")
	if err := store.SetMetadataBatch(first.ID, map[string]string{"gc.outcome": "fail", "gc.failure_class": "transient", "gc.failure_reason": "rate_limited"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatch.ProcessControl(beadstest.Graph(store), step("reviewed.retried"), dispatch.ProcessOptions{Work: beadstest.Work(store)}); err != nil {
		t.Fatalf("ProcessControl: %v", err)
	}

	for _, ref := range []string{"reviewed.plain", "reviewed.retried.attempt.2"} {
		bead := step(ref)
		output := `[` + excludeTestRow(bead.ID, "open", "", bead.Metadata[beadmeta.ExcludeClaimantsMetadataKey]) + `]`
		for identity, wantClaims := range map[string]int{excludeTestReviewer: 0, excludeTestOther: 1} {
			recorder := &excludeTestRecorder{}
			var stdout, stderr bytes.Buffer
			doHookClaim("query", "/rig", excludeTestOptions(identity), recorder.ops(t, output), &stdout, &stderr)
			if len(recorder.claims) != wantClaims {
				t.Errorf("%s as %s: claims = %v, want %d (stdout %s)", ref, identity, recorder.claims, wantClaims, strings.TrimSpace(stdout.String()))
			}
		}
	}
}

// gc formula cook --attach pours outside gc sling, and copies the list too.
func TestFormulaCookAttachGraphV2CopiesExclusions(t *testing.T) {
	cityDir := oneShotCookCity(t)
	seedCLIStorageRoutes(t, cityDir, nil)
	work, err := openStoreAtForCity(cityDir, cityDir)
	if err != nil {
		t.Fatal(err)
	}
	target, err := work.Create(beads.Bead{Title: "attach target", Type: "task", Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "author"}})
	if err != nil {
		t.Fatal(err)
	}
	res := cookFormula(t, "graph-work", "--attach", target.ID)
	steps, err := work.List(beads.ListQuery{Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: res.RootID}})
	if err != nil || len(steps) == 0 {
		t.Fatalf("steps of %s: %d, %v", res.RootID, len(steps), err)
	}
	for _, step := range steps {
		if step.ID == res.RootID {
			continue
		}
		if got := step.Metadata[beadmeta.ExcludeClaimantsMetadataKey]; got != "author" {
			t.Errorf("step %s %s = %q, want author", step.ID, beadmeta.ExcludeClaimantsMetadataKey, got)
		}
	}
}

// A v1 pour onto a convoy goes through molecule.Attach, which reads only the
// convoy, so cook passes on what the members name.
func TestFormulaCookAttachV1CopiesConvoyMembersExclusions(t *testing.T) {
	cityDir := oneShotCookCity(t)
	seedCLIStorageRoutes(t, cityDir, nil)
	work, err := openStoreAtForCity(cityDir, cityDir)
	if err != nil {
		t.Fatal(err)
	}
	member, err := work.Create(beads.Bead{Title: "member", Type: "task", Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "author"}})
	if err != nil {
		t.Fatal(err)
	}
	convoy, err := work.Create(beads.Bead{Title: "convoy", Type: "convoy"})
	if err != nil {
		t.Fatal(err)
	}
	if err := work.DepAdd(convoy.ID, member.ID, "tracks"); err != nil {
		t.Fatal(err)
	}
	res := cookFormula(t, "legacy-work", "--attach", convoy.ID)
	root, err := work.Get(res.RootID)
	if err != nil {
		t.Fatal(err)
	}
	if got := root.Metadata[beadmeta.ExcludeClaimantsMetadataKey]; got != "author" {
		t.Errorf("root %s %s = %q, want author", root.ID, beadmeta.ExcludeClaimantsMetadataKey, got)
	}
}
