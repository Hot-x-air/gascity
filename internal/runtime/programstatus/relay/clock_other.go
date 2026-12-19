//go:build !linux && !darwin

package relay

import "time"

// threadCPUTime is unavailable on this platform; the relay's budget tests run
// only on linux and darwin.
func threadCPUTime() time.Duration { return 0 }
