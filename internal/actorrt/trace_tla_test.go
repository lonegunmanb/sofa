//go:build with_tla

package actorrt_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actorrt"
)

func TestWithTLATrace_EmitsNDJSONTransitions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.ndjson")
	t.Setenv("SOFA_TLA_TRACE_FILE", path)

	actorrt.EmitTransitionTrace("MergeActor", "merge-1", "CutPoint", "pc", "WAIT_1", "dirty", true)

	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{ActorType: "MergeActor"})
	require.NoError(t, rt.SaveAtomic(context.Background(), h.StateManager(), testEnvelope("sha-1", "m-0")))

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	require.GreaterOrEqual(t, len(lines), 2, "both the direct trace and the atomic save must be recorded")

	for _, line := range lines {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record), "every line must be a standalone JSON object")
		require.Equal(t, "MergeActor", record["actor_type"])
		require.Equal(t, "merge-1", record["actor_id"])
		require.NotEmpty(t, record["action"])
	}

	var cutPoint map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &cutPoint))
	require.Equal(t, "CutPoint", cutPoint["action"])
	fields, ok := cutPoint["fields"].(map[string]any)
	require.True(t, ok, "kv pairs must land in a fields object")
	require.Equal(t, "WAIT_1", fields["pc"])
	require.Equal(t, true, fields["dirty"])

	var save map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &save))
	require.Equal(t, "SaveAtomic", save["action"])
}

// TestWithTLATrace_FailuresEmitNoTrace proves a failed Set or Save must record
// nothing: TLA+ traces model committed transitions only, so a rolled-back turn
// leaking a record would create a phantom state in the checked model.
func TestWithTLATrace_FailuresEmitNoTrace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.ndjson")
	t.Setenv("SOFA_TLA_TRACE_FILE", path)

	ctx := context.Background()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{ActorType: "MergeActor"})

	setFail := actorrt.NewMemHarness().StateManager()
	setFail.FailNextSet = true
	require.Error(t, rt.SaveAtomic(ctx, setFail, testEnvelope("set-fail")))

	saveFail := actorrt.NewMemHarness().StateManager()
	saveFail.FailNextSave = true
	require.Error(t, rt.SaveAtomic(ctx, saveFail, testEnvelope("save-fail")))

	raw, err := os.ReadFile(path)
	if err == nil {
		require.Empty(t, strings.TrimSpace(string(raw)),
			"neither a failed Set nor a failed Save may emit a transition trace")
	}
}
