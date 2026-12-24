package main

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/session"
)

// slowListStore makes each List take a second and counts them. closedErr,
// when set, fails the reads that include closed rows.
type slowListStore struct {
	*beads.MemStore
	lists     atomic.Int64
	closedErr error
}

func (s *slowListStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	s.lists.Add(1)
	time.Sleep(time.Second)
	if query.IncludeClosed && s.closedErr != nil {
		return nil, s.closedErr
	}
	return s.MemStore.List(query)
}

func onePoolCity(requests int) *config.City {
	return &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Daemon:    config.DaemonConfig{MaxWakesPerTick: &requests},
		Agents:    []config.Agent{{Name: "worker", StartCommand: "true", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(20)}},
	}
}

// TestRealizePools_CreatesShareAvailabilityReads pins the cost of a create
// wave: its creates prove their identifiers against shared reads, so more
// creates do not read the session store more often or take longer.
func TestRealizePools_CreatesShareAvailabilityReads(t *testing.T) {
	measure := func(creates int) (lists int64, took time.Duration) {
		synctest.Test(t, func(t *testing.T) {
			store := &slowListStore{MemStore: beads.NewMemStore()}
			f := newPoolWaveFixture(t, onePoolCity(creates), store, map[string]int{"worker": creates})
			before, start := store.lists.Load(), time.Now()
			_, stats := f.realizeInWave()
			lists, took = store.lists.Load()-before, time.Since(start)
			if stats.creates != creates || stats.createErrors != 0 || stats.realized != creates {
				t.Fatalf("stats = %+v, want %d creates realized; stderr=%q", stats, creates, f.stderr.String())
			}
		})
		return lists, took
	}
	twoLists, twoTook := measure(2)
	allLists, allTook := measure(poolRealizeParallelism)
	t.Logf("2 creates: %d lists, %v; %d creates: %d lists, %v", twoLists, twoTook, poolRealizeParallelism, allLists, allTook)
	if allLists != twoLists || allTook != twoTook {
		t.Fatalf("%d creates cost %d lists and %v, want the %d lists and %v of 2 creates", poolRealizeParallelism, allLists, allTook, twoLists, twoTook)
	}
}

// TestRealizePools_UnreadableClosedRowsCreateNothing keeps the fail-closed
// rule over a shared read: when the store cannot answer, no create that
// shared the read writes a row.
func TestRealizePools_UnreadableClosedRowsCreateNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &slowListStore{MemStore: beads.NewMemStore(), closedErr: errors.New("store cannot answer")}
		f := newPoolWaveFixture(t, onePoolCity(4), store, map[string]int{"worker": 4})
		if _, stats := f.realizeInWave(); stats.creates != 4 || stats.createErrors != 4 {
			t.Fatalf("stats = %+v, want 4 failed creates", stats)
		}
		rows, err := store.MemStore.List(beads.ListQuery{Type: sessionBeadType, IncludeClosed: true})
		if err != nil || len(rows) != 0 {
			t.Fatalf("session rows = %v, %v, want none", rows, err)
		}
	})
}

// TestPoolAvailabilityReads_AnswerStartsAfterTheAsk pins what makes a shared
// read a lock-time proof: a create that asks while a read runs never gets
// that read's answer, and a panicking read answers everyone with an error.
func TestPoolAvailabilityReads_AnswerStartsAfterTheAsk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reads := &poolAvailabilityReads{}
		var started atomic.Int64
		read := func() poolAvailability {
			at := time.Now()
			if started.Add(1) == 3 {
				panic("injected")
			}
			time.Sleep(time.Second)
			return poolAvailability{open: []session.Info{{CreatedAt: at}}}
		}
		var wg sync.WaitGroup
		for i := range 5 {
			wg.Go(func() {
				time.Sleep(time.Duration(i) * 100 * time.Millisecond)
				asked := time.Now()
				got := reads.get(read)
				if got.err != nil || got.open[0].CreatedAt.Before(asked) {
					t.Errorf("ask %d at %v answered by %+v", i, asked, got)
				}
			})
		}
		wg.Wait()
		if got := started.Load(); got != 2 {
			t.Errorf("5 asks cost %d reads, want 2", got)
		}
		if got := reads.get(read); got.err == nil {
			t.Error("panicking read returned no error")
		}
		if got := reads.get(read); got.err != nil {
			t.Errorf("read after a panic = %v, want an answer", got.err)
		}
	})
}
