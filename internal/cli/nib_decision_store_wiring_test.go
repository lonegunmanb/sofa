package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
)

func TestOpenNibDecisionStoreWiring(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return fixedNow }

	t.Run("configured stateDir persists to nib-decisions.json across reopen", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		store1, err := openNibDecisionStore(stateDir, clock)
		require.NoError(t, err)
		require.NoError(t, store1.Save(context.Background(), nibclient.Decision{
			ID: "dec-cli-1",
			OwnerRef: model.OwnerRef{
				Namespace: "default",
				Kind:      "run",
				ID:        "run-120",
				SubID:     "worker.a",
			},
			TaskID:     "task-1",
			Generation: 1,
			Status:     nibserver.DecisionStatusPending,
			Prompt:     "Continue?",
		}))

		_, err = os.Stat(filepath.Join(stateDir, "nib-decisions.json"))
		require.NoError(t, err)

		store2, err := openNibDecisionStore(stateDir, clock)
		require.NoError(t, err)
		got, ok, err := store2.Get(context.Background(), "dec-cli-1")
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "Continue?", got.Prompt)
		assert.Equal(t, fixedNow, got.CreatedAt)
	})

	t.Run("empty stateDir falls back to memory store", func(t *testing.T) {
		t.Parallel()
		store, err := openNibDecisionStore("", clock)
		require.NoError(t, err)
		_, ok := store.(*nibserver.MemoryDecisionStore)
		assert.True(t, ok, "expected *nibserver.MemoryDecisionStore fallback")
	})
}
