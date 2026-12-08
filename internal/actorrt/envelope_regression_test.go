package actorrt_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actorrt"
	"github.com/lonegunmanb/sofa/internal/protocol"
)

// TestLoadEnvelopeNormalisesNullOutboxPayload pins the slice-129c regression: the
// outbox envelope persists `payload` without omitempty, so a row emitted before
// its payload is materialised round-trips as the literal token null. Without
// normalisation a consumer sees four non-empty bytes and hands a zero-valued
// notification to the receiver instead of letting TransformOutgoing fill it.
func TestLoadEnvelopeNormalisesNullOutboxPayload(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType: "MergeActor",
		Boundary:  protocol.BoundaryMergeToRun,
	})
	sm := h.StateManager()

	require.NoError(t, rt.SaveAtomic(ctx, sm, actorrt.PersistedEnvelope[testCtrl, testDom]{
		Outbox: []protocol.OutboxEnvelope{{
			MessageID:    "m-1",
			TargetMethod: "OnMergeCandidateResult",
			Payload:      nil,
		}},
	}))

	env, err := rt.LoadEnvelope(ctx, sm)
	require.NoError(t, err)
	require.Len(t, env.Outbox, 1)
	assert.Empty(t, env.Outbox[0].Payload, "a null payload must read back as an absent payload")
}

// TestLoadEnvelopeSeededSeedsDefaults proves a first turn over an actor that has
// never been persisted starts from the declared control values instead of Go
// zero values, which would zero a scalar whose declared domain excludes "".
func TestLoadEnvelopeSeededSeedsDefaults(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType: "MergeActor",
		Boundary:  protocol.BoundaryMergeToRun,
	})
	sm := h.StateManager()

	seed := testCtrl{Phase: "IDLE"}
	env, err := rt.LoadEnvelopeSeeded(ctx, sm, seed, testDom{})
	require.NoError(t, err)
	assert.Equal(t, "IDLE", env.Control.Phase)

	persisted := actorrt.PersistedEnvelope[testCtrl, testDom]{Control: testCtrl{Phase: "CLAIMED"}}
	require.NoError(t, rt.SaveAtomic(ctx, sm, persisted))
	reloaded, err := rt.LoadEnvelopeSeeded(ctx, sm, seed, testDom{})
	require.NoError(t, err)
	assert.Equal(t, "CLAIMED", reloaded.Control.Phase, "seeding must never overwrite durable state")
}
