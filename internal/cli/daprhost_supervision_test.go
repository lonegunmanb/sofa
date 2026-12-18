package cli

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWaitDevServer_ChildExitReturnsFatalTail(t *testing.T) {
	t.Parallel()

	watch := make(chan error, 1)
	watch <- errors.New("daprd exited unexpectedly (exit code 42)\ntail:\ndaprd-terminal-marker")

	done := make(chan error, 1)
	go func() {
		done <- waitDevServer(context.Background(), watch, &nibWorkPlane{workerDone: make(chan error, 1)})
	}()

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dapr child process exited unexpectedly")
		assert.Contains(t, err.Error(), "exit code 42")
		assert.Contains(t, err.Error(), "daprd-terminal-marker")
	case <-time.After(2 * time.Second):
		t.Fatal("waitDevServer did not return promptly on child exit")
	}
}

func TestWaitDevServer_ContextAndWorkerExitPathsPreserved(t *testing.T) {
	t.Parallel()

	t.Run("context cancellation", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		assert.NoError(t, waitDevServer(ctx, nil, nil))
	})

	t.Run("worker error preserved", func(t *testing.T) {
		t.Parallel()
		plane := &nibWorkPlane{workerDone: make(chan error, 1)}
		plane.workerDone <- errors.New("worker boom")
		err := waitDevServer(context.Background(), nil, plane)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "co-located nib worker exited: worker boom")
	})

	t.Run("nil worker exit preserved", func(t *testing.T) {
		t.Parallel()
		plane := &nibWorkPlane{workerDone: make(chan error, 1)}
		plane.workerDone <- nil
		err := waitDevServer(context.Background(), nil, plane)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "co-located nib worker exited unexpectedly")
	})

	t.Run("closed watch channel fails fast", func(t *testing.T) {
		t.Parallel()
		watch := make(chan error)
		close(watch)
		err := waitDevServer(context.Background(), watch, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "watched child process exited unexpectedly")
	})
}

func TestServerCommand_ExistingFlagsPreserved(t *testing.T) {
	t.Parallel()

	root := NewCommand(Options{})
	serverCmd, _, err := root.Find([]string{"server"})
	require.NoError(t, err)
	for _, flag := range []string{
		"dev", "state-dir", "listen", "internal-listen", "api-token",
		"scheduler-alg", "dapr-grpc-port", "nib-endpoint", "max-concurrency",
	} {
		assert.NotNil(t, serverCmd.Flags().Lookup(flag), "server flag --%s must remain registered", flag)
	}
}
