package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

// starvedPollFixture is a running session whose pane never quiets, with one
// queued nudge, and a poller pass over it.
type starvedPollFixture struct {
	target nudgeTarget
	store  beads.Store
	sp     *liveTurnProvider
	busyAt time.Time
}

func newStarvedPollFixture(t *testing.T, itemAge time.Duration) *starvedPollFixture {
	t.Helper()
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	if err := enqueueQueuedNudge(dir, newQueuedNudge("worker", "review the deploy logs", time.Now().Add(-itemAge))); err != nil {
		t.Fatalf("enqueueQueuedNudge: %v", err)
	}
	store := openNudgeBeadStore(dir)
	sp := &liveTurnProvider{Fake: runtime.NewFake()}
	mgr := newSessionManagerWithConfig(dir, store, sp, nil)
	info, err := mgr.CreateSession(context.Background(), session.CreateOptions{Template: "worker", Title: "Worker", Command: "pi", WorkDir: dir, Provider: "pi", Hints: runtime.Config{WorkDir: dir}, ExtraMeta: map[string]string{"session_origin": "manual"}})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := mgr.Start(context.Background(), testOperatorIn(t, dir), info.ID, "", runtime.Config{WorkDir: dir}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	busyAt := time.Now()
	sp.Activity = map[string]time.Time{info.SessionName: busyAt}
	return &starvedPollFixture{
		target: nudgeTarget{
			cityPath:    dir,
			agent:       config.Agent{Name: "worker"},
			sessionID:   info.ID,
			resolved:    &config.ResolvedProvider{Name: "pi"},
			sessionName: info.SessionName,
		},
		store:  store,
		sp:     sp,
		busyAt: busyAt,
	}
}

func (f *starvedPollFixture) pass() (bool, error) {
	obs := worker.LiveObservation{Running: true, Alive: true, LastActivity: &f.busyAt}
	return tryDeliverQueuedNudgesByPoller(f.target, f.store, f.store, f.sp, time.Hour, obs)
}

// alerts returns the city's session.nudge_queue_starved events.
func (f *starvedPollFixture) alerts(t *testing.T) []events.Event {
	t.Helper()
	log, err := openCityEventsLog(f.target.cityPath, io.Discard)
	if err != nil {
		t.Fatalf("openCityEventsLog: %v", err)
	}
	defer log.Close() //nolint:errcheck // test read
	got, err := log.List(events.Filter{Type: events.SessionNudgeQueueStarved})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	return got
}

// Kills the 21-hour hold of gc-snsf.123: the runtime does not trust a Pi
// pane's busy reading, so every look answered runtime.ErrIdleIndeterminate and
// a starved queue was held on it for as long as the pane kept drawing. No
// reading is not a running turn: the queue goes by the default path, as an
// open gate would send it.
func TestStarvedNudgeDeliversOnAnIndeterminateTurn(t *testing.T) {
	f := newStarvedPollFixture(t, queuedNudgeStarvedAfter+time.Minute)
	f.sp.err = fmt.Errorf("turn of session: provider family %q: %w", "pi", runtime.ErrIdleIndeterminate)

	delivered, err := f.pass()
	if err != nil || !delivered {
		t.Fatalf("delivered %t, err %v; want the starved item delivered", delivered, err)
	}
	if def, now := f.sp.CountCalls("Nudge", f.target.sessionName), f.sp.CountCalls("NudgeNow", f.target.sessionName); def != 1 || now != 0 {
		t.Fatalf("Nudge/NudgeNow calls = %d/%d, want 1/0: the default path", def, now)
	}
}

// Any other failed look still holds the starved queue and is returned, and so
// does a running turn, without an error.
func TestStarvedNudgeHoldsOnAFailedLookOrARunningTurn(t *testing.T) {
	broken := errors.New("tmux: capture failed")
	for _, tc := range []struct {
		name    string
		running bool
		err     error
	}{
		{name: "failed look", err: broken},
		{name: "running turn", running: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStarvedPollFixture(t, queuedNudgeStarvedAfter+time.Minute)
			f.sp.running, f.sp.err = tc.running, tc.err
			delivered, err := f.pass()
			if delivered || !errors.Is(err, tc.err) {
				t.Fatalf("delivered %t, err %v; want held with err %v", delivered, err, tc.err)
			}
			if def, now := f.sp.CountCalls("Nudge", f.target.sessionName), f.sp.CountCalls("NudgeNow", f.target.sessionName); def != 0 || now != 0 {
				t.Fatalf("Nudge/NudgeNow calls = %d/%d, want 0/0", def, now)
			}
			if got := f.alerts(t); len(got) != 0 {
				t.Fatalf("alerts = %+v, want none this early", got)
			}
		})
	}
}

// ageHold moves the start of the session's holds back past
// starvedNudgeQueueAlertAfter.
func (f *starvedPollFixture) ageHold(t *testing.T) {
	t.Helper()
	nudgeQueueHolds.mu.Lock()
	defer nudgeQueueHolds.mu.Unlock()
	h := nudgeQueueHolds.sessions[f.target.cityPath+"\x00"+f.target.sessionName]
	if h == nil || len(h.since) == 0 {
		t.Fatal("no hold noted")
	}
	for id, at := range h.since {
		h.since[id] = at.Add(-starvedNudgeQueueAlertAfter - time.Minute)
	}
}

// makeDue clears every pending item's backoff.
func (f *starvedPollFixture) makeDue(t *testing.T) {
	t.Helper()
	if err := withNudgeQueueState(f.target.cityPath, "test", func(state *nudgeQueueState) error {
		for i := range state.Pending {
			state.Pending[i].DeliverAfter = time.Time{}
		}
		return nil
	}); err != nil {
		t.Fatalf("clearing the backoff: %v", err)
	}
}

func starvedPayload(t *testing.T, e events.Event) events.SessionNudgeQueueStarvedPayload {
	t.Helper()
	var p events.SessionNudgeQueueStarvedPayload
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		t.Fatalf("payload: %v", err)
	}
	return p
}

// A queue held for more than starvedNudgeQueueAlertAfter is reported once,
// with what holds it, however many passes hold it within the hour. The item's
// own age is no hold: an old nudge on a session that has just woken busy is
// not reported on its first pass, nor does it use up the hour's report.
func TestStarvedNudgeQueueHoldIsReportedOnce(t *testing.T) {
	broken := errors.New("tmux: capture failed")
	for _, tc := range []struct {
		name    string
		running bool
		err     error
		reason  string
	}{
		{name: "running turn", running: true, reason: events.NudgeQueueHeldTurnRunning},
		{name: "failed look", err: broken, reason: events.NudgeQueueHeldTurnUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStarvedPollFixture(t, time.Hour)
			f.sp.running, f.sp.err = tc.running, tc.err
			held := func() {
				t.Helper()
				if delivered, err := f.pass(); delivered || !errors.Is(err, tc.err) {
					t.Fatalf("delivered %t, err %v; want held with err %v", delivered, err, tc.err)
				}
			}
			held()
			if got := f.alerts(t); len(got) != 0 {
				t.Fatalf("alerts = %+v on the first held pass, want none", got)
			}
			f.ageHold(t)
			for range 3 {
				held()
			}
			got := f.alerts(t)
			if len(got) != 1 {
				t.Fatalf("alerts = %d, want 1 for three held passes", len(got))
			}
			if got[0].Subject != f.target.sessionName || got[0].SessionID != f.target.sessionID {
				t.Fatalf("alert subject %q, session %q; want %q, %q", got[0].Subject, got[0].SessionID, f.target.sessionName, f.target.sessionID)
			}
			p := starvedPayload(t, got[0])
			if p.SessionName != f.target.sessionName || p.QueueLength != 1 || p.OldestAgeSeconds < 3600 || p.OldestAgeSeconds > 3660 || p.Reason != tc.reason || (p.Detail != "") != (tc.err != nil) {
				t.Fatalf("payload = %+v, want session %q, 1 item about an hour old, reason %q", p, f.target.sessionName, tc.reason)
			}
		})
	}
}

// A hold starts over with the session's launch: what an item waited while the
// session was down, or under the launch before, is no hold of this one.
func TestStarvedNudgeQueueHoldStartsOverWithTheLaunch(t *testing.T) {
	f := newStarvedPollFixture(t, time.Hour)
	f.sp.running = true
	for _, token := range []string{"launch-1", "launch-2"} {
		if err := f.sp.SetMeta(f.target.sessionName, runtime.InstanceTokenEnv, token); err != nil {
			t.Fatalf("SetMeta: %v", err)
		}
		if token == "launch-2" {
			f.ageHold(t)
		}
		if delivered, err := f.pass(); delivered || err != nil {
			t.Fatalf("delivered %t, err %v; want held", delivered, err)
		}
	}
	if got := f.alerts(t); len(got) != 0 {
		t.Fatalf("alerts = %+v for a launch that has held the queue for one pass, want none", got)
	}
	f.ageHold(t)
	if _, err := f.pass(); err != nil {
		t.Fatalf("pass: %v", err)
	}
	if got := f.alerts(t); len(got) != 1 {
		t.Fatalf("alerts = %d once the new launch has held it, want 1", len(got))
	}
}

// Kills a queue that waits unseen behind a send the runtime keeps refusing:
// each refusal hands the items back uncharged, so no dead letter shows it. The
// report counts every nudge due for the session, not only the pinned batch
// that is claimed alone, and takes the oldest age from the same set.
func TestRefusedStarvedNudgeQueueIsReported(t *testing.T) {
	f := newStarvedPollFixture(t, 20*time.Minute)
	f.sp.err = runtime.ErrIdleIndeterminate
	f.sp.NudgeErrors = map[string]error{f.target.sessionName: fmt.Errorf("%w: a permission prompt", runtime.ErrPendingInteraction)}
	refused := func(sends int) {
		t.Helper()
		if delivered, err := f.pass(); delivered || err != nil {
			t.Fatalf("delivered %t, err %v; want the send refused and the items handed back", delivered, err)
		}
		if got := f.sp.CountCalls("Nudge", f.target.sessionName); got != sends {
			t.Fatalf("Nudge calls = %d, want %d", got, sends)
		}
	}
	refused(1)
	for _, age := range []time.Duration{2 * time.Hour, time.Minute} {
		if err := enqueueQueuedNudge(f.target.cityPath, newQueuedNudge("worker", "queued later", time.Now().Add(-age))); err != nil {
			t.Fatalf("enqueueQueuedNudge: %v", err)
		}
	}
	f.makeDue(t)
	f.ageHold(t)
	refused(2)
	got := f.alerts(t)
	if len(got) != 1 {
		t.Fatalf("alerts = %d, want 1", len(got))
	}
	p := starvedPayload(t, got[0])
	if p.Reason != events.NudgeQueueHeldSendRefused || p.Detail == "" || p.QueueLength != 3 || p.OldestAgeSeconds < 7200 || p.OldestAgeSeconds > 7260 {
		t.Fatalf("payload = %+v, want 3 items, the oldest about 2 h, reason %q", p, events.NudgeQueueHeldSendRefused)
	}
}

// Kills the report that never came for two batches refused in turn: a pass
// that held one forgot how long the other had waited, so neither ever got to
// starvedNudgeQueueAlertAfter. A hold lasts while the item is queued.
func TestRefusedStarvedNudgeBatchesTakingTurnsAreReportedOnce(t *testing.T) {
	f := newStarvedPollFixture(t, 20*time.Minute)
	f.sp.err = runtime.ErrIdleIndeterminate
	f.sp.NudgeErrors = map[string]error{f.target.sessionName: fmt.Errorf("%w: a permission prompt", runtime.ErrPendingInteraction)}
	const first, second = "review the deploy logs", "queued later"
	sends := 0
	refused := func(message string) {
		t.Helper()
		// Only the batch of message is due; the other one is backing off.
		if err := withNudgeQueueState(f.target.cityPath, "test", func(state *nudgeQueueState) error {
			for i := range state.Pending {
				state.Pending[i].DeliverAfter = time.Now().Add(time.Hour)
				if state.Pending[i].Message == message {
					state.Pending[i].DeliverAfter = time.Time{}
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("setting the backoff: %v", err)
		}
		sends++
		if delivered, err := f.pass(); delivered || err != nil {
			t.Fatalf("delivered %t, err %v; want the send refused and the items handed back", delivered, err)
		}
		if got := f.sp.CountCalls("Nudge", f.target.sessionName); got != sends {
			t.Fatalf("Nudge calls = %d, want %d", got, sends)
		}
	}
	refused(first)
	if err := enqueueQueuedNudge(f.target.cityPath, newQueuedNudge("worker", second, time.Now().Add(-10*time.Minute))); err != nil {
		t.Fatalf("enqueueQueuedNudge: %v", err)
	}
	refused(second)
	f.ageHold(t)
	for _, message := range []string{first, second, first} {
		refused(message)
	}
	got := f.alerts(t)
	if len(got) != 1 {
		t.Fatalf("alerts = %d, want 1", len(got))
	}
	if p := starvedPayload(t, got[0]); p.Reason != events.NudgeQueueHeldSendRefused {
		t.Fatalf("payload = %+v, want reason %q", p, events.NudgeQueueHeldSendRefused)
	}
}

// A turn that starts between the gate's look and the send holds the delivery
// at the send look, and that hold is reported as the gate's is.
func TestStarvedNudgeHeldAtTheSendLookIsReported(t *testing.T) {
	f := newStarvedPollFixture(t, time.Hour)
	f.sp.script = []bool{false, true, false, true}
	for i := range 2 {
		if delivered, err := f.pass(); delivered || err != nil {
			t.Fatalf("delivered %t, err %v; want held at the send look", delivered, err)
		}
		if i == 0 {
			f.ageHold(t)
		}
	}
	if got := f.alerts(t); len(got) != 1 || starvedPayload(t, got[0]).Reason != events.NudgeQueueHeldTurnRunning {
		t.Fatalf("alerts = %+v, want one for a running turn", got)
	}
}

// A report that could not be written does not use up the hour: the next held
// pass writes it.
func TestUnwrittenStarvedNudgeQueueReportIsRetried(t *testing.T) {
	f := newStarvedPollFixture(t, time.Hour)
	f.sp.running = true
	held := func() {
		t.Helper()
		if delivered, err := f.pass(); delivered || err != nil {
			t.Fatalf("delivered %t, err %v; want held", delivered, err)
		}
	}
	held()
	f.ageHold(t)
	// A directory where the log belongs fails every write to it.
	logPath := filepath.Join(f.target.cityPath, citylayout.RuntimeRoot, "events.jsonl")
	if err := os.RemoveAll(logPath); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if err := os.MkdirAll(logPath, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	held()
	if err := os.Remove(logPath); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	for range 2 {
		held()
	}
	if got := f.alerts(t); len(got) != 1 {
		t.Fatalf("alerts = %d after the log came back, want 1", len(got))
	}
}

// A queue that is delivered reports nothing, however old its items are.
func TestDeliveredStarvedNudgeQueueReportsNothing(t *testing.T) {
	f := newStarvedPollFixture(t, 3*time.Hour)
	if delivered, err := f.pass(); err != nil || !delivered {
		t.Fatalf("delivered %t, err %v; want delivered", delivered, err)
	}
	if got := f.alerts(t); len(got) != 0 {
		t.Fatalf("alerts = %+v, want none for a delivered queue", got)
	}
}

func TestNudgeHoldLedger(t *testing.T) {
	l := nudgeHoldLedger{sessions: make(map[string]*nudgeQueueHold)}
	base := time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC)
	launch := func() string { return "launch" }
	a, b := []queuedNudge{{ID: "a"}}, []queuedNudge{{ID: "b"}}
	due := starvedNudgeQueueAlertAfter + time.Second
	for _, tc := range []struct {
		name   string
		key    string
		items  []queuedNudge
		after  time.Duration
		queued map[string]bool
		want   bool
		report bool
	}{
		{name: "first hold", key: "mayor", items: a, after: 0},
		{name: "not yet due", key: "mayor", items: a, after: starvedNudgeQueueAlertAfter},
		{name: "due, not written", key: "mayor", items: a, after: due, want: true},
		{name: "due again, written", key: "mayor", items: a, after: due, want: true, report: true},
		{name: "within the hour", key: "mayor", items: a, after: due + time.Minute},
		{name: "another session", key: "worker", items: a, after: due + time.Minute},
		{name: "after the hour", key: "mayor", items: a, after: due + starvedNudgeQueueAlertEvery, want: true, report: true},
		{name: "another item after a delivery", key: "worker", items: b, after: due + starvedNudgeQueueAlertEvery},
		{name: "one batch", key: "two", items: a, after: due + starvedNudgeQueueAlertEvery},
		{name: "another batch, the first still queued", key: "two", items: b, after: due + starvedNudgeQueueAlertEvery + time.Second, queued: map[string]bool{"a": true}},
		{name: "the first again, held since the start", key: "two", items: a, after: 2*due + starvedNudgeQueueAlertEvery, queued: map[string]bool{"b": true}, want: true},
	} {
		now := base.Add(tc.after)
		queued := func() (map[string]bool, bool) { return tc.queued, true }
		if got := l.note(tc.key, tc.items, queued, launch, now); got != tc.want {
			t.Fatalf("%s: note = %t, want %t", tc.name, got, tc.want)
		}
		if tc.report {
			l.reported(tc.key, now)
		}
	}
	l.note("late", a, nil, launch, base.Add(due+4*starvedNudgeQueueAlertEvery))
	if len(l.sessions) != 1 {
		t.Fatalf("sessions = %v, want only the one still held", l.sessions)
	}
}
