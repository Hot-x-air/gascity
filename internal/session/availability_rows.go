package session

import (
	"fmt"
	"sync"

	"github.com/gastownhall/gascity/internal/beads"
)

// ReadAvailabilityRows reads every session row of store, closed rows
// included, and returns store with its List answered from those rows. The
// alias and session-name availability checks look up one identifier with up
// to five metadata queries, and each query that includes closed rows scans the
// whole ledger. Over this view all of them cost the one read, and any number
// of checks can share it. Other operations still reach store.
//
// The rows are as old as the read, so a caller that proves an identifier free
// must already hold its lock when it calls this. A failed or partial read
// fails every List, so a check over it fails closed.
func ReadAvailabilityRows(store beads.SessionStore) beads.SessionStore {
	if store == (beads.SessionStore{}) {
		return store
	}
	// The legs are ListAllSessionBeads's union, read together: by type, and
	// by label for a repairable row whose type is empty.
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
			rows[i], errs[i] = store.List(query)
		})
	}
	wg.Wait()
	view := &availabilityRowsStore{Store: store.Store}
	switch {
	case errs[0] != nil && !beads.IsIssueTypeRefused(errs[0]):
		view.err = errs[0]
	case errs[1] != nil:
		view.err = errs[1]
	}
	view.rows = append(rows[0], rows[1]...)
	return beads.SessionStore{Store: view}
}

// availabilityRowsStore is ReadAvailabilityRows's view. A row both legs read
// is held twice; ExactMetadataSessionCandidates dedupes by ID.
type availabilityRowsStore struct {
	beads.Store
	rows []beads.Bead
	err  error
}

// List answers query from the rows already read.
func (s *availabilityRowsStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if s.err != nil {
		return nil, s.err
	}
	// The read chose the tier (the store's default). Filtering by tier again
	// would drop the ephemeral rows a widened store returned.
	query.TierMode = beads.TierBoth
	return beads.ApplyListQuery(s.rows, query), nil
}
