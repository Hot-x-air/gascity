package main

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/nudgequeue"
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

// gc-snsf.247: gc session nudge queues no copy of an identical nudge already
// pending for the same session generation.
func TestSessionNudgeSkipsIdenticalPendingNudge(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	store := openNudgeBeadStore(dir)
	fake := runtime.NewFake()
	target := nudgeTarget{
		cityPath:    dir,
		agent:       config.Agent{Name: "worker"},
		resolved:    &config.ResolvedProvider{Name: "codex"},
		sessionID:   "gc-sess-1",
		sessionName: "sess-worker",
		// The alias is the queue key both generations below share, so only
		// the SessionID comparison tells their copies apart (review F9).
		alias: "worker",
	}
	for _, msg := range []string{"check for assigned work", "check for assigned work", "review PR 12", "check for assigned work"} {
		res, err := queueSessionNudgeWithNote(target, store, fake, msg, "", "")
		if err != nil || !res.queued {
			t.Fatalf("queueSessionNudgeWithNote(%q) = %+v, %v; want queued", msg, res, err)
		}
	}
	pending, _, _, err := listQueuedNudgesForTarget(dir, target, time.Now())
	if err != nil {
		t.Fatalf("listQueuedNudgesForTarget: %v", err)
	}
	if len(pending) != 2 {
		t.Fatalf("pending = %d, want 2 (one check-for-work, one other)", len(pending))
	}

	// Another session generation is not a duplicate.
	other := target
	other.sessionID = "gc-sess-2"
	if _, err := queueSessionNudgeWithNote(other, store, fake, "check for assigned work", "", ""); err != nil {
		t.Fatalf("queueSessionNudgeWithNote(other session): %v", err)
	}
	if other.agentKey() != target.agentKey() {
		t.Fatalf("generations queue under %q and %q; want one shared key", target.agentKey(), other.agentKey())
	}
	state, err := nudgequeue.LoadState(dir)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	var otherCopies int
	for _, item := range state.Pending {
		if item.SessionID == other.sessionID && item.Message == "check for assigned work" {
			otherCopies++
		}
	}
	if otherCopies != 1 {
		t.Fatalf("second generation's queued copies = %d, want 1 (not absorbed by the first's)", otherCopies)
	}
}

// closedTargetTestRuntime is a city runtime over the file store at dir with
// no nudge_dispatcher set: legacy dispatcher mode, the mode cachyos runs with
// gc nudge poll sidecars (gc-snsf.247 review F3).
func closedTargetTestRuntime(dir string, store beads.Store) *CityRuntime {
	return &CityRuntime{
		cityName:            "test-city",
		cityPath:            dir,
		cfg:                 &config.City{Workspace: config.Workspace{Name: "test-city"}},
		standaloneCityStore: store,
		stdout:              io.Discard,
		stderr:              io.Discard,
		logPrefix:           "gc test",
	}
}

// createClosedTargetTestSession creates an open session bead named name, with
// alias when it is not empty.
func createClosedTargetTestSession(t *testing.T, store beads.Store, name, alias string) beads.Bead {
	t.Helper()
	meta := map[string]string{"session_name": name, "provider": "codex"}
	if alias != "" {
		meta["alias"] = alias
	}
	b, err := store.Create(beads.Bead{
		Title: name, Type: session.BeadType, Status: "open",
		Labels:   []string{session.LabelSession},
		Metadata: meta,
	})
	if err != nil {
		t.Fatalf("Create %s: %v", name, err)
	}
	return b
}

// gc-snsf.247: a queued nudge whose target session bead is closed, and that no
// live session may adopt, expires with a reason; its shadow bead is closed,
// not deleted. A nudge for an open session stays. The pass runs from the
// nudge-mail sweep watchdog, so it runs in legacy dispatcher mode (review F3).
func TestClosedTargetExpiryRunsInLegacyDispatcherMode(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	store := openNudgeBeadStore(dir).Store
	cr := closedTargetTestRuntime(dir, store)
	if nudgeDispatcherIsSupervisor(cr.cfg) {
		t.Fatal("test city is in supervisor dispatcher mode; want legacy")
	}
	closedSess := createClosedTargetTestSession(t, store, "sess-gone", "")
	openSess := createClosedTargetTestSession(t, store, "sess-live", "")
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

	// Past the grace, so only the successor rule keeps a nudge (review N1).
	cr.runNudgeMailSweepWatchdog(cr.cfg, time.Now().Add(nudgeClosedTargetGrace+time.Minute))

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

// gc-snsf.247 review F2: a nudge fenced to a closed predecessor whose queue key
// a live successor holds is the successor's to adopt (Leg B, ga-bow, #5816).
// The expiry keeps it, and the successor's claim then takes it.
func TestClosedTargetExpiryKeepsNudgeForLiveSuccessor(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	store := openNudgeBeadStore(dir).Store
	cr := closedTargetTestRuntime(dir, store)
	pred := createClosedTargetTestSession(t, store, "sess-worker-1", "worker")
	item := newQueuedNudgeWithOptions("worker", "check for assigned work", "session", time.Now().Add(-time.Minute), queuedNudgeOptions{SessionID: pred.ID})
	if err := enqueueQueuedNudge(dir, item); err != nil {
		t.Fatalf("enqueueQueuedNudge: %v", err)
	}
	if err := store.Close(pred.ID); err != nil {
		t.Fatalf("Close predecessor: %v", err)
	}
	succ := createClosedTargetTestSession(t, store, "sess-worker-2", "worker")

	// Past the grace, so only the successor rule keeps a nudge (review N1).
	cr.runNudgeMailSweepWatchdog(cr.cfg, time.Now().Add(nudgeClosedTargetGrace+time.Minute))

	pending, _, deadItems, err := listQueuedNudges(dir, "worker", time.Now())
	if err != nil {
		t.Fatalf("listQueuedNudges: %v", err)
	}
	if len(pending) != 1 || len(deadItems) != 0 {
		t.Fatalf("pending/dead = %d/%d (%+v), want 1/0: the successor's nudge was dead-lettered", len(pending), len(deadItems), deadItems)
	}
	infos, err := loadOpenSessionInfos(store)
	if err != nil {
		t.Fatalf("loadOpenSessionInfos: %v", err)
	}
	var target nudgeTarget
	for _, info := range infos {
		if info.ID == succ.ID {
			target = resolveNudgeTargetFromSessionInfo(dir, cr.cfg, info)
		}
	}
	if target.sessionID != succ.ID {
		t.Fatalf("successor %s not in the open census %+v", succ.ID, infos)
	}
	claimed, err := claimDueQueuedNudgesForTarget(dir, target, nil, time.Now())
	if err != nil {
		t.Fatalf("claimDueQueuedNudgesForTarget: %v", err)
	}
	if len(claimed) != 1 || claimed[0].ID != item.ID {
		t.Fatalf("successor claimed %+v, want %s", claimed, item.ID)
	}
}

// fakeClosedTargetExpirer is a closedTargetNudgeExpirer over a fixed target
// list that records what it was asked to expire.
type fakeClosedTargetExpirer struct {
	targets    []string
	targetsErr error
	expireErr  error
	calls      int
	closed     map[string]bool
}

func (f *fakeClosedTargetExpirer) PendingSessionTargets() ([]string, error) {
	return f.targets, f.targetsErr
}

func (f *fakeClosedTargetExpirer) ExpireForClosedSessions(closed, _ map[string]bool, _ time.Time) (int, error) {
	f.calls++
	f.closed = closed
	if f.expireErr != nil {
		return 0, f.expireErr
	}
	return len(closed), nil
}

func TestClosedTargetExpiryReturnsQueueErrors(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	store := openNudgeBeadStore(dir).Store
	sess := createClosedTargetTestSession(t, store, "sess-closed", "")
	if err := store.Close(sess.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}
	now := time.Now().Add(nudgeClosedTargetGrace + time.Minute)
	listErr := errors.New("list pending session targets")
	expireErr := errors.New("expire closed sessions")
	for _, tc := range []struct {
		name      string
		queue     fakeClosedTargetExpirer
		wantErr   error
		wantCalls int
	}{
		{name: "list", queue: fakeClosedTargetExpirer{targetsErr: listErr}, wantErr: listErr},
		{name: "expire", queue: fakeClosedTargetExpirer{targets: []string{sess.ID}, expireErr: expireErr}, wantErr: expireErr, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var checks closedTargetNudgeChecks
			emptyCensus := func() ([]session.Info, error) { return nil, nil }
			n, err := expireNudgesForClosedSessions(&tc.queue, dir, &config.City{}, beads.SessionStore{Store: store}, emptyCensus, &checks, now)
			if n != 0 || !errors.Is(err, tc.wantErr) {
				t.Fatalf("expire = %d, %v; want 0, %v", n, err, tc.wantErr)
			}
			if tc.queue.calls != tc.wantCalls {
				t.Fatalf("ExpireForClosedSessions calls = %d, want %d", tc.queue.calls, tc.wantCalls)
			}
		})
	}
}

// gc-snsf.247 review F5: a session is expired only on a read in the same pass
// that finds it closed. One closed in an earlier pass and reopened under the
// same id keeps its nudges even when the census misses it.
func TestClosedTargetExpiryRereadsAReopenedSession(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	store := openNudgeBeadStore(dir).Store
	sess := createClosedTargetTestSession(t, store, "sess-named", "")
	if err := store.Close(sess.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}
	queue := &fakeClosedTargetExpirer{targets: []string{sess.ID}}
	emptyCensus := func() ([]session.Info, error) { return nil, nil }
	var checks closedTargetNudgeChecks
	sessions := beads.SessionStore{Store: store}
	later := time.Now().Add(nudgeClosedTargetGrace + time.Minute)
	if n, err := expireNudgesForClosedSessions(queue, dir, &config.City{}, sessions, emptyCensus, &checks, later); err != nil || n != 1 {
		t.Fatalf("first pass = %d, %v; want 1 expired", n, err)
	}
	open := "open"
	if err := store.Update(sess.ID, beads.UpdateOpts{Status: &open}); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if n, err := expireNudgesForClosedSessions(queue, dir, &config.City{}, sessions, emptyCensus, &checks, later); err != nil || n != 0 {
		t.Fatalf("pass after reopen = %d, %v; want 0 (the store says open)", n, err)
	}
	if queue.calls != 1 {
		t.Fatalf("ExpireForClosedSessions calls = %d, want 1", queue.calls)
	}
}

// gc-snsf.247 review N1: a closed session keeps its queued nudges for
// nudgeClosedTargetGrace after it closed, so a seat that restarts keeps them
// for its successor; once the grace has passed they expire.
func TestClosedTargetExpiryWaitsOutTheGrace(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	store := openNudgeBeadStore(dir).Store
	now := time.Now()
	recent := createClosedTargetTestSession(t, store, "sess-restarting", "")
	old := createClosedTargetTestSession(t, store, "sess-gone", "")
	for id, closedAt := range map[string]time.Time{
		recent.ID: now.Add(-nudgeClosedTargetGrace + time.Minute),
		old.ID:    now.Add(-nudgeClosedTargetGrace - time.Minute),
	} {
		if err := store.Update(id, beads.UpdateOpts{Metadata: map[string]string{"closed_at": closedAt.UTC().Format(time.RFC3339)}}); err != nil {
			t.Fatalf("stamp closed_at: %v", err)
		}
		if err := store.Close(id); err != nil {
			t.Fatalf("Close %s: %v", id, err)
		}
	}
	queue := &fakeClosedTargetExpirer{targets: []string{recent.ID, old.ID}}
	emptyCensus := func() ([]session.Info, error) { return nil, nil }
	var checks closedTargetNudgeChecks
	sessions := beads.SessionStore{Store: store}
	if n, err := expireNudgesForClosedSessions(queue, dir, &config.City{}, sessions, emptyCensus, &checks, now); err != nil || n != 1 {
		t.Fatalf("expire = %d, %v; want 1", n, err)
	}
	if !queue.closed[old.ID] || queue.closed[recent.ID] {
		t.Fatalf("expired %v, want only %s (closed past the grace), not %s (closed inside it)", queue.closed, old.ID, recent.ID)
	}
	if _, ok := checks.checkedAt[recent.ID]; !ok {
		t.Fatalf("checks = %v, want %s recorded for a later read", checks.checkedAt, recent.ID)
	}
	later := now.Add(nudgeClosedTargetRecheckAfter)
	if n, err := expireNudgesForClosedSessions(queue, dir, &config.City{}, sessions, emptyCensus, &checks, later); err != nil || n != 2 || !queue.closed[recent.ID] {
		t.Fatalf("expire after the grace = %d, %v (%v); want %s expired too", n, err, queue.closed, recent.ID)
	}
}

// gc-snsf.247 review F10: the per-runtime recheck state drops the sessions no
// pending item names any more, so it does not grow without bound.
func TestClosedTargetExpiryPrunesItsChecks(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	store := openNudgeBeadStore(dir).Store
	sess := createClosedTargetTestSession(t, store, "sess-missed", "")
	queue := &fakeClosedTargetExpirer{targets: []string{sess.ID}}
	emptyCensus := func() ([]session.Info, error) { return nil, nil }
	var checks closedTargetNudgeChecks
	sessions := beads.SessionStore{Store: store}
	if n, _ := expireNudgesForClosedSessions(queue, dir, &config.City{}, sessions, emptyCensus, &checks, time.Now()); n != 0 {
		t.Fatalf("expired %d for an open session, want 0", n)
	}
	if _, ok := checks.checkedAt[sess.ID]; !ok {
		t.Fatalf("checks = %v, want %s recorded as read and open", checks.checkedAt, sess.ID)
	}
	queue.targets = nil
	if _, err := expireNudgesForClosedSessions(queue, dir, &config.City{}, sessions, emptyCensus, &checks, time.Now()); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if len(checks.checkedAt) != 0 {
		t.Fatalf("checks = %v after no item names the session, want empty", checks.checkedAt)
	}
}

// A census that fails expires nothing: without it the pass cannot tell which
// nudges a successor may adopt.
func TestClosedTargetExpiryFailedCensusExpiresNothing(t *testing.T) {
	queue := &fakeClosedTargetExpirer{targets: []string{"gc-x"}}
	failing := func() ([]session.Info, error) { return nil, errors.New("store down") }
	var checks closedTargetNudgeChecks
	store := beads.NewMemStore()
	if n, err := expireNudgesForClosedSessions(queue, t.TempDir(), &config.City{}, beads.SessionStore{Store: store}, failing, &checks, time.Now()); err == nil || n != 0 {
		t.Fatalf("expire = %d, %v; want 0 and the census error", n, err)
	}
	if queue.calls != 0 {
		t.Fatalf("ExpireForClosedSessions calls = %d, want 0", queue.calls)
	}
}

// gc-snsf.247 review F6: the managed-wake path (gc session nudge to a session
// that is not running) queues no copy of an identical pending nudge either,
// and still reports the nudge as queued.
func TestManagedWakeNudgeSkipsIdenticalPendingNudge(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	store := openNudgeBeadStore(dir).Store
	target := nudgeTarget{
		cityPath:    dir,
		agent:       config.Agent{Name: "worker"},
		resolved:    &config.ResolvedProvider{Name: "codex"},
		sessionName: "sess-worker",
	}
	for i := 0; i < 3; i++ {
		res, err := queueManagedSessionNudgeWake(target, store, "check for assigned work", io.Discard)
		if err != nil || !res.queued {
			t.Fatalf("queueManagedSessionNudgeWake #%d = %+v, %v; want queued", i, res, err)
		}
	}
	pending, _, _, err := listQueuedNudgesForTarget(dir, target, time.Now())
	if err != nil {
		t.Fatalf("listQueuedNudgesForTarget: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending = %d, want 1", len(pending))
	}
}

// gc-snsf.247 review F8: only a fresh pending copy absorbs a new one: none
// with a failed attempt, and none with less than half the new item's
// lifetime left.
func TestQueuedNudgeFreshEnoughToCoalesce(t *testing.T) {
	now := time.Now()
	item := newQueuedNudgeWithOptions("worker", "check", "session", now, queuedNudgeOptions{})
	fresh := newQueuedNudgeWithOptions("worker", "check", "session", now.Add(-time.Hour), queuedNudgeOptions{})
	if !queuedNudgeFreshEnoughToCoalesce(fresh, item) {
		t.Fatalf("an hour-old copy (expires %s, new item %s) does not coalesce; want it to", fresh.ExpiresAt, item.ExpiresAt)
	}
	failed := fresh
	failed.Attempts = 1
	if queuedNudgeFreshEnoughToCoalesce(failed, item) {
		t.Fatal("a copy with a failed attempt coalesced")
	}
	old := newQueuedNudgeWithOptions("worker", "check", "session", now.Add(-item.ExpiresAt.Sub(item.CreatedAt)+time.Minute), queuedNudgeOptions{})
	if queuedNudgeFreshEnoughToCoalesce(old, item) {
		t.Fatalf("a copy a minute from expiry (%s) coalesced", old.ExpiresAt)
	}
}
