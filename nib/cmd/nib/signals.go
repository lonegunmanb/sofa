package main

import (
	"context"
	"os"
	"sync"
)

type forceContextKey struct{}

// signalContexts derives a two-level shutdown context pair from sigCh. The
// first signal cancels gracefulCtx; a second signal cancels forceCtx so
// callers waiting on an unbounded graceful drain can abort immediately.
func signalContexts(parent context.Context, sigCh <-chan os.Signal) (gracefulCtx, forceCtx context.Context, stop func()) {
	if parent == nil {
		parent = context.Background()
	}
	gracefulCtx, cancelGraceful := context.WithCancel(parent)
	forceCtx, cancelForce := context.WithCancel(parent)
	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-sigCh:
			cancelGraceful()
		case <-stopCh:
			return
		case <-parent.Done():
			return
		}
		select {
		case <-sigCh:
			cancelForce()
		case <-stopCh:
		case <-parent.Done():
		}
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancelGraceful()
			cancelForce()
			close(stopCh)
			<-done
		})
	}
	return gracefulCtx, forceCtx, stop
}

func withForceContext(gracefulCtx, forceCtx context.Context) context.Context {
	return context.WithValue(gracefulCtx, forceContextKey{}, forceCtx)
}

func forceContextFrom(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	if force, ok := ctx.Value(forceContextKey{}).(context.Context); ok && force != nil {
		return force
	}
	return ctx
}
