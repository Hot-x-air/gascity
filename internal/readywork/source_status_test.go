package readywork

import (
	"slices"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

// bdFoldedStore reads like the bd-backed store: the backing records bd's own
// statuses (blocked, deferred here), the server-side status filter is exact on
// that raw status, and every returned row is folded to Gas City's three states
// with the recorded status kept in SourceStatus (beads.mapBdStatus). Its
// client-side pass is beads.ApplyListQuery, which compares the folded status.
type bdFoldedStore struct{ beads.Store }

func (s bdFoldedStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	rows, err := s.Store.List(beads.ListQuery{Status: q.Status, TierMode: q.TierMode, AllowScan: true, IncludeClosed: q.IncludeClosed})
	if err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].SourceStatus = rows[i].Status
		if rows[i].Status != "in_progress" && rows[i].Status != "closed" {
			rows[i].Status = "open"
		}
	}
	return beads.ApplyListQuery(rows, q), nil
}

// TestReadRowsSayWhatTheStoreRecordedWhenItFolded pins gc-snsf.327: a bd-backed
// store folds bd's blocked and deferred into "open", and `--status open` lists
// them with plain open work by design, so the refinery read a blocked bead as
// open. The row now carries source_status for exactly the rows a store folded.
func TestReadRowsSayWhatTheStoreRecordedWhenItFolded(t *testing.T) {
	backing := beads.NewMemStore()
	open := mustCreate(t, backing, beads.Bead{Title: "open work", Type: "task", Assignee: "refinery"})
	blocked := mustCreate(t, backing, beads.Bead{Title: "blocked work", Type: "task", Assignee: "refinery"})
	deferred := mustCreate(t, backing, beads.Bead{Title: "deferred work", Type: "task", Assignee: "refinery"})
	inProgress := mustCreate(t, backing, beads.Bead{Title: "in progress work", Type: "task", Assignee: "refinery"})
	for id, status := range map[string]string{blocked.ID: "blocked", deferred.ID: "deferred", inProgress.ID: "in_progress"} {
		if err := backing.Update(id, beads.UpdateOpts{Status: &status}); err != nil {
			t.Fatalf("set %s: %v", status, err)
		}
	}
	folded := []Leg{testLeg("rig", bdFoldedStore{Store: backing})}

	want := map[string]string{open.ID: "", blocked.ID: "blocked", deferred.ID: "deferred"}
	rows, err := Read(folded, Query{Status: StatusOpen, Assignee: "refinery"})
	if err != nil {
		t.Fatalf("--status open: %v", err)
	}
	if len(rows) != len(want) {
		t.Fatalf("--status open answered %d rows, want %d (%v)", len(rows), len(want), want)
	}
	for _, r := range rows {
		recorded, ok := want[r.ID]
		if !ok {
			t.Errorf("--status open listed %s, want only %v", r.ID, want)
			continue
		}
		if r.Status != StatusOpen {
			t.Errorf("row %s status = %q, want the folded %q", r.ID, r.Status, StatusOpen)
		}
		if r.SourceStatus != recorded {
			t.Errorf("row %s source_status = %q, want %q", r.ID, r.SourceStatus, recorded)
		}
	}

	// Negative: a row whose status is the recorded one carries no source_status,
	// on every arm and on a store that records no raw status at all.
	for _, status := range []string{StatusInProgress, StatusClosed} {
		got, err := Read(folded, Query{Status: status})
		if err != nil {
			t.Fatalf("--status %s: %v", status, err)
		}
		for _, r := range got {
			if r.SourceStatus != "" {
				t.Errorf("--status %s row %s source_status = %q, want absent", status, r.ID, r.SourceStatus)
			}
		}
	}
	plain, err := Read([]Leg{testLeg("rig", backing)}, Query{Status: StatusOpen})
	if err != nil {
		t.Fatalf("--status open over a store that records no raw status: %v", err)
	}
	if !slices.ContainsFunc(plain, func(r ReadyBead) bool { return r.ID == open.ID }) {
		t.Fatalf("--status open over the plain store lost %s", open.ID)
	}
	for _, r := range plain {
		if r.SourceStatus != "" {
			t.Errorf("a store with no raw status gave %s source_status %q, want absent", r.ID, r.SourceStatus)
		}
	}
}
