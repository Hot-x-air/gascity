package main

import (
	"context"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

// nudgePollSessionCache holds the session bead id a gc nudge poll sidecar last
// resolved its session name to.
//
// Observing by name resolves the name on every observe: session_name, then
// alias, each a type leg and a label leg over every wisp, with the metadata
// compared in JSON on each row. With a nudge queued the poller observes every
// 2 s tick, and on a 33,000-wisp store each lookup took 1.6 to 2.3 s, 52.8
// percent of Dolt's load (gc-snsf.239). Once a running observation names the
// session's bead, later ticks read that bead by id, one point read, and fall
// back to the name lookup only on a miss.
type nudgePollSessionCache struct {
	id string
}

// observe is nudgeObserveTarget with the cached id tried first. A miss (the
// bead closed, renamed, or no longer the live runtime's session, or the
// session not running) drops the id and observes by name in the same tick, so
// the poller sees exactly what an uncached observe would.
func (c *nudgePollSessionCache) observe(target nudgeTarget, store beads.Store, sp runtime.Provider) (worker.LiveObservation, error) {
	if c.id != "" {
		if obs, ok := nudgeObserveCachedSession(target, c.id, store, sp); ok {
			return obs, nil
		}
		c.id = ""
	}
	obs, err := nudgeObserveTarget(target, store, sp)
	if err == nil && obs.Running {
		c.id = strings.TrimSpace(obs.SessionID)
	}
	return obs, err
}

// nudgeObserveCachedSession is the cached-id observe, a seam for tests.
var nudgeObserveCachedSession = workerObserveNudgeTargetByCachedID

// workerObserveNudgeTargetByCachedID observes target through the session bead
// id, reading only that bead. It answers ok only for a running session whose
// open bead still carries target's session name or alias and whose live
// runtime carries that same bead id; anything else is a miss.
func workerObserveNudgeTargetByCachedID(target nudgeTarget, id string, store beads.Store, sp runtime.Provider) (worker.LiveObservation, bool) {
	if store == nil || target.sessionName == "" || id == "" {
		return worker.LiveObservation{}, false
	}
	programShadowDecideForTarget(target)
	info, pr, err := session.ResolveSessionRecordByExactID(beads.SessionStore{Store: store}, id)
	if err != nil || info.Closed || info.ID != id {
		return worker.LiveObservation{}, false
	}
	if info.SessionName != target.sessionName && info.Alias != target.sessionName {
		return worker.LiveObservation{}, false
	}
	factory, err := workerFactoryWithConfig(target.cityPath, store, sp, target.cfg)
	if err != nil {
		return worker.LiveObservation{}, false
	}
	handle, err := factory.SessionByRecord(info, pr)
	if err != nil {
		return worker.LiveObservation{}, false
	}
	obs, err := worker.ObserveHandle(context.Background(), handle)
	if err != nil || !obs.Running {
		return worker.LiveObservation{}, false
	}
	if strings.TrimSpace(obs.SessionID) != id {
		return worker.LiveObservation{}, false
	}
	// The runtime under the name must still be this bead's: a new session
	// generation reusing the name stamps its own bead id here.
	if sp != nil {
		if liveID, err := sp.GetMeta(target.sessionName, "GC_SESSION_ID"); err == nil && strings.TrimSpace(liveID) != "" && strings.TrimSpace(liveID) != id {
			return worker.LiveObservation{}, false
		}
	}
	matches, err := nudgeTargetLiveGenerationMatches(target, obs, sp)
	if err != nil || !matches {
		return worker.LiveObservation{}, false
	}
	return obs, true
}
