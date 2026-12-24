package main

import (
	"context"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/orders"
)

type reasonedCloseRecorder struct {
	beads.Store
	reasonCalls int
	closeCalls  int
}

func (s *reasonedCloseRecorder) CloseAllWithReason(ids []string, reason string) (int, error) {
	s.reasonCalls++
	return s.Store.CloseAll(ids, map[string]string{"close_reason": reason})
}

func (s *reasonedCloseRecorder) CloseAll(ids []string, metadata map[string]string) (int, error) {
	s.closeCalls++
	return s.Store.CloseAll(ids, metadata)
}

// Production order stores are policy-wrapped, so the batch close must be
// reachable through the wrapper.
func TestCloseRunsUsesReasonedBatchCloseThroughPolicyStore(t *testing.T) {
	mem := beads.NewMemStore()
	bead, err := mem.Create(beads.Bead{Title: "order:done", Labels: []string{"order-run:done", "order-tracking"}})
	if err != nil {
		t.Fatal(err)
	}
	recorder := &reasonedCloseRecorder{Store: mem}
	wrapped := wrapStoreWithBeadPolicies(recorder, &config.City{})

	n, err := orders.NewStore(beads.OrdersStore{Store: wrapped}).CloseRuns(context.Background(), []string{bead.ID}, "done")
	if err != nil || n != 1 {
		t.Fatalf("CloseRuns() = %d, %v; want 1, nil", n, err)
	}
	if recorder.reasonCalls != 1 || recorder.closeCalls != 0 {
		t.Fatalf("reason calls = %d, CloseAll calls = %d; want 1 and 0", recorder.reasonCalls, recorder.closeCalls)
	}
}
