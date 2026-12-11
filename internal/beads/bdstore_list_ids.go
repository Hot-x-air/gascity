package beads

import "strings"

// bdListIDPushdownMax caps the IDs one bd list --id carries. A larger set
// keeps the unpushed read rather than an argument list of unbounded length.
const bdListIDPushdownMax = 500

// bdListIDPushdown returns the --id argument for ids, or false when the set
// cannot be pushed: empty, too large, or holding an ID the comma-separated
// flag cannot carry. ListQuery.Matches still filters the rows bd returns by
// exact ID, so a bd that widens --id matching changes nothing.
func bdListIDPushdown(ids []string) (string, bool) {
	if len(ids) == 0 || len(ids) > bdListIDPushdownMax {
		return "", false
	}
	for _, id := range ids {
		if id == "" || strings.ContainsAny(id, ", \t\n") {
			return "", false
		}
	}
	return "--id=" + strings.Join(ids, ","), true
}

// runBDListWithIDs runs the bd list args, narrowed to ids with --id when they
// can be pushed. Without it an ID-set read lists every row its other filters
// match and drops the rest in Go: the ready path's closed-blocker lookup read
// the whole closed ledger, about 30,000 rows and 30 MB, several times a minute
// (gc-snsf.247). A bd that refuses --id latches the pushdown off and the read
// is sent again unnarrowed.
func (s *BdStore) runBDListWithIDs(args []string, ids []string) ([]byte, error) {
	idArg, ok := bdListIDPushdown(ids)
	if !ok || s.listIDPushdownOff.Load() {
		return s.runBDTransientRead(args...)
	}
	narrowed := append(append([]string(nil), args...), idArg)
	out, err := s.runBDTransientRead(narrowed...)
	if err == nil || !isBdUnknownFlagError(err.Error()+"\n"+string(out), "id") {
		return out, err
	}
	s.listIDPushdownOff.Store(true)
	return s.runBDTransientRead(args...)
}

// bdQueryIDClause returns the bd query clause that narrows the wisp leg of an
// ID-set read to ids, "(id=a OR id=b ...)", or false when the set cannot be
// pushed: empty, larger than bdListIDPushdownMax, or holding an ID that is not
// a plain bead ID (isWispQueryableID; bd query treats * in an id as a
// wildcard). The bd list --id pushdown narrows only the issues leg; without
// this the same closed-blocker lookup still read every closed wisp
// (gc-snsf.247). applyListQuery still filters the rows bd returns by exact ID.
func bdQueryIDClause(ids []string) (string, bool) {
	if len(ids) == 0 || len(ids) > bdListIDPushdownMax {
		return "", false
	}
	terms := make([]string, 0, len(ids))
	for _, id := range ids {
		if !isWispQueryableID(id) {
			return "", false
		}
		terms = append(terms, "id="+id)
	}
	return "(" + strings.Join(terms, " OR ") + ")", true
}
