package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/orders"
)

func TestGateOpenWorkBoundedTimesOutSoLaterOrdersDispatch(t *testing.T) {
	// vc-6qh1 #2: a gate that exceeds its bound must return an error so the
	// dispatch loop skips THAT order and continues to the rest (the existing
	// `if err != nil { continue }` is fail-closed-but-continue). Without the
	// bound a wedged gate blocks every later order on the tick.
	started := make(chan struct{})
	_, err := gateOpenWorkBounded(context.Background(), 10*time.Millisecond, "order:heavy", func() (bool, error) {
		close(started)
		time.Sleep(500 * time.Millisecond)
		return false, nil
	})
	if err == nil {
		t.Fatal("gate exceeding the bound must return a timeout error so the order is skipped")
	}
	<-started // the gate did run (and is left to finish on its own).
}

func TestGateOpenWorkBoundedReturnsFastResult(t *testing.T) {
	has, err := gateOpenWorkBounded(context.Background(), time.Second, "order:x", func() (bool, error) {
		return true, nil
	})
	if err != nil {
		t.Fatalf("fast gate must not error: %v", err)
	}
	if !has {
		t.Fatal("fast gate must return the real has-open-work result")
	}
}

func TestGateOpenWorkBoundedHonorsDispatchContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := gateOpenWorkBounded(ctx, time.Second, "order:x", func() (bool, error) {
		time.Sleep(100 * time.Millisecond)
		return false, nil
	})
	if err == nil {
		t.Fatal("a canceled dispatch context must abort the gate (skip + continue)")
	}
}

func TestGateOpenWorkBoundedPropagatesGateError(t *testing.T) {
	wantErr := context.DeadlineExceeded
	_, err := gateOpenWorkBounded(context.Background(), time.Second, "order:x", func() (bool, error) {
		return false, wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("gate error must propagate unchanged: got %v, want %v", err, wantErr)
	}
}

// slowGateReadStore can hold the open-work gate's shared index read until a
// test releases it, counts its calls, and tracks in-flight reads so a test can
// wait for the background refresh to finish. It reuses countAndDelayGateQuery
// (the single direct-sleep site shared by the gate tests) so this file adds no
// fixed_sleep debt.
type slowGateReadStore struct {
	beads.Store

	mu        sync.Mutex
	gateCalls int
	active    int
	hold      chan struct{}
}

func (s *slowGateReadStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if !isOrderGateListQuery(q) {
		return s.Store.List(q)
	}
	s.mu.Lock()
	hold := s.hold
	s.active++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.active--
		s.mu.Unlock()
	}()
	countAndDelayGateQuery(&s.mu, &s.gateCalls, 0)
	if hold != nil {
		<-hold
	}
	return s.Store.List(q)
}

func (s *slowGateReadStore) setGateHold(hold chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hold = hold
}

func (s *slowGateReadStore) gateReadsIdle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active == 0
}

func sharedGateCacheLen(c *orderDispatchSharedIndexCache) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// seedNotDueOrder creates a cooldown order whose last run is 30 minutes old,
// so a tick at now is not due yet and a tick at now+31m is (interval 1h).
func seedNotDueOrder(t *testing.T, store beads.Store, now time.Time) []orders.Order {
	t.Helper()
	if _, err := store.Create(beads.Bead{
		Title:     "recent run",
		Type:      "molecule",
		Labels:    []string{"order-run:test-order"},
		CreatedAt: now.Add(-30 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	return []orders.Order{{
		Name:     "test-order",
		Trigger:  "cooldown",
		Interval: "1h",
		Exec:     "true",
	}}
}

// TestOrderDispatchGateAnswersFromFreshSharedReadWhenRefreshIsSlow covers the
// gc-aq66vb contract for a read slower than orderGateTimeout: once a finished
// answer is in hand, the next tick's gate answers from it after the short
// refresh grace instead of timing out for the full gate bound. Before this
// change the slow refresh timed the non-idempotent order's gate out and the
// due order was skipped.
func TestOrderDispatchGateAnswersFromFreshSharedReadWhenRefreshIsSlow(t *testing.T) {
	prevTimeout := orderGateTimeout
	prevAge := orderGateMaxAnswerAge
	orderGateTimeout = 200 * time.Millisecond
	orderGateMaxAnswerAge = 3 * time.Minute
	defer func() {
		orderGateTimeout = prevTimeout
		orderGateMaxAnswerAge = prevAge
	}()

	base := &createdAtOverrideStore{Store: beads.NewMemStore()}
	store := &slowGateReadStore{Store: base}
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	aa := seedNotDueOrder(t, store, now)
	ad := buildOrderDispatcherFromListExec(aa, store, nil, successfulExec, nil)
	if ad == nil {
		t.Fatal("expected non-nil dispatcher")
	}
	m := ad.(*memoryOrderDispatcher)
	cityPath := t.TempDir()

	// Tick 1: a fast read fills the shared gate cache; the order is not due.
	ad.dispatch(context.Background(), cityPath, now)
	ad.drain(context.Background())
	if got := len(trackingBeads(t, store, "order-run:test-order")); got != 1 {
		t.Fatalf("tick 1: order-run beads = %d, want the seed only", got)
	}
	awaitCond(t, func() bool { return sharedGateCacheLen(m.sharedGateIndex()) > 0 }, "shared gate read to finish")
	awaitCond(t, store.gateReadsIdle, "tick 1 gate read to finish")

	// Tick 2: hold the shared read well past orderGateTimeout, but the fresh
	// snapshot from tick 1 must still let the due order through its gate.
	hold := make(chan struct{})
	store.setGateHold(hold)
	ad.dispatch(context.Background(), cityPath, now.Add(31*time.Minute))
	ad.drain(context.Background())
	if got := len(trackingBeads(t, store, "order-run:test-order")); got != 2 {
		close(hold)
		t.Fatalf("tick 2: order-run beads = %d, want seed + tracking bead (gate must answer from the fresh shared read, not time out)", got)
	}
	close(hold)
	awaitCond(t, store.gateReadsIdle, "tick 2 background refresh to finish")
}

// TestOrderDispatchGateFailsClosedWithoutFreshSharedRead is the other half of
// gc-aq66vb: a finished answer older than orderGateMaxAnswerAge must never
// serve a gate. With the snapshot expired and the live read slower than
// orderGateTimeout, the non-idempotent order still fails closed.
func TestOrderDispatchGateFailsClosedWithoutFreshSharedRead(t *testing.T) {
	prevTimeout := orderGateTimeout
	prevAge := orderGateMaxAnswerAge
	orderGateTimeout = 200 * time.Millisecond
	orderGateMaxAnswerAge = 3 * time.Minute
	defer func() {
		orderGateTimeout = prevTimeout
		orderGateMaxAnswerAge = prevAge
	}()

	base := &createdAtOverrideStore{Store: beads.NewMemStore()}
	store := &slowGateReadStore{Store: base}
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	aa := seedNotDueOrder(t, store, now)
	ad := buildOrderDispatcherFromListExec(aa, store, nil, successfulExec, nil)
	if ad == nil {
		t.Fatal("expected non-nil dispatcher")
	}
	m := ad.(*memoryOrderDispatcher)
	cityPath := t.TempDir()

	ad.dispatch(context.Background(), cityPath, now)
	ad.drain(context.Background())
	awaitCond(t, func() bool { return sharedGateCacheLen(m.sharedGateIndex()) > 0 }, "shared gate read to finish")
	awaitCond(t, store.gateReadsIdle, "tick 1 gate read to finish")

	// Expire the finished answer past the stated maximum age.
	cache := m.sharedGateIndex()
	cache.mu.Lock()
	for key, entry := range cache.entries {
		entry.finished = time.Now().Add(-(orderGateMaxAnswerAge + time.Second))
		cache.entries[key] = entry
	}
	cache.mu.Unlock()

	hold := make(chan struct{})
	store.setGateHold(hold)
	ad.dispatch(context.Background(), cityPath, now.Add(31*time.Minute))
	ad.drain(context.Background())
	if got := len(trackingBeads(t, store, "order-run:test-order")); got != 1 {
		close(hold)
		t.Fatalf("expired snapshot must not dispatch: order-run beads = %d, want the seed only", got)
	}
	close(hold)
	awaitCond(t, store.gateReadsIdle, "tick 2 background refresh to finish")
}

// TestOrderDispatchSharedGateCacheMaxAgeAndTrackingOverlay pins the cache's
// two safety rules directly: an answer older than orderGateMaxAnswerAge is not
// served, and a freshly created tracking bead widens the cached open-work
// answer (the safe direction for single-flight) so the next tick cannot miss
// the dispatch this dispatcher just launched.
func TestOrderDispatchSharedGateCacheMaxAgeAndTrackingOverlay(t *testing.T) {
	cache := newOrderDispatchSharedIndexCache()
	now := time.Now()
	const key = "city"
	cache.store(key, map[string]orderTrackingSummary{}, now, now)

	if _, ok := cache.lookup(key, now.Add(orderGateMaxAnswerAge+time.Second)); ok {
		t.Fatal("a finished read older than orderGateMaxAnswerAge must not answer a gate")
	}
	if _, ok := cache.lookup(key, now.Add(orderGateMaxAnswerAge)); !ok {
		t.Fatal("a finished read exactly at orderGateMaxAnswerAge must still answer (max age is inclusive)")
	}

	cache.markTrackingOpen(key, "order-x", now)
	entries, ok := cache.lookup(key, now)
	if !ok {
		t.Fatal("fresh snapshot vanished after overlay")
	}
	if got := entries["order-x"]; !got.openTracking || !got.openWorkTracking {
		t.Fatalf("overlay summary = %+v, want both open flags set", got)
	}
}
