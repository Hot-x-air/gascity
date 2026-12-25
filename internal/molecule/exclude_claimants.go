package molecule

import (
	"maps"
	"slices"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/formula"
)

// stepsWithExcludedClaimants returns steps with excluded merged into the
// gc.exclude_claimants of every step but a graph workflow root, which nobody
// can claim. A step keeps the members it declares itself. It runs on the recipe
// before the create paths split, so per-bead creation and graph-apply stamp the
// key identically and atomically with the bead. The input is not mutated.
func stepsWithExcludedClaimants(steps []formula.RecipeStep, excluded []string) []formula.RecipeStep {
	if len(excluded) == 0 {
		return steps
	}
	out := slices.Clone(steps)
	for i := range out {
		if out[i].IsRoot && out[i].Metadata[beadmeta.KindMetadataKey] == beadmeta.KindWorkflow {
			continue
		}
		out[i].Metadata = maps.Clone(out[i].Metadata)
		mergeExcludedClaimants(&out[i], excluded)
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
