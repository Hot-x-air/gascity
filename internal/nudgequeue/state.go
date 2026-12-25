// Package nudgequeue manages the persisted deferred-nudge queue.
package nudgequeue

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"
	"time"

	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/platform/filelock"
	"github.com/gastownhall/gascity/internal/platform/localsocket"
)

// Reference links a queued nudge back to the object that produced it.
type Reference struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// SourceSubmit is the Source of a user's submitted message that the session
// layer queued instead of delivering (a held or dead session, a running turn
// its submit keys would interrupt, a follow-up). It is still the user's
// prompt: it is delivered alone and verbatim, never folded into a deferred
// reminder or injected as hook context.
const SourceSubmit = "submit"

// Item is a persisted deferred nudge.
type Item struct {
	ID                string     `json:"id"`
	BeadID            string     `json:"bead_id,omitempty"`
	Agent             string     `json:"agent"`
	SessionID         string     `json:"session_id,omitempty"`
	ContinuationEpoch string     `json:"continuation_epoch,omitempty"`
	Source            string     `json:"source"`
	Message           string     `json:"message"`
	Reference         *Reference `json:"reference,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	DeliverAfter      time.Time  `json:"deliver_after"`
	ExpiresAt         time.Time  `json:"expires_at"`
	Attempts          int        `json:"attempts,omitempty"`
	// DeliveryBatch is the delivery key of the batch this item was claimed
	// in, pinned at claim time. Until the batch is acked, dead-lettered or
	// definitively rejected, its items are claimed and delivered together
	// under this key, so a redelivery after an unknown outcome is the same
	// delivery to a runtime that deduplicates by key. A rejection clears it,
	// and the next claim pins a new batch.
	DeliveryBatch string `json:"delivery_batch,omitempty"`
	// Coalesced marks an item that also stands for a later identical request,
	// whose sender was told it is queued. A rollback by the sender that queued
	// it leaves it in the queue.
	Coalesced     bool      `json:"coalesced,omitempty"`
	LastAttemptAt time.Time `json:"last_attempt_at,omitempty"`
	LastError     string    `json:"last_error,omitempty"`
	ClaimedAt     time.Time `json:"claimed_at,omitempty"`
	LeaseUntil    time.Time `json:"lease_until,omitempty"`
	DeadAt        time.Time `json:"dead_at,omitempty"`
	// Shadow is the terminal record this item's gc:nudge shadow bead owes,
	// set when the queue commits the item's exit (a dead letter, an ack). The
	// shadow write happens after the queue lock is released.
	Shadow *ShadowDebt `json:"shadow,omitempty"`
}

// ShadowDebt is the terminal record an item's gc:nudge shadow bead owes: the
// queue committed the item's exit under the lock, and the shadow write happens
// after the lock is released. The queue is the authority; the shadow lags it
// and never leads it.
type ShadowDebt struct {
	// State, Reason and CommitBoundary are the terminal fields the shadow is
	// stamped with, and At its terminal time.
	State          string    `json:"state"`
	Reason         string    `json:"reason,omitempty"`
	CommitBoundary string    `json:"commit_boundary,omitempty"`
	At             time.Time `json:"at"`
	// Verify asks the payer to read the shadow first and write only if it is
	// not terminal: the debt of a dead letter an older binary wrote, whose
	// shadow state is unknown.
	Verify bool `json:"verify,omitempty"`
	// Paid marks a dead letter's debt as paid. A retired item is removed once
	// its debt is paid, so it never carries Paid.
	Paid bool `json:"paid,omitempty"`
	// Attempts counts failed payments.
	Attempts int `json:"attempts,omitempty"`
	// NotBefore is the lease of a payer working on the debt, or the backoff
	// after a failed payment. No other payer takes the debt before it.
	NotBefore time.Time `json:"not_before"`
	// Leased marks NotBefore as a payer's lease, not a backoff: a payer took
	// the debt and may be writing the shadow until NotBefore. NotBefore names
	// the lease: a payer records its payment only while the debt still
	// carries the NotBefore it took it with.
	Leased bool `json:"leased,omitempty"`
	// LastError is the last failed payment's error.
	LastError string `json:"last_error,omitempty"`
}

// Bucket names the queue bucket an item is in.
type Bucket string

// The buckets a queued item can be in. An item that has left the queue
// (delivered, withdrawn, or aged out) is in no bucket.
const (
	BucketPending  Bucket = "pending"
	BucketInFlight Bucket = "in_flight"
	BucketDead     Bucket = "dead"
)

// State is the persisted nudge queue snapshot.
type State struct {
	Pending  []Item `json:"pending,omitempty"`
	InFlight []Item `json:"in_flight,omitempty"`
	Dead     []Item `json:"dead,omitempty"`
	// Retired holds acked items until their shadow debt is paid. No verb
	// serves them: claims, lists, Lookup, DueKeys, Empty and the enqueue
	// dedupe ignore this bucket.
	Retired []Item `json:"retired,omitempty"`

	// DispatchSkips counts, by reason, how many times the supervisor
	// dispatch tick's per-session loop has silently skipped a target
	// without delivering (see dispatchAllQueuedNudges in cmd/gc). It is a
	// running total since this state file was first created; there is no
	// reset/rotation. Persisted here (rather than kept in-process) so it
	// stays visible to a `gc nudge status` invocation running in a
	// different process than the supervisor that incremented it.
	DispatchSkips map[string]int64 `json:"dispatch_skips,omitempty"`
}

// SortState orders items deterministically inside each queue bucket.
func SortState(state *State) {
	sort.SliceStable(state.Pending, func(i, j int) bool {
		if !state.Pending[i].DeliverAfter.Equal(state.Pending[j].DeliverAfter) {
			return state.Pending[i].DeliverAfter.Before(state.Pending[j].DeliverAfter)
		}
		if !state.Pending[i].CreatedAt.Equal(state.Pending[j].CreatedAt) {
			return state.Pending[i].CreatedAt.Before(state.Pending[j].CreatedAt)
		}
		return state.Pending[i].ID < state.Pending[j].ID
	})
	sort.SliceStable(state.InFlight, func(i, j int) bool {
		if !state.InFlight[i].LeaseUntil.Equal(state.InFlight[j].LeaseUntil) {
			return state.InFlight[i].LeaseUntil.Before(state.InFlight[j].LeaseUntil)
		}
		if !state.InFlight[i].ClaimedAt.Equal(state.InFlight[j].ClaimedAt) {
			return state.InFlight[i].ClaimedAt.Before(state.InFlight[j].ClaimedAt)
		}
		return state.InFlight[i].ID < state.InFlight[j].ID
	})
	sort.SliceStable(state.Dead, func(i, j int) bool {
		if !state.Dead[i].DeadAt.Equal(state.Dead[j].DeadAt) {
			return state.Dead[i].DeadAt.Before(state.Dead[j].DeadAt)
		}
		if !state.Dead[i].CreatedAt.Equal(state.Dead[j].CreatedAt) {
			return state.Dead[i].CreatedAt.Before(state.Dead[j].CreatedAt)
		}
		return state.Dead[i].ID < state.Dead[j].ID
	})
	sort.SliceStable(state.Retired, func(i, j int) bool {
		ai, aj := debtTime(state.Retired[i]), debtTime(state.Retired[j])
		if !ai.Equal(aj) {
			return ai.Before(aj)
		}
		if !state.Retired[i].CreatedAt.Equal(state.Retired[j].CreatedAt) {
			return state.Retired[i].CreatedAt.Before(state.Retired[j].CreatedAt)
		}
		return state.Retired[i].ID < state.Retired[j].ID
	})
}

// ItemsFromOpenShadows rebuilds pending queue items from open nudge shadow
// beads after the queue file was damaged. The shadow carries identity, agent,
// session/epoch fence, source, message, reference and delivery times, so
// pending nudges survive; it does not carry Attempts, DeliveryBatch,
// LastAttemptAt, LastError, ClaimedAt, LeaseUntil, DeadAt, the dead/retired
// history or DispatchSkips, which reset. Recovery is at-least-once: an open
// shadow whose item was in flight returns to pending, and so does an open
// shadow left behind by a committed ack or dead letter whose terminal shadow
// write (debt) had not settled before the stop.
func ItemsFromOpenShadows(shadows []NudgeShadow) []Item {
	byID := make(map[string]Item, len(shadows))
	for _, shadow := range shadows {
		if !shadow.Open || shadow.ID == "" || IsTerminalState(shadow.State) {
			continue
		}
		byID[shadow.ID] = Item{
			ID:                shadow.ID,
			BeadID:            shadow.BeadID,
			Agent:             shadow.Agent,
			SessionID:         shadow.SessionID,
			ContinuationEpoch: shadow.ContinuationEpoch,
			Source:            shadow.Source,
			Message:           shadow.Message,
			Reference:         shadow.Reference,
			CreatedAt:         shadow.CreatedAt,
			DeliverAfter:      shadow.DeliverAfter,
			ExpiresAt:         shadow.ExpiresAt,
		}
	}
	items := make([]Item, 0, len(byID))
	for _, item := range byID {
		items = append(items, item)
	}
	state := State{Pending: items}
	SortState(&state)
	return state.Pending
}

func debtTime(item Item) time.Time {
	if item.Shadow == nil {
		return time.Time{}
	}
	return item.Shadow.At
}

// defaultLockWaitTimeout bounds how long WithState waits to acquire the
// queue's exclusive flock before giving up with ErrQueueBusy (ga-2kzci3
// FR1/FR2). Every holder's callback is pure (no store I/O, ga-fsp5w9), so a
// hold is a JSON round trip of the queue, and this budget is orders of
// magnitude above it; a waiter that times out points at a holder that broke
// that rule, not at a budget that is too small.
const defaultLockWaitTimeout = 8 * time.Second

// lockWaitTimeout is the wait budget WithState and UpdateIfChanged use:
// defaultLockWaitTimeout, unless a test shortened it (SetLockWaitForTest).
var lockWaitTimeout atomic.Int64

func init() { lockWaitTimeout.Store(int64(defaultLockWaitTimeout)) }

// SetLockWaitForTest sets the lock wait budget of WithState and
// UpdateIfChanged to d and returns the restore. It exists for tests that hold
// the queue lock on purpose and must not wait the production budget out;
// production code never calls it.
func SetLockWaitForTest(d time.Duration) (restore func()) {
	prev := lockWaitTimeout.Swap(int64(d))
	return func() { lockWaitTimeout.Store(prev) }
}

// ErrQueueBusy reports that the queue lock was not taken within the wait
// budget. Nothing was read or written; a retry may succeed.
var ErrQueueBusy = errors.New("nudge queue busy")

// lockTimeoutError is a lock wait that ran out its budget. Its text is the
// queue's historical timeout message; errors.Is matches it to ErrQueueBusy.
type lockTimeoutError struct{ wait time.Duration }

// Error is the historical timeout text.
func (e lockTimeoutError) Error() string {
	return fmt.Sprintf("locking nudge queue: timed out waiting %s for lock", e.wait)
}

// Is classifies the timeout as ErrQueueBusy.
func (e lockTimeoutError) Is(target error) bool { return target == ErrQueueBusy }

// WithState locks, loads, mutates, and atomically rewrites the queue state.
// The wait to acquire the lock is bounded to defaultLockWaitTimeout
// (ga-2kzci3 FR1/FR2); a caller that needs a different budget -- e.g. one
// that must keep cycling other work under contention -- can call
// withStateBounded directly instead.
func WithState(cityPath string, fn func(*State) error) error {
	return WithStateFor(cityPath, "", fn)
}

// WithStateFor is WithState naming the verb that holds the lock, for the lock
// observer (SetLockObserver).
func WithStateFor(cityPath, verb string, fn func(*State) error) error {
	return WithStateWithin(cityPath, verb, LockWait(), fn)
}

// WithStateWithin is WithStateFor with a caller-chosen wait for the lock: a
// caller that must finish by a deadline of its own (a hook's) waits no
// longer than that leaves. A wait of zero or less tries the lock once.
func WithStateWithin(cityPath, verb string, wait time.Duration, fn func(*State) error) error {
	return withStateBounded(cityPath, verb, wait, fn)
}

// LockWait is the wait budget WithState and UpdateIfChanged give the lock:
// defaultLockWaitTimeout, unless a test shortened it (SetLockWaitForTest).
func LockWait() time.Duration {
	return time.Duration(lockWaitTimeout.Load())
}

// The outcomes a LockSample reports.
const (
	// LockOutcomeOK is a hold whose callback and write succeeded.
	LockOutcomeOK = "ok"
	// LockOutcomeError is a hold (or a lock attempt) that failed.
	LockOutcomeError = "error"
	// LockOutcomeBusy is a wait that ran out its budget (ErrQueueBusy).
	LockOutcomeBusy = "busy"
)

// LockSample describes one acquisition of the queue lock: the verb that took
// it, how long it waited, how long it held it, and how it ended.
type LockSample struct {
	Verb    string
	Outcome string
	Wait    time.Duration
	Hold    time.Duration
}

var lockObserver atomic.Pointer[func(LockSample)]

// SetLockObserver installs fn to receive a LockSample for every acquisition
// of the queue lock in this process, or removes the observer when fn is nil.
// fn runs after the lock is released.
func SetLockObserver(fn func(LockSample)) {
	if fn == nil {
		lockObserver.Store(nil)
		return
	}
	lockObserver.Store(&fn)
}

func observeLock(sample LockSample) {
	if fn := lockObserver.Load(); fn != nil {
		(*fn)(sample)
	}
}

// nudgeQueueLockPollInterval is how often withStateBounded retries a
// non-blocking lock acquisition while waiting for its budget to expire.
const nudgeQueueLockPollInterval = 10 * time.Millisecond

// withStateBounded is WithState's bounded-wait implementation, callable
// directly by a caller that needs a different timeout budget than
// WithState's default -- e.g. the supervisor dispatch tick, which must keep
// cycling other sessions even when the queue is contended (ga-2kzci3
// FR1/FR2). flock offers no notification API, so the bound is enforced by
// polling LOCK_EX|LOCK_NB until either the lock is acquired or the budget
// elapses.
//
// fn runs between flock and unlock, so it must be pure: it reads and mutates
// the in-memory State and returns, with no bead-store call, store open,
// config load, census, socket or subprocess (ga-fsp5w9). A hold whose fn
// leaves the state's bytes unchanged writes nothing.
type corruptQueueNeedsRecovery struct{ parse error }

func (e *corruptQueueNeedsRecovery) Error() string {
	return "nudge queue is corrupt; recovery outside the lock is needed: " + e.parse.Error()
}

func (e *corruptQueueNeedsRecovery) Unwrap() error { return e.parse }

// corruptRecovery rebuilds a State from the shadow bead store for a corrupt
// queue file. It is installed by cmd/gc and runs outside the queue lock (so it
// may read the bead store) before quarantine and the write retry.
var corruptRecovery atomic.Pointer[func(string) (*State, error)]

// SetCorruptRecovery installs fn as the rebuild hook for a corrupt queue file,
// or removes it when fn is nil. Nothing calls fn while the queue lock is held.
func SetCorruptRecovery(fn func(string) (*State, error)) {
	if fn == nil {
		corruptRecovery.Store(nil)
		return
	}
	corruptRecovery.Store(&fn)
}

func recoverCorruptState(cityPath string, parse error) (*State, error) {
	hook := corruptRecovery.Load()
	if hook == nil {
		return nil, nil
	}
	state, err := (*hook)(cityPath)
	if err != nil {
		return nil, fmt.Errorf("rebuild nudge queue %s after %w from shadow beads: %w", StatePath(cityPath), parse, err)
	}
	return state, nil
}

func withStateBounded(cityPath, verb string, waitTimeout time.Duration, fn func(*State) error) error {
	var recovered *State
	allowRecovery := true
	for {
		err := withStateBoundedOnce(cityPath, verb, waitTimeout, allowRecovery, recovered, fn)
		var need *corruptQueueNeedsRecovery
		if !errors.As(err, &need) {
			return err
		}
		recovered, err = recoverCorruptState(cityPath, need.parse)
		if err != nil {
			// Leave the corrupt queue in place and return the failure: a
			// missing or failing shadow store must not be mistaken for a city
			// with no pending nudges. The next caller retries recovery.
			return err
		}
		allowRecovery = false
	}
}

func withStateBoundedOnce(cityPath, verb string, waitTimeout time.Duration, allowRecovery bool, recovered *State, fn func(*State) error) (err error) {
	start := time.Now()
	unlock, err := lockState(cityPath, waitTimeout)
	if err != nil {
		outcome := LockOutcomeError
		if errors.Is(err, ErrQueueBusy) {
			outcome = LockOutcomeBusy
		}
		observeLock(LockSample{Verb: verb, Outcome: outcome, Wait: time.Since(start)})
		return err
	}
	locked := time.Now()
	defer func() {
		unlock()
		outcome := LockOutcomeOK
		if err != nil {
			outcome = LockOutcomeError
		}
		observeLock(LockSample{Verb: verb, Outcome: outcome, Wait: locked.Sub(start), Hold: time.Since(locked)})
	}()

	state, before, err := loadStateBytes(cityPath)
	var recoveredCount int
	var recoveredCorrupt, emptyCorrupt bool
	if err != nil {
		var corrupt *corruptStateError
		if !errors.As(err, &corrupt) {
			return err
		}
		// An unreadable queue file would refuse every nudge until a human
		// edited it (gc-k0e8rb). Rebuild from open shadows outside the lock
		// first, copy the corrupt bytes aside without removing the path, and
		// replace it only when the recovered queue is durably written. Until
		// that write commits, the corrupt path remains, so a failure or stop
		// here cannot turn the queue into an unnoticed empty one.
		if allowRecovery && corruptRecovery.Load() != nil {
			return &corruptQueueNeedsRecovery{parse: corrupt}
		}
		if err := quarantineCorruptState(cityPath, corrupt); err != nil {
			return err
		}
		if recovered != nil {
			state = *recovered
			recoveredCount = len(recovered.Pending)
			recoveredCorrupt = true
		} else {
			state = State{}
			emptyCorrupt = true
		}
		before = nil
	}
	if err := fn(&state); err != nil {
		return err
	}
	data, err := marshalState(state)
	if err != nil {
		return err
	}
	if before != nil && bytes.Equal(data, before) {
		return nil
	}
	// The queue is the authority for undelivered nudges, so the write must
	// survive an unclean stop: a plain rename can leave a file of the right
	// length whose tail reads as NUL bytes (gc-k0e8rb). A directory sync
	// failure after the rename reports a CommittedWriteError: the transition
	// is visible and already committed, so warn and succeed rather than making
	// every verb treat it as unwritten and roll back or skip its wake.
	if err := fsys.WriteFileAtomicDurable(stateFS, StatePath(cityPath), data, 0o644); err != nil {
		var committed *fsys.CommittedWriteError
		if errors.As(err, &committed) {
			log.Printf("nudgequeue: warning: nudge queue write committed but directory sync failed during %s: %v", verb, err)
		} else {
			return fmt.Errorf("write nudge queue: %w", err)
		}
	}
	if recoveredCorrupt {
		log.Printf("nudgequeue: recovered %d pending nudge(s) from open gc:nudge shadow beads after quarantining %s", recoveredCount, StatePath(cityPath))
	} else if emptyCorrupt {
		log.Printf("nudgequeue: starting an empty queue after quarantining %s; pending nudges in that file are not delivered automatically", StatePath(cityPath))
	}
	return nil
}

// UpdateIfChanged is WithState for a verb that is often a no-op. It first runs
// fn on a lock-free snapshot (the atomic rename makes a read a whole committed
// state); when that dry run leaves the state unchanged, it returns without
// taking the lock, linearized at the snapshot read. Otherwise it takes the
// lock and runs fn again on the state read under it, and that run's answer and
// writes are the authoritative ones.
//
// fn runs once or twice, so it must be pure (see withStateBounded) and must
// reset anything it captures (claimed items, buckets) at its start. A dry run
// that fails falls through to the locked run, whose error is the answer.
func UpdateIfChanged(cityPath string, fn func(*State) error) error {
	return UpdateIfChangedFor(cityPath, "", fn)
}

// UpdateIfChangedFor is UpdateIfChanged naming the verb, for the lock observer.
func UpdateIfChangedFor(cityPath, verb string, fn func(*State) error) error {
	return UpdateIfChangedWithin(cityPath, verb, LockWait(), fn)
}

// UpdateIfChangedWithin is UpdateIfChangedFor with a caller-chosen wait for
// the lock (see WithStateWithin).
func UpdateIfChangedWithin(cityPath, verb string, waitTimeout time.Duration, fn func(*State) error) error {
	if changed, err := DryRun(cityPath, fn); err == nil && !changed {
		return nil
	}
	return withStateBounded(cityPath, verb, waitTimeout, fn)
}

// DryRun runs fn on a lock-free snapshot of the queue (a whole committed
// state: writes are atomic renames) and reports whether fn changed it. It
// takes no lock and writes nothing. fn must be pure (see withStateBounded).
func DryRun(cityPath string, fn func(*State) error) (bool, error) {
	state, _, err := loadStateBytes(cityPath)
	if err != nil {
		return false, err
	}
	before, err := marshalState(state)
	if err != nil {
		return false, err
	}
	if err := fn(&state); err != nil {
		return false, err
	}
	after, err := marshalState(state)
	if err != nil {
		return false, err
	}
	return !bytes.Equal(before, after), nil
}

// lockState takes the queue's exclusive flock within waitTimeout and returns
// its release.
func lockState(cityPath string, waitTimeout time.Duration) (func(), error) {
	dir := filepath.Dir(StatePath(cityPath))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating nudge queue dir: %w", err)
	}

	lockFile, err := os.OpenFile(LockPath(cityPath), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening nudge queue lock: %w", err)
	}

	deadline := time.Now().Add(waitTimeout)
	for {
		lock, lockErr := filelock.Acquire(lockFile, filelock.Options{
			Mode:        filelock.Exclusive,
			NonBlocking: true,
			Label:       lockFile.Name(),
		})
		if lockErr == nil {
			return func() {
				lock.Release()   //nolint:errcheck
				lockFile.Close() //nolint:errcheck
			}, nil
		}
		if !errors.Is(lockErr, filelock.ErrBusy) {
			lockFile.Close() //nolint:errcheck
			return nil, fmt.Errorf("locking nudge queue: %w", lockErr)
		}
		if !time.Now().Before(deadline) {
			lockFile.Close() //nolint:errcheck
			return nil, lockTimeoutError{wait: waitTimeout}
		}
		time.Sleep(nudgeQueueLockPollInterval)
	}
}

// marshalState is the exact bytes a write of state puts in state.json.
func marshalState(state State) ([]byte, error) {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal nudge queue: %w", err)
	}
	return append(data, '\n'), nil
}

// LoadState reads the persisted queue state from disk.
func LoadState(cityPath string) (State, error) {
	state, _, err := loadStateBytes(cityPath)
	return state, err
}

// stateFS is the file system the queue's authority file is written through. It
// is a variable only so a test can observe the sync order; production uses OSFS.
var stateFS interface {
	fsys.FS
	fsys.Syncer
} = fsys.OSFS{}

// corruptStateError is a queue file that is present and readable but is not a
// queue: what an unclean stop leaves when the file's length survives and its
// data does not. Its text is the queue's historical parse error.
type corruptStateError struct{ err error }

// Error is the historical parse error text.
func (e *corruptStateError) Error() string { return "parse nudge queue: " + e.err.Error() }

// Unwrap returns the decoder's error.
func (e *corruptStateError) Unwrap() error { return e.err }

// loadStateBytes is LoadState that also returns the bytes it read: nil when
// the file is absent. A file that does not parse returns a *corruptStateError;
// a read-only caller reports it, and withStateBounded quarantines it.
func loadStateBytes(cityPath string) (State, []byte, error) {
	data, err := os.ReadFile(StatePath(cityPath))
	if errors.Is(err, os.ErrNotExist) {
		return State{}, nil, nil
	}
	if err != nil {
		return State{}, nil, fmt.Errorf("read nudge queue: %w", err)
	}
	if len(data) == 0 {
		return State{}, data, nil
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		// A complete queue followed by NUL padding lost nothing: the document
		// is intact and only the tail blocks after it were zeroed. Accept it;
		// the next write replaces the padded bytes.
		if trimmed := bytes.TrimRight(data, "\x00"); len(trimmed) < len(data) {
			var intact State
			if json.Unmarshal(trimmed, &intact) == nil {
				SortState(&intact)
				return intact, data, nil
			}
		}
		return State{}, nil, &corruptStateError{err: err}
	}
	SortState(&state)
	return state, data, nil
}

// maxQuarantinedStates is how many state.json.corrupt-* files are kept; older
// ones are removed so a flapping disk cannot fill the runtime directory.
const maxQuarantinedStates = 5

// quarantineCorruptState copies the unreadable queue file to
// state.json.corrupt-<UTC time> so its bytes stay available for inspection,
// leaving the corrupt path in place until the recovered queue is written over
// it durably. The queue lock is held. With the cmd/gc recovery hook the caller
// rebuilds pending items from open gc:nudge shadow beads outside the lock
// (ItemsFromOpenShadows); without the hook the queue starts empty and logs
// that pending nudges are not delivered automatically.
func quarantineCorruptState(cityPath string, corrupt *corruptStateError) error {
	path := StatePath(cityPath)
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z") // nanoseconds: names sort by age
	dest := path + ".corrupt-" + stamp
	for n := 1; ; n++ {
		if _, err := os.Lstat(dest); errors.Is(err, os.ErrNotExist) {
			break
		}
		dest = fmt.Sprintf("%s.corrupt-%s-%d", path, stamp, n)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("quarantine nudge queue (%w): read corrupt file: %w", corrupt, err)
	}
	if err := fsys.WriteFileAtomicDurable(fsys.OSFS{}, dest, data, 0o644); err != nil {
		var committed *fsys.CommittedWriteError
		if !errors.As(err, &committed) {
			return fmt.Errorf("quarantine nudge queue (%w): copy to %s: %w", corrupt, dest, err)
		}
		log.Printf("nudgequeue: warning: corrupt queue copy %s committed but directory sync failed: %v", dest, err)
	}
	log.Printf("nudgequeue: ERROR queue file %s was unreadable (%v, %d bytes); saved a copy at %s",
		path, corrupt.err, len(data), dest)
	pruneQuarantinedStates(path)
	return nil
}

func pruneQuarantinedStates(path string) {
	matches, err := filepath.Glob(path + ".corrupt-*")
	if err != nil || len(matches) <= maxQuarantinedStates {
		return
	}
	sort.Strings(matches) // the UTC stamp sorts oldest first
	for _, old := range matches[:len(matches)-maxQuarantinedStates] {
		_ = os.Remove(old)
	}
}

// StatePath returns the persisted queue state path for a city.
func StatePath(cityPath string) string {
	return citylayout.RuntimePath(cityPath, "nudges", "state.json")
}

// LockPath returns the queue state lock path for a city.
func LockPath(cityPath string) string {
	return citylayout.RuntimePath(cityPath, "nudges", "state.lock")
}

// WakeSocketPath returns the path to the supervisor nudge-dispatcher wake
// socket. Producers connect to this path after enqueue to trigger immediate
// dispatch; the supervisor listens on it when daemon.nudge_dispatcher is
// "supervisor".
//
// Preserves the legacy `<city>/.gc/runtime/nudges/wake.sock` location for
// short city paths but falls back to a deterministic short path when the
// legacy pathname is too close to the platform's endpoint limit. Mirrors the
// controllerSocketPath pattern in cmd/gc/controller.go.
func WakeSocketPath(cityPath string) string {
	legacy := citylayout.RuntimePath(cityPath, "nudges", "wake.sock")
	if len(legacy) <= localsocket.PathLimit {
		return legacy
	}
	canonical, err := filepath.Abs(cityPath)
	if err != nil {
		canonical = cityPath
	}
	canonical = filepath.Clean(canonical)
	sum := sha256.Sum256([]byte(canonical))
	return filepath.Join(localsocket.FallbackDir("gascity-nudge"), fmt.Sprintf("%x.sock", sum[:16]))
}
