package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// gc-snsf.109: Agent.RoutedClaimAllow narrows the routed tier to the work the
// pool is for. These tests pin the Go predicate, its jq twin, and the generated
// work and demand queries, executed against a fake bd.

const routedFilterPool = "gastown.dog"

func routedFilterAgent() Agent {
	return Agent{
		Name:             "dog",
		BindingName:      "gastown",
		RoutedClaimAllow: []string{"label:warrant", "label:dog-ok", "formula:mol-dog-*", "formula:mol-shutdown-dance"},
	}
}

func routedFilterRow(id, typ string, labels []string, md map[string]string) string {
	meta := map[string]string{beadmeta.RoutedToMetadataKey: routedFilterPool}
	for k, v := range md {
		meta[k] = v
	}
	row := map[string]any{"id": id, "status": "open", "assignee": "", "issue_type": typ, "labels": labels, "metadata": meta}
	b, err := json.Marshal(row)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestParseRoutedClaimAllow(t *testing.T) {
	for _, bad := range []string{"warrant", "label:", "formula:  ", "kind:bug", "label:a*b", "label:*"} {
		if _, err := ParseRoutedClaimAllow([]string{bad}); err == nil {
			t.Errorf("ParseRoutedClaimAllow(%q) = nil error, want rejection", bad)
		}
	}
	f, err := ParseRoutedClaimAllow([]string{" label:warrant ", "formula:mol-dog-*"})
	if err != nil {
		t.Fatalf("ParseRoutedClaimAllow: %v", err)
	}
	if len(f.Labels) != 1 || len(f.Formulas) != 1 || !f.Formulas[0].prefix {
		t.Fatalf("ParseRoutedClaimAllow parsed %+v", f)
	}
	if zero, err := ParseRoutedClaimAllow(nil); err != nil || zero.Active() {
		t.Fatalf("ParseRoutedClaimAllow(nil) = %+v, %v; want inactive zero filter", zero, err)
	}
}

func TestValidateAgentsRejectsBadRoutedClaimAllow(t *testing.T) {
	err := ValidateAgents([]Agent{{Name: "dog", RoutedClaimAllow: []string{"warrant"}}})
	if err == nil || !strings.Contains(err.Error(), "routed_claim_allow") {
		t.Fatalf("ValidateAgents() = %v, want a routed_claim_allow error", err)
	}
	if err := ValidateAgents([]Agent{{Name: "dog", RoutedClaimAllow: []string{"label:warrant"}}}); err != nil {
		t.Fatalf("ValidateAgents() valid list = %v", err)
	}
}

func TestInvalidRoutedClaimAllowAdmitsNothing(t *testing.T) {
	a := Agent{Name: "dog", RoutedClaimAllow: []string{"warrant"}}
	if a.RoutedClaimFilter().Allows([]string{"warrant"}, nil) {
		t.Fatal("an unparseable routed_claim_allow must admit nothing, never widen to everything")
	}
}

type routedFilterCase struct {
	name   string
	labels []string
	md     map[string]string
	want   bool
}

func routedFilterCases() []routedFilterCase {
	return []routedFilterCase{
		{"plain bug", nil, nil, false},
		{"code task with other labels", []string{"lane:ask", "awaiting-review"}, nil, false},
		{"warrant", []string{"warrant"}, nil, true},
		{"warrant with whitespace", []string{" warrant "}, nil, true},
		{"dog-ok", []string{"lane:show", "dog-ok"}, nil, true},
		{"label case differs", []string{"Warrant"}, nil, false},
		{"dog formula root", nil, map[string]string{beadmeta.FormulaNameMetadataKey: "mol-dog-reaper"}, true},
		{"dog formula step", nil, map[string]string{beadmeta.StepIDMetadataKey: "mol-dog-reaper.scan"}, true},
		{"exact formula step", nil, map[string]string{beadmeta.StepIDMetadataKey: "mol-shutdown-dance.check"}, true},
		{"exact formula needs full name", nil, map[string]string{beadmeta.StepIDMetadataKey: "mol-shutdown-dance-v2.check"}, false},
		{"code formula step", nil, map[string]string{beadmeta.StepIDMetadataKey: "mol-polecat-work.implement"}, false},
		{"formula name wins over step id", nil, map[string]string{beadmeta.FormulaNameMetadataKey: "mol-polecat-work", beadmeta.StepIDMetadataKey: "mol-dog-x"}, false},
	}
}

func TestRoutedClaimFilterAllows(t *testing.T) {
	agent := routedFilterAgent()
	f := agent.RoutedClaimFilter()
	for _, tc := range routedFilterCases() {
		if got := f.Allows(tc.labels, tc.md); got != tc.want {
			t.Errorf("%s: Allows = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !(RoutedClaimFilter{}).Allows(nil, nil) {
		t.Error("the zero filter must admit every row")
	}
}

// The jq rendering must agree with the Go predicate on every case: the worker
// query uses one, the controller and the hook the other.
func TestRoutedClaimFilterJQMatchesGo(t *testing.T) {
	requireJQ(t)
	agent := routedFilterAgent()
	f := agent.RoutedClaimFilter()
	for _, tc := range routedFilterCases() {
		row := routedFilterRow("x", "task", tc.labels, tc.md)
		script := "printf '%s' " + shellquote.Quote(row) + " | jq " + shellquote.Quote(f.jqPredicate())
		got, stderr, exit := runShellCommandCapture(t, script, []string{"PATH=" + os.Getenv("PATH")})
		if exit != 0 {
			t.Fatalf("%s: jq: exit %d: %s", tc.name, exit, stderr)
		}
		if want := map[bool]string{true: "true", false: "false"}[tc.want]; strings.TrimSpace(got) != want {
			t.Errorf("%s: jq predicate = %s, want %s", tc.name, got, want)
		}
	}
}

func routedFilterFakeBD(rows string) string {
	return `#!/bin/sh
case "$1" in
  ready)
    case "$*" in
      *"--assignee"*) printf '[]' ;;
      *"gc.run_target"*) printf '[]' ;;
      *"gc.routed_to=` + routedFilterPool + `"*) printf '%s' '` + rows + `' ;;
      *) printf '[]' ;;
    esac ;;
  *) printf '[]' ;;
esac
`
}

// Both ways: a routed bug at the head is skipped, the warrant behind it is served.
func TestEffectiveWorkQuerySkipsRoutedBeadTheFilterRefuses(t *testing.T) {
	requireJQ(t)
	rows := `[` + routedFilterRow("bug-1", "bug", nil, nil) + `,` +
		routedFilterRow("task-2", "task", []string{"lane:ask"}, nil) + `,` +
		routedFilterRow("warrant-3", "task", []string{"warrant"}, nil) + `]`
	out := runEffectiveWorkQuery(t, routedFilterAgent(), map[string]string{
		"GC_SESSION_ORIGIN": "ephemeral",
		"GC_ALIAS":          "gastown.dog-1",
	}, routedFilterFakeBD(rows))
	if ids := workQueryOutputIDOrder(t, strings.TrimSpace(out)); len(ids) != 1 || ids[0] != "warrant-3" {
		t.Fatalf("EffectiveWorkQuery() ids = %v, want [warrant-3] behind the refused bug and task", ids)
	}
}

func TestEffectiveWorkQueryServesDogOKBead(t *testing.T) {
	requireJQ(t)
	rows := `[` + routedFilterRow("bug-1", "bug", []string{"dog-ok"}, nil) + `]`
	out := runEffectiveWorkQuery(t, routedFilterAgent(), map[string]string{
		"GC_SESSION_ORIGIN": "ephemeral",
		"GC_ALIAS":          "gastown.dog-1",
	}, routedFilterFakeBD(rows))
	if ids := workQueryOutputIDOrder(t, strings.TrimSpace(out)); len(ids) != 1 || ids[0] != "bug-1" {
		t.Fatalf("EffectiveWorkQuery() ids = %v, want [bug-1]: dog-ok admits a bug", ids)
	}
}

func TestEffectiveWorkQueryRefusesOnlyRefusedRows(t *testing.T) {
	requireJQ(t)
	rows := `[` + routedFilterRow("bug-1", "bug", nil, nil) + `]`
	out := runEffectiveWorkQuery(t, routedFilterAgent(), map[string]string{
		"GC_SESSION_ORIGIN": "ephemeral",
		"GC_ALIAS":          "gastown.dog-1",
	}, routedFilterFakeBD(rows))
	if strings.TrimSpace(out) != "[]" {
		t.Fatalf("EffectiveWorkQuery() = %q, want [] when the only routed row is refused", out)
	}
	// Without the filter the same row is served: the default is unchanged.
	plain := routedFilterAgent()
	plain.RoutedClaimAllow = nil
	out = runEffectiveWorkQuery(t, plain, map[string]string{
		"GC_SESSION_ORIGIN": "ephemeral",
		"GC_ALIAS":          "gastown.dog-1",
	}, routedFilterFakeBD(rows))
	if ids := workQueryOutputIDOrder(t, strings.TrimSpace(out)); len(ids) != 1 || ids[0] != "bug-1" {
		t.Fatalf("unfiltered EffectiveWorkQuery() ids = %v, want [bug-1]", ids)
	}
}

// A payload jq cannot read serves nothing and fails the query, naming the
// cause: an empty queue would drain seats the controller keeps starting.
func TestEffectiveWorkQueryRoutedFilterFailsClosed(t *testing.T) {
	requireJQ(t)
	a := routedFilterAgent()
	for _, payload := range []string{`not-json`, `{"error":"boom"}`} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "bd"), []byte(routedFilterFakeBD(payload)), 0o755); err != nil {
			t.Fatalf("write fake bd: %v", err)
		}
		stdout, stderr, exit := runShellCommandCapture(t, a.EffectiveWorkQuery(), []string{
			"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"GC_SESSION_ORIGIN=ephemeral",
			"GC_ALIAS=gastown.dog-1",
		})
		if exit == 0 || stdout != "" {
			t.Fatalf("%s: exit %d, stdout %q; want a failed query that serves nothing", payload, exit, stdout)
		}
		if !strings.Contains(stderr, "routed claim filter failed") {
			t.Fatalf("%s: stderr = %q, want the cause named", payload, stderr)
		}
	}
}

// limitedFakeBD serves each routed read its rows, cut to the --limit asked for.
func limitedFakeBD(routed, legacy, ephemeral []string) string {
	array := func(rows []string) string { return "'[" + strings.Join(rows, ",") + "]'" }
	return `#!/bin/sh
limit=0
for a in "$@"; do case "$a" in --limit=*) limit=${a#--limit=} ;; esac; done
emit() { printf '%s' "$1" | jq -c "if $limit > 0 then .[:$limit] else . end"; }
case "$1" in
  ready)
    case "$*" in
      *"--assignee"*) printf '[]' ;;
      *"gc.run_target="*) emit ` + array(legacy) + ` ;;
      *"gc.routed_to="*) emit ` + array(routed) + ` ;;
      *) printf '[]' ;;
    esac ;;
  query)
    case "$*" in
      *"status=open"*) emit ` + array(ephemeral) + ` ;;
      *) printf '[]' ;;
    esac ;;
  *) printf '[]' ;;
esac
`
}

// refusedRows returns n rows the dog refuses, shaped by md.
func refusedRows(n int, md map[string]string) []string {
	rows := make([]string, n)
	for i := range rows {
		rows[i] = routedFilterRow(fmt.Sprintf("bug-%02d", i), "bug", nil, md)
	}
	return rows
}

func routedFilterQueryIDs(t *testing.T, bd string) []string {
	t.Helper()
	out := runEffectiveWorkQuery(t, routedFilterAgent(), map[string]string{
		"GC_SESSION_ORIGIN": "ephemeral",
		"GC_ALIAS":          "gastown.dog-1",
	}, bd)
	return workQueryOutputIDOrder(t, strings.TrimSpace(out))
}

// Refused rows must not fill the bounded legacy reads and hide allowed work.
func TestEffectiveWorkQueryServesAllowedRowBehindRefusedLegacyRows(t *testing.T) {
	requireJQ(t)
	legacy := map[string]string{
		beadmeta.RoutedToMetadataKey:  "",
		beadmeta.RunTargetMetadataKey: routedFilterPool,
		beadmeta.KindMetadataKey:      beadmeta.KindWorkflow,
	}
	allowed := routedFilterRow("zz-warrant", "task", []string{"warrant"}, legacy)
	ids := routedFilterQueryIDs(t, limitedFakeBD(nil, append(refusedRows(25, legacy), allowed), nil))
	if len(ids) != 1 || ids[0] != "zz-warrant" {
		t.Fatalf("legacy workflow read ids = %v, want [zz-warrant]", ids)
	}
	allowed = routedFilterRow("zz-warrant", "task", []string{"warrant"}, nil)
	ids = routedFilterQueryIDs(t, limitedFakeBD(nil, nil, append(refusedRows(25, nil), allowed)))
	if len(ids) != 1 || ids[0] != "zz-warrant" {
		t.Fatalf("ephemeral read ids = %v, want [zz-warrant]", ids)
	}
}

// The worker's claim window holds the first rows the filter admits, as the
// controller ranks them: refused rows take no place in it.
func TestEffectiveWorkQueryClaimWindowCountsOnlyAllowedRows(t *testing.T) {
	requireJQ(t)
	allowed := routedFilterRow("allowed", "task", []string{"warrant"}, nil)
	bound := routedFilterRow("bound", "task", []string{"warrant"}, map[string]string{beadmeta.WorkDirMetadataKey: "/wt/bound"})
	ids := routedFilterQueryIDs(t, limitedFakeBD(append(refusedRows(RoutedReadyClaimWindow-1, nil), allowed, bound), nil, nil))
	if strings.Join(ids, ",") != "allowed,bound" {
		t.Fatalf("mixed queue ids = %v, want [allowed bound]", ids)
	}
	many := make([]string, RoutedReadyClaimWindow+5)
	for i := range many {
		many[i] = routedFilterRow(fmt.Sprintf("warrant-%02d", i), "task", []string{"warrant"}, nil)
	}
	if ids := routedFilterQueryIDs(t, limitedFakeBD(many, nil, nil)); len(ids) != RoutedReadyClaimWindow {
		t.Fatalf("claim window holds %d rows, want %d", len(ids), RoutedReadyClaimWindow)
	}
}

func TestPoolDemandCountSkipsRoutedBeadTheFilterRefuses(t *testing.T) {
	requireJQ(t)
	rows := `[` + routedFilterRow("bug-1", "bug", nil, nil) + `,` +
		routedFilterRow("warrant-2", "task", []string{"warrant"}, nil) + `,` +
		routedFilterRow("step-3", "task", nil, map[string]string{beadmeta.StepIDMetadataKey: "mol-dog-reaper.scan"}) + `]`
	a := routedFilterAgent()
	out := runShellWithFakeBd(t, a.EffectivePoolDemandQuery(), nil, routedFilterFakeBD(rows))
	if strings.TrimSpace(out) != "2" {
		t.Fatalf("EffectivePoolDemandQuery() = %q, want 2 (the bug is not dog demand)", out)
	}
	a.RoutedClaimAllow = nil
	out = runShellWithFakeBd(t, a.EffectivePoolDemandQuery(), nil, routedFilterFakeBD(rows))
	if strings.TrimSpace(out) != "3" {
		t.Fatalf("unfiltered EffectivePoolDemandQuery() = %q, want 3", out)
	}
}

// An agent without routed_claim_allow builds exactly the query it built before
// the field existed.
func TestRoutedClaimAllowUnsetLeavesQueriesUnchanged(t *testing.T) {
	a := Agent{Name: "dog", BindingName: "gastown"}
	if got, want := a.EffectiveWorkQuery(), buildWorkQueryReference(&a); got != want {
		t.Fatalf("EffectiveWorkQuery changed for an unfiltered agent")
	}
	if got, want := a.EffectivePoolDemandQuery(), poolDemandCountShell(a.poolDemandTarget(), QueryTopology{}, RoutedClaimFilter{}); got != want {
		t.Fatalf("EffectivePoolDemandQuery changed for an unfiltered agent")
	}
	if strings.Contains(a.EffectivePoolDemandQuery(), "startswith") || strings.Contains(a.EffectiveWorkQuery(), `"warrant"`) {
		t.Fatal("unfiltered queries must carry no routed claim filter")
	}
}

// buildWorkQueryReference rebuilds the unfiltered work query from the
// pre-filter builders.
func buildWorkQueryReference(a *Agent) string {
	topo := QueryTopology{}
	return shellquote.Join([]string{
		"sh", "-c",
		standardAssignedWorkQueryScript(topo) +
			poolDemandOriginGateScriptWithGraphAnchorFallback() +
			poolDemandFirstRowFunctionScript(topo, RoutedClaimFilter{}) +
			assignedGraphWorkflowAnchorReadyFunctionScript(topo, RoutedClaimFilter{}) +
			`probe_assigned_graph_anchor_ready "$1"; ` +
			graphWorkflowAnchorFallbackBeforeFreshPoolScript() +
			`probe_pool_demand "$1"; ` +
			`printf "[]"`, "--", a.poolDemandTarget(),
	})
}

func TestRoutedClaimAllowPatchApplies(t *testing.T) {
	cfg := &City{Agents: []Agent{{Name: "dog"}}}
	err := ApplyPatches(cfg, Patches{Agents: []AgentPatch{{Name: "dog", RoutedClaimAllow: []string{"label:warrant", "label:dog-ok"}}}})
	if err != nil {
		t.Fatalf("ApplyPatches: %v", err)
	}
	if got := cfg.Agents[0].RoutedClaimAllow; len(got) != 2 || got[1] != "label:dog-ok" {
		t.Fatalf("RoutedClaimAllow after patch = %v", got)
	}
}

// Negative control (gc-snsf.101): the dog patch narrows the dog only. Every
// other pool keeps the exact queries it had, so a bead routed to pi is still
// served to pi.
func TestRoutedClaimAllowPatchLeavesOtherPoolsAlone(t *testing.T) {
	cfg := &City{Agents: []Agent{{Name: "dog"}, {Name: "pi"}}}
	dogWork, piWork, piDemand := cfg.Agents[0].EffectiveWorkQuery(), cfg.Agents[1].EffectiveWorkQuery(), cfg.Agents[1].EffectiveScaleCheck()
	err := ApplyPatches(cfg, Patches{Agents: []AgentPatch{{Name: "dog", RoutedClaimAllow: []string{"label:dog-ok", "formula:mol-dog-*"}}}})
	if err != nil {
		t.Fatalf("ApplyPatches: %v", err)
	}
	if cfg.Agents[0].EffectiveWorkQuery() == dogWork {
		t.Fatal("the patch did not narrow the dog's work query")
	}
	if cfg.Agents[1].EffectiveWorkQuery() != piWork || cfg.Agents[1].EffectiveScaleCheck() != piDemand {
		t.Fatal("the dog patch changed pi's queries")
	}
	if !cfg.Agents[1].RoutedClaimFilter().Allows([]string{"lane:ask"}, nil) {
		t.Fatal("pi refuses a code bead after the dog patch")
	}
}
