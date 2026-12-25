package main

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/gastownhall/gascity/internal/beads"
)

// TestOrderDispatchTrackingIndexConcurrentGatesAreRaceFree reproduces the
// concurrent-map-writes crash that flaked the `cmd/gc process` shard on
// unrelated PRs (gascity#3256, gascity#3261).
//
// memoryOrderDispatcher.dispatch builds ONE shared orderDispatchTrackingIndex
// (order_dispatch.go: trackingIndex := newOrderDispatchTrackingIndex(m.stderr)) and
// consults it from every order's open-work gate. gateOpenWorkBounded runs each
// gate in its own goroutine and, on a per-order timeout OR ctx cancellation,
// returns WITHOUT waiting for that goroutine (by design, to avoid stalling
// later orders — #2893). The dispatch loop then spawns the next order's gate
// goroutine. Those orphaned goroutines call hasOpenTracking / lastRunFunc
// concurrently, and both write the index's unguarded `entries`/`errs` maps in
// entriesForStore and historyEntriesForStore -> "fatal error: concurrent map
// writes". On ctx cancel the loop orphans every remaining gate at once, so the
// racing writers pile up — in CI a burst of "open-work gate ... aborted:
// context canceled" immediately precedes the crash.
//
// The test hammers a single shared index from many goroutines through the same
// public entry points the dispatch loop uses (hasOpenTracking + the lastRunFunc
// closure), with a small key fan-out so reads and writes collide on the same
// map. Under `-race` the unsynchronized access is reported deterministically;
// making orderDispatchTrackingIndex guard its maps with a mutex fixes it.
func TestOrderDispatchTrackingIndexConcurrentGatesAreRaceFree(t *testing.T) {
	idx := newOrderDispatchTrackingIndex(io.Discard)
	stores := []beads.Store{beads.NewMemStore()}

	const (
		goroutines = 64
		keyFanout  = 8
		iterations = 16
	)

	var wg sync.WaitGroup
	wg.Add(goroutines)
	start := make(chan struct{})
	for g := 0; g < goroutines; g++ {
		go func(g int) {
			defer wg.Done()
			// A small fan-out of shared store keys: goroutines sharing a key
			// race their cache writes, and goroutines on other keys read/write
			// the same backing map concurrently.
			storeKeys := []string{fmt.Sprintf("store-%d", g%keyFanout)}
			lastRun := idx.lastRunFunc(stores, storeKeys, nil)
			<-start // release all goroutines together to maximize overlap
			for i := 0; i < iterations; i++ {
				if _, err := idx.hasOpenTracking(stores, storeKeys, "order-x"); err != nil {
					t.Errorf("hasOpenTracking: %v", err)
					return
				}
				if _, err := lastRun("order-x"); err != nil {
					t.Errorf("lastRunFunc: %v", err)
					return
				}
			}
		}(g)
	}
	close(start)
	wg.Wait()
}

// heldListStore counts the reads that reach it and holds each until release is
// closed, like a store slower than orderGateTimeout.
type heldListStore struct {
	beads.Store
	release chan struct{}
	calls   atomic.Int32
	err     error
}

func (s *heldListStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.calls.Add(1)
	<-s.release
	if s.err != nil {
		return nil, s.err
	}
	return s.Store.List(q)
}

// TestOrderDispatchTrackingIndexSharesOneSlowRead pins that gates arriving while
// a store read is running wait for it. Each used to start its own copy of the
// whole-corpus scan, and the copies made a slow store slower.
func TestOrderDispatchTrackingIndexSharesOneSlowRead(t *testing.T) {
	const gates = 8
	storeKeys := []string{"city"}
	readErr := errors.New("store is down")

	for _, tc := range []struct {
		name string
		err  error
		gate func(*orderDispatchTrackingIndex, []beads.Store) error
	}{
		{name: "open work", gate: func(idx *orderDispatchTrackingIndex, stores []beads.Store) error {
			open, err := idx.hasOpenTracking(stores, storeKeys, "order-x")
			if err == nil && !open {
				return errors.New("hasOpenTracking = false, want the open run seen")
			}
			return err
		}},
		{name: "history", gate: func(idx *orderDispatchTrackingIndex, stores []beads.Store) error {
			last, err := idx.lastRunFunc(stores, storeKeys, nil)("order-x")
			if err == nil && last.IsZero() {
				return errors.New("last run is zero, want the recorded run")
			}
			return err
		}},
		{name: "failed read", err: readErr, gate: func(idx *orderDispatchTrackingIndex, stores []beads.Store) error {
			if _, err := idx.hasOpenTracking(stores, storeKeys, "order-x"); !errors.Is(err, readErr) {
				return fmt.Errorf("hasOpenTracking error = %w, want the read's own error", err)
			}
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mem := beads.NewMemStore()
				if _, err := mem.Create(beads.Bead{
					Title:  "order:order-x",
					Labels: []string{"order-run:order-x", labelOrderTracking},
				}); err != nil {
					t.Fatalf("Create: %v", err)
				}
				store := &heldListStore{Store: mem, release: make(chan struct{}), err: tc.err}
				idx := newOrderDispatchTrackingIndex(io.Discard)

				var wg sync.WaitGroup
				for range gates {
					wg.Go(func() {
						if err := tc.gate(idx, []beads.Store{store}); err != nil {
							t.Error(err)
						}
					})
				}
				synctest.Wait() // every gate now waits on the held read
				if got := store.calls.Load(); got != 1 {
					t.Errorf("reads while the first is running = %d, want 1", got)
				}
				close(store.release)
				wg.Wait()
				if err := tc.gate(idx, []beads.Store{store}); err != nil {
					t.Error(err)
				}
				if got := store.calls.Load(); got != 1 {
					t.Errorf("reads in the tick = %d, want 1", got)
				}
			})
		})
	}
}
