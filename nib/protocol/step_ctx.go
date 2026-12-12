package protocol

import (
	"context"
	"time"
)

// NewStepContext creates an independently timed context for one outbound step.
// The caller context is intentionally not used as the parent: a caller's
// remaining deadline or cancellation must never abort a downstream handoff.
func NewStepContext(_ context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		timeout = DefaultStepRPCTimeout
	}
	return context.WithTimeout(context.Background(), timeout)
}

// NextBackoff returns the deterministic delay for a zero-based retry attempt.
// Attempt zero returns the initial delay; later attempts double until max.
func NextBackoff(attempt int, initial, max time.Duration) time.Duration {
	if initial <= 0 || max <= 0 {
		return 0
	}
	if initial >= max {
		return max
	}
	if attempt <= 0 {
		return initial
	}

	delay := initial
	for range attempt {
		if delay > max/2 {
			return max
		}
		delay *= 2
		if delay >= max {
			return max
		}
	}
	return delay
}
