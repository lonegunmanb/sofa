package git

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const issue168Repo = "https://example.test/repo.git"

func TestCLIAdapterRemoteRetryAdversarial(t *testing.T) {
	t.Parallel()

	failures := []struct {
		name         string
		stderr       string
		exit         int
		wrapDeadline bool
	}{
		{name: "connection_reset", stderr: "fatal: recv failure: Connection reset by peer", exit: 128},
		{name: "temporary_dns", stderr: "ssh: Could not resolve hostname example.test: Temporary failure in name resolution", exit: 255},
		{name: "tls_timeout", stderr: "fatal: TLS handshake timeout", exit: 128},
		{name: "ssh_disconnect", stderr: "kex_exchange_identification: Connection closed by remote host", exit: 255},
		{name: "http_503", stderr: "error: RPC failed; HTTP 503 Service Unavailable", exit: 128},
		{name: "http_429", stderr: "error: RPC failed; HTTP 429 Too Many Requests", exit: 128},
		{name: "curl_429", stderr: "fatal: unable to access 'https://example.test/repo.git/': The requested URL returned error: 429", exit: 128},
		{name: "attempt_deadline"},
		{name: "wrapped_attempt_deadline", wrapDeadline: true},
	}
	for _, operation := range []string{"push", "fetch", "ls-remote"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			for _, failure := range failures {
				t.Run(failure.name, func(t *testing.T) {
					t.Parallel()
					checkIssue168Transient(t, operation, func(ctx context.Context) (string, int, error) {
						if failure.stderr != "" {
							return failure.stderr, failure.exit, fmt.Errorf("git %s: exit status %d (%s)", operation, failure.exit, failure.stderr)
						}
						attempt, cancel := context.WithTimeout(ctx, 0)
						defer cancel()
						deadlineErr := attempt.Err()
						require.ErrorIs(t, deadlineErr, context.DeadlineExceeded)
						if failure.wrapDeadline {
							deadlineErr = fmt.Errorf("git %s attempt: %w", operation, deadlineErr)
						}
						return "", -1, deadlineErr
					})
				})
			}
		})
	}
}

func checkIssue168Transient(t *testing.T, operation string, fail func(context.Context) (string, int, error)) {
	t.Helper()
	const (
		initial = 2 * time.Second
		maximum = 5 * time.Second
	)
	var jitterInputs, sleeps []time.Duration
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{
		MaxAttempts:    6,
		InitialBackoff: initial,
		MaxBackoff:     maximum,
		Jitter: func(delay time.Duration) time.Duration {
			jitterInputs = append(jitterInputs, delay)
			return 3 * delay / 4
		},
		Sleep: func(ctx context.Context, delay time.Duration) error {
			sleeps = append(sleeps, delay)
			return ctx.Err()
		},
	}})
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	entry := issue168RemoteEntryPoint(t, adapter, operation)
	var attempts int
	adapter.runGitHook = func(ctx context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		if args[0] != operation {
			return issue168WorkspaceCommand(t, args)
		}
		require.Equal(t, entry.args, args, "each attempt must retain the original refspec and lease")
		require.NoError(t, parent.Err())
		require.NoError(t, ctx.Err(), "each attempt needs a live context")
		require.Len(t, sleeps, attempts, "backoff must occur before each additional attempt")
		attempts++
		if attempts <= 4 {
			stderr, exit, err := fail(ctx)
			return "", stderr, exit, err
		}
		return entry.stdout, "", 0, nil
	}

	require.NoError(t, entry.call(parent))
	assert.Equal(t, 5, attempts, "stop after the first success")
	assert.Equal(t, []time.Duration{initial, 2 * initial, maximum, maximum}, jitterInputs)
	assert.Equal(t, []time.Duration{1500 * time.Millisecond, 3 * time.Second, 3750 * time.Millisecond, 3750 * time.Millisecond}, sleeps)
}

type issue168EntryPoint struct {
	args   []string
	stdout string
	call   func(context.Context) error
}

func issue168RemoteEntryPoint(t *testing.T, adapter *CLIAdapter, operation string) issue168EntryPoint {
	t.Helper()
	const (
		branch = "feature/é"
		ref    = "refs/heads/" + branch
		oldSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)
	switch operation {
	case "push":
		return issue168EntryPoint{
			args: []string{"push", "--force-with-lease=" + ref + ":" + oldSHA, issue168Repo, retryTestSHA + ":" + ref},
			call: func(ctx context.Context) error {
				return adapter.PushCommit(ctx, "/ws", issue168Repo, branch, retryTestSHA, oldSHA, AuthConfig{})
			},
		}
	case "fetch":
		dir := t.TempDir()
		return issue168EntryPoint{
			args: []string{"fetch", "--no-tags", issue168Repo, "+" + ref + ":refs/remotes/sofa/base"},
			call: func(ctx context.Context) error {
				return adapter.PrepareWorkspace(ctx, issue168Repo, branch, retryTestSHA, dir, AuthConfig{})
			},
		}
	case "ls-remote":
		return issue168EntryPoint{
			args:   []string{"ls-remote", issue168Repo, ref},
			stdout: strings.Repeat(retryTestSHA+"\trefs/heads/sibling\n", 12) + retryTestSHA + "\t" + ref + "\n",
			call: func(ctx context.Context) error {
				sha, err := adapter.ResolveBranchSHA(ctx, issue168Repo, branch, AuthConfig{})
				if err == nil {
					assert.Equal(t, retryTestSHA, sha)
				}
				return err
			},
		}
	default:
		t.Fatalf("unexpected remote operation %q", operation)
		return issue168EntryPoint{}
	}
}

func issue168WorkspaceCommand(t *testing.T, args []string) (string, string, int, error) {
	t.Helper()
	switch args[0] {
	case "init", "config", "merge-base", "checkout":
		return "", "", 0, nil
	case "cat-file":
		return "commit\n", "", 0, nil
	default:
		t.Fatalf("unexpected workspace command %v", args)
		return "", "", -1, errors.New("unexpected workspace command")
	}
}

func TestCLIAdapterRemoteRetryPermanentErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, repo, stderr string
	}{
		{"http_401", issue168Repo, "fatal: unable to access 'https://example.test/repo.git/': The requested URL returned error: 401"},
		{"http_403_after_long_transient_diagnostics", issue168Repo, strings.Repeat("warning: connection reset by peer while reading proxy status\n", 12) +
			"fatal: unable to access 'https://example.test/repo.git/': The requested URL returned error: 403"},
		{"non_fast_forward", issue168Repo, "! [rejected] main -> main (non-fast-forward)\nerror: failed to push some refs"},
		{"invalid_url_reported_by_git", "https:///repo.git", "fatal: unable to access 'https:///repo.git/': URL using bad/illegal format or missing URL"},
		{"host_key_verification", "ssh://git@example.test/repo.git", "Host key verification failed.\nfatal: Could not read from remote repository."},
		{"tls_certificate_verify", issue168Repo, "fatal: unable to access 'https://example.test/repo.git/': server certificate verification failed. CAfile: none CRLfile: none"},
		{"tls_self_signed", issue168Repo, "fatal: unable to access 'https://example.test/repo.git/': SSL certificate problem: self-signed certificate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := issue168NoBackoffAdapter(t)
			wantErr := fmt.Errorf("git push: exit status 128 (%s)", tc.stderr)
			var attempts int
			adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
				assert.Equal(t, []string{"push", tc.repo, retryTestSHA + ":refs/heads/main"}, args)
				attempts++
				return "", tc.stderr, 128, wantErr
			}
			err := adapter.PushCommit(t.Context(), "/ws", tc.repo, "main", retryTestSHA, "", AuthConfig{})
			require.EqualError(t, err, wantErr.Error())
			assert.Equal(t, 1, attempts)
		})
	}
}

func TestCLIAdapterRemoteRetryRejectsMalformedURLBeforeInvocation(t *testing.T) {
	t.Parallel()
	adapter := issue168NoBackoffAdapter(t)
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		t.Fatalf("invalid URL reached Git command %v", args)
		return "", "", -1, errors.New("unexpected Git invocation")
	}
	err := adapter.PushCommit(t.Context(), "/ws", "https://example.test/%zz", "main", retryTestSHA, "", AuthConfig{})
	require.ErrorContains(t, err, "invalid repository url")
}

func TestCLIAdapterRemoteRetryParentContextStopsWithoutBackoff(t *testing.T) {
	t.Parallel()
	for _, wantErr := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(wantErr.Error(), func(t *testing.T) {
			for _, state := range []struct {
				name        string
				alreadyDone bool
			}{
				{name: "during_attempt"},
				{name: "before_first_attempt", alreadyDone: true},
			} {
				t.Run(state.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						checkIssue168ParentStops(t, wantErr, state.alreadyDone)
					})
				})
			}
		})
	}
}

func checkIssue168ParentStops(t *testing.T, wantErr error, alreadyDone bool) {
	t.Helper()
	parent, stop := context.WithCancel(t.Context())
	defer stop()
	if errors.Is(wantErr, context.DeadlineExceeded) {
		var cancelDeadline context.CancelFunc
		parent, cancelDeadline = context.WithTimeout(parent, 10*time.Second)
		defer cancelDeadline()
	} else if alreadyDone {
		stop()
	}
	if alreadyDone {
		<-parent.Done()
	}

	adapter := issue168NoBackoffAdapter(t)
	var attempts int
	adapter.runGitHook = func(ctx context.Context, _ string, _, _ []string, _ ...string) (string, string, int, error) {
		attempts++
		require.NoError(t, ctx.Err())
		if errors.Is(wantErr, context.Canceled) {
			stop()
		}
		<-parent.Done()
		// A transport failure racing with cancellation must not hide the parent's cause.
		return "", "fatal: connection reset by peer", 128, errors.New("fatal: connection reset by peer")
	}
	_, err := adapter.ResolveBranchSHA(parent, issue168Repo, "main", AuthConfig{})
	require.ErrorIs(t, err, wantErr)
	if alreadyDone {
		assert.Zero(t, attempts)
	} else {
		assert.Equal(t, 1, attempts)
	}
}

func TestCLIAdapterRemoteRetryDoesNotReplayLocalGit(t *testing.T) {
	t.Parallel()
	adapter := issue168NoBackoffAdapter(t)
	wantErr := errors.New("git rev-parse: fatal: connection reset by peer")
	var invocations int
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		assert.Equal(t, []string{"rev-parse", "HEAD"}, args)
		invocations++
		return "", "fatal: connection reset by peer", 128, wantErr
	}
	_, err := adapter.HeadSHA(t.Context(), "/ws")
	require.ErrorIs(t, err, wantErr)
	assert.Equal(t, 1, invocations)
}

func issue168NoBackoffAdapter(t *testing.T) *CLIAdapter {
	t.Helper()
	return NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{
		Sleep: func(_ context.Context, delay time.Duration) error {
			t.Errorf("unexpected backoff of %s", delay)
			return nil
		},
		Jitter: func(delay time.Duration) time.Duration { return delay },
	}})
}
