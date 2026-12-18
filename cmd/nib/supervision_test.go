package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunWithWatch_ChildExitCancelsRunAndReturnsWrappedError(t *testing.T) {
	t.Parallel()

	watch := make(chan error, 1)
	watch <- errors.New("daprd exited unexpectedly (exit code 42)\ntail:\nterminal-marker")

	runStarted := make(chan struct{})
	runCanceled := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runWithWatch(context.Background(), watch, func(runCtx context.Context) error {
			close(runStarted)
			<-runCtx.Done()
			close(runCanceled)
			return runCtx.Err()
		})
	}()

	select {
	case <-runStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("run function did not start")
	}
	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dapr child process exited unexpectedly")
		assert.Contains(t, err.Error(), "exit code 42")
		assert.Contains(t, err.Error(), "terminal-marker")
	case <-time.After(2 * time.Second):
		t.Fatal("runWithWatch did not return after watch fired")
	}
	select {
	case <-runCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("watch error did not cancel the run context")
	}
}

func TestRunWithWatch_ContextCancelAndNormalExitPreserved(t *testing.T) {
	t.Parallel()

	t.Run("context cancellation", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- runWithWatch(ctx, nil, func(runCtx context.Context) error {
				<-runCtx.Done()
				return nil
			})
		}()
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("runWithWatch did not stop on context cancellation")
		}
	})

	t.Run("normal run error", func(t *testing.T) {
		t.Parallel()
		err := runWithWatch(context.Background(), nil, func(context.Context) error {
			return errors.New("callback server exited")
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "callback server exited")
		assert.NotContains(t, err.Error(), "dapr child process exited unexpectedly")
	})

	t.Run("closed watch channel fails fast", func(t *testing.T) {
		t.Parallel()
		watch := make(chan error)
		close(watch)
		err := runWithWatch(context.Background(), watch, func(context.Context) error { return nil })
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dapr child process exited unexpectedly")
		assert.Contains(t, err.Error(), "watched child process exited unexpectedly")
	})
}

func TestManagedCommands_ExistingFlagsPreserved(t *testing.T) {
	t.Parallel()

	serverCmd := newServerCommand()
	for _, flag := range []string{
		"state-dir", "daprd-bin", "scheduler-bin", "name-resolution-db",
		"dapr-grpc-port", "external-scheduler", "dev", "redis-host", "scheduler-alg",
	} {
		assert.NotNil(t, serverCmd.Flags().Lookup(flag), "server flag --%s must remain registered", flag)
	}

	workerCmd := newWorkerCommand()
	for _, flag := range []string{
		"state-dir", "daprd-bin", "scheduler-bin", "name-resolution-db",
		"dapr-grpc-port", "external-scheduler", "taint",
	} {
		assert.NotNil(t, workerCmd.Flags().Lookup(flag), "worker flag --%s must remain registered", flag)
	}
}
