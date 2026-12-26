package run

import (
	"context"
	"fmt"
	"testing"

	"github.com/dapr/go-sdk/actor"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/stretchr/testify/require"
)

type fairnessPublicationFunc func(context.Context, PublicationCandidate) (PublicationResult, error)

func (f fairnessPublicationFunc) Ensure(ctx context.Context, candidate PublicationCandidate) (PublicationResult, error) {
	return f(ctx, candidate)
}

func TestAdvancePendingPublicationsDoesNotStarveHealthySibling(t *testing.T) {
	t.Parallel()

	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var attempts []string
	a := NewRunActor(RunOptions{
		PublicationFactory: func(_ actor.StateManagerContext, _ string) (PublicationController, error) {
			return fairnessPublicationFunc(func(_ context.Context, c PublicationCandidate) (PublicationResult, error) {
				attempts = append(attempts, c.Node)
				if c.Node == "worker.a" {
					return PublicationResult{}, nil
				}
				return PublicationResult{
					Confirmed:          true,
					ConfirmedSHA:       c.CandidateSHA,
					MergeReleased:      true,
					DownstreamReleased: true,
				}, nil
			}), nil
		},
	})
	a.SetID("run-pub-fairness")
	a.SetStateManager(actorrt.NewMemStateManager())

	st := persistedRunState{
		RunID:  "run-pub-fairness",
		Status: RunStatusRunning,
		Nodes:  map[string]*nodeStateRecord{},
	}
	for _, node := range []string{"worker.a", "worker.b"} {
		st.Nodes[node] = &nodeStateRecord{
			Kind:             "worker",
			Status:           StatusSucceeded,
			CommitSHA:        sha,
			CanonicalAddress: node,
			PublicationPending: &publicationPendingRecord{
				CandidateSHA: sha,
				Epoch:        1,
				RepoURL:      "https://example.test/" + node,
			},
		}
	}
	require.NoError(t, a.saveStateLocked(t.Context(), st))

	for range 3 {
		a.advancePendingPublications(t.Context())
	}

	cur, ok, err := a.loadStateLocked(t.Context())
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, cur.Nodes["worker.a"].PublicationPending, "unconfirmed node must stay pending for retry")
	require.Nil(t, cur.Nodes["worker.b"].PublicationPending, "healthy sibling must confirm and clear pending")
	require.True(t, cur.Nodes["worker.b"].PublicationDownstreamReleased, "healthy sibling must release downstream")
	require.Equal(t, []string{"worker.a", "worker.b", "worker.a", "worker.a"}, attempts)
}

func TestAdvancePendingPublicationsFairProgressAcrossCappedBatches(t *testing.T) {
	t.Parallel()

	const sha = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const target = "worker.17"
	a := NewRunActor(RunOptions{
		PublicationFactory: func(_ actor.StateManagerContext, _ string) (PublicationController, error) {
			return fairnessPublicationFunc(func(_ context.Context, c PublicationCandidate) (PublicationResult, error) {
				if c.Node == target {
					return PublicationResult{
						Confirmed:          true,
						ConfirmedSHA:       c.CandidateSHA,
						MergeReleased:      true,
						DownstreamReleased: true,
					}, nil
				}
				return PublicationResult{}, nil
			}), nil
		},
	})
	a.SetID("run-pub-batch")
	a.SetStateManager(actorrt.NewMemStateManager())

	st := persistedRunState{
		RunID:  "run-pub-batch",
		Status: RunStatusRunning,
		Nodes:  map[string]*nodeStateRecord{},
	}
	for i := range 18 {
		node := fmt.Sprintf("worker.%02d", i)
		st.Nodes[node] = &nodeStateRecord{
			Kind:             "worker",
			Status:           StatusSucceeded,
			CommitSHA:        sha,
			CanonicalAddress: node,
			PublicationPending: &publicationPendingRecord{
				CandidateSHA: sha,
				Epoch:        1,
				RepoURL:      "https://example.test/" + node,
			},
		}
	}
	require.NoError(t, a.saveStateLocked(t.Context(), st))

	// Pass 1 processes 16 nodes; pass 2 must advance past the cap and confirm worker.17.
	a.advancePendingPublications(t.Context())
	a.advancePendingPublications(t.Context())

	cur, ok, err := a.loadStateLocked(t.Context())
	require.NoError(t, err)
	require.True(t, ok)
	require.Nil(t, cur.Nodes[target].PublicationPending, "node beyond 16-item cap must make progress on subsequent pass")
	require.True(t, cur.Nodes[target].PublicationDownstreamReleased)
}
