package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

func qc104Assign() executor.AssignedTask {
	return executor.AssignedTask{
		TaskID:     "task-1",
		Generation: 2,
		Attempt:    1,
		LeaseID:    "lease-1",
		Spec: model.TaskSpec{
			TaskID:     "task-1",
			Generation: 2,
			Executor:   "sofa.worker.v1",
			Owner:      model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "worker.one"},
			Payload:    json.RawMessage(`{"run_id":"run-1","node_addr":"worker.one","epoch":2}`),
		},
	}
}

func qc104SessionPayload(t *testing.T, role string, round int, sessionID, modelName string) json.RawMessage {
	t.Helper()
	payload := map[string]any{
		"event_id":     "ev-1",
		"kind":         "assistant_message",
		"session_role": role,
		"round":        round,
		"text":         "old round",
	}
	if sessionID != "" {
		payload["session_id"] = sessionID
	}
	if modelName != "" {
		payload["model"] = modelName
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return raw
}

func qc104DeltaPayload(t *testing.T, role string, round int, sessionID, text string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"event_id":     fmt.Sprintf("ev-%d", len(text)),
		"kind":         "assistant_message_delta",
		"session_role": role,
		"round":        round,
		"session_id":   sessionID,
		"text":         text,
	})
	require.NoError(t, err)
	return raw
}

func qc104ResolvedSecrets(t *testing.T, secret string) *secrets.ResolvedSecrets {
	t.Helper()
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) { return secret, key == "SOFA_LLM_KEY" },
	})
	resolved, err := resolver.Resolve(context.Background(),
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "worker.one"},
		[]model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}},
	)
	require.NoError(t, err)
	t.Cleanup(resolved.Clear)
	return resolved
}

func qc104ScrubAndMap(
	t *testing.T,
	assign executor.AssignedTask,
	resolved *secrets.ResolvedSecrets,
	events ...executor.Event,
) []tasktypes.TaskLogEvent {
	t.Helper()
	retained := &recordingEventSink{}
	sink := newScrubbingEventSink(retained, resolved)
	require.NotNil(t, sink)
	ctx := context.Background()
	for _, event := range events {
		require.NoError(t, sink.Emit(ctx, event))
	}
	require.NoError(t, sink.Finalize(ctx))
	mapper := newTaskEventMapper(nil, &activeTask{assign: assign})
	mapped := make([]tasktypes.TaskLogEvent, 0, len(retained.snapshot()))
	for _, event := range retained.snapshot() {
		mapped = append(mapped, mapper.mapEvent(event))
	}
	return mapped
}

func assertNoSecretInMappedEvents(t *testing.T, events []tasktypes.TaskLogEvent, needles ...string) {
	t.Helper()
	raw, err := json.Marshal(events)
	require.NoError(t, err)
	for _, needle := range needles {
		assert.NotContains(t, string(raw), needle)
	}
}

func TestTaskEventMapperKeepsSourceSessionIdentityOverRegistryAdvance(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ name, role, lookupRole string }{
		{name: "worker", role: "worker", lookupRole: "work"},
		{name: "qc", role: "qc", lookupRole: "qc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessions := executor.NewSessionRegistry()
			require.NoError(t, sessions.RegisterSession(ctx, executor.SessionRegistration{
				Role:       tc.lookupRole,
				SessionID:  "work-2",
				RecordJSON: json.RawMessage(`{"session_id":"work-2","model":"model-2"}`),
			}))
			mapper := newTaskEventMapper(nil, &activeTask{assign: qc104Assign(), sessions: sessions})

			mapped := mapper.mapEvent(executor.Event{
				Type:    "harness.assistant_message",
				Payload: qc104SessionPayload(t, tc.role, 1, "work-1", "model-1"),
			})
			assert.Equal(t, 1, mapped.Round)
			assert.Equal(t, "work-1", mapped.SessionID)
			assert.Equal(t, "model-1", mapped.Model)

			legacy := mapper.mapEvent(executor.Event{
				Type:    "harness.assistant_message",
				Payload: qc104SessionPayload(t, tc.role, 2, "", ""),
			})
			assert.Equal(t, "work-2", legacy.SessionID)
			assert.Equal(t, "model-2", legacy.Model)

			noRegistry := newTaskEventMapper(nil, &activeTask{assign: qc104Assign()})
			absent := noRegistry.mapEvent(executor.Event{
				Type:    "harness.assistant_message",
				Payload: qc104SessionPayload(t, tc.role, 1, "work-1", "model-1"),
			})
			assert.Equal(t, "work-1", absent.SessionID)
			assert.Equal(t, "model-1", absent.Model)
		})
	}
}

func TestTaskEventReporterPreservesSourceIdentityWhenRegistryAdvances(t *testing.T) {
	ctx := context.Background()
	sessions := executor.NewSessionRegistry()
	require.NoError(t, sessions.RegisterSession(ctx, executor.SessionRegistration{
		Role:       "work",
		SessionID:  "work-1",
		RecordJSON: json.RawMessage(`{"session_id":"work-1","model":"model-1"}`),
	}))
	assign := qc104Assign()
	recorder := &recordingEventReporter{}
	reporter := &taskEventReporter{
		mapper: newTaskEventMapper(nil, &activeTask{assign: assign, sessions: sessions}),
		client: recorder,
		assign: assign,
		queue:  make(chan executor.Event, taskEventQueueSize),
		done:   make(chan struct{}),
	}
	require.NoError(t, reporter.Emit(ctx, executor.Event{
		Type:    "harness.assistant_message",
		Payload: qc104SessionPayload(t, "worker", 1, "work-1", "model-1"),
	}))
	require.NoError(t, sessions.RegisterSession(ctx, executor.SessionRegistration{
		Role:       "work",
		SessionID:  "work-2",
		RecordJSON: json.RawMessage(`{"session_id":"work-2","model":"model-2"}`),
	}))
	go reporter.run()
	reporter.Close(ctx)

	_, accepted, _ := recorder.snapshot()
	require.Len(t, accepted, 1)
	assert.Equal(t, 1, accepted[0].Round)
	assert.Equal(t, "work-1", accepted[0].SessionID)
	assert.Equal(t, "model-1", accepted[0].Model)
}

func TestTaskEventRedactionPreservesAttributedUsage(t *testing.T) {
	const secret = "worker-private-key-0123456789"
	resolved := qc104ResolvedSecrets(t, secret)
	assign := qc104Assign()

	mapped := qc104ScrubAndMap(t, assign, resolved, executor.Event{
		Type:    "harness.assistant_usage",
		Payload: []byte(`{"event_id":"ev-1","kind":"assistant_usage","session_role":"worker","round":2,"session_id":"session-1","usage":{"input_tokens":11}}`),
	})
	require.Len(t, mapped, 1)
	assert.Equal(t, "worker", mapped[0].SessionRole)
	assert.Equal(t, 2, mapped[0].Round)
	assert.Equal(t, "session-1", mapped[0].SessionID)
	assert.Equal(t, "assistant_usage", mapped[0].Kind)
	require.NotNil(t, mapped[0].Usage)
	assert.Equal(t, int64(11), mapped[0].Usage.InputTokens)
	assertNoSecretInMappedEvents(t, mapped, secret)

	attributed := qc104ScrubAndMap(t, assign, resolved,
		executor.Event{Type: "harness.assistant_usage", Payload: []byte(`{"event_id":"ev-2","kind":"assistant_usage","session_role":"worker","round":3,"session_id":"session-1","usage":{"input_tokens":12}}`)},
		executor.Event{Type: "harness.assistant_usage", Payload: []byte(`{"event_id":"ev-3","kind":"assistant_usage","session_role":"qc","round":1,"session_id":"qc-1","usage":{"input_tokens":5}}`)},
	)
	require.Len(t, attributed, 2)
	assert.Equal(t, "worker", attributed[0].SessionRole)
	assert.Equal(t, "qc", attributed[1].SessionRole)
	assert.Equal(t, int64(12), attributed[0].Usage.InputTokens)
	assert.Equal(t, int64(5), attributed[1].Usage.InputTokens)
}

func TestTaskEventRedactionPreservesAttributionAcrossChunksAndFinalize(t *testing.T) {
	const secret = "worker-private-key-0123456789"
	resolved := qc104ResolvedSecrets(t, secret)
	assign := qc104Assign()
	half := len(secret) / 2

	chunked := qc104ScrubAndMap(t, assign, resolved,
		executor.Event{Type: "harness.assistant_message_delta", Payload: qc104DeltaPayload(t, "worker", 3, "session-1", secret[:half])},
		executor.Event{Type: "harness.assistant_message_delta", Payload: qc104DeltaPayload(t, "worker", 3, "session-1", secret[half:]+"-tail")},
	)
	var streamed strings.Builder
	for _, event := range chunked {
		streamed.WriteString(event.Text)
		if event.Kind == "assistant_message_delta" && event.Text != "" {
			assert.Equal(t, "worker", event.SessionRole)
			assert.Equal(t, 3, event.Round)
			assert.Equal(t, "session-1", event.SessionID)
		}
	}
	assert.Contains(t, streamed.String(), redact.Placeholder)
	assert.Contains(t, streamed.String(), "-tail")
	assertNoSecretInMappedEvents(t, chunked, secret)

	const (
		longSecret  = "sk-long-overlap-0123456789ABCDEF"
		shortSecret = "sk-long-overlap"
	)
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			switch key {
			case "SOFA_LLM_KEY":
				return longSecret, true
			case "SOFA_AUDIT_KEY":
				return shortSecret, true
			default:
				return "", false
			}
		},
	})
	twoSecrets, err := resolver.Resolve(context.Background(),
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "worker.one"},
		[]model.SecretRef{
			{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy},
			{Name: "audit", Source: "SOFA_AUDIT_KEY", Scope: model.SecretScopeRedactOnly},
		},
	)
	require.NoError(t, err)
	defer twoSecrets.Clear()

	retained := &recordingEventSink{}
	sink := newScrubbingEventSink(retained, twoSecrets)
	require.NotNil(t, sink)
	ctx := context.Background()
	require.NoError(t, sink.Emit(ctx, executor.Event{
		Type:    "harness.assistant_message_delta",
		Payload: qc104DeltaPayload(t, "worker", 4, "session-1", "prefix-"+shortSecret),
	}))
	require.NoError(t, sink.Finalize(ctx))
	afterFirst := retained.snapshot()
	require.NoError(t, sink.Finalize(ctx))
	assert.Equal(t, afterFirst, retained.snapshot(), "duplicate finalization must be idempotent")

	mapper := newTaskEventMapper(nil, &activeTask{assign: assign})
	var finalText strings.Builder
	attributed := false
	mappedEvents := make([]tasktypes.TaskLogEvent, 0, len(retained.snapshot()))
	for _, rawEvent := range retained.snapshot() {
		mapped := mapper.mapEvent(rawEvent)
		mappedEvents = append(mappedEvents, mapped)
		finalText.WriteString(mapped.Text)
		if mapped.SessionRole == "worker" && mapped.Round == 4 && mapped.SessionID == "session-1" {
			attributed = true
		}
	}
	assert.Equal(t, "prefix-"+redact.Placeholder, finalText.String())
	assert.True(t, attributed)
	assertNoSecretInMappedEvents(t, mappedEvents, longSecret, shortSecret)
}
