package run

import (
	"strings"
	"testing"
	"time"

	mergeapi "github.com/lonegunmanb/sofa/internal/actor/merge"
	gitx "github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const issue106TestSHA = "1111111111111111111111111111111111111111"

func newIssue106NibWorkerRecord(runID string) (*persistedRunState, *nodeStateRecord) {
	const addr = "worker_w1"
	rec := &nodeStateRecord{
		Address:          addr,
		CanonicalAddress: addr,
		Kind:             "worker",
		Status:           node.StatusRunning,
		CurrentEpoch:     2,
		RepoURL:          "https://github.com/example/sofa.git",
		TaskID:           "task-1",
		Generation:       2,
	}
	st := &persistedRunState{
		RunID:  runID,
		Status: RunStatusRunning,
		Nodes:  map[string]*nodeStateRecord{addr: rec},
	}
	return st, rec
}

func TestIssue106NibWorkerAdoptionDefersSuccessUntilPromotion(t *testing.T) {
	t.Parallel()
	st, rec := newIssue106NibWorkerRecord("run-106-adopt")
	applyNibTerminalAdoptionLocked(st, rec, nibTerminalAdoption{
		RunID: "run-106-adopt", NodeAddr: rec.CanonicalAddress, TaskID: rec.TaskID,
		Generation: 2, Attempt: 1, Status: model.TaskStatusSucceeded, FinishedAt: time.Now().UTC(),
	})

	wantCandidate := runner.AttemptScopedBranch(
		gitx.CandidateBranchName(runBranchNamespaces, "run-106-adopt", rec.CanonicalAddress, 2),
		2, 1,
	)
	assert.Equal(t, wantCandidate, rec.CandidateBranch)
	assert.Equal(t, gitx.WorkBranchName(runBranchNamespaces, "run-106-adopt", rec.CanonicalAddress), rec.WorkBranch)
	assert.True(t, rec.WorkPromotionPending)
	assert.Equal(t, node.StatusRunning, rec.Status,
		"a nib worker must not become SUCCEEDED before the shared sofa/work ref is confirmed")
	assert.Empty(t, rec.CommitSHA, "the candidate commit must be resolved before promotion")
	assert.False(t, workPromotionPublished(st, rec))
}

func TestIssue106NibWorkerAdoptionAttemptZeroKeepsLegacySuccess(t *testing.T) {
	t.Parallel()
	st, rec := newIssue106NibWorkerRecord("run-106-legacy")
	applyNibTerminalAdoptionLocked(st, rec, nibTerminalAdoption{
		RunID: "run-106-legacy", NodeAddr: rec.CanonicalAddress, TaskID: rec.TaskID,
		Generation: 2, Attempt: 0, Status: model.TaskStatusSucceeded, FinishedAt: time.Now().UTC(),
	})
	assert.Equal(t, node.StatusSucceeded, rec.Status)
	assert.False(t, rec.WorkPromotionPending)
	assert.Empty(t, rec.CandidateBranch)
	assert.True(t, workPromotionPublished(st, rec))
}

func TestIssue106WorkPromotionPublishedRequiresExactConfirmedSHA(t *testing.T) {
	t.Parallel()
	st, rec := newIssue106NibWorkerRecord("run-106-published")
	applyNibTerminalAdoptionLocked(st, rec, nibTerminalAdoption{
		RunID: "run-106-published", NodeAddr: rec.CanonicalAddress, TaskID: rec.TaskID,
		Generation: 2, Attempt: 1, Status: model.TaskStatusSucceeded, FinishedAt: time.Now().UTC(),
	})
	rec.CommitSHA = issue106TestSHA
	assert.False(t, workPromotionPublished(st, rec), "a pending node without a promotion record is not published")

	key := workPromotionKey(rec.RepoURL, rec.WorkBranch)
	otherSHA := "2222222222222222222222222222222222222222"
	st.WorkPromotions = map[string]workPromotionRecord{
		key: {RepoURL: rec.RepoURL, TargetRef: rec.WorkBranch, PromotedSHA: otherSHA},
	}
	assert.False(t, workPromotionPublished(st, rec), "an older remote tip must not satisfy a newer candidate commit")

	st.WorkPromotions[key] = workPromotionRecord{
		RepoURL: rec.RepoURL, TargetRef: rec.WorkBranch, PromotedSHA: issue106TestSHA, InFlightSHA: issue106TestSHA,
	}
	assert.False(t, workPromotionPublished(st, rec), "an in-flight promotion is not yet confirmed")

	st.WorkPromotions[key] = workPromotionRecord{
		RepoURL: rec.RepoURL, TargetRef: rec.WorkBranch, PromotedSHA: issue106TestSHA,
	}
	assert.True(t, workPromotionPublished(st, rec))
}

func newIssue106MergeRecord(runID, addr string) (*persistedRunState, *nodeStateRecord, string, string) {
	shared := gitx.WorkBranchName(runBranchNamespaces, runID, addr)
	scoped := runner.AttemptScopedBranch(shared, 2, 1)
	rec := &nodeStateRecord{
		Address:          addr,
		CanonicalAddress: addr,
		Kind:             "merge",
		Status:           node.StatusRunning,
		CurrentEpoch:     2,
		RepoURL:          "https://github.com/example/sofa.git",
		WorkBranch:       shared,
		LatestTargetSHA:  issue106TestSHA,
		SourcesKnown:     true,
		ExpectedSources:  []string{"worker.a"},
		MergeCandidates: map[string]MergeCandidateTrack{
			"worker.a": {State: protocol.MergeTrackEnqueued, SourceEpoch: 1},
		},
		EnqueuedSources: map[string]string{"worker.a": string(protocol.MergeTrackEnqueued)},
	}
	st := &persistedRunState{
		RunID:  runID,
		Status: RunStatusRunning,
		Nodes:  map[string]*nodeStateRecord{addr: rec},
	}
	return st, rec, shared, scoped
}

func issue106MergeNotice(runID, addr, branch, rawBranch string) *mergeapi.MergeCandidateNotification {
	return &mergeapi.MergeCandidateNotification{
		RunID:          runID,
		MergeNodeAddr:  addr,
		MergeEpoch:     2,
		SourceNodeAddr: "worker.a",
		SourceEpoch:    1,
		TargetBranch:   branch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    rawBranch,
			LatestTargetSHA: issue106TestSHA,
			MergedCommitSHA: issue106TestSHA,
		},
		OccurredAt: time.Now().UTC(),
	}
}

func TestIssue106MergeScopedTargetNormalizesAndGatesSharedPromotion(t *testing.T) {
	t.Parallel()
	const (
		runID = "run-106-merge"
		addr  = "merge_integrate"
	)
	st, rec, shared, scoped := newIssue106MergeRecord(runID, addr)
	notice := issue106MergeNotice(runID, addr, shared, scoped)

	_, shouldReconcile := applyMergeCompletedNotice(st, rec, notice, newMergeNoticeView(rec, notice))
	require.True(t, shouldReconcile)
	assert.Equal(t, scoped, rec.CandidateBranch)
	assert.Equal(t, shared, rec.WorkBranch)
	assert.Equal(t, scoped, rec.TargetBranch, "the raw scoped branch remains recorded verbatim")
	assert.Equal(t, issue106TestSHA, rec.CommitSHA)
	assert.Equal(t, issue106TestSHA, rec.LatestTargetSHA)

	require.True(t, finalizeMergedTracksLocked(st))
	assert.True(t, rec.WorkPromotionPending)
	assert.Equal(t, node.StatusRunning, rec.Status,
		"a scoped merge result must not become SUCCEEDED before shared promotion confirmation")
	assert.False(t, workPromotionPublished(st, rec))

	key := workPromotionKey(rec.RepoURL, shared)
	st.WorkPromotions = map[string]workPromotionRecord{
		key: {RepoURL: rec.RepoURL, TargetRef: shared, PromotedSHA: issue106TestSHA},
	}
	assert.True(t, workPromotionPublished(st, rec))
}

func TestIssue106MergeSharedTargetKeepsLegacyImmediateSuccess(t *testing.T) {
	t.Parallel()
	const (
		runID = "run-106-merge-legacy"
		addr  = "merge_integrate"
	)
	st, rec, shared, _ := newIssue106MergeRecord(runID, addr)
	rec.CandidateBranch = ""
	notice := issue106MergeNotice(runID, addr, shared, shared)

	_, shouldReconcile := applyMergeCompletedNotice(st, rec, notice, newMergeNoticeView(rec, notice))
	require.True(t, shouldReconcile)
	assert.Empty(t, rec.CandidateBranch, "an unscoped shared target needs no promotion")
	assert.Equal(t, shared, rec.WorkBranch)
	assert.False(t, rec.WorkPromotionPending)

	require.True(t, finalizeMergedTracksLocked(st))
	assert.Equal(t, node.StatusSucceeded, rec.Status)
	assert.True(t, strings.TrimSpace(rec.CommitSHA) != "")
}
