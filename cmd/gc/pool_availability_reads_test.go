package main

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/session"
)

// slowListStore makes each List take a second of its synctest bubble's clock
// and counts them. closedErr, when set, fails the reads that include closed
// rows.
type slowListStore struct {
	*beads.MemStore
	lists     atomic.Int64
	closedErr error
}

func (s *slowListStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	s.lists.Add(1)
	<-time.After(time.Second)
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

// assertSharedReads checks a wave of creates against what one create costs.
// With parallel creates at a time every two shared reads serve that many
// (poolAvailabilityReads), so the wave may cost two reads per batch of them:
// an upper bound, since which create asks first is up to the scheduler.
func assertSharedReads(t *testing.T, creates, parallel int, measure func(creates int) (lists int64, took time.Duration)) {
	t.Helper()
	oneLists, oneTook := measure(1)
	lists, took := measure(creates)
	reads := 2 * ((creates + parallel - 1) / parallel)
	t.Logf("1 create: %d lists, %v; %d creates: %d lists, %v, bound %d reads", oneLists, oneTook, creates, lists, took, reads)
	if oneLists == 0 || lists > int64(reads)*oneLists || took > time.Duration(reads)*oneTook {
		t.Fatalf("%d creates cost %d lists and %v, want at most %d times the %d lists and %v of one", creates, lists, took, reads, oneLists, oneTook)
	}
}

// TestRealizePools_CreatesShareAvailabilityReads pins the cost of a create
// wave: at most two reads of the session store for each
// poolRealizeParallelism creates, the number that run at once, also in a wave
// larger than that.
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
	for _, creates := range []int{poolRealizeParallelism, 2*poolRealizeParallelism + 4} {
		assertSharedReads(t, creates, poolRealizeParallelism, measure)
	}
}

// TestCreateEffect_PassSharesAvailabilityReads is the same bound for the v2
// allocator: the pool creates of one pass, run together, share their reads.
func TestCreateEffect_PassSharesAvailabilityReads(t *testing.T) {
	measure := func(creates int) (lists int64, took time.Duration) {
		synctest.Test(t, func(t *testing.T) {
			store := &slowListStore{MemStore: beads.NewMemStore()}
			cfg := workerCity(20)
			h := newCreateHarness(t, nil)
			plans := make([]createPlan, creates)
			for i := range plans {
				plans[i] = workerPlan(cfg, fmt.Sprintf("c%d", i+1), i+1)
				h.reserve(t, plans[i].ID)
			}
			start := time.Now()
			h.runAll(t, &createPass{cfg: cfg, store: store}, plans...)
			lists, took = store.lists.Load(), time.Since(start)
			for _, plan := range plans {
				if s := h.settlementOf(t, plan.ID); !s.Landed {
					t.Fatalf("settlement %+v, want a landed create", s)
				}
			}
		})
		return lists, took
	}
	assertSharedReads(t, 6, 6, measure)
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
			<-time.After(time.Second)
			return poolAvailability{open: []session.Info{{CreatedAt: at}}}
		}
		var wg sync.WaitGroup
		for i := range 5 {
			wg.Go(func() {
				<-time.After(time.Duration(i) * 100 * time.Millisecond)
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
