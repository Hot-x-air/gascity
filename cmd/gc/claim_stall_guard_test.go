package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/workladder"
)

const (
	stallTemplate = "gascity/review-codex"
	stallProvider = "cursor-grok"
	otherTemplate = "gascity/review-claude"
)

// claimStallHarness drives a guard on a fake clock: seats come and go as the
// session-bead notifications the journal carries, the demand passes call
// observeDemand with the routed work each template waits on, and the alerts the
// guard records are kept.
type claimStallHarness struct {
	t      *testing.T
	guard  *claimStallGuard
	now    time.Time
	seats  int
	alerts []events.Event
	stderr bytes.Buffer
	// demand is each template's routed work, in ready order.
	demand map[string][]string
}

func newClaimStallHarness(t *testing.T) *claimStallHarness {
	t.Helper()
	h := &claimStallHarness{t: t, now: time.Date(2026, 10, 31, 7, 0, 0, 0, time.UTC), demand: map[string][]string{}}
	h.guard = newClaimStallGuard(func(e events.Event) { h.alerts = append(h.alerts, e) }, &h.stderr)
	h.guard.now = func() time.Time { return h.now }
	h.guard.configure(stallConfig(stallProvider))
	return h
}

func stallConfig(provider string) *config.City {
	return &config.City{Agents: []config.Agent{
		{Name: "review-codex", Dir: "gascity", Provider: provider},
		{Name: "review-claude", Dir: "gascity", Provider: "opus"},
	}}
}

func (h *claimStallHarness) advance(d time.Duration) { h.now = h.now.Add(d) }

// seatEvent feeds one session-bead notification about id, stamped now.
func (h *claimStallHarness) seatEvent(typ, id, template string, created time.Time, md map[string]string) {
	h.t.Helper()
	meta := map[string]string{"template": template}
	for k, v := range md {
		meta[k] = v
	}
	b := beads.Bead{ID: id, Title: id, Status: "open", Type: session.BeadType, CreatedAt: created, Metadata: meta}
	if typ == events.BeadClosed {
		b.Status = "closed"
	}
	payload, err := beads.EncodeBeadEventPayload(b)
	if err != nil {
		h.t.Fatal(err)
	}
	h.guard.observe(events.Event{Type: typ, Ts: h.now, Subject: id, Payload: payload})
}

// seat is a live seat of template spawned now for trigger, as the journal
// shows it: its row created, then woken a few seconds later.
type stallSeat struct {
	id, template, trigger string
	created               time.Time
}

func (h *claimStallHarness) spawn(template, trigger string) stallSeat {
	h.t.Helper()
	h.seats++
	s := stallSeat{id: fmt.Sprintf("gcg-session-%d", h.seats), template: template, trigger: trigger, created: h.now}
	h.seatEvent(events.BeadCreated, s.id, template, s.created, map[string]string{beadmeta.TriggerBeadIDMetadataKey: trigger, "state": "start-pending"})
	return s
}

func (h *claimStallHarness) wake(s stallSeat) {
	h.t.Helper()
	h.seatEvent(events.BeadUpdated, s.id, s.template, s.created, map[string]string{
		beadmeta.TriggerBeadIDMetadataKey: s.trigger, "state": "awake", "creation_complete_at": h.now.UTC().Format(time.RFC3339),
	})
}

// claim is s claiming its trigger now: its session bead's work_started cell
// names the claim. It returns the cell.
func (h *claimStallHarness) claim(s stallSeat) string {
	h.t.Helper()
	cell := fmt.Sprintf(`{"v":1,"claims":[{"store":"city","bead":%q,"gen":2,"at":%q,"via":"claim"}]}`, s.trigger, h.now.UTC().Format(time.RFC3339Nano))
	h.cell(s, cell)
	return cell
}

// cell is a notification of s's session bead carrying the work_started cell.
func (h *claimStallHarness) cell(s stallSeat, cell string) {
	h.t.Helper()
	h.seatEvent(events.BeadUpdated, s.id, s.template, s.created, map[string]string{
		beadmeta.TriggerBeadIDMetadataKey: s.trigger, "state": "awake", session.WorkStartedKey: cell,
	})
}

func (h *claimStallHarness) close(s stallSeat, state string, awake time.Time) {
	h.t.Helper()
	md := map[string]string{beadmeta.TriggerBeadIDMetadataKey: s.trigger, "state": state}
	if !awake.IsZero() {
		md["creation_complete_at"] = awake.UTC().Format(time.RFC3339)
	}
	h.seatEvent(events.BeadClosed, s.id, s.template, s.created, md)
}

// failCreate is a seat of the stalling template that failed to start:
// created and closed failed-create.
func (h *claimStallHarness) failCreate(trigger string) {
	h.t.Helper()
	s := h.spawn(stallTemplate, trigger)
	h.close(s, "failed-create", time.Time{})
}

func (h *claimStallHarness) escalate(s stallSeat) {
	h.t.Helper()
	payload, err := json.Marshal(events.WorkLadderPayload{SessionID: s.id, Template: s.template, Provider: stallProvider, BeadID: s.trigger, Kind: "trigger", Rung: "assigned", Reason: workladder.AlertTriggerUnanswered})
	if err != nil {
		h.t.Fatal(err)
	}
	h.guard.observe(events.Event{Type: events.WorkEscalated, Ts: h.now, Subject: s.trigger, SessionID: s.id, Payload: payload})
}

// pass runs one demand pass over h.demand and returns what the guard leaves
// of template's demand.
func (h *claimStallHarness) pass(template string) []string {
	h.t.Helper()
	counts := map[string]int{}
	demand := map[string]scaleCheckDemand{}
	for name, ids := range h.demand {
		counts[name] = len(ids)
		demand[name] = scaleCheckDemand{Count: len(ids), WorkBeadIDs: append([]string(nil), ids...)}
	}
	h.guard.observeDemand(counts, demand)
	if got := counts[template]; got != len(h.demand[template]) || got != demand[template].Count {
		h.t.Fatalf("count %d or demand %+v changed on observation", got, demand[template])
	}
	return demand[template].WorkBeadIDs
}

// overdueSeat is a seat of the stalling template spawned for trigger that
// wakes and then never claims: the demand pass after the alert threshold
// counts it.
func (h *claimStallHarness) overdueSeat(trigger string) stallSeat {
	h.t.Helper()
	s := h.spawn(stallTemplate, trigger)
	h.advance(30 * time.Second)
	h.wake(s)
	h.pass(stallTemplate)
	h.advance(claimStallAlertAfter)
	h.pass(stallTemplate)
	return s
}

func (h *claimStallHarness) stalls() []events.Event { return h.ofType(events.AgentClaimsStalled) }

func (h *claimStallHarness) ofType(typ string) []events.Event {
	var out []events.Event
	for _, e := range h.alerts {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

// workEvent feeds one notification about a work bead, as the cache records
// it: its status and, once claimed, the claiming session.
func (h *claimStallHarness) workEvent(typ, id, status, sessionID string) {
	h.t.Helper()
	h.workEventBead(typ, beads.Bead{ID: id, Title: id, Status: status, Type: "task", Metadata: map[string]string{}}, sessionID)
}

// workEventBead feeds one notification about b, with the claiming session
// in gc.session_id when sessionID is set.
func (h *claimStallHarness) workEventBead(typ string, b beads.Bead, sessionID string) {
	h.t.Helper()
	if sessionID != "" {
		b.Metadata[beadmeta.SessionIDMetadataKey] = sessionID
	}
	payload, err := beads.EncodeBeadEventPayload(b)
	if err != nil {
		h.t.Fatal(err)
	}
	h.guard.observe(events.Event{Type: typ, Ts: h.now, Subject: b.ID, SessionID: sessionID, Payload: payload})
}

func stallPayload(t *testing.T, e events.Event) events.AgentClaimsPayload {
	t.Helper()
	var p events.AgentClaimsPayload
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		t.Fatalf("payload of %s: %v", e.Type, err)
	}
	return p
}

// TestClaimStallGuardTripsWhenSeatsInARowNeverClaim is the incident's shape:
// seats of one template wake and never claim the work they were spawned for.
// The third in a row trips the stall: one alert names the template, its
// provider, and every template keeps its routed demand.
func TestClaimStallGuardTripsWhenSeatsInARowNeverClaim(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3"}
	h.demand[otherTemplate] = []string{"step-9"}
	h.claim(h.spawn(otherTemplate, "step-8")) // the other template's seats claim throughout
	first := h.now.Add(30*time.Second + claimStallAlertAfter)
	for i, trigger := range h.demand[stallTemplate] {
		h.overdueSeat(trigger)
		if i < claimStallTrip-1 && len(h.stalls()) != 0 {
			t.Fatalf("stalled after %d seat(s), want a stall only at %d", i+1, claimStallTrip)
		}
	}
	stalls := h.stalls()
	if len(stalls) != 1 {
		t.Fatalf("stalls = %d, want exactly one", len(stalls))
	}
	p := stallPayload(t, stalls[0])
	if p.Template != stallTemplate || p.Provider != stallProvider || p.Seats != claimStallTrip ||
		p.Action != events.AgentClaimsAlerted || p.Cause != events.AgentClaimsCauseSeats || !p.Since.Equal(first) || p.Until != nil || p.Episode == "" {
		t.Fatalf("payload %+v, want the template, its provider, %d seats overdue since %v", p, claimStallTrip, first)
	}
	if stalls[0].Subject != stallTemplate || !strings.Contains(stalls[0].Message, stallProvider) {
		t.Fatalf("alert %+v, want it about the template and naming the provider", stalls[0])
	}
	if got := h.pass(stallTemplate); !reflect.DeepEqual(got, h.demand[stallTemplate]) {
		t.Fatalf("stalled template's demand %v, want all unchanged", got)
	}
	if got := h.pass(otherTemplate); !reflect.DeepEqual(got, []string{"step-9"}) {
		t.Fatalf("another template's demand %v, want it untouched", got)
	}
	if !strings.Contains(h.stderr.String(), "claims-stall guard: "+stallTemplate) {
		t.Fatalf("stderr = %q, want the stall named", h.stderr.String())
	}
}

// A burst of failed creates in one tick (a restart, a runtime hiccup) cannot
// trip a stall by itself: only failures that go on claimStallMinSpan later do.
func TestClaimStallGuardABurstIsOneEvent(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1"}
	h.pass(stallTemplate)
	for range 6 {
		h.failCreate("step-1")
	}
	if len(h.stalls()) != 0 {
		t.Fatal("a one-tick burst of failed creates tripped a stall")
	}
	h.advance(claimStallMinSpan)
	h.failCreate("step-1")
	if len(h.stalls()) != 1 {
		t.Fatalf("stalls = %d after failures spread over %v, want one", len(h.stalls()), claimStallMinSpan)
	}
}

// A claim by any seat of the template ends the streak: failures before it
// and after it are not in a row.
func TestClaimStallGuardAClaimResetsTheStreak(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3", "step-4", "step-5"}
	h.overdueSeat("step-1")
	h.overdueSeat("step-2")
	ok := h.spawn(stallTemplate, "step-3")
	h.claim(ok)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-4", "step-5"}
	h.overdueSeat("step-4")
	h.overdueSeat("step-5")
	if len(h.stalls()) != 0 {
		t.Fatal("stalled across a claim")
	}
	h.overdueSeat("step-1")
	if len(h.stalls()) != 1 {
		t.Fatalf("stalls = %d, want one at the third failure after the claim", len(h.stalls()))
	}
}

// A seat counts once, however many of its notifications say it failed: the
// ladder's escalation, the alert threshold and its idle close are one seat.
func TestClaimStallGuardCountsASeatOnce(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2"}
	for _, trigger := range []string{"step-1", "step-2"} {
		s := h.spawn(stallTemplate, trigger)
		h.advance(30 * time.Second)
		h.wake(s)
		woke := h.now
		h.advance(4*time.Minute + 30*time.Second)
		h.escalate(s)
		h.pass(stallTemplate)
		h.advance(6 * time.Minute)
		h.close(s, "idle", woke)
	}
	if len(h.stalls()) != 0 {
		t.Fatalf("two seats, each failing three ways, tripped a stall: %v", h.stalls())
	}
}

// Seats that did not get their chance are neutral: one closed before the
// alert threshold (a config drift, an operator stop), one whose trigger another
// seat served, and one no demand spawned. None counts, none resets.
func TestClaimStallGuardNeutralSeats(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3"}
	h.overdueSeat("step-1")
	h.overdueSeat("step-2")

	early := h.spawn(stallTemplate, "step-3")
	h.advance(30 * time.Second)
	h.wake(early)
	woke := h.now
	h.advance(time.Minute)
	h.close(early, "drained", woke)

	served := h.spawn(stallTemplate, "step-9") // step-9 is not waiting: another seat took it
	h.advance(30 * time.Second)
	h.wake(served)
	h.advance(claimStallAlertAfter)
	h.pass(stallTemplate)

	nobody := h.spawn(stallTemplate, "")
	h.advance(30 * time.Second)
	h.wake(nobody)
	h.advance(claimStallAlertAfter)
	h.pass(stallTemplate)

	if len(h.stalls()) != 0 {
		t.Fatalf("neutral seats tripped a stall: %v", h.stalls())
	}
	h.overdueSeat("step-3")
	if len(h.stalls()) != 1 {
		t.Fatalf("stalls = %d, want the third real failure to trip", len(h.stalls()))
	}
}

// The work ladder's trigger escalation is a failure on its own while the
// trigger waits; an escalation about work that no longer waits is not.
func TestClaimStallGuardCountsTheLaddersEscalation(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3"}
	h.pass(stallTemplate)
	h.escalate(h.spawn(stallTemplate, "step-9")) // step-9 does not wait
	for i := 1; i <= claimStallTrip; i++ {
		s := h.spawn(stallTemplate, fmt.Sprintf("step-%d", i))
		h.advance(5 * time.Minute)
		h.escalate(s)
		if i < claimStallTrip && len(h.stalls()) != 0 {
			t.Fatalf("stalled after %d waiting escalation(s): the one about work that does not wait counted", i)
		}
	}
	if len(h.stalls()) != 1 {
		t.Fatalf("stalls = %d, want one from %d escalations", len(h.stalls()), claimStallTrip)
	}
}

// A seat can be the third overdue failure and still claim at minute six.
// Further overdue failures count in the episode without another alert.
func TestClaimStallGuardSlowSeatClaimsAtMinuteSix(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3", "step-4"}
	h.overdueSeat("step-1")
	h.overdueSeat("step-2")
	slow := h.overdueSeat("step-3")
	stalls := h.stalls()
	if len(stalls) != 1 {
		t.Fatalf("stalls at minute three = %d, want one", len(stalls))
	}
	episode := stallPayload(t, stalls[0]).Episode
	fourth := h.spawn(stallTemplate, "step-4")
	h.wake(fourth)
	h.advance(6*time.Minute - claimStallAlertAfter)
	if got := h.pass(stallTemplate); !reflect.DeepEqual(got, h.demand[stallTemplate]) {
		t.Fatalf("demand at minute six = %v, want all of it", got)
	}
	if len(h.stalls()) != 1 {
		t.Fatalf("extra alert in the same episode: %v", h.stalls())
	}
	h.claim(slow)
	resumed := h.ofType(events.AgentClaimsResumed)
	if len(resumed) != 1 {
		t.Fatalf("resumed %v, want one after the slow seat claims", resumed)
	}
	if p := stallPayload(t, resumed[0]); p.Episode != episode || p.Cause != events.AgentClaimsCauseClaimed || p.Seats != 4 {
		t.Fatalf("resumed payload %+v, want the same episode with all four failures counted", p)
	}
}

// A config change that moves the template to another provider starts a new
// epoch: the stall is forgotten, the demand counts, and seats created before
// the move count for nothing.
func TestClaimStallGuardAProviderMoveStartsAfresh(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3"}
	var old []stallSeat
	for _, trigger := range []string{"step-1", "step-2", "step-3"} {
		old = append(old, h.overdueSeat(trigger))
	}
	if len(h.stalls()) != 1 {
		t.Fatal("no stall")
	}
	lingering := h.spawn(stallTemplate, "step-1")
	h.advance(30 * time.Second)
	h.wake(lingering)
	h.advance(time.Minute)
	h.guard.configure(stallConfig("codex"))
	if got := h.pass(stallTemplate); len(got) != 3 {
		t.Fatalf("demand %v after the move, want it all counted", got)
	}
	resumed := h.ofType(events.AgentClaimsResumed)
	if len(resumed) != 1 || stallPayload(t, resumed[0]).Cause != events.AgentClaimsCauseConfigChanged || stallPayload(t, resumed[0]).Provider != stallProvider {
		t.Fatalf("resumed %v, want the move to end the stall on %s", resumed, stallProvider)
	}
	h.advance(claimStallAlertAfter)
	h.pass(stallTemplate)
	for _, s := range old {
		h.close(s, "idle", s.created.Add(30*time.Second))
	}
	if len(h.stalls()) != 1 {
		t.Fatalf("stalls = %d: seats from before the move counted on the new provider", len(h.stalls()))
	}
	h.overdueSeat("step-1")
	h.overdueSeat("step-2")
	h.overdueSeat("step-3")
	stalls := h.stalls()
	if len(stalls) != 2 || stallPayload(t, stalls[1]).Provider != "codex" {
		t.Fatalf("stalls %v, want a second one on the new provider", stalls)
	}
}

// The journal keeps the waiting work current between demand passes: work that
// left the open state (a canceled run's steps closed, another seat took it)
// does not wait, even while a reused demand snapshot still lists it, so the
// seats spawned for it are not failures.
func TestClaimStallGuardFollowsTheWorkBeads(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3"}
	h.pass(stallTemplate)
	var seats []stallSeat
	for _, trigger := range h.demand[stallTemplate] {
		s := h.spawn(stallTemplate, trigger)
		h.advance(30 * time.Second)
		h.wake(s)
		seats = append(seats, s)
	}
	for _, id := range []string{"step-1", "step-2", "step-3"} {
		h.workEvent(events.BeadClosed, id, "closed", "")
	}
	h.advance(claimStallAlertAfter)
	h.pass(stallTemplate) // a snapshot read before the closes still lists them
	for _, s := range seats {
		h.close(s, "idle", s.created.Add(30*time.Second))
	}
	if len(h.stalls()) != 0 {
		t.Fatalf("seats whose work closed under them tripped a stall: %v", h.stalls())
	}
}

// A work bead moving to in_progress under a seat's session id is that seat's
// claim, before its session bead says so: it ends the streak, and the episode.
func TestClaimStallGuardAWorkBeadClaimCounts(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3", "step-4"}
	for _, trigger := range []string{"step-1", "step-2", "step-3"} {
		h.overdueSeat(trigger)
	}
	if len(h.stalls()) != 1 {
		t.Fatal("no stall")
	}
	seat := h.spawn(stallTemplate, "step-1")
	h.advance(30 * time.Second)
	h.wake(seat)
	h.workEvent(events.BeadUpdated, "step-1", "in_progress", seat.id)
	if resumed := h.ofType(events.AgentClaimsResumed); len(resumed) != 1 {
		t.Fatalf("resumed %v, want the work bead's claim to end the stall", resumed)
	}
	if got := h.pass(stallTemplate); len(got) != 4 {
		t.Fatalf("demand %v after the claim, want all of it unchanged", got)
	}
}

// A streak is bounded in time: failures more than claimStallWindow apart are
// not a dead provider, they are unrelated bad luck.
func TestClaimStallGuardStreakWindow(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3", "step-4"}
	h.overdueSeat("step-1")
	h.overdueSeat("step-2")
	h.advance(claimStallWindow)
	h.overdueSeat("step-3")
	if len(h.stalls()) != 0 {
		t.Fatal("failures more than a window apart tripped a stall")
	}
	h.overdueSeat("step-4")
	if len(h.stalls()) != 0 {
		t.Fatal("two failures within the window tripped a stall")
	}
	h.overdueSeat("step-1")
	if len(h.stalls()) != 1 {
		t.Fatalf("stalls = %d, want one at the third failure within the window", len(h.stalls()))
	}
}

// A demand pass that builds one template's demand (the legacy control
// dispatcher's) says nothing about the others: their waiting work stands, and
// a seat's failure after it still counts.
func TestClaimStallGuardAPartialPassKeepsOtherTemplatesWaiting(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3"}
	h.pass(stallTemplate)
	partial := func() {
		h.guard.observeDemand(map[string]int{"core.control-dispatcher": 1}, map[string]scaleCheckDemand{"core.control-dispatcher": {Count: 1, WorkBeadIDs: []string{"ctl-1"}}})
	}
	for _, trigger := range []string{"step-1", "step-2", "step-3"} {
		s := h.spawn(stallTemplate, trigger)
		partial()
		h.close(s, "failed-create", time.Time{})
		h.advance(time.Minute)
	}
	if len(h.stalls()) != 1 {
		t.Fatalf("stalls = %d: a control-dispatcher-only pass erased the template's waiting work", len(h.stalls()))
	}
}

// A seat first seen already holding a claim made before the stall (after a
// controller restart the journal re-announces live seats) neither resets the
// streak nor ends the stall: only a claim newer than the failures answers
// them.
func TestClaimStallGuardAnOldClaimAnswersNothing(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3", "step-4"}
	old := stallSeat{id: "gcg-session-old", template: stallTemplate, trigger: "step-0", created: h.now.Add(-2 * time.Hour)}
	oldClaim := fmt.Sprintf(`{"v":1,"claims":[{"store":"city","bead":"step-0","gen":2,"at":%q,"via":"claim"}]}`, h.now.Add(-time.Hour).Format(time.RFC3339Nano))
	h.overdueSeat("step-1")
	h.seatEvent(events.BeadUpdated, old.id, old.template, old.created, map[string]string{beadmeta.TriggerBeadIDMetadataKey: "step-0", "state": "awake", session.WorkStartedKey: oldClaim})
	h.overdueSeat("step-2")
	h.overdueSeat("step-3")
	if len(h.stalls()) != 1 {
		t.Fatalf("stalls = %d: an hour-old claim reset the streak", len(h.stalls()))
	}
	again := stallSeat{id: "gcg-session-old-2", template: stallTemplate, trigger: "step-0", created: h.now.Add(-2 * time.Hour)}
	h.seatEvent(events.BeadUpdated, again.id, again.template, again.created, map[string]string{beadmeta.TriggerBeadIDMetadataKey: "step-0", "state": "awake", session.WorkStartedKey: oldClaim})
	if resumed := h.ofType(events.AgentClaimsResumed); len(resumed) != 0 {
		t.Fatalf("resumed %v: a claim from before the stall ended it", resumed)
	}
}

// A claim's first write sets the bead's assignee to the seat's session id;
// gc.session_id follows in a second write. The first already counts.
func TestClaimStallGuardAnAssigneeClaimCounts(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3", "step-4"}
	for _, trigger := range []string{"step-1", "step-2", "step-3"} {
		h.overdueSeat(trigger)
	}
	seat := h.spawn(stallTemplate, "step-4")
	h.advance(30 * time.Second)
	h.wake(seat)
	h.workEventBead(events.BeadUpdated, beads.Bead{ID: "step-4", Title: "step-4", Status: "in_progress", Type: "task", Assignee: seat.id, Metadata: map[string]string{}}, "")
	if resumed := h.ofType(events.AgentClaimsResumed); len(resumed) != 1 {
		t.Fatalf("resumed %v, want the assignee write to count as the seat's claim", resumed)
	}
}

// A late pass timestamps the alert when it sees the failures, not when
// they crossed the threshold, so recent-event readers can find it.
func TestClaimStallGuardAlertsWhenObserved(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3"}
	for _, trigger := range h.demand[stallTemplate] {
		s := h.spawn(stallTemplate, trigger)
		h.advance(time.Minute)
		h.wake(s)
	}
	h.pass(stallTemplate)
	h.advance(claimStallAlertAfter + 5*time.Minute)
	h.pass(stallTemplate) // the first pass after the alert thresholds, long after them
	stalls := h.stalls()
	if len(stalls) != 1 {
		t.Fatalf("stalls = %d, want one", len(stalls))
	}
	if !stalls[0].Ts.Equal(h.now) {
		t.Fatalf("stall recorded at %v, want when the guard noticed it (%v): a gc events --since reader must see it", stalls[0].Ts, h.now)
	}
}

// The streak window is the newest failure's: a failure that arrives late but
// is dated more than claimStallWindow before the newest does not complete a
// streak with the fresh ones.
func TestClaimStallGuardWindowIsTheNewestFailures(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3"}
	h.pass(stallTemplate)
	old := h.spawn(stallTemplate, "step-3")
	h.advance(30 * time.Second)
	h.wake(old)
	woke := h.now
	h.advance(claimStallWindow + 5*time.Minute)
	h.failCreate("step-1")
	h.advance(3 * time.Minute)
	h.failCreate("step-2")
	// The old seat's close arrives now, dated by the event; its overdue
	// failure is dated at its alert threshold, long before the window.
	h.guard.mu.Lock()
	alerts := h.guard.failedLocked(h.guard.seats[old.id], woke.Add(claimStallAlertAfter))
	h.guard.mu.Unlock()
	if len(alerts) != 0 || len(h.stalls()) != 0 {
		t.Fatalf("a failure dated %v before the newest completed a streak", h.now.Sub(woke.Add(claimStallAlertAfter)))
	}
}

// A partial pass keeps the other templates' waiting work, and the index that
// follows work beads covers it too: a waiting bead of an unprobed template
// that closes no longer waits.
func TestClaimStallGuardAPartialPassKeepsTheIndex(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1"}
	h.pass(stallTemplate)
	h.guard.observeDemand(map[string]int{"core.control-dispatcher": 1}, map[string]scaleCheckDemand{"core.control-dispatcher": {Count: 1, WorkBeadIDs: []string{"ctl-1"}}})
	h.workEvent(events.BeadClosed, "step-1", "closed", "")
	h.guard.mu.Lock()
	waits := h.guard.templates[stallTemplate].waits("step-1")
	h.guard.mu.Unlock()
	if waits {
		t.Fatal("a closed bead of an unprobed template still waits: the partial pass dropped it from the index")
	}
}

// A seat the guard watched that claims just after it was counted overdue (a
// slow claim, or a claim the journal reports late) answers its own failure.
// Its claim is news when the guard sees it, whatever the hook's clock said.
func TestClaimStallGuardALateClaimAnswersItsOwnFailure(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3"}
	h.overdueSeat("step-1")
	h.overdueSeat("step-2")
	late := h.overdueSeat("step-3")
	if len(h.stalls()) != 1 {
		t.Fatal("no stall")
	}
	h.advance(10 * time.Second)
	skewed := fmt.Sprintf(`{"v":1,"claims":[{"store":"city","bead":"step-3","gen":2,"at":%q,"via":"claim"}]}`, h.now.Add(-30*time.Minute).Format(time.RFC3339Nano))
	h.seatEvent(events.BeadUpdated, late.id, late.template, late.created, map[string]string{beadmeta.TriggerBeadIDMetadataKey: "step-3", "state": "awake", session.WorkStartedKey: skewed})
	if resumed := h.ofType(events.AgentClaimsResumed); len(resumed) != 1 {
		t.Fatalf("resumed %v, want the watched seat's late claim to end the stall despite its lagging clock", resumed)
	}
}

// A seat that claimed once and claims again (a continuation session taking its
// next bead) ends the streak again: its first claim does not use up its later
// ones.
func TestClaimStallGuardARepeatedClaimResetsTheStreak(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3", "step-4"}
	h.pass(stallTemplate)
	healthy := h.spawn(stallTemplate, "step-1")
	h.claim(healthy)
	h.overdueSeat("step-2")
	h.overdueSeat("step-3")
	h.advance(time.Second)
	h.claim(healthy)
	h.overdueSeat("step-4")
	if len(h.stalls()) != 0 {
		t.Fatalf("stalled though the seat claimed again between the failures: %v", h.stalls())
	}
}

// A seat that claimed before the stall and claims again after it ends the
// stall, through its session bead's cell or a work bead it takes.
func TestClaimStallGuardARepeatedClaimEndsTheStall(t *testing.T) {
	for name, claimAgain := range map[string]func(h *claimStallHarness, s stallSeat){
		"work_started": func(h *claimStallHarness, s stallSeat) { h.claim(s) },
		"work bead": func(h *claimStallHarness, s stallSeat) {
			h.workEvent(events.BeadUpdated, "step-1", "in_progress", s.id)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newClaimStallHarness(t)
			h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3", "step-4"}
			h.pass(stallTemplate)
			healthy := h.spawn(stallTemplate, "step-4")
			h.claim(healthy)
			h.advance(time.Minute)
			for _, trigger := range []string{"step-1", "step-2", "step-3"} {
				h.overdueSeat(trigger)
			}
			if len(h.stalls()) != 1 {
				t.Fatalf("stalls = %d, want one", len(h.stalls()))
			}
			h.advance(10 * time.Second)
			claimAgain(h, healthy)
			if resumed := h.ofType(events.AgentClaimsResumed); len(resumed) != 1 {
				t.Fatalf("resumed %v, want the seat's new claim to end the stall", resumed)
			}
		})
	}
}

// Every later write to a seat's session bead carries its work_started cell
// again. A cell that names no newer claim is not one: it neither resets the
// streak nor ends a stall.
func TestClaimStallGuardARepeatedCellIsNoClaim(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3", "step-4"}
	h.pass(stallTemplate)
	healthy := h.spawn(stallTemplate, "step-1")
	cell := h.claim(healthy)
	h.overdueSeat("step-2")
	h.overdueSeat("step-3")
	h.cell(healthy, cell)
	h.overdueSeat("step-4")
	if len(h.stalls()) != 1 {
		t.Fatalf("stalls = %d, want one: an unchanged cell reset the streak", len(h.stalls()))
	}
	h.advance(time.Minute)
	h.cell(healthy, cell)
	if resumed := h.ofType(events.AgentClaimsResumed); len(resumed) != 0 {
		t.Fatalf("resumed %v: an unchanged cell ended the stall", resumed)
	}
}

// An overdue seat's failure is dated at its alert threshold but counted only at the
// next demand pass. Failures dated before the newest claim are answered by
// it, even when that pass runs after the claim: a delayed pass cannot trip a
// lane that claims again.
func TestClaimStallGuardFailuresBeforeAClaimAreAnswered(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3", "step-4"}
	h.pass(stallTemplate)
	for _, trigger := range []string{"step-1", "step-2", "step-3"} {
		h.wake(h.spawn(stallTemplate, trigger))
		h.advance(time.Minute)
	}
	h.advance(4 * time.Minute)
	h.claim(h.spawn(stallTemplate, "step-4"))
	h.pass(stallTemplate) // the first pass since: three alert thresholds from before the claim
	if len(h.stalls()) != 0 {
		t.Fatalf("failures dated before a newer claim tripped a stall: %v", h.stalls())
	}
}

// A claim made while the streak is empty still answers a failure dated before
// it and counted after it: seat A's alert threshold (T+3m30s) passes, seat B claims
// (T+3m40s), and the pass that counts A runs after B's claim. Two more
// failures after the claim are two, not three.
func TestClaimStallGuardAClaimOnAnEmptyStreakAnswersOlderFailures(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3", "step-4"}
	h.pass(stallTemplate)
	a := h.spawn(stallTemplate, "step-1")
	h.advance(30 * time.Second)
	h.wake(a)
	h.advance(claimStallAlertAfter + 10*time.Second)
	h.claim(h.spawn(stallTemplate, "step-2"))
	h.pass(stallTemplate)
	h.overdueSeat("step-3")
	h.overdueSeat("step-4")
	if len(h.stalls()) != 0 {
		t.Fatalf("a failure dated before the claim completed a streak with two after it: %v", h.stalls())
	}
}

// A claim reported late (a seat first seen carrying a claim older than
// failures already counted) answers only the failures before it: a newer one
// stays in the streak.
func TestClaimStallGuardALateClaimKeepsNewerFailures(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3", "step-4"}
	h.pass(stallTemplate)
	h.overdueSeat("step-1")
	claimedAt := h.now
	h.overdueSeat("step-2")
	unseen := stallSeat{id: "gcg-session-unseen", template: stallTemplate, trigger: "step-9", created: claimedAt.Add(-time.Minute)}
	h.cell(unseen, fmt.Sprintf(`{"v":1,"claims":[{"store":"city","bead":"step-9","gen":2,"at":%q,"via":"claim"}]}`, claimedAt.Format(time.RFC3339Nano)))
	h.overdueSeat("step-3")
	if len(h.stalls()) != 0 {
		t.Fatalf("stalled on %v: the late claim answered nothing", h.stalls())
	}
	h.overdueSeat("step-4")
	if len(h.stalls()) != 1 {
		t.Fatalf("stalls = %d, want one: the late claim erased the failure after it", len(h.stalls()))
	}
}

// A claim is never newer than the notification that carries it: a seat first
// seen with a claim its hook dated ahead of the controller's clock answers no
// failure after that notification.
func TestClaimStallGuardAClaimDatedAheadAnswersNothingLater(t *testing.T) {
	h := newClaimStallHarness(t)
	h.demand[stallTemplate] = []string{"step-1", "step-2", "step-3"}
	h.pass(stallTemplate)
	ahead := stallSeat{id: "gcg-session-ahead", template: stallTemplate, trigger: "step-9", created: h.now}
	h.cell(ahead, fmt.Sprintf(`{"v":1,"claims":[{"store":"city","bead":"step-9","gen":2,"at":%q,"via":"claim"}]}`, h.now.Add(time.Hour).Format(time.RFC3339Nano)))
	for _, trigger := range h.demand[stallTemplate] {
		h.overdueSeat(trigger)
	}
	if len(h.stalls()) != 1 {
		t.Fatalf("stalls = %d, want one: a claim dated an hour ahead answered the failures after it", len(h.stalls()))
	}
}

// alertedClaimStall registers a guard that has an open stall episode.
func alertedClaimStall(t *testing.T, cityPath string, cfg *config.City, template string, demand []string, now func() time.Time) *claimStallHarness {
	t.Helper()
	h := newClaimStallHarness(t)
	h.guard.configure(cfg)
	h.now = now().Add(-5 * time.Minute)
	h.demand = map[string][]string{template: demand}
	h.pass(template)
	for range claimStallTrip {
		h.close(h.spawn(template, demand[0]), "failed-create", time.Time{})
		h.advance(time.Minute)
	}
	if len(h.stalls()) != 1 {
		t.Fatalf("stalls = %d, want an alert for %s", len(h.stalls()), template)
	}
	h.guard.now = now
	t.Cleanup(registerClaimStallGuard(context.Background(), cityPath, h.guard))
	return h
}

// openSessionBeads is store's open session beads of template.
func openSessionBeads(t *testing.T, store beads.Store, template string) []beads.Bead {
	t.Helper()
	all, err := store.List(beads.ListQuery{AllowScan: true})
	if err != nil {
		t.Fatal(err)
	}
	var out []beads.Bead
	for _, b := range all {
		if b.Type == sessionBeadType && b.Status != "closed" && b.Metadata["template"] == template {
			out = append(out, b)
		}
	}
	return out
}

// The legacy desired-state build still wants the full pool during a stall.
func TestClaimStallLegacyPassKeepsFullPoolDesired(t *testing.T) {
	cityPath := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "gc"},
		Agents:    []config.Agent{{Name: "dog", StartCommand: "true", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(5)}},
	}
	city := beads.NewMemStore()
	var demand []string
	for range 3 {
		b, err := city.Create(beads.Bead{Title: "routed", Type: "task", Status: "open", Metadata: map[string]string{"gc.routed_to": "dog"}})
		if err != nil {
			t.Fatal(err)
		}
		demand = append(demand, b.ID)
	}
	alertedClaimStall(t, cityPath, cfg, "dog", demand, time.Now)
	build := func() DesiredStateResult {
		snap, err := loadSessionBeadSnapshot(city)
		if err != nil {
			t.Fatal(err)
		}
		return buildDesiredStateWithSessionBeads("gc", cityPath, time.Now().UTC(), cfg, runtime.NewFake(), city, nil, snap, nil, io.Discard)
	}

	ds := build()
	rows := openSessionBeads(t, city, "dog")
	if len(rows) != len(demand) || len(ds.State) != len(demand) {
		t.Fatalf("created %d, desired %v; want %d dog seats during the stall", len(rows), desiredNames(ds), len(demand))
	}
	for _, row := range rows {
		name := row.Metadata["session_name"]
		if _, ok := ds.State[name]; !ok {
			t.Fatalf("desired %v, missing %s", desiredNames(ds), name)
		}
	}
}
