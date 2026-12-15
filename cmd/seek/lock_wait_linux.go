package main

import (
	"context"
	"errors"
	"os"
	"syscall"
)

// kernelLockWait blocks in flock(2) in its own goroutine. A signal does not end
// a blocked flock: Go installs its handlers with SA_RESTART. So when wait ends
// it returns at once and leaves the goroutine in the kernel. When that call
// returns, a cleanup goroutine releases a lock that it got and closes f. Linux
// wakes every shared waiter that a release frees, and one exclusive waiter at a
// time.
func kernelLockWait(wait context.Context, f *os.File, mode lockMode) error {
	done := make(chan error, 1)
	go func() {
		err := syscall.Flock(int(f.Fd()), int(mode))
		for errors.Is(err, syscall.EINTR) {
			err = syscall.Flock(int(f.Fd()), int(mode))
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			_ = f.Close()
		}
		return err
	case <-wait.Done():
	}
	go func() { // the wait owns f: a late lock is released at once
		if <-done == nil {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		}
		_ = f.Close()
	}()
	return context.Cause(wait)
}
