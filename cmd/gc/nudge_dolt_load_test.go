package main

import (
	"context"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// sessionScanCountingStore counts List calls, the reads a session-name lookup makes
// (the type and label legs of session.ListAllSessionBeads).
type sessionScanCountingStore struct {
	beads.Store
	lists int
}

func (s *sessionScanCountingStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.lists++
	return s.Store.List(q)
}

func startFakeSessionWithID(t *testing.T, fake *runtime.Fake, name, sessionID string) {
	t.Helper()
	if err := fake.Start(context.Background(), name, runtime.Config{Env: map[string]string{"GC_SESSION_ID": sessionID}}); err != nil {
		t.Fatalf("Start runtime: %v", err)
	}
	if err := fake.SetMeta(name, "GC_SESSION_ID", sessionID); err != nil {
		t.Fatalf("SetMeta(GC_SESSION_ID): %v", err)
	}
}

// gc-snsf.247: once a poller has resolved its session name to a bead id, a
// tick observes through that id and makes no session scan; a closed bead is a
// miss that falls back to the name lookup.
func TestNudgePollSessionCacheTickMakesNoSessionScan(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	base := openNudgeBeadStore(dir)
	sess, err := base.Create(beads.Bead{
		Title:    "Worker",
		Type:     session.BeadType,
		Status:   "open",
		Labels:   []string{session.LabelSession},
		Metadata: map[string]string{"alias": "worker", "session_name": "sess-worker", "provider": "codex"},
	})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}
	fake := runtime.NewFake()
	startFakeSessionWithID(t, fake, "sess-worker", sess.ID)
	store := &sessionScanCountingStore{Store: base}
	target := nudgeTarget{
		cityPath:    dir,
		agent:       config.Agent{Name: "worker"},
		resolved:    &config.ResolvedProvider{Name: "codex"},
		sessionName: "sess-worker",
	}
	cache := &nudgePollSessionCache{}

	obs, err := cache.observe(target, store, fake)
	if err != nil || !obs.Running {
		t.Fatalf("first observe = running %v, err %v; want running", obs.Running, err)
	}
	if store.lists == 0 {
		t.Fatal("first observe made no session scan; want the name lookup")
	}
	if cache.id != sess.ID {
		t.Fatalf("cached id = %q, want %q", cache.id, sess.ID)
	}

	before := store.lists
	for i := 0; i < 3; i++ {
		obs, err = cache.observe(target, store, fake)
		if err != nil || !obs.Running {
			t.Fatalf("cached observe %d = running %v, err %v; want running", i, obs.Running, err)
		}
	}
	if got := store.lists - before; got != 0 {
		t.Fatalf("cached ticks made %d session scans, want 0", got)
	}

	if err := base.Close(sess.ID); err != nil {
		t.Fatalf("Close session: %v", err)
	}
	before = store.lists
	if _, err := cache.observe(target, store, fake); err != nil {
		t.Logf("observe after close: %v", err)
	}
	if store.lists == before {
		t.Fatal("observe after the bead closed made no name lookup; want the cache to miss")
	}
	// The closed bead is never served from the cache: every later tick asks
	// the store by name again (the runtime's own GC_SESSION_ID may re-cache
	// it, exactly as an uncached observe would resolve it).
	before = store.lists
	if _, err := cache.observe(target, store, fake); err != nil {
		t.Logf("second observe after close: %v", err)
	}
	if store.lists == before {
		t.Fatal("a tick after the bead closed was served from the cache")
	}
}

// A runtime now carrying another bead's id (the name reused by a new session
// generation) is a miss, not an observation of the old bead.
func TestNudgePollSessionCacheMissesOnReusedRuntimeName(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	store := openNudgeBeadStore(dir)
	sess, err := store.Create(beads.Bead{
		Title:    "Worker",
		Type:     session.BeadType,
		Status:   "open",
		Labels:   []string{session.LabelSession},
		Metadata: map[string]string{"session_name": "sess-worker", "provider": "codex"},
	})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}
	fake := runtime.NewFake()
	startFakeSessionWithID(t, fake, "sess-worker", "gc-someone-else")
	target := nudgeTarget{
		cityPath:    dir,
		agent:       config.Agent{Name: "worker"},
		resolved:    &config.ResolvedProvider{Name: "codex"},
		sessionName: "sess-worker",
	}
	if _, ok := workerObserveNudgeTargetByCachedID(target, sess.ID, store, fake); ok {
		t.Fatal("cached observe accepted a runtime that reports another session id")
	}
}

// gc-snsf.247: an identical pending nudge for the same session is kept once.
func TestEnqueueCoalescesIdenticalPendingNudge(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	now := time.Now().Add(-time.Minute)
	opts := queuedNudgeOptions{SessionID: "gc-sess-1"}
	first := newQueuedNudgeWithOptions("worker", "check for assigned work", "session", now, opts)
	second := newQueuedNudgeWithOptions("worker", "check for assigned work", "session", now.Add(time.Second), opts)
	second.ExpiresAt = first.ExpiresAt.Add(time.Hour)
	other := newQueuedNudgeWithOptions("worker", "review PR 12", "session", now, opts)
	for _, item := range []queuedNudge{first, second, other} {
		if err := enqueueQueuedNudge(dir, item); err != nil {
			t.Fatalf("enqueueQueuedNudge(%s): %v", item.ID, err)
		}
	}
	pending, _, _, err := listQueuedNudges(dir, "worker", time.Now())
	if err != nil {
		t.Fatalf("listQueuedNudges: %v", err)
	}
	if len(pending) != 2 {
		t.Fatalf("pending = %d, want 2 (one check-for-work, one other)", len(pending))
	}
	for _, p := range pending {
		if p.Message == "check for assigned work" {
			if p.ID != first.ID {
				t.Fatalf("kept %s, want the first %s", p.ID, first.ID)
			}
			if !p.ExpiresAt.Equal(second.ExpiresAt) {
				t.Fatalf("kept expiry %v, want the later %v", p.ExpiresAt, second.ExpiresAt)
			}
		}
	}
	// The copy got no open shadow bead.
	shadows, err := openNudgeBeadStore(dir).List(beads.ListQuery{Label: "nudge:" + second.ID, IncludeClosed: true, TierMode: beads.TierBoth})
	if err != nil {
		t.Fatalf("List shadows: %v", err)
	}
	for _, s := range shadows {
		if s.Status != "closed" {
			t.Fatalf("coalesced copy has open shadow %s", s.ID)
		}
	}

	// A different session generation is not a duplicate.
	fresh := newQueuedNudgeWithOptions("worker", "check for assigned work", "session", now, queuedNudgeOptions{SessionID: "gc-sess-2"})
	if err := enqueueQueuedNudge(dir, fresh); err != nil {
		t.Fatalf("enqueueQueuedNudge(fresh): %v", err)
	}
	pending, _, _, _ = listQueuedNudges(dir, "worker", time.Now())
	if len(pending) != 3 {
		t.Fatalf("pending = %d, want 3 after a nudge for another session", len(pending))
	}
}

// gc-snsf.247: a queued nudge whose target session bead is closed expires with
// a reason; its shadow bead is closed, not deleted. A nudge for an open
// session stays.
func TestDispatcherExpiresNudgesForClosedSession(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	store := openNudgeBeadStore(dir)
	mk := func(name string) beads.Bead {
		b, err := store.Create(beads.Bead{
			Title: name, Type: session.BeadType, Status: "open",
			Labels:   []string{session.LabelSession},
			Metadata: map[string]string{"session_name": name, "provider": "codex"},
		})
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}
		return b
	}
	closedSess, openSess := mk("sess-gone"), mk("sess-live")
	now := time.Now().Add(-time.Minute)
	dead := newQueuedNudgeWithOptions("gone", "check for assigned work", "session", now, queuedNudgeOptions{SessionID: closedSess.ID})
	live := newQueuedNudgeWithOptions("live", "check for assigned work", "session", now, queuedNudgeOptions{SessionID: openSess.ID})
	for _, item := range []queuedNudge{dead, live} {
		if err := enqueueQueuedNudge(dir, item); err != nil {
			t.Fatalf("enqueueQueuedNudge: %v", err)
		}
	}
	if err := store.Close(closedSess.ID); err != nil {
		t.Fatalf("Close session: %v", err)
	}
	openNow, err := store.Get(openSess.ID)
	if err != nil {
		t.Fatalf("Get open session: %v", err)
	}
	snapshot := newSessionBeadSnapshot([]beads.Bead{openNow})
	queue := &fileNudgeQueue{cityPath: dir, store: beads.NudgesStore{Store: store}}

	n, err := expireNudgesForClosedSessions(queue, store, snapshot, time.Now())
	if err != nil {
		t.Fatalf("expireNudgesForClosedSessions: %v", err)
	}
	if n != 1 {
		t.Fatalf("expired %d, want 1", n)
	}
	pending, _, deadItems, err := listQueuedNudges(dir, "gone", time.Now())
	if err != nil {
		t.Fatalf("listQueuedNudges(gone): %v", err)
	}
	if len(pending) != 0 || len(deadItems) != 1 || deadItems[0].LastError != nudgeClosedTargetReason {
		t.Fatalf("gone pending/dead = %d/%d (%+v), want 0/1 with reason %q", len(pending), len(deadItems), deadItems, nudgeClosedTargetReason)
	}
	livePending, _, _, _ := listQueuedNudges(dir, "live", time.Now())
	if len(livePending) != 1 {
		t.Fatalf("live pending = %d, want 1", len(livePending))
	}
	shadows, err := store.List(beads.ListQuery{Label: "nudge:" + dead.ID, IncludeClosed: true, TierMode: beads.TierBoth})
	if err != nil {
		t.Fatalf("List shadow: %v", err)
	}
	if len(shadows) != 1 {
		t.Fatalf("shadow beads = %d, want 1 (kept, not deleted)", len(shadows))
	}
	if shadows[0].Status != "closed" || shadows[0].Metadata["state"] != "expired" {
		t.Fatalf("shadow status/state = %s/%s, want closed/expired", shadows[0].Status, shadows[0].Metadata["state"])
	}
}
