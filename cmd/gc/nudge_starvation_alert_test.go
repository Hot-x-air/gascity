package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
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

// A queue held for more than starvedNudgeQueueAlertAfter is reported once,
// with what holds it, however many passes hold it within the hour.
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
			f := newStarvedPollFixture(t, starvedNudgeQueueAlertAfter+time.Minute)
			f.sp.running, f.sp.err = tc.running, tc.err
			for range 3 {
				if delivered, err := f.pass(); delivered || !errors.Is(err, tc.err) {
					t.Fatalf("delivered %t, err %v; want held with err %v", delivered, err, tc.err)
				}
			}
			got := f.alerts(t)
			if len(got) != 1 {
				t.Fatalf("alerts = %d, want 1 for three held passes", len(got))
			}
			if got[0].Subject != f.target.sessionName || got[0].SessionID != f.target.sessionID {
				t.Fatalf("alert subject %q, session %q; want %q, %q", got[0].Subject, got[0].SessionID, f.target.sessionName, f.target.sessionID)
			}
			var p events.SessionNudgeQueueStarvedPayload
			if err := json.Unmarshal(got[0].Payload, &p); err != nil {
				t.Fatalf("payload: %v", err)
			}
			if p.SessionName != f.target.sessionName || p.QueueLength != 1 || p.OldestAgeSeconds < 660 || p.OldestAgeSeconds > 720 || p.Reason != tc.reason || (p.Detail != "") != (tc.err != nil) {
				t.Fatalf("payload = %+v, want session %q, 1 item about 660 s old, reason %q", p, f.target.sessionName, tc.reason)
			}
		})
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

func TestNudgeQueueAlertLatch(t *testing.T) {
	l := nudgeQueueAlertLatch{at: make(map[string]time.Time)}
	base := time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		key   string
		after time.Duration
		want  bool
	}{
		{key: "mayor", after: 0, want: true},
		{key: "mayor", after: starvedNudgeQueueAlertEvery - time.Second, want: false},
		{key: "worker", after: starvedNudgeQueueAlertEvery - time.Second, want: true},
		{key: "mayor", after: starvedNudgeQueueAlertEvery, want: true},
	} {
		if got := l.take(tc.key, base.Add(tc.after)); got != tc.want {
			t.Fatalf("take(%s, +%v) = %t, want %t", tc.key, tc.after, got, tc.want)
		}
	}
	if len(l.at) != 2 {
		t.Fatalf("marks = %v, want the two live ones", l.at)
	}
}
