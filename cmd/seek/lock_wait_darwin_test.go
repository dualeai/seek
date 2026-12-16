package main

import (
	"testing"
	"time"
)

// noKernelWaitSafetyWake sets the safety wake of the kqueue wait to one hour
// for the test, so only a release event can end a wait.
func noKernelWaitSafetyWake(t *testing.T) {
	t.Helper()
	old := kernelLockWaitSafety
	kernelLockWaitSafety = time.Hour
	t.Cleanup(func() { kernelLockWaitSafety = old })
}
