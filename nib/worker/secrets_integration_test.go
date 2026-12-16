package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

type recordingEventSink struct {
	mu     sync.Mutex
	events []executor.Event
}

func (s *recordingEventSink) Emit(_ context.Context, event executor.Event) error {
	s.mu.Lock()
	s.events = append(s.events, event)
	s.mu.Unlock()
	return nil
}

func (s *recordingEventSink) snapshot() []executor.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]executor.Event(nil), s.events...)
}

func newSecretsTestWorker(t *testing.T, resolver secrets.SecretResolver, sink executor.EventSink, exec executor.TaskExecutor) (*TaskWorker, *fakeTasks) {
	t.Helper()
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.exec", exec))
	tasks := &fakeTasks{}
	w, err := NewTaskWorker(Options{
		ProcessID:      "proc-1",
		AppID:          "worker-app",
		Executors:      builtin,
		Capacity:       Capacity{MaxConcurrency: 1},
		Registry:       &fakeRegistry{},
		Tasks:          tasks,
		BlobStore:      mustLocalStore(t),
		SecretResolver: resolver,
		EventSink:      sink,
	})
	require.NoError(t, err)
	return w, tasks
}

func mustLocalStore(t *testing.T) blob.Store {
	t.Helper()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	return store
}

func secretStartRequest(owner model.OwnerRef, refs []model.SecretRef) StartTaskReq {
	req := startTaskRequest("proc-1", "task-secret", "lease-secret")
	req.Spec.Owner = owner
	req.Spec.SecretRefs = refs
	return req
}

func TestWorkerResolvesSecretsInMemoryAndScrubsAllOutputs(t *testing.T) {
	const (
		llmSecret    = "sk-live-worker-0123456789ABCDEF"
		redactSecret = "redact-only-worker-9876543210"
	)
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			switch key {
			case "SOFA_LLM_KEY":
				return llmSecret, true
			case "SOFA_REDACT_KEY":
				return redactSecret, true
			default:
				return "", false
			}
		},
	})
	sink := &recordingEventSink{}

	var captured struct {
		mu            sync.Mutex
		assignJSON    []byte
		env           []string
		access        executor.SecretAccess
		streamOut     string
		sandboxHandle executor.SandboxManager
		execErr       error
	}
	exec := testExec(func(ctx context.Context, assign executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		rawAssign, err := json.Marshal(assign)
		if err != nil {
			return executor.Outcome{}, err
		}
		secretRuntime, ok := rt.(executor.SecretRuntime)
		if !ok {
			return executor.Outcome{}, errors.New("runtime does not expose secret capability")
		}
		access := secretRuntime.Secrets()
		if access == nil {
			return executor.Outcome{}, errors.New("secret access is nil")
		}
		llmValues := access.ValuesForScope(executor.SecretScopeLLMProxy)
		if llmValues["llm"] != llmSecret {
			return executor.Outcome{}, errors.New("authorized llm secret was not resolved in memory")
		}
		if access.ValuesForScope(executor.SecretScopeRedactOnly) != nil {
			return executor.Outcome{}, errors.New("redact_only secret must not be exposed as a value")
		}

		stream := strings.Repeat("x", secrets.StreamWindowBytes-len(llmSecret)/2) + llmSecret + "\n"
		out1, rest := access.ScrubStreamChunk([]byte(stream[:secrets.StreamWindowBytes]))
		out2, rest2 := access.ScrubStreamChunk(append(rest, []byte(stream[secrets.StreamWindowBytes:])...))
		streamed := out1 + out2 + access.Scrub(string(rest2))

		payload, err := json.Marshal(map[string]any{
			"message": "leaked " + llmSecret,
			"audit":   redactSecret,
		})
		if err != nil {
			return executor.Outcome{}, err
		}
		if err := rt.Events().Emit(ctx, executor.Event{Type: "log-" + llmSecret, Payload: payload}); err != nil {
			return executor.Outcome{}, err
		}
		if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{
			Data: []byte(`{"token":"` + llmSecret + `","audit":"` + redactSecret + `"}`),
		}); err != nil {
			return executor.Outcome{}, err
		}

		captured.mu.Lock()
		captured.assignJSON = rawAssign
		captured.env = os.Environ()
		captured.access = access
		captured.streamOut = streamed
		captured.sandboxHandle = rt.Sandboxes()
		captured.mu.Unlock()

		return executor.Outcome{
			Status:        model.TaskStatusSucceeded,
			OutcomeDigest: "digest-" + llmSecret,
			ArtifactRefs: []model.ArtifactRef{{
				Name:    "artifact-" + llmSecret,
				BlobKey: "keys/" + llmSecret,
				Digest:  "sha256:" + llmSecret,
			}},
		}, nil
	})

	w, tasks := newSecretsTestWorker(t, resolver, sink, exec)
	req := secretStartRequest(
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"},
		[]model.SecretRef{
			{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy},
			{Name: "audit", Source: "SOFA_REDACT_KEY", Scope: model.SecretScopeRedactOnly},
		},
	)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Eventually(t, func() bool {
		return w.ActiveTasks() == 0 && tasks.completeCount() == 1
	}, 2*time.Second, 10*time.Millisecond)

	captured.mu.Lock()
	assignJSON := append([]byte(nil), captured.assignJSON...)
	envSnapshot := append([]string(nil), captured.env...)
	access := captured.access
	streamOut := captured.streamOut
	sandboxHandle := captured.sandboxHandle
	captured.mu.Unlock()

	assert.NotContains(t, string(assignJSON), llmSecret)
	assert.NotContains(t, string(assignJSON), redactSecret)
	assert.Nil(t, sandboxHandle, "sandbox capability must not expose resolved secrets")
	for _, entry := range envSnapshot {
		assert.NotContains(t, entry, llmSecret)
		assert.NotContains(t, entry, redactSecret)
	}
	assert.NotContains(t, streamOut, llmSecret)
	assert.Contains(t, streamOut, redact.Placeholder)

	events := sink.snapshot()
	require.Len(t, events, 1)
	assert.NotContains(t, events[0].Type, llmSecret)
	assert.NotContains(t, string(events[0].Payload), llmSecret)
	assert.NotContains(t, string(events[0].Payload), redactSecret)
	assert.Contains(t, string(events[0].Payload), redact.Placeholder)

	tasks.mu.Lock()
	require.Len(t, tasks.completes, 1)
	complete := tasks.completes[0]
	require.Len(t, tasks.checkpoints, 1)
	checkpoint := tasks.checkpoints[0]
	tasks.mu.Unlock()
	assert.NotContains(t, complete.OutcomeDigest, llmSecret)
	assert.NotContains(t, complete.OutcomeDigest, redactSecret)
	assert.Contains(t, complete.OutcomeDigest, redact.Placeholder)
	for _, ref := range complete.ArtifactRefs {
		assert.NotContains(t, ref.Name, llmSecret)
		assert.NotContains(t, ref.BlobKey, llmSecret)
		assert.NotContains(t, ref.Digest, llmSecret)
	}
	assert.NotContains(t, checkpoint.OutcomeDigest, llmSecret)
	assert.NotContains(t, checkpoint.OutcomeDigest, redactSecret)

	blobData, err := blobDataForKey(t, w.opts.BlobStore, checkpoint.BlobKey)
	require.NoError(t, err)
	assert.NotContains(t, string(blobData), llmSecret)
	assert.NotContains(t, string(blobData), redactSecret)
	assert.Contains(t, string(blobData), redact.Placeholder)

	require.NotNil(t, access)
	require.Eventually(t, func() bool {
		return access.ValuesForScope(executor.SecretScopeLLMProxy) == nil &&
			access.Scrub(llmSecret) == llmSecret
	}, time.Second, 10*time.Millisecond, "task secrets must be cleared when the task ends")
}

func blobDataForKey(t *testing.T, store blob.Store, key string) ([]byte, error) {
	t.Helper()
	reader, _, err := store.Get(context.Background(), key, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(reader); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func TestWorkerRejectsUnauthorizedSecretRefsWithStructuredErrors(t *testing.T) {
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_LLM_KEY" {
				return "sk-live-authorized-0123456789", true
			}
			return "", false
		},
	})
	var calls int
	exec := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		calls++
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w, tasks := newSecretsTestWorker(t, resolver, nil, exec)

	cases := []struct {
		name       string
		req        StartTaskReq
		wantStatus int
		wantCode   string
	}{
		{
			name: "cross namespace owner",
			req: secretStartRequest(
				model.OwnerRef{Namespace: "ext", Kind: "ext.unit", ID: "run-1"},
				[]model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}},
			),
			wantStatus: http.StatusForbidden,
			wantCode:   string(secrets.CodeOwnerUnauthorized),
		},
		{
			name: "unknown scope",
			req: secretStartRequest(
				model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"},
				[]model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: "admin"}},
			),
			wantStatus: http.StatusForbidden,
			wantCode:   string(secrets.CodeScopeUnauthorized),
		},
		{
			name: "inline plaintext source",
			req: secretStartRequest(
				model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"},
				[]model.SecretRef{{Name: "llm", Source: "sk-live-inline-plaintext", Scope: model.SecretScopeLLMProxy}},
			),
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   string(secrets.CodeInvalidRef),
		},
		{
			name: "missing host source",
			req: secretStartRequest(
				model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"},
				[]model.SecretRef{{Name: "llm", Source: "SOFA_MISSING_KEY", Scope: model.SecretScopeLLMProxy}},
			),
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   string(secrets.CodeSourceMissing),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postJSON(t, w.Handler(), "/start_task", tc.req)
			require.Equal(t, tc.wantStatus, rec.Code)
			body := decodeWorkerError(t, rec)
			assert.Equal(t, tc.wantCode, body["code"])
			assert.NotContains(t, body["message"], "sk-live-")
		})
	}

	rawBody := []byte(`{"task_id":"task-inline","spec":{"task_id":"task-inline","owner":{"namespace":"sofa","kind":"sofa.node","id":"run-1"},"executor":"test.exec","generation":1,"secret_refs":[{"name":"llm","source":"SOFA_LLM_KEY","scope":"llm_proxy","value":"sk-live-inline"}]},"generation":1,"attempt":1,"lease_id":"lease-inline","process_id":"proc-1"}`)
	req := httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(rawBody))
	rec := httptest.NewRecorder()
	w.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	body := decodeWorkerError(t, rec)
	assert.Equal(t, "INVALID_INPUT", body["code"])

	time.Sleep(30 * time.Millisecond)
	assert.Zero(t, calls, "rejected secret refs must never invoke the executor")
	assert.Zero(t, w.ActiveTasks())
	assert.Zero(t, tasks.completeCount())
}

func decodeWorkerError(t *testing.T, rec *httptest.ResponseRecorder) map[string]string {
	t.Helper()
	var body map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	return body
}

func TestTaskCheckpointStoreScrubsMetadataAndData(t *testing.T) {
	const secret = "sk-live-checkpoint-0123456789"
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) { return secret, key == "SOFA_LLM_KEY" },
	})
	resolved, err := resolver.Resolve(context.Background(),
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"},
		[]model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}},
	)
	require.NoError(t, err)

	store := &taskCheckpointStore{secrets: resolved}
	scrubbed := store.scrubCheckpoint(executor.Checkpoint{
		Seq:           1,
		OutcomeDigest: "digest-" + secret,
		BlobKey:       "checkpoints/" + secret,
		Data:          []byte(`{"token":"` + secret + `"}`),
	})
	assert.NotContains(t, scrubbed.OutcomeDigest, secret)
	assert.NotContains(t, scrubbed.BlobKey, secret)
	assert.NotContains(t, string(scrubbed.Data), secret)
	assert.Contains(t, scrubbed.OutcomeDigest, redact.Placeholder)
	assert.Contains(t, scrubbed.BlobKey, redact.Placeholder)
	assert.Contains(t, string(scrubbed.Data), redact.Placeholder)
}

func TestWorkerScrubsSecretSplitAcrossConsecutiveEvents(t *testing.T) {
	const secret = "sk-live-event-boundary-0123456789ABCDEF"
	half := len(secret) / 2
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) { return secret, key == "SOFA_LLM_KEY" },
	})
	sink := &recordingEventSink{}

	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		// Request the sink separately for each emit to prove taskRuntime.Events()
		// shares task-scoped stream state rather than rebuilding it per call.
		firstSink := rt.Events()
		secondSink := rt.Events()
		if firstSink == nil || secondSink == nil {
			return executor.Outcome{}, errors.New("event sink is nil")
		}
		firstPayload, err := json.Marshal(map[string]any{"message": "prefix-" + secret[:half]})
		if err != nil {
			return executor.Outcome{}, err
		}
		secondPayload, err := json.Marshal(map[string]any{"message": secret[half:] + "-suffix"})
		if err != nil {
			return executor.Outcome{}, err
		}
		if err := firstSink.Emit(ctx, executor.Event{Type: "log", Payload: firstPayload}); err != nil {
			return executor.Outcome{}, err
		}
		if err := secondSink.Emit(ctx, executor.Event{Type: "log", Payload: secondPayload}); err != nil {
			return executor.Outcome{}, err
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})

	w, tasks := newSecretsTestWorker(t, resolver, sink, exec)
	req := secretStartRequest(
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"},
		[]model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}},
	)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Eventually(t, func() bool {
		return w.ActiveTasks() == 0 && tasks.completeCount() == 1
	}, 2*time.Second, 10*time.Millisecond)

	events := sink.snapshot()
	require.Len(t, events, 2)

	var streamed strings.Builder
	for index, event := range events {
		assert.NotContains(t, event.Type, secret)
		assert.True(t, json.Valid(event.Payload), "event %d payload must remain valid JSON", index)
		assert.NotContains(t, string(event.Payload), secret)
		assert.NotContains(t, string(event.Payload), secret[:half])
		assert.NotContains(t, string(event.Payload), secret[half:])

		var decoded map[string]string
		require.NoError(t, json.Unmarshal(event.Payload, &decoded))
		streamed.WriteString(decoded["message"])
	}
	assert.NotContains(t, streamed.String(), secret)
	assert.NotContains(t, streamed.String(), secret[:half])
	assert.NotContains(t, streamed.String(), secret[half:])
	assert.Contains(t, streamed.String(), redact.Placeholder)
}

func TestWorkerScrubs8KiBSecretSplitAcrossConsecutiveEvents(t *testing.T) {
	const secret = "sk-live-event-8k-boundary-0123456789ABCDEF"
	half := len(secret) / 2
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) { return secret, key == "SOFA_LLM_KEY" },
	})
	sink := &recordingEventSink{}

	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		firstPayload, err := json.Marshal(map[string]any{
			"chunk": strings.Repeat("x", secrets.StreamWindowBytes-half) + secret[:half],
		})
		if err != nil {
			return executor.Outcome{}, err
		}
		secondPayload, err := json.Marshal(map[string]any{
			"chunk": secret[half:] + "\ntail\n",
		})
		if err != nil {
			return executor.Outcome{}, err
		}
		if err := rt.Events().Emit(ctx, executor.Event{Type: "tool_output", Payload: firstPayload}); err != nil {
			return executor.Outcome{}, err
		}
		if err := rt.Events().Emit(ctx, executor.Event{Type: "tool_output", Payload: secondPayload}); err != nil {
			return executor.Outcome{}, err
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})

	w, tasks := newSecretsTestWorker(t, resolver, sink, exec)
	req := secretStartRequest(
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"},
		[]model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}},
	)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Eventually(t, func() bool {
		return w.ActiveTasks() == 0 && tasks.completeCount() == 1
	}, 2*time.Second, 10*time.Millisecond)

	events := sink.snapshot()
	require.Len(t, events, 2)

	var streamed strings.Builder
	for _, event := range events {
		assert.True(t, json.Valid(event.Payload))
		assert.NotContains(t, string(event.Payload), secret)
		assert.NotContains(t, string(event.Payload), secret[:half])
		assert.NotContains(t, string(event.Payload), secret[half:])

		var decoded map[string]string
		require.NoError(t, json.Unmarshal(event.Payload, &decoded))
		streamed.WriteString(decoded["chunk"])
	}
	assert.NotContains(t, streamed.String(), secret)
	assert.NotContains(t, streamed.String(), secret[:half])
	assert.NotContains(t, streamed.String(), secret[half:])
	assert.Contains(t, streamed.String(), redact.Placeholder)
	assert.True(t, strings.HasSuffix(streamed.String(), "\ntail\n"))
}

func TestWorkerPreservesNonSecretEventTailMatchingSecretPrefix(t *testing.T) {
	const secret = "sk-live-event-tail-0123456789ABCDEF"
	prefix := secret[:len(secret)/2]

	cases := []struct {
		name         string
		wantJSON     bool
		payload      func() (json.RawMessage, error)
		decode       func(t *testing.T, raw json.RawMessage) string
		wantStreamed string
	}{
		{
			name:     "json object field",
			wantJSON: true,
			payload: func() (json.RawMessage, error) {
				return json.Marshal(map[string]any{"message": "prefix-" + prefix})
			},
			decode: func(t *testing.T, raw json.RawMessage) string {
				t.Helper()
				var decoded map[string]string
				require.NoError(t, json.Unmarshal(raw, &decoded))
				return decoded["message"]
			},
			wantStreamed: "prefix-" + prefix,
		},
		{
			name:     "top-level json string",
			wantJSON: true,
			payload: func() (json.RawMessage, error) {
				return json.Marshal("prefix-" + prefix)
			},
			decode: func(t *testing.T, raw json.RawMessage) string {
				t.Helper()
				var decoded string
				require.NoError(t, json.Unmarshal(raw, &decoded))
				return decoded
			},
			wantStreamed: "prefix-" + prefix,
		},
		{
			name: "raw fragment",
			payload: func() (json.RawMessage, error) {
				return json.RawMessage("prefix-" + prefix), nil
			},
			decode: func(t *testing.T, raw json.RawMessage) string {
				t.Helper()
				return string(raw)
			},
			wantStreamed: "prefix-" + prefix,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
				LookupEnv: func(key string) (string, bool) { return secret, key == "SOFA_LLM_KEY" },
			})
			sink := &recordingEventSink{}
			exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
				payload, err := tc.payload()
				if err != nil {
					return executor.Outcome{}, err
				}
				if err := rt.Events().Emit(ctx, executor.Event{Type: "log", Payload: payload}); err != nil {
					return executor.Outcome{}, err
				}
				return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
			})

			w, tasks := newSecretsTestWorker(t, resolver, sink, exec)
			req := secretStartRequest(
				model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"},
				[]model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}},
			)
			rec := postJSON(t, w.Handler(), "/start_task", req)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Eventually(t, func() bool {
				return w.ActiveTasks() == 0 && tasks.completeCount() == 1
			}, 2*time.Second, 10*time.Millisecond)

			events := sink.snapshot()
			require.NotEmpty(t, events)
			var streamed strings.Builder
			for index, event := range events {
				assert.NotContains(t, event.Type, secret)
				assert.NotContains(t, string(event.Payload), secret)
				if tc.wantJSON {
					assert.True(t, json.Valid(event.Payload), "event %d payload must remain valid JSON", index)
				}
				streamed.WriteString(tc.decode(t, event.Payload))
			}
			assert.Equal(t, tc.wantStreamed, streamed.String(),
				"non-secret tail matching a secret prefix must survive task finalization")
			assert.NotContains(t, streamed.String(), secret)
		})
	}
}

func TestWorkerFinalTailRedactsSecretHeldByLongerPrefix(t *testing.T) {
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
	sink := &recordingEventSink{}
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		payload, err := json.Marshal(map[string]any{"message": "prefix-" + shortSecret})
		if err != nil {
			return executor.Outcome{}, err
		}
		if err := rt.Events().Emit(ctx, executor.Event{Type: "log", Payload: payload}); err != nil {
			return executor.Outcome{}, err
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})

	w, tasks := newSecretsTestWorker(t, resolver, sink, exec)
	req := secretStartRequest(
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"},
		[]model.SecretRef{
			{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy},
			{Name: "audit", Source: "SOFA_AUDIT_KEY", Scope: model.SecretScopeRedactOnly},
		},
	)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Eventually(t, func() bool {
		return w.ActiveTasks() == 0 && tasks.completeCount() == 1
	}, 2*time.Second, 10*time.Millisecond)

	events := sink.snapshot()
	require.NotEmpty(t, events)
	var streamed strings.Builder
	for index, event := range events {
		assert.True(t, json.Valid(event.Payload), "event %d payload must remain valid JSON", index)
		assert.NotContains(t, string(event.Payload), longSecret)
		assert.NotContains(t, string(event.Payload), shortSecret)
		var decoded map[string]string
		require.NoError(t, json.Unmarshal(event.Payload, &decoded))
		streamed.WriteString(decoded["message"])
	}
	assert.Equal(t, "prefix-"+redact.Placeholder, streamed.String())
}

func TestScrubbingEventSinkFinalizeClearsStateAndRejectsLateEvents(t *testing.T) {
	const secret = "sk-live-finalize-clear-0123456789"
	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) { return secret, key == "SOFA_LLM_KEY" },
	}).Resolve(context.Background(),
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"},
		[]model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeRedactOnly}},
	)
	require.NoError(t, err)
	defer resolved.Clear()

	sink := &recordingEventSink{}
	scrubbing := newScrubbingEventSink(sink, resolved)
	require.NotNil(t, scrubbing)

	payload, err := json.Marshal(map[string]any{"message": "tail-" + secret[:len(secret)/2]})
	require.NoError(t, err)
	require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{Type: "log", Payload: payload}))
	require.Len(t, scrubbing.streams, 1)

	require.NoError(t, scrubbing.Finalize(context.Background()))
	assert.Nil(t, scrubbing.streams)
	assert.True(t, scrubbing.closed)
	assert.Len(t, sink.snapshot(), 2)

	require.NoError(t, scrubbing.Finalize(context.Background()))
	late, err := json.Marshal(map[string]any{"message": secret})
	require.NoError(t, err)
	require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{Type: "log", Payload: late}))
	assert.Len(t, sink.snapshot(), 2, "finalize must be idempotent and drop late events")
}
