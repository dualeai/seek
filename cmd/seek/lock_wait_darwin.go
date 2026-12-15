package main

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// kernelLockWaitSafety bounds one kevent call, so an event that the kernel
// did not post costs one more try per second, not a wait until Ctrl-C. It is
// a wake, not a time limit: the wait goes on after it. It is a variable only
// so that a test can prove that the release event alone ends a wait.
var kernelLockWaitSafety = time.Second

// kernelLockWait waits on a kqueue for NOTE_FUNLOCK on f's file and tries the
// lock again after each event. XNU posts the event at each flock release of
// the file, also the release at the holder's exit. A blocking flock would
// wake one waiter per release (lf_wakelock, F_WAKE1_SAFE), so the readers
// that wait for a publish would run one after another. The register comes
// before the try, so no release between them is lost. When wait ends, a
// helper triggers the EVFILT_USER event of the same queue; the wait then
// returns and leaves nothing behind. On error it closes f.
func kernelLockWait(wait context.Context, f *os.File, mode lockMode) (err error) {
	defer func() {
		if err != nil {
			_ = f.Close()
		}
	}()
	fd := int(f.Fd())
	kq, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(kq) }()
	changes := make([]unix.Kevent_t, 2)
	unix.SetKevent(&changes[0], fd, unix.EVFILT_VNODE, unix.EV_ADD|unix.EV_CLEAR)
	changes[0].Fflags = unix.NOTE_FUNLOCK
	unix.SetKevent(&changes[1], 0, unix.EVFILT_USER, unix.EV_ADD|unix.EV_CLEAR)
	if _, err := unix.Kevent(kq, changes, nil, nil); err != nil {
		return err
	}
	stop := make(chan struct{})
	var helper sync.WaitGroup
	helper.Go(func() {
		select {
		case <-wait.Done():
		case <-stop:
			return
		}
		trigger := make([]unix.Kevent_t, 1)
		unix.SetKevent(&trigger[0], 0, unix.EVFILT_USER, 0)
		trigger[0].Fflags = unix.NOTE_TRIGGER
		_, _ = unix.Kevent(kq, trigger, nil, nil)
	})
	// The helper ends before the queue closes: a trigger on a closed and
	// reused descriptor could end another wait.
	defer func() { close(stop); helper.Wait() }()
	timeout := unix.NsecToTimespec(int64(kernelLockWaitSafety))
	events := make([]unix.Kevent_t, 2)
	for {
		ok, err := flockTry(f, mode)
		if err != nil || ok {
			return err
		}
		n, err := unix.Kevent(kq, nil, events, &timeout)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		for _, event := range events[:n] {
			if event.Filter == unix.EVFILT_USER {
				return context.Cause(wait)
			}
		}
	}
}
