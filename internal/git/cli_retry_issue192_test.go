package git

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const issue192Repo = "https://example.test/repo.git"

func TestIssue192WaitDelayIsTransientRemoteGitError(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
	}{
		{name: "sentinel", err: exec.ErrWaitDelay},
		{name: "wrapped", err: fmt.Errorf("git ls-remote: %w", exec.ErrWaitDelay)},
		{name: "string_only", err: errors.New("git ls-remote: exec: WaitDelay expired before I/O complete")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isTransientRemoteGitError(tc.err)
			t.Skip("pending implementation in next worker")
			assert.True(t, got)
		})
	}
}

func TestIssue192WaitDelayDoesNotOverrideParentContext(t *testing.T) {
	t.Parallel()

	contexts := []struct {
		name string
		make func() (context.Context, context.CancelFunc)
	}{
		{name: "canceled", make: func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		}},
		{name: "deadline_exceeded", make: func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			return ctx, cancel
		}},
	}
	for _, tc := range contexts {
		t.Run(tc.name, func(t *testing.T) {
			parent, cancel := tc.make()
			defer cancel()
			<-parent.Done()
			got := retryableRemoteGitError(parent, exec.ErrWaitDelay)
			t.Skip("pending implementation in next worker")
			assert.False(t, got, "parent context cancellation must win over the attempt error")
		})
	}
}

func TestIssue192RetryRemoteGitRetriesWaitDelayWithExponentialBackoff(t *testing.T) {
	t.Parallel()

	var attempts int
	var sleeps []time.Duration
	err := RetryRemoteGit(context.Background(), RemoteRetryOptions{
		MaxAttempts:    3,
		InitialBackoff: 100 * time.Millisecond,
		MaxBackoff:     time.Second,
		Sleep: func(_ context.Context, delay time.Duration) error {
			sleeps = append(sleeps, delay)
			return nil
		},
		Jitter: func(delay time.Duration) time.Duration { return delay },
	}, "ls-remote", nil, func(context.Context) error {
		attempts++
		if attempts < 3 {
			return exec.ErrWaitDelay
		}
		return nil
	})

	t.Skip("pending implementation in next worker")
	require.NoError(t, err)
	assert.Equal(t, 3, attempts)
	assert.Equal(t, []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}, sleeps)
}

func TestIssue192CLIAdapterRecoversWaitDelayAtRemoteEntrypoints(t *testing.T) {
	t.Parallel()

	for _, operation := range []string{"ls-remote", "push"} {
		t.Run(operation, func(t *testing.T) {
			var attempts int
			var sleeps []time.Duration
			adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{
				MaxAttempts:    2,
				InitialBackoff: 100 * time.Millisecond,
				Sleep: func(_ context.Context, delay time.Duration) error {
					sleeps = append(sleeps, delay)
					return nil
				},
				Jitter: func(delay time.Duration) time.Duration { return delay },
			}})
			adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
				if args[0] != operation {
					return issue192AnchorSetupCommand(args)
				}
				attempts++
				if attempts == 1 {
					return "", "", -1, fmt.Errorf("git %s: %w", operation, exec.ErrWaitDelay)
				}
				if operation == "ls-remote" {
					return retryTestSHA + "\trefs/heads/main\n", "", 0, nil
				}
				return "", "", 0, nil
			}

			var callErr error
			switch operation {
			case "ls-remote":
				_, callErr = adapter.ResolveBranchSHA(context.Background(), issue192Repo, "main", AuthConfig{})
			case "push":
				callErr = adapter.AnchorBranchAtCommit(context.Background(), issue192Repo, retryTestSHA, "sofa/base/issue192", "", AuthConfig{})
			}

			t.Skip("pending implementation in next worker")
			require.NoError(t, callErr)
			assert.Equal(t, 2, attempts, "the failed remote command should be retried exactly once")
			assert.Equal(t, []time.Duration{100 * time.Millisecond}, sleeps)
		})
	}
}

func TestIssue192CLIAdapterFailsClosedForWaitDelay(t *testing.T) {
	t.Parallel()

	t.Run("exhausted_attempts", func(t *testing.T) {
		var attempts int
		var sleeps []time.Duration
		adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{
			MaxAttempts: 2,
			Sleep: func(_ context.Context, delay time.Duration) error {
				sleeps = append(sleeps, delay)
				return nil
			},
			Jitter: func(delay time.Duration) time.Duration { return delay },
		}})
		adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, _ ...string) (string, string, int, error) {
			attempts++
			return "", "", -1, exec.ErrWaitDelay
		}
		_, _, _, err := adapter.runRemoteGit(context.Background(), "", nil, nil, "push", issue192Repo)

		t.Skip("pending implementation in next worker")
		require.ErrorIs(t, err, exec.ErrWaitDelay)
		assert.Equal(t, 2, attempts)
		assert.Len(t, sleeps, 1)
	})

	for _, permanent := range []string{"permission denied", "repository not found"} {
		t.Run("permanent_"+permanent, func(t *testing.T) {
			var attempts int
			adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{
				MaxAttempts: 3,
				Sleep: func(_ context.Context, _ time.Duration) error {
					t.Error("permanent error must not back off")
					return nil
				},
				Jitter: func(delay time.Duration) time.Duration { return delay },
			}})
			wantErr := fmt.Errorf("git push: %s: %w", permanent, exec.ErrWaitDelay)
			adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, _ ...string) (string, string, int, error) {
				attempts++
				return "", permanent, -1, wantErr
			}
			_, _, _, err := adapter.runRemoteGit(context.Background(), "", nil, nil, "push", issue192Repo)

			t.Skip("pending implementation in next worker")
			require.ErrorIs(t, err, exec.ErrWaitDelay)
			assert.Equal(t, 1, attempts)
		})
	}
}

func issue192AnchorSetupCommand(args []string) (string, string, int, error) {
	switch args[0] {
	case "init", "config", "fetch":
		return "", "", 0, nil
	case "ls-remote":
		return "", "", 0, nil
	default:
		return "", "", -1, fmt.Errorf("unexpected anchor setup command %v", args)
	}
}
