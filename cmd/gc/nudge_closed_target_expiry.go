package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/session"
)

// A queued nudge fenced to a session bead that has closed waits for a
// successor: the claim path's Leg B (queuedNudgeClaimableForTarget) lets a
// fence-holding session with the same queue key adopt it, and dead-lettering it
// on a respawn is the bug adoption fixed (ga-bow, #5816). When no such session
// exists the item sits in Pending until its 24-hour expiry, and its open shadow
// bead is one more row every unindexed wisp scan parses (gc-snsf.247: 6,934
// queued nudges for 217 closed sessions). The nudge-mail sweep watchdog, which
// runs in every dispatcher mode, expires those items as dead letters with a
// reason; the shadow beads are terminalized and closed through the shadow-debt
// ledger, never deleted.

// nudgeClosedTargetReason is the last_error and terminal reason stamped on a
// nudge expired because its target session bead is closed.
const nudgeClosedTargetReason = "target session closed"

// nudgeClosedTargetConfirmBudget caps the session beads one pass reads to
// confirm they are closed. The remaining candidates wait for later passes.
const nudgeClosedTargetConfirmBudget = 25

// nudgeClosedTargetRecheckAfter is how long a candidate the store did not
// confirm closed (open, missing or unreadable) is left before it is read
// again, so a session the snapshot misses is not read on every pass.
const nudgeClosedTargetRecheckAfter = 10 * time.Minute

// nudgeClosedTargetGrace is how long a closed session keeps its queued nudges
// before they may expire. A seat that restarts closes its old session bead
// before its successor's opens; inside the grace the successor can still
// adopt what was queued for it (gc-snsf.247 review N1).
const nudgeClosedTargetGrace = 15 * time.Minute

// closedTargetNudgeChecks remembers, for one city runtime, when each candidate
// the store did not confirm closed was last read. It only skips work: a
// session is expired only on a read, in the same pass, that finds it closed.
// Entries for sessions no pending item names any more are dropped each pass.
// The zero value is ready to use; it is not safe for concurrent passes.
type closedTargetNudgeChecks struct {
	checkedAt map[string]time.Time
}

// closedTargetNudgeExpirer is the optional queue surface the closed-target pass
// needs. The file queue implements it; a queue that does not is left alone.
type closedTargetNudgeExpirer interface {
	// PendingSessionTargets returns the distinct session bead ids that pending
	// items are fenced to.
	PendingSessionTargets() ([]string, error)
	// ExpireForClosedSessions dead-letters every pending item fenced to one of
	// closed whose agent no key in adoptable names, owing its shadow an
	// expired record, and reports how many.
	ExpireForClosedSessions(closed, adoptable map[string]bool, now time.Time) (int, error)
}

// expireNudgesForClosedSessions expires the pending nudges whose target
// session bead is confirmed closed and that no live successor may adopt.
//
// liveCensus lists the open sessions, read once per pass and only when an item
// is fenced to a session. A candidate is any fenced session id the census does
// not list; it counts as closed only when a store read in this pass says so
// and it closed more than nudgeClosedTargetGrace before now, so a session the
// census missed, one the store cannot find, or one that closed in the grace
// keeps its nudges. Every queue key of a listed session that holds a nudge fence
// (sessionHoldsNudgeFence) marks the items queued under it as adoptable, and
// those stay for that successor. A configured named session's closed bead is
// not final while the city still configures it (closedNamedSessionMayReopen),
// so its nudges stay however long it has been closed. A census that fails
// expires nothing.
func expireNudgesForClosedSessions(queue any, cityPath, cityName string, cfg *config.City, sessStore beads.SessionStore, liveCensus func() ([]session.Info, error), checks *closedTargetNudgeChecks, now time.Time) (int, error) {
	expirer, ok := queue.(closedTargetNudgeExpirer)
	if !ok || beads.IsNilStore(sessStore) || liveCensus == nil || checks == nil {
		return 0, nil
	}
	targets, err := expirer.PendingSessionTargets()
	if err != nil {
		return 0, err
	}
	checks.prune(targets)
	if len(targets) == 0 {
		return 0, nil
	}
	live, err := liveCensus()
	if err != nil {
		return 0, err
	}
	open := make(map[string]bool, len(live))
	for _, info := range live {
		open[info.ID] = true
	}
	closed := make(map[string]bool)
	budget := nudgeClosedTargetConfirmBudget
	for _, id := range targets {
		if open[id] {
			delete(checks.checkedAt, id)
			continue
		}
		if at, checked := checks.checkedAt[id]; checked && now.Sub(at) < nudgeClosedTargetRecheckAfter {
			continue
		}
		if budget == 0 {
			continue
		}
		budget--
		b, err := sessStore.Get(id)
		if err != nil || b.Status != "closed" || now.Sub(sessionClosedAt(b)) <= nudgeClosedTargetGrace ||
			closedNamedSessionMayReopen(b, cfg, cityName) {
			checks.record(id, now)
			continue
		}
		delete(checks.checkedAt, id)
		closed[id] = true
	}
	if len(closed) == 0 {
		return 0, nil
	}
	return expirer.ExpireForClosedSessions(closed, nudgeAdoptableQueueKeys(cityPath, cfg, live), now)
}

// expireClosedTargetNudges runs the closed-target expiry for this city from
// the nudge-mail sweep watchdog, which every dispatcher mode runs. The census
// reads the session beads live, past the cache, so a successor another
// process created since the last reconcile still keeps its nudges.
func (cr *CityRuntime) expireClosedTargetNudges(cfg *config.City, queue any, now time.Time) {
	sessions := cr.sessionsBeadStore()
	census := func() ([]session.Info, error) {
		snap, err := loadSessionBeadSnapshotLive(sessions, true)
		if err != nil {
			return nil, err
		}
		return snap.OpenInfos(), nil
	}
	n, err := expireNudgesForClosedSessions(queue, cr.cityPath, cr.cityName, cfg, sessions, census, &cr.nudgeClosedTargetChecks, now)
	if cr.stderr == nil {
		return
	}
	if err != nil {
		fmt.Fprintf(cr.stderr, "%s: nudge-mail-sweep watchdog: expiring nudges for closed sessions: %v\n", cr.logPrefix, err) //nolint:errcheck // best-effort stderr
	}
	if n > 0 {
		fmt.Fprintf(cr.stderr, "%s: nudge-mail-sweep watchdog: expired %d queued nudges for closed sessions\n", cr.logPrefix, n) //nolint:errcheck // best-effort stderr
	}
}

// closedNamedSessionMayReopen reports whether the closed session bead b may
// come back under its own id: the city still configures its named session, and
// it kept its session_name, which an explicit close clears
// (closedConfiguredNamedSessionBeadToReopen). A suspended or drained named
// session is closed for as long as the operator leaves it so, and at a city
// start this check runs before the pass that reopens it. Its nudges wait for
// their own expiry.
func closedNamedSessionMayReopen(b beads.Bead, cfg *config.City, cityName string) bool {
	return strings.TrimSpace(b.Metadata["session_name"]) != "" && configuredNamedSessionBeadHasSpec(b, cfg, cityName)
}

// nudgeAdoptableQueueKeys returns every queue key of the sessions in infos
// that hold a nudge fence: an item queued under one of them may be adopted by
// that session when its own fenced session is gone.
func nudgeAdoptableQueueKeys(cityPath string, cfg *config.City, infos []session.Info) map[string]bool {
	keys := make(map[string]bool)
	for _, info := range infos {
		if !sessionHoldsNudgeFence(info) {
			continue
		}
		for _, key := range resolveNudgeTargetFromSessionInfo(cityPath, cfg, info).queueKeys() {
			keys[key] = true
		}
	}
	return keys
}

// sessionClosedAt returns when the closed session bead b closed: its closed_at
// stamp (session.ClosePatch), else its last update, which the close made. A
// bead with neither returns the zero time, which is past any grace.
func sessionClosedAt(b beads.Bead) time.Time {
	if at, err := time.Parse(time.RFC3339, strings.TrimSpace(b.Metadata["closed_at"])); err == nil {
		return at
	}
	return b.UpdatedAt
}

// prune drops the entries for sessions no pending item is fenced to.
func (c *closedTargetNudgeChecks) prune(targets []string) {
	if len(c.checkedAt) == 0 {
		return
	}
	pending := make(map[string]bool, len(targets))
	for _, id := range targets {
		pending[id] = true
	}
	for id := range c.checkedAt {
		if !pending[id] {
			delete(c.checkedAt, id)
		}
	}
}

// record notes that id was read at now and not confirmed closed.
func (c *closedTargetNudgeChecks) record(id string, now time.Time) {
	if c.checkedAt == nil {
		c.checkedAt = make(map[string]time.Time)
	}
	c.checkedAt[id] = now
}

// nudgeItemAdoptable reports whether agent, a queued item's Agent, is a queue
// key of a fence-holding session.
func nudgeItemAdoptable(adoptable map[string]bool, agent string) bool {
	agent = strings.TrimSpace(agent)
	return agent != "" && adoptable[agent]
}
