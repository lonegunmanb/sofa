package run

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIssue169AfterChainExternalMergeSupersedesCheckpointPublication covers QC-002:
// a force-accepted worker whose after-chain PR merge returns a different commit SHA
// must pin that commit under a distinct managed candidate ref and only release
// downstream merge/publication after the pin is confirmed.
func TestIssue169AfterChainExternalMergeSupersedesCheckpointPublication(t *testing.T) {
	const (
		canon     = "worker.build"
		shared    = "sofa/work/run-169/worker.build"
		candidate = "sofa/candidate/run-169/worker.build/e1"
		repoURL   = "https://example.test/repo.git"
		ckptSHA   = "1111111111111111111111111111111111111111"
		mergeSHA  = "2222222222222222222222222222222222222222"
	)
	rec := &nodeStateRecord{
		Kind:                          "worker",
		CanonicalAddress:              canon,
		RepoURL:                       repoURL,
		Status:                        StatusRunning,
		WorkBranch:                    shared,
		CommitSHA:                     ckptSHA,
		CandidateBranch:               candidate,
		CurrentEpoch:                  1,
		PublicationPending:            &publicationPendingRecord{WorkBranch: shared, CandidateSHA: ckptSHA, Epoch: 1},
		PublicationConfirmedSHA:       ckptSHA,
		PublicationMergeReleased:      true,
		PublicationDownstreamReleased: true,
		AfterSteps: []AfterStepRecord{{
			Kind:          AfterKindTrap,
			TrapType:      TrapTypeGitHubPR,
			Status:        StatusSucceeded,
			UpdatedBranch: "main",
			UpdatedSHA:    mergeSHA,
		}},
	}
	st := &persistedRunState{
		RunID:               "run-169",
		Status:              RunStatusRunning,
		PublicationRequired: true,
		Nodes:               map[string]*nodeStateRecord{canon: rec},
	}

	applyFinalAfterStepOutcome(st, rec)

	require.Equal(t, StatusSucceeded, rec.Status)
	assert.Equal(t, "main", rec.WorkBranch)
	assert.Equal(t, mergeSHA, rec.CommitSHA)
	assert.Equal(t, mergeSHA, rec.ExternalMergedSHA)
	assert.Equal(t, candidate, rec.CandidateBranch,
		"the accepted checkpoint's candidate ref must be preserved until the pin confirms")
	require.NotEmpty(t, rec.AfterChainCandidateRef)
	assert.NotEqual(t, candidate, rec.AfterChainCandidateRef,
		"the pinned ref must be distinct from the checkpoint candidate ref")
	assert.True(t, gitx.IsCandidateBranch(runBranchNamespaces, rec.AfterChainCandidateRef),
		"the pinned ref must live under the managed candidate namespace")
	assert.Equal(t, mergeSHA, rec.AfterChainCandidateSHA)
	assert.True(t, rec.AfterChainCandidatePending, "the pin must await remote confirmation")
	assert.False(t, rec.AfterChainCandidateConfirmed)
	assert.False(t, rec.AfterChainUnverified)
	require.NotNil(t, rec.PublicationPending, "checkpoint publication must stay intact until the pin confirms")
	assert.Equal(t, ckptSHA, rec.PublicationConfirmedSHA)
	assert.False(t, publicationReleasedForMerge(st, rec),
		"the stale checkpoint pair must not be released for downstream merge")
	assert.Empty(t, candidateSourcesForNode(st, canon, rec))
	assert.False(t, workPromotionPublished(st, rec))

	confirmAfterChainCandidatePin(st, rec, rec.AfterChainCandidateRef, mergeSHA)

	assert.True(t, rec.AfterChainCandidateConfirmed)
	assert.False(t, rec.AfterChainCandidatePending)
	assert.False(t, rec.AfterChainUnverified)
	assert.Equal(t, rec.AfterChainCandidateRef, rec.CandidateBranch)
	assert.Nil(t, rec.PublicationPending, "confirmed pin must supersede checkpoint publication")
	assert.Equal(t, mergeSHA, rec.PublicationConfirmedSHA)
	assert.True(t, rec.PublicationMergeReleased)
	assert.True(t, rec.PublicationDownstreamReleased)
	assert.Equal(t, rec.AfterChainCandidateRef, candidateBranchForSource(st, rec))
	assert.True(t, publicationReleasedForMerge(st, rec),
		"confirmed pin must release the final pair for downstream merge")

	sources := candidateSourcesForNode(st, canon, rec)
	require.Len(t, sources, 1)
	assert.Equal(t, rec.AfterChainCandidateRef, sources[0].candidateBranch)
	assert.Equal(t, mergeSHA, sources[0].commitSHA)
	assert.True(t, workPromotionPublished(st, rec))
}

// TestIssue169AfterChainToolOutputDoesNotBypassPublication covers QC-005: a generic
// after action of type tool that merely echoes `ref`/`commit_sha` output fields never
// published anything, so the last confirmed checkpoint pair stays authoritative and the
// unverified tool output is recorded separately instead of becoming a merge candidate.
func TestIssue169AfterChainToolOutputDoesNotBypassPublication(t *testing.T) {
	const (
		canon     = "worker.build"
		shared    = "sofa/work/run-169/worker.build"
		candidate = "sofa/candidate/run-169/worker.build/e1"
		repoURL   = "https://example.test/repo.git"
		ckptSHA   = "1111111111111111111111111111111111111111"
		absentSHA = "3333333333333333333333333333333333333333"
	)
	rec := &nodeStateRecord{
		Kind:                          "worker",
		CanonicalAddress:              canon,
		RepoURL:                       repoURL,
		Status:                        StatusRunning,
		WorkBranch:                    shared,
		CommitSHA:                     ckptSHA,
		CandidateBranch:               candidate,
		CurrentEpoch:                  1,
		PublicationPending:            &publicationPendingRecord{WorkBranch: shared, CandidateSHA: ckptSHA, Epoch: 1},
		PublicationConfirmedSHA:       ckptSHA,
		PublicationMergeReleased:      true,
		PublicationDownstreamReleased: true,
		AfterSteps: []AfterStepRecord{{
			Kind:          AfterKindAction,
			Address:       "action.tool.report",
			Status:        StatusSucceeded,
			UpdatedBranch: "feature/local-absent",
			UpdatedSHA:    absentSHA,
		}},
	}
	st := &persistedRunState{
		RunID:               "run-169",
		Status:              RunStatusRunning,
		PublicationRequired: true,
		Nodes:               map[string]*nodeStateRecord{canon: rec},
		WorkPromotions: map[string]workPromotionRecord{
			workPromotionKey(repoURL, shared): {
				RepoURL:     repoURL,
				TargetRef:   shared,
				PromotedSHA: ckptSHA,
			},
		},
	}

	applyFinalAfterStepOutcome(st, rec)

	require.Equal(t, StatusSucceeded, rec.Status)
	assert.Equal(t, shared, rec.WorkBranch,
		"an unverified tool output must not replace the last confirmed work branch")
	assert.Equal(t, ckptSHA, rec.CommitSHA,
		"an unverified tool output must not replace the last confirmed commit")
	assert.Equal(t, "feature/local-absent", rec.AfterChainUnverifiedBranch)
	assert.Equal(t, absentSHA, rec.AfterChainUnverifiedSHA)
	assert.False(t, rec.AfterChainUnverified,
		"the authoritative checkpoint pair stays verified; only the tool echo is recorded separately")
	assert.False(t, rec.AfterChainCandidatePending)
	assert.False(t, rec.AfterChainCandidateConfirmed)
	assert.Empty(t, rec.AfterChainCandidateRef)
	assert.Equal(t, candidate, rec.CandidateBranch,
		"an unverified tool output must not replace the accepted checkpoint candidate")
	require.NotNil(t, rec.PublicationPending, "the publication barrier must be preserved")
	assert.Equal(t, ckptSHA, rec.PublicationConfirmedSHA)
	assert.True(t, publicationReleasedForDownstream(st, rec),
		"the confirmed checkpoint pair must still release downstream work")
	assert.True(t, publicationReleasedForMerge(st, rec),
		"the confirmed checkpoint pair must still be mergeable")
	sources := candidateSourcesForNode(st, canon, rec)
	require.Len(t, sources, 1)
	assert.Equal(t, candidate, sources[0].candidateBranch)
	assert.Equal(t, ckptSHA, sources[0].commitSHA,
		"a local-only tool result must never become a merge candidate")
	assert.NotEqual(t, "feature/local-absent", sources[0].candidateBranch)
}
