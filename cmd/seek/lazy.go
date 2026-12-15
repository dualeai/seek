package main

import (
	"context"
	"sync"
	"sync/atomic"
)

// lazy is a value that its owner builds once, on first use, for the owner's
// lifetime. The build runs in its own goroutine with the owner's context, not
// the context of the first caller. So a canceled first caller cannot end the
// build. Its cancel also cannot become the error of every later caller. Each
// caller waits with its own context. close stops later builds, waits for a
// running build, and releases a built value. After close, get returns closed.
//
// The Go context package advises against a context in a struct. lazy keeps
// one because the value lives exactly as long as that context.
type lazy[T any] struct {
	owner  context.Context
	closed error // the error of get after close
	shut   atomic.Bool
	once   sync.Once
	ready  chan struct{}
	value  T
	err    error
}

func newLazy[T any](owner context.Context, closed error) *lazy[T] {
	return &lazy[T]{owner: owner, closed: closed, ready: make(chan struct{})}
}

// start begins the build when no call began one. The build of the first call
// wins, as with sync.Once.
func (l *lazy[T]) start(build func(context.Context) (T, error)) {
	l.once.Do(func() {
		go func() {
			l.value, l.err = build(l.owner)
			close(l.ready)
		}()
	})
}

// get starts the build, then waits for its result or for ctx. A wait that ctx
// ends returns context.Cause(ctx); the build goes on.
func (l *lazy[T]) get(ctx context.Context, build func(context.Context) (T, error)) (T, error) {
	var zero T
	if l.shut.Load() {
		return zero, l.closed
	}
	l.start(build)
	select {
	case <-l.ready:
		return l.value, l.err
	case <-ctx.Done():
		return zero, context.Cause(ctx)
	}
}

// close marks the value closed, stops a later build, waits for a started
// build, and calls release on a built value (nil release: none). It writes no
// value field, so a caller that passed the closed check still reads a whole
// value.
func (l *lazy[T]) close(release func(T) error) error {
	l.shut.Store(true)
	l.once.Do(func() { l.err = l.closed; close(l.ready) })
	<-l.ready
	if l.err != nil || release == nil {
		return nil
	}
	return release(l.value)
}
