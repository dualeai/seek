package main

import (
	"math"

	"golang.org/x/sys/unix"
)

// hostPhysicalMemory returns the host's physical memory in bytes, or zero when
// the system does not report it. It is one sysctl call, so process start stays
// fast.
func hostPhysicalMemory() int64 {
	size, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0
	}
	return int64(size)
}

// hostThreadLimit is the most threads that macOS gives one process
// (kern.num_taskthreads), or math.MaxUint64 when the sysctl gives no value.
// Past it a thread start fails, and the Go runtime stops the process.
func hostThreadLimit() uint64 {
	if n, err := unix.SysctlUint32("kern.num_taskthreads"); err == nil && n > 0 {
		return uint64(n)
	}
	return math.MaxUint64
}
