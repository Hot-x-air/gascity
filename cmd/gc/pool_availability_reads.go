package main

import (
	"log"
	"sync"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
)

// poolAvailability is what the session stores answered to one availability
// read: the open rows of every census leg, and the primary store's rows,
// closed ones included.
type poolAvailability struct {
	open     []session.Info
	err      error
	sessions beads.SessionStore
}

// poolAvailabilityReads shares availability reads between the guarded creates
// of one build, or of one v2 create pass. A create asks while it holds its identifier locks, and only a
// read that starts after it asked answers it, so the proof is as current as a
// read of its own. One read runs at a time and every create that asks
// meanwhile shares the next one: creates that ask together cost at most two
// reads, however many they are. In a longer wave a finished create's
// successor asks during the next read and waits for the one after, so with n
// creates at a time every two reads serve n of them. A nil
// *poolAvailabilityReads shares nothing.
type poolAvailabilityReads struct {
	mu     sync.Mutex
	next   *poolAvailabilityRead // not started; a create may still join it
	latest *poolAvailabilityRead // the last one queued
}

type poolAvailabilityRead struct {
	done   chan struct{}
	result poolAvailability
}

// get returns the result of a read that starts after this call.
func (r *poolAvailabilityReads) get(read func() poolAvailability) poolAvailability {
	if r == nil {
		return read()
	}
	r.mu.Lock()
	if joined := r.next; joined != nil {
		r.mu.Unlock()
		<-joined.done
		return joined.result
	}
	mine, previous := &poolAvailabilityRead{done: make(chan struct{})}, r.latest
	r.next, r.latest = mine, mine
	r.mu.Unlock()

	if previous != nil {
		<-previous.done
	}
	r.mu.Lock()
	r.next = nil // it starts now, so a later create needs a later read
	r.mu.Unlock()
	func() {
		// A panic answers the creates that joined with an error too.
		defer recoverLeg(&mine.result.err, "pool availability read", log.Writer())
		mine.result = read()
	}()
	close(mine.done)
	return mine.result
}

// readAvailability reads the complete census live, then the primary store's
// session rows. The caller holds the create's identifier locks.
func (v poolCreateView) readAvailability() poolAvailability {
	open, err := collectAllOpenSessionAvailabilityInfos(v.cityPath, v.city, v.store, v.rigStores, v.suspendedRigPaths)
	if err != nil {
		return poolAvailability{err: err}
	}
	return poolAvailability{open: open, sessions: sessionFrontDoor(v.store).ReadAvailabilityRows()}
}
