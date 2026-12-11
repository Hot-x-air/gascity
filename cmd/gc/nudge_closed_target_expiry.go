package main

import (
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// A queued nudge fenced to a session bead that has closed can never be
// delivered: the dispatcher walks only open sessions, and the poller of a
// closed session has exited. Until its 24-hour expiry such an item sits in
// Pending, and its open shadow bead is one more row every unindexed wisp scan
// parses (gc-snsf.247: 6,934 queued nudges for 217 closed sessions). The
// dispatcher expires them each pass, as a dead letter with a reason; the shadow
// beads are terminalized and closed through the shadow-debt ledger, never
// deleted.

// nudgeClosedTargetReason is the last_error and terminal reason stamped on a
// nudge expired because its target session bead is closed.
const nudgeClosedTargetReason = "target session closed"

// nudgeClosedTargetConfirmBudget caps the session beads one dispatch pass reads
// to confirm they are closed. The remaining candidates wait for later passes.
const nudgeClosedTargetConfirmBudget = 25

// nudgeConfirmedClosedSessions remembers, for the life of the process, the
// session bead ids a store read has confirmed closed, so each is read once.
// A session that reopens shows up in the open snapshot, which is checked first.
var nudgeConfirmedClosedSessions sync.Map

// nudgeClosedTargetRecheckAfter is how long a candidate the store did not
// confirm closed (open, missing or unreadable) is left before it is read
// again, so a session the snapshot misses is not read on every pass.
const nudgeClosedTargetRecheckAfter = 10 * time.Minute

// nudgeClosedTargetCheckedAt remembers when each such candidate was read.
var nudgeClosedTargetCheckedAt sync.Map

// closedTargetNudgeExpirer is the optional queue surface the closed-target pass
// needs. The file queue implements it; a queue that does not is left alone.
type closedTargetNudgeExpirer interface {
	// PendingSessionTargets returns the distinct session bead ids that pending
	// items are fenced to.
	PendingSessionTargets() ([]string, error)
	// ExpireForClosedSessions dead-letters every pending item fenced to one of
	// closed, owing its shadow an expired record, and reports how many.
	ExpireForClosedSessions(closed map[string]bool, now time.Time) (int, error)
}

// expireNudgesForClosedSessions expires the pending nudges whose target
// session bead is confirmed closed. A candidate is any fenced session id that
// is not in the open snapshot; it counts as closed only when a store read says
// so, so a session the snapshot missed, or one the store cannot find, keeps
// its nudges.
func expireNudgesForClosedSessions(queue any, sessStore beads.Store, sessionBeads *sessionBeadSnapshot, now time.Time) (int, error) {
	expirer, ok := queue.(closedTargetNudgeExpirer)
	if !ok || sessStore == nil || sessionBeads == nil {
		return 0, nil
	}
	targets, err := expirer.PendingSessionTargets()
	if err != nil || len(targets) == 0 {
		return 0, err
	}
	open := make(map[string]bool)
	for _, info := range sessionBeads.OpenInfos() {
		open[info.ID] = true
	}
	closed := make(map[string]bool)
	budget := nudgeClosedTargetConfirmBudget
	for _, id := range targets {
		if open[id] {
			nudgeConfirmedClosedSessions.Delete(id)
			continue
		}
		if _, known := nudgeConfirmedClosedSessions.Load(id); known {
			closed[id] = true
			continue
		}
		if at, checked := nudgeClosedTargetCheckedAt.Load(id); checked && now.Sub(at.(time.Time)) < nudgeClosedTargetRecheckAfter {
			continue
		}
		if budget == 0 {
			continue
		}
		budget--
		b, err := sessStore.Get(id)
		if err != nil || b.Status != "closed" {
			nudgeClosedTargetCheckedAt.Store(id, now)
			continue
		}
		nudgeClosedTargetCheckedAt.Delete(id)
		nudgeConfirmedClosedSessions.Store(id, struct{}{})
		closed[id] = true
	}
	if len(closed) == 0 {
		return 0, nil
	}
	return expirer.ExpireForClosedSessions(closed, now)
}

// PendingSessionTargets returns the distinct session ids pending items are
// fenced to, in queue order.
func (q *fileNudgeQueue) PendingSessionTargets() ([]string, error) {
	var out []string
	err := withNudgeQueueState(q.cityPath, "closed-target scan", func(state *nudgeQueueState) error {
		seen := make(map[string]bool)
		for _, item := range state.Pending {
			if item.SessionID == "" || seen[item.SessionID] {
				continue
			}
			seen[item.SessionID] = true
			out = append(out, item.SessionID)
		}
		return nil
	})
	return out, err
}

// ExpireForClosedSessions dead-letters the pending items fenced to a closed
// session, then pays their shadows' terminal records.
func (q *fileNudgeQueue) ExpireForClosedSessions(closed map[string]bool, now time.Time) (int, error) {
	if len(closed) == 0 {
		return 0, nil
	}
	expired := 0
	ledger := newNudgeShadowLedger(now)
	err := updateNudgeQueueState(q.cityPath, "closed-target expiry", func(state *nudgeQueueState) error {
		ledger.reset()
		expired = expireQueuedNudgesForClosedSessions(state, ledger, closed, now)
		return nil
	})
	if err != nil {
		return 0, err
	}
	settleNudgeShadowDebts(q.cityPath, q.store, ledger.taken, nudgeControllerPayBudget, now)
	return expired, nil
}

// expireQueuedNudgesForClosedSessions is the in-lock half of
// ExpireForClosedSessions. It is pure: it touches no store.
func expireQueuedNudgesForClosedSessions(state *nudgeQueueState, ledger *nudgeShadowLedger, closed map[string]bool, now time.Time) int {
	expired := 0
	kept := state.Pending[:0]
	for _, item := range state.Pending {
		if item.SessionID != "" && closed[item.SessionID] {
			item.LastError = nudgeClosedTargetReason
			expireQueuedNudge(state, ledger, item, now)
			expired++
			continue
		}
		kept = append(kept, item)
	}
	state.Pending = kept
	sortQueuedNudges(state)
	return expired
}
