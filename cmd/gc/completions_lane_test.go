package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/executionevent"
	"github.com/gastownhall/gascity/internal/runtime"
)

func closedStepEvent(t *testing.T, stepID, rootID string) events.Event {
	t.Helper()
	payload, err := json.Marshal(beads.Bead{
		ID: stepID, Status: "closed",
		Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: rootID},
	})
	if err != nil {
		t.Fatalf("marshal step payload: %v", err)
	}
	return events.Event{Type: events.BeadClosed, Subject: stepID, Payload: payload}
}

// TestCompletionsLaneNamesRootsFromBothEventShapes pins the delta feed's two
// inputs. A step's closure reaches this process either as an execution.step_*
// fact (which states its RunID) or as a bead.closed notification carrying the
// physical step snapshot (whose gc.root_bead_id is the root). Missing either
// shape would leave a whole class of closes to wait for the hourly sweep.
func TestCompletionsLaneNamesRootsFromBothEventShapes(t *testing.T) {
	lane := newCompletionsLane()
	lane.observe(events.Event{Type: events.ExecutionStepCompleted, RunID: "gcg-root-a", Subject: "gcg-step-a"})
	lane.observe(closedStepEvent(t, "gcg-step-b", "gcg-root-b"))
	// Neither shape: ordinary traffic must cost the tick nothing.
	lane.observe(events.Event{Type: events.BeadUpdated, Subject: "ga-1"})
	lane.observe(closedStepEvent(t, "ga-2", ""))

	got := map[string]bool{}
	for _, id := range lane.takePending() {
		got[id] = true
	}
	if len(got) != 2 || !got["gcg-root-a"] || !got["gcg-root-b"] {
		t.Fatalf("pending roots = %v, want exactly gcg-root-a and gcg-root-b", got)
	}
	// Control: draining really drained, so the set above is per-pass and not
	// an ever-growing list the tick would re-walk.
	if rest := lane.takePending(); len(rest) != 0 {
		t.Fatalf("pending after drain = %v, want empty", rest)
	}
}

// TestCompletionsLaneSweepCadenceReplacesTriggerNameGating pins the schedule.
// The pre-slice gate was `trigger == "patrol"`, which under overload means
// "every tick" — explicit cadence state is what makes "rare" actually rare.
func TestCompletionsLaneSweepCadenceReplacesTriggerNameGating(t *testing.T) {
	now := time.Now()
	lane := newCompletionsLane()
	if _, due := lane.sweepDue(now); !due {
		t.Fatal("a lane that has never swept is not due; nothing has converged yet")
	}
	lane.noteSweepChunk(now, backstopReasonStartup, 0, 0, 0, true)
	if _, due := lane.sweepDue(now.Add(time.Minute)); due {
		t.Fatal("the sweep is due a minute after a full one; the cadence gate is not gating")
	}
	if _, due := lane.sweepDue(now.Add(completionsBackstopInterval)); !due {
		t.Fatal("the sweep is not due at its cadence")
	}
	// A gap in the feed makes it due immediately: the delta lane can no longer
	// claim to name every changed root.
	lane.force()
	if _, due := lane.sweepDue(now.Add(time.Second)); !due {
		t.Fatal("a feed gap did not force the sweep")
	}
}

// TestCompletionsLaneOverflowForcesTheSweep pins the other gap shape: more named
// roots than the lane will hold means candidates would have to be dropped, and a
// dropped root is a lifecycle gap nothing else is looking for.
func TestCompletionsLaneOverflowForcesTheSweep(t *testing.T) {
	lane := newCompletionsLane()
	lane.noteSweepChunk(time.Now(), backstopReasonStartup, 0, 0, 0, true)
	for i := range completionsCandidateCap + 1 {
		lane.observe(events.Event{Type: events.ExecutionStepCompleted, RunID: overflowBeadID(i)})
	}
	if reason, due := lane.sweepDue(time.Now()); !due || reason != backstopReasonCursorGap {
		t.Fatalf("candidate overflow left the sweep due=%t reason=%q, want due with reason %q", due, reason, backstopReasonCursorGap)
	}
	// Control: below the cap the lane keeps its candidates and stays un-forced.
	small := newCompletionsLane()
	small.noteSweepChunk(time.Now(), backstopReasonStartup, 0, 0, 0, true)
	small.observe(events.Event{Type: events.ExecutionStepCompleted, RunID: "gcg-root-a"})
	if _, due := small.sweepDue(time.Now()); due {
		t.Fatal("a single named root forced the sweep; overflow is not what the assertion above measured")
	}
	if got := small.takePending(); len(got) != 1 || got[0] != "gcg-root-a" {
		t.Fatalf("pending = %v, want [gcg-root-a]", got)
	}
}

// TestCompletionReconcileInputsNarrowToTheInfraStoreOnTheRuntimePlane is the
// operator invariant on the completions lane (ga-l7jdg, bd memory
// gascity-runtime-infra-store-invariant): city operations read the infra/class
// store only, so the tick's delta pass gets ONE leg — the graph class store —
// while the off-tick convergence lane keeps the whole fan it must converge.
//
// resolveGraphStore answers "the binding when the graph class is relocated, the
// city store otherwise", so the narrowing needs no special case for a
// single-store city: there the work store IS the infra store, and the runtime
// plane's one leg is the right one.
func TestCompletionReconcileInputsNarrowToTheInfraStoreOnTheRuntimePlane(t *testing.T) {
	cs := &controllerState{
		cfg:           &config.City{Workspace: config.Workspace{Name: "test-city"}},
		cityBeadStore: beads.NewMemStore(),
		beadStores:    map[string]beads.Store{"alpha": beads.NewMemStore(), "beta": beads.NewMemStore()},
		eventProv:     events.NewFake(),
	}

	ep, runtimeFan, _ := cs.completionReconcileInputs(runtimePlane)
	if ep == nil {
		t.Fatal("no event provider; the fixture cannot express the invariant")
	}
	if len(runtimeFan) != 1 {
		t.Fatalf("the runtime plane fans out to %d store(s), want 1 (the infra/class store)", len(runtimeFan))
	}
	// Control: the convergence lane keeps every store, so "one leg" above is a
	// narrowing and not a fan that collapsed for some other reason.
	_, reconcileFan, _ := cs.completionReconcileInputs(reconcilePlane)
	if len(reconcileFan) <= len(runtimeFan) {
		t.Fatalf("the convergence lane fans out to %d store(s) and the runtime plane to %d; the planes are not distinguishable",
			len(reconcileFan), len(runtimeFan))
	}
	if len(reconcileFan) != 3 {
		t.Fatalf("the convergence lane fans out to %d store(s), want 3 (city work + two rigs)", len(reconcileFan))
	}
}

// TestCompletionsSweepSummaryAccumulatesAcrossChunks pins that the sweep reports
// the SWEEP, not the chunk it happened to finish on.
//
// A chunked traversal that logged per chunk would report "converged 2 roots" for
// a city with two hundred, which is worse than silence: it reads as a healthy
// small city. The totals are therefore folded across chunks and emitted once,
// when a full traversal closes.
func TestCompletionsSweepSummaryAccumulatesAcrossChunks(t *testing.T) {
	lane := newCompletionsLane()
	now := time.Now()

	if _, done := lane.noteSweepChunk(now, backstopReasonCadence, 1, 2, 0, false); done {
		t.Fatal("an incomplete chunk closed the sweep")
	}
	if _, done := lane.noteSweepChunk(now.Add(time.Second), backstopReasonCadence, 2, 3, 0, false); done {
		t.Fatal("a second incomplete chunk closed the sweep")
	}
	total, done := lane.noteSweepChunk(now.Add(2*time.Second), backstopReasonCadence, 1, 1, 0, true)
	if !done {
		t.Fatal("the completing chunk did not close the sweep")
	}
	if total.Emitted != 4 || total.Roots != 6 {
		t.Fatalf("sweep totals = %+v, want 4 facts over 6 roots (the sum of all three chunks)", total)
	}
	if total.Elapsed < 2*time.Second {
		t.Fatalf("sweep elapsed = %s, want at least the 2s the chunks spanned", total.Elapsed)
	}

	// Control: the accumulators reset, so the NEXT sweep reports its own totals
	// rather than the running total since boot.
	second, done := lane.noteSweepChunk(now.Add(3*time.Second), backstopReasonCadence, 5, 5, 0, true)
	if !done || second.Emitted != 5 || second.Roots != 5 {
		t.Fatalf("second sweep totals = %+v (done=%t), want 5 facts over 5 roots", second, done)
	}
}

// TestCompletionsSweepAlwaysReportsItselfAndItsDarkStores pins the observability
// contract for a lane that runs on a background goroutine: a clean pass says so,
// and a store it could not list says so louder.
//
// A traversal skips an unlistable store deliberately, so one dark store cannot
// stall the sweep. Skipped SILENTLY, that is a convergence lane converging
// nothing while looking exactly like a lane with nothing to converge.
func TestCompletionsSweepAlwaysReportsItselfAndItsDarkStores(t *testing.T) {
	var stderr bytes.Buffer
	cs := &controllerState{
		cfg:           &config.City{Workspace: config.Workspace{Name: "test-city"}},
		cityBeadStore: beads.NewMemStore(),
		eventProv:     events.NewFake(),
	}
	cr := &CityRuntime{cityName: "test-city", cityPath: t.TempDir(), cfg: cs.cfg, cs: cs, logPrefix: "gc", stderr: &stderr}

	cr.runCompletionsSweepChunk(&executionevent.CompletionBackstop{}, cr.completionsLaneOf(), backstopReasonCadence)
	if got := stderr.String(); !strings.Contains(got, "completions sweep: reason=cadence converged") {
		t.Fatalf("a clean sweep logged %q, want a completion line — a silent convergence lane cannot be told from a stopped one", got)
	}

	// A store whose root list fails is named.
	stderr.Reset()
	cs.cityBeadStore = errorListStore{Store: beads.NewMemStore(), err: errors.New("dolt circuit breaker is open")}
	cr.runCompletionsSweepChunk(&executionevent.CompletionBackstop{}, cr.completionsLaneOf(), backstopReasonCursorGap)
	got := stderr.String()
	if !strings.Contains(got, "dolt circuit breaker is open") {
		t.Fatalf("a dark store logged %q, want the list failure named", got)
	}
	// Control: the sweep still reports itself, so the failure line is additional
	// information rather than a replacement for the liveness signal.
	if !strings.Contains(got, "completions sweep: reason=cursor-gap converged") {
		t.Fatalf("a sweep over a dark store logged %q, want the completion line too, naming why it was due", got)
	}
}

// TestCompletionsStartupSweepRepairsCrashWindowGap is the other half of the pair
// with TestControllerStateBeadEventWatcherLeavesCompletionRepairToStartupSweep:
// the boot path no longer reconciles completions inline, so the sweep has to be
// demonstrably the owner of the repair that deletion gave up.
//
// The gap is the crash window: a controller died after the durable bead.closed
// hit the journal but before its best-effort execution.step_completed did. The
// close is therefore already BELOW a fresh watcher's cursor and no tail will
// ever redeliver it, and the delta lane names no root for it either — so the
// only thing that converges it is a whole-corpus pass. A fresh lane reports its
// first sweep due for reason "startup" precisely so that pass runs once per
// boot without waiting out the cadence.
func TestCompletionsStartupSweepRepairsCrashWindowGap(t *testing.T) {
	backing := beads.NewMemStore()
	root, err := backing.Create(beads.Bead{ID: "gcg-run", Metadata: map[string]string{
		beadmeta.KindMetadataKey: beadmeta.KindWorkflow, "gc.formula_contract": "graph.v2",
	}})
	if err != nil {
		t.Fatal(err)
	}
	step, err := backing.Create(beads.Bead{ID: "gcg-build-attempt", Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey: root.ID,
		beadmeta.StepIDMetadataKey:     "build",
		beadmeta.SessionIDMetadataKey:  "gcs-session",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := backing.Close(step.ID); err != nil {
		t.Fatal(err)
	}

	// The close is durable in the journal before this process starts; its
	// completion fact is not. This is exactly what the boot-path reconcile used
	// to repair.
	ep := events.NewFake()
	ep.Record(closedStepEvent(t, step.ID, root.ID))

	cs := &controllerState{
		cfg:           &config.City{Workspace: config.Workspace{Name: "test-city"}},
		cityBeadStore: backing,
		eventProv:     ep,
	}
	cr := &CityRuntime{cityName: "test-city", cityPath: t.TempDir(), cfg: cs.cfg, cs: cs, logPrefix: "gc", stderr: &bytes.Buffer{}}
	lane := cr.completionsLaneOf()

	reason, due := lane.sweepDue(time.Now())
	if !due || reason != backstopReasonStartup {
		t.Fatalf("a fresh lane reports (reason=%q, due=%t), want a startup sweep due immediately: without it the crash-window gap waits out the full cadence", reason, due)
	}

	result := cr.runCompletionsSweepChunk(&executionevent.CompletionBackstop{}, lane, reason)
	if result.Emitted != 1 || !result.SweepComplete {
		t.Fatalf("startup sweep = %+v, want one repaired fact and a complete traversal", result)
	}
	completed, err := ep.List(events.Filter{Type: events.ExecutionStepCompleted, Subject: step.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(completed) != 1 {
		t.Fatalf("completed events after the startup sweep = %#v, want one", completed)
	}
	if got := completed[0]; got.RunID != root.ID || got.SessionID != "gcs-session" || got.StepID != "build" {
		t.Fatalf("repaired completion fact = %#v", got)
	}

	// Idempotency: the journal's exact fact is the record, so the cadence sweep
	// that follows the startup one does not restate the repair.
	if again := cr.runCompletionsSweepChunk(&executionevent.CompletionBackstop{}, lane, backstopReasonCadence); again.Emitted != 0 {
		t.Fatalf("second sweep = %+v, want no new facts", again)
	}
}

// errorListStore fails every metadata list, standing in for a store whose
// backend is refusing (a dolt circuit breaker, a dead remote).
type errorListStore struct {
	beads.Store
	err error
}

func (s errorListStore) ListByMetadata(map[string]string, int, ...beads.QueryOpt) ([]beads.Bead, error) {
	return nil, s.err
}

// TestBackstopAgeFieldsDistinguishNeverRanFromJustRan pins the one distinction a
// liveness field has to make. A lane that has never converged and a lane that
// converged a second ago are opposite conditions; reporting both as an age of
// zero is how a stalled backstop hides in a dashboard.
func TestBackstopAgeFieldsDistinguishNeverRanFromJustRan(t *testing.T) {
	never := map[string]any{}
	addBackstopAgeFields(never, time.Time{}, "", false)
	if never["backstop_ran"] != false {
		t.Fatalf("never-ran fields = %v, want backstop_ran=false", never)
	}
	if _, ok := never["backstop_age_seconds"]; ok {
		t.Fatalf("never-ran fields = %v, want no age — an age of zero reads as 'just converged'", never)
	}

	ran := map[string]any{}
	addBackstopAgeFields(ran, time.Now().Add(-90*time.Second), backstopReasonCadence, true)
	if ran["backstop_ran"] != true {
		t.Fatalf("ran fields = %v, want backstop_ran=true", ran)
	}
	age, ok := ran["backstop_age_seconds"].(int)
	if !ok || age < 89 || age > 91 {
		t.Fatalf("ran fields = %v, want an age near 90s", ran)
	}
	if ran["backstop_last_reason"] != backstopReasonCadence {
		t.Fatalf("ran fields = %v, want the reason the pass was due", ran)
	}
}

// TestCompletionsSweepReportsWhyItWasDue pins the completions lane's half of the
// trace contract, which the route-recovery lane already met and this one did not.
//
// `backstop_last_reason` is one trace field written by two lanes, so an operator
// reading it must not have to know which lane wrote it — and a lane that always
// writes an empty reason turns "why did the convergence pass run" into a question
// the trace cannot answer. That matters most in the case worth noticing: a sweep
// running because the event feed declared a GAP is a different event from a sweep
// running on its hourly cadence, and only the reason distinguishes them.
func TestCompletionsSweepReportsWhyItWasDue(t *testing.T) {
	now := time.Now()

	// Nothing has converged yet: the first sweep is a startup pass.
	lane := newCompletionsLane()
	if reason, due := lane.sweepDue(now); !due || reason != backstopReasonStartup {
		t.Fatalf("a fresh lane is due=%t reason=%q, want due with reason %q", due, reason, backstopReasonStartup)
	}
	if _, done := lane.noteSweepChunk(now, backstopReasonStartup, 1, 1, 0, true); !done {
		t.Fatal("the completing chunk did not close the sweep")
	}
	at, reason, ran := lane.lastSweep()
	if !ran || reason != backstopReasonStartup || !at.Equal(now) {
		t.Fatalf("lastSweep = (%s, %q, %t), want the startup pass", at, reason, ran)
	}

	// Cadence and a feed gap are different events, and the trace must say which.
	if r, due := lane.sweepDue(now.Add(completionsBackstopInterval)); !due || r != backstopReasonCadence {
		t.Fatalf("at cadence due=%t reason=%q, want due with reason %q", due, r, backstopReasonCadence)
	}
	lane.force()
	gapReason, due := lane.sweepDue(now.Add(time.Second))
	if !due || gapReason != backstopReasonCursorGap {
		t.Fatalf("after a feed gap due=%t reason=%q, want due with reason %q", due, gapReason, backstopReasonCursorGap)
	}
	lane.noteSweepChunk(now.Add(time.Second), gapReason, 0, 0, 0, true)
	if _, reason, _ = lane.lastSweep(); reason != backstopReasonCursorGap {
		t.Fatalf("lastSweep reason after a gap-driven sweep = %q, want %q", reason, backstopReasonCursorGap)
	}

	// And it reaches the tick record, which is the whole point of latching it.
	fields := map[string]any{}
	at, reason, ran = lane.lastSweep()
	addBackstopAgeFields(fields, at, reason, ran)
	if fields["backstop_last_reason"] != backstopReasonCursorGap {
		t.Fatalf("tick fields = %v, want backstop_last_reason=%q", fields, backstopReasonCursorGap)
	}
	// Control: the field is absent, not empty, before any sweep — so a reason
	// that never got latched fails loudly here instead of reading as "cadence".
	fresh := map[string]any{}
	freshAt, freshReason, freshRan := newCompletionsLane().lastSweep()
	addBackstopAgeFields(fresh, freshAt, freshReason, freshRan)
	if _, present := fresh["backstop_last_reason"]; present {
		t.Fatalf("a lane that never swept reported %v, want no reason at all", fresh)
	}
}

// TestCompletionsLaneForceBeforeFirstSweepStaysStartup pins Finding 2's fix: a
// feed-gap force that arrives BEFORE the lane's first sweep must not demote that
// boot sweep from startup to cursor-gap: the summary line and the trace field
// would then report a gap for every boot. sweepDue keeps startup ahead of forced
// until the first full sweep completes.
func TestCompletionsLaneForceBeforeFirstSweepStaysStartup(t *testing.T) {
	now := time.Now()
	lane := newCompletionsLane()

	// The delta-lane gap callback can force() the lane at boot, before the first
	// sweep has run.
	lane.force()

	reason, due := lane.sweepDue(now)
	if !due || reason != backstopReasonStartup {
		t.Fatalf("a force before the first sweep left it due=%t reason=%q, want due with reason %q", due, reason, backstopReasonStartup)
	}

	// Once the first full traversal completes, sweepRan latches and the force is
	// cleared together, so a LATER gap is correctly reported as a cursor gap —
	// the startup precedence applies only to the first sweep, it is not a
	// permanent override of the gap reason.
	lane.noteSweepChunk(now, reason, 0, 0, 0, true)
	lane.force()
	if r, due := lane.sweepDue(now.Add(time.Second)); !due || r != backstopReasonCursorGap {
		t.Fatalf("a gap after the first sweep is due=%t reason=%q, want due with reason %q", due, r, backstopReasonCursorGap)
	}
}

// gatedStepStore holds every metadata list until the gate opens, standing in for
// a store that takes seconds per workflow root.
type gatedStepStore struct {
	beads.Store
	reading chan struct{}
	gate    chan struct{}
}

func (s gatedStepStore) ListByMetadata(filter map[string]string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	s.reading <- struct{}{}
	<-s.gate
	return s.Store.ListByMetadata(filter, limit, opts...)
}

// TestCompletionsDeltaPassDoesNotHoldTheTick pins the split of gc-snsf.438.1:
// the tick's phase returns while the delta pass is still reading the steps of a
// named root, a root named meanwhile waits for the next pass, and the stranded
// completion fact is still repaired.
func TestCompletionsDeltaPassDoesNotHoldTheTick(t *testing.T) {
	backing := beads.NewMemStore()
	root, err := backing.Create(beads.Bead{ID: "gcg-run", Metadata: map[string]string{
		beadmeta.KindMetadataKey:            beadmeta.KindWorkflow,
		beadmeta.FormulaContractMetadataKey: beadmeta.FormulaContractGraphV2,
	}})
	if err != nil {
		t.Fatal(err)
	}
	step, err := backing.Create(beads.Bead{ID: "gcg-build", Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey: root.ID,
		beadmeta.StepIDMetadataKey:     "build",
		beadmeta.SessionIDMetadataKey:  "gcs-session",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := backing.Close(step.ID); err != nil {
		t.Fatal(err)
	}
	store := gatedStepStore{Store: backing, reading: make(chan struct{}), gate: make(chan struct{})}
	ep := events.NewFake()
	cs := &controllerState{
		cfg:           &config.City{Workspace: config.Workspace{Name: "test-city"}},
		cityBeadStore: store,
		eventProv:     ep,
	}
	cr := &CityRuntime{cityName: "test-city", cityPath: t.TempDir(), cfg: cs.cfg, cs: cs, logPrefix: "gc", stderr: &bytes.Buffer{}}
	lane := cr.completionsLaneOf()
	ctx, cancel := context.WithCancel(context.Background())
	done := cr.startCompletionsDeltaLane(ctx, lane)
	await := func(what string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	phase := func() {
		t.Helper()
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			cr.tickReconcileExecutionCompletions(&tickPass{ctx: ctx})
		}()
		await("the tick's phase to return", returned)
	}

	lane.observe(closedStepEvent(t, step.ID, root.ID))
	if got := lane.deltaFields(time.Now()); got["named_roots"] != 1 || got["delta_ran"] != false {
		t.Fatalf("trace fields before any pass = %v, want one named root and no pass", got)
	}
	phase()
	await("the delta pass to read the root's steps", store.reading)

	// The pass is held inside the store. The next tick's phase still returns, and
	// a root named meanwhile waits for the next pass.
	lane.observe(events.Event{Type: events.ExecutionStepStarted, RunID: "gcg-other"})
	phase()
	if !cr.offTickStoreWorkInFlight() {
		t.Fatal("a delta pass inside the store is not counted as store work, so a suspension would stop the store under it")
	}
	if got := lane.deltaFields(time.Now()); got["named_roots"] != 1 || got["delta_ran"] != false {
		t.Fatalf("trace fields during the first pass = %v, want the second root waiting and no finished pass", got)
	}

	// Stopping the lane waits for the pass it is in, so its result is settled.
	cancel()
	close(store.gate)
	await("the delta lane to stop", done)
	if cr.offTickStoreWorkInFlight() {
		t.Fatal("the finished delta pass still counts as store work")
	}
	completed, err := ep.List(events.Filter{Type: events.ExecutionStepCompleted, Subject: step.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(completed) != 1 {
		t.Fatalf("completed events after the delta pass = %#v, want the one repaired fact", completed)
	}
}

// TestCompletionsDeltaPassKeepsNamedRootsWhileQuiescent pins that a suspended
// city's delta pass reads no store and forgets no root.
func TestCompletionsDeltaPassKeepsNamedRootsWhileQuiescent(t *testing.T) {
	cs := &controllerState{
		cfg:           &config.City{Workspace: config.Workspace{Name: "test-city"}},
		cityBeadStore: beads.NewMemStore(),
		eventProv:     events.NewFake(),
	}
	cr := &CityRuntime{cityName: "test-city", cityPath: t.TempDir(), cfg: cs.cfg, cs: cs, logPrefix: "gc", stderr: &bytes.Buffer{}}
	lane := cr.completionsLaneOf()
	lane.observe(events.Event{Type: events.ExecutionStepCompleted, RunID: "gcg-run"})

	cr.beadsQuiescent.Store(true)
	cr.runCompletionsDeltaPass(context.Background(), lane)
	if got := lane.deltaFields(time.Now()); got["named_roots"] != 1 || got["delta_ran"] != false {
		t.Fatalf("trace fields after a pass on a suspended city = %v, want the root kept and no pass", got)
	}

	cr.beadsQuiescent.Store(false)
	cr.runCompletionsDeltaPass(context.Background(), lane)
	got := lane.deltaFields(time.Now())
	if got["named_roots"] != 0 || got["delta_ran"] != true || got["delta_last_roots"] != 1 || got["delta_last_emitted"] != 0 {
		t.Fatalf("trace fields after resume = %v, want one pass over the one root", got)
	}
}

// seedStrandedRun writes a workflow root with one closed step whose completion
// fact the journal does not have, and returns both ids.
func seedStrandedRun(t *testing.T, store beads.Store) (rootID, stepID string) {
	t.Helper()
	root, err := store.Create(beads.Bead{Metadata: map[string]string{
		beadmeta.KindMetadataKey:            beadmeta.KindWorkflow,
		beadmeta.FormulaContractMetadataKey: beadmeta.FormulaContractGraphV2,
	}})
	if err != nil {
		t.Fatal(err)
	}
	step, err := store.Create(beads.Bead{Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey: root.ID,
		beadmeta.StepIDMetadataKey:     "build",
		beadmeta.SessionIDMetadataKey:  "gcs-session",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(step.ID); err != nil {
		t.Fatal(err)
	}
	return root.ID, step.ID
}

// completedSubjects lists the steps the journal has a completion fact for.
func completedSubjects(t *testing.T, ep events.Provider) string {
	t.Helper()
	completed, err := ep.List(events.Filter{Type: events.ExecutionStepCompleted})
	if err != nil {
		t.Fatal(err)
	}
	subjects := make([]string, 0, len(completed))
	for _, evt := range completed {
		subjects = append(subjects, evt.Subject)
	}
	return strings.Join(subjects, ",")
}

// failingStepStore answers reads until the named root's steps are read, then
// fails every read, as a store closed by a config reload during a pass does.
type failingStepStore struct {
	beads.Store
	failFrom string
	closed   bool
}

func (s *failingStepStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if s.closed {
		return nil, errors.New("store is closed")
	}
	return s.Store.List(query)
}

func (s *failingStepStore) ListByMetadata(filter map[string]string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	if filter[beadmeta.RootBeadIDMetadataKey] == s.failFrom {
		s.closed = true
	}
	if s.closed {
		return nil, errors.New("store is closed")
	}
	return s.Store.ListByMetadata(filter, limit, opts...)
}

// TestCompletionsDeltaPassKeepsRootsItCouldNotRead pins that a store failing in
// the middle of a pass loses no root: those it did not check are named again,
// the trace and the log say so, and the next pass repairs them.
func TestCompletionsDeltaPassKeepsRootsItCouldNotRead(t *testing.T) {
	backing := beads.NewMemStore()
	rootA, stepA := seedStrandedRun(t, backing)
	rootB, stepB := seedStrandedRun(t, backing)
	rootC, stepC := seedStrandedRun(t, backing)
	ep := events.NewFake()
	cs := &controllerState{
		cfg:           &config.City{Workspace: config.Workspace{Name: "test-city"}},
		cityBeadStore: &failingStepStore{Store: backing, failFrom: rootB},
		eventProv:     ep,
	}
	var stderr bytes.Buffer
	cr := &CityRuntime{cityName: "test-city", cityPath: t.TempDir(), cfg: cs.cfg, cs: cs, logPrefix: "gc", stderr: &stderr}
	lane := cr.completionsLaneOf()
	lane.namePending(rootA, rootB, rootC)

	// The first pass loses the store at the second root; the next cannot list
	// the roots at all.
	for i, want := range []struct{ roots, unread, emitted int }{{3, 2, 1}, {2, 2, 0}} {
		stderr.Reset()
		cr.runCompletionsDeltaPass(context.Background(), lane)
		got := lane.deltaFields(time.Now())
		if got["named_roots"] != want.unread || got["delta_last_roots"] != want.roots || got["delta_last_unread"] != want.unread || got["delta_last_emitted"] != want.emitted {
			t.Fatalf("trace fields after failing pass %d = %v, want %+v with the unread roots waiting", i+1, got, want)
		}
		if log := stderr.String(); !strings.Contains(log, "completions delta: 2 of ") || !strings.Contains(log, "store is closed") {
			t.Fatalf("log of failing pass %d = %q, want the unread roots and the reason", i+1, log)
		}
	}

	// The reload has put a working store in place.
	cs.cityBeadStore = backing
	cr.runCompletionsDeltaPass(context.Background(), lane)
	if got := lane.deltaFields(time.Now()); got["named_roots"] != 0 || got["delta_last_unread"] != 0 {
		t.Fatalf("trace fields after the store came back = %v, want nothing waiting", got)
	}
	if got := completedSubjects(t, ep); got != strings.Join([]string{stepA, stepB, stepC}, ",") {
		t.Fatalf("completed steps = %s, want each of the three once", got)
	}
}

// heldRunStore holds the step read of one root until the gate opens and passes
// every other read through.
type heldRunStore struct {
	gatedStepStore
	root string
}

func (s heldRunStore) ListByMetadata(filter map[string]string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	if filter[beadmeta.RootBeadIDMetadataKey] == s.root {
		return s.gatedStepStore.ListByMetadata(filter, limit, opts...)
	}
	return s.Store.ListByMetadata(filter, limit, opts...)
}

// TestCityRuntimeRunWaitsForTheCompletionsDeltaPass pins that a canceled run()
// does not return, and so does not shut down, while a delta pass reads the
// store, and that the pass ends after the root it is on.
func TestCityRuntimeRunWaitsForTheCompletionsDeltaPass(t *testing.T) {
	cityPath := t.TempDir()
	tomlPath := filepath.Join(cityPath, "city.toml")
	writeCityRuntimeConfig(t, tomlPath, "fake")
	cfg, err := config.Load(osFS{}, tomlPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	backing := beads.NewMemStore()
	rootA, stepA := seedStrandedRun(t, backing)
	rootB, _ := seedStrandedRun(t, backing)
	store := heldRunStore{gatedStepStore: gatedStepStore{Store: backing, reading: make(chan struct{}), gate: make(chan struct{})}, root: rootA}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sp := runtime.NewFake()
	reading := make(chan struct{})
	var cr *CityRuntime
	cr, err = newCityRuntime(CityRuntimeParams{
		CityPath: cityPath,
		CityName: "test-city",
		TomlPath: tomlPath,
		Cfg:      cfg,
		SP:       sp,
		BuildFn: func(*config.City, runtime.Provider, beads.Store) DesiredStateResult {
			// The startup reconcile: the lanes run by now.
			if ctx.Err() == nil {
				lane := cr.completionsLaneOf()
				lane.namePending(rootA, rootB)
				lane.wakeDelta()
				<-store.reading
				cancel()
				close(reading)
			}
			return DesiredStateResult{State: map[string]TemplateParams{}}
		},
		Dops:   newDrainOps(sp),
		Rec:    events.Discard,
		Stdout: io.Discard,
		Stderr: io.Discard,
	})
	if err != nil {
		t.Fatalf("building the city runtime: %v", err)
	}
	ep := events.NewFake()
	cs := newControllerState(context.Background(), cfg, sp, ep, "test-city", cityPath)
	cs.cityBeadStore = store
	cr.setControllerState(cs)

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		cr.run(ctx)
	}()
	awaitClose(t, reading, "the delta pass reading the first root")
	select {
	case <-runDone:
		t.Fatal("run() returned while a delta pass was still reading the store")
	case <-time.After(300 * time.Millisecond):
	}
	close(store.gate)
	awaitClose(t, runDone, "run() returning once the pass ended")
	if got := completedSubjects(t, ep); got != stepA {
		t.Fatalf("completed steps = %q, want only the root the canceled pass was on", got)
	}
	if got := cr.completionsLaneOf().deltaFields(time.Now()); got["named_roots"] != 1 || got["delta_last_unread"] != 1 {
		t.Fatalf("trace fields after the canceled pass = %v, want the second root still named", got)
	}
}

// TestCompletionSweepWindowsSurviveRestart: what one controller saved, the next
// one loads; with nothing saved, or a file it cannot read, it starts with none.
func TestCompletionSweepWindowsSurviveRestart(t *testing.T) {
	city := t.TempDir()
	cr := &CityRuntime{cityPath: city, stderr: io.Discard}
	if got := cr.loadCompletionSweepWindows(); len(got) != 0 {
		t.Fatalf("windows before any save = %v, want none", got)
	}
	want := time.Date(2026, 12, 25, 1, 2, 3, 4, time.UTC)
	cr.saveCompletionSweepWindows(map[string]time.Time{"rig:a": want})
	next := &CityRuntime{cityPath: city, stderr: io.Discard}
	if got := next.loadCompletionSweepWindows()["rig:a"]; !got.Equal(want) {
		t.Fatalf("loaded window = %s, want %s", got, want)
	}
	if err := os.WriteFile(next.completionSweepWindowsPath(), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := next.loadCompletionSweepWindows(); len(got) != 0 {
		t.Fatalf("windows from a broken file = %v, want none", got)
	}
}
