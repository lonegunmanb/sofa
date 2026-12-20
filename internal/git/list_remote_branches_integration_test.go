//go:build integration

package git

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCLIAdapterListRemoteBranchesWithPrefixBareGitIntegration(t *testing.T) {
	ctx := context.Background()
	bareDir, _, baseSHA := initBareRepoWithBaseCommit(t)

	for _, branch := range []string{
		"sofa/ckpt/run-1/worker_a/g1-a1/e1",
		"sofa/candidate/run-1/worker_a/g1-a1/e1",
		"sofa/ckpt/run-10/worker_a/g1-a1/e1",
		"sofa/work/run-1/worker_a",
	} {
		runTestGit(t, bareDir, "-c", "safe.bareRepository=all", "update-ref", "refs/heads/"+branch, baseSHA)
	}

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	got, err := adapter.ListRemoteBranchesWithPrefix(
		ctx,
		bareDir,
		[]string{"sofa/ckpt/run-1/", "sofa/candidate/run-1/"},
		AuthConfig{},
	)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"sofa/candidate/run-1/worker_a/g1-a1/e1",
		"sofa/ckpt/run-1/worker_a/g1-a1/e1",
	}, got)
	for _, unwanted := range []string{
		"main",
		"sofa/ckpt/run-10/worker_a/g1-a1/e1",
		"sofa/work/run-1/worker_a",
	} {
		assert.NotContains(t, got, unwanted)
	}

	for _, unsafePrefix := range []string{"-foo/", "sofa/ckpt/*/", "sofa/ckpt/run-1"} {
		_, err := adapter.ListRemoteBranchesWithPrefix(ctx, bareDir, []string{unsafePrefix}, AuthConfig{})
		require.Error(t, err, "unsafe prefix %q must be rejected", unsafePrefix)
	}
	refs := runTestGit(t, bareDir, "-c", "safe.bareRepository=all", "for-each-ref", "--format=%(refname)", "refs/heads/")
	assert.Contains(t, strings.Split(refs, "\n"), "refs/heads/main")
}
