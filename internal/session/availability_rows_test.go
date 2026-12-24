package session

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

// countingListStore counts List calls and can fail them.
type countingListStore struct {
	beads.Store
	lists atomic.Int64
	err   error
}

func (s *countingListStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	s.lists.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	return s.Store.List(query)
}

func TestReadAvailabilityRowsAnswersChecksLikeTheStore(t *testing.T) {
	mem := beads.NewMemStore()
	seed := func(closed bool, beadType string, metadata map[string]string) {
		t.Helper()
		b, err := mem.Create(beads.Bead{Title: "s", Type: beadType, Labels: []string{LabelSession}, Metadata: metadata})
		if err != nil {
			t.Fatal(err)
		}
		if closed {
			if err := mem.Close(b.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	seed(false, BeadType, map[string]string{"session_name": "open-name"})
	seed(false, BeadType, map[string]string{"alias": "open-alias"})
	seed(false, BeadType, map[string]string{"agent_name": "open-agent"})
	seed(false, BeadType, map[string]string{"template": "open-template"})
	seed(false, BeadType, map[string]string{"common_name": "open-common"})
	seed(true, BeadType, map[string]string{"session_name": "closed-manual"})
	seed(true, BeadType, map[string]string{"session_name": "closed-pool", "pool_managed": "true", "session_origin": "ephemeral"})
	seed(true, BeadType, map[string]string{"alias": "closed-alias"})
	seed(false, "task", map[string]string{"session_name": "not-a-session"})

	store := &countingListStore{Store: mem}
	view := ReadAvailabilityRows(beads.SessionStore{Store: store})
	read := store.lists.Load()
	held := map[string]bool{
		"open-name": true, "open-alias": true, "open-agent": true, "open-template": true, "open-common": true,
		"closed-manual": true, "closed-pool": false, "closed-alias": false, "not-a-session": false, "free": false,
	}
	for name, want := range held {
		got := EnsureSessionNameAvailableWithConfigForOwner(view, nil, name, "", "")
		direct := EnsureSessionNameAvailableWithConfigForOwner(beads.SessionStore{Store: mem}, nil, name, "", "")
		if errors.Is(got, ErrSessionNameExists) != want || (got == nil) != (direct == nil) {
			t.Errorf("name %q: view = %v, store = %v, want held %v", name, got, direct, want)
		}
		got = EnsureAliasAvailableWithConfig(view, nil, name, "")
		direct = EnsureAliasAvailableWithConfig(beads.SessionStore{Store: mem}, nil, name, "")
		if (got == nil) != (direct == nil) {
			t.Errorf("alias %q: view = %v, store = %v", name, got, direct)
		}
	}
	if got := store.lists.Load(); got != read {
		t.Fatalf("checks over the view listed the store %d more times, want 0", got-read)
	}
}

func TestReadAvailabilityRowsKeepsEphemeralRows(t *testing.T) {
	view := &availabilityRowsStore{rows: []beads.Bead{{
		ID: "gc-wisp-1", Type: BeadType, Status: "open", Ephemeral: true,
		Metadata: map[string]string{"session_name": "held"},
	}}}
	err := EnsureSessionNameAvailableWithConfigForOwner(beads.SessionStore{Store: view}, nil, "held", "", "")
	if !errors.Is(err, ErrSessionNameExists) {
		t.Fatalf("name held by an ephemeral row = %v, want ErrSessionNameExists", err)
	}
}

func TestReadAvailabilityRowsFailsClosed(t *testing.T) {
	for name, listErr := range map[string]error{
		"error":   errors.New("list failed"),
		"partial": &beads.PartialResultError{Op: "list", Err: errors.New("leg failed")},
	} {
		store := &countingListStore{Store: beads.NewMemStore(), err: listErr}
		view := ReadAvailabilityRows(beads.SessionStore{Store: store})
		if err := EnsureSessionNameAvailableWithConfigForOwner(view, nil, "free", "", ""); !errors.Is(err, listErr) {
			t.Errorf("%s: name check = %v, want the read's error", name, err)
		}
		if err := EnsureAliasAvailableWithConfig(view, nil, "free", ""); !errors.Is(err, listErr) {
			t.Errorf("%s: alias check = %v, want the read's error", name, err)
		}
	}
}
