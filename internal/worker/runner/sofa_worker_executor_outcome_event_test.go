package runner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/session"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

type outcomeEventCapture struct {
	events []nibworker.Event
}

func (c *outcomeEventCapture) Emit(_ context.Context, event nibworker.Event) error {
	c.events = append(c.events, event)
	return nil
}

type outcomeEventRuntime struct {
	events *outcomeEventCapture
}

func (r *outcomeEventRuntime) Sandboxes() nibworker.SandboxManager    { return nil }
func (r *outcomeEventRuntime) LLMProxy() nibworker.LLMProxyManager    { return nil }
func (r *outcomeEventRuntime) Sessions() nibworker.SessionManager     { return nil }
func (r *outcomeEventRuntime) Artifacts() nibworker.ArtifactStore     { return nil }
func (r *outcomeEventRuntime) Checkpoints() nibworker.CheckpointStore { return nil }
func (r *outcomeEventRuntime) Events() nibworker.EventSink            { return r.events }
func (r *outcomeEventRuntime) Decisions() nibworker.DecisionClient    { return nil }
func (r *outcomeEventRuntime) PauseRequested() <-chan struct{}        { return nil }

type nonStrictShortSecretAccess struct {
	values []string
}

func (s nonStrictShortSecretAccess) ValuesForScope(string) map[string]string { return nil }
func (s nonStrictShortSecretAccess) Scrub(value string) string               { return value }
func (s nonStrictShortSecretAccess) ScrubStreamChunk(raw []byte) (string, []byte) {
	return string(raw), nil
}
func (s nonStrictShortSecretAccess) RedactionValues() []string { return s.values }

func TestSettleRunStrictlyScrubsShortSecretsFromOutcomeEvent(t *testing.T) {
	t.Parallel()

	const (
		inlineSecret   = "q9z"
		resolvedSecret = "x7"
	)
	ctx := context.Background()
	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_RESOLVED_SHORT" {
				return resolvedSecret, true
			}
			return "", false
		},
	}).Resolve(ctx, model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "task-short-outcome"}, []model.SecretRef{{
		Name:   "resolved",
		Scope:  nibworker.SecretScopeRedactOnly,
		Source: "SOFA_RESOLVED_SHORT",
	}})
	require.NoError(t, err)
	resolved.AddRedactionValues([]string{inlineSecret})

	events := &outcomeEventCapture{}
	bundle := &workerRunBundle{
		payload: SofaWorkerTaskPayload{Fence: taskFence{TaskID: "task-short-outcome", Generation: 1}},
		scope:   newAttemptScope(1, 1),
		secrets: resolved,
	}
	outcome := NodeOutcome{
		Status:         StatusFailed,
		FailureReason:  "session failed: " + inlineSecret + " resolved " + resolvedSecret,
		ResultJSON:     json.RawMessage(`{"error":"inline ` + inlineSecret + ` resolved ` + resolvedSecret + `"}`),
		PauseReason:    "pause " + inlineSecret,
		FallbackReason: "fallback " + resolvedSecret,
		DecisionRequest: &session.DecisionRequest{
			Question:          "decide " + inlineSecret,
			Context:           "context " + resolvedSecret,
			Options:           []string{"use " + inlineSecret, "avoid " + resolvedSecret},
			Recommended:       "use " + inlineSecret,
			RecommendedReason: "because " + resolvedSecret,
			OptionHints:       map[string]string{"use " + inlineSecret: "hint " + resolvedSecret},
			Questions: []session.DecisionQuestion{{
				ID:          "q1",
				Question:    "inner " + inlineSecret,
				Options:     []string{"opt " + resolvedSecret},
				OptionHints: map[string]string{"k": "v " + inlineSecret},
			}},
		},
	}

	executor := &SofaWorkerExecutor{}
	got, err := executor.settleRun(ctx, nibworker.AssignedTask{}, &outcomeEventRuntime{events: events}, bundle, outcome, nil)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusFailed, got.Status)
	assert.NotContains(t, got.ErrorMessage, inlineSecret)
	assert.NotContains(t, got.ErrorMessage, resolvedSecret)

	require.Len(t, events.events, 1)
	assert.Equal(t, "sofa.worker.outcome", events.events[0].Type)
	rawEvent := string(events.events[0].Payload)
	assert.NotContains(t, rawEvent, inlineSecret)
	assert.NotContains(t, rawEvent, resolvedSecret)
	var payload workerOutcomeEvent
	require.NoError(t, json.Unmarshal(events.events[0].Payload, &payload))
	assert.Contains(t, payload.FailureReason, "[redacted]")
	assert.Contains(t, payload.FallbackReason, "[redacted]")
	assert.Contains(t, payload.PauseReason, "[redacted]")
}

func TestSettleRunStrictlyScrubsJSONEscapedShortSecretsFromOutcomeEvent(t *testing.T) {
	t.Parallel()

	const shortSecret = `q"`
	resultJSON, err := json.Marshal(map[string]string{"error": "failed " + shortSecret})
	require.NoError(t, err)
	require.Contains(t, string(resultJSON), `q\"`)

	resolved := secrets.NewEmpty()
	resolved.AddRedactionValues([]string{shortSecret})
	events := &outcomeEventCapture{}
	bundle := &workerRunBundle{
		payload: SofaWorkerTaskPayload{Fence: taskFence{TaskID: "task-json-escaped-outcome", Generation: 1}},
		scope:   newAttemptScope(1, 1),
		secrets: resolved,
	}
	outcome := NodeOutcome{
		Status:        StatusFailed,
		FailureReason: "session failed: " + shortSecret,
		ResultJSON:    resultJSON,
	}

	executor := &SofaWorkerExecutor{}
	got, err := executor.settleRun(context.Background(), nibworker.AssignedTask{}, &outcomeEventRuntime{events: events}, bundle, outcome, nil)
	require.NoError(t, err)
	assert.NotContains(t, got.ErrorMessage, shortSecret)

	require.Len(t, events.events, 1)
	rawEvent := string(events.events[0].Payload)
	assert.NotContains(t, rawEvent, `q\"`)
	var payload workerOutcomeEvent
	require.NoError(t, json.Unmarshal(events.events[0].Payload, &payload))
	assert.NotContains(t, string(payload.ResultJSON), `q\"`)
	var decoded map[string]string
	require.NoError(t, json.Unmarshal(payload.ResultJSON, &decoded))
	assert.Equal(t, "failed [redacted]", decoded["error"])
}

func TestSettleRunStrictlyScrubsHTMLJSONEscapedShortSecretsFromOutcomeEvent(t *testing.T) {
	t.Parallel()

	const shortSecret = "q<"
	resultJSON, err := json.Marshal(map[string]string{"error": "failed " + shortSecret})
	require.NoError(t, err)
	require.Contains(t, string(resultJSON), `q\u003c`)

	resolved := secrets.NewEmpty()
	resolved.AddRedactionValues([]string{shortSecret})
	events := &outcomeEventCapture{}
	bundle := &workerRunBundle{
		payload: SofaWorkerTaskPayload{Fence: taskFence{TaskID: "task-html-escaped-outcome", Generation: 1}},
		scope:   newAttemptScope(1, 1),
		secrets: resolved,
	}
	outcome := NodeOutcome{
		Status:        StatusFailed,
		FailureReason: "session failed: " + shortSecret,
		ResultJSON:    resultJSON,
	}

	executor := &SofaWorkerExecutor{}
	got, err := executor.settleRun(context.Background(), nibworker.AssignedTask{}, &outcomeEventRuntime{events: events}, bundle, outcome, nil)
	require.NoError(t, err)
	assert.NotContains(t, got.ErrorMessage, shortSecret)

	require.Len(t, events.events, 1)
	rawEvent := string(events.events[0].Payload)
	assert.NotContains(t, rawEvent, `q\u003c`)
	var payload workerOutcomeEvent
	require.NoError(t, json.Unmarshal(events.events[0].Payload, &payload))
	assert.NotContains(t, string(payload.ResultJSON), `q\u003c`)
	var decoded map[string]string
	require.NoError(t, json.Unmarshal(payload.ResultJSON, &decoded))
	assert.Equal(t, "failed [redacted]", decoded["error"])
}

func TestSettleRunSuppressesUnscrubbableShortSecretOutcomeDiagnostics(t *testing.T) {
	t.Parallel()

	const shortSecret = "q9z"
	events := &outcomeEventCapture{}
	bundle := &workerRunBundle{
		payload: SofaWorkerTaskPayload{Fence: taskFence{TaskID: "task-short-suppressed", Generation: 1}},
		scope:   newAttemptScope(1, 1),
		secrets: nonStrictShortSecretAccess{values: []string{shortSecret}},
	}
	outcome := NodeOutcome{
		Status:          StatusFailed,
		FailureReason:   "session failed: " + shortSecret,
		FallbackReason:  "fallback " + shortSecret,
		PauseReason:     "pause " + shortSecret,
		ResultJSON:      json.RawMessage(`{"error":"` + shortSecret + `"}`),
		DecisionRequest: &session.DecisionRequest{Question: "decide " + shortSecret},
	}

	executor := &SofaWorkerExecutor{}
	got, err := executor.settleRun(context.Background(), nibworker.AssignedTask{}, &outcomeEventRuntime{events: events}, bundle, outcome, nil)
	require.NoError(t, err)
	assert.Empty(t, got.ErrorMessage)

	require.Len(t, events.events, 1)
	assert.NotContains(t, string(events.events[0].Payload), shortSecret)
	var payload workerOutcomeEvent
	require.NoError(t, json.Unmarshal(events.events[0].Payload, &payload))
	assert.Empty(t, payload.ResultJSON)
	assert.Nil(t, payload.DecisionRequest)
	assert.Empty(t, payload.FailureReason)
	assert.Empty(t, payload.FallbackReason)
	assert.Empty(t, payload.PauseReason)
}

func TestSettleRunPreservesSuccessfulResultJSONSchemaWithShortSecret(t *testing.T) {
	t.Parallel()

	resolved := secrets.NewEmpty()
	resolved.AddRedactionValues([]string{"7"})
	events := &outcomeEventCapture{}
	bundle := &workerRunBundle{
		payload: SofaWorkerTaskPayload{Fence: taskFence{TaskID: "task-result-schema", Generation: 1}},
		scope:   newAttemptScope(1, 1),
		secrets: resolved,
	}
	outcome := NodeOutcome{
		Status: StatusSucceeded,
		ResultJSON: json.RawMessage(`{
			"count7": 7,
			"ok": true,
			"nothing": null,
			"nested": {"note": "safe"},
			"items": [7, false, null, {"label": "safe"}],
			"diagnostic": "secret 7 here"
		}`),
	}

	executor := &SofaWorkerExecutor{}
	got, err := executor.settleRun(context.Background(), nibworker.AssignedTask{}, &outcomeEventRuntime{events: events}, bundle, outcome, nil)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, got.Status)
	require.Len(t, events.events, 1)

	var payload workerOutcomeEvent
	require.NoError(t, json.Unmarshal(events.events[0].Payload, &payload))
	require.NotEmpty(t, payload.ResultJSON)

	var decoded map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(payload.ResultJSON, &decoded))
	require.Contains(t, decoded, "count7", "object keys must remain stable during strict result scrubbing")
	assert.Equal(t, "7", strings.TrimSpace(string(decoded["count7"])),
		"numeric scalars must not be rewritten by a digit secret")
	assert.Equal(t, "true", strings.TrimSpace(string(decoded["ok"])))
	assert.Equal(t, "null", strings.TrimSpace(string(decoded["nothing"])))
	assert.JSONEq(t, `{"note":"safe"}`, string(decoded["nested"]))
	assert.JSONEq(t, `[7,false,null,{"label":"safe"}]`, string(decoded["items"]))
	var diagnostic string
	require.NoError(t, json.Unmarshal(decoded["diagnostic"], &diagnostic))
	assert.Equal(t, "secret [redacted] here", diagnostic)
}

func TestSettleRunStrictlyScrubsEquivalentJSONEscapedFailureForms(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		secret     string
		resultJSON string
		want       string
		leaks      []string
	}{
		{
			name:       "html escaped angle bracket",
			secret:     "q<",
			resultJSON: `{"literal":"fail q<","escaped":"fail q\u003c"}`,
			want:       "fail [redacted]",
			leaks:      []string{"q<", `q\u003c`},
		},
		{
			name:       "escaped quote",
			secret:     `q"`,
			resultJSON: `{"literal":"say q\"","escaped":"say q\u0022"}`,
			want:       `say [redacted]`,
			leaks:      []string{`q\"`, `q\u0022`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved := secrets.NewEmpty()
			resolved.AddRedactionValues([]string{tc.secret})
			events := &outcomeEventCapture{}
			bundle := &workerRunBundle{
				payload: SofaWorkerTaskPayload{Fence: taskFence{TaskID: "task-json-equivalent-" + tc.name, Generation: 1}},
				scope:   newAttemptScope(1, 1),
				secrets: resolved,
			}
			outcome := NodeOutcome{
				Status:        StatusFailed,
				FailureReason: "session failed: " + tc.secret,
				ResultJSON:    json.RawMessage(tc.resultJSON),
			}

			executor := &SofaWorkerExecutor{}
			_, err := executor.settleRun(context.Background(), nibworker.AssignedTask{}, &outcomeEventRuntime{events: events}, bundle, outcome, nil)
			require.NoError(t, err)
			require.Len(t, events.events, 1)
			rawEvent := string(events.events[0].Payload)
			for _, leak := range tc.leaks {
				assert.NotContains(t, rawEvent, leak)
			}

			var payload workerOutcomeEvent
			require.NoError(t, json.Unmarshal(events.events[0].Payload, &payload))
			var decoded map[string]string
			require.NoError(t, json.Unmarshal(payload.ResultJSON, &decoded))
			assert.Equal(t, tc.want, decoded["literal"])
			assert.Equal(t, tc.want, decoded["escaped"])
		})
	}
}

func TestSettleRunStrictlyScrubsFailureResultJSONKeys(t *testing.T) {
	t.Parallel()

	const shortSecret = "q9z"
	resolved := secrets.NewEmpty()
	resolved.AddRedactionValues([]string{shortSecret})
	events := &outcomeEventCapture{}
	bundle := &workerRunBundle{
		payload: SofaWorkerTaskPayload{Fence: taskFence{TaskID: "task-result-key", Generation: 1}},
		scope:   newAttemptScope(1, 1),
		secrets: resolved,
	}
	outcome := NodeOutcome{
		Status:        StatusFailed,
		FailureReason: "failed",
		ResultJSON:    json.RawMessage(`{"key-` + shortSecret + `":"value-` + shortSecret + `"}`),
	}

	executor := &SofaWorkerExecutor{}
	_, err := executor.settleRun(context.Background(), nibworker.AssignedTask{}, &outcomeEventRuntime{events: events}, bundle, outcome, nil)
	require.NoError(t, err)
	require.Len(t, events.events, 1)

	var payload workerOutcomeEvent
	require.NoError(t, json.Unmarshal(events.events[0].Payload, &payload))
	assert.NotContains(t, string(payload.ResultJSON), shortSecret)
	var decoded map[string]string
	require.NoError(t, json.Unmarshal(payload.ResultJSON, &decoded))
	assert.Equal(t, "value-[redacted]", decoded["key-[redacted]"])
}

func TestForwardHarnessEventsStrictlyScrubsShortDiagnosticSecrets(t *testing.T) {
	t.Parallel()

	const (
		inlineSecret   = "q9z"
		resolvedSecret = "x7"
	)
	ctx := context.Background()
	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_HARNESS_SHORT_RESOLVED" {
				return resolvedSecret, true
			}
			return "", false
		},
	}).Resolve(ctx, model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "task-harness-warning"}, []model.SecretRef{{
		Name:   "resolved",
		Scope:  nibworker.SecretScopeRedactOnly,
		Source: "SOFA_HARNESS_SHORT_RESOLVED",
	}})
	require.NoError(t, err)
	resolved.AddRedactionValues([]string{inlineSecret})

	events := &outcomeEventCapture{}
	emit, flush := forwardHarnessEvents(ctx, events, resolved)
	emit(harnessruntime.Event{
		Kind:         harnessruntime.EventSessionWarning,
		Text:         "transport warning inline " + inlineSecret + " resolved " + resolvedSecret,
		ErrorMessage: "transport cause inline " + inlineSecret + " resolved " + resolvedSecret,
	})
	emit(harnessruntime.Event{
		Kind:         harnessruntime.EventSubagentFailed,
		Text:         "subagent failed inline " + inlineSecret + " resolved " + resolvedSecret,
		ErrorMessage: "subagent cause inline " + inlineSecret + " resolved " + resolvedSecret,
	})
	emit(harnessruntime.Event{Kind: harnessruntime.EventAssistantMessageDelta, Text: "ordinary output"})
	flush()

	byKind := make(map[string]harnessEventPayload)
	rawByKind := make(map[string]string)
	for _, event := range events.events {
		var payload harnessEventPayload
		require.NoError(t, json.Unmarshal(event.Payload, &payload))
		byKind[payload.Kind] = payload
		rawByKind[payload.Kind] = string(event.Payload)
	}

	for _, kind := range []harnessruntime.EventKind{harnessruntime.EventSessionWarning, harnessruntime.EventSubagentFailed} {
		name := harnessEventKindName(kind)
		payload, ok := byKind[name]
		require.True(t, ok, "missing forwarded diagnostic event %q", name)
		assert.Contains(t, payload.Error, "[redacted]")
		assert.Contains(t, payload.Text, "[redacted]")
		assert.NotContains(t, rawByKind[name], inlineSecret)
		assert.NotContains(t, rawByKind[name], resolvedSecret)
	}

	ordinary := byKind[harnessEventKindName(harnessruntime.EventAssistantMessageDelta)]
	assert.Equal(t, "ordinary output", ordinary.Text)
	assert.Empty(t, ordinary.Error)
}

func TestHarnessEventPayloadFailsClosedForUnscrubbableShortSecret(t *testing.T) {
	t.Parallel()

	access := nonStrictShortSecretAccess{values: []string{"q9z"}}
	warning := harnessEventPayloadFor(harnessruntime.Event{
		Kind:         harnessruntime.EventSessionWarning,
		Text:         "warning q9z",
		ErrorMessage: "cause q9z",
	}, access)
	assert.Empty(t, warning.Error, "an unsafe diagnostic must be suppressed")
	assert.Empty(t, warning.Text, "warning text carrying an unsafe diagnostic must be suppressed")

	ordinary := harnessEventPayloadFor(harnessruntime.Event{
		Kind: harnessruntime.EventAssistantMessageDelta,
		Text: "ordinary output",
	}, access)
	assert.Equal(t, "ordinary output", ordinary.Text)
	assert.Empty(t, ordinary.Error)
}
