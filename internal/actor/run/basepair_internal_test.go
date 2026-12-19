package run

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/plan"
)

// resolveWorkerBasePair resolves the (BasedSource, BaseSHA) dispatch pair as a single unit.
// A BaseSHA already locked by a merge rework (or by persisted state) keeps its paired source and
// only re-derives the source when the persisted one is empty, so the pair is never torn.
func resolveWorkerBasePair(
	rec *nodeStateRecord,
	mat WorkerConfig,
	resolveSHA func(basedSource string) (string, error),
) (string, string, error) {
	src, sha, _, err := resolveWorkerBasePairPending(rec, mat, func(basedSource string) (string, bool, error) {
		sha, rerr := resolveSHA(basedSource)
		return sha, false, rerr
	})
	return src, sha, err
}

// These cases pin the dispatch-side precedence of resolveWorkerBasePair, including the upstream refs
// that are missing or whitespace-only.

func TestResolveWorkerBasePair_LockedPairIgnoresBlankUpstreamRefs(t *testing.T) {
	rec := &nodeStateRecord{CanonicalAddress: "worker.a", BasedSource: "mergeBranch", BaseSHA: "shaMerge"}

	src, sha, err := resolveWorkerBasePair(rec, WorkerConfig{
		UpstreamRef: "   ",
		UpstreamSHA: "\t",
	}, func(string) (string, error) {
		t.Fatal("a locked pair must not need branch base resolution")
		return "", nil
	})
	require.NoError(t, err)
	assert.Equal(t, "mergeBranch", src)
	assert.Equal(t, "shaMerge", sha)
}

func TestResolveWorkerBasePair_LegacyLockedBaseFallsBackToUpstreamSHA(t *testing.T) {
	rec := &nodeStateRecord{CanonicalAddress: "worker.a", BaseSHA: "shaMerge"}

	src, sha, err := resolveWorkerBasePair(rec, WorkerConfig{
		UpstreamRef: "  ",
		UpstreamSHA: "shaUpstream",
	}, func(string) (string, error) {
		t.Fatal("a pinned upstream SHA must not need branch base resolution")
		return "", nil
	})
	require.NoError(t, err)
	assert.Equal(t, "shaUpstream", src)
	assert.Equal(t, "shaMerge", sha, "the locked base SHA must survive the source fallback")
}

func TestResolveWorkerBasePair_UnlockedWithoutUpstreamFailsBeforeMutation(t *testing.T) {
	rec := &nodeStateRecord{CanonicalAddress: "worker.plan"}

	src, sha, err := resolveWorkerBasePair(rec, WorkerConfig{
		UpstreamRef: " ",
		UpstreamSHA: "\t",
	}, func(string) (string, error) {
		t.Fatal("no resolution may be attempted without an upstream ref")
		return "", nil
	})
	require.EqualError(t, err, "worker.plan upstream must resolve to a branch/tag ref or commit SHA")
	assert.Empty(t, src)
	assert.Empty(t, sha)
	assert.Empty(t, rec.BasedSource, "the error must fire before the record is mutated")
	assert.Empty(t, rec.BaseSHA)
}

func TestResolveWorkerBasePair_UnlockedPinnedUpstreamSHA(t *testing.T) {
	rec := &nodeStateRecord{CanonicalAddress: "worker.plan"}

	src, sha, err := resolveWorkerBasePair(rec, WorkerConfig{
		UpstreamSHA: "  shaPin  ",
	}, func(string) (string, error) {
		t.Fatal("a pinned upstream SHA must not need branch base resolution")
		return "", nil
	})
	require.NoError(t, err)
	assert.Equal(t, "shaPin", src)
	assert.Equal(t, "shaPin", sha)
}

func TestResolveWorkerBasePair_UnlockedUpstreamRefResolvesTrimmedRef(t *testing.T) {
	rec := &nodeStateRecord{CanonicalAddress: "worker.plan"}

	var gotRef string
	src, sha, err := resolveWorkerBasePair(rec, WorkerConfig{
		UpstreamRef: "  refs/heads/main  ",
	}, func(ref string) (string, error) {
		gotRef = ref
		return "resolvedsha", nil
	})
	require.NoError(t, err)
	assert.Equal(t, "refs/heads/main", gotRef)
	assert.Equal(t, "refs/heads/main", src)
	assert.Equal(t, "resolvedsha", sha)
}

// TestResolveWorkerBasePair_WhitespaceOnlyPersistedSHAIsUnlocked pins the trimmed-nonblank
// normalisation: a whitespace-only persisted BaseSHA is not a locked base, so both fields are derived.
func TestResolveWorkerBasePair_WhitespaceOnlyPersistedSHAIsUnlocked(t *testing.T) {
	rec := &nodeStateRecord{
		CanonicalAddress: "worker.a",
		BasedSource:      "  refs/heads/stale  ",
		BaseSHA:          "  \t ",
	}

	src, sha, err := resolveWorkerBasePair(rec, WorkerConfig{
		UpstreamRef: "refs/heads/main",
		UpstreamSHA: "shaUpstream",
	}, func(string) (string, error) {
		t.Fatal("a pinned upstream SHA must not need branch base resolution")
		return "", nil
	})
	require.NoError(t, err)
	assert.Equal(t, "refs/heads/main", src, "an unlocked pair ignores the stale persisted ref")
	assert.Equal(t, "shaUpstream", sha)
}

// TestResolveWorkerBasePair_WhitespaceOnlyPersistedRefIsLegacy pins the other half of the
// normalisation: a whitespace-only persisted ref is treated as absent, so the pair is legacy.
func TestResolveWorkerBasePair_WhitespaceOnlyPersistedRefIsLegacy(t *testing.T) {
	rec := &nodeStateRecord{CanonicalAddress: "worker.a", BasedSource: " \t ", BaseSHA: "shaMerge"}

	src, sha, err := resolveWorkerBasePair(rec, WorkerConfig{
		UpstreamRef: "refs/heads/plan",
	}, func(string) (string, error) {
		t.Fatal("a locked base SHA must not need branch base resolution")
		return "", nil
	})
	require.NoError(t, err)
	assert.Equal(t, "refs/heads/plan", src)
	assert.Equal(t, "shaMerge", sha, "the locked base SHA must survive the ref fallback")
}

// TestPrepareWorkerDispatchLocked_ResolverErrorLeavesRecordUntouched protects the *actual* dispatch
// record: when resolveBranchBaseSHA fails, the pair, repo URL, work branch and epoch must all stay
// untouched and no dispatch may be staged.
func TestPrepareWorkerDispatchLocked_ResolverErrorLeavesRecordUntouched(t *testing.T) {
	resolveErr := errors.New("branch lookup unavailable")
	actor := &RunActor{opts: RunOptions{GitAdapter: stubGitAdapter{resolveErr: resolveErr}}}

	st := &persistedRunState{RunID: "run-dispatch-error"}
	rec := &nodeStateRecord{CanonicalAddress: "worker.demo"}
	res := &reconcilePlanResult{}
	out := res.dispatches

	_, err := actor.prepareWorkerDispatchLocked(context.Background(), st, nil, nil, nil, nil, nil,
		plan.NodeSpec{}, rec, WorkerConfig{UpstreamRef: "  refs/heads/unknown  "}, nil, res)

	require.Error(t, err)
	require.Equal(t, resolveErr, err, "the resolver error must surface unchanged")
	assert.Empty(t, out, "a resolution error must not stage a dispatch")
	assert.Empty(t, rec.BasedSource, "the dispatch record pair must stay untouched")
	assert.Empty(t, rec.BaseSHA)
	assert.Empty(t, rec.RepoURL)
	assert.Empty(t, rec.WorkBranch)
	assert.Equal(t, uint64(0), rec.CurrentEpoch)
}

// TestPrepareWorkerDispatchLocked_UnresolvableUpstreamLeavesRecordUntouched pins the exact
// pre-existing error text and proves it fires before the dispatch record is mutated.
func TestPrepareWorkerDispatchLocked_UnresolvableUpstreamLeavesRecordUntouched(t *testing.T) {
	actor := &RunActor{opts: RunOptions{GitAdapter: stubGitAdapter{}}}

	st := &persistedRunState{RunID: "run-dispatch-missing"}
	rec := &nodeStateRecord{CanonicalAddress: "worker.demo"}
	res := &reconcilePlanResult{}
	out := res.dispatches

	_, err := actor.prepareWorkerDispatchLocked(context.Background(), st, nil, nil, nil, nil, nil,
		plan.NodeSpec{}, rec, WorkerConfig{UpstreamRef: "  ", UpstreamSHA: "\t"}, nil, res)

	require.EqualError(t, err, "worker.demo upstream must resolve to a branch/tag ref or commit SHA")
	assert.Empty(t, out)
	assert.Empty(t, rec.BasedSource)
	assert.Empty(t, rec.BaseSHA)
	assert.Empty(t, rec.RepoURL)
	assert.Empty(t, rec.WorkBranch)
	assert.Equal(t, uint64(0), rec.CurrentEpoch)
}

// stubGitAdapter satisfies git.GitAdapter by embedding the interface: only ResolveBranchSHA is exercised
// by the dispatch pair resolution, and every other method panics if the code under test starts calling
// an unexpected boundary.
type stubGitAdapter struct {
	git.GitAdapter
	resolveErr error
}

func (s stubGitAdapter) ResolveBranchSHA(context.Context, string, string, git.AuthConfig) (string, error) {
	return "", s.resolveErr
}
