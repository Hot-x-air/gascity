package beads

// ListPastCache lists query live from the store behind store's cache, in both
// tiers. A CachingStore answers a listing of a row it holds with its own copy
// in two cases a caller proving a name free cannot accept: a listing that
// includes closed rows prefers the cached copy, and a Live one does so for a
// few seconds after a write through the cache (refreshCachedBeads). Either
// hides what another process just wrote to that row.
//
// The cache is the one store's declared resolve targets lead to. Its backing
// is listed as it is, not followed through its own targets. A store with no
// cache there is listed itself.
func ListPastCache(store Store, query ListQuery) ([]Bead, error) {
	query.TierMode, query.Live = TierBoth, true
	if cache, ok := followConditionalWritesResolveTarget(store).(*CachingStore); ok {
		return cache.Backing().List(query)
	}
	return store.List(query)
}

// SessionStoreListing returns s with its List answered from rows, or failing
// with err when err is not nil. Other operations still reach s. The caller
// chose the rows' tiers, so List ignores the query's. A row may be in rows
// more than once, and List then returns every copy.
func SessionStoreListing(s SessionStore, rows []Bead, err error) SessionStore {
	return SessionStore{Store: &listedRowsStore{Store: s.Store, rows: rows, err: err}}
}

type listedRowsStore struct {
	Store
	rows []Bead
	err  error
}

func (s *listedRowsStore) List(query ListQuery) ([]Bead, error) {
	if s.err != nil {
		return nil, s.err
	}
	query.TierMode = TierBoth
	return ApplyListQuery(s.rows, query), nil
}
