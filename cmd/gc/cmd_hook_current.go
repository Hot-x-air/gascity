package main

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
)

// hookCurrentSessionFrontDoor is the session-front-door seam `gc hook current`
// reads through and a targeted step claim stamps through, overridable in tests.
var hookCurrentSessionFrontDoor = sessionCurrentClaimFrontDoor

func newHookCurrentCmd(stdout, stderr io.Writer) *cobra.Command {
	var idOnly bool
	cmd := &cobra.Command{
		Use:   "current",
		Short: "Print the work bead this session most recently claimed",
		Long: `Prints the work bead this session most recently claimed with gc hook --claim,
or the workflow step it claimed by id with gc bd update <id> --claim.

The claim protocol stamps the claimed bead id onto the calling session's own
bead, because the environment cannot name it: $GC_BEAD_ID exists only in the
controller's dispatch condition environment, never in a session shell, and no
session shell carries the id of the bead that triggered its spawn. A
demand-spawned session sees only $GC_SPAWN_ORIGIN=demand, a presence marker
that names no bead; the pool is pull. A formula step that must close the bead
it is running reads the stamp back here:

    BEAD_ID="${GC_BEAD_ID:-$(gc hook current --id-only)}"

The calling session is taken from $GC_SESSION_ID. Exits 1 when there is no
session identity and when the session has claimed nothing, so a caller that
cannot name its bead fails loudly instead of skipping its own work.`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return exitForCode(cmdHookCurrent(idOnly, stdout, stderr))
		},
	}
	cmd.Flags().BoolVar(&idOnly, "id-only", false, "print only the bead id, with no surrounding context")
	return cmd
}

// cmdHookCurrent resolves the calling session from the environment and prints
// its current claim. It is the thin env+front-door root over doHookCurrent, which
// holds the whole decision so it can be exercised without a city on disk.
func cmdHookCurrent(idOnly bool, stdout, stderr io.Writer) int {
	sessionID := strings.TrimSpace(os.Getenv("GC_SESSION_ID"))
	if sessionID == "" {
		fmt.Fprintln(stderr, "gc hook current: no session identity (set $GC_SESSION_ID); only a session that claimed work has a current bead") //nolint:errcheck
		return 1
	}
	sessFront, err := hookCurrentSessionFrontDoor()
	if err != nil {
		fmt.Fprintf(stderr, "gc hook current: %v\n", err) //nolint:errcheck
		return 1
	}
	return doHookCurrent(sessFront, sessionID, idOnly, stdout, stderr)
}

// doHookCurrent prints the bead id stamped on sessionID's bead by the claim
// protocol. It exits 1 — never 0 with empty output — when nothing is stamped:
// the whole point of the back-channel is that a step which cannot name its own
// bead must fail loudly rather than let a caller substitute an empty string and
// skip the close it owes.
func doHookCurrent(sessFront *session.Store, sessionID string, idOnly bool, stdout, stderr io.Writer) int {
	beadID, err := sessFront.CurrentClaimBeadID(sessionID)
	if err != nil {
		fmt.Fprintf(stderr, "gc hook current: %v\n", err) //nolint:errcheck
		return 1
	}
	if beadID == "" {
		fmt.Fprintf(stderr, "gc hook current: session %s has no current claim (nothing claimed through gc hook --claim, and no workflow step claimed by id)\n", sessionID) //nolint:errcheck
		return 1
	}
	if idOnly {
		fmt.Fprintln(stdout, beadID) //nolint:errcheck
		return 0
	}
	fmt.Fprintf(stdout, "%s (claimed by session %s)\n", beadID, sessionID) //nolint:errcheck
	return 0
}

// stampBdPassthroughStepClaim moves the calling session's current claim to the
// workflow step a successful `gc bd update <id> --claim` passthrough just
// claimed. before holds the rows the exact-ID guard already read, read reads
// the claimed row back, and actor is the BEADS_ACTOR the bd child ran under.
//
// The row is read back because the claim may have been made for somebody else
// (--actor): only a step this session now holds is its current claim.
func stampBdPassthroughStepClaim(bdArgs []string, before map[string]beads.Bead, read func(id string) (beads.Bead, error), actor string, stderr io.Writer) {
	sessionID := strings.TrimSpace(os.Getenv("GC_SESSION_ID"))
	if sessionID == "" || (!slices.Contains(bdArgs, "--claim") && !slices.Contains(bdArgs, "--claim=true")) {
		return
	}
	ids, ok, ambiguous := bdMutationWriteIDs(bdArgs)
	if !ok || ambiguous || len(ids) != 1 {
		return
	}
	if prior, known := before[ids[0]]; known && !isWorkflowStepBead(prior) {
		return
	}
	bead, err := read(ids[0])
	if err != nil {
		fmt.Fprintf(stderr, "gc bd: reading %s back to record it as the current claim: %v\n", ids[0], err) //nolint:errcheck // best-effort stderr
		return
	}
	assignee := strings.TrimSpace(bead.Assignee)
	if bead.Status != "in_progress" || assignee == "" || (assignee != sessionID && assignee != strings.TrimSpace(actor)) {
		return
	}
	stampTargetedStepClaim(bead, stderr)
}

// stampTargetedStepClaim records bead as the calling session's current claim
// when it is a workflow step. Without it, `gc hook current` keeps naming the
// step the last `gc hook --claim` took, which may be closed already.
//
// Only a step moves the stamp. A step's formula also claims its input work bead
// by id (mol-do-work step 1) and later closes the step `gc hook current` names,
// so a work bead must leave the stamp on the step.
//
// Best-effort like stampHookSessionCurrentClaim: the claim has committed, so a
// failure is reported on stderr and changes no exit code.
func stampTargetedStepClaim(bead beads.Bead, stderr io.Writer) {
	sessionID := strings.TrimSpace(os.Getenv("GC_SESSION_ID"))
	if sessionID == "" || !isWorkflowStepBead(bead) {
		return
	}
	if err := stampSessionCurrentClaimVia(hookCurrentSessionFrontDoor, sessionID, bead.ID); err != nil {
		fmt.Fprintf(stderr, "gc bd: recording current claim %s on session %s: %v\n", bead.ID, sessionID, err) //nolint:errcheck // best-effort stderr
	}
}

// isWorkflowStepBead reports whether bead is a step of a formula run.
func isWorkflowStepBead(bead beads.Bead) bool {
	return strings.TrimSpace(bead.Metadata[beadmeta.StepRefMetadataKey]) != ""
}
