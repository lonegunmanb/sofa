package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQC102WorkerEventSinkScrubsShortSplitAndMarkerSecrets(t *testing.T) {
	const (
		shortSecret    = "q9"
		markerSecret   = "tok[redacted]tail"
		ordinarySecret = "worker-ordinary-secret-0123456789"
	)
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			switch key {
			case "SOFA_SHORT":
				return shortSecret, true
			case "SOFA_MARKER":
				return markerSecret, true
			case "SOFA_ORDINARY":
				return ordinarySecret, true
			default:
				return "", false
			}
		},
	})
	sink := &recordingEventSink{}
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		first, err := json.Marshal(map[string]any{"message": "prefix q"})
		if err != nil {
			return executor.Outcome{}, err
		}
		second, err := json.Marshal(map[string]any{
			"message": "9 suffix " + markerSecret + " " + ordinarySecret,
		})
		if err != nil {
			return executor.Outcome{}, err
		}
		diag, err := json.Marshal(map[string]any{
			"q9":    "key and " + shortSecret,
			"error": shortSecret + " tail",
		})
		if err != nil {
			return executor.Outcome{}, err
		}
		if err := rt.Events().Emit(ctx, executor.Event{Type: "log", Payload: first}); err != nil {
			return executor.Outcome{}, err
		}
		if err := rt.Events().Emit(ctx, executor.Event{Type: "log", Payload: second}); err != nil {
			return executor.Outcome{}, err
		}
		if err := rt.Events().Emit(ctx, executor.Event{Type: "diag", Payload: diag}); err != nil {
			return executor.Outcome{}, err
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})

	w, tasks := newSecretsTestWorker(t, resolver, sink, exec)
	req := secretStartRequest(
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-qc102-sink"},
		[]model.SecretRef{
			{Name: "SOFA_SHORT", Source: "SOFA_SHORT", Scope: model.SecretScopeHarnessEnv},
			{Name: "audit", Source: "SOFA_MARKER", Scope: model.SecretScopeRedactOnly},
			{Name: "llm", Source: "SOFA_ORDINARY", Scope: model.SecretScopeLLMProxy},
		},
	)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, 2*time.Second, 10*time.Millisecond)

	events := sink.snapshot()
	require.NotEmpty(t, events)
	var streamed strings.Builder
	for index, event := range events {
		payload := string(event.Payload)
		assert.True(t, json.Valid(event.Payload), "event %d payload must remain valid JSON", index)
		assertNoRawSecrets(t, "event payload", payload, shortSecret, markerSecret, ordinarySecret)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(event.Payload, &decoded))
		if message, ok := decoded["message"].(string); ok {
			streamed.WriteString(message)
		}
	}
	assertNotContainsString := func(haystack, needle string) {
		t.Helper()
		assert.False(t, strings.Contains(haystack, needle), "output must not contain %q", needle)
	}
	assertNotContainsString(streamed.String(), shortSecret)
	assert.Contains(t, streamed.String(), redact.Placeholder)
	assert.Contains(t, redact.Placeholder, "[redacted]")
}

func TestQC102WorkerCompletionDoesNotReintroduceSecretViaUTF8Repair(t *testing.T) {
	const (
		rawSecret  = "ab\uFFFDcd"
		invalidMsg = "failed ab\xffcd end"
	)
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_REDACT_KEY" {
				return rawSecret, true
			}
			return "", false
		},
	})
	logs := captureWorkerLogs(t)
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		return executor.Outcome{
			Status:       model.TaskStatusFailed,
			ErrorMessage: invalidMsg,
		}, errors.New("wrapped: " + invalidMsg)
	})

	w, tasks := newSecretsTestWorker(t, resolver, &recordingEventSink{}, exec)
	req := secretStartRequest(
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-qc102-utf8"},
		[]model.SecretRef{{Name: "audit", Source: "SOFA_REDACT_KEY", Scope: model.SecretScopeRedactOnly}},
	)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, 2*time.Second, 10*time.Millisecond)

	tasks.mu.Lock()
	complete := *tasks.completes[0]
	tasks.mu.Unlock()

	assert.Equal(t, model.TaskStatusFailed, complete.Status)
	assert.True(t, utf8.ValidString(complete.ErrorMessage))
	assert.LessOrEqual(t, len(complete.ErrorMessage), task.MaxErrorMessageBytes)
	assert.Contains(t, complete.ErrorMessage, "failed")
	assert.Contains(t, complete.ErrorMessage, redact.Placeholder)
	assertNoRawSecrets(t, "CompleteTaskReq.ErrorMessage", complete.ErrorMessage, rawSecret, invalidMsg)
	assertNoRawSecrets(t, "worker logs", logs.String(), rawSecret, invalidMsg)
}

func TestQC102WorkerCompletionAndLogsScrubMarkerContainingSecret(t *testing.T) {
	const rawSecret = "tok[redacted]tail"
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_REDACT_KEY" {
				return rawSecret, true
			}
			return "", false
		},
	})
	logs := captureWorkerLogs(t)
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		return executor.Outcome{
			Status:       model.TaskStatusFailed,
			ErrorMessage: "completion failed: " + rawSecret,
		}, errors.New("executor failed: " + rawSecret)
	})

	w, tasks := newSecretsTestWorker(t, resolver, &recordingEventSink{}, exec)
	req := secretStartRequest(
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-qc102-marker"},
		[]model.SecretRef{{Name: "audit", Source: "SOFA_REDACT_KEY", Scope: model.SecretScopeRedactOnly}},
	)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, 2*time.Second, 10*time.Millisecond)

	tasks.mu.Lock()
	complete := *tasks.completes[0]
	tasks.mu.Unlock()

	assert.Equal(t, model.TaskStatusFailed, complete.Status)
	assert.Contains(t, complete.ErrorMessage, "completion failed:")
	assert.Contains(t, complete.ErrorMessage, redact.Placeholder)
	assertNoRawSecrets(t, "CompleteTaskReq.ErrorMessage", complete.ErrorMessage, rawSecret)
	assert.Contains(t, logs.String(), "nib worker: task execution failed")
	assertNoRawSecrets(t, "worker logs", logs.String(), rawSecret)
}

func TestQC102NormalizeOutcomeRepairsUTF8BeforeStrictScrubbing(t *testing.T) {
	const rawSecret = "ab\uFFFDcd"
	invalidMsg := "failed ab\xffcd " + strings.Repeat("é", 1200)
	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_REDACT_KEY" {
				return rawSecret, true
			}
			return "", false
		},
	}).Resolve(context.Background(),
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-qc102-normalize"},
		[]model.SecretRef{{Name: "audit", Source: "SOFA_REDACT_KEY", Scope: model.SecretScopeRedactOnly}},
	)
	require.NoError(t, err)

	outcome := normalizeOutcome(executor.Outcome{
		Status:       model.TaskStatusFailed,
		ErrorMessage: invalidMsg,
	}, errors.New("executor failed: "+invalidMsg), time.Now().UTC(), resolved)

	assert.True(t, utf8.ValidString(outcome.ErrorMessage))
	assert.LessOrEqual(t, len(outcome.ErrorMessage), task.MaxErrorMessageBytes)
	assert.Contains(t, outcome.ErrorMessage, redact.Placeholder)
	assertNoRawSecrets(t, "normalizeOutcome.ErrorMessage", outcome.ErrorMessage, rawSecret, invalidMsg)
}
