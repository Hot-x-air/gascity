package main

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/storebinding"
	"github.com/gastownhall/gascity/internal/storebinding/storebindingtest"
)

// TestFileNudgeQueueConformance runs the Nudges class suite against the file
// queue openNudgeQueue builds, under the two legacy behaviors it declares.
// Each assertion gets a fresh city whose shadow store is one MemStore, both
// the store a caller passes and the one every self-opening verb (enqueue,
// claim, list, ack, release, record-failure, Maintain) opens. The second leg
// passes the zero store, so those verbs open their own, as the facades do for
// a caller that holds none; WithdrawQueuedWaitNudges then touches no shadow
// (TestFileNudgeQueueZeroStoreRollbackPaysAndWithdrawOpensNoStore), which no
// case of the suite observes.
// It replaces a package seam, so it is serial.
func TestFileNudgeQueueConformance(t *testing.T) {
	var mu sync.Mutex
	stores := map[string]*beads.MemStore{}
	prev := openOwnedNudgeBeadStoreErr
	openOwnedNudgeBeadStoreErr = func(cityPath string) (beads.NudgesStore, beads.Store, error) {
		mu.Lock()
		defer mu.Unlock()
		store := stores[cityPath]
		if store == nil {
			return beads.NudgesStore{}, nil, nil
		}
		return beads.NudgesStore{Store: store}, store, nil
	}
	t.Cleanup(func() { openOwnedNudgeBeadStoreErr = prev })

	for _, leg := range []struct {
		name      string
		passStore bool
	}{
		{name: "with the caller's store", passStore: true},
		{name: "with the zero store", passStore: false},
	} {
		t.Run(leg.name, func(t *testing.T) {
			storebindingtest.RunNudgeFrontDoorTests(storebindingtest.Wrap(t), storebindingtest.NudgesSuite{
				NewFrontDoors: func(tb storebindingtest.TB) storebinding.NudgeFrontDoors {
					city := tb.TempDir()
					store := beads.NewMemStore()
					mu.Lock()
					stores[city] = store
					mu.Unlock()
					nudges := beads.NudgesStore{Store: store}
					passed := beads.NudgesStore{}
					if leg.passStore {
						passed = nudges
					}
					return storebinding.NudgeFrontDoors{Queue: openNudgeQueue(city, passed).Queue, Shadows: nudgeShadows(nudges)}
				},
				Capability: storebinding.ClassCapability{Available: true},
				Policy:     storebindingtest.NudgeQueuePolicy{VerbsMaintain: true, ForgetsRetiredIDs: true},
			})
		})
	}
}

// TestFileNudgeQueueZeroStoreRollbackPaysAndWithdrawOpensNoStore pins what
// openNudgeQueue documents for the zero store. Rollback's dead letter owes its
// shadow a failed record, which Rollback pays after the queue lock like every
// verb whose commit owes one (ga-fsp5w9), opening a store of its own for it.
// WithdrawQueuedWaitNudges reaches shadows only through a caller-passed store,
// so with the zero store it opens none and leaves the withdrawn item's shadow
// open: the facades that open one for it would open it twice (the
// withdraw_deferred golden's "withdraw with no store" step). It replaces a
// package seam, so it is serial.
func TestFileNudgeQueueZeroStoreRollbackPaysAndWithdrawOpensNoStore(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	city := t.TempDir()
	mem := beads.NewMemStore()
	opens := 0
	prev := openOwnedNudgeBeadStoreErr
	openOwnedNudgeBeadStoreErr = func(string) (beads.NudgesStore, beads.Store, error) {
		opens++
		return beads.NudgesStore{Store: mem}, mem, nil
	}
	t.Cleanup(func() { openOwnedNudgeBeadStoreErr = prev })

	now := time.Now().UTC()
	roll := newQueuedNudgeWithOptions("alpha", "m", "session", now, queuedNudgeOptions{ID: "n-roll"})
	wait := newQueuedNudgeWithOptions("alpha", "m", "wait", now, queuedNudgeOptions{ID: "wait-w1-0-1"})
	q := openNudgeQueue(city, beads.NudgesStore{}).Queue
	for _, item := range []queuedNudge{roll, wait} {
		if err := q.Enqueue(item); err != nil {
			t.Fatalf("Enqueue(%s): %v", item.ID, err)
		}
	}
	shadows := nudgeShadows(beads.NudgesStore{Store: mem})
	for _, id := range []string{roll.ID, wait.ID} {
		if _, open, err := shadows.Find(id); err != nil || !open {
			t.Fatalf("shadow %s after Enqueue: open=%v err=%v, want an open shadow", id, open, err)
		}
	}
	before := opens
	if err := q.Rollback(roll, "managed wake failed"); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if opens != before+1 {
		t.Errorf("Rollback with the zero store opened %d stores, want one to pay its debt", opens-before)
	}
	if _, open, err := shadows.Find(roll.ID); err != nil || open {
		t.Errorf("shadow %s after a zero-store rollback: open=%v err=%v, want it closed", roll.ID, open, err)
	}
	before = opens
	if err := q.WithdrawQueuedWaitNudges([]string{wait.ID}); err != nil {
		t.Fatalf("WithdrawQueuedWaitNudges: %v", err)
	}
	if opens != before {
		t.Errorf("WithdrawQueuedWaitNudges with the zero store opened %d stores, want none", opens-before)
	}
	if _, open, err := shadows.Find(wait.ID); err != nil || !open {
		t.Errorf("shadow %s after a zero-store withdraw: open=%v err=%v, want it left open", wait.ID, open, err)
	}
	pending, inFlight, dead, err := q.ListForAgent("alpha", now)
	if err != nil {
		t.Fatalf("ListForAgent: %v", err)
	}
	if len(pending) != 0 || len(inFlight) != 0 || len(dead) != 1 || dead[0].ID != roll.ID {
		t.Errorf("queue after retire: pending=%d in-flight=%d dead=%v, want only n-roll dead", len(pending), len(inFlight), dead)
	}
}

// A directory sync failure after the rename commits the queue: the shadow bead
// stays, the warning is reported, and the wake still happens.
func TestEnqueueDirectorySyncFailureKeepsShadowAndWarns(t *testing.T) {
	h := newNQCharHarness(t)
	if err := enqueueQueuedNudgeWithStore(h.city, h.shadow(), h.item("n-1", "alpha", -time.Minute, queuedNudgeOptions{})); err != nil {
		t.Fatalf("first enqueue: %v", err)
	}
	dir := filepath.Dir(nudgequeue.StatePath(h.city))
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if f, err := os.Open(dir); err == nil {
		_ = f.Close()
		t.Skip("directory permissions are not enforced here (root)")
	}
	var logs bytes.Buffer
	prevLog := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prevLog) })
	pings := h.pings
	if err := enqueueQueuedNudgeWithStore(h.city, h.shadow(), h.item("n-2", "alpha", -time.Second, queuedNudgeOptions{})); err != nil {
		t.Fatalf("enqueue with unconfirmed directory sync: %v", err)
	}
	if !strings.Contains(logs.String(), "directory sync failed") {
		t.Errorf("logs = %q, want the directory sync warning", logs.String())
	}
	if h.pings != pings+1 {
		t.Errorf("wake pings = %d, want %d", h.pings, pings+1)
	}
	if _, ok, err := nudgeFrontDoor(h.shadow()).Find("n-2"); err != nil || !ok {
		t.Errorf("shadow n-2: ok=%v err=%v, want the shadow kept open", ok, err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	state := loadNudgeStateForTest(t, h.city)
	got := map[string]bool{}
	for _, item := range state.Pending {
		got[item.ID] = true
	}
	if !got["n-1"] || !got["n-2"] || len(state.Pending) != 2 {
		t.Fatalf("pending = %v, want n-1 and n-2", nqCharItems(state.Pending))
	}
}

// A corrupt queue is quarantined and its pending items are rebuilt from the
// open shadow beads, with no bead-store call under the queue lock.
func TestEnqueueRecoversCorruptQueueFromOpenShadows(t *testing.T) {
	h := newNQCharHarness(t)
	if err := enqueueQueuedNudgeWithStore(h.city, h.shadow(), h.item("n-1", "alpha", -time.Minute, queuedNudgeOptions{})); err != nil {
		t.Fatalf("seed enqueue: %v", err)
	}
	path := nudgequeue.StatePath(h.city)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cut := len(data) * 6 / 10
	torn := append(append([]byte{}, data[:cut]...), make([]byte, len(data)-cut)...)
	if err := os.WriteFile(path, torn, 0o644); err != nil {
		t.Fatal(err)
	}
	h.underLock = nil
	if err := enqueueQueuedNudgeWithStore(h.city, h.shadow(), h.item("n-2", "alpha", -time.Second, queuedNudgeOptions{})); err != nil {
		t.Fatalf("enqueue on corrupt queue: %v", err)
	}
	if len(h.underLock) != 0 {
		t.Fatalf("bead-store work while the queue lock was held: %v", h.underLock)
	}
	matches, err := filepath.Glob(path + ".corrupt-*")
	if err != nil || len(matches) != 1 {
		t.Fatalf("quarantined = %v, %v; want one file", matches, err)
	}
	kept, err := os.ReadFile(matches[0])
	if err != nil || !bytes.Equal(kept, torn) {
		t.Errorf("quarantined bytes differ from the corrupt file (err %v)", err)
	}
	state := loadNudgeStateForTest(t, h.city)
	got := map[string]bool{}
	for _, item := range state.Pending {
		got[item.ID] = true
		if item.BeadID == "" || item.Message == "" {
			t.Errorf("recovered item %s lost its shadow fields: %+v", item.ID, item)
		}
	}
	if !got["n-1"] || !got["n-2"] || len(state.Pending) != 2 {
		t.Fatalf("pending after recovery = %v, want n-1 and n-2", nqCharItems(state.Pending))
	}
	for _, id := range []string{"n-1", "n-2"} {
		requireShadowStateForTest(t, h, id, "queued")
	}
}

// Other queue verbs also treat a committed write whose directory sync failed as
// success: an ack still retires its item and settles its shadow.
func TestAckDirectorySyncFailureStillRetires(t *testing.T) {
	h := newNQCharHarness(t)
	enqueueAndClaimForTest(t, h, "n-1")
	dir := filepath.Dir(nudgequeue.StatePath(h.city))
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if f, err := os.Open(dir); err == nil {
		_ = f.Close()
		t.Skip("directory permissions are not enforced here (root)")
	}
	var logs bytes.Buffer
	prevLog := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prevLog) })
	if err := ackQueuedNudgesWithOutcome(h.city, []string{"n-1"}, "injected", "", "provider-nudge-return"); err != nil {
		t.Fatalf("ack with unconfirmed directory sync: %v", err)
	}
	if !strings.Contains(logs.String(), "directory sync failed") {
		t.Errorf("logs = %q, want the directory sync warning", logs.String())
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	state := loadNudgeStateForTest(t, h.city)
	if len(state.Pending) != 0 || len(state.InFlight) != 0 {
		t.Fatalf("ack left serving items: pending=%v in_flight=%v", nqCharItems(state.Pending), nqCharItems(state.InFlight))
	}
	requireShadowStateForTest(t, h, "n-1", "injected")
}

// When recovery already rebuilt the item this enqueue saved its shadow for,
// the enqueue still applies its own fields and supersedes older same-reference
// pending items.
func TestRecoveryEnqueueStillSupersedesOlderReference(t *testing.T) {
	h := newNQCharHarness(t)
	ref := &nudgeReference{Kind: "mail", ID: "m1"}
	if err := enqueueQueuedNudgeWithStore(h.city, h.shadow(), h.item("n-old", "alpha", -time.Minute, queuedNudgeOptions{Reference: ref})); err != nil {
		t.Fatalf("seed enqueue: %v", err)
	}
	path := nudgequeue.StatePath(h.city)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cut := len(data) * 6 / 10
	torn := append(append([]byte{}, data[:cut]...), make([]byte, len(data)-cut)...)
	if err := os.WriteFile(path, torn, 0o644); err != nil {
		t.Fatal(err)
	}
	fresh := h.item("n-new", "alpha", 0, queuedNudgeOptions{Reference: ref})
	if err := enqueueQueuedNudgeWithStore(h.city, h.shadow(), fresh); err != nil {
		t.Fatalf("enqueue on corrupt queue: %v", err)
	}
	state := loadNudgeStateForTest(t, h.city)
	if len(state.Pending) != 1 || state.Pending[0].ID != "n-new" {
		t.Fatalf("pending = %v, want only n-new", nqCharItems(state.Pending))
	}
	if !state.Pending[0].CreatedAt.Equal(fresh.CreatedAt) || !state.Pending[0].DeliverAfter.Equal(fresh.DeliverAfter) {
		t.Errorf("recovered enqueue used shadow timestamps: got %+v, want created %s deliver %s", state.Pending[0], fresh.CreatedAt, fresh.DeliverAfter)
	}
	if len(state.Dead) != 1 || state.Dead[0].ID != "n-old" || state.Dead[0].LastError != "superseded" {
		t.Fatalf("dead = %+v, want n-old superseded", state.Dead)
	}
}

// Recovery is at-least-once for any open shadow whose terminal shadow write had
// not settled, including an acked item whose debt was unpaid.
func TestRecoveryRequeuesUnpaidCommittedAck(t *testing.T) {
	h := newNQCharHarness(t)
	enqueueAndClaimForTest(t, h, "n-1")
	h.failWrites = true
	if err := ackQueuedNudgesWithOutcome(h.city, []string{"n-1"}, "injected", "", "provider-nudge-return"); err != nil {
		t.Fatalf("ack with failing shadow store: %v", err)
	}
	h.failWrites = false
	requireShadowStateForTest(t, h, "n-1", "queued")
	path := nudgequeue.StatePath(h.city)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cut := len(data) * 6 / 10
	torn := append(append([]byte{}, data[:cut]...), make([]byte, len(data)-cut)...)
	if err := os.WriteFile(path, torn, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := enqueueQueuedNudgeWithStore(h.city, h.shadow(), h.item("n-2", "alpha", 0, queuedNudgeOptions{})); err != nil {
		t.Fatalf("enqueue on corrupt queue: %v", err)
	}
	state := loadNudgeStateForTest(t, h.city)
	got := map[string]bool{}
	for _, item := range state.Pending {
		got[item.ID] = true
	}
	if !got["n-1"] || !got["n-2"] {
		t.Fatalf("pending after recovery = %v, want n-1 (unpaid ack shadow) and n-2", nqCharItems(state.Pending))
	}
}

// A shadow-store failure during recovery returns an error and leaves the
// corrupt queue for a later attempt, rather than committing an empty queue.
func TestEnqueueWithUnavailableShadowStoreLeavesCorruptQueue(t *testing.T) {
	h := newNQCharHarness(t)
	if err := enqueueQueuedNudgeWithStore(h.city, h.shadow(), h.item("n-1", "alpha", -time.Minute, queuedNudgeOptions{})); err != nil {
		t.Fatalf("seed enqueue: %v", err)
	}
	path := nudgequeue.StatePath(h.city)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cut := len(data) * 6 / 10
	torn := append(append([]byte{}, data[:cut]...), make([]byte, len(data)-cut)...)
	if err := os.WriteFile(path, torn, 0o644); err != nil {
		t.Fatal(err)
	}
	h.storeErr = errors.New("shadow store dial failed")
	err = enqueueQueuedNudgeWithStore(h.city, h.shadow(), h.item("n-2", "alpha", 0, queuedNudgeOptions{}))
	if err == nil {
		t.Fatal("enqueue with unavailable shadow store succeeded, want recovery error")
	}
	if !errors.Is(err, h.storeErr) || !strings.Contains(err.Error(), "parse nudge queue") {
		t.Errorf("recovery error = %v, want the store cause and the corrupt parse cause", err)
	}
	if kept, err := os.ReadFile(path); err != nil || !bytes.Equal(kept, torn) {
		t.Fatalf("corrupt state.json changed while recovery store was unavailable (err %v)", err)
	}
	if _, err := nudgequeue.LoadState(h.city); err == nil || !strings.Contains(err.Error(), "parse nudge queue") {
		t.Fatalf("LoadState after failed recovery = %v, want the parse error", err)
	}
	h.storeErr = nil
	if err := enqueueQueuedNudgeWithStore(h.city, h.shadow(), h.item("n-2", "alpha", 0, queuedNudgeOptions{})); err != nil {
		t.Fatalf("retry enqueue: %v", err)
	}
	state := loadNudgeStateForTest(t, h.city)
	got := map[string]bool{}
	for _, item := range state.Pending {
		got[item.ID] = true
	}
	if !got["n-1"] || !got["n-2"] || len(state.Pending) != 2 {
		t.Fatalf("pending after retry = %v, want n-1 and n-2", nqCharItems(state.Pending))
	}
}

// A city without a usable store takes the retry path on a corrupt queue: the
// recovery error is returned and the corrupt file stays for when a store opens.
func TestEnqueueCorruptQueueWithoutUsableStoreLeavesCorruptQueue(t *testing.T) {
	h := newNQCharHarness(t)
	path := nudgequeue.StatePath(h.city)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	torn := []byte("{not json\n")
	if err := os.WriteFile(path, torn, 0o644); err != nil {
		t.Fatal(err)
	}
	h.storeOff = true
	err := enqueueQueuedNudgeWithStore(h.city, beads.NudgesStore{}, h.item("n-1", "alpha", 0, queuedNudgeOptions{}))
	if err == nil || !strings.Contains(err.Error(), "opener returned no store") {
		t.Fatalf("enqueue without a usable store = %v, want the no-store recovery error", err)
	}
	if kept, readErr := os.ReadFile(path); readErr != nil || !bytes.Equal(kept, torn) {
		t.Fatalf("corrupt state.json changed without a usable store (err %v)", readErr)
	}
	h.storeOff = false
	if err := enqueueQueuedNudgeWithStore(h.city, beads.NudgesStore{}, h.item("n-1", "alpha", 0, queuedNudgeOptions{})); err != nil {
		t.Fatalf("retry in a city with a store: %v", err)
	}
	state := loadNudgeStateForTest(t, h.city)
	if len(state.Pending) != 1 || state.Pending[0].ID != "n-1" {
		t.Fatalf("pending after retry = %v, want n-1", nqCharItems(state.Pending))
	}
}
