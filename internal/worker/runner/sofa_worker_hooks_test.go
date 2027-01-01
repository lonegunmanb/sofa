package runner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

func TestQCVerdictSummaryScrubbingPreservesSchemaAndEnum(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		secret string
	}{
		{name: "decision prefix secret", secret: "pas"},
		{name: "result key prefix secret", secret: "res"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
				LookupEnv: func(key string) (string, bool) {
					if key == "SOFA_QC_FIXTURE" {
						return tc.secret, true
					}
					return "", false
				},
			}).Resolve(context.Background(), model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "task-qc"},
				[]model.SecretRef{{
					Name:   "fixture",
					Scope:  model.SecretScopeRedactOnly,
					Source: "SOFA_QC_FIXTURE",
				}})
			require.NoError(t, err)
			defer resolved.Clear()

			summary := map[string]any{
				"round":         1,
				"decision":      "pass",
				"summary":       "clean " + tc.secret,
				"blocker_count": 0,
				"nit_count":     0,
				"issues":        []any{},
				"timestamp":     at.Format(time.RFC3339Nano),
			}
			payload := map[string]any{
				"kind":         "qc_verdict_summary",
				"session_role": "qc",
				"round":        1,
				"result":       summary,
			}
			raw, err := json.Marshal(payload)
			require.NoError(t, err)

			scrubbed, handled := scrubSofaEventPayload(harnessQCVerdictSummaryType, raw, resolved.ScrubStrict)
			require.True(t, handled)

			var emitted map[string]any
			require.NoError(t, json.Unmarshal(scrubbed, &emitted))
			assert.Equal(t, "qc_verdict_summary", emitted["kind"])
			assert.Equal(t, "qc", emitted["session_role"])
			result, ok := emitted["result"].(map[string]any)
			require.True(t, ok, "result schema key must survive redaction: %s", string(scrubbed))
			assert.Equal(t, "pass", result["decision"])
			summaryText, ok := result["summary"].(string)
			require.True(t, ok)
			assert.True(t, strings.Contains(summaryText, "[redacted]"), summaryText)
			assert.NotContains(t, summaryText, tc.secret)
			issues, ok := result["issues"].([]any)
			require.True(t, ok)
			assert.Empty(t, issues)
		})
	}
}

func TestSofaAssignmentRoutingPrefersPayloadEpoch(t *testing.T) {
	t.Parallel()
	task := executor.AssignedTask{Spec: model.TaskSpec{
		Owner:   model.OwnerRef{ID: "owner-run", SubID: "owner-node"},
		Payload: json.RawMessage(`{"run_id":"payload-run","node_addr":"payload-node","epoch":9}`),
	}}
	runID, nodeAddr, epoch := sofaAssignmentRouting(task)
	assert.Equal(t, "payload-run", runID)
	assert.Equal(t, "payload-node", nodeAddr)
	assert.Equal(t, uint64(9), epoch)

	task.Spec.Payload = nil
	runID, nodeAddr, epoch = sofaAssignmentRouting(task)
	assert.Equal(t, "owner-run", runID)
	assert.Equal(t, "owner-node", nodeAddr)
	assert.Zero(t, epoch)
}

func TestApplySofaWorkerOptionsWiresHooks(t *testing.T) {
	t.Parallel()
	var opts nibworker.Options
	var gotRunID, gotNodeAddr string
	var gotEpoch uint64
	ApplySofaWorkerOptions(&opts, func(_ context.Context, runID, nodeAddr string, epoch uint64) (blob.Store, error) {
		gotRunID, gotNodeAddr, gotEpoch = runID, nodeAddr, epoch
		return nil, nil
	})
	require.NotNil(t, opts.TaskBlobStoreForTask)
	require.NotNil(t, opts.TaskEventArchiverFactory)
	require.NotNil(t, opts.CheckpointKeyFunc)
	require.NotNil(t, opts.CheckpointMarkerValidator)
	require.NotNil(t, opts.EventPayloadScrubber)
	assert.Equal(t, "sofa.worker.outcome", opts.OutcomeEventType)
	assert.ElementsMatch(t, []string{
		harnessQCVerdictSummaryType,
		qcVerdictSummaryKind,
		"harness." + ReviseTriageResultKind,
		ReviseTriageResultKind,
	}, opts.EventTypeAllowlist)

	task := executor.AssignedTask{
		TaskID: "task-1", ProcessID: "proc-1",
		Spec: model.TaskSpec{Payload: json.RawMessage(`{"run_id":"r","node_addr":"worker.a","epoch":2}`)},
	}
	_, err := opts.TaskBlobStoreForTask(context.Background(), task)
	require.NoError(t, err)
	assert.Equal(t, "r", gotRunID)
	assert.Equal(t, "worker.a", gotNodeAddr)
	assert.Equal(t, uint64(2), gotEpoch)

	key := opts.CheckpointKeyFunc(task, 1)
	assert.Equal(t, "runs/r/checkpoints/worker_a_51dc5787/seq-000001-e2-artifacts.zip", key)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	assert.Nil(t, opts.TaskEventArchiverFactory(nil, nil, task), "nil store must disable archival")
	assert.NotNil(t, opts.TaskEventArchiverFactory(store, nil, task))
	missingRouting := executor.AssignedTask{TaskID: "task-2", ProcessID: "proc-1"}
	assert.Nil(t, opts.TaskEventArchiverFactory(store, nil, missingRouting))
	assert.Empty(t, opts.CheckpointKeyFunc(missingRouting, 1))
}

func TestSofaCheckpointMarkerValidator(t *testing.T) {
	t.Parallel()
	raw, err := checkpoint.EncodeGatekeeperVerification(checkpoint.GatekeeperVerification{
		Verified:      true,
		CheckpointSeq: 1,
		CheckpointSHA: strings.Repeat("a", 40),
		TreeSHA:       strings.Repeat("b", 40),
	})
	require.NoError(t, err)
	key := checkpoint.GatekeeperMarkerKey("runs/r/checkpoints/worker.a/seq-000001.json")
	require.NoError(t, validateSofaCheckpointMarker(key, raw))
	require.Error(t, validateSofaCheckpointMarker("runs/r/checkpoints/worker.a/seq-000001.json", raw))
	require.Error(t, validateSofaCheckpointMarker(key, []byte(`{"verified":false}`)))
}
