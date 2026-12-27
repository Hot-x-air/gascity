package config

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// Routed claim filter (Agent.RoutedClaimAllow, gc-snsf.109).
//
// A pool's routed tier (Tier 3) serves every ready, unassigned bead whose
// gc.routed_to names the pool. Some pools exist for one narrow kind of work —
// the gastown dog runs warrants and utility formulas, never code delivery —
// and a bead mis-routed to them must not be claimed just because the route
// matches. RoutedClaimAllow narrows the routed tier to the beads the pool is
// for, without replacing the generated work query.
//
// The filter is one Go predicate (RoutedClaimFilter.Allows) and one jq
// rendering of it (RoutedClaimFilter.jqPredicate), and every reader that
// decides "would this pool serve this routed row?" applies one of them: the
// worker's routed tier, the scale_check count form, the controller's demand
// predicate, and gc hook --claim. A reader left out would re-open the
// demand/claim divergence the PoolDemandServeRules comment describes: a row
// the worker refuses but the controller counts spawns seats that drain.
//
// Work already assigned to a session is never filtered: the filter governs
// which routed work a seat may take, not work handed to it by identity.

const (
	// RoutedClaimAllowLabelPrefix marks a RoutedClaimAllow entry that admits
	// beads carrying a label.
	RoutedClaimAllowLabelPrefix = "label:"
	// RoutedClaimAllowFormulaPrefix marks a RoutedClaimAllow entry that
	// admits beads belonging to a formula workflow.
	RoutedClaimAllowFormulaPrefix = "formula:"
)

// RoutedClaimFilter is the parsed form of Agent.RoutedClaimAllow. The zero
// value allows everything.
type RoutedClaimFilter struct {
	// Labels admit a bead carrying any of them.
	Labels []routedClaimPattern
	// Formulas admit a bead whose formula (see RoutedClaimFormula) matches.
	Formulas []routedClaimPattern
	// denyAll admits nothing. It stands in for an unparseable list.
	denyAll bool
}

// routedClaimPattern is an exact value, or a prefix when the configured entry
// ended in "*".
type routedClaimPattern struct {
	value  string
	prefix bool
}

func (p routedClaimPattern) matches(s string) bool {
	if p.prefix {
		return strings.HasPrefix(s, p.value)
	}
	return s == p.value
}

// ParseRoutedClaimAllow parses RoutedClaimAllow entries. Each entry is
// "label:<name>" or "formula:<name>"; a name ending in "*" matches by prefix.
// An empty list parses to the zero filter, which allows everything.
func ParseRoutedClaimAllow(entries []string) (RoutedClaimFilter, error) {
	var f RoutedClaimFilter
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		var dst *[]routedClaimPattern
		var name string
		switch {
		case strings.HasPrefix(entry, RoutedClaimAllowLabelPrefix):
			dst, name = &f.Labels, strings.TrimPrefix(entry, RoutedClaimAllowLabelPrefix)
		case strings.HasPrefix(entry, RoutedClaimAllowFormulaPrefix):
			dst, name = &f.Formulas, strings.TrimPrefix(entry, RoutedClaimAllowFormulaPrefix)
		default:
			return RoutedClaimFilter{}, fmt.Errorf("routed_claim_allow entry %q must start with %q or %q", raw, RoutedClaimAllowLabelPrefix, RoutedClaimAllowFormulaPrefix)
		}
		name = strings.TrimSpace(name)
		pattern := routedClaimPattern{value: name}
		if strings.HasSuffix(name, "*") {
			pattern = routedClaimPattern{value: strings.TrimSuffix(name, "*"), prefix: true}
		}
		if pattern.value == "" || strings.Contains(pattern.value, "*") {
			return RoutedClaimFilter{}, fmt.Errorf("routed_claim_allow entry %q needs a name, with \"*\" only as its last character", raw)
		}
		*dst = append(*dst, pattern)
	}
	return f, nil
}

// RoutedClaimFilter returns the agent's parsed routed claim filter. An
// invalid list (which ValidateAgents rejects at load) yields a filter that
// admits nothing, so a bad entry can never silently widen what a seat takes.
func (a *Agent) RoutedClaimFilter() RoutedClaimFilter {
	f, err := ParseRoutedClaimAllow(a.RoutedClaimAllow)
	if err != nil {
		return RoutedClaimFilter{denyAll: true}
	}
	return f
}

// Active reports whether the filter restricts anything.
func (f RoutedClaimFilter) Active() bool {
	return f.denyAll || len(f.Labels) > 0 || len(f.Formulas) > 0
}

// RoutedClaimFormula names the formula a bead belongs to: gc.formula_name
// (set on a workflow root), else the first dot-separated segment of
// gc.step_id (a step of a formula workflow is "<formula>.<step>"). It is ""
// for a bead outside any formula. The compiler stamps gc.formula_name on retry
// and check expansions, whose gc.step_id is the bare step id.
func RoutedClaimFormula(metadata map[string]string) string {
	if name := strings.TrimSpace(metadata[beadmeta.FormulaNameMetadataKey]); name != "" {
		return name
	}
	step := strings.TrimSpace(metadata[beadmeta.StepIDMetadataKey])
	if i := strings.Index(step, "."); i >= 0 {
		step = step[:i]
	}
	return step
}

// Allows reports whether a routed bead with these labels and metadata may be
// served to, claimed by, or counted as demand for the agent. The zero filter
// allows every bead.
func (f RoutedClaimFilter) Allows(labels []string, metadata map[string]string) bool {
	if !f.Active() {
		return true
	}
	if f.denyAll {
		return false
	}
	for _, label := range labels {
		label = strings.TrimSpace(label)
		for _, p := range f.Labels {
			if p.matches(label) {
				return true
			}
		}
	}
	if len(f.Formulas) > 0 {
		if formula := RoutedClaimFormula(metadata); formula != "" {
			for _, p := range f.Formulas {
				if p.matches(formula) {
					return true
				}
			}
		}
	}
	return false
}

// jqString renders s as a jq string literal. jq string literals are JSON
// strings, so json.Marshal escapes them correctly.
func jqString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		// A Go string always marshals; keep the filter closed if it ever fails.
		return `"\u0000"`
	}
	return string(b)
}

func (p routedClaimPattern) jqTest() string {
	if p.prefix {
		return `startswith(` + jqString(p.value) + `)`
	}
	return `. == ` + jqString(p.value)
}

// jqPredicate renders Allows as a jq boolean over the row in scope. It must
// stay equivalent to Allows; TestRoutedClaimFilterJQMatchesGo runs both over
// the same rows.
func (f RoutedClaimFilter) jqPredicate() string {
	if !f.Active() {
		return `true`
	}
	if f.denyAll {
		return `false`
	}
	clauses := make([]string, 0, 2)
	if len(f.Labels) > 0 {
		tests := make([]string, len(f.Labels))
		for i, p := range f.Labels {
			tests[i] = `(` + p.jqTest() + `)`
		}
		clauses = append(clauses, `any((.labels // [])[] | tostring | gsub("^\\s+|\\s+$"; ""); `+strings.Join(tests, ` or `)+`)`)
	}
	if len(f.Formulas) > 0 {
		tests := make([]string, len(f.Formulas))
		for i, p := range f.Formulas {
			tests[i] = `(` + p.jqTest() + `)`
		}
		formula := `((` + jqMeta(beadmeta.FormulaNameMetadataKey) + ` | tostring | gsub("^\\s+|\\s+$"; "")) as $gc_fn | ` +
			`if $gc_fn != "" then $gc_fn else (` + jqMeta(beadmeta.StepIDMetadataKey) + ` | tostring | gsub("^\\s+|\\s+$"; "") | split(".") | .[0] // "") end)`
		clauses = append(clauses, `(`+formula+` | . != "" and (`+strings.Join(tests, ` or `)+`))`)
	}
	return `(` + strings.Join(clauses, ` or `) + `)`
}

// JQPredicate is the jq rendering of Allows over one row, for callers that
// must show the two agree on rows built outside this package.
func (f RoutedClaimFilter) JQPredicate() string { return f.jqPredicate() }

// routedClaimFilterScript drops, in place, the rows of the JSON array in
// shellVar the filter does not allow. Like excludeClaimantsFilterScript it
// runs right after a routed read and before the tier picks its row, so a
// refused head falls through to allowed work behind it. Unlike that filter it
// fails CLOSED and loud: when jq is missing or cannot read the rows, the query
// serves nothing, exits non-zero and names the cause, like a failed read
// (workQueryReadFailure). The filter exists to keep work away from a seat that
// must not take it, and an empty queue would drain seats the controller keeps
// starting. The zero filter renders "" and leaves the query unchanged.
func (f RoutedClaimFilter) routedClaimFilterScript(shellVar string) string {
	return f.routedClaimScript(shellVar, "")
}

// routedClaimWindowScript is routedClaimFilterScript for a tier that read its
// queue unbounded: it cuts the worker's claim window (RoutedReadyClaimWindow)
// from the rows the filter admits, not from the raw queue, so the worker and
// the controller's demand ranking see the same window. Structural workflow
// latches are dropped first, as demand does not count them.
func (f RoutedClaimFilter) routedClaimWindowScript(shellVar string) string {
	return f.routedClaimScript(shellVar, ` | [.[] | `+executableWorkflowTopologyJQ()+`] | .[:`+strconv.Itoa(RoutedReadyClaimWindow)+`]`)
}

func (f RoutedClaimFilter) routedClaimScript(shellVar, then string) string {
	if !f.Active() {
		return ""
	}
	filter := `if type == "array" then [.[] | select(` + f.jqPredicate() + `)]` + then +
		` elif . == null then [] else error("routed rows are not a JSON array") end`
	v := `"$` + shellVar + `"`
	return `if [ -n ` + v + ` ] && [ ` + v + ` != "[]" ]; then ` +
		shellVar + `=$(printf "%s" ` + v + ` | jq -c ` + shellquote.Quote(filter) + `)` +
		workQueryFailureClause("jq", "routed claim filter failed") + `; ` +
		`[ -n ` + v + ` ] || ` + shellVar + `="[]"; ` +
		`fi; `
}
