package main

import (
	"context"
	"errors"
	"fmt"
)

// runWithWatch runs a blocking server/worker loop with a context derived from ctx. If the
// daprhost watcher fires, it cancels the loop, waits for it to unwind, and returns the fatal
// child error (including exit code and log tail) joined with the loop result.
func runWithWatch(ctx context.Context, watch <-chan error, run func(context.Context) error) error {
	if run == nil {
		return errors.New("nib: nil run function")
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- run(runCtx) }()

	select {
	case <-ctx.Done():
		cancel()
		return <-done
	case err := <-watch:
		cancel()
		runErr := <-done
		if err == nil {
			err = errors.New("daprhost: watched child process exited unexpectedly")
		}
		return errors.Join(fmt.Errorf("dapr child process exited unexpectedly: %w", err), runErr)
	case runErr := <-done:
		return runErr
	}
}
