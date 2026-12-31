package sofahooks

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/testutil"
	"github.com/stretchr/testify/require"
)

func TestIssue197_PublicationRetryPreservesFrozenCommitAdversarial(t *testing.T) {
	// Probe 1: a competing Ensure in the same epoch cannot replace the pending commit.
	// Probe 2: the competing commit uses the same node, epoch, and ref.
	// Probe 3: the Git spy checks the exact frozen SHA sent on each read.
	// Probe 4: a failed ref read cannot release dependencies or trigger a push.
	// Probe 5: the production factory reloads pending publication from serialized actor state.
	t.Parallel()

	ctx := t.Context()
	candidate := run.PublicationCandidate{
		RunID: "run-197", Node: "worker.w1", RepoURL: "https://example.test/repo.git",
		WorkBranch: git.WorkBranchName("run-197", "worker.w1"), CandidateSHA: strings.Repeat("a", 40),
		BaseSHA: strings.Repeat("b", 40), Epoch: 3,
	}
	changed := candidate
	changed.CandidateSHA = strings.Repeat("c", 40)
	remote := &issue197PublicationGit{
		tip: candidate.CandidateSHA, readErr: errors.New("remote temporarily unreadable"),
		reads: testutil.NewCallSpy[[3]string](),
	}
	factory := NewPublicationControllerFactory(remote)
	state := actorrt.NewMemStateManager()
	const scope = "publication:worker.w1"
	ctrl, err := factory(state, scope)
	require.NoError(t, err)

	pending, err := ctrl.Ensure(ctx, candidate)
	require.NoError(t, err)
	require.Equal(t, run.PublicationResult{}, pending, "an unreadable ref does not confirm the frozen commit")
	readsBefore := remote.reads.Count()
	require.Positive(t, readsBefore)

	restarted, err := factory(state.SimulateDeactivate(), scope)
	require.NoError(t, err)
	remote.readErr = nil
	stale, err := restarted.Ensure(ctx, changed)
	require.ErrorIs(t, err, run.ErrStalePublicationCandidate)
	require.Equal(t, run.PublicationResult{Stale: true}, stale)
	require.Equal(t, readsBefore, remote.reads.Count(), "a competing SHA must not reach Git")

	confirmed, err := restarted.Ensure(ctx, candidate)
	require.NoError(t, err)
	require.Equal(t, run.PublicationResult{
		Confirmed: true, ConfirmedSHA: candidate.CandidateSHA, MergeReleased: true, DownstreamReleased: true,
	}, confirmed)
	require.Greater(t, remote.reads.Count(), readsBefore)
	for _, read := range remote.reads.Calls() {
		require.Equal(t, [3]string{candidate.RepoURL, candidate.WorkBranch, candidate.CandidateSHA}, read)
	}
	require.Zero(t, remote.pushes.Load(), "the publication hook only confirms the existing ref")
}

type issue197PublicationGit struct {
	git.GitAdapter
	tip     string
	readErr error
	reads   *testutil.CallSpy[[3]string]
	pushes  testutil.Counter
}

func (g *issue197PublicationGit) BranchContainsSHA(_ context.Context, repo, branch, sha string, _ git.AuthConfig) (string, bool, error) {
	g.reads.Record([3]string{repo, branch, sha})
	if g.readErr != nil {
		return "", false, g.readErr
	}
	return g.tip, g.tip == sha, nil
}

func (g *issue197PublicationGit) PushCommit(context.Context, string, string, string, string, string, git.AuthConfig) error {
	g.pushes.Inc()
	return nil
}
