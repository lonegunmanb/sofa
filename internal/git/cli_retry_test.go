package git

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const retryTestSHA = "0123456789abcdef0123456789abcdef01234567"

func TestCLIAdapterRemoteGitRetriesTransientSSHDisconnect(t *testing.T) {
	t.Parallel()

	var attempts int
	var sleeps []time.Duration
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
		Jitter: func(d time.Duration) time.Duration { return d },
	}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		attempts++
		if attempts == 1 {
			return "", "Connection closed by UNKNOWN port 65535", 255,
				errors.New("git ls-remote: exit status 255 (Connection closed by UNKNOWN port 65535)")
		}
		return retryTestSHA + "\trefs/heads/main\n", "", 0, nil
	}

	sha, err := adapter.ResolveBranchSHA(context.Background(), "https://example.com/repo.git", "main", AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, retryTestSHA, sha)
	assert.Equal(t, 2, attempts)
	assert.Equal(t, []time.Duration{time.Second}, sleeps)
}

func TestIsTransientRemoteGitError(t *testing.T) {
	t.Parallel()

	transient := []struct {
		name string
		msg  string
	}{
		{"connection-closed", "fatal: Connection closed by UNKNOWN port 65535"},
		{"connection-reset", "fatal: connection reset by peer"},
		{"broken-pipe", "fatal: write error: Broken pipe"},
		{"kex-exchange", "kex_exchange_identification: Connection closed by remote host"},
		{"ssh-exchange", "ssh_exchange_identification: read: Connection reset by peer"},
		{"connection-timed-out", "ssh: connect to host example.com port 22: Connection timed out"},
		{"operation-timed-out", "fatal: operation timed out"},
		{"resolve-host", "fatal: unable to access 'https://example.com/': Could not resolve host: example.com"},
		{"name-resolution", "Temporary failure in name resolution"},
		{"network-unreachable", "fatal: Network is unreachable"},
		{"early-eof", "fatal: early EOF"},
		{"sideband-disconnect", "fatal: unexpected disconnect while reading sideband packet"},
		{"remote-hung-up", "fatal: the remote end hung up unexpectedly"},
		{"http-500", "error: RPC failed; HTTP 500"},
		{"http-502", "fatal: unable to access 'https://example.com/': HTTP 502"},
		{"http-503", "error: HTTP 503 Service Unavailable"},
		{"http-504", "error: HTTP 504 Gateway Timeout"},
		{"url-error-50x", "fatal: unable to access 'https://example.com/': The requested URL returned error: 502"},
		{"unable-to-access", "fatal: unable to access 'https://example.com/': TDNS lookup failed"},
		{"tls-handshake-timeout", "fatal: TLS handshake timeout"},
		{"ssl-connect", "fatal: unable to access 'https://example.com/': SSL_connect returned=1 errno=0"},
		{"transient-with-refs-rejection", "error: failed to push some refs to 'https://example.com/repo.git'\nfatal: the remote end hung up unexpectedly"},
	}
	for _, tc := range transient {
		tc := tc
		t.Run("transient/"+tc.name, func(t *testing.T) {
			t.Parallel()
			assert.True(t, isTransientRemoteGitError(errors.New(tc.msg)), tc.msg)
		})
	}

	deterministic := []struct {
		name string
		msg  string
	}{
		{"non-fast-forward", "! [rejected] main -> main (non-fast-forward)"},
		{"stale-info", "! [rejected] main -> main (stale info)"},
		{"publickey", "git@example.com: Permission denied (publickey)."},
		{"authentication-failed", "fatal: Authentication failed for 'https://example.com/repo.git/'"},
		{"http-401", "fatal: unable to access 'https://example.com/': The requested URL returned error: 401"},
		{"http-403", "fatal: unable to access 'https://example.com/': The requested URL returned error: 403"},
		{"http-404", "fatal: unable to access 'https://example.com/': The requested URL returned error: 404"},
		{"bare-http-401", "error: HTTP 401 Unauthorized"},
		{"repository-not-found", "ERROR: Repository not found."},
		{"generic-refs-rejection", "error: failed to push some refs to 'https://example.com/repo.git'"},
		{"local-usage", "error: pathspec 'missing' did not match any file(s) known to git"},
		{"local-repo", "fatal: not a git repository (or any of the parent directories): .git"},
	}
	for _, tc := range deterministic {
		tc := tc
		t.Run("deterministic/"+tc.name, func(t *testing.T) {
			t.Parallel()
			assert.False(t, isTransientRemoteGitError(errors.New(tc.msg)), tc.msg)
		})
	}
}

func TestCLIAdapterRemoteGitDoesNotRetryDeterministicErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		msg  string
	}{
		{"non-fast-forward", "! [rejected] main -> main (non-fast-forward)"},
		{"stale-info", "! [rejected] main -> main (stale info)"},
		{"publickey", "git@example.com: Permission denied (publickey)."},
		{"repository-not-found", "ERROR: Repository not found."},
		{"http-403", "fatal: unable to access 'https://example.com/repo.git/': The requested URL returned error: 403"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var attempts, sleeps int
			adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{
				Sleep: func(_ context.Context, _ time.Duration) error {
					sleeps++
					return nil
				},
				Jitter: func(d time.Duration) time.Duration { return d },
			}})
			adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, _ ...string) (string, string, int, error) {
				attempts++
				return "", tc.msg, 128, errors.New("git push: exit status 128 (" + tc.msg + ")")
			}

			err := adapter.PushCommit(context.Background(), "/ws", "https://example.com/repo.git", "main", retryTestSHA, "", AuthConfig{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.msg)
			assert.Equal(t, 1, attempts, "deterministic errors must not be retried")
			assert.Zero(t, sleeps, "deterministic errors must never back off")
		})
	}
}

func TestCLIAdapterRemoteGitExhaustsRetryBudget(t *testing.T) {
	t.Parallel()

	var attempts int
	var sleeps []time.Duration
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{
		MaxAttempts:    3,
		InitialBackoff: time.Second,
		MaxBackoff:     4 * time.Second,
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
		Jitter: func(d time.Duration) time.Duration { return d },
	}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, _ ...string) (string, string, int, error) {
		attempts++
		return "", "fatal: the remote end hung up unexpectedly", 128,
			fmt.Errorf("git push: exit status 128 (fatal: the remote end hung up unexpectedly)")
	}

	err := adapter.PushCommit(context.Background(), "/ws", "https://example.com/repo.git", "main", retryTestSHA, "", AuthConfig{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the remote end hung up unexpectedly")
	assert.Equal(t, 3, attempts)
	assert.Equal(t, []time.Duration{time.Second, 2 * time.Second}, sleeps)
}

func TestCLIAdapterRemoteGitDefaultRetryBudget(t *testing.T) {
	t.Parallel()

	var attempts int
	var sleeps []time.Duration
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, _ ...string) (string, string, int, error) {
		attempts++
		return "", "fatal: connection reset by peer", 128, errors.New("git push: exit status 128 (fatal: connection reset by peer)")
	}

	err := adapter.PushCommit(context.Background(), "/ws", "https://example.com/repo.git", "main", retryTestSHA, "", AuthConfig{})
	require.Error(t, err)
	assert.Equal(t, 4, attempts)
	require.Len(t, sleeps, 3)
	for i, base := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		assert.GreaterOrEqual(t, sleeps[i], base/2)
		assert.LessOrEqual(t, sleeps[i], base)
	}
}

func TestCLIAdapterRemoteGitCancelsDuringBackoff(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var attempts int
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{
		Sleep: func(_ context.Context, _ time.Duration) error {
			cancel()
			return ctx.Err()
		},
		Jitter: func(d time.Duration) time.Duration { return d },
	}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, _ ...string) (string, string, int, error) {
		attempts++
		return "", "fatal: connection reset by peer", 128, errors.New("git ls-remote: exit status 128 (fatal: connection reset by peer)")
	}

	_, err := adapter.ResolveBranchSHA(ctx, "https://example.com/repo.git", "main", AuthConfig{})
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, attempts, "cancellation must abort before another attempt")
}

func TestCLIAdapterPrepareWorkspaceRetriesTransientFetch(t *testing.T) {
	t.Parallel()

	var fetches int
	var sleeps []time.Duration
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
		Jitter: func(d time.Duration) time.Duration { return d },
	}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		switch args[0] {
		case "fetch":
			fetches++
			if fetches == 1 {
				return "", "fatal: TLS handshake timeout", 128,
					errors.New("git fetch: exit status 128 (fatal: TLS handshake timeout)")
			}
			return "", "", 0, nil
		case "cat-file":
			return "commit\n", "", 0, nil
		default:
			return "", "", 0, nil
		}
	}

	err := adapter.PrepareWorkspace(context.Background(), "https://example.com/repo.git", "main", retryTestSHA, t.TempDir(), AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, 2, fetches)
	assert.Equal(t, []time.Duration{time.Second}, sleeps)
}

func TestCLIAdapterAnchorBranchesAtCommitsRetriesTransientFetchAndPush(t *testing.T) {
	t.Parallel()

	var fetches, pushes int
	var sleeps []time.Duration
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
		Jitter: func(d time.Duration) time.Duration { return d },
	}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		switch args[0] {
		case "ls-remote":
			return "", "", 0, nil
		case "fetch":
			fetches++
			if fetches == 1 {
				return "", "fatal: connection reset by peer", 128,
					errors.New("git fetch: exit status 128 (fatal: connection reset by peer)")
			}
			return "", "", 0, nil
		case "push":
			pushes++
			if pushes == 1 {
				return "", "fatal: the remote end hung up unexpectedly", 128,
					errors.New("git push: exit status 128 (fatal: the remote end hung up unexpectedly)")
			}
			return "", "", 0, nil
		default:
			return "", "", 0, nil
		}
	}

	err := adapter.AnchorBranchAtCommit(context.Background(), "https://example.com/repo.git", retryTestSHA, "sofa/base/anchor", "", AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, 2, fetches)
	assert.Equal(t, 2, pushes)
	assert.Equal(t, []time.Duration{time.Second, time.Second}, sleeps)
}

func TestRemoteRetryBackoffDoublesAndCaps(t *testing.T) {
	t.Parallel()

	opts := RemoteRetryOptions{
		InitialBackoff: time.Second,
		MaxBackoff:     3 * time.Second,
		Jitter:         func(d time.Duration) time.Duration { return d },
	}
	assert.Equal(t, time.Second, remoteRetryBackoff(opts, 1))
	assert.Equal(t, 2*time.Second, remoteRetryBackoff(opts, 2))
	assert.Equal(t, 3*time.Second, remoteRetryBackoff(opts, 3))
	assert.Equal(t, 3*time.Second, remoteRetryBackoff(opts, 8))
}
