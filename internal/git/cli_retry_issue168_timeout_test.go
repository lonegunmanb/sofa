package git

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIssue168DefaultRetryHonorsCallerContextBeyondAttemptTimeout pins QC-010: RetryRemoteGit
// without an explicit AttemptTimeout must not invent a 30-second per-attempt deadline. The
// caller's context governs, so a healthy transfer whose parent allows minutes can finish.
func TestIssue168DefaultRetryHonorsCallerContextBeyondAttemptTimeout(t *testing.T) {
	t.Parallel()

	parent, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	parentDeadline, ok := parent.Deadline()
	require.True(t, ok)

	err := RetryRemoteGit(parent, RemoteRetryOptions{}, "ls-remote", nil, func(ctx context.Context) error {
		deadline, hasDeadline := ctx.Deadline()
		require.True(t, hasDeadline, "the caller deadline must be preserved")
		assert.True(t, deadline.Equal(parentDeadline), "the retry loop must not shorten the caller deadline")
		assert.Greater(t, time.Until(deadline), 30*time.Second,
			"a healthy transfer with a longer caller budget must not be capped at 30s")
		return nil
	})
	require.NoError(t, err)

	err = RetryRemoteGit(context.Background(), RemoteRetryOptions{}, "fetch", nil, func(ctx context.Context) error {
		_, hasDeadline := ctx.Deadline()
		assert.False(t, hasDeadline, "default callers must receive the caller context unchanged")
		return nil
	})
	require.NoError(t, err)
}

// TestIssue168DefaultCLIAdapterHonorsCallerContextBeyondAttemptTimeout pins QC-010 at the
// production CLI adapter boundary used by WorkerRunner.PrepareWorkspace and candidate pushes:
// without an explicit AttemptTimeout (or dispatcher opt-in) the CLI must receive the caller's
// context without a 30-second cap.
func TestIssue168DefaultCLIAdapterHonorsCallerContextBeyondAttemptTimeout(t *testing.T) {
	t.Parallel()

	parent, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	parentDeadline, ok := parent.Deadline()
	require.True(t, ok)

	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{
		InitialBackoff: time.Second,
		Sleep:          func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		Jitter:         func(delay time.Duration) time.Duration { return delay },
	}})
	var observedDeadline time.Time
	adapter.runGitHook = func(ctx context.Context, _ string, _, _ []string, _ ...string) (string, string, int, error) {
		deadline, hasDeadline := ctx.Deadline()
		require.True(t, hasDeadline, "the CLI adapter must preserve the caller deadline")
		observedDeadline = deadline
		assert.Greater(t, time.Until(deadline), 30*time.Second,
			"a progressing workspace fetch with a longer caller budget must be allowed to finish")
		return retryTestSHA + "\trefs/heads/main\n", "", 0, nil
	}

	sha, err := adapter.ResolveBranchSHA(parent, "https://example.com/repo.git", "main", AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, retryTestSHA, sha)
	assert.WithinDuration(t, parentDeadline, observedDeadline, time.Millisecond)
}

// TestIssue168ContextAttemptTimeoutOptInBoundsEachCLIAttempt pins QC-010's dispatcher opt-in:
// attaching WithRemoteAttemptTimeout bounds each remote command attempt while the CLI adapter
// stays the single retry owner with one exponential budget.
func TestIssue168ContextAttemptTimeoutOptInBoundsEachCLIAttempt(t *testing.T) {
	t.Parallel()

	var observed []time.Duration
	var sleeps []time.Duration
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{
		MaxAttempts:    2,
		InitialBackoff: time.Second,
		Sleep: func(ctx context.Context, delay time.Duration) error {
			sleeps = append(sleeps, delay)
			return ctx.Err()
		},
		Jitter: func(delay time.Duration) time.Duration { return delay },
	}})
	attempts := 0
	adapter.runGitHook = func(ctx context.Context, _ string, _, _ []string, _ ...string) (string, string, int, error) {
		attempts++
		deadline, hasDeadline := ctx.Deadline()
		require.True(t, hasDeadline, "the dispatcher opt-in must bound each remote command attempt")
		observed = append(observed, time.Until(deadline))
		if attempts == 1 {
			return "", "", -1, context.DeadlineExceeded
		}
		return retryTestSHA + "\trefs/heads/main\n", "", 0, nil
	}

	ctx := WithRemoteAttemptTimeout(context.Background(), 40*time.Millisecond)
	sha, err := adapter.ResolveBranchSHA(ctx, "https://example.com/repo.git", "main", AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, retryTestSHA, sha)
	assert.Equal(t, 2, attempts, "the per-attempt timeout must retry within the adapter budget")
	assert.Equal(t, []time.Duration{time.Second}, sleeps)
	require.Len(t, observed, 2)
	for _, remaining := range observed {
		assert.Greater(t, remaining, time.Duration(0))
		assert.LessOrEqual(t, remaining, 40*time.Millisecond)
	}
}
