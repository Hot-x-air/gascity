package main

import (
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// graphWorkflowTookOver reports a plain work bead a graph workflow took over:
// the sling restamp (restampWorkBeadRouting) moved its route to
// gc.execution_routed_to and cleared gc.routed_to and gc.run_target, so the
// workflow's executable step is the job's only demand unit and the bead's empty
// pool route is deliberate. No release or recovery may give it a pool route
// back: that makes one job two claimable items, the bead and its step
// (gc-snsf.263). The takeover ends when a plain sling or gc workflow
// reopen-source hands the bead back to the pool; both drop the key. A workflow
// member (gc.root_bead_id set) or a control or topology bead (gc.kind set) is
// not a takeover: a retry or ralph attempt step carries gc.execution_routed_to
// beside its own route, and an empty route there is still a lost one. The
// generated on_death hook (config.buildOnDeath) applies the same rule in jq;
// change the two together.
func graphWorkflowTookOver(b beads.Bead) bool {
	return strings.TrimSpace(b.Metadata[beadmeta.ExecutionRoutedToMetadataKey]) != "" &&
		strings.TrimSpace(b.Metadata[beadmeta.RootBeadIDMetadataKey]) == "" &&
		strings.TrimSpace(b.Metadata[beadmeta.KindMetadataKey]) == ""
}

func legacyWorkflowRunTarget(b beads.Bead) string {
	if strings.TrimSpace(b.Metadata[beadmeta.KindMetadataKey]) != beadmeta.KindWorkflow {
		return ""
	}
	if strings.TrimSpace(b.Metadata[beadmeta.RoutedToMetadataKey]) != "" {
		return ""
	}
	return strings.TrimSpace(b.Metadata[beadmeta.RunTargetMetadataKey])
}

func routedToOrLegacyWorkflowTarget(b beads.Bead) string {
	if routedTo := strings.TrimSpace(b.Metadata[beadmeta.RoutedToMetadataKey]); routedTo != "" {
		return routedTo
	}
	return legacyWorkflowRunTarget(b)
}

func routedToAndLegacyWorkflowCandidates(b beads.Bead) []string {
	routedTo := strings.TrimSpace(b.Metadata[beadmeta.RoutedToMetadataKey])
	legacy := legacyWorkflowRunTarget(b)
	if routedTo == "" {
		if legacy == "" {
			return nil
		}
		return []string{legacy}
	}
	return []string{routedTo}
}
