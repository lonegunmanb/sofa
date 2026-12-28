package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const issue192Repo = "https://example.test/repo.git"

const (
	issue192WaitDelayHelperEnv  = "SOFA_ISSUE192_WAITDELAY_HELPER"
	issue192WaitDelayChildEnv   = "SOFA_ISSUE192_WAITDELAY_CHILD"
	issue192WaitDelayExitAtEnv  = "SOFA_ISSUE192_WAITDELAY_EXIT_AT"
	issue192WaitDelayReleaseEnv = "SOFA_ISSUE192_WAITDELAY_RELEASE"
)

func init() {
	if os.Getenv(issue192WaitDelayChildEnv) == "1" {
		os.Exit(issue192WaitDelayChildMain())
	}
	if os.Getenv(issue192WaitDelayHelperEnv) == "1" {
		os.Exit(issue192WaitDelayHelperMain())
	}
}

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

			require.ErrorIs(t, err, exec.ErrWaitDelay)
			assert.Equal(t, 1, attempts)
		})
	}
}

func TestIssue192NonfatalSSHPermissionWarningStillRetries(t *testing.T) {
	t.Parallel()

	const warning = "Could not create directory '/home/worker/.ssh' (Permission denied)."
	const combined = "git ls-remote: exit status 128 (" + warning + "\nConnection reset by peer\nfatal: Could not read from remote repository.)"
	cases := []struct {
		name string
		err  error
	}{
		{name: "combined_transport_diagnostic", err: errors.New(combined)},
		{name: "combined_transport_diagnostic_with_waitdelay", err: fmt.Errorf("%s: %w", combined, exec.ErrWaitDelay)},
		{name: "warning_with_waitdelay", err: fmt.Errorf("git ls-remote: %w (%s)", exec.ErrWaitDelay, warning)},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var attempts, sleeps int
			err := RetryRemoteGit(context.Background(), RemoteRetryOptions{
				MaxAttempts:    2,
				InitialBackoff: 10 * time.Millisecond,
				Sleep: func(context.Context, time.Duration) error {
					sleeps++
					return nil
				},
				Jitter: func(delay time.Duration) time.Duration { return delay },
			}, "ls-remote", nil, func(context.Context) error {
				attempts++
				if attempts == 1 {
					return tc.err
				}
				return nil
			})

			require.NoError(t, err)
			assert.Equal(t, 2, attempts)
			assert.Equal(t, 1, sleeps)
		})
	}
}

func TestIssue192PermissionRejectionsWithWaitDelayDoNotRetry(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  string
	}{
		{name: "ssh_publickey", err: "git@example.test: Permission denied (publickey).\nfatal: Could not read from remote repository."},
		{name: "exit_status_bare_permission_denied", err: "git push: exit status 128 (permission denied)"},
		{name: "exit_status_bare_permission_denied_period", err: "git push: exit status 128 (permission denied.)"},
		{name: "bare_permission_denied", err: "git push: permission denied"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var attempts int
			err := RetryRemoteGit(context.Background(), RemoteRetryOptions{
				MaxAttempts: 3,
				Sleep: func(context.Context, time.Duration) error {
					t.Error("permission rejection must not back off")
					return nil
				},
				Jitter: func(delay time.Duration) time.Duration { return delay },
			}, "push", nil, func(context.Context) error {
				attempts++
				return fmt.Errorf("%s: %w", tc.err, exec.ErrWaitDelay)
			})

			require.ErrorIs(t, err, exec.ErrWaitDelay)
			assert.Equal(t, 1, attempts)
		})
	}
}

func TestIssue192CanceledRetryParentStopsBeforeBackoff(t *testing.T) {
	t.Parallel()

	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	var attempts, sleeps int
	err := RetryRemoteGit(parent, RemoteRetryOptions{
		MaxAttempts:    3,
		InitialBackoff: 10 * time.Millisecond,
		Sleep: func(context.Context, time.Duration) error {
			sleeps++
			return nil
		},
		Jitter: func(delay time.Duration) time.Duration { return delay },
	}, "ls-remote", nil, func(ctx context.Context) error {
		attempts++
		cancel()
		<-ctx.Done()
		return exec.ErrWaitDelay
	})

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, attempts)
	assert.Zero(t, sleeps, "a canceled parent must stop before backoff even when the attempt error is WaitDelay")
}

func TestIssue192CLIAdapterPreservesWaitDelayAtAttemptDeadline(t *testing.T) {
	t.Parallel()

	const attemptTimeout = 1500 * time.Millisecond
	releasePath := filepath.Join(t.TempDir(), "release-child")
	t.Cleanup(func() {
		_ = os.WriteFile(releasePath, []byte("release"), 0o600)
	})
	gitBin, err := filepath.Abs(os.Args[0])
	require.NoError(t, err)
	sshRef := "issue192-waitdelay"

	adapter := NewCLIAdapter(CLIAdapterOptions{
		GitBin: gitBin,
		PrepareAuth: func(context.Context, string, AuthConfig) ([]string, error) {
			exitAt := time.Now().Add(attemptTimeout - 100*time.Millisecond)
			return []string{
				"GORACE=atexit_sleep_ms=0",
				issue192WaitDelayHelperEnv + "=1",
				issue192WaitDelayReleaseEnv + "=" + releasePath,
				issue192WaitDelayExitAtEnv + "=" + strconv.FormatInt(exitAt.UnixNano(), 10),
			}, nil
		},
		RemoteRetry: RemoteRetryOptions{
			MaxAttempts:    1,
			AttemptTimeout: attemptTimeout,
		},
	})
	_, err = adapter.ResolveBranchSHA(context.Background(), issue192Repo, "main", AuthConfig{SSHKeyRef: &sshRef})
	require.ErrorIs(t, err, exec.ErrWaitDelay)
}

func issue192WaitDelayHelperMain() int {
	child := exec.Command(os.Args[0])
	child.Env = issue192WaitDelayChildEnvVars()
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "issue192 waitdelay helper: start pipe-holder child: %v\n", err)
		return 2
	}
	_ = child.Process.Release()
	if raw := strings.TrimSpace(os.Getenv(issue192WaitDelayExitAtEnv)); raw != "" {
		if nanos, err := strconv.ParseInt(raw, 10, 64); err == nil {
			if remaining := time.Until(time.Unix(0, nanos)); remaining > 0 {
				time.Sleep(remaining)
			}
		}
	}
	return 0
}

func issue192WaitDelayChildEnvVars() []string {
	parent := os.Environ()
	env := make([]string, 0, len(parent)+2)
	for _, kv := range parent {
		if strings.HasPrefix(kv, "SOFA_ISSUE192_WAITDELAY_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		issue192WaitDelayChildEnv+"=1",
		issue192WaitDelayReleaseEnv+"="+os.Getenv(issue192WaitDelayReleaseEnv),
	)
}

func issue192WaitDelayChildMain() int {
	releasePath := os.Getenv(issue192WaitDelayReleaseEnv)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if releasePath != "" {
			if _, err := os.Stat(releasePath); err == nil {
				return 0
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	return 0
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
