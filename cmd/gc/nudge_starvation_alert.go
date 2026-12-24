package main

import (
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/events"
)

const (
	// starvedNudgeQueueAlertAfter is how old the oldest due item of a held
	// queue must be before the hold is reported. A turn may well outlast
	// queuedNudgeStarvedAfter; one that outlasts this is worth a look.
	starvedNudgeQueueAlertAfter = 10 * time.Minute

	// starvedNudgeQueueAlertEvery is the least time between two reports for
	// one session.
	starvedNudgeQueueAlertEvery = time.Hour
)

// starvedNudgeQueueAlerts is when this process last reported each session's
// held queue. One process delivers a session's queue at a time (its poller,
// under a lease, or the controller's dispatcher), so memory is enough: a
// restart of that process costs at most one report early.
var starvedNudgeQueueAlerts = nudgeQueueAlertLatch{at: make(map[string]time.Time)}

// nudgeQueueAlertLatch lets one alert through per key every
// starvedNudgeQueueAlertEvery.
type nudgeQueueAlertLatch struct {
	mu sync.Mutex
	at map[string]time.Time
}

// take reports whether key may alert at now, and if so marks it alerted. It
// drops the marks that no longer hold anything back, so sessions that are gone
// leave nothing behind.
func (l *nudgeQueueAlertLatch) take(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, at := range l.at {
		if now.Sub(at) >= starvedNudgeQueueAlertEvery {
			delete(l.at, k)
		}
	}
	if _, held := l.at[key]; held {
		return false
	}
	l.at[key] = now
	return true
}

// reportStarvedNudgeQueue records session.nudge_queue_starved for target when
// the quiescence gate holds its starved queue and the oldest item in batch,
// what the pass's claim would have taken, has waited longer than
// starvedNudgeQueueAlertAfter: at most once per starvedNudgeQueueAlertEvery
// for one session. lookErr is the turn look's failure, nil when the look saw a
// turn running. The poller's stderr goes to a pipe nobody reads, so without
// this a queue can sit undelivered for hours unseen (gc-snsf.123).
func reportStarvedNudgeQueue(target nudgeTarget, batch []queuedNudge, lookErr error, now time.Time) {
	var oldest time.Duration
	for _, item := range batch {
		oldest = max(oldest, now.Sub(item.CreatedAt))
	}
	if oldest <= starvedNudgeQueueAlertAfter || !starvedNudgeQueueAlerts.take(target.cityPath+"\x00"+target.sessionName, now) {
		return
	}
	p := events.SessionNudgeQueueStarvedPayload{
		SessionName:      target.sessionName,
		QueueLength:      len(batch),
		OldestAgeSeconds: int64(oldest / time.Second),
		Reason:           events.NudgeQueueHeldTurnRunning,
	}
	if lookErr != nil {
		p.Reason, p.Detail = events.NudgeQueueHeldTurnUnreadable, lookErr.Error()
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return
	}
	rec := openCityRecorderAt(target.cityPath, io.Discard)
	if closer, ok := rec.(io.Closer); ok {
		defer closer.Close() //nolint:errcheck // the alert is best-effort
	}
	rec.Record(events.Event{
		Type:      events.SessionNudgeQueueStarved,
		Actor:     "gc",
		Subject:   target.sessionName,
		SessionID: target.sessionID,
		Message:   fmt.Sprintf("%d queued nudges for %s undelivered, the oldest for %s: %s", p.QueueLength, target.sessionName, oldest.Round(time.Second), p.Reason),
		Payload:   payload,
	})
}
