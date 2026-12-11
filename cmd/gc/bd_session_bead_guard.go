package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
)

// The session-bead destroy guard (gc-snsf.258). `gc bd mol burn` and
// `gc bd delete` hard-delete the beads they name. On a split city a session
// row lives in its class binding and the by-id door refuses it before bd
// runs; on a single-store city nothing stopped either verb from deleting a
// LIVE session's own row. That is what took the deacon down on 2026-12-10: a
// patrol agent burned `gc-wisp-640d`, its own session bead, believing it was
// its patrol wisp. The runtime kept running with no row, the controller
// minted a replacement row for the always-on named session, parked that row
// at drain-ack-stop-pending, and the token fence then left the orphan runtime
// alive forever, so the deacon was never recreated. A session row is ended
// through gc session close or gc session kill, which stop the runtime first;
// deleting it is never the operation a burn or delete caller means.
//
// shortcut: only the ids named on the command line are read. `delete
// --from-file` ids and the dependents `delete --cascade` or a persistent
// molecule's burn reach are not; the outage named its target directly, and
// reading those sets means a second bd listing on every burn.

// bdSessionDestroyTargets reports the ids a destructive verb names: `delete`
// and `mol burn`. ok is false for every other argv, and for a --dry-run, which
// deletes nothing. ambiguous is true when a flag outside the verb's manifest
// might have consumed an id; the caller fails closed.
func bdSessionDestroyTargets(args []string) (verb string, ids []string, ok, ambiguous bool) {
	var rest []string
	switch {
	case len(args) >= 1 && args[0] == "delete":
		verb, rest = "delete", args[1:]
	case len(args) >= 2 && args[0] == "mol" && args[1] == "burn":
		verb, rest = "mol burn", args[2:]
	default:
		return "", nil, false, false
	}
	for _, arg := range rest {
		if arg == "--" {
			break
		}
		if arg == "--dry-run" || arg == "--dry-run=true" {
			return "", nil, false, false
		}
	}
	ids, ambiguous = bdScanPositionalIDs(rest, bdSubcmdValueFlags(verb), bdSubcmdBoolFlags(verb), nil)
	return verb, ids, true, ambiguous
}

// bdSessionBeadDestroyRefusal returns the refusal for a `gc bd delete` or
// `gc bd mol burn` that names a session bead, or "" to let it through. read
// returns the bead an id names, exactly. A miss passes (bd reports it). A
// substring collision refuses: the verb would delete a bead other than the one
// named, and the guard cannot see which. Any other read failure passes with a
// notice on stderr: a store hiccup must not wedge every patrol burn, and the
// exact-ID write guard already falls through the same way.
func bdSessionBeadDestroyRefusal(args []string, read func(id string) (beads.Bead, error), stderr func(string)) string {
	verb, ids, ok, ambiguous := bdSessionDestroyTargets(args)
	if !ok {
		return ""
	}
	if ambiguous {
		return fmt.Sprintf("gc bd %s: cannot tell which beads it would delete (unrecognized flag in args %v); nothing was deleted, so no session bead can be lost to it", verb, args)
	}
	for _, id := range ids {
		bead, err := read(id)
		switch {
		case err == nil:
			if isSessionBead(bead) {
				return fmt.Sprintf("gc bd %s: refused: %s is a session bead (%s), not a molecule or work bead. Deleting it leaves its runtime alive with no row, and an always-on named session is then never recreated. End a session with gc session close %s (or gc session kill %s); burn a patrol wisp by its own id (gc bd list --assignee=\"$GC_AGENT\" --type=molecule --include-infra). Nothing was deleted.", verb, id, strings.TrimSpace(bead.Title), id, id)
			}
		case errors.Is(err, beads.ErrIDCollision):
			// Checked before ErrNotFound, which it wraps.
			return fmt.Sprintf("gc bd %s: refused: %q resolves to a different bead (substring collision), which may be a session bead; name the full id. Nothing was deleted.", verb, id)
		case errors.Is(err, beads.ErrNotFound):
			// Absent: bd answers for it.
		default:
			if stderr != nil {
				stderr(fmt.Sprintf("gc bd %s: could not read %s to check it is not a session bead (%v); forwarding to bd\n", verb, id, err))
			}
		}
	}
	return ""
}
