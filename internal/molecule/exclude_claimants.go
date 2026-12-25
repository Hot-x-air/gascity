package molecule

import (
	"maps"
	"slices"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/formula"
)

// stepsWithExcludedClaimants returns steps with the lists of a pour stamped on
// every step it creates (stampExcludedClaimants). A graph workflow root with
// steps under it is left alone, as nobody can claim it; alone (a root-only
// recipe) it is the unit of work and is stamped. It runs on the recipe before
// the create paths split, so per-bead creation and graph-apply stamp the keys
// identically and atomically with the bead. The input is not mutated.
func stepsWithExcludedClaimants(steps []formula.RecipeStep, excluded, fromMembers []string, rootOnly bool) []formula.RecipeStep {
	if len(excluded)+len(fromMembers) == 0 {
		return steps
	}
	out := slices.Clone(steps)
	for i := range out {
		if out[i].IsRoot && out[i].Metadata[beadmeta.KindMetadataKey] == beadmeta.KindWorkflow && !rootOnly && len(out) > 1 {
			continue
		}
		out[i].Metadata = maps.Clone(out[i].Metadata)
		stampExcludedClaimants(&out[i], excluded, fromMembers)
	}
	return out
}

// stampExcludedClaimants merges excluded and fromMembers into step's own
// gc.exclude_claimants. A drain control gets excluded only: each of its items
// adds its own member's list, so the other members' would refuse sessions that
// may work that item. Any other step records in gc.member_exclude_claimants the
// names only a member put there, for a later pour that reaches a drain control.
func stampExcludedClaimants(step *formula.RecipeStep, excluded, fromMembers []string) {
	if step.Metadata[beadmeta.KindMetadataKey] == beadmeta.KindDrain {
		fromMembers = nil
	}
	named := append(beadmeta.ExcludedClaimants(step.Metadata[beadmeta.ExcludeClaimantsMetadataKey]), excluded...)
	var memberOnly []string
	for _, name := range fromMembers {
		if !slices.Contains(named, name) {
			memberOnly = append(memberOnly, name)
		}
	}
	setMergedClaimants(step, beadmeta.ExcludeClaimantsMetadataKey, slices.Concat(excluded, fromMembers))
	setMergedClaimants(step, beadmeta.MemberExcludeClaimantsMetadataKey, memberOnly)
}

// setMergedClaimants adds names to the claimant list step holds under key.
func setMergedClaimants(step *formula.RecipeStep, key string, names []string) {
	merged := beadmeta.MergeExcludedClaimants(step.Metadata[key], names...)
	if merged == "" {
		return
	}
	if step.Metadata == nil {
		step.Metadata = make(map[string]string, 1)
	}
	step.Metadata[key] = merged
}
