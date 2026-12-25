package nudgequeue

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/fsys"
)

// recordingFS is OSFS that notes the order of the calls that decide durability.
type recordingFS struct {
	fsys.OSFS
	calls *[]string
}

func (r recordingFS) Rename(oldpath, newpath string) error {
	*r.calls = append(*r.calls, "Rename "+filepath.Base(newpath))
	return r.OSFS.Rename(oldpath, newpath)
}

func (r recordingFS) SyncFile(name string) error {
	*r.calls = append(*r.calls, "SyncFile "+filepath.Base(name))
	return r.OSFS.SyncFile(name)
}

func (r recordingFS) SyncDir(name string) error {
	*r.calls = append(*r.calls, "SyncDir "+filepath.Base(name))
	return r.OSFS.SyncDir(name)
}

// The queue write must sync the temp file before the rename and the directory
// after it: a rename alone survived an unclean stop with a NUL-filled tail
// (gc-k0e8rb).
func TestWithState_WritesDurably(t *testing.T) {
	var calls []string
	prev := stateFS
	stateFS = recordingFS{calls: &calls}
	t.Cleanup(func() { stateFS = prev })

	cityPath := t.TempDir()
	if err := WithState(cityPath, func(s *State) error {
		s.Pending = append(s.Pending, Item{ID: "n1", Agent: "mayor"})
		return nil
	}); err != nil {
		t.Fatalf("WithState: %v", err)
	}
	if len(calls) != 3 ||
		!strings.HasPrefix(calls[0], "SyncFile state.json.tmp.") ||
		calls[1] != "Rename state.json" ||
		calls[2] != "SyncDir nudges" {
		t.Fatalf("calls = %v, want SyncFile <temp>, Rename state.json, SyncDir nudges", calls)
	}
	state, err := LoadState(cityPath)
	if err != nil || len(state.Pending) != 1 {
		t.Fatalf("LoadState = %+v, %v", state, err)
	}
}

// A failed sync of the temp file fails the write and leaves the old queue.
func TestWithState_SyncFailureKeepsTheOldQueue(t *testing.T) {
	cityPath := t.TempDir()
	if err := WithState(cityPath, func(s *State) error {
		s.Pending = append(s.Pending, Item{ID: "old"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	prev := stateFS
	stateFS = failingSyncFS{}
	t.Cleanup(func() { stateFS = prev })
	err := WithState(cityPath, func(s *State) error {
		s.Pending = append(s.Pending, Item{ID: "new"})
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "disk on fire") {
		t.Fatalf("err = %v, want the sync failure", err)
	}
	stateFS = prev
	state, loadErr := LoadState(cityPath)
	if loadErr != nil || len(state.Pending) != 1 || state.Pending[0].ID != "old" {
		t.Fatalf("queue after failed write = %+v, %v; want the old queue", state, loadErr)
	}
}

type failingSyncFS struct{ fsys.OSFS }

func (failingSyncFS) SyncFile(string) error { return errors.New("disk on fire") }

func seedQueue(t *testing.T, cityPath string, ids ...string) []byte {
	t.Helper()
	if err := WithState(cityPath, func(s *State) error {
		for _, id := range ids {
			s.Pending = append(s.Pending, Item{
				ID: id, Agent: "mayor", Message: "m " + id,
				CreatedAt: time.Unix(1_800_000_000, 0).UTC(),
			})
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	data, err := os.ReadFile(StatePath(cityPath))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func quarantined(t *testing.T, cityPath string) []string {
	t.Helper()
	matches, err := filepath.Glob(StatePath(cityPath) + ".corrupt-*")
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// The 14 Dec outage: the tail of state.json was zero-filled and every nudge
// failed until a human rewrote the file. A queue followed by NUL padding lost
// nothing and is simply read.
func TestLoadState_AcceptsACompleteQueueFollowedByNULPadding(t *testing.T) {
	cityPath := t.TempDir()
	data := seedQueue(t, cityPath, "a", "b")
	padded := append(append([]byte{}, data...), make([]byte, 14367)...)
	if err := os.WriteFile(StatePath(cityPath), padded, 0o644); err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(cityPath)
	if err != nil || len(state.Pending) != 2 {
		t.Fatalf("LoadState = %+v, %v; want both items", state, err)
	}
	if err := WithState(cityPath, func(s *State) error {
		s.Pending = append(s.Pending, Item{ID: "c", Agent: "mayor"})
		return nil
	}); err != nil {
		t.Fatalf("WithState on a padded queue: %v", err)
	}
	if got := quarantined(t, cityPath); len(got) != 0 {
		t.Errorf("quarantined an intact queue: %v", got)
	}
	healed, _ := os.ReadFile(StatePath(cityPath))
	if bytes.IndexByte(healed, 0) >= 0 {
		t.Error("the write left NUL bytes in state.json")
	}
	if state, err := LoadState(cityPath); err != nil || len(state.Pending) != 3 {
		t.Fatalf("after write: %+v, %v", state, err)
	}
}

// Zero-filled in the middle of the document, the queue cannot be read. A
// read-only caller still gets the parse error, but the next write quarantines
// the bytes, starts an empty queue and logs the loss instead of refusing every
// nudge.
func TestWithState_QuarantinesAnUnreadableQueueAndStartsEmpty(t *testing.T) {
	cityPath := t.TempDir()
	data := seedQueue(t, cityPath, "a", "b", "c")
	cut := len(data) * 6 / 10
	torn := append(append([]byte{}, data[:cut]...), make([]byte, len(data)-cut)...)
	if err := os.WriteFile(StatePath(cityPath), torn, 0o644); err != nil {
		t.Fatal(err)
	}
	logs := captureLog(t)

	_, err := LoadState(cityPath)
	if err == nil || !strings.Contains(err.Error(), "parse nudge queue") {
		t.Fatalf("LoadState err = %v, want the parse error", err)
	}
	if got := quarantined(t, cityPath); len(got) != 0 {
		t.Fatalf("a read-only load moved the file: %v", got)
	}

	var seen int
	if err := WithState(cityPath, func(s *State) error {
		seen = len(s.Pending)
		s.Pending = append(s.Pending, Item{ID: "fresh", Agent: "mayor"})
		return nil
	}); err != nil {
		t.Fatalf("WithState on a corrupt queue: %v", err)
	}
	if seen != 0 {
		t.Errorf("fn saw %d pending items, want an empty queue", seen)
	}
	got := quarantined(t, cityPath)
	if len(got) != 1 {
		t.Fatalf("quarantined = %v, want one file", got)
	}
	kept, err := os.ReadFile(got[0])
	if err != nil || !bytes.Equal(kept, torn) {
		t.Errorf("quarantined bytes differ from the corrupt file (err %v)", err)
	}
	state, err := LoadState(cityPath)
	if err != nil || len(state.Pending) != 1 || state.Pending[0].ID != "fresh" {
		t.Fatalf("queue after recovery = %+v, %v", state, err)
	}
	for _, want := range []string{"ERROR", "unreadable", filepath.Base(got[0]), "not delivered automatically"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log %q lacks %q", logs.String(), want)
		}
	}
}

// Quarantining twice in one second keeps both files and the newest few only.
func TestQuarantine_KeepsDistinctFilesAndPrunesTheOldest(t *testing.T) {
	cityPath := t.TempDir()
	seedQueue(t, cityPath, "a")
	captureLog(t)
	for i := 0; i < maxQuarantinedStates+3; i++ {
		if err := os.WriteFile(StatePath(cityPath), []byte(fmt.Sprintf("{corrupt %d", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := WithState(cityPath, func(*State) error { return nil }); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
	}
	got := quarantined(t, cityPath)
	if len(got) != maxQuarantinedStates {
		t.Fatalf("kept %d quarantined files, want %d: %v", len(got), maxQuarantinedStates, got)
	}
	var newest bool
	for _, path := range got {
		data, _ := os.ReadFile(path)
		if strings.Contains(string(data), fmt.Sprintf("corrupt %d", maxQuarantinedStates+2)) {
			newest = true
		}
	}
	if !newest {
		t.Error("the newest corrupt file was pruned")
	}
}

// Recovery rebuilds pending items from open shadows, keeping the delivery
// fields the shadow carries and skipping closed, terminal and unnamed beads.
func TestItemsFromOpenShadowsRebuildsPending(t *testing.T) {
	created := time.Unix(1_800_000_000, 0).UTC()
	deliver := created.Add(time.Minute)
	expires := created.Add(time.Hour)
	ref := &Reference{Kind: "bead", ID: "b-1"}
	got := ItemsFromOpenShadows([]NudgeShadow{
		{
			ID: "n-1", BeadID: "gc-1", Open: true, State: "queued",
			Agent: "mayor", SessionID: "s-1", ContinuationEpoch: "e-1",
			Source: SourceSubmit, Message: "hello", Reference: ref,
			CreatedAt: created, DeliverAfter: deliver, ExpiresAt: expires,
		},
		{ID: "closed", BeadID: "gc-2", Open: false, State: "queued"},
		{ID: "terminal", BeadID: "gc-3", Open: true, State: "injected"},
		{ID: "", BeadID: "gc-4", Open: true, State: "queued"},
	})
	if len(got) != 1 {
		t.Fatalf("recovered %d items, want 1: %+v", len(got), got)
	}
	item := got[0]
	if item.ID != "n-1" || item.BeadID != "gc-1" || item.Agent != "mayor" ||
		item.SessionID != "s-1" || item.ContinuationEpoch != "e-1" ||
		item.Source != SourceSubmit || item.Message != "hello" || item.Reference == nil ||
		item.Reference.Kind != "bead" || item.Reference.ID != "b-1" ||
		!item.DeliverAfter.Equal(deliver) || !item.ExpiresAt.Equal(expires) {
		t.Fatalf("recovered item = %+v", item)
	}
}

// A failed write after recovery leaves the corrupt file in place, so a later
// attempt still recovers the pending items instead of treating the queue as
// absent and empty.
func TestCorruptRecoveryKeepsCorruptFileUntilWriteSucceeds(t *testing.T) {
	cityPath := t.TempDir()
	data := seedQueue(t, cityPath, "old")
	cut := len(data) * 6 / 10
	torn := append(append([]byte{}, data[:cut]...), make([]byte, len(data)-cut)...)
	if err := os.WriteFile(StatePath(cityPath), torn, 0o644); err != nil {
		t.Fatal(err)
	}
	prevRecovery := corruptRecovery.Load()
	SetCorruptRecovery(func(string) (*State, error) {
		return &State{Pending: []Item{{ID: "recovered", Agent: "mayor"}}}, nil
	})
	t.Cleanup(func() { corruptRecovery.Store(prevRecovery) })
	prevFS := stateFS
	stateFS = failingSyncFS{}
	t.Cleanup(func() { stateFS = prevFS })
	captureLog(t)
	if err := WithState(cityPath, func(s *State) error {
		s.Pending = append(s.Pending, Item{ID: "new", Agent: "mayor"})
		return nil
	}); err == nil {
		t.Fatal("WithState write after recovery succeeded, want the sync failure")
	}
	stateFS = prevFS
	if _, err := LoadState(cityPath); err == nil || !strings.Contains(err.Error(), "parse nudge queue") {
		t.Fatalf("LoadState after failed recovery = %v, want the parse error; the corrupt file was moved away", err)
	}
	if err := WithState(cityPath, func(s *State) error {
		s.Pending = append(s.Pending, Item{ID: "new", Agent: "mayor"})
		return nil
	}); err != nil {
		t.Fatalf("retry WithState: %v", err)
	}
	state, err := LoadState(cityPath)
	if err != nil {
		t.Fatalf("LoadState after retry: %v", err)
	}
	got := map[string]bool{}
	for _, item := range state.Pending {
		got[item.ID] = true
	}
	if !got["recovered"] || !got["new"] || len(state.Pending) != 2 {
		t.Fatalf("pending after retry = %+v, want recovered and new", state.Pending)
	}
}

// A recovery hook failure leaves the corrupt queue in place for the next
// attempt instead of committing an empty queue over it.
func TestCorruptRecoveryHookFailureLeavesCorruptFile(t *testing.T) {
	cityPath := t.TempDir()
	data := seedQueue(t, cityPath, "old")
	cut := len(data) * 6 / 10
	torn := append(append([]byte{}, data[:cut]...), make([]byte, len(data)-cut)...)
	if err := os.WriteFile(StatePath(cityPath), torn, 0o644); err != nil {
		t.Fatal(err)
	}
	prevRecovery := corruptRecovery.Load()
	t.Cleanup(func() { corruptRecovery.Store(prevRecovery) })
	boom := errors.New("shadow store unavailable")
	SetCorruptRecovery(func(string) (*State, error) { return nil, boom })
	captureLog(t)
	if err := WithState(cityPath, func(s *State) error {
		s.Pending = append(s.Pending, Item{ID: "new", Agent: "mayor"})
		return nil
	}); !errors.Is(err, boom) || !strings.Contains(err.Error(), "parse nudge queue") {
		t.Fatalf("WithState error = %v, want %v and the corrupt parse cause", err, boom)
	}
	if got := quarantined(t, cityPath); len(got) != 0 {
		t.Fatalf("quarantined while recovery hook failed: %v", got)
	}
	kept, err := os.ReadFile(StatePath(cityPath))
	if err != nil || !bytes.Equal(kept, torn) {
		t.Fatalf("corrupt state.json changed after hook failure (err %v)", err)
	}
	SetCorruptRecovery(func(string) (*State, error) {
		return &State{Pending: []Item{{ID: "recovered", Agent: "mayor"}}}, nil
	})
	if err := WithState(cityPath, func(s *State) error {
		s.Pending = append(s.Pending, Item{ID: "new", Agent: "mayor"})
		return nil
	}); err != nil {
		t.Fatalf("retry WithState: %v", err)
	}
	state, err := LoadState(cityPath)
	if err != nil {
		t.Fatalf("LoadState after retry: %v", err)
	}
	got := map[string]bool{}
	for _, item := range state.Pending {
		got[item.ID] = true
	}
	if !got["recovered"] || !got["new"] || len(state.Pending) != 2 {
		t.Fatalf("pending after retry = %+v, want recovered and new", state.Pending)
	}
}

// A queue file that cannot be moved aside is still an error: nothing is lost.
func TestWithState_QuarantineFailureReturnsAnError(t *testing.T) {
	cityPath := t.TempDir()
	seedQueue(t, cityPath, "a")
	if err := os.WriteFile(StatePath(cityPath), []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	captureLog(t)
	dir := filepath.Dir(StatePath(cityPath))
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if f, err := os.OpenFile(filepath.Join(dir, "probe"), os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		_ = f.Close()
		t.Skip("directory permissions are not enforced here (root)")
	}
	err := WithState(cityPath, func(*State) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "quarantine nudge queue") {
		t.Fatalf("err = %v, want a quarantine failure", err)
	}
}
