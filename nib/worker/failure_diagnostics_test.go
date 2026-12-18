package worker

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

func captureWorkerLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

func assertNoRawSecrets(t *testing.T, label, text string, rawSecrets ...string) {
	t.Helper()
	for _, raw := range rawSecrets {
		assert.NotContains(t, text, raw, "%s must never contain a raw secret", label)
	}
}

func TestWorkerFailureDiagnosticsScrubsBoundsLogsAndPropagatesTerminalError(t *testing.T) {
	const (
		llmSecret     = "sk-llm-worker-0123456789"
		redactSecret  = "redact-only-worker-0123456789"
		harnessSecret = "http://user:harness-proxy-secret-0123456789@proxy.internal:8080"
		inlineSecret  = "sk-inline-rehydrated-0123456789"
	)
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			switch key {
			case "SOFA_LLM_KEY":
				return llmSecret, true
			case "SOFA_REDACT_KEY":
				return redactSecret, true
			case "SOFA_PROXY_URL":
				return harnessSecret, true
			default:
				return "", false
			}
		},
	})
	logs := captureWorkerLogs(t)
	checks := make(chan error, 1)
	exec := testExec(func(_ context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		secretRuntime, ok := rt.(executor.SecretRuntime)
		if !ok || secretRuntime.Secrets() == nil {
			checks <- errors.New("runtime did not expose secret access")
			return executor.Outcome{}, errors.New("runtime did not expose secret access")
		}
		access := secretRuntime.Secrets()
		if access.ValuesForScope(executor.SecretScopeRedactOnly) != nil {
			checks <- errors.New("redact_only scope exposed raw values")
			return executor.Outcome{}, errors.New("redact_only scope exposed raw values")
		}
		llmValues := access.ValuesForScope(executor.SecretScopeLLMProxy)
		harnessValues := access.ValuesForScope(executor.SecretScopeHarnessEnv)
		if llmValues["llm"] != llmSecret || harnessValues["SOFA_PROXY_URL"] != harnessSecret {
			checks <- errors.New("authorized scoped secrets were not resolved in memory")
			return executor.Outcome{}, errors.New("authorized scoped secrets were not resolved in memory")
		}
		if _, leaked := llmValues["SOFA_PROXY_URL"]; leaked {
			checks <- errors.New("cross-scope value leaked into llm_proxy")
			return executor.Outcome{}, errors.New("cross-scope value leaked into llm_proxy")
		}
		if _, leaked := harnessValues["llm"]; leaked {
			checks <- errors.New("cross-scope value leaked into harness_env")
			return executor.Outcome{}, errors.New("cross-scope value leaked into harness_env")
		}
		registrar, ok := access.(executor.SecretRedactionRegistrar)
		if !ok {
			checks <- errors.New("secret access does not support redaction registration")
			return executor.Outcome{}, errors.New("secret access does not support redaction registration")
		}
		registrar.AddRedactionValues([]string{inlineSecret})
		checks <- nil

		message := "provider session exploded: " + llmSecret + " " + redactSecret + " " +
			harnessSecret + " " + inlineSecret + " " + strings.Repeat("界", 1000)
		return executor.Outcome{
			Status:        model.TaskStatusFailed,
			OutcomeDigest: "digest-" + llmSecret,
			ErrorMessage:  message,
			FinishedAt:    time.Now().UTC(),
		}, errors.New("wrapped executor failure: " + inlineSecret)
	})

	w, tasks := newSecretsTestWorker(t, resolver, &recordingEventSink{}, exec)
	req := secretStartRequest(
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-failure-diag"},
		[]model.SecretRef{
			{Name: "llm", Scope: executor.SecretScopeLLMProxy, Source: "SOFA_LLM_KEY"},
			{Name: "audit", Scope: executor.SecretScopeRedactOnly, Source: "SOFA_REDACT_KEY"},
			{Name: "SOFA_PROXY_URL", Scope: executor.SecretScopeHarnessEnv, Source: "SOFA_PROXY_URL"},
		},
	)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.NoError(t, <-checks)
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, time.Second, 10*time.Millisecond)

	tasks.mu.Lock()
	complete := *tasks.completes[0]
	tasks.mu.Unlock()

	assert.Equal(t, model.TaskStatusFailed, complete.Status)
	assert.True(t, utf8.ValidString(complete.ErrorMessage))
	assert.LessOrEqual(t, len(complete.ErrorMessage), task.MaxErrorMessageBytes)
	assert.Contains(t, complete.ErrorMessage, "provider session exploded:")
	assert.Contains(t, complete.ErrorMessage, redact.Placeholder)
	assertNoRawSecrets(t, "CompleteTaskReq.ErrorMessage", complete.ErrorMessage,
		llmSecret, redactSecret, harnessSecret, inlineSecret)
	assertNoRawSecrets(t, "CompleteTaskReq.OutcomeDigest", complete.OutcomeDigest,
		llmSecret, redactSecret, harnessSecret, inlineSecret)

	logText := logs.String()
	assert.Contains(t, logText, "nib worker: task execution failed")
	assert.Contains(t, logText, "provider session exploded:")
	assertNoRawSecrets(t, "worker logs", logText, llmSecret, redactSecret, harnessSecret, inlineSecret)
}

func TestWorkerFailureDiagnosticsScrubsExecutorErrorFallback(t *testing.T) {
	const rawSecret = "redact-only-fallback-secret-0123456789"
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
		return executor.Outcome{Status: model.TaskStatusFailed}, errors.New(
			"harness crashed: " + rawSecret + " " + string([]byte{0xff}) + " " + strings.Repeat("界", 1000),
		)
	})

	w, tasks := newSecretsTestWorker(t, resolver, &recordingEventSink{}, exec)
	req := secretStartRequest(
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-failure-fallback"},
		[]model.SecretRef{{Name: "audit", Scope: executor.SecretScopeRedactOnly, Source: "SOFA_REDACT_KEY"}},
	)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, time.Second, 10*time.Millisecond)

	tasks.mu.Lock()
	complete := *tasks.completes[0]
	tasks.mu.Unlock()

	assert.Equal(t, model.TaskStatusFailed, complete.Status)
	assert.True(t, utf8.ValidString(complete.ErrorMessage))
	assert.LessOrEqual(t, len(complete.ErrorMessage), task.MaxErrorMessageBytes)
	assert.Contains(t, complete.ErrorMessage, "harness crashed:")
	assertNoRawSecrets(t, "CompleteTaskReq.ErrorMessage", complete.ErrorMessage, rawSecret)

	logText := logs.String()
	assert.Contains(t, logText, "nib worker: task execution failed")
	assert.Contains(t, logText, "harness crashed:")
	assertNoRawSecrets(t, "worker logs", logText, rawSecret)
}

func TestWorkerFailureDiagnosticsConvertsNonTerminalExecutorErrorToScrubbedFailure(t *testing.T) {
	const rawSecret = "redact-only-running-secret-0123456789"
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
		return executor.Outcome{Status: model.TaskStatusRunning}, errors.New("session loop failed: " + rawSecret)
	})

	w, tasks := newSecretsTestWorker(t, resolver, &recordingEventSink{}, exec)
	req := secretStartRequest(
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-failure-running"},
		[]model.SecretRef{{Name: "audit", Scope: executor.SecretScopeRedactOnly, Source: "SOFA_REDACT_KEY"}},
	)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, time.Second, 10*time.Millisecond)

	tasks.mu.Lock()
	complete := *tasks.completes[0]
	tasks.mu.Unlock()

	assert.Equal(t, model.TaskStatusFailed, complete.Status)
	assert.NotEmpty(t, complete.OutcomeDigest)
	assert.Contains(t, complete.ErrorMessage, "session loop failed:")
	assertNoRawSecrets(t, "CompleteTaskReq.ErrorMessage", complete.ErrorMessage, rawSecret)
	assertNoRawSecrets(t, "CompleteTaskReq.OutcomeDigest", complete.OutcomeDigest, rawSecret)
	assertNoRawSecrets(t, "worker logs", logs.String(), rawSecret)
}

func TestWorkerFailureDiagnosticsRedactsShortSecretsAcrossLogsAndCompletion(t *testing.T) {
	const (
		harnessSecret = "^"
		auditSecret   = "~"
		llmSecret     = "ab"
		threeBytes    = "q9z"
	)
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			switch key {
			case "SOFA_SHORT_HARNESS":
				return harnessSecret, true
			case "SOFA_SHORT_AUDIT":
				return auditSecret, true
			case "SOFA_SHORT_LLM":
				return llmSecret, true
			case "SOFA_SHORT_EXTRA":
				return threeBytes, true
			default:
				return "", false
			}
		},
	})
	logs := captureWorkerLogs(t)
	exec := testExec(func(_ context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		secretRuntime, ok := rt.(executor.SecretRuntime)
		if !ok || secretRuntime.Secrets() == nil {
			return executor.Outcome{}, errors.New("runtime did not expose secret access")
		}
		registrar, ok := secretRuntime.Secrets().(executor.SecretRedactionRegistrar)
		if !ok {
			return executor.Outcome{}, errors.New("runtime did not expose redaction registration")
		}
		registrar.AddRedactionValues([]string{threeBytes})
		return executor.Outcome{
			Status:        model.TaskStatusFailed,
			OutcomeDigest: "digest-" + llmSecret,
			ErrorMessage:  "short failure diagnostic: " + harnessSecret + " " + auditSecret + " " + llmSecret + " " + threeBytes,
			FinishedAt:    time.Now().UTC(),
		}, errors.New("short executor boom: " + harnessSecret + " " + auditSecret + " " + llmSecret + " " + threeBytes)
	})

	w, tasks := newSecretsTestWorker(t, resolver, &recordingEventSink{}, exec)
	req := secretStartRequest(
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-short-failure-diag"},
		[]model.SecretRef{
			{Name: "llm", Scope: executor.SecretScopeLLMProxy, Source: "SOFA_SHORT_LLM"},
			{Name: "audit", Scope: executor.SecretScopeRedactOnly, Source: "SOFA_SHORT_AUDIT"},
			{Name: "harness", Scope: executor.SecretScopeHarnessEnv, Source: "SOFA_SHORT_HARNESS"},
		},
	)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, time.Second, 10*time.Millisecond)

	tasks.mu.Lock()
	complete := *tasks.completes[0]
	tasks.mu.Unlock()
	rawSecrets := []string{harnessSecret, auditSecret, llmSecret, threeBytes}

	assert.Equal(t, model.TaskStatusFailed, complete.Status)
	assert.Contains(t, complete.ErrorMessage, "short failure diagnostic:")
	assertNoRawSecrets(t, "CompleteTaskReq.ErrorMessage", complete.ErrorMessage, rawSecrets...)
	assertNoRawSecrets(t, "CompleteTaskReq.OutcomeDigest", complete.OutcomeDigest, rawSecrets...)

	logText := logs.String()
	assert.Contains(t, logText, "nib worker: task execution failed")
	assert.Contains(t, logText, "short failure diagnostic:")
	_, loggedError, foundError := strings.Cut(logText, "error=")
	require.True(t, foundError, "the failure diagnostic must be logged")
	assertNoRawSecrets(t, "worker failure log diagnostic", loggedError, rawSecrets...)
}

func TestScrubOutcomePreservesSuccessfulArtifactMetadataAndDigests(t *testing.T) {
	t.Parallel()

	resolved := secrets.NewEmpty()
	resolved.AddRedactionValues([]string{"a"})
	outcome := executor.Outcome{
		Status:        model.TaskStatusSucceeded,
		OutcomeDigest: "0123abcd",
		ArtifactRefs: []model.ArtifactRef{{
			Name:      "report",
			BlobKey:   "runs/r/artifacts/report",
			Digest:    "af08",
			SizeBytes: 12,
		}},
	}

	scrubbed := scrubOutcome(outcome, resolved)
	assert.Equal(t, outcome.OutcomeDigest, scrubbed.OutcomeDigest)
	assert.Equal(t, outcome.ArtifactRefs, scrubbed.ArtifactRefs)

	failed := scrubOutcome(executor.Outcome{
		Status:        model.TaskStatusFailed,
		OutcomeDigest: strings.Repeat("a", 64),
		ErrorMessage:  "failure containing a",
	}, resolved)
	assert.Equal(t, strings.Repeat("a", 64), failed.OutcomeDigest)
	assert.Equal(t, "f"+redact.Placeholder+"ilure cont"+redact.Placeholder+"ining "+redact.Placeholder, failed.ErrorMessage)

	arbitraryHex := scrubOutcome(executor.Outcome{
		Status:        model.TaskStatusFailed,
		OutcomeDigest: "0123abcd",
	}, resolved)
	assert.Equal(t, "0123"+redact.Placeholder+"bcd", arbitraryHex.OutcomeDigest,
		"arbitrary non-digest hex text must not bypass strict failure scrubbing")
}

func TestWorkerCompletionRedactsLongHexSecretsFromUnverifiedExecutorDigests(t *testing.T) {
	const hexSecret = "deadbeefcafebabe"
	for _, status := range []model.TaskStatus{model.TaskStatusSucceeded, model.TaskStatusFailed} {
		t.Run(string(status), func(t *testing.T) {
			resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
				LookupEnv: func(key string) (string, bool) {
					if key == "SOFA_HEX_DIGEST_SECRET" {
						return hexSecret, true
					}
					return "", false
				},
			})
			exec := testExec(func(_ context.Context, _ executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
				return executor.Outcome{
					Status:        status,
					OutcomeDigest: "sha256:" + hexSecret,
					ArtifactRefs: []model.ArtifactRef{{
						Name:      "report",
						BlobKey:   "runs/r/artifacts/report",
						Digest:    "sha256:" + hexSecret,
						SizeBytes: 12,
					}},
					ErrorMessage: "failure if needed",
					FinishedAt:   time.Now().UTC(),
				}, nil
			})

			w, tasks := newSecretsTestWorker(t, resolver, &recordingEventSink{}, exec)
			req := secretStartRequest(
				model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-hex-digest-" + string(status)},
				[]model.SecretRef{{Name: "hex-digest", Scope: executor.SecretScopeRedactOnly, Source: "SOFA_HEX_DIGEST_SECRET"}},
			)
			rec := postJSON(t, w.Handler(), "/start_task", req)
			require.Equal(t, 200, rec.Code, rec.Body.String())
			require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, time.Second, 10*time.Millisecond)

			tasks.mu.Lock()
			complete := *tasks.completes[0]
			tasks.mu.Unlock()

			assert.NotContains(t, complete.OutcomeDigest, hexSecret,
				"long hex secrets must not bypass ordinary redaction in executor outcome digests")
			assert.Contains(t, complete.OutcomeDigest, redact.Placeholder)
			require.Len(t, complete.ArtifactRefs, 1)
			assert.NotContains(t, complete.ArtifactRefs[0].Digest, hexSecret,
				"long hex secrets must not bypass ordinary redaction in artifact digests")
			assert.Contains(t, complete.ArtifactRefs[0].Digest, redact.Placeholder)
		})
	}
}

func TestWorkerSuccessPreservesArtifactMetadataWithAcceptedShortSecret(t *testing.T) {
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_SHORT_SUCCESS" {
				return "a", true
			}
			return "", false
		},
	})
	artifacts := []model.ArtifactRef{{
		Name:      "report",
		BlobKey:   "runs/r/artifacts/report",
		Digest:    "af08",
		SizeBytes: 12,
	}}
	exec := testExec(func(_ context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		secretRuntime, ok := rt.(executor.SecretRuntime)
		if !ok || secretRuntime.Secrets() == nil {
			return executor.Outcome{}, errors.New("runtime did not expose secret access")
		}
		strict, ok := secretRuntime.Secrets().(executor.SecretStrictScrubber)
		if !ok || strict.ScrubStrict("xa") != "x"+redact.Placeholder {
			return executor.Outcome{}, errors.New("short secret was not strictly registered")
		}
		return executor.Outcome{
			Status:        model.TaskStatusSucceeded,
			OutcomeDigest: "0123abcd",
			ArtifactRefs:  artifacts,
			FinishedAt:    time.Now().UTC(),
		}, nil
	})

	w, tasks := newSecretsTestWorker(t, resolver, &recordingEventSink{}, exec)
	req := secretStartRequest(
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-short-success"},
		[]model.SecretRef{{Name: "short", Scope: executor.SecretScopeRedactOnly, Source: "SOFA_SHORT_SUCCESS"}},
	)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, time.Second, 10*time.Millisecond)

	tasks.mu.Lock()
	complete := *tasks.completes[0]
	tasks.mu.Unlock()

	assert.Equal(t, model.TaskStatusSucceeded, complete.Status)
	assert.Equal(t, "0123abcd", complete.OutcomeDigest)
	assert.Equal(t, artifacts, complete.ArtifactRefs)
}
