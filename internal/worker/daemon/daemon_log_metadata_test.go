package daemon_test

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/blob"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNodeLogPipeline_CarriesSessionMetadata asserts the same LogEvent metadata is published to the
// sofa-events topic and archived into the JSONL log, while legacy untagged events round-trip
// unchanged.
func TestNodeLogPipeline_CarriesSessionMetadata(t *testing.T) {
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	reg := &fakeRegistryClient{}
	pubsub := &fakePubSub{}
	nodeRep := &fakeNodeReporter{}

	d, err := daemon.New(daemon.Options{
		ProcessID:         "proc-logs",
		AppID:             "sofa-worker-proc-logs",
		MaxConcurrency:    registry.DefaultWorkerMaxConcurrency,
		Arch:              "linux/amd64",
		Registry:          reg,
		PubSub:            pubsub,
		BlobStore:         store,
		NodeReporter:      nodeRep,
		HeartbeatInterval: 10 * time.Second,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req runner.NodeExecutionRequest) (runner.NodeOutcome, error) {
			require.NotNil(t, req.OnEvent)
			req.OnEvent(harnessruntime.Event{
				EventID:     "ev-worker",
				Kind:        harnessruntime.EventAssistantMessageDelta,
				Text:        "worker says hi",
				SessionRole: "worker",
				Round:       2,
				SessionID:   "sess-w",
				Model:       "gpt-5",
			})
			req.OnEvent(harnessruntime.Event{
				EventID:     "ev-gk",
				Kind:        harnessruntime.EventGatekeeperStart,
				Text:        "run unit",
				SessionRole: "gatekeeper",
				Round:       1,
			})
			req.OnEvent(harnessruntime.Event{
				EventID:     "ev-usage",
				Kind:        harnessruntime.EventAssistantUsage,
				SessionRole: "worker",
				Round:       2,
				SessionID:   "sess-w",
				Model:       "gpt-5",
				Usage: &harnessruntime.TokenUsage{
					InputTokens:      11,
					OutputTokens:     4,
					ReasoningTokens:  2,
					CacheReadTokens:  1,
					CacheWriteTokens: 3,
				},
			})
			req.OnEvent(harnessruntime.Event{
				EventID: "ev-legacy",
				Kind:    harnessruntime.EventAssistantMessage,
				Text:    "legacy line",
			})
			return runner.NodeOutcome{
				Status:     runner.StatusSucceeded,
				WorkBranch: "sofa/work/run-logs2/step1",
				CommitSHA:  strings.Repeat("b", 40),
			}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID: "proc-logs",
		LeaseID:   "lease-logs",
		RunID:     "run-logs2",
		NodeAddr:  "worker.logs2",
		Epoch:     3,
		RepoURL:   "https://example.com/repo.git",
	})
	require.NoError(t, err)

	logKey := daemon.NodeLogBlobKey("run-logs2", "worker.logs2", 3)
	require.Eventually(t, func() bool {
		_, statErr := store.Stat(context.Background(), logKey)
		return statErr == nil
	}, 2*time.Second, 15*time.Millisecond, "node completion must flush the JSONL archive")

	rc, _, err := store.Get(context.Background(), logKey, "")
	require.NoError(t, err)
	raw, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	archivedByID := map[string]daemon.LogEvent{}
	archivedRawByID := map[string]json.RawMessage{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev daemon.LogEvent
		require.NoError(t, json.Unmarshal([]byte(line), &ev))
		if ev.EventID != "" {
			archivedByID[ev.EventID] = ev
			archivedRawByID[ev.EventID] = json.RawMessage(append([]byte(nil), line...))
		}
	}

	require.Contains(t, archivedByID, "ev-worker")
	assert.Equal(t, "worker", archivedByID["ev-worker"].SessionRole)
	assert.Equal(t, 2, archivedByID["ev-worker"].Round)
	assert.Equal(t, "sess-w", archivedByID["ev-worker"].SessionID)
	assert.Equal(t, "gpt-5", archivedByID["ev-worker"].Model)

	require.Contains(t, archivedByID, "ev-gk")
	assert.Equal(t, "gatekeeper", archivedByID["ev-gk"].SessionRole)
	assert.Equal(t, 1, archivedByID["ev-gk"].Round)
	assert.Equal(t, "gatekeeper_start", archivedByID["ev-gk"].Kind)

	require.Contains(t, archivedByID, "ev-legacy")
	assert.Empty(t, archivedByID["ev-legacy"].SessionRole)
	assert.Zero(t, archivedByID["ev-legacy"].Round)
	assert.Empty(t, archivedByID["ev-legacy"].SessionID)
	assert.Empty(t, archivedByID["ev-legacy"].Model)

	pubByID := map[string]daemon.LogEvent{}
	pubRawByID := map[string]json.RawMessage{}
	for _, rec := range pubsub.Records() {
		if rec.Event.EventID != "" {
			pubByID[rec.Event.EventID] = rec.Event
			pubRawByID[rec.Event.EventID] = rec.Raw
		}
	}
	require.Contains(t, pubByID, "ev-worker")
	assert.Equal(t, "worker", pubByID["ev-worker"].SessionRole)
	assert.Equal(t, 2, pubByID["ev-worker"].Round)
	assert.Equal(t, "sess-w", pubByID["ev-worker"].SessionID)
	assert.Equal(t, "gpt-5", pubByID["ev-worker"].Model)
	require.Contains(t, pubByID, "ev-gk")
	require.Contains(t, pubByID, "ev-legacy")
	assert.Equal(t, "gatekeeper", pubByID["ev-gk"].SessionRole)

	// The published payload and the archived JSONL line must be byte-identical for every event.
	for id, archived := range archivedRawByID {
		require.Contains(t, pubRawByID, id, "every archived event must also be published")
		assert.JSONEq(t, string(archived), string(pubRawByID[id]), "published and archived payloads must agree for %s", id)
		assert.Equal(t, string(archived), string(pubRawByID[id]), "serialization must be byte-identical for %s", id)
	}

	// Usage must keep the contracted snake_case wire shape on both sinks.
	require.Contains(t, archivedByID, "ev-usage")
	require.NotNil(t, archivedByID["ev-usage"].Usage)
	assert.EqualValues(t, 11, archivedByID["ev-usage"].Usage.InputTokens)
	assert.EqualValues(t, 3, archivedByID["ev-usage"].Usage.CacheWriteTokens)
	var usageWire map[string]any
	require.NoError(t, json.Unmarshal(archivedRawByID["ev-usage"], &usageWire))
	usage, ok := usageWire["usage"].(map[string]any)
	require.True(t, ok, "archived usage must be a JSON object")
	assert.EqualValues(t, 11, usage["input_tokens"])
	assert.EqualValues(t, 4, usage["output_tokens"])
	assert.EqualValues(t, 2, usage["reasoning_tokens"])
	assert.EqualValues(t, 1, usage["cache_read_tokens"])
	assert.EqualValues(t, 3, usage["cache_write_tokens"])
	assert.NotContains(t, usage, "InputTokens", "usage keys must be snake_case on the wire")

	// Legacy untagged events must round-trip without any attribution keys at all.
	var legacyWire map[string]any
	require.NoError(t, json.Unmarshal(archivedRawByID["ev-legacy"], &legacyWire))
	for _, key := range []string{"session_role", "round", "session_id", "model"} {
		assert.NotContains(t, legacyWire, key, "legacy wire payload must omit %s", key)
	}
	assert.Equal(t, "legacy line", legacyWire["text"])
}
