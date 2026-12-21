package git

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCLIAdapterListRemoteBranchesWithPrefixUsesSafeLsRemoteAndExactBoundary(t *testing.T) {
	t.Parallel()

	var calls [][]string
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{MaxAttempts: 1}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		calls = append(calls, slices.Clone(args))
		stdout := strings.Join([]string{
			branchDeleteTestSHA + "\trefs/heads/sofa/ckpt/run-1/worker_a/g1-a1/e1",
			branchDeleteTestSHA + "\trefs/heads/sofa/candidate/run-1/worker_a/g1-a1/e1",
			branchDeleteTestSHA + "\trefs/heads/sofa/ckpt/run-10/worker_a/g1-a1/e1",
			branchDeleteTestSHA + "\trefs/heads/sofa/work/run-1/worker_a",
			branchDeleteTestSHA + "\trefs/heads/main",
			branchDeleteTestSHA + "\trefs/heads/sofa/ckpt/run-1/worker_a/g1-a1/e1",
			"malformed-line",
			branchDeleteTestSHA + "\trefs/tags/sofa/ckpt/run-1/tag",
		}, "\n")
		return stdout, "", 0, nil
	}

	got, err := adapter.ListRemoteBranchesWithPrefix(
		context.Background(),
		"https://example.com/repo.git",
		[]string{"sofa/ckpt/run-1/", "sofa/candidate/run-1/", "sofa/ckpt/run-1/"},
		AuthConfig{},
	)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"sofa/candidate/run-1/worker_a/g1-a1/e1",
		"sofa/ckpt/run-1/worker_a/g1-a1/e1",
	}, got)
	require.Len(t, calls, 1)
	assert.Equal(t, []string{
		"ls-remote",
		"--heads",
		"--",
		"https://example.com/repo.git",
		"refs/heads/sofa/ckpt/run-1/*",
		"refs/heads/sofa/candidate/run-1/*",
	}, calls[0])
}

func TestCLIAdapterListRemoteBranchesWithPrefixRejectsUnsafeInputs(t *testing.T) {
	t.Parallel()

	hookCalled := false
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{MaxAttempts: 1}})
	adapter.runGitHook = func(context.Context, string, []string, []string, ...string) (string, string, int, error) {
		hookCalled = true
		return branchDeleteTestSHA + "\trefs/heads/main\n", "", 0, nil
	}

	_, err := adapter.ListRemoteBranchesWithPrefix(
		context.Background(), "--upload-pack=evil", []string{"sofa/ckpt/run-1/"}, AuthConfig{},
	)
	require.Error(t, err, "option-injecting repo URL must be rejected")

	invalidPrefixes := []string{
		"",
		"-foo/",
		"--upload-pack=evil/",
		"sofa/ckpt/*/",
		"sofa/ckpt/?/",
		"sofa/ckpt/[a]/",
		"sofa/ckpt/run-1",
		"sofa/ckpt/run 1/",
		"sofa/ckpt/run-1/\n",
		"sofa/ckpt/../evil/",
		"sofa/ckpt//",
		"sofa/ckpt/./",
	}
	for _, prefix := range invalidPrefixes {
		_, err := adapter.ListRemoteBranchesWithPrefix(
			context.Background(), "https://example.com/repo.git", []string{prefix}, AuthConfig{},
		)
		require.Error(t, err, "prefix %q must be rejected", prefix)
	}
	assert.False(t, hookCalled, "invalid inputs must be rejected before invoking git")

	got, err := adapter.ListRemoteBranchesWithPrefix(
		context.Background(), "https://example.com/repo.git", nil, AuthConfig{},
	)
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.False(t, hookCalled, "empty prefixes must not invoke git")
}

func TestCLIAdapterListRemoteBranchesWithPrefixPropagatesRemoteErrors(t *testing.T) {
	t.Parallel()

	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{MaxAttempts: 1}})
	adapter.runGitHook = func(context.Context, string, []string, []string, ...string) (string, string, int, error) {
		return "", "fatal: remote failure", 128, errors.New("remote failed")
	}

	_, err := adapter.ListRemoteBranchesWithPrefix(
		context.Background(),
		"https://example.com/repo.git",
		[]string{"sofa/ckpt/run-1/"},
		AuthConfig{},
	)
	require.Error(t, err)
}
