//go:build !windows

package gocan

import "time"

type captureClock struct {
	origin time.Time
}

func captureWallTime() time.Time { return time.Now() }

func newCaptureClock() captureClock {
	return captureClock{origin: captureWallTime()}
}

func (clock captureClock) timestamp() int64 {
	return clock.origin.UnixNano() + time.Since(clock.origin).Nanoseconds()
}
