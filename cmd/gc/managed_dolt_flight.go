package main

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// managedDoltFlightWindow is the longest a caller waits for the managed-Dolt
// preflight (the provider health ladder and, when it finds Dolt down, the
// recover) before it moves on and leaves the recover running. The window runs
// from the flight's start, not from each caller's arrival.
const managedDoltFlightWindow = 30 * time.Second

// managedDoltFlights holds the preflight flight that is running for a city,
// keyed by normalizePathForCompare(cityPath). It is process-wide rather than a
// CityRuntime field so that code holding only a cityPath can join or read it.
var managedDoltFlights sync.Map // normalized cityPath → *managedDoltFlight

// managedDoltFlight is one run of the managed-Dolt preflight. It runs on a
// goroutine of its own, under the context of the caller that started it, so a
// caller that stops waiting for it leaves it running. At most one runs per
// city.
type managedDoltFlight struct {
	started time.Time
	done    chan struct{} // closed once the flight has ended and left the registry
	err     error         // what the flight function returned; set before done closes

	// cancel stops the flight's work early, independent of the context of the
	// caller that started it. A shutdown uses it to end a recover before the
	// bead provider — and with it the city's Dolt — is retired. It is set
	// before the flight is published in the registry, so a concurrent joiner
	// can call it without a nil check.
	cancel context.CancelFunc

	// expiryLogged records that a caller has already logged this flight outliving
	// managedDoltFlightWindow, so one slow recover is one line, not one per caller.
	expiryLogged atomic.Bool
}

// joinOrStartManagedDoltFlight returns the flight running for cityPath,
// starting one that calls run under ctx when none is. A caller that joins a
// running flight does not change the context it runs under. No lock is held
// while run executes, so run may itself consult the registry. The flight has
// left the registry before anyone can see it end, so the next call after that
// starts a fresh one.
func joinOrStartManagedDoltFlight(ctx context.Context, cityPath string, run func(context.Context) error) *managedDoltFlight {
	key := normalizePathForCompare(cityPath)
	// The flight runs under a context derived from the starter's, so the
	// starter's lifetime still governs it (shutdown cancels it, as before) and
	// cancelManagedDoltFlight can end it from outside a caller's wait.
	flightCtx, cancel := context.WithCancel(ctx)
	flight := &managedDoltFlight{started: time.Now(), done: make(chan struct{}), cancel: cancel}
	if running, loaded := managedDoltFlights.LoadOrStore(key, flight); loaded {
		// This caller lost the race and joined a flight that already exists;
		// release the context it created and let the running flight's own
		// context govern the work.
		cancel()
		return running.(*managedDoltFlight)
	}
	go func() {
		defer func() {
			cancel()
			managedDoltFlights.CompareAndDelete(key, flight)
			close(flight.done)
		}()
		flight.err = run(flightCtx)
	}()
	return flight
}

// cancelManagedDoltFlight stops the managed-Dolt preflight running for
// cityPath, if any, and returns the channel that closes once the flight has
// ended and left the registry. A nil channel means no flight was running. It
// never starts a flight.
func cancelManagedDoltFlight(cityPath string) <-chan struct{} {
	running, ok := managedDoltFlights.Load(normalizePathForCompare(cityPath))
	if !ok {
		return nil
	}
	flight := running.(*managedDoltFlight)
	flight.cancel()
	return flight.done
}

// awaitManagedDoltFlightBeforeShutdown cancels the managed-Dolt preflight
// running for cityPath and waits up to timeout for it to end, reporting whether
// it did.
//
// A city's preflight runs as a flight on a goroutine of its own, and a stop
// retires the bead provider — and with it the city's Dolt — once the city
// runtime has exited. Canceling the flight stops the provider op it is running,
// but the goroutine can still be winding down, and a recover that had already
// spawned a managed Dolt leaves it running under the scope watchdog, which is
// detached from its parent by design. Stopping the provider while that
// goroutine is live therefore retires a store the flight then restarts behind
// the stop's back: the server outlives the city stop that was supposed to end
// it. Waiting for the flight to end first makes the provider stop the last word
// on that city's Dolt. A recover killed after it started the watchdog but
// before the watchdog started Dolt leaves the stop nothing to find yet; the
// watchdog refuses that start (managedDoltScopeWatchdogStarterGone).
func awaitManagedDoltFlightBeforeShutdown(cityPath string, timeout time.Duration) bool {
	done := cancelManagedDoltFlight(cityPath)
	if done == nil {
		return true
	}
	if timeout <= 0 {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// wait blocks until the flight ends or ctx does. It reports finished with the
// error the flight ended with, or (false, nil) when ctx ended first; the flight
// keeps running either way.
func (f *managedDoltFlight) wait(ctx context.Context) (finished bool, err error) {
	select {
	case <-f.done:
		return true, f.err
	case <-ctx.Done():
	}
	// Both may be ready at once; a flight that has ended reports as ended.
	select {
	case <-f.done:
		return true, f.err
	default:
		return false, nil
	}
}

// managedDoltFlightStartedAt reports when the flight running for cityPath
// started. It never blocks and never starts a flight; ok is false when none is
// running.
func managedDoltFlightStartedAt(cityPath string) (started time.Time, ok bool) {
	running, ok := managedDoltFlights.Load(normalizePathForCompare(cityPath))
	if !ok {
		return time.Time{}, false
	}
	return running.(*managedDoltFlight).started, true
}
