package workrecord

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// PRURLMetadataKey is the bead metadata key holding the GitHub pull-request URL
// a worker shipped its work through. It is the same key the Pi worker close
// guard reads (worker-live-guard.js checkBeadClose) to satisfy the presence
// half of the close-proof rule; this package adds the merge-state half. It is a
// bare, non-"gc."-prefixed key by long-standing city convention (the guard, the
// dashboard relation index, and the runproj summariser all read it verbatim),
// so it is declared here next to its only gate reader rather than moved into
// the gc.-namespaced work-record family.
const PRURLMetadataKey = "pr_url"

// PRMergeProbe reports whether the pull request at prURL is merged. It is
// injected so the rule is unit-testable without network, mirroring how
// ValidateOnClose injects commitReachable. A nil error means the probe ANSWERED
// and merged is authoritative; a non-nil error means the probe could not answer
// (GitHub unreachable, gh unauthenticated, rate-limited, timed out) and the
// caller fails closed — an unanswered probe is a violation, not a pass.
type PRMergeProbe func(prURL string) (merged bool, probeErr error)

// PRMergedOnClose checks a shipped bead's linked pull request against the
// mayor's close-proof rule (gc-snsf.55): a shipped outcome that names a pr_url
// must point at a MERGED pull request. It returns a human-readable message for
// each violation (empty slice ⇒ satisfied), the same shape ValidateOnClose
// returns, so a door can append these to its existing violation list.
//
// Scope — deliberately narrow, per the mayor's ruling:
//   - Only applies to a GATED bead (see Gated) — the same population
//     ValidateOnClose covers, so the two clauses never disagree about coverage.
//   - Only applies when the typed outcome is "shipped". no-op / blocked /
//     abandoned carry no ship artifact by design and are judged by their own
//     rules, not by a merge state.
//   - Only applies when the bead actually carries a non-empty pr_url. A shipped
//     bead with no pr_url is the existing commit-reachability clause's job; this
//     clause adds only the "PR present but not merged" case, which is exactly
//     the overnight failure (gc-snsf.2/.3/.4/.8/.12/.71 closed with open PRs).
//
// Fail-closed: a probe that cannot answer is a violation naming the probe error,
// so under enforcement the close is refused and the worker leaves the bead open
// (awaiting-review) rather than closing on an unverifiable PR. This mirrors the
// reachability clause's fail-closed direction in ValidateOnClose.
func PRMergedOnClose(bead beads.Bead, prMerged PRMergeProbe) []string {
	if !Gated(bead) {
		return nil
	}
	if strings.TrimSpace(bead.Metadata[beadmeta.WorkOutcomeMetadataKey]) != beadmeta.WorkOutcomeShipped {
		return nil
	}
	prURL := strings.TrimSpace(bead.Metadata[PRURLMetadataKey])
	if prURL == "" {
		return nil
	}
	if prMerged == nil {
		// No probe wired: the door cannot pose the question. Degrade to a
		// violation rather than silently passing, so an enforcement-on city
		// never closes a shipped PR-bearing bead on an unasked question. A
		// door that cannot probe should not gate on this clause at all.
		return []string{fmt.Sprintf("%s %s is set but the merge-state probe is unavailable", PRURLMetadataKey, prURL)}
	}
	merged, probeErr := prMerged(prURL)
	if probeErr != nil {
		return []string{fmt.Sprintf("%s %s merge state could not be verified (fail closed): %v", PRURLMetadataKey, prURL, probeErr)}
	}
	if !merged {
		return []string{fmt.Sprintf("%s %s is not merged", PRURLMetadataKey, prURL)}
	}
	return nil
}

// PRMergedContext reports whether the pull request at prURL is merged, running
// `gh pr view` under ctx. A non-nil error means the merge state could not be
// determined — bad URL, gh unauthenticated, network failure, rate limit — and
// PRMergedOnClose turns that into a fail-closed violation. A prURL that looks
// like a flag (leading "-") is rejected outright so a malformed metadata value
// can never be parsed as a gh option, matching the guard in
// CommitReachableOnBranchContext.
//
// ctx bounds the gh subprocess: canceling it kills a probe in flight, and an
// already-done ctx stops the probe before it spawns, so an HTTP client that
// hung up or a command that was interrupted does not leave a blocking subprocess
// behind.
func PRMergedContext(ctx context.Context, prURL string) (bool, error) {
	prURL = strings.TrimSpace(prURL)
	if prURL == "" {
		return false, fmt.Errorf("empty pr_url")
	}
	if strings.HasPrefix(prURL, "-") {
		return false, fmt.Errorf("pr_url %q looks like a flag", prURL)
	}
	out, err := exec.CommandContext(ctx, "gh", "pr", "view", prURL, "--json", "state,mergedAt").Output()
	if err != nil {
		return false, err
	}
	var pr struct {
		State    string  `json:"state"`
		MergedAt *string `json:"mergedAt"`
	}
	if err := json.Unmarshal(out, &pr); err != nil {
		return false, fmt.Errorf("could not parse gh pr view output: %w", err)
	}
	if pr.MergedAt != nil && strings.TrimSpace(*pr.MergedAt) != "" {
		return true, nil
	}
	return strings.EqualFold(strings.TrimSpace(pr.State), "MERGED"), nil
}
