package runner_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

func TestLocalNodeControlPlaneIdempotentInterjectionDedupePerRole(t *testing.T) {
	ctx := context.Background()
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 5})
	require.NoError(t, err)
	msg := session.HumanInterjection{
		ID: "msg-1", Message: "retry me", Target: session.InterjectionTargetBoth,
		WaitForConfirmation: true, Idempotent: true,
	}
	require.NoError(t, cp.EnqueueInterjection(msg))
	require.NoError(t, cp.EnqueueInterjection(msg), "duplicate queued idempotent delivery must be ignored")

	workerItems, err := cp.DrainInterjectionsForRole(ctx, session.InterjectionTargetWorker)
	require.NoError(t, err)
	require.Len(t, workerItems, 1)
	require.Equal(t, "msg-1", workerItems[0].ID)

	require.NoError(t, cp.EnqueueInterjection(msg), "replay after role delivery must not clear the ledger")
	again, err := cp.DrainInterjectionsForRole(ctx, session.InterjectionTargetWorker)
	require.NoError(t, err)
	require.Empty(t, again)

	qcItems, err := cp.DrainInterjectionsForRole(ctx, session.InterjectionTargetQC)
	require.NoError(t, err)
	require.Len(t, qcItems, 1)
	require.Equal(t, "msg-1", qcItems[0].ID)

	require.NoError(t, cp.EnqueueInterjection(msg))
	final, err := cp.DrainInterjectionsForRole(ctx, session.InterjectionTargetQC)
	require.NoError(t, err)
	require.Empty(t, final)
}
