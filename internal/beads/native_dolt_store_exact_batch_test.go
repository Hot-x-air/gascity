package beads

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	beadslib "github.com/steveyegge/beads"
	"github.com/steveyegge/beads/issueops"
)

// What the native exact batch read must ASK for: the BatchGetter role with the
// ids, then the edges of the rows that read found, both chunked at the served
// backend's anchor cap, and no listing. The answer-equals-Get proof runs on a
// real workspace (native_dolt_store_exact_batch_embedded_test.go).

func TestNativeDoltStoreGetExactBatchAsksForTheIDsAlone(t *testing.T) {
	const n = nativeServerEdgeAnchorCap + 30
	rows := make(map[string]*beadslib.Issue, n)
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("gc-%d", i)
		ids = append(ids, id)
		rows[id] = &beadslib.Issue{ID: id, Title: id, Status: beadslib.StatusOpen, IssueType: beadslib.TypeTask, Priority: 2}
	}
	var batchReads, edgeReads [][]string
	storage := &nativeDoltReaderSpy{
		many: func(_ context.Context, req issueops.GetManyRequest) (issueops.GetManyResult, error) {
			batchReads = append(batchReads, slices.Clone(req.IDs))
			var out issueops.GetManyResult
			for _, id := range req.IDs {
				if row, ok := rows[id]; ok {
					out.Issues = append(out.Issues, cloneNativeIssueForTest(row))
				}
			}
			return out, nil
		},
		list: func(context.Context, issueops.ListRequest) (issueops.IssuePage, error) {
			t.Error("GetExactBatch sent a listing")
			return issueops.IssuePage{}, nil
		},
		edges: func(ctx context.Context, req issueops.EdgeReadRequest) (issueops.EdgeReadResult, error) {
			edgeReads = append(edgeReads, slices.Clone(req.IDs))
			return edgelessReader{}.ReadEdges(ctx, req)
		},
	}
	store := newNativeDoltStoreForTest(storage)

	found, unresolved, err := store.GetExactBatch(append(slices.Clone(ids), "gc-nope"))
	if err != nil {
		t.Fatalf("GetExactBatch: %v", err)
	}
	if len(found) != n || !slices.Equal(unresolved, []string{"gc-nope"}) {
		t.Fatalf("GetExactBatch found %d (want %d), unresolved %v (want [gc-nope])", len(found), n, unresolved)
	}
	all := append(slices.Clone(ids), "gc-nope")
	chunks := [][]string{all[:nativeServerEdgeAnchorCap], all[nativeServerEdgeAnchorCap:]}
	held := [][]string{ids[:nativeServerEdgeAnchorCap], ids[nativeServerEdgeAnchorCap:]}
	if !slices.EqualFunc(batchReads, chunks, slices.Equal[[]string]) {
		t.Errorf("batch reads = %v, want one per %d-id chunk", batchReads, nativeServerEdgeAnchorCap)
	}
	if !slices.EqualFunc(edgeReads, held, slices.Equal[[]string]) {
		t.Errorf("edge reads = %v, want the ids each batch read found, in input order", edgeReads)
	}
}

// Bead carries no counts, so no native listing may pay for them.
func TestNativeDoltStoreListingsSkipCounts(t *testing.T) {
	if !nativeListReadRequest().SkipCounts {
		t.Error("nativeListReadRequest().SkipCounts = false; every listing would compute counts no Bead carries")
	}
}

// An anchor the edge read reports missing (deleted between the two reads), a
// row whose metadata does not parse and a row answering an id nobody asked for
// are left for Get: unresolved, never answered.
func TestNativeDoltStoreGetExactBatchLeavesWhatGetMustSettleUnresolved(t *testing.T) {
	storage := &nativeDoltReaderSpy{
		many: func(context.Context, issueops.GetManyRequest) (issueops.GetManyResult, error) {
			return issueops.GetManyResult{Issues: []*beadslib.Issue{
				{ID: "gc-ok", Title: "ok", Status: beadslib.StatusClosed, IssueType: beadslib.TypeTask, Priority: 2},
				{ID: "gc-gone", Title: "gone", Status: beadslib.StatusOpen, IssueType: beadslib.TypeTask, Priority: 2},
				{ID: "gc-bad", Title: "bad", Status: beadslib.StatusOpen, IssueType: beadslib.TypeTask, Priority: 2, Metadata: []byte("{not json")},
				{ID: "gc-other", Title: "other", Status: beadslib.StatusOpen, IssueType: beadslib.TypeTask, Priority: 2},
			}}, nil
		},
		edges: func(_ context.Context, req issueops.EdgeReadRequest) (issueops.EdgeReadResult, error) {
			var out issueops.EdgeReadResult
			for _, id := range req.IDs {
				out.Anchors = append(out.Anchors, issueops.AnchorEdges{ID: id, Missing: id == "gc-gone", Edges: []*beadslib.Dependency{}})
			}
			return out, nil
		},
	}
	store := newNativeDoltStoreForTest(storage)
	found, unresolved, err := store.GetExactBatch([]string{"gc-ok", "gc-gone", "gc-bad", "gc-absent"})
	if err != nil {
		t.Fatalf("GetExactBatch: %v", err)
	}
	if len(found) != 1 || found["gc-ok"].Status != "closed" {
		t.Errorf("found = %+v, want gc-ok alone", found)
	}
	if want := []string{"gc-gone", "gc-bad", "gc-absent"}; !slices.Equal(unresolved, want) {
		t.Errorf("unresolved = %v, want %v in input order", unresolved, want)
	}
}

// A backend that refuses the batch read reports the batch itself unsupported,
// so a caller reads those ids with Get. A real failure is an
// error.
func TestNativeDoltStoreGetExactBatchReportsAnHTTPRefusalAsUnsupported(t *testing.T) {
	refused := &nativeDoltReaderSpy{
		many: func(context.Context, issueops.GetManyRequest) (issueops.GetManyResult, error) {
			return issueops.GetManyResult{}, fmt.Errorf("http client: %w", &beadslib.ErrUnsupported{Op: "BatchGetter", Backend: "http"})
		},
	}
	if _, _, err := newNativeDoltStoreForTest(refused).GetExactBatch([]string{"gc-1", "gc-2"}); !errors.Is(err, ErrExactBatchGetUnsupported) {
		t.Fatalf("GetExactBatch over a refusing reader = %v, want ErrExactBatchGetUnsupported", err)
	}
	broken := errors.New("scan: driver: bad connection")
	failing := &nativeDoltReaderSpy{
		many: func(context.Context, issueops.GetManyRequest) (issueops.GetManyResult, error) {
			return issueops.GetManyResult{}, broken
		},
	}
	if _, _, err := newNativeDoltStoreForTest(failing).GetExactBatch([]string{"gc-1"}); !errors.Is(err, broken) || errors.Is(err, ErrExactBatchGetUnsupported) {
		t.Fatalf("GetExactBatch over a failing reader = %v, want the read's own error", err)
	}
}
