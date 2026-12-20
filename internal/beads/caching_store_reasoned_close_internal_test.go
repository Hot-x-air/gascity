package beads

import "testing"

type reasonedCloseRecordingStore struct {
	Store
	reasonCalls  int
	closeAllCall int
}

func (s *reasonedCloseRecordingStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	s.closeAllCall++
	return s.Store.CloseAll(ids, metadata)
}

func (s *reasonedCloseRecordingStore) CloseAllWithReason(ids []string, reason string) (int, error) {
	s.reasonCalls++
	return s.Store.CloseAll(ids, map[string]string{"close_reason": reason})
}

func TestCachingStoreCloseAllWithReasonUsesReasonedBackingWrite(t *testing.T) {
	t.Parallel()

	backing := &reasonedCloseRecordingStore{Store: NewMemStore()}
	bead, err := backing.Create(Bead{Title: "done"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	cache := NewCachingStoreForTest(backing, nil)

	closed, err := cache.CloseAllWithReason([]string{bead.ID}, "batch done")
	if err != nil {
		t.Fatalf("CloseAllWithReason: %v", err)
	}
	if closed != 1 {
		t.Fatalf("closed = %d, want 1", closed)
	}
	if backing.reasonCalls != 1 || backing.closeAllCall != 0 {
		t.Fatalf("reason calls = %d, CloseAll calls = %d; want 1 and 0", backing.reasonCalls, backing.closeAllCall)
	}
	got, err := cache.Get(bead.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != "closed" || got.Metadata["close_reason"] != "batch done" {
		t.Fatalf("bead = %+v, want closed with close_reason", got)
	}
}

func TestCachingStoreCloseAllWithReasonFallsBackToSingleMetadataCloseAll(t *testing.T) {
	t.Parallel()

	backing := NewMemStore()
	bead, err := backing.Create(Bead{Title: "done"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	cache := NewCachingStoreForTest(backing, nil)

	closed, err := cache.CloseAllWithReason([]string{bead.ID}, "batch done")
	if err != nil {
		t.Fatalf("CloseAllWithReason: %v", err)
	}
	if closed != 1 {
		t.Fatalf("closed = %d, want 1", closed)
	}
	got, err := cache.Get(bead.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != "closed" || got.Metadata["close_reason"] != "batch done" {
		t.Fatalf("bead = %+v, want closed with close_reason", got)
	}
}
