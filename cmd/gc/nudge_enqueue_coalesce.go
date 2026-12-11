package main

// An identical nudge already pending for the same session generation makes a
// new one redundant: the session will read the same text once either way.
// Without coalescing, a session that is slow to drain its queue collects one
// "check for assigned work" per wake-up (gc-snsf.247: up to 34 queued for one
// live session, 5.7 a minute arriving), and each is one more wisp row and one
// more open shadow bead. Enqueue keeps one and drops the copy before it gets a
// shadow bead.

// coalescibleQueuedNudgeIndex returns the index in state.Pending of a pending
// nudge that already delivers item, or -1. It matches only an unclaimed item
// with the same target, session fence, source and message, no reference (a
// referenced item is superseded instead), and a delivery time no later than
// item's, so coalescing never delays a delivery.
func coalescibleQueuedNudgeIndex(state *nudgeQueueState, item queuedNudge) int {
	if item.Reference != nil {
		return -1
	}
	for i, existing := range state.Pending {
		if existing.Reference != nil || existing.ID == item.ID {
			continue
		}
		if existing.Agent != item.Agent || existing.SessionID != item.SessionID ||
			existing.ContinuationEpoch != item.ContinuationEpoch ||
			existing.Source != item.Source || existing.Message != item.Message {
			continue
		}
		if existing.DeliverAfter.After(item.DeliverAfter) {
			continue
		}
		return i
	}
	return -1
}

// coalesceQueuedNudge folds item into the matching pending nudge, if there is
// one, and reports whether it did. The kept nudge takes the later expiry of
// the two, so coalescing never shortens the window the new item asked for.
func coalesceQueuedNudge(state *nudgeQueueState, item queuedNudge) bool {
	i := coalescibleQueuedNudgeIndex(state, item)
	if i < 0 {
		return false
	}
	if !state.Pending[i].ExpiresAt.IsZero() && (item.ExpiresAt.IsZero() || item.ExpiresAt.After(state.Pending[i].ExpiresAt)) {
		state.Pending[i].ExpiresAt = item.ExpiresAt
	}
	return true
}
