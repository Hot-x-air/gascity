package dispatch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/itchyny/gojq"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/formula"
	"github.com/gastownhall/gascity/internal/formulatest"
	"github.com/gastownhall/gascity/internal/molecule"
)

const routedClaimFormulaBody = `
version = 1
contract = "graph.v2"

[[steps]]
id = "plain"
title = "plain"

[[steps]]
id = "scan"
title = "scan"
retry = { max_attempts = 3 }

[[steps]]
id = "solo"
title = "solo"
[steps.check]
max_attempts = 3
[steps.check.check]
mode = "exec"
path = "check.sh"

[[steps]]
id = "loop"
title = "loop"
[steps.check]
max_attempts = 3
[steps.check.check]
mode = "exec"
path = "check.sh"
[[steps.children]]
id = "body"
title = "body"
[[steps.children]]
id = "inner"
title = "inner"
retry = { max_attempts = 2 }
`

// gc-snsf.101: routed_claim_allow "formula:" admits the retry and check steps
// of an allowed formula, on the first and later attempts, though their
// gc.step_id is the bare step id.
func TestRoutedClaimAllowAdmitsRetryAndCheckSteps(t *testing.T) {
	formulatest.EnableV2ForTest(t)
	filter, err := config.ParseRoutedClaimAllow([]string{"formula:mol-dog-*"})
	if err != nil {
		t.Fatalf("ParseRoutedClaimAllow: %v", err)
	}
	predicate, err := gojq.Parse(filter.JQPredicate())
	if err != nil {
		t.Fatalf("parse jq predicate: %v", err)
	}
	for name, want := range map[string]bool{"mol-dog-x": true, "mol-code-x": false} {
		dir := t.TempDir()
		source := "formula = \"" + name + "\"\n" + routedClaimFormulaBody
		if err := os.WriteFile(filepath.Join(dir, name+".toml"), []byte(source), 0o644); err != nil {
			t.Fatalf("write formula: %v", err)
		}
		recipe, err := formula.Compile(t.Context(), name, []string{dir}, nil)
		if err != nil {
			t.Fatalf("compile %s: %v", name, err)
		}
		store := beads.NewMemStore()
		if _, err := molecule.Instantiate(t.Context(), beads.GraphMolecule(beadstest.Graph(store)), recipe, molecule.Options{}); err != nil {
			t.Fatalf("instantiate %s: %v", name, err)
		}
		list := func() []beads.Bead {
			all, err := store.List(beads.ListQuery{AllowScan: true, IncludeClosed: true})
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			return all
		}
		opts := testProcessOptionsWithControlDispatcher("")
		opts.Work = beadstest.Work(store)
		for _, control := range list() {
			switch control.Metadata[beadmeta.KindMetadataKey] {
			case beadmeta.KindRetry, beadmeta.KindRalph:
				if err := spawnNextAttempt(t.Context(), beadstest.Graph(store), control, 2, opts); err != nil {
					t.Fatalf("spawn attempt 2 of %s: %v", control.Metadata[beadmeta.StepRefMetadataKey], err)
				}
			}
		}

		var refs []string
		for _, b := range list() {
			if b.Metadata[beadmeta.StepIDMetadataKey] == "" {
				continue // the workflow root and its finalizer
			}
			ref := b.Metadata[beadmeta.StepRefMetadataKey]
			refs = append(refs, strings.TrimPrefix(ref, name+"."))
			if got := filter.Allows(b.Labels, b.Metadata); got != want {
				t.Errorf("%s %s: Allows = %v, want %v", name, ref, got, want)
			}
			metadata := map[string]any{}
			for k, v := range b.Metadata {
				metadata[k] = v
			}
			got, _ := predicate.Run(map[string]any{"metadata": metadata}).Next()
			if got != want {
				t.Errorf("%s %s: jq predicate = %v, want %v", name, ref, got, want)
			}
		}
		seen := " " + strings.Join(refs, " ") + " "
		for _, ref := range []string{
			"plain",
			"scan.attempt.1", "scan.attempt.2",
			"solo.iteration.1", "solo.iteration.2",
			"loop.iteration.1.body", "loop.iteration.2.body",
			"loop.iteration.1.inner.attempt.1", "loop.iteration.1.inner.attempt.2",
			"loop.iteration.2.inner.attempt.1",
		} {
			if !strings.Contains(seen, " "+ref+" ") {
				t.Errorf("%s: no step %s among%s", name, ref, seen)
			}
		}
	}
}
