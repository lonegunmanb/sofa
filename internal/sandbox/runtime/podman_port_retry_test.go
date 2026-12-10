package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type portSleepRecorder struct {
	delays  []time.Duration
	onSleep func(context.Context) error
}

func (r *portSleepRecorder) Sleep(ctx context.Context, delay time.Duration) error {
	r.delays = append(r.delays, delay)
	if r.onSleep != nil {
		return r.onSleep(ctx)
	}
	return ctx.Err()
}

func TestPodmanEnginePortRetriesTransientFailures(t *testing.T) {
	t.Parallel()

	const (
		container = "sofa-port-retry"
		port      = 19500
	)

	t.Run("WSL exit status 0xffffffff then success", func(t *testing.T) {
		t.Parallel()

		glitch := errors.New("exit status 0xffffffff")
		attempt := 0
		runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
			attempt++
			require.Equal(t, []string{"port", container, fmt.Sprintf("%d", port)}, args)
			if attempt <= 2 {
				return "", "wsl: proxy relay failed: exit status 0xffffffff", -1, glitch
			}
			return "127.0.0.1:49152\n", "", 0, nil
		}}
		sleeper := &portSleepRecorder{}
		engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{
			RuntimeBin: "podman",
			Runner:     runner,
			Sleep:      sleeper.Sleep,
		})

		addr, err := engine.Port(context.Background(), container, port)
		require.NoError(t, err)
		assert.Equal(t, "127.0.0.1:49152", addr)
		assert.Equal(t, 3, attempt)
		assert.Equal(t, []time.Duration{200 * time.Millisecond, 400 * time.Millisecond}, sleeper.delays)
		require.Len(t, runner.recorded, 3)
	})

	t.Run("empty stdout before publication becomes ready", func(t *testing.T) {
		t.Parallel()

		attempt := 0
		runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
			attempt++
			require.Equal(t, []string{"port", container, fmt.Sprintf("%d", port)}, args)
			if attempt == 1 {
				return "  \n", "", 0, nil
			}
			return "127.0.0.1:49153\n", "", 0, nil
		}}
		sleeper := &portSleepRecorder{}
		engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{
			RuntimeBin: "podman",
			Runner:     runner,
			Sleep:      sleeper.Sleep,
		})

		addr, err := engine.Port(context.Background(), container, port)
		require.NoError(t, err)
		assert.Equal(t, "127.0.0.1:49153", addr)
		assert.Equal(t, 2, attempt)
		assert.Equal(t, []time.Duration{200 * time.Millisecond}, sleeper.delays)
		require.Len(t, runner.recorded, 2)
	})
}

func TestPodmanEnginePortDoesNotRetryDeterministicFailures(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		stderr string
	}{
		{name: "no such container", stderr: "Error: no such container: sofa-port-retry"},
		{name: "container not found", stderr: "container not found"},
		{name: "invalid container port", stderr: "Error: invalid container port 19500"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			attempts := 0
			runnerErr := errors.New("exit status 125")
			runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
				attempts++
				return "", tc.stderr, 125, runnerErr
			}}
			sleeper := &portSleepRecorder{}
			engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{
				RuntimeBin: "podman",
				Runner:     runner,
				Sleep:      sleeper.Sleep,
			})

			addr, err := engine.Port(context.Background(), "sofa-port-retry", 19500)
			require.Error(t, err)
			assert.Empty(t, addr)
			assert.Equal(t, 1, attempts, "deterministic failures must never be retried")
			assert.Empty(t, sleeper.delays)
			assert.Contains(t, err.Error(), tc.stderr)
			assert.ErrorIs(t, err, runnerErr)
		})
	}
}

func TestPodmanEnginePortExhaustsTransientRetries(t *testing.T) {
	t.Parallel()

	t.Run("CLI error", func(t *testing.T) {
		t.Parallel()

		attempts := 0
		lastFailure := errors.New("exit status 0xffffffff")
		runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
			attempts++
			return "", "wsl: relay failed", -1, lastFailure
		}}
		sleeper := &portSleepRecorder{}
		engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{
			RuntimeBin: "podman",
			Runner:     runner,
			Sleep:      sleeper.Sleep,
		})

		addr, err := engine.Port(context.Background(), "sofa-port-retry", 19500)
		require.Error(t, err)
		assert.Empty(t, addr)
		assert.Equal(t, 4, attempts)
		assert.Equal(t, []time.Duration{200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond}, sleeper.delays)
		assert.Contains(t, err.Error(), "after 4 attempts")
		assert.ErrorIs(t, err, lastFailure)
	})

	t.Run("empty output", func(t *testing.T) {
		t.Parallel()

		attempts := 0
		runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
			attempts++
			return "", "", 0, nil
		}}
		sleeper := &portSleepRecorder{}
		engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{
			RuntimeBin: "podman",
			Runner:     runner,
			Sleep:      sleeper.Sleep,
		})

		_, err := engine.Port(context.Background(), "sofa-port-retry", 19500)
		require.Error(t, err)
		assert.Equal(t, 4, attempts)
		assert.Len(t, sleeper.delays, 3)
		assert.Contains(t, err.Error(), "after 4 attempts")
		assert.Contains(t, err.Error(), "empty port mapping")
	})
}

func TestPodmanEnginePortCancellationDuringBackoff(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	attempts := 0
	runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
		attempts++
		return "", "wsl: proxy relay failed", -1, errors.New("exit status 0xffffffff")
	}}
	sleeper := &portSleepRecorder{onSleep: func(ctx context.Context) error {
		cancel()
		return ctx.Err()
	}}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{
		RuntimeBin: "podman",
		Runner:     runner,
		Sleep:      sleeper.Sleep,
	})

	addr, err := engine.Port(ctx, "sofa-port-retry", 19500)
	require.Error(t, err)
	assert.Empty(t, addr)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, attempts)
	assert.Equal(t, []time.Duration{200 * time.Millisecond}, sleeper.delays)
}

func TestPodmanEnginePortAlreadyCanceledSkipsQuery(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
		return "", "", 0, nil
	}}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{
		RuntimeBin: "podman",
		Runner:     runner,
		Sleep:      func(context.Context, time.Duration) error { return nil },
	})

	_, err := engine.Port(ctx, "sofa-port-retry", 19500)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, runner.recorded)
}

func TestPodmanEnginePortMalformedOutputDoesNotRetry(t *testing.T) {
	t.Parallel()

	attempts := 0
	runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
		attempts++
		return "not-a-port-mapping\n", "", 0, nil
	}}
	sleeper := &portSleepRecorder{}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{
		RuntimeBin: "podman",
		Runner:     runner,
		Sleep:      sleeper.Sleep,
	})

	_, err := engine.Port(context.Background(), "sofa-port-retry", 19500)
	require.Error(t, err)
	assert.Equal(t, 1, attempts, "malformed output is deterministic, not an unready publication")
	assert.Empty(t, sleeper.delays)
	assert.Contains(t, err.Error(), "malformed port mapping")
}
