package runner_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

const (
	mergeVersionBase = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	mergeVersionV1   = "1111111111111111111111111111111111111111"
	mergeVersionV2   = "2222222222222222222222222222222222222222"
)

// mismatchIntegrator reproduces a branch whose fetched tip is v1 while the
// publication-confirmed version is v2.
type mismatchIntegrator struct {
	expected string
	actual   string
	calls    int
}

func (m *mismatchIntegrator) ResolveBranchSHA(context.Context, string, string, git.AuthConfig) (string, error) {
	return mergeVersionBase, nil
}
func (m *mismatchIntegrator) PrepareWorkspace(context.Context, string, string, string, string, git.AuthConfig) error {
	return nil
}
func (m *mismatchIntegrator) HeadSHA(context.Context, string) (string, error) { return "", nil }
func (m *mismatchIntegrator) StatusPaths(context.Context, string) ([]git.ChangedPath, error) {
	return nil, nil
}
func (m *mismatchIntegrator) RevertPaths(context.Context, string, []string) error { return nil }
func (m *mismatchIntegrator) CommitAllAndPush(context.Context, string, string, string, string, git.AuthConfig) (string, bool, error) {
	return "", false, nil
}
func (m *mismatchIntegrator) PushCommit(context.Context, string, string, string, string, string, git.AuthConfig) error {
	return nil
}
func (m *mismatchIntegrator) BranchContainsSHA(context.Context, string, string, string, git.AuthConfig) (string, bool, error) {
	return mergeVersionBase, false, nil
}
func (m *mismatchIntegrator) SquashCommitsSinceBase(context.Context, string, string, string, string) (string, bool, error) {
	return "", false, nil
}
func (m *mismatchIntegrator) DeleteRemoteBranch(context.Context, string, string, git.AuthConfig) error {
	return nil
}
func (m *mismatchIntegrator) RebaseCandidate(context.Context, string, string, string, string, git.AuthConfig) (git.RebaseOutcome, error) {
	return git.RebaseOutcome{}, nil
}
func (m *mismatchIntegrator) IntegrateCandidate(context.Context, string, string, string, string, git.MergeStrategy, string, git.AuthConfig) (git.RebaseOutcome, error) {
	return git.RebaseOutcome{}, errors.New("unverified integration must not run")
}
func (m *mismatchIntegrator) IntegrateCandidateAt(_ context.Context, _, _, _, expected string, _ git.MergeStrategy, _ string, _ git.AuthConfig) (git.RebaseOutcome, error) {
	m.calls++
	m.expected = expected
	return git.RebaseOutcome{}, &git.CandidateVersionMismatchError{Expected: expected, Actual: m.actual}
}

func TestExecuteMergeCandidate_RejectsMismatchedPublishedVersion(t *testing.T) {
	t.Parallel()
	adapter := &mismatchIntegrator{actual: mergeVersionV1}
	res, err := runner.ExecuteMergeCandidate(context.Background(), runner.MergeCandidateRequest{
		RunID:              "run-1",
		MergeNodeAddr:      "merge.integrate",
		Epoch:              1,
		RepoURL:            "https://example.test/repo.git",
		BasedSource:        "main",
		BaseSHA:            mergeVersionBase,
		CandidateBranch:    "sofa/work/run-1/worker.w1",
		CandidateCommitSHA: mergeVersionV2,
		Strategy:           "rebase",
		GitAdapter:         adapter,
	})
	require.Error(t, err)
	assert.Equal(t, 1, adapter.calls, "Merge must use the expected-version integrator")
	assert.Equal(t, mergeVersionV2, adapter.expected)
	assert.Contains(t, err.Error(), mergeVersionV2)
	assert.Contains(t, err.Error(), mergeVersionV1)
	assert.True(t, strings.Contains(err.Error(), "expected "+mergeVersionV2) &&
		strings.Contains(err.Error(), "actual "+mergeVersionV1), "the error must name expected vs actual")
	assert.Empty(t, res.MergedCommitSHA)
}
