package publication_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/gen/publication"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/nib/actorrt"
)

const (
	shaV1 = "1111111111111111111111111111111111111111"
	shaV2 = "2222222222222222222222222222222222222222"
)

// controllableGit is a minimal Git boundary whose remote branch tips and read
// availability are controlled by the test. Every non-publication method is a
// safe stub.
type controllableGit struct {
	mu       sync.Mutex
	tips     map[string]string
	readsErr error
	pushes   []string
}

func newControllableGit() *controllableGit {
	return &controllableGit{tips: map[string]string{}}
}

func (g *controllableGit) setTip(repoURL, branch, sha string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.tips[repoURL+"\x00"+branch] = sha
}

func (g *controllableGit) setReadErr(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.readsErr = err
}

func (g *controllableGit) ResolveBranchSHA(_ context.Context, repoURL, branch string, _ git.AuthConfig) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.readsErr != nil {
		return "", g.readsErr
	}
	return g.tips[repoURL+"\x00"+branch], nil
}

func (g *controllableGit) PrepareWorkspace(context.Context, string, string, string, string, git.AuthConfig) error {
	return nil
}
func (g *controllableGit) HeadSHA(context.Context, string) (string, error) { return "", nil }
func (g *controllableGit) StatusPaths(context.Context, string) ([]git.ChangedPath, error) {
	return nil, nil
}
func (g *controllableGit) RevertPaths(context.Context, string, []string) error { return nil }
func (g *controllableGit) CommitAllAndPush(context.Context, string, string, string, string, git.AuthConfig) (string, bool, error) {
	return "", false, nil
}

func (g *controllableGit) PushCommit(_ context.Context, _, repoURL, branch, commitSHA, expectedOld string, _ git.AuthConfig) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	key := repoURL + "\x00" + branch
	tip := g.tips[key]
	if tip != "" || expectedOld != "" {
		if expectedOld == "" {
			return fmt.Errorf("remote branch %s already exists at %s", branch, tip)
		}
		if tip != expectedOld {
			return fmt.Errorf("stale info: remote branch %s is %s, expected %s", branch, tip, expectedOld)
		}
	}
	g.pushes = append(g.pushes, branch+"@"+commitSHA)
	g.tips[key] = commitSHA
	return nil
}

func (g *controllableGit) BranchContainsSHA(_ context.Context, repoURL, branch, targetSHA string, _ git.AuthConfig) (string, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.readsErr != nil {
		return "", false, g.readsErr
	}
	tip := g.tips[repoURL+"\x00"+branch]
	return tip, tip != "" && tip == targetSHA, nil
}

func (g *controllableGit) SquashCommitsSinceBase(_ context.Context, _, baseSHA, headSHA, _ string) (string, bool, error) {
	return headSHA, baseSHA != headSHA, nil
}
func (g *controllableGit) DeleteRemoteBranch(context.Context, string, string, git.AuthConfig) error {
	return nil
}
func (g *controllableGit) RebaseCandidate(context.Context, string, string, string, string, git.AuthConfig) (git.RebaseOutcome, error) {
	return git.RebaseOutcome{}, nil
}
func (g *controllableGit) IntegrateCandidate(context.Context, string, string, string, string, git.MergeStrategy, string, git.AuthConfig) (git.RebaseOutcome, error) {
	return git.RebaseOutcome{}, nil
}

func candidate(epoch uint64, sha string) publication.Candidate {
	return publication.Candidate{
		RunID:        "run-1",
		Node:         "worker.w1",
		RepoURL:      "https://example.test/repo.git",
		WorkBranch:   "sofa/work/run-1/worker.w1",
		CandidateSHA: sha,
		BaseSHA:      "0000000000000000000000000000000000000000",
		Epoch:        epoch,
	}
}

func newProductionController(t *testing.T, sm *actorrt.MemStateManager, g *controllableGit) *publication.Controller {
	t.Helper()
	ctrl, err := publication.NewController(publication.ControllerOptions{
		Git:          g,
		StateManager: publication.ScopedStateManager(sm, "publication:worker.w1"),
		ActorID:      "n1",
	})
	require.NoError(t, err)
	return ctrl
}

func TestProductionController_LateEpochOneCannotConfirmOrReleaseAfterV2(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	g := newControllableGit()
	ctrl := newProductionController(t, sm, g)

	g.setTip(candidate(1, shaV1).RepoURL, candidate(1, shaV1).WorkBranch, shaV1)
	v1, err := ctrl.Ensure(ctx, candidate(1, shaV1))
	require.NoError(t, err)
	require.True(t, v1.Confirmed)
	require.True(t, v1.MergeReleased)
	require.True(t, v1.DownstreamReleased)

	g.setTip(candidate(2, shaV2).RepoURL, candidate(2, shaV2).WorkBranch, shaV2)
	v2, err := ctrl.Ensure(ctx, candidate(2, shaV2))
	require.NoError(t, err)
	require.True(t, v2.Confirmed)
	assert.Equal(t, shaV2, v2.ConfirmedSHA)

	// A late epoch-1 report must not confirm or release anything.
	late, err := ctrl.Ensure(ctx, candidate(1, shaV1))
	require.Error(t, err)
	assert.True(t, errors.Is(err, publication.ErrStaleCandidate))
	assert.False(t, late.Confirmed)
	assert.False(t, late.MergeReleased)
	assert.False(t, late.DownstreamReleased)

	// A late epoch-1 Git push is a stale CAS write and cannot rewind v2.
	err = g.PushCommit(ctx, "/workspace", candidate(1, shaV1).RepoURL, candidate(1, shaV1).WorkBranch, shaV1, shaV1, git.AuthConfig{})
	require.Error(t, err)
	tip, _, err := g.BranchContainsSHA(ctx, candidate(1, shaV1).RepoURL, candidate(1, shaV1).WorkBranch, shaV2, git.AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, shaV2, tip, "the shared branch must stay on the confirmed v2 tip")

	c := publication.ScopedStateManager(sm, "publication:worker.w1")
	a := publication.NewPublicationActor(publication.Options{})
	a.SetStateManager(c)
	state, err := a.GetPublicationState(ctx, publication.PublicationGetStateRequest{})
	require.NoError(t, err)
	assert.Equal(t, "v2", state.ConfirmedVersion)
	assert.Equal(t, uint64(1), state.MergeReleaseCount)
	assert.Equal(t, uint64(1), state.DownstreamReleaseCount)
}

func TestProductionController_RestartConfirmsPublishedV2Once(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	g := newControllableGit()
	cand := candidate(2, shaV2)
	g.setTip(cand.RepoURL, cand.WorkBranch, shaV2)

	// Git already published v2, but the confirmation read is lost.
	g.setReadErr(errors.New("remote temporarily unreadable"))
	ctrl := newProductionController(t, sm, g)
	first, err := ctrl.Ensure(ctx, cand)
	require.NoError(t, err)
	assert.False(t, first.Confirmed, "an unreadable remote must not confirm publication")

	// Control-plane restart: a new controller/actor instance shares only durable state.
	g.setReadErr(nil)
	restarted := newProductionController(t, sm, g)
	resumed, err := restarted.Ensure(ctx, cand)
	require.NoError(t, err)
	require.True(t, resumed.Confirmed)
	assert.Equal(t, shaV2, resumed.ConfirmedSHA)
	assert.True(t, resumed.MergeReleased)
	assert.True(t, resumed.DownstreamReleased)

	again, err := restarted.Ensure(ctx, cand)
	require.NoError(t, err)
	require.True(t, again.Confirmed)

	a := publication.NewPublicationActor(publication.Options{})
	a.SetStateManager(publication.ScopedStateManager(sm, "publication:worker.w1"))
	state, err := a.GetPublicationState(ctx, publication.PublicationGetStateRequest{})
	require.NoError(t, err)
	assert.Equal(t, "v2", state.ConfirmedVersion)
	assert.Equal(t, uint64(1), state.MergeReleaseCount, "duplicate retries must not release Merge twice")
	assert.Equal(t, uint64(1), state.DownstreamReleaseCount, "duplicate retries must not release downstream twice")
	assert.True(t, strings.EqualFold(shaV2, resumed.ConfirmedSHA))
}

const (
	shaV3  = "3333333333333333333333333333333333333333"
	shaV4  = "4444444444444444444444444444444444444444"
	shaV5  = "5555555555555555555555555555555555555555"
	shaV10 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func publicationStateFor(t *testing.T, sm *actorrt.MemStateManager) *publication.PublicationStateResponse {
	t.Helper()
	a := publication.NewPublicationActor(publication.Options{})
	a.SetStateManager(publication.ScopedStateManager(sm, "publication:worker.w1"))
	state, err := a.GetPublicationState(context.Background(), publication.PublicationGetStateRequest{})
	require.NoError(t, err)
	return state
}

func expectedModelVersion(epoch uint64) string {
	if epoch%2 == 1 {
		return "v1"
	}
	return "v2"
}

func ensurePublished(t *testing.T, ctrl *publication.Controller, g *controllableGit, epoch uint64, sha string) publication.Result {
	t.Helper()
	cand := candidate(epoch, sha)
	g.setTip(cand.RepoURL, cand.WorkBranch, sha)
	res, err := ctrl.Ensure(context.Background(), cand)
	require.NoError(t, err, "epoch %d must publish successfully", epoch)
	require.False(t, errors.Is(err, publication.ErrUnsupportedEpoch))
	require.True(t, res.Confirmed, "epoch %d must confirm", epoch)
	require.Equal(t, sha, res.ConfirmedSHA)
	require.True(t, res.MergeReleased, "epoch %d must release Merge", epoch)
	require.True(t, res.DownstreamReleased, "epoch %d must release downstream", epoch)
	return res
}

func TestProductionController_PublishesAtMonotonicEpochsBeyondModelBound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	g := newControllableGit()
	ctrl := newProductionController(t, sm, g)

	for _, tc := range []struct {
		epoch uint64
		sha   string
	}{
		{epoch: 3, sha: shaV3},
		{epoch: 4, sha: shaV4},
		{epoch: 5, sha: shaV5},
		{epoch: 10, sha: shaV10},
	} {
		ensurePublished(t, ctrl, g, tc.epoch, tc.sha)
		state := publicationStateFor(t, sm)
		assert.Equal(t, expectedModelVersion(tc.epoch), state.ConfirmedVersion,
			"epoch %d must use the matching finite model slot", tc.epoch)
		assert.Equal(t, uint64(1), state.MergeReleaseCount,
			"each fresh generation must release Merge exactly once")
		assert.Equal(t, uint64(1), state.DownstreamReleaseCount,
			"each fresh generation must release downstream exactly once")
	}

	tip, _, err := g.BranchContainsSHA(ctx, candidate(1, shaV10).RepoURL,
		candidate(1, shaV10).WorkBranch, shaV10, git.AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, shaV10, tip, "the shared branch must stay on the newest confirmed epoch")
}

func TestProductionController_RejectsStaleEpochAfterNewerPublication(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	g := newControllableGit()
	ctrl := newProductionController(t, sm, g)

	ensurePublished(t, ctrl, g, 3, shaV3)
	ensurePublished(t, ctrl, g, 5, shaV5)

	for _, staleEpoch := range []uint64{2, 3, 4} {
		res, err := ctrl.Ensure(ctx, candidate(staleEpoch, shaV3))
		require.Error(t, err, "epoch %d is older than the current epoch 5", staleEpoch)
		assert.True(t, errors.Is(err, publication.ErrStaleCandidate))
		assert.True(t, res.Stale)
		assert.False(t, res.Confirmed)
		assert.False(t, res.MergeReleased)
		assert.False(t, res.DownstreamReleased)
	}

	state := publicationStateFor(t, sm)
	assert.Equal(t, "v1", state.ConfirmedVersion, "the newer epoch 5 generation must stay confirmed")
	assert.Equal(t, uint64(1), state.MergeReleaseCount)
	assert.Equal(t, uint64(1), state.DownstreamReleaseCount)

	tip, _, err := g.BranchContainsSHA(ctx, candidate(1, shaV5).RepoURL,
		candidate(1, shaV5).WorkBranch, shaV5, git.AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, shaV5, tip, "a stale epoch must never rewind the confirmed branch tip")
}

func TestProductionController_IdempotentRetryAtEpochThree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	g := newControllableGit()
	ctrl := newProductionController(t, sm, g)

	first := ensurePublished(t, ctrl, g, 3, shaV3)
	for attempt := 0; attempt < 3; attempt++ {
		again, err := ctrl.Ensure(ctx, candidate(3, shaV3))
		require.NoError(t, err)
		require.True(t, again.Confirmed)
		assert.Equal(t, first.ConfirmedSHA, again.ConfirmedSHA)
		assert.True(t, again.MergeReleased)
		assert.True(t, again.DownstreamReleased)
	}

	restarted := newProductionController(t, sm, g)
	resumed, err := restarted.Ensure(ctx, candidate(3, shaV3))
	require.NoError(t, err, "a restart must resume epoch 3 without re-admitting a new generation")
	require.True(t, resumed.Confirmed)
	assert.Equal(t, shaV3, resumed.ConfirmedSHA)

	state := publicationStateFor(t, sm)
	assert.Equal(t, "v1", state.ConfirmedVersion)
	assert.Equal(t, uint64(1), state.MergeReleaseCount, "idempotent retries must not double-release Merge")
	assert.Equal(t, uint64(1), state.DownstreamReleaseCount, "idempotent retries must not double-release downstream")
}

func TestProductionController_SameEpochDifferentSHAIsStale(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	g := newControllableGit()
	ctrl := newProductionController(t, sm, g)

	ensurePublished(t, ctrl, g, 3, shaV3)

	res, err := ctrl.Ensure(ctx, candidate(3, shaV4))
	require.Error(t, err)
	assert.True(t, errors.Is(err, publication.ErrStaleCandidate))
	assert.True(t, res.Stale)
	assert.False(t, res.Confirmed)
}
