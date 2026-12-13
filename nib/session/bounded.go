package session

import (
	"context"
	"fmt"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
)

const (
	// defaultOpenSessionTimeout bounds a single Opener.Open (OpenSession RPC) so a dead plugin
	// TCP endpoint that never answers can never pin the runner indefinitely.
	defaultOpenSessionTimeout = 45 * time.Second
	// defaultReopenAttemptTimeout bounds one transport-disconnect reopen attempt.
	defaultReopenAttemptTimeout = 30 * time.Second
	// defaultMaxReopenAttempts caps consecutive transport-reopen failures before the runner gives up.
	defaultMaxReopenAttempts = 3
)

type sessionOpenResult struct {
	session runtime.Session
	err     error
}

func resolveTimeout(configured, fallback time.Duration) time.Duration {
	if configured > 0 {
		return configured
	}
	return fallback
}

// boundedSessionOpen runs open with a derived timeout and guarantees the caller returns when the
// timeout elapses or ctx is cancelled, even if open ignores context cancellation.
func boundedSessionOpen(
	ctx context.Context,
	timeout time.Duration,
	open func(context.Context) (runtime.Session, error),
) (runtime.Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout = resolveTimeout(timeout, defaultOpenSessionTimeout)
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	done := make(chan sessionOpenResult, 1)
	go func() {
		sess, err := open(callCtx)
		done <- sessionOpenResult{session: sess, err: err}
	}()

	select {
	case res := <-done:
		cancel()
		return res.session, res.err
	case <-callCtx.Done():
		cancel()
		go discardLateSession(done)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("open session timed out after %s: %w", timeout, callCtx.Err())
	}
}

// discardLateSession closes any session an abandoned open eventually returns so a timed-out reopen
// cannot leak a live plugin handle.
func discardLateSession(done <-chan sessionOpenResult) {
	res := <-done
	if res.session != nil {
		closeSessionBounded(res.session, transportCloseTimeout, nil, "", 0, "")
	}
}

// boundedClose runs closeFn but never blocks the caller past timeout or ctx cancellation.
func boundedClose(ctx context.Context, timeout time.Duration, closeFn func()) {
	if closeFn == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout = resolveTimeout(timeout, transportCloseTimeout)
	done := make(chan struct{}, 1)
	go func() {
		closeFn()
		done <- struct{}{}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
}
