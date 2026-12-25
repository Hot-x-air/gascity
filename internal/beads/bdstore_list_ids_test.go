package beads_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

// idListBd answers bd list with the rows --id names (every closed row when
// there is no --id) and bd query with no rows, recording each bd list and bd
// query call.
type idListBd struct {
	mu          sync.Mutex
	lists       []string
	queries     []string
	refuseIDArg bool
	closedRows  []string
}

func (f *idListBd) runner(_, name string, args ...string) ([]byte, error) {
	full := name + " " + strings.Join(args, " ")
	if len(args) == 0 {
		return nil, fmt.Errorf("unexpected command: %s", full)
	}
	switch args[0] {
	case "query":
		f.mu.Lock()
		f.queries = append(f.queries, full)
		f.mu.Unlock()
		return []byte(`[]`), nil
	case "list":
	default:
		return nil, fmt.Errorf("unexpected command: %s", full)
	}
	f.mu.Lock()
	f.lists = append(f.lists, full)
	f.mu.Unlock()
	rows := f.closedRows
	for _, a := range args {
		if !strings.HasPrefix(a, "--id=") {
			continue
		}
		if f.refuseIDArg {
			return []byte("Error: unknown flag: --id"), errors.New("exit status 1: unknown flag: --id")
		}
		rows = strings.Split(strings.TrimPrefix(a, "--id="), ",")
	}
	var parts []string
	for _, id := range rows {
		parts = append(parts, fmt.Sprintf(`{"id":%q,"title":"t","status":"closed","issue_type":"task","created_at":"2026-12-11T00:00:00Z"}`, id))
	}
	return []byte("[" + strings.Join(parts, ",") + "]"), nil
}

func (f *idListBd) queryCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.queries...)
}

func (f *idListBd) listCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lists...)
}

// gc-snsf.247: an ID-set read of closed rows asks bd list for those IDs only, not the whole closed ledger.
func TestBdStoreListPushesIDsToBdList(t *testing.T) {
	fake := &idListBd{closedRows: []string{"gc-a", "gc-b", "gc-other-1", "gc-other-2"}}
	s := beads.NewBdStore("/city", fake.runner)
	got, err := s.List(beads.ListQuery{IDs: []string{"gc-a", "gc-b"}, TierMode: beads.TierBoth, Status: "closed"})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("rows = %d, want 2", len(got))
	}
	calls := fake.listCalls()
	if len(calls) != 1 {
		t.Fatalf("bd list calls = %v, want 1", calls)
	}
	if !strings.Contains(calls[0], "--id=gc-a,gc-b") || !strings.Contains(calls[0], "--status=closed") {
		t.Fatalf("bd list call = %q, want --id=gc-a,gc-b with --status=closed", calls[0])
	}
}

// A bd without --id latches the pushdown off and reads unnarrowed; the result
// is still exactly the requested IDs.
func TestBdStoreListIDPushdownFallsBackWhenRefused(t *testing.T) {
	fake := &idListBd{refuseIDArg: true, closedRows: []string{"gc-a", "gc-b", "gc-c"}}
	s := beads.NewBdStore("/city", fake.runner)
	for i := 0; i < 2; i++ {
		got, err := s.List(beads.ListQuery{IDs: []string{"gc-b"}, Status: "closed"})
		if err != nil {
			t.Fatalf("List %d: %v", i, err)
		}
		if len(got) != 1 || got[0].ID != "gc-b" {
			t.Fatalf("List %d = %+v, want only gc-b", i, got)
		}
	}
	calls := fake.listCalls()
	// First read: refused --id, then unnarrowed. Second read: unnarrowed only.
	if len(calls) != 3 {
		t.Fatalf("bd list calls = %d (%v), want 3", len(calls), calls)
	}
	if strings.Contains(calls[2], "--id=") {
		t.Fatalf("read after refusal still sent --id: %q", calls[2])
	}
}

// gc-snsf.247 (review F4): the same lookup's wisp leg, bd query, is narrowed
// to a single ID too, not left reading every closed wisp.
func TestBdStoreListPushesOneIDToBdQueryWispLeg(t *testing.T) {
	fake := &idListBd{closedRows: []string{"gc-a"}}
	s := beads.NewBdStore("/city", fake.runner)
	if _, err := s.List(beads.ListQuery{IDs: []string{"gc-wisp-b"}, TierMode: beads.TierBoth, Status: "closed"}); err != nil {
		t.Fatalf("List: %v", err)
	}
	queries := fake.queryCalls()
	if len(queries) != 1 {
		t.Fatalf("bd query calls = %v, want 1", queries)
	}
	want := "ephemeral=true AND status=closed AND id=gc-wisp-b"
	if !strings.Contains(queries[0], want) {
		t.Fatalf("bd query call = %q, want the clause %q", queries[0], want)
	}
}

// An ID bd query would read as a wildcard is not pushed to the wisp leg, nor is
// a set of several IDs, which bd evaluates in Go over every wisp anyway; the
// read stays unnarrowed and Go filters it.
func TestBdStoreListDoesNotPushUnsafeIDsToBdQuery(t *testing.T) {
	big := make([]string, 501)
	for i := range big {
		big[i] = fmt.Sprintf("gc-%d", i)
	}
	for _, ids := range [][]string{{"gc-*"}, {"gc-a", "gc-wisp-b"}, {"gc-a", "rig/agent.name"}, big} {
		fake := &idListBd{}
		s := beads.NewBdStore("/city", fake.runner)
		if _, err := s.List(beads.ListQuery{IDs: ids, TierMode: beads.TierBoth, Status: "closed"}); err != nil {
			t.Fatalf("List: %v", err)
		}
		for _, q := range fake.queryCalls() {
			if strings.Contains(q, "id=") {
				t.Fatalf("pushed an unsafe ID set to bd query: %q", q)
			}
		}
	}
}

// An ID set the flag cannot carry is not pushed.
func TestBdStoreListDoesNotPushUnsafeIDs(t *testing.T) {
	fake := &idListBd{closedRows: []string{"a,b"}}
	s := beads.NewBdStore("/city", fake.runner)
	if _, err := s.List(beads.ListQuery{IDs: []string{"a,b"}, Status: "closed"}); err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, c := range fake.listCalls() {
		if strings.Contains(c, "--id=") {
			t.Fatalf("pushed an ID holding a comma: %q", c)
		}
	}
}
