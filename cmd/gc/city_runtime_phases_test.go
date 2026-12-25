package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/reconcilekey"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/usage"
)

// opRecordingStore records every store call a tick makes, in order, as a
// stable one-line summary: the method, the bead it names and the shape of the
// write (field and metadata key names, never values, which carry wall times).
// onRecord, when set, sees each call as it is recorded.
type opRecordingStore struct {
	beads.Store
	mu       sync.Mutex
	ops      []string
	onRecord func(op string)
}

func (s *opRecordingStore) record(format string, args ...any) {
	op := fmt.Sprintf(format, args...)
	s.mu.Lock()
	s.ops = append(s.ops, op)
	onRecord := s.onRecord
	s.mu.Unlock()
	if onRecord != nil {
		onRecord(op)
	}
}

func (s *opRecordingStore) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ops...)
}

func opStoreKeys(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// setFields names the non-zero fields of a struct value.
func setFields(v any) string {
	rv := reflect.ValueOf(v)
	var names []string
	for i := 0; i < rv.NumField(); i++ {
		if !rv.Field(i).IsZero() {
			names = append(names, rv.Type().Field(i).Name)
		}
	}
	return strings.Join(names, ",")
}

func (s *opRecordingStore) Create(b beads.Bead) (beads.Bead, error) {
	s.record("Create type=%s labels=%s metadata=%s", b.Type, strings.Join(b.Labels, ","), opStoreKeys(b.Metadata))
	return s.Store.Create(b)
}

func (s *opRecordingStore) Get(id string) (beads.Bead, error) {
	s.record("Get %s", id)
	return s.Store.Get(id)
}

func (s *opRecordingStore) Update(id string, opts beads.UpdateOpts) error {
	s.record("Update %s fields=%s metadata=%s", id, setFields(opts), opStoreKeys(opts.Metadata))
	return s.Store.Update(id, opts)
}

func (s *opRecordingStore) Close(id string) error {
	s.record("Close %s", id)
	return s.Store.Close(id)
}

func (s *opRecordingStore) Reopen(id string) error {
	s.record("Reopen %s", id)
	return s.Store.Reopen(id)
}

func (s *opRecordingStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	s.record("CloseAll %s metadata=%s", strings.Join(ids, ","), opStoreKeys(metadata))
	return s.Store.CloseAll(ids, metadata)
}

func (s *opRecordingStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.record("List status=%s type=%s label=%s metadata=%s include_closed=%t live=%t", q.Status, q.Type, q.Label, opStoreKeys(q.Metadata), q.IncludeClosed, q.Live)
	return s.Store.List(q)
}

func (s *opRecordingStore) ListOpen(status ...string) ([]beads.Bead, error) {
	s.record("ListOpen %s", strings.Join(status, ","))
	return s.Store.ListOpen(status...)
}

func (s *opRecordingStore) Ready(q ...beads.ReadyQuery) ([]beads.Bead, error) {
	s.record("Ready")
	return s.Store.Ready(q...)
}

func (s *opRecordingStore) Children(parentID string, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	s.record("Children %s", parentID)
	return s.Store.Children(parentID, opts...)
}

func (s *opRecordingStore) ListByLabel(label string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	s.record("ListByLabel %s", label)
	return s.Store.ListByLabel(label, limit, opts...)
}

func (s *opRecordingStore) ListByAssignee(assignee, status string, limit int) ([]beads.Bead, error) {
	s.record("ListByAssignee %s %s", assignee, status)
	return s.Store.ListByAssignee(assignee, status, limit)
}

func (s *opRecordingStore) ListByMetadata(filters map[string]string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	s.record("ListByMetadata %s", opStoreKeys(filters))
	return s.Store.ListByMetadata(filters, limit, opts...)
}

func (s *opRecordingStore) SetMetadata(id, key, value string) error {
	s.record("SetMetadata %s %s", id, key)
	return s.Store.SetMetadata(id, key, value)
}

func (s *opRecordingStore) SetMetadataBatch(id string, kvs map[string]string) error {
	s.record("SetMetadataBatch %s %s", id, opStoreKeys(kvs))
	return s.Store.SetMetadataBatch(id, kvs)
}

func (s *opRecordingStore) SetLocalString(id, key, value string) error {
	s.record("SetLocalString %s %s", id, key)
	return s.Store.SetLocalString(id, key, value)
}

func (s *opRecordingStore) GetLocalString(id, key string) (string, error) {
	s.record("GetLocalString %s %s", id, key)
	return s.Store.GetLocalString(id, key)
}

func (s *opRecordingStore) Tx(commitMsg string, fn func(tx beads.Tx) error) error {
	s.record("Tx %s", commitMsg)
	return s.Store.Tx(commitMsg, fn)
}

func (s *opRecordingStore) Delete(id string) error {
	s.record("Delete %s", id)
	return s.Store.Delete(id)
}

func (s *opRecordingStore) DepAdd(issueID, dependsOnID, depType string) error {
	s.record("DepAdd %s %s %s", issueID, dependsOnID, depType)
	return s.Store.DepAdd(issueID, dependsOnID, depType)
}

func (s *opRecordingStore) DepRemove(issueID, dependsOnID string) error {
	s.record("DepRemove %s %s", issueID, dependsOnID)
	return s.Store.DepRemove(issueID, dependsOnID)
}

func (s *opRecordingStore) DepList(id, direction string) ([]beads.Dep, error) {
	s.record("DepList %s %s", id, direction)
	return s.Store.DepList(id, direction)
}

// closeTrace closes the runtime's tracer and returns what it wrote.
func closeTrace(t *testing.T, cr *CityRuntime) []SessionReconcilerTraceRecord {
	t.Helper()
	if err := cr.trace.Close(); err != nil {
		t.Fatalf("closing the tracer: %v", err)
	}
	records, err := ReadTraceRecords(traceCityRuntimeDir(cr.cityPath), TraceFilter{})
	if err != nil {
		t.Fatalf("ReadTraceRecords: %v", err)
	}
	return records
}

// operationRecords returns the controller operation records, in order, as
// "site operation_name".
func operationRecords(records []SessionReconcilerTraceRecord) []string {
	var ops []string
	for _, r := range records {
		name := fmt.Sprint(r.Fields["operation_name"])
		if r.RecordType != TraceRecordOperation || r.SiteCode == TraceSiteRuntimeInventoryPass || phaseInternalRecord(name) {
			continue
		}
		ops = append(ops, fmt.Sprintf("%s %s", r.SiteCode, name))
	}
	return ops
}

// tickOperationRecords closes the runtime's tracer and returns its
// operation records.
func tickOperationRecords(t *testing.T, cr *CityRuntime) []string {
	t.Helper()
	return operationRecords(closeTrace(t, cr))
}

// passCompletion is how the last pass traced with this phase payload
// ("tick" or "startup") ended.
func passCompletion(records []SessionReconcilerTraceRecord, phase string) TraceCompletionStatus {
	var completion TraceCompletionStatus
	for _, r := range records {
		if r.RecordType == TraceRecordCycleResult && r.Fields["phase"] == phase {
			completion = r.CompletionStatus
		}
	}
	return completion
}

// phaseInternalRecord reports a record the session reconciler writes from
// inside its own body. The goldens pin the phases and beadReconcileTick's
// steps (bead_reconcile.*, where its moved maintenance helpers record), not
// the internals of demand, sync and the session reconcile.
func phaseInternalRecord(name string) bool {
	for _, prefix := range []string{"session_reconcile.", "demand_snapshot.", "sync_beads_and_update_index."} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// storeWrites keeps the recorded calls that write.
func storeWrites(ops []string) []string {
	var writes []string
	for _, op := range ops {
		method, _, _ := strings.Cut(op, " ")
		switch method {
		case "Create", "Update", "Close", "Reopen", "CloseAll", "SetMetadata", "SetMetadataBatch", "SetLocalString", "Tx", "Delete", "DepAdd", "DepRemove":
			writes = append(writes, op)
		}
	}
	return writes
}

func assertLinesEqual(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s changed.\ngot:\n\t%s\nwant:\n\t%s", what, strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
	}
}

// phaseFixtureConfig is a soft-reload city whose reloaded config turns on
// every config-gated tick phase: wisp GC, the closed-bead worktree reaper
// (dry run, so it removes nothing) and chat auto-suspend.
func writePhaseFixtureConfig(t *testing.T, tomlPath string, gated bool) {
	t.Helper()
	writeCityRuntimeSoftReloadConfig(t, tomlPath, "")
	if !gated {
		return
	}
	f, err := os.OpenFile(tomlPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open config: %v", err)
	}
	defer f.Close() //nolint:errcheck // test fixture
	if _, err := f.WriteString("\n[daemon]\nwisp_gc_interval = \"1m\"\nwisp_ttl = \"1h\"\nauto_reap_closed_bead_worktrees_dry_run = true\n\n[chat_sessions]\nidle_timeout = \"1h\"\n"); err != nil {
		t.Fatalf("append config: %v", err)
	}
}

// newPhaseFixtureRuntime builds a city runtime with a traced, recorded
// session store and one running session. withReload stages a manual soft
// reload of a config that enables every config-gated phase, and withLane
// publishes one inventory pass first.
func newPhaseFixtureRuntime(t *testing.T, withReload, withLane bool) (*CityRuntime, *opRecordingStore) {
	t.Helper()
	// Host IO pressure must not skip the fixture's ticks.
	t.Setenv(fsPressureThresholdEnv, "100")
	cityPath := t.TempDir()
	tomlPath := filepath.Join(cityPath, "city.toml")
	writePhaseFixtureConfig(t, tomlPath, false)
	cfg, configRev := loadCityRuntimeControllerConfig(t, cityPath)
	if withReload {
		writePhaseFixtureConfig(t, tomlPath, true)
	}

	store := &opRecordingStore{Store: beads.NewMemStore()}
	if _, err := store.Store.Create(beads.Bead{
		Title:  "worker",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{
			"session_name":        "worker",
			"template":            "worker",
			"started_config_hash": runtime.CoreFingerprint(runtime.Config{Command: "old-cmd"}),
			"generation":          "1",
			"state":               "active",
		},
	}); err != nil {
		t.Fatalf("Create(session): %v", err)
	}
	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), "worker", runtime.Config{Command: "old-cmd"}); err != nil {
		t.Fatalf("Start(worker): %v", err)
	}
	dirty := &atomic.Bool{}
	dirty.Store(withReload)
	cr := newTestCityRuntime(t, CityRuntimeParams{
		CityPath:    cityPath,
		CityName:    "test-city",
		TomlPath:    tomlPath,
		ConfigRev:   configRev,
		ConfigDirty: dirty,
		Cfg:         cfg,
		SP:          sp,
		BuildFn: func(*config.City, runtime.Provider, beads.Store) DesiredStateResult {
			return DesiredStateResult{State: map[string]TemplateParams{
				"worker": {Command: "new-cmd", SessionName: "worker", TemplateName: "worker"},
			}}
		},
		Dops:   newDrainOps(sp),
		Rec:    events.Discard,
		Stdout: io.Discard,
		Stderr: io.Discard,
	})
	// Stop the session before the runtime's shutdown would wait out its
	// graceful stop budget on it.
	t.Cleanup(func() { _ = sp.Stop("worker") })
	cr.od = nil
	cs := newControllerState(context.Background(), cfg, sp, events.NewFake(), "test-city", cityPath)
	cs.cityBeadStore = store
	cr.setControllerState(cs)
	cr.sessionDrains = newDrainTracker()
	cr.trace = newSessionReconcilerTraceManager(cityPath, "test-city", io.Discard)
	if withReload {
		cr.activeReload = &reloadRequest{soft: true, doneCh: make(chan reloadControlReply, 1)}
	}
	if withLane {
		if cr.initRuntimeInventoryLane() == nil {
			t.Fatal("no inventory lane")
		}
		runTestInventoryPass(cr)
	}
	return cr, store
}

func runFixtureTick(cr *CityRuntime, trigger string) {
	runFixtureTickCtx(context.Background(), cr, trigger)
}

func runFixtureTickCtx(ctx context.Context, cr *CityRuntime, trigger string) {
	lastProviderName := "fake"
	var prevPoolRunning map[string]bool
	cr.tick(ctx, cr.configDirty, &lastProviderName, cr.cityPath, &prevPoolRunning, trigger)
}

// Kills: the phase-driven tick drifting from the tick it replaced. The traced
// operation records (beadReconcileTick's steps included) and the full store
// call log of two fixture ticks (a manual soft reload that reaches every
// config-gated phase with the inventory lane up, and a plain patrol with no
// lane) are pinned exactly as main's tick produced them before the split: any
// phase reordered, dropped, duplicated or changed in what it reads or writes
// fails here, and so does a moved beadReconcileTick helper
// (runDetachedHandoffOrphansDelta, runNudgeDispatchTick) no longer called, or
// a read-only phase body (the extmsg reapers) gutted under its record.
func TestCityRuntimeTickPhasesMatchLegacyTickRecordsAndStoreOps(t *testing.T) {
	for _, tc := range []struct {
		name       string
		withReload bool
		withLane   bool
		trigger    string
		wantOps    []string
		wantStore  []string
	}{
		{
			name:       "soft-reload",
			withReload: true,
			withLane:   true,
			trigger:    "reload",
			wantOps: []string{
				"controller.tick.phase managed_dolt_preflight",
				"controller.tick.phase wake_orders_lane",
				"controller.tick.phase runtime_inventory_lane",
				"controller.tick.phase recover_unrouted_work_routes",
				"session_snapshot.load load_session_snapshot.initial",
				"controller.tick.phase cleanup_dead_runtime_session_corpses",
				"controller.tick.phase reap_runtimes_bound_to_closed_beads",
				"controller.tick.phase sweep_process_table_orphans",
				"controller.tick.phase reap_stale_session_beads",
				"controller.tick.phase reap_closed_bead_worktrees",
				"controller.tick.phase finalize_drain_ack_stop_pending",
				"controller.tick.phase honor_drain_acks",
				"demand_snapshot.load load_demand_snapshot",
				"session_snapshot.load load_session_snapshot.after_demand",
				"desired_state.build refresh_desired_state.before_sync",
				"session_sync.update_index sync_beads_and_update_index",
				"session_snapshot.load load_session_snapshot.after_sync",
				"controller.tick.phase reap_stale_extmsg_bindings",
				"controller.tick.phase reap_stale_extmsg_participants",
				"desired_state.build refresh_desired_state.after_sync",
				"config.reload apply_soft_reload_acceptance",
				"session_snapshot.load load_session_snapshot.after_soft_reload",
				"controller.tick.phase bead_reconcile.release_orphaned_pool_assignments",
				"controller.tick.phase bead_reconcile.sweep_detached_handoff_orphans",
				"controller.tick.phase bead_reconcile.sweep_undesired_pool_sessions",
				"controller.tick.phase bead_reconcile.prepare_wait_wake_state",
				"controller.tick.phase bead_reconcile.record_trace_input_summary",
				"controller.tick.phase bead_reconcile.filter_assigned_work_for_wake",
				"controller.tick.phase bead_reconcile.reconcile_sessions",
				"controller.tick.phase bead_reconcile.record_trace_session_results",
				"controller.tick.phase bead_reconcile.dispatch_wait_nudges",
				"controller.tick.phase bead_reconcile.nudge_dispatch_tick",
				"controller.tick.phase bead_reconcile.nudge_stalled_pool_claims",
				"controller.tick.phase bead_reconcile_tick",
				"controller.tick.phase honor_drain_acks",
				"controller.tick.phase reconcile_execution_completions",
				"controller.tick.phase wisp_gc",
				"controller.tick.phase workspace_service_tick",
				"controller.tick.phase auto_suspend_chat_sessions",
				"controller.tick.phase process_convergence_requests",
				"controller.tick.phase convergence_tick",
			},
			wantStore: []string{
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
				"List status= type=session label= metadata= include_closed=false live=false",
				"List status= type= label=gc:session metadata= include_closed=false live=false",
				"SetMetadataBatch gc-1 agent_name,command,continuation_epoch,pool_managed,session_origin,synced_at",
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
				"List status= type= label=gc:extmsg-binding metadata= include_closed=false live=false",
				"List status= type= label=gc:extmsg-group-participant metadata= include_closed=false live=false",
				"SetMetadataBatch gc-1 core_hash_breakdown,started_config_hash,started_launch_hash,started_provision_hash",
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
				"List status= type= label=gc:session metadata=usage_close_pending include_closed=true live=false",
				"List status=open type= label=session:gc-1 metadata= include_closed=false live=false",
				"List status= type= label=gc:wait metadata= include_closed=false live=false",
				"Get gc-1",
				"SetMetadataBatch gc-1 state",
				"SetMetadataBatch gc-1 effective_sleep_after_idle,requested_sleep_after_idle,sleep_capability,sleep_policy_source",
				"Get gc-1",
				"Get gc-1",
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
				"List status=open type= label=session:gc-1 metadata= include_closed=false live=false",
				"List status= type=session label= metadata= include_closed=false live=false",
				"List status= type= label=gc:session metadata= include_closed=false live=false",
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
				"List status= type=spec label= metadata= include_closed=true live=true",
				"List status= type= label= metadata=gc.kind include_closed=true live=true",
				"List status=closed type=molecule label= metadata= include_closed=false live=false",
				"List status=closed type= label= metadata=gc.kind include_closed=false live=false",
				"List status=closed type= label= metadata=gc.formula_contract include_closed=false live=false",
				"List status=closed type= label= metadata=gc.kind include_closed=false live=false",
				"List status=open type=molecule label= metadata= include_closed=false live=false",
				"List status=open type= label= metadata=gc.kind include_closed=false live=false",
				"List status=open type= label= metadata=gc.formula_contract include_closed=false live=false",
				"List status=open type= label= metadata=gc.kind include_closed=false live=false",
				"List status=in_progress type=molecule label= metadata= include_closed=false live=false",
				"List status=in_progress type= label= metadata=gc.kind include_closed=false live=false",
				"List status=in_progress type= label= metadata=gc.formula_contract include_closed=false live=false",
				"List status=in_progress type= label= metadata=gc.kind include_closed=false live=false",
				"List status=closed type=molecule label= metadata= include_closed=false live=false",
				"List status=closed type= label= metadata=gc.kind include_closed=false live=false",
				"List status=closed type= label= metadata=gc.formula_contract include_closed=false live=false",
				"List status=closed type= label= metadata=gc.kind include_closed=false live=false",
				"List status=closed type= label= metadata= include_closed=false live=false",
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
			},
		},
		{
			name:    "patrol",
			trigger: "patrol",
			wantOps: []string{
				"controller.tick.phase managed_dolt_preflight",
				"controller.tick.phase wake_orders_lane",
				"controller.tick.phase recover_unrouted_work_routes",
				"session_snapshot.load load_session_snapshot.initial",
				"controller.tick.phase cleanup_dead_runtime_session_corpses",
				"controller.tick.phase reap_runtimes_bound_to_closed_beads",
				"controller.tick.phase sweep_process_table_orphans",
				"controller.tick.phase reap_stale_session_beads",
				"controller.tick.phase finalize_drain_ack_stop_pending",
				"controller.tick.phase honor_drain_acks",
				"demand_snapshot.load load_demand_snapshot",
				"session_snapshot.load load_session_snapshot.after_demand",
				"desired_state.build refresh_desired_state.before_sync",
				"session_sync.update_index sync_beads_and_update_index",
				"session_snapshot.load load_session_snapshot.after_sync",
				"controller.tick.phase reap_stale_extmsg_bindings",
				"controller.tick.phase reap_stale_extmsg_participants",
				"desired_state.build refresh_desired_state.after_sync",
				"controller.tick.phase bead_reconcile.release_orphaned_pool_assignments",
				"controller.tick.phase bead_reconcile.sweep_detached_handoff_orphans",
				"controller.tick.phase bead_reconcile.sweep_undesired_pool_sessions",
				"controller.tick.phase bead_reconcile.prepare_wait_wake_state",
				"controller.tick.phase bead_reconcile.record_trace_input_summary",
				"controller.tick.phase bead_reconcile.filter_assigned_work_for_wake",
				"controller.tick.phase bead_reconcile.reconcile_sessions",
				"controller.tick.phase bead_reconcile.record_trace_session_results",
				"controller.tick.phase bead_reconcile.dispatch_wait_nudges",
				"controller.tick.phase bead_reconcile.nudge_dispatch_tick",
				"controller.tick.phase bead_reconcile.nudge_stalled_pool_claims",
				"controller.tick.phase bead_reconcile_tick",
				"controller.tick.phase honor_drain_acks",
				"controller.tick.phase reconcile_execution_completions",
				"controller.tick.phase workspace_service_tick",
				"controller.tick.phase process_convergence_requests",
				"controller.tick.phase convergence_tick",
			},
			wantStore: []string{
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
				"Ready",
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
				"List status= type=session label= metadata= include_closed=false live=false",
				"List status= type= label=gc:session metadata= include_closed=false live=false",
				"SetMetadataBatch gc-1 agent_name,command,continuation_epoch,pool_managed,session_origin,synced_at",
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
				"List status= type= label=gc:extmsg-binding metadata= include_closed=false live=false",
				"List status= type= label=gc:extmsg-group-participant metadata= include_closed=false live=false",
				"List status= type= label=gc:session metadata=usage_close_pending include_closed=true live=false",
				"List status=open type= label=session:gc-1 metadata= include_closed=false live=false",
				"List status= type= label=gc:wait metadata= include_closed=false live=false",
				"Get gc-1",
				"SetMetadataBatch gc-1 state",
				"SetMetadataBatch gc-1 effective_sleep_after_idle,requested_sleep_after_idle,sleep_capability,sleep_policy_source",
				"Get gc-1",
				"Get gc-1",
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
				"List status=open type= label=session:gc-1 metadata= include_closed=false live=false",
				"List status= type=session label= metadata= include_closed=false live=false",
				"List status= type= label=gc:session metadata= include_closed=false live=false",
				"List status=open type=session label= metadata= include_closed=false live=false",
				"List status=open type= label=gc:session metadata= include_closed=false live=false",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr, store := newPhaseFixtureRuntime(t, tc.withReload, tc.withLane)
			runFixtureTick(cr, tc.trigger)
			gotStore := store.recorded()
			gotOps := tickOperationRecords(t, cr)
			assertLinesEqual(t, "tick operation records", gotOps, tc.wantOps)
			assertLinesEqual(t, "tick store calls", gotStore, tc.wantStore)
		})
	}
}

func tickPhaseNames(phases []tickPhase) []string {
	names := make([]string, 0, len(phases))
	for _, phase := range phases {
		names = append(names, phase.name)
	}
	return names
}

// Kills: a tick phase reordered, skipped or duplicated. The list is the
// tick as main ran it before the split; the session column is what the v2
// reconciler takes over.
func TestCityRuntimeTickLegacyPhaseSequenceUnchanged(t *testing.T) {
	want := []string{
		"reconcile_pool_deaths",
		"config_reload",
		"fs_pressure_gate",
		"managed_dolt_preflight",
		"wake_orders_lane",
		"runtime_inventory_lane",
		"recover_unrouted_work_routes",
		"load_session_snapshot",
		"cleanup_dead_runtime_session_corpses (session)",
		"reap_runtimes_bound_to_closed_beads",
		"sweep_process_table_orphans",
		"reap_stale_session_beads (session)",
		"reap_closed_bead_worktrees",
		"finalize_drain_ack_stop_pending (session)",
		"honor_drain_acks.before_demand (session)",
		"demand_desired_state_and_sync (session)",
		"reap_stale_extmsg_bindings",
		"reap_stale_extmsg_participants",
		"refresh_desired_state (session)",
		"apply_soft_reload_acceptance (session)",
		"bead_reconcile_tick (session)",
		"honor_drain_acks.after_reconcile (session)",
		"retire_suspended_rig_scopes",
		"reconcile_execution_completions",
		"wisp_gc",
		"workspace_service_tick",
		"auto_suspend_chat_sessions (session)",
		"process_convergence_requests",
		"convergence_tick",
	}
	assertLinesEqual(t, "tick phases", taggedPhaseNames(legacyTickPhases), want)
}

func taggedPhaseNames(phases []tickPhase) []string {
	names := tickPhaseNames(phases)
	for i, phase := range phases {
		if phase.session {
			names[i] += " (session)"
		}
	}
	return names
}

// Kills: a startup-step phase reordered, skipped or duplicated, or the
// startup step drifting from what main's ran: the phases and boot bead
// reconcile steps it traces, its full store call log, and its completion.
func TestCityRuntimeStartupLegacyPhaseSequenceUnchanged(t *testing.T) {
	want := []string{
		"managed_dolt_preflight",
		"load_session_snapshot",
		"cleanup_dead_runtime_session_corpses (session)",
		"reap_runtimes_bound_to_closed_beads",
		"sweep_process_table_orphans",
		"reap_stale_session_beads (session)",
		"build_desired_state_and_sync (session)",
		"bead_reconcile_tick (session)",
	}
	assertLinesEqual(t, "startup phases", taggedPhaseNames(legacyStartupPhases), want)

	cr, store := newPhaseFixtureRuntime(t, false, true)
	if !cr.startupReconcile(context.Background()) {
		t.Fatal("the startup step did not complete")
	}
	records := closeTrace(t, cr)
	assertLinesEqual(t, "startup operation records", operationRecords(records), []string{
		"controller.tick.phase cleanup_dead_runtime_session_corpses",
		"controller.tick.phase reap_runtimes_bound_to_closed_beads",
		"controller.tick.phase bead_reconcile.release_orphaned_pool_assignments",
		"controller.tick.phase bead_reconcile.sweep_detached_handoff_orphans",
		"pool_desired.compute bead_reconcile.compute_pool_desired",
		"controller.tick.phase bead_reconcile.sweep_undesired_pool_sessions.deferred_on_boot",
		"controller.tick.phase bead_reconcile.prepare_wait_wake_state",
		"controller.tick.phase bead_reconcile.record_trace_input_summary",
		"controller.tick.phase bead_reconcile.filter_assigned_work_for_wake",
		"controller.tick.phase bead_reconcile.reconcile_sessions",
		"controller.tick.phase bead_reconcile.record_trace_session_results",
		"controller.tick.phase bead_reconcile.dispatch_wait_nudges",
		"controller.tick.phase bead_reconcile.nudge_dispatch_tick",
		"controller.tick.phase bead_reconcile.nudge_stalled_pool_claims",
	})
	for _, r := range records {
		if r.Fields["operation_name"] != "bead_reconcile.nudge_stalled_pool_claims" {
			continue
		}
		for _, field := range []string{
			"sessions", "session_load_ms", "nudges_sent", "trigger_reads", "trigger_read_ms",
			"claims_seats", "claims_examined", "claims_nudges_sent", "claims_notices_proposed", "claims_ms",
			"continuations_seats", "continuations_examined", "continuations_nudges_sent", "continuations_notices_proposed", "continuations_ms",
			"execution_seats", "execution_examined", "execution_nudges_sent", "execution_notices_proposed", "execution_ms",
		} {
			if _, ok := r.Fields[field]; !ok {
				t.Errorf("nudge_stalled_pool_claims record has no %s: %v", field, r.Fields)
			}
		}
	}
	assertLinesEqual(t, "startup store calls", store.recorded(), []string{
		"List status=open type=session label= metadata= include_closed=false live=false",
		"List status=open type= label=gc:session metadata= include_closed=false live=false",
		"List status=open type=session label= metadata= include_closed=false live=false",
		"List status=open type= label=gc:session metadata= include_closed=false live=false",
		"List status=open type=session label= metadata= include_closed=false live=false",
		"List status=open type= label=gc:session metadata= include_closed=false live=false",
		"List status= type=session label= metadata= include_closed=false live=false",
		"List status= type= label=gc:session metadata= include_closed=false live=false",
		"SetMetadataBatch gc-1 agent_name,command,continuation_epoch,pool_managed,session_origin,synced_at",
		"List status=open type=session label= metadata= include_closed=false live=false",
		"List status=open type= label=gc:session metadata= include_closed=false live=false",
		"List status=open type= label=session:gc-1 metadata= include_closed=false live=false",
		"List status= type= label=gc:wait metadata= include_closed=false live=false",
		"Get gc-1",
		"SetMetadataBatch gc-1 state",
		"SetMetadataBatch gc-1 effective_sleep_after_idle,requested_sleep_after_idle,sleep_capability,sleep_policy_source",
		"Get gc-1",
		"Get gc-1",
		"List status=open type=session label= metadata= include_closed=false live=false",
		"List status=open type= label=gc:session metadata= include_closed=false live=false",
		"List status=open type= label=session:gc-1 metadata= include_closed=false live=false",
		"List status= type=session label= metadata= include_closed=false live=false",
		"List status= type= label=gc:session metadata= include_closed=false live=false",
	})
	if got := passCompletion(records, "startup"); got != TraceCompletionCompleted {
		t.Errorf("startup trace completion = %q, want %q", got, TraceCompletionCompleted)
	}
}

// Kills: the tick's closing p.completed = true dropped. A watch reload's tick
// that runs to its end must trace completed and leave the dirty flag it
// cleared cleared; without the flag the tick traces aborted and restores
// dirty, so every later tick reloads again.
func TestCityRuntimeTickWatchReloadCompletes(t *testing.T) {
	cr, _ := newPhaseFixtureRuntime(t, true, false)
	cr.activeReload = nil // dirty with no manual request: a watch reload
	runFixtureTick(cr, "patrol")
	if cr.configDirty.Load() {
		t.Error("configDirty is set after a completed watch-reload tick")
	}
	if got := passCompletion(closeTrace(t, cr), "tick"); got != TraceCompletionCompleted {
		t.Errorf("tick trace completion = %q, want %q", got, TraceCompletionCompleted)
	}
}

// Kills: a stopped pass counted as complete (runTickPhases reporting the end
// after a phase stopped it, or tick marking the pass completed anyway), and
// reap_closed_bead_worktrees's trailing ctx check dropped. The tick is
// canceled at its first store call, the initial session snapshot: the next
// phase with a ctx check (the worktree reaper's, run even when the reaper is
// off) stops it, nothing after it records, and the trace ends aborted.
func TestCityRuntimeTickCancelledMidPassAborts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		withReload bool
		trigger    string
		lastRecord string
	}{
		{name: "soft-reload", withReload: true, trigger: "reload", lastRecord: "controller.tick.phase reap_closed_bead_worktrees"},
		// The reaper is off on patrol and records nothing, but its check
		// still stops the tick.
		{name: "patrol", trigger: "patrol", lastRecord: "controller.tick.phase reap_stale_session_beads"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr, store := newPhaseFixtureRuntime(t, tc.withReload, tc.withReload)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			store.onRecord = func(string) { cancel() }
			runFixtureTickCtx(ctx, cr, tc.trigger)
			records := closeTrace(t, cr)
			ops := operationRecords(records)
			if len(ops) == 0 || ops[len(ops)-1] != tc.lastRecord {
				t.Errorf("a canceled tick recorded past the phase that stopped it, want last %q:\n\t%s", tc.lastRecord, strings.Join(ops, "\n\t"))
			}
			if got := passCompletion(records, "tick"); got != TraceCompletionAborted {
				t.Errorf("canceled tick trace completion = %q, want %q", got, TraceCompletionAborted)
			}
		})
	}
}

// Kills: the startup step reported complete when a phase stopped it (forced
// completion, or build_desired_state_and_sync's trailing ctx check dropped).
// Canceled while it builds desired state, it returns false, so run() retries
// it, never reaches the bead reconcile, and traces aborted.
func TestCityRuntimeStartupCancelledReturnsFalse(t *testing.T) {
	cr, _ := newPhaseFixtureRuntime(t, false, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	build := cr.buildFn
	cr.buildFn = func(cfg *config.City, sp runtime.Provider, store beads.Store) DesiredStateResult {
		cancel()
		return build(cfg, sp, store)
	}
	if cr.startupReconcile(ctx) {
		t.Fatal("a canceled startup step reported completion")
	}
	records := closeTrace(t, cr)
	for _, op := range operationRecords(records) {
		if strings.Contains(op, "bead_reconcile") {
			t.Errorf("a canceled startup step ran the bead reconcile: %s", op)
		}
	}
	if got := passCompletion(records, "startup"); got != TraceCompletionAborted {
		t.Errorf("canceled startup trace completion = %q, want %q", got, TraceCompletionAborted)
	}
}

// armMaintenanceLanes makes the fixture's maintenance sub-steps observable:
// a usage sink and an awake session, so the usage lane's live (non-boot)
// sweep reads the session bead, and the supervisor's historical transcript
// pass enabled.
func armMaintenanceLanes(t *testing.T, cr *CityRuntime, store *opRecordingStore) {
	t.Helper()
	cr.cs.usageSink = usage.NewLocalSink(filepath.Join(t.TempDir(), "usage.jsonl"))
	if err := store.Store.SetMetadata("gc-1", "awake_started_at", "2026-01-01T00:00:00Z"); err != nil {
		t.Fatalf("SetMetadata(awake_started_at): %v", err)
	}
	cr.transcriptMetaEnabled = true
	t.Cleanup(func() {
		cr.transcriptMetaMu.Lock()
		done := cr.transcriptMetaDone
		cr.transcriptMetaMu.Unlock()
		if done != nil {
			<-done
		}
	})
}

func transcriptMetaStarted(cr *CityRuntime) bool {
	cr.transcriptMetaMu.Lock()
	defer cr.transcriptMetaMu.Unlock()
	return cr.transcriptMetaStarted
}

// Kills: a session phase (chat auto-suspend, corpse cleanup, demand and
// sync, bead reconcile, ...) left in what v2 leaves the tick, a maintenance
// phase dropped from it, or a beadReconcileTick maintenance sub-step gutted:
// the detached-orphan delta or the nudge fallback (their records), the
// historical transcript pass (not started), or the usage facts flipped to
// boot mode (no live-lane read of the awake session). Running that list
// writes nothing to the session row and traces no session phase.
func TestCityRuntimeTickV2RunsMaintenancePhasesOnly(t *testing.T) {
	assertLinesEqual(t, "v2 tick phases", taggedPhaseNames(maintenancePhases(legacyTickPhases)), []string{
		"reconcile_pool_deaths",
		"config_reload",
		"fs_pressure_gate",
		"managed_dolt_preflight",
		"wake_orders_lane",
		"runtime_inventory_lane",
		"recover_unrouted_work_routes",
		"load_session_snapshot",
		"reap_runtimes_bound_to_closed_beads",
		"sweep_process_table_orphans",
		"reap_closed_bead_worktrees",
		"reap_stale_extmsg_bindings",
		"reap_stale_extmsg_participants",
		"emit_due_compute_facts",
		"start_historical_transcript_meta_reconcile",
		"sweep_detached_handoff_orphans",
		"nudge_dispatch_tick",
		"retire_suspended_rig_scopes",
		"reconcile_execution_completions",
		"wisp_gc",
		"workspace_service_tick",
		"process_convergence_requests",
		"convergence_tick",
	})

	cr, store := newPhaseFixtureRuntime(t, false, true)
	armMaintenanceLanes(t, cr, store)
	p := &tickPass{ctx: context.Background(), dirty: cr.configDirty, trigger: "patrol", prevPoolRunning: new(map[string]bool)}
	p.trace = cr.beginTraceCycle("patrol", "controller_tick", nil)
	if !cr.runTickPhases(p, maintenancePhases(legacyTickPhases)) {
		t.Fatal("the v2 tick phases stopped early")
	}
	p.trace.end(TraceCompletionCompleted, traceRecordPayload{"phase": "tick"})
	assertLinesEqual(t, "v2 tick operation records", tickOperationRecords(t, cr), []string{
		"controller.tick.phase managed_dolt_preflight",
		"controller.tick.phase wake_orders_lane",
		"controller.tick.phase runtime_inventory_lane",
		"controller.tick.phase recover_unrouted_work_routes",
		"session_snapshot.load load_session_snapshot.initial",
		"controller.tick.phase reap_runtimes_bound_to_closed_beads",
		"controller.tick.phase sweep_process_table_orphans",
		"controller.tick.phase reap_stale_extmsg_bindings",
		"controller.tick.phase reap_stale_extmsg_participants",
		"controller.tick.phase bead_reconcile.sweep_detached_handoff_orphans",
		"controller.tick.phase bead_reconcile.nudge_dispatch_tick",
		"controller.tick.phase reconcile_execution_completions",
		"controller.tick.phase workspace_service_tick",
		"controller.tick.phase process_convergence_requests",
		"controller.tick.phase convergence_tick",
	})
	assertLinesEqual(t, "v2 tick store calls", store.recorded(), []string{
		"List status=open type=session label= metadata= include_closed=false live=false",
		"List status=open type= label=gc:session metadata= include_closed=false live=false",
		"List status= type= label=gc:extmsg-binding metadata= include_closed=false live=false",
		"List status= type= label=gc:extmsg-group-participant metadata= include_closed=false live=false",
		"Get gc-1",
		"List status= type= label=gc:session metadata=usage_close_pending include_closed=true live=false",
	})
	if writes := storeWrites(store.recorded()); len(writes) != 0 {
		t.Errorf("the v2 tick phases wrote to the store: %v", writes)
	}
	if !transcriptMetaStarted(cr) {
		t.Error("the v2 tick phases did not start the historical transcript pass")
	}
}

// Kills: a session phase left in what v2 leaves the startup step, or its
// maintenance phases dropped or changed from the legacy boot reconcile's:
// boot-mode usage facts (no live-lane read), no historical transcript pass,
// then the detached-orphan delta and the nudge fallback.
func TestCityRuntimeStartupV2RunsMaintenancePhasesOnly(t *testing.T) {
	assertLinesEqual(t, "v2 startup phases", taggedPhaseNames(maintenancePhases(legacyStartupPhases)), []string{
		"managed_dolt_preflight",
		"load_session_snapshot",
		"reap_runtimes_bound_to_closed_beads",
		"sweep_process_table_orphans",
		"emit_due_compute_facts",
		"sweep_detached_handoff_orphans",
		"nudge_dispatch_tick",
	})

	cr, store := newPhaseFixtureRuntime(t, false, true)
	armMaintenanceLanes(t, cr, store)
	p := &tickPass{ctx: context.Background()}
	if !cr.runTickPhases(p, maintenancePhases(legacyStartupPhases)) {
		t.Fatal("the v2 startup phases stopped early")
	}
	p.trace.end(TraceCompletionCompleted, traceRecordPayload{"phase": "startup"})
	assertLinesEqual(t, "v2 startup operation records", tickOperationRecords(t, cr), []string{
		"controller.tick.phase reap_runtimes_bound_to_closed_beads",
		"controller.tick.phase bead_reconcile.sweep_detached_handoff_orphans",
		"controller.tick.phase bead_reconcile.nudge_dispatch_tick",
	})
	assertLinesEqual(t, "v2 startup store calls", store.recorded(), []string{
		"List status=open type=session label= metadata= include_closed=false live=false",
		"List status=open type= label=gc:session metadata= include_closed=false live=false",
	})
	if transcriptMetaStarted(cr) {
		t.Error("the v2 startup phases started the historical transcript pass")
	}
}

// Kills: the guard removed (a legacy session path runs under v2), or the
// guard active under legacy. Under v2 every way into the legacy session
// reconciler is refused and counted, and each site is reported once; under
// legacy the same calls run and count nothing.
func TestLegacySessionEntryGuardBlocksAndCountsUnderV2(t *testing.T) {
	enterEverySite := func(cr *CityRuntime) {
		p := &tickPass{ctx: context.Background(), dirty: cr.configDirty, trigger: "patrol", prevPoolRunning: new(map[string]bool)}
		cr.runTickPhases(p, legacyTickPhases)
		cr.beadReconcileTick(context.Background(), newSeatWork(cr.workLegs()), DesiredStateResult{}, nil, nil, false)
		cr.controlDispatcherTick(context.Background())
	}

	t.Run("v2", func(t *testing.T) {
		cr, store := newPhaseFixtureRuntime(t, false, true)
		cr.reconcilerDrift = reconcilerModeDrift{running: reconcilerV2}
		var stderr strings.Builder
		cr.stderr = &stderr
		enterEverySite(cr)
		enterEverySite(cr)
		// Ten session tick phases plus the two direct entries, twice.
		if got := cr.legacySessionEntries.Load(); got != 24 {
			t.Errorf("legacySessionEntries = %d, want 24", got)
		}
		if writes := storeWrites(store.recorded()); len(writes) != 0 {
			t.Errorf("a refused legacy session path wrote to the store: %v", writes)
		}
		for _, site := range []string{"cleanup_dead_runtime_session_corpses", "demand_desired_state_and_sync", "bead_reconcile_tick", "auto_suspend_chat_sessions", "control_dispatcher_tick"} {
			if n := strings.Count(stderr.String(), fmt.Sprintf("entry %q", site)); n != 1 {
				t.Errorf("site %s reported %d times, want once:\n%s", site, n, stderr.String())
			}
		}
	})

	t.Run("legacy", func(t *testing.T) {
		cr, store := newPhaseFixtureRuntime(t, false, true)
		enterEverySite(cr)
		if got := cr.legacySessionEntries.Load(); got != 0 {
			t.Errorf("legacySessionEntries = %d under legacy, want 0", got)
		}
		if writes := storeWrites(store.recorded()); len(writes) == 0 {
			t.Error("the legacy session phases did not run under legacy")
		}
	})
}

// newDeadRuntimeCorpseFixture builds a legacy city runtime over the real
// supervisor desired-state build, a pool template "worker" (min 0, max 2)
// with no work behind it, and one open ephemeral pool row that completed
// creation seconds ago and whose listed runtime is dead. It returns the
// runtime, its session store, the fake behind the runtime provider and the
// seeded row's ID.
func newDeadRuntimeCorpseFixture(t *testing.T) (*CityRuntime, beads.Store, *runtime.Fake, string) {
	t.Helper()
	// Host IO pressure must not skip the fixture's passes.
	t.Setenv(fsPressureThresholdEnv, "100")
	cityPath := t.TempDir()
	tomlPath := filepath.Join(cityPath, "city.toml")
	writeCityRuntimeSoftReloadConfig(t, tomlPath, "")
	f, err := os.OpenFile(tomlPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open config: %v", err)
	}
	if _, err := f.WriteString("\n[daemon]\nsession_reconciler = \"legacy\"\n\n[[agent]]\nname = \"worker\"\nstart_command = \"true\"\nmin_active_sessions = 0\nmax_active_sessions = 2\n"); err != nil {
		_ = f.Close()
		t.Fatalf("append config: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close config: %v", err)
	}
	cfg, configRev := loadCityRuntimeControllerConfig(t, cityPath)

	store := beads.NewMemStore()
	row, err := store.Create(beads.Bead{
		Title:  "worker",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
	})
	if err != nil {
		t.Fatalf("Create(session): %v", err)
	}
	name := "worker-" + row.ID
	if err := store.SetMetadataBatch(row.ID, map[string]string{
		"template":             "worker",
		"session_name":         name,
		"session_origin":       "ephemeral",
		"pool_managed":         "true",
		"state":                "awake",
		"state_reason":         "creation_complete",
		"creation_complete_at": time.Now().Add(-5 * time.Second).UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("SetMetadataBatch(session): %v", err)
	}

	fake := runtime.NewFake()
	if err := fake.Start(context.Background(), name, runtime.Config{Command: "true"}); err != nil {
		t.Fatalf("Start(%s): %v", name, err)
	}
	fake.Zombies[name] = true
	sp := runtime.NewFakeProfile(runtime.ProfileTmux, runtime.FullFake{Fake: fake})

	cr := newTestCityRuntime(t, CityRuntimeParams{
		CityPath:                cityPath,
		CityName:                "test-city",
		TomlPath:                tomlPath,
		ConfigRev:               configRev,
		Cfg:                     cfg,
		SP:                      sp,
		BuildFnWithSessionBeads: supervisorBuildAgentsFnWithSessionBeads(cityPath, "test-city", io.Discard),
		Dops:                    newDrainOps(sp),
		Rec:                     events.Discard,
		Stdout:                  io.Discard,
		Stderr:                  io.Discard,
	})
	cr.od = nil
	cs := newControllerState(context.Background(), cfg, sp, events.NewFake(), "test-city", cityPath)
	cs.cityBeadStore = store
	cr.setControllerState(cs)
	cr.sessionDrains = newDrainTracker()
	cr.trace = newSessionReconcilerTraceManager(cityPath, "test-city", io.Discard)
	return cr, store, fake, row.ID
}

// assertDeadRuntimeCorpseClosedWithoutSuccessor checks the pass closed the
// seeded row as dead-runtime and minted nothing: the only session row, open
// or closed, is the seed, and the fake saw no Start beyond the seeding one.
func assertDeadRuntimeCorpseClosedWithoutSuccessor(t *testing.T, cr *CityRuntime, store beads.Store, fake *runtime.Fake, seedID string) {
	t.Helper()
	if !cr.waitForAsyncStarts() {
		t.Fatal("async starts did not settle")
	}
	seed, err := store.Get(seedID)
	if err != nil {
		t.Fatalf("Get(%s): %v", seedID, err)
	}
	if want := sessionpkg.CanonicalCloseReason("dead-runtime"); seed.Status != "closed" || seed.Metadata["close_reason"] != want {
		t.Fatalf("seed row %s status %q close_reason %q, want closed with %q", seedID, seed.Status, seed.Metadata["close_reason"], want)
	}
	rows, err := store.List(beads.ListQuery{Label: sessionBeadLabel, IncludeClosed: true})
	if err != nil {
		t.Fatalf("List(sessions): %v", err)
	}
	for _, r := range rows {
		if r.ID != seedID {
			t.Errorf("pass minted successor session %s (session_name %q, status %q) with no demand", r.ID, r.Metadata["session_name"], r.Status)
		}
	}
	starts := 0
	for _, c := range fake.SnapshotCalls() {
		if c.Method == "Start" {
			starts++
		}
	}
	if starts != 1 {
		t.Errorf("runtime Start calls = %d, want 1 (the fixture's seeding start only)", starts)
	}
}

// Kills: the corpse cleanup closing a fresh pool row while the demand build
// reads the snapshot taken before that close. The stale row sits inside its
// post-create protection window, so it counts as demand of one and the same
// pass mints a successor with no work behind it, forever.
func TestCityRuntimeDoesNotRespawnPoolSessionClosedAsDeadRuntime(t *testing.T) {
	for _, trigger := range []string{"patrol", "poke"} {
		t.Run(trigger, func(t *testing.T) {
			cr, store, fake, seedID := newDeadRuntimeCorpseFixture(t)
			runFixtureTick(cr, trigger)
			assertDeadRuntimeCorpseClosedWithoutSuccessor(t, cr, store, fake, seedID)
			if cr.demandSnapshot == nil {
				t.Fatal("the tick left no demand snapshot")
			}
			if got := cr.demandSnapshot.result.PoolDesiredCounts["worker"]; got != 0 {
				t.Errorf("poolDesired[worker] = %d, want 0", got)
			}
		})
	}
	t.Run("startup", func(t *testing.T) {
		cr, store, fake, seedID := newDeadRuntimeCorpseFixture(t)
		if !cr.startupReconcile(context.Background()) {
			t.Fatal("the startup step did not complete")
		}
		assertDeadRuntimeCorpseClosedWithoutSuccessor(t, cr, store, fake, seedID)
	})
}

// corpseCleanupReload is the trace record a pass writes right after its
// corpse cleanup record, when that record is a session snapshot load.
func corpseCleanupReload(t *testing.T, records []SessionReconcilerTraceRecord) (SessionReconcilerTraceRecord, bool) {
	t.Helper()
	var ops []SessionReconcilerTraceRecord
	for _, r := range records {
		if r.RecordType == TraceRecordOperation && r.SiteCode != TraceSiteRuntimeInventoryPass && !phaseInternalRecord(fmt.Sprint(r.Fields["operation_name"])) {
			ops = append(ops, r)
		}
	}
	for i, r := range ops {
		if r.SiteCode != TraceSiteControllerTickPhase || r.Fields["operation_name"] != "cleanup_dead_runtime_session_corpses" {
			continue
		}
		if i+1 < len(ops) && ops[i+1].SiteCode == TraceSiteSessionSnapshot {
			return ops[i+1], true
		}
		return SessionReconcilerTraceRecord{}, false
	}
	t.Fatalf("no cleanup_dead_runtime_session_corpses record in:\n\t%s", strings.Join(operationRecords(records), "\n\t"))
	return SessionReconcilerTraceRecord{}, false
}

// Kills: the reload after a corpse cleanup that cleaned something going
// untraced, or traced anywhere but right after the cleanup with the refreshed
// snapshot's open count, so `gc trace` cannot show why the pass read the
// store again.
func TestCityRuntimeCorpseCleanupTracesSnapshotReload(t *testing.T) {
	for _, pass := range []string{"patrol", "poke", "startup"} {
		t.Run(pass, func(t *testing.T) {
			cr, _, _, _ := newDeadRuntimeCorpseFixture(t)
			if pass == "startup" {
				if !cr.startupReconcile(context.Background()) {
					t.Fatal("the startup step did not complete")
				}
			} else {
				runFixtureTick(cr, pass)
			}
			if !cr.waitForAsyncStarts() {
				t.Fatal("async starts did not settle")
			}
			reload, ok := corpseCleanupReload(t, closeTrace(t, cr))
			if !ok {
				t.Fatal("no session snapshot load record right after the corpse cleanup that closed the seed row")
			}
			if got := reload.Fields["operation_name"]; got != "load_session_snapshot.after_corpse_cleanup" {
				t.Errorf("record after the corpse cleanup is %q, want load_session_snapshot.after_corpse_cleanup", got)
			}
			if got := fmt.Sprint(reload.Fields["open_session_count"]); got != "0" {
				t.Errorf("reload open_session_count = %s, want 0 (the refreshed snapshot without the closed seed row)", got)
			}
		})
	}
}

// Kills: a reload after a corpse cleanup that cleaned nothing. The seed row's
// runtime is alive, so the cleanup reports zero and the pass must not read
// the session store again or trace a reload it did not do.
func TestCityRuntimeCorpseCleanupSkipsReloadWhenNothingCleaned(t *testing.T) {
	for _, pass := range []string{"patrol", "poke", "startup"} {
		t.Run(pass, func(t *testing.T) {
			cr, store, fake, seedID := newDeadRuntimeCorpseFixture(t)
			delete(fake.Zombies, "worker-"+seedID)
			if pass == "startup" {
				if !cr.startupReconcile(context.Background()) {
					t.Fatal("the startup step did not complete")
				}
			} else {
				runFixtureTick(cr, pass)
			}
			if !cr.waitForAsyncStarts() {
				t.Fatal("async starts did not settle")
			}
			seed, err := store.Get(seedID)
			if err != nil {
				t.Fatalf("Get(%s): %v", seedID, err)
			}
			if seed.Status == "closed" {
				t.Fatalf("corpse cleanup closed seed row %s whose runtime is alive", seedID)
			}
			ops := operationRecords(closeTrace(t, cr))
			cleanup := false
			for _, op := range ops {
				if strings.HasSuffix(op, " cleanup_dead_runtime_session_corpses") {
					cleanup = true
				}
				if strings.HasSuffix(op, " load_session_snapshot.after_corpse_cleanup") {
					t.Errorf("pass traced a corpse cleanup reload although nothing was cleaned:\n\t%s", strings.Join(ops, "\n\t"))
				}
			}
			if !cleanup {
				t.Fatalf("no cleanup_dead_runtime_session_corpses record in:\n\t%s", strings.Join(ops, "\n\t"))
			}
		})
	}
}

// flakyLivenessProvider fails every liveness read once unreadable is set, and
// runs what beforeNextRead holds ahead of the next one.
type flakyLivenessProvider struct {
	runtime.Provider
	unreadable     *atomic.Bool
	beforeNextRead *atomic.Pointer[func()]
}

func (p flakyLivenessProvider) ObserveLivenessWithError(name string, processNames []string) (runtime.Liveness, error) {
	if run := p.beforeNextRead.Swap(nil); run != nil {
		(*run)()
	}
	if p.unreadable.Load() {
		return runtime.Liveness{}, runtime.ErrRuntimeUnavailable
	}
	return runtime.ObserveLiveness(p.Provider, name, processNames), nil
}

// selfAckFixture is one running pool seat with an instance token, ready to
// ack its own drain.
func selfAckFixture(t *testing.T) (cr *CityRuntime, store beads.Store, fake *runtime.Fake, id string, ack func()) {
	t.Helper()
	cr, store, fake, id = newDeadRuntimeCorpseFixture(t)
	name := "worker-" + id
	delete(fake.Zombies, name)
	if err := store.SetMetadataBatch(id, map[string]string{"instance_token": "seat-token"}); err != nil {
		t.Fatal(err)
	}
	ack = func() {
		for k, v := range map[string]string{
			"GC_INSTANCE_TOKEN":               "seat-token",
			drainAckRequesterInstanceTokenKey: drainAckInstanceTokenDigest("seat-token"),
			reconcilerDrainAckSourceKey:       drainAckSourceAgentValue,
			"GC_DRAIN_ACK":                    "1",
		} {
			if err := fake.SetMeta(name, k, v); err != nil {
				t.Fatalf("SetMeta(%s): %v", k, err)
			}
		}
	}
	return cr, store, fake, id, ack
}

// shortDrainAckStop shortens the stop's and the step's waits for a test, and
// makes the stop's last act, its poke, call ended.
func shortDrainAckStop(t *testing.T, cr *CityRuntime, wait time.Duration, ended func()) {
	t.Helper()
	timeout, stepWait, poke := drainAckStopConfirmDeadTimeout, drainAckStepWait, drainAckAsyncStopPokeController
	drainAckStopConfirmDeadTimeout, drainAckStepWait = 10*time.Millisecond, wait
	drainAckAsyncStopPokeController = func(string, reconcilekey.Key) error {
		if ended != nil {
			ended()
		}
		return nil
	}
	t.Cleanup(func() {
		cr.asyncStops.wait(10 * time.Second)
		drainAckStopConfirmDeadTimeout, drainAckStepWait, drainAckAsyncStopPokeController = timeout, stepWait, poke
	})
}

func drainAckStepPass(ctx context.Context, cr *CityRuntime) *tickPass {
	lastProviderName, prevPoolRunning := "fake", map[string]bool{}
	return &tickPass{ctx: ctx, dirty: &atomic.Bool{}, lastProviderName: &lastProviderName, cityRoot: cr.cityPath, prevPoolRunning: &prevPoolRunning, trigger: "patrol", seatWork: newSeatWork(cr.workLegs()), sessionBeads: cr.loadSessionBeadSnapshot()}
}

func stopCalls(fake *runtime.Fake) int {
	n := 0
	for _, call := range fake.SnapshotCalls() {
		if strings.HasPrefix(call.Method, "Stop") {
			n++
		}
	}
	return n
}

// Kills: a finished pool seat keeping its slot until a later pass
// (gc-snsf.438.5). A seat that acked its own drain before the pass is closed
// before the demand build, which is what creates its replacement; one that acks
// after the pass's bead reconcile is closed by the same pass. An ack that leaves
// something to decide is neither marked nor stopped by the step before the
// demand build. A runtime that survived its stop or cannot be read and a stop
// still running stay stop-pending, and a seat woken again stays awake (what the
// rest of the pass does with them is its own).
func TestCityRuntimeTickClosesDrainAckedSeatInTheSamePass(t *testing.T) {
	const demand, afterReconcile = "demand_desired_state_and_sync", "honor_drain_acks.after_reconcile"
	const closed, untouched, stopPending, woken = "closed", "untouched", "stop-pending", "woken"
	type setup func(t *testing.T, cr *CityRuntime, store beads.Store, fake *runtime.Fake, id string)
	row := func(key, value string) setup {
		return func(t *testing.T, _ *CityRuntime, store beads.Store, _ *runtime.Fake, id string) {
			if err := store.SetMetadataBatch(id, map[string]string{key: value}); err != nil {
				t.Fatal(err)
			}
		}
	}
	meta := func(key, value string) setup {
		return func(t *testing.T, _ *CityRuntime, _ beads.Store, fake *runtime.Fake, id string) {
			if err := fake.SetMeta("worker-"+id, key, value); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name      string
		ackBefore string // the phase the seat acks before; "" is before the pass
		setup     setup  // runs after an ack made before the pass
		stopEnds  func(cr *CityRuntime, store beads.Store, id string, sp flakyLivenessProvider)
		want      string // the seat at the demand build, when acked before the pass
	}{
		{name: "acked before the pass", want: closed},
		{name: "acked after the pass's bead reconcile", ackBefore: afterReconcile, want: closed},
		{name: "runtime survives the stop", want: stopPending, setup: func(_ *testing.T, _ *CityRuntime, _ beads.Store, fake *runtime.Fake, id string) {
			fake.StopLeavesRunning = map[string]bool{"worker-" + id: true}
		}},
		{name: "runtime unreadable after the stop", want: stopPending, stopEnds: func(_ *CityRuntime, _ beads.Store, _ string, sp flakyLivenessProvider) {
			sp.unreadable.Store(true)
		}},
		{name: "another stop of it still running", want: stopPending, stopEnds: func(cr *CityRuntime, _ beads.Store, id string, _ flakyLivenessProvider) {
			if done, ok := cr.asyncStops.startDrainAckStop(drainAckEscalationKeyPrefix + drainAckAsyncStopKey(id, "worker-"+id)); ok {
				time.AfterFunc(time.Second, done)
			}
		}},
		{name: "woken again during the wait", want: woken, stopEnds: func(_ *CityRuntime, store beads.Store, id string, sp flakyLivenessProvider) {
			// The stop has not ended yet, so the next liveness read is the
			// step's, after its wait: it has read the row by then.
			wake := func() {
				_ = store.SetMetadataBatch(id, map[string]string{"state": "awake", "state_reason": "creation_complete"})
			}
			sp.beforeNextRead.Store(&wake)
		}},
		{name: "holds work", want: untouched, setup: func(t *testing.T, _ *CityRuntime, store beads.Store, _ *runtime.Fake, id string) {
			work, err := store.Create(beads.Bead{Title: "claimed step", Type: "task", Assignee: id})
			if err != nil {
				t.Fatalf("Create(work): %v", err)
			}
			status := "in_progress"
			if err := store.Update(work.ID, beads.UpdateOpts{Status: &status}); err != nil {
				t.Fatalf("Update(work): %v", err)
			}
		}},
		{name: "ack of an earlier incarnation", want: untouched, setup: row("instance_token", "a-later-token")},
		{name: "ack that cannot be read", want: untouched, setup: func(_ *testing.T, _ *CityRuntime, _ beads.Store, fake *runtime.Fake, id string) {
			fake.GetMetaErrors = map[string]map[string]error{"worker-" + id: {reconcilerDrainAckSourceKey: runtime.ErrRuntimeUnavailable}}
		}},
		{name: "a controller's ack", want: untouched, setup: meta(reconcilerDrainAckSourceKey, "controller")},
		{name: "an outstanding drain", want: untouched, setup: meta("GC_DRAIN", "1700000000")},
		{name: "a restart requested of the runtime", want: untouched, setup: meta("GC_RESTART_REQUESTED", "1700000000")},
		{name: "a restart requested of the row", want: untouched, setup: row("restart_requested", "true")},
		{name: "a named seat", want: untouched, setup: row("configured_named_session", "true")},
		{name: "at the min_active_sessions floor", want: untouched, setup: func(_ *testing.T, cr *CityRuntime, _ beads.Store, _ *runtime.Fake, _ string) {
			floor := 1
			for i := range cr.cfg.Agents {
				cr.cfg.Agents[i].MinActiveSessions = &floor
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr, store, fake, id, ack := selfAckFixture(t)
			sp := flakyLivenessProvider{Provider: cr.sp, unreadable: &atomic.Bool{}, beforeNextRead: &atomic.Pointer[func()]{}}
			cr.sp = sp
			wait := 2 * time.Second
			if tc.name == "another stop of it still running" {
				wait = 50 * time.Millisecond
			}
			shortDrainAckStop(t, cr, wait, func() {
				if tc.stopEnds != nil {
					tc.stopEnds(cr, store, id, sp)
				}
			})

			read := func() beads.Bead {
				b, err := store.Get(id)
				if err != nil {
					t.Fatalf("Get(%s): %v", id, err)
				}
				return b
			}
			var atDemand beads.Bead
			stopsAtDemand := 0
			var phases []tickPhase
			for _, phase := range legacyTickPhases {
				if phase.name == tc.ackBefore {
					phases = append(phases, tickPhase{name: "test: ack", run: func(*CityRuntime, *tickPass) bool { ack(); return false }})
				}
				if phase.name == demand {
					phases = append(phases, tickPhase{name: "test: look", run: func(*CityRuntime, *tickPass) bool {
						atDemand, stopsAtDemand = read(), stopCalls(fake)
						return false
					}})
				}
				phases = append(phases, phase)
			}
			if tc.ackBefore == "" {
				ack()
			}
			if tc.setup != nil {
				tc.setup(t, cr, store, fake, id)
			}
			p := drainAckStepPass(context.Background(), cr)
			p.seatWork, p.sessionBeads = nil, nil // the pass makes its own
			if !cr.runTickPhases(p, phases) {
				t.Fatal("the pass stopped early")
			}

			state, reason := atDemand.Metadata["state"], atDemand.Metadata["state_reason"]
			isStopPending := state == string(sessionpkg.StateDraining) && reason == sessionpkg.DrainAckStopPendingReason
			isAwake := atDemand.Status != "closed" && state == "awake" && reason == "creation_complete"
			var ok bool
			switch {
			case tc.ackBefore != "":
				ok = atDemand.Status != "closed" && read().Status == "closed"
			case tc.want == closed:
				ok = atDemand.Status == "closed"
			case tc.want == stopPending:
				ok = atDemand.Status != "closed" && isStopPending
			case tc.want == woken:
				ok = isAwake
			case tc.want == untouched:
				ok = isAwake && stopsAtDemand == 0
			}
			if !ok {
				t.Fatalf("at the demand build: status %q, state %q, reason %q, %d stops; after the pass: status %q", atDemand.Status, state, reason, stopsAtDemand, read().Status)
			}
		})
	}
}

// Kills: a stop that outlasts the step's wait being forgotten, so that the next
// run of the step skips its row (gc-snsf.438.5).
func TestHonorDrainAcksLooksAgainAtAStopThatOutlastedItsWait(t *testing.T) {
	cr, store, _, id, ack := selfAckFixture(t)
	shortDrainAckStop(t, cr, 50*time.Millisecond, nil)
	key := drainAckAsyncStopKey(id, "worker-"+id)
	slow, ok := cr.asyncStops.startDrainAckStop(drainAckEscalationKeyPrefix + key)
	if !ok {
		t.Fatal("could not hold a stop of the seat")
	}
	ack()
	cr.tickHonorDrainAcks(drainAckStepPass(context.Background(), cr))
	if row, err := store.Get(id); err != nil || row.Status == "closed" {
		t.Fatalf("row closed while a stop of it ran (status %q, err %v)", row.Status, err)
	}
	slow()
	cr.asyncStops.wg.Wait() // the stop the step queued has ended too
	cr.tickHonorDrainAcks(drainAckStepPass(context.Background(), cr))
	if row, err := store.Get(id); err != nil || row.Status != "closed" {
		t.Fatalf("row not closed after its stop ended (status %q, err %v)", row.Status, err)
	}
}

// Kills: the step working through acked seats after shutdown has begun.
func TestHonorDrainAcksStopsAtShutdown(t *testing.T) {
	cr, store, fake, id, ack := selfAckFixture(t)
	shortDrainAckStop(t, cr, 50*time.Millisecond, nil)
	ack()
	p := drainAckStepPass(context.Background(), cr)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p.ctx = ctx
	if !cr.tickHonorDrainAcks(p) {
		t.Error("the step let the pass go on")
	}
	row, err := store.Get(id)
	if err != nil || row.Metadata["state"] != "awake" || stopCalls(fake) != 0 {
		t.Fatalf("the step acted on a seat (state %q, %d stops, err %v)", row.Metadata["state"], stopCalls(fake), err)
	}
}

// fleetReadFake is a runtime that answers one fleet read of metadata: every
// seat lacks every key while unset is true, and no seat can be ruled out after.
// A non-nil err fails the read, whatever it answered.
type fleetReadFake struct {
	*runtime.Fake
	unset bool
	err   error
	reads int
}

func (f *fleetReadFake) SnapshotUnset(...string) (func(string, string) bool, error) {
	f.reads++
	unset := f.unset
	return func(string, string) bool { return unset }, f.err
}

// Kills a drain-ack step that reads GC_DRAIN_ACK seat by seat though one fleet
// read ruled the seat out, or that does not read a seat it could not rule out
// or whose fleet read failed (gc-fbsosm).
func TestHonorDrainAcksReadsOnlySeatsTheFleetReadCannotRuleOut(t *testing.T) {
	cr, _, fake, _, ack := selfAckFixture(t)
	shortDrainAckStop(t, cr, 50*time.Millisecond, nil)
	sp := &fleetReadFake{Fake: fake, unset: true}
	cr.sp = sp
	ackReads := func() int {
		n := 0
		for _, call := range fake.SnapshotCalls() {
			if call.Method == "GetMeta" && call.Key == "GC_DRAIN_ACK" {
				n++
			}
		}
		return n
	}
	before := ackReads()
	cr.tickHonorDrainAcks(drainAckStepPass(context.Background(), cr))
	if sp.reads != 1 || ackReads() != before {
		t.Fatalf("fleet reads = %d, per-seat ack reads = %d; want 1 and 0", sp.reads, ackReads()-before)
	}
	sp.err = errors.New("list-sessions failed")
	cr.tickHonorDrainAcks(drainAckStepPass(context.Background(), cr))
	if ackReads() == before {
		t.Fatal("per-seat ack reads = 0 after a failed fleet read; want the seat read")
	}
	sp.err, before = nil, ackReads()
	ack()
	sp.unset = false
	cr.tickHonorDrainAcks(drainAckStepPass(context.Background(), cr))
	if ackReads() == before || stopCalls(fake) == 0 {
		t.Fatalf("per-seat ack reads = %d, stops = %d; want the acked seat read and stopped", ackReads()-before, stopCalls(fake))
	}
}
