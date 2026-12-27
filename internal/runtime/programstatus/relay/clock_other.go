//go:build !linux && !darwin

package relay

import (
	"errors"
	"time"
)

// threadCPUTime is unavailable on this platform; the relay's budget tests run
// only on linux and darwin.
func threadCPUTime() (time.Duration, error) {
	return 0, errors.New("relay: thread CPU clock unavailable on this platform")
}
