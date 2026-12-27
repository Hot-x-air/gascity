package session

import (
	"fmt"
	"slices"
	"sync"

	"github.com/gastownhall/gascity/internal/beads"
)

// ReadAvailabilityRows reads every session row of the store, closed rows
// included, and returns the store with its List answered from those rows. The
// alias and session-name availability checks look up one identifier with up
// to five metadata queries, and each query that includes closed rows scans the
// whole ledger. Over this view all of them cost the one read, and any number
// of checks can share it. Other operations still reach the store.
//
// The read goes past any cache (beads.ListPastCache): the cache's own copy of
// a row would hide a name another process just put on it. The rows are as old
// as the read, so a caller that proves an identifier free must already hold
// its lock when it calls this. A failed or partial read fails every List, so a
// check over it fails closed.
func (s *Store) ReadAvailabilityRows() beads.SessionStore {
	if s.store == (beads.SessionStore{}) {
		return s.store
	}
	// The legs are ListAllSessionBeads's union, read together: by type, and
	// by label for a repairable row whose type is empty. A row both legs read
	// is listed twice; ExactMetadataSessionCandidates dedupes by ID.
	queries := [...]beads.ListQuery{
		{Type: BeadType, IncludeClosed: true},
		{Label: LabelSession, IncludeClosed: true},
	}
	var rows [len(queries)][]beads.Bead
	var errs [len(queries)]error
	var wg sync.WaitGroup
	for i, query := range queries {
		wg.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					errs[i] = fmt.Errorf("session availability read panicked: %v", r)
				}
			}()
			rows[i], errs[i] = beads.ListPastCache(s.store, query)
		})
	}
	wg.Wait()
	err := errs[0]
	if err == nil || beads.IsIssueTypeRefused(err) {
		err = errs[1]
	}
	return beads.SessionStoreListing(s.store, slices.Concat(rows[:]...), err)
}
