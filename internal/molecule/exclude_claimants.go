package molecule

import (
	"maps"
	"slices"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/formula"
)

// stepsWithExcludedClaimants returns steps with excluded and fromMembers merged
// into the gc.exclude_claimants of every step a pour creates. A drain control
// gets excluded only: each of its items adds its own member's list, so the other
// members' would refuse sessions that may work that item. A graph workflow root
// with steps under it is left alone, as nobody can claim it; alone (a root-only
// recipe) it is the unit of work and is stamped. A step keeps the members it
// declares itself. It runs on the recipe before the create paths split, so
// per-bead creation and graph-apply stamp the key identically and atomically
// with the bead. The input is not mutated.
func stepsWithExcludedClaimants(steps []formula.RecipeStep, excluded, fromMembers []string, rootOnly bool) []formula.RecipeStep {
	all := slices.Concat(excluded, fromMembers)
	if len(all) == 0 {
		return steps
	}
	out := slices.Clone(steps)
	for i := range out {
		kind := out[i].Metadata[beadmeta.KindMetadataKey]
		if out[i].IsRoot && kind == beadmeta.KindWorkflow && !rootOnly && len(out) > 1 {
			continue
		}
		out[i].Metadata = maps.Clone(out[i].Metadata)
		if kind == beadmeta.KindDrain {
			mergeExcludedClaimants(&out[i], excluded)
		} else {
			mergeExcludedClaimants(&out[i], all)
		}
	}
	return out
}

// mergeExcludedClaimants adds excluded to step's own gc.exclude_claimants.
func mergeExcludedClaimants(step *formula.RecipeStep, excluded []string) {
	merged := beadmeta.MergeExcludedClaimants(step.Metadata[beadmeta.ExcludeClaimantsMetadataKey], excluded...)
	if merged == "" {
		return
	}
	if step.Metadata == nil {
		step.Metadata = make(map[string]string, 1)
	}
	step.Metadata[beadmeta.ExcludeClaimantsMetadataKey] = merged
}
