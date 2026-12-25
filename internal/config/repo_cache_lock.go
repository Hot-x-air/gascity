package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const repoCacheLockName = ".packman-cache.lock"

// ErrRepoCacheBusy reports that another process holds a conflicting repo-cache
// lock. Only a non-blocking acquisition returns it; the rest wait instead.
var ErrRepoCacheBusy = errors.New("repo cache is busy")

// errRepoCacheLockMissing reports that an existingOnly acquisition found a
// cache root without a lock file.
var errRepoCacheLockMissing = errors.New("repo cache lock file does not exist")

// repoCacheLockOptions selects which repo-cache lock an acquisition takes and
// how it behaves under contention.
type repoCacheLockOptions struct {
	mode        int
	createRoot  bool
	nonBlocking bool
	// existingOnly opens the lock file read-only and never creates it.
	existingOnly bool
}

// WithRepoCacheReadLock runs fn while holding the shared repo-cache lock if
// the cache root exists. It never creates the root, but it does create a missing
// lock file; use WithRepoCacheObserverLock where the cache must not be written.
func WithRepoCacheReadLock(root string, fn func() error) error {
	return withRepoCacheLock(root, repoCacheLockOptions{mode: repoCacheLockShared}, fn)
}

// WithRepoCacheObserverLock runs fn while holding the shared repo-cache lock
// without writing to the cache, so it also works on a read-only one.
//
// A cache without a lock file has had no locking writer yet, so fn runs
// unlocked. If a writer created the lock file in the meantime, fn runs again
// under the lock and only that run counts: fn must be safe to run twice and
// must not carry results over from an earlier run.
func WithRepoCacheObserverLock(root string, fn func() error) error {
	opts := repoCacheLockOptions{mode: repoCacheLockShared, existingOnly: true}
	if err := withRepoCacheLock(root, opts, fn); !errors.Is(err, errRepoCacheLockMissing) {
		return err
	}
	unlockedErr := fn()
	if err := withRepoCacheLock(root, opts, fn); !errors.Is(err, errRepoCacheLockMissing) {
		return err
	}
	return unlockedErr
}

// TryWithRepoCacheReadLock runs fn while holding the shared repo-cache lock,
// returning ErrRepoCacheBusy immediately instead of waiting when another
// process holds the lock exclusively.
//
// Use this only where a missed result is acceptable and a stall is not, such
// as command discovery or shell completion: a single cache write holds the
// exclusive lock for as long as its network clone takes, and every blocking
// reader on the machine queues behind it. Callers whose answer must be
// correct — installers, prune, bootstrap, skills materialization — keep using
// WithRepoCacheReadLock and wait.
func TryWithRepoCacheReadLock(root string, fn func() error) error {
	return withRepoCacheLock(root, repoCacheLockOptions{mode: repoCacheLockShared, nonBlocking: true}, fn)
}

// WithRepoCacheWriteLock runs fn while holding the exclusive repo-cache lock,
// waiting for whoever holds it. Callers whose answer must be correct —
// installers, prune, bootstrap — want this.
func WithRepoCacheWriteLock(root string, fn func() (string, error)) (string, error) {
	return withRepoCacheWriteLock(root, false, fn)
}

// withRepoCacheWriteLock runs fn under the exclusive repo-cache lock. With
// nonBlocking it returns ErrRepoCacheBusy immediately rather than waiting for
// a writer that may be doing a network clone: cache repair reached from an
// advisory load is better skipped than waited on, and the next authoritative
// command repairs it.
func withRepoCacheWriteLock(root string, nonBlocking bool, fn func() (string, error)) (string, error) {
	var result string
	err := withRepoCacheLock(root, repoCacheLockOptions{
		mode:        repoCacheLockExclusive,
		createRoot:  true,
		nonBlocking: nonBlocking,
	}, func() error {
		var fnErr error
		result, fnErr = fn()
		return fnErr
	})
	return result, err
}

func withRepoCacheReadLockForPath(path string, nonBlocking bool, fn func() error) error {
	root, ok := repoCacheRootForPath(path)
	if !ok {
		return fn()
	}
	if nonBlocking {
		return TryWithRepoCacheReadLock(root, fn)
	}
	return WithRepoCacheReadLock(root, fn)
}

func repoCacheRootForPath(path string) (string, bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	for _, root := range repoCacheRootCandidates() {
		if pathWithinDir(abs, root) {
			return root, true
		}
	}
	return "", false
}

func repoCacheRootCandidates() []string {
	var roots []string
	add := func(root string) {
		if root == "" {
			return
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			abs = root
		}
		for _, existing := range roots {
			if existing == abs {
				return
			}
		}
		roots = append(roots, abs)
	}
	if gcHome := ImplicitGCHome(); gcHome != "" {
		add(filepath.Join(gcHome, "cache", "repos"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		add(filepath.Join(home, ".gc", "cache", "repos"))
	}
	return roots
}

func pathWithinDir(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (!filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}
