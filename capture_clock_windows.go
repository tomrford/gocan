package gocan

import (
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The counter frequency is fixed at boot. Both queries always succeed on
// supported Windows versions.
var (
	captureKernel    = windows.NewLazySystemDLL("kernel32.dll")
	captureCounter   = captureKernel.NewProc("QueryPerformanceCounter").Addr()
	captureFrequency = performanceValue(captureKernel.NewProc("QueryPerformanceFrequency").Addr())
)

func performanceValue(proc uintptr) int64 {
	var value int64
	syscall.SyscallN(proc, uintptr(unsafe.Pointer(&value)))
	return value
}

type captureClock struct {
	origin time.Time
	start  int64
}

// Go's wall and monotonic readings on Windows can both advance in timer
// ticks. Sample precise UTC once, then use only the performance counter.
func captureWallTime() time.Time {
	var ft windows.Filetime
	windows.GetSystemTimePreciseAsFileTime(&ft)
	return time.Unix(0, ft.Nanoseconds()).UTC()
}

func newCaptureClock() captureClock {
	return captureClock{origin: captureWallTime(), start: performanceValue(captureCounter)}
}

func (clock captureClock) timestamp() int64 {
	ticks := performanceValue(captureCounter) - clock.start
	// Split off whole seconds before multiplying to avoid overflow on long captures.
	seconds, remainder := ticks/captureFrequency, ticks%captureFrequency
	return clock.origin.UnixNano() + seconds*1e9 + remainder*1e9/captureFrequency
}
