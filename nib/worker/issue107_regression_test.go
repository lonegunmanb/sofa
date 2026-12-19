package worker

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func issue107ResolvedSecrets(t *testing.T) *secrets.ResolvedSecrets {
	t.Helper()
	env := map[string]string{
		// Secrets whose leading bytes are common trailing bytes of enum/metadata
		// strings trigger cross-event holdback in the streaming scrubber.
		"SOFA_ISSUE107_ENV":  "env-secret-0123456789",
		"SOFA_ISSUE107_AWS":  "aws-secret-0123456789",
		"SOFA_ISSUE107_HOST": "hunter2-secret-0123456789",
		"SOFA_ISSUE107_LLM":  "sk-live-issue107-split-secret-0123456789",
		"SOFA_ISSUE107_Q9":   "q9",
	}
	refs := make([]model.SecretRef, 0, len(env))
	for key := range env {
		refs = append(refs, model.SecretRef{
			Name:   key,
			Source: key,
			Scope:  model.SecretScopeRedactOnly,
		})
	}
	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			value, ok := env[key]
			return value, ok
		},
	}).Resolve(context.Background(), model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "issue107"}, refs)
	require.NoError(t, err)
	return resolved
}

func TestIssue107EventSinkPreservesDiscreteMetadataFieldsVerbatim(t *testing.T) {
	t.Parallel()

	resolved := issue107ResolvedSecrets(t)
	defer resolved.Clear()

	sink := &qc105EventSink{}
	scrubbing := newScrubbingEventSink(sink, resolved)
	require.NotNil(t, scrubbing)

	payloads := []string{
		`{"event_id":"ev-1","kind":"assistant_tool_call_delta","message_id":"msg-1","tool_call_id":"call-1","tool_name":"bash","session_role":"worker","session_id":"sess-1","model":"gpt-5","text":"chunk-1"}`,
		`{"event_id":"ev-2","kind":"tool_execution_complete","tool_call_id":"call-1","tool_name":"bash","session_role":"worker","session_id":"sess-1","model":"gpt-5","text":"chunk-2"}`,
		`{"event_id":"ev-3","kind":"assistant_message","session_role":"worker","session_id":"sess-1","model":"gpt-5","text":"chunk-3"}`,
		`{"event_id":"ev-4","kind":"context_pressure","session_role":"worker","session_id":"sess-1","model":"gpt-5","text":"chunk-4"}`,
	}
	for _, payload := range payloads {
		require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
			Type:    "harness.event",
			Payload: json.RawMessage(payload),
		}))
	}
	require.NoError(t, scrubbing.Finalize(context.Background()))

	require.Len(t, sink.events, len(payloads), "metadata-only fields must not produce synthetic tail events")

	type metadata struct {
		EventID     string `json:"event_id"`
		Kind        string `json:"kind"`
		MessageID   string `json:"message_id"`
		ToolCallID  string `json:"tool_call_id"`
		ToolName    string `json:"tool_name"`
		SessionRole string `json:"session_role"`
		SessionID   string `json:"session_id"`
		Model       string `json:"model"`
	}
	wantKinds := []string{
		"assistant_tool_call_delta",
		"tool_execution_complete",
		"assistant_message",
		"context_pressure",
	}
	for index, event := range sink.events {
		assert.True(t, json.Valid(event.Payload), "event %d must remain valid JSON: %s", index, event.Payload)
		var decoded metadata
		require.NoError(t, json.Unmarshal(event.Payload, &decoded))
		assert.Equal(t, wantKinds[index], decoded.Kind, "event %d kind must not rotate or split", index)
		assert.Equal(t, "ev-"+string(rune('1'+index)), decoded.EventID)
		switch index {
		case 0:
			assert.Equal(t, "bash", decoded.ToolName)
			assert.Equal(t, "msg-1", decoded.MessageID)
			assert.Equal(t, "call-1", decoded.ToolCallID)
		case 1:
			assert.Equal(t, "bash", decoded.ToolName)
			assert.Equal(t, "call-1", decoded.ToolCallID)
		default:
			assert.Empty(t, decoded.ToolName)
			assert.Empty(t, decoded.ToolCallID)
		}
		assert.Equal(t, "worker", decoded.SessionRole)
		assert.Equal(t, "sess-1", decoded.SessionID)
		assert.Equal(t, "gpt-5", decoded.Model)
		assert.NotContains(t, string(event.Payload), redact.Placeholder,
			"clean metadata must not be scrubbed as a side effect of holdback")
	}
}

func TestIssue107EventSinkScrubsSplitSecretInStreamingTextWhileMetadataStaysIntact(t *testing.T) {
	t.Parallel()

	const splitSecret = "sk-live-issue107-split-secret-0123456789"
	half := len(splitSecret) / 2
	resolved := issue107ResolvedSecrets(t)
	defer resolved.Clear()

	sink := &qc105EventSink{}
	scrubbing := newScrubbingEventSink(sink, resolved)

	first, err := json.Marshal(map[string]any{
		"event_id":  "ev-stream-1",
		"kind":      "assistant_tool_call_delta",
		"tool_name": "bash",
		"text":      "prefix-" + splitSecret[:half],
	})
	require.NoError(t, err)
	second, err := json.Marshal(map[string]any{
		"event_id":  "ev-stream-2",
		"kind":      "assistant_tool_call_delta",
		"tool_name": "bash",
		"text":      splitSecret[half:] + "-suffix " + "q9",
	})
	require.NoError(t, err)

	require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{Type: "harness.assistant_tool_call_delta", Payload: first}))
	require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{Type: "harness.assistant_tool_call_delta", Payload: second}))
	require.NoError(t, scrubbing.Finalize(context.Background()))

	var streamed strings.Builder
	for index, event := range sink.events {
		assert.True(t, json.Valid(event.Payload), "event %d must remain valid JSON: %s", index, event.Payload)
		assert.NotContains(t, string(event.Payload), splitSecret)
		assert.NotContains(t, string(event.Payload), splitSecret[:half])
		assert.NotContains(t, string(event.Payload), splitSecret[half:])
		assert.NotContains(t, string(event.Payload), "q9")

		var decoded map[string]string
		require.NoError(t, json.Unmarshal(event.Payload, &decoded))
		switch decoded["event_id"] {
		case "ev-stream-1":
			assert.Equal(t, "assistant_tool_call_delta", decoded["kind"])
			assert.Equal(t, "bash", decoded["tool_name"])
		case "ev-stream-2":
			assert.Equal(t, "assistant_tool_call_delta", decoded["kind"])
			assert.Equal(t, "bash", decoded["tool_name"])
		}
		if text, ok := decoded["text"]; ok {
			streamed.WriteString(text)
		}
	}
	assert.Contains(t, streamed.String(), redact.Placeholder)
	assert.Contains(t, streamed.String(), "prefix-")
	assert.Contains(t, streamed.String(), "-suffix")
}

func TestIssue107EventSinkScrubsSecretsEmbeddedInDiscreteMetadataStatelessly(t *testing.T) {
	t.Parallel()

	const embedded = "aws-secret-0123456789"
	resolved := issue107ResolvedSecrets(t)
	defer resolved.Clear()

	sink := &qc105EventSink{}
	scrubbing := newScrubbingEventSink(sink, resolved)

	payload := json.RawMessage(`{"event_id":"ev-` + embedded + `-id","kind":"assistant_message","tool_name":"` + embedded + `","session_id":"` + embedded + `"}`)
	require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
		Type:    "harness.event",
		Payload: payload,
	}))
	require.NoError(t, scrubbing.Finalize(context.Background()))

	require.Len(t, sink.events, 1, "metadata fields must not create streaming tails")
	assert.True(t, json.Valid(sink.events[0].Payload))
	assert.NotContains(t, string(sink.events[0].Payload), embedded)
	var decoded map[string]string
	require.NoError(t, json.Unmarshal(sink.events[0].Payload, &decoded))
	assert.Equal(t, "assistant_message", decoded["kind"])
	assert.Equal(t, "ev-"+redact.Placeholder+"-id", decoded["event_id"])
	assert.Equal(t, redact.Placeholder, decoded["tool_name"])
	assert.Equal(t, redact.Placeholder, decoded["session_id"])
}

func TestIssue107QCRound1FrozenMatrix(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		secrets   []string
		eventType string
		payloads  []string
		expected  []string
	}{
		{
			name:      "metadata_inside_output_object",
			secrets:   []string{"h9", "a9"},
			eventType: "tool_output",
			payloads: []string{
				`{"output":{"tool_name":"bash","kind":"assistant_tool_call_delta","event_id":"ev-h","status":"ready-a"}}`,
				`{"output":{"tool_name":"bash","kind":"assistant_tool_call_delta","event_id":"next-h","status":"ready-a"}}`,
			},
			expected: []string{
				`{"output":{"tool_name":"bash","kind":"assistant_tool_call_delta","event_id":"ev-h","status":"ready-a"}}`,
				`{"output":{"tool_name":"bash","kind":"assistant_tool_call_delta","event_id":"next-h","status":"ready-a"}}`,
			},
		},
		{
			name:      "metadata_inside_content_array",
			secrets:   []string{"h9", "a9"},
			eventType: "tool_output",
			payloads: []string{
				`{"content":[{"type":"path","tool_call_id":"call-a","role":"tech"}]}`,
				`{"content":[{"type":"path","tool_call_id":"next-a","role":"tech"}]}`,
			},
			expected: []string{
				`{"content":[{"type":"path","tool_call_id":"call-a","role":"tech"}]}`,
				`{"content":[{"type":"path","tool_call_id":"next-a","role":"tech"}]}`,
			},
		},
		{
			name:      "stream_under_nonstream_envelope",
			secrets:   []string{"vault-fixture-01"},
			eventType: "tool_output",
			payloads: []string{
				`{"data":{"delta":"before vault-","event_id":"ev-1"}}`,
				`{"data":{"delta":"fixture-01 after","event_id":"ev-2"}}`,
			},
			expected: []string{
				`{"data":{"delta":"before ","event_id":"ev-1"}}`,
				`{"data":{"delta":"[redacted] after","event_id":"ev-2"}}`,
			},
		},
		{
			name:      "stream_under_envelope_array",
			secrets:   []string{"q9"},
			eventType: "tool_output",
			payloads: []string{
				`{"parts":[{"stdout":"left q"}]}`,
				`{"parts":[{"stdout":"9 right"}]}`,
			},
			expected: []string{
				`{"parts":[{"stdout":"left "}]}`,
				`{"parts":[{"stdout":"[redacted] right"}]}`,
			},
		},
		{
			name:      "stream_scalars_in_streaming_array",
			secrets:   []string{"vault-fixture-01"},
			eventType: "tool_output",
			payloads: []string{
				`{"output":["before vault-"]}`,
				`{"output":["fixture-01 after"]}`,
			},
			expected: []string{
				`{"output":["before "]}`,
				`{"output":["[redacted] after"]}`,
			},
		},
		{
			name:      "finite_harness_arguments_snapshot",
			secrets:   []string{"h9"},
			eventType: "harness.assistant_tool_call_delta",
			payloads: []string{
				`{"kind":"assistant_tool_call_delta","event_id":"ev-1","arguments":{"text":"finish"}}`,
				`{"kind":"assistant_tool_call_delta","event_id":"ev-2","arguments":{"text":"fresh"}}`,
			},
			expected: []string{
				`{"kind":"assistant_tool_call_delta","event_id":"ev-1","arguments":{"text":"finish"}}`,
				`{"kind":"assistant_tool_call_delta","event_id":"ev-2","arguments":{"text":"fresh"}}`,
			},
		},
		{
			name:      "stream_when_its_json_key_is_redacted",
			secrets:   []string{"tex", "vault-fixture-01"},
			eventType: "harness.assistant_tool_call_delta",
			payloads: []string{
				`{"kind":"assistant_tool_call_delta","text":"before vault-","event_id":"ev-1"}`,
				`{"kind":"assistant_tool_call_delta","text":"fixture-01 after","event_id":"ev-2"}`,
			},
			expected: []string{
				`{"kind":"assistant_tool_call_delta","[redacted]t":"before ","event_id":"ev-1"}`,
				`{"kind":"assistant_tool_call_delta","[redacted]t":"[redacted] after","event_id":"ev-2"}`,
			},
		},
		{
			name:      "finite_harness_assistant_message",
			secrets:   []string{"h9"},
			eventType: "harness.assistant_message",
			payloads: []string{
				`{"kind":"assistant_message","event_id":"ev-1","message_id":"msg-1","text":"finish"}`,
				`{"kind":"assistant_message","event_id":"ev-2","message_id":"msg-2","text":"fresh"}`,
			},
			expected: []string{
				`{"kind":"assistant_message","event_id":"ev-1","message_id":"msg-1","text":"finish"}`,
				`{"kind":"assistant_message","event_id":"ev-2","message_id":"msg-2","text":"fresh"}`,
			},
		},
		{
			name:      "finite_harness_assistant_reasoning",
			secrets:   []string{"h9"},
			eventType: "harness.assistant_reasoning",
			payloads: []string{
				`{"kind":"assistant_reasoning","event_id":"ev-1","message_id":"msg-1","text":"finish"}`,
				`{"kind":"assistant_reasoning","event_id":"ev-2","message_id":"msg-2","text":"fresh"}`,
			},
			expected: []string{
				`{"kind":"assistant_reasoning","event_id":"ev-1","message_id":"msg-1","text":"finish"}`,
				`{"kind":"assistant_reasoning","event_id":"ev-2","message_id":"msg-2","text":"fresh"}`,
			},
		},
		{
			name:      "stream_harness_assistant_message_delta",
			secrets:   []string{"vault-fixture-01"},
			eventType: "harness.assistant_message_delta",
			payloads: []string{
				`{"kind":"assistant_message_delta","event_id":"ev-1","text":"before vault-"}`,
				`{"kind":"assistant_message_delta","event_id":"ev-2","text":"fixture-01 after"}`,
			},
			expected: []string{
				`{"kind":"assistant_message_delta","event_id":"ev-1","text":"before "}`,
				`{"kind":"assistant_message_delta","event_id":"ev-2","text":"[redacted] after"}`,
			},
		},
		{
			name:      "stream_harness_assistant_reasoning_delta",
			secrets:   []string{"vault-fixture-01"},
			eventType: "harness.assistant_reasoning_delta",
			payloads: []string{
				`{"kind":"assistant_reasoning_delta","event_id":"ev-1","text":"before vault-"}`,
				`{"kind":"assistant_reasoning_delta","event_id":"ev-2","text":"fixture-01 after"}`,
			},
			expected: []string{
				`{"kind":"assistant_reasoning_delta","event_id":"ev-1","text":"before "}`,
				`{"kind":"assistant_reasoning_delta","event_id":"ev-2","text":"[redacted] after"}`,
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			resolved := secrets.NewEmpty()
			resolved.AddRedactionValues(tc.secrets)
			t.Cleanup(resolved.Clear)

			legacySink := &recordingEventSink{}
			taskSink := &recordingTaskEventSink{}
			fixed := time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)
			worker := &TaskWorker{opts: Options{
				EventSink:     legacySink,
				TaskEventSink: taskSink,
				Clock:         func() time.Time { return fixed },
			}}
			act := &activeTask{
				ctx: context.Background(),
				assign: executor.AssignedTask{
					TaskID:     "task-issue107",
					Generation: 1,
					Attempt:    1,
					LeaseID:    "lease-issue107",
				},
				secrets: resolved,
			}
			runtime := newTaskRuntime(worker, act)
			for _, payload := range tc.payloads {
				require.NoError(t, runtime.Events().Emit(context.Background(), executor.Event{
					Type:    tc.eventType,
					Payload: json.RawMessage(payload),
				}))
			}
			assertIssue107WirePayloads(t, legacySink.snapshot(), taskSink.snapshot(), tc.expected)

			runtime.finalizeEvents()
			runtime.finalizeEvents()
			assertIssue107WirePayloads(t, legacySink.snapshot(), taskSink.snapshot(), tc.expected)
		})
	}
}

func assertIssue107WirePayloads(
	t *testing.T,
	legacy []executor.Event,
	taskEvents []task.TaskEvent,
	expected []string,
) {
	t.Helper()
	require.Len(t, legacy, len(expected), "legacy event sink payload count")
	require.Len(t, taskEvents, len(expected), "task event sink payload count")
	for index := range expected {
		assert.JSONEq(t, expected[index], string(legacy[index].Payload), "legacy event %d", index)
		assert.JSONEq(t, expected[index], string(taskEvents[index].Payload), "task event %d", index)
	}
}

func TestIssue107StreamingTailUsesScrubbedKey(t *testing.T) {
	t.Parallel()

	resolved := secrets.NewEmpty()
	resolved.AddRedactionValues([]string{"tex", "vault-fixture-01"})
	t.Cleanup(resolved.Clear)

	legacySink := &recordingEventSink{}
	taskSink := &recordingTaskEventSink{}
	fixed := time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)
	worker := &TaskWorker{opts: Options{
		EventSink:     legacySink,
		TaskEventSink: taskSink,
		Clock:         func() time.Time { return fixed },
	}}
	act := &activeTask{
		ctx: context.Background(),
		assign: executor.AssignedTask{
			TaskID:     "task-issue107-tail",
			Generation: 1,
			Attempt:    1,
			LeaseID:    "lease-issue107-tail",
		},
		secrets: resolved,
	}
	runtime := newTaskRuntime(worker, act)
	payload := json.RawMessage(`{"kind":"assistant_tool_call_delta","text":"before vault-","event_id":"ev-1"}`)
	require.NoError(t, runtime.Events().Emit(context.Background(), executor.Event{
		Type:    "harness.assistant_tool_call_delta",
		Payload: payload,
	}))

	immediate := []string{`{"kind":"assistant_tool_call_delta","[redacted]t":"before ","event_id":"ev-1"}`}
	assertIssue107WirePayloads(t, legacySink.snapshot(), taskSink.snapshot(), immediate)

	runtime.finalizeEvents()
	afterFinalize := slices.Concat(immediate, []string{`{"[redacted]t":"vault-"}`})
	assertIssue107WirePayloads(t, legacySink.snapshot(), taskSink.snapshot(), afterFinalize)

	runtime.finalizeEvents()
	assertIssue107WirePayloads(t, legacySink.snapshot(), taskSink.snapshot(), afterFinalize)
}

type issue107RuntimeFixture struct {
	runtime *taskRuntime
	legacy  *recordingEventSink
	task    *recordingTaskEventSink
}

func newIssue107RuntimeFixture(t *testing.T, initialSecrets []string) *issue107RuntimeFixture {
	t.Helper()
	resolved := secrets.NewEmpty()
	resolved.AddRedactionValues(initialSecrets)
	t.Cleanup(resolved.Clear)
	legacySink := &recordingEventSink{}
	taskSink := &recordingTaskEventSink{}
	fixed := time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)
	worker := &TaskWorker{opts: Options{
		EventSink:     legacySink,
		TaskEventSink: taskSink,
		Clock:         func() time.Time { return fixed },
	}}
	act := &activeTask{
		ctx: context.Background(),
		assign: executor.AssignedTask{
			TaskID:     "qc107",
			Generation: 1,
			Attempt:    1,
			LeaseID:    "lease",
		},
		secrets: resolved,
	}
	return &issue107RuntimeFixture{
		runtime: newTaskRuntime(worker, act),
		legacy:  legacySink,
		task:    taskSink,
	}
}

func (f *issue107RuntimeFixture) emit(t *testing.T, eventType, payload string) {
	t.Helper()
	require.NoError(t, f.runtime.Events().Emit(context.Background(), executor.Event{
		Type:    eventType,
		Payload: json.RawMessage(payload),
	}))
}

func (f *issue107RuntimeFixture) registerSecrets(t *testing.T, values ...string) {
	t.Helper()
	registrar, ok := f.runtime.Secrets().(executor.SecretRedactionRegistrar)
	require.True(t, ok, "runtime secrets must implement SecretRedactionRegistrar")
	registrar.AddRedactionValues(values)
}

func (f *issue107RuntimeFixture) assertPayloads(t *testing.T, expected []string) {
	t.Helper()
	assertIssue107WirePayloads(t, f.legacy.snapshot(), f.task.snapshot(), expected)
}

func TestIssue107TailAfterKeyRegistration(t *testing.T) {
	t.Parallel()

	t.Run("leaf_tail_after_key_registration", func(t *testing.T) {
		t.Parallel()
		fixture := newIssue107RuntimeFixture(t, []string{"vault-fixture-01"})

		first := `{"text":"ready"}`
		fixture.emit(t, "harness.assistant_message_delta", first)
		fixture.assertPayloads(t, []string{first})

		fixture.registerSecrets(t, "tex")
		fixture.emit(t, "harness.assistant_message_delta", `{"text":"before vault-"}`)
		immediate := []string{first, `{"[redacted]t":"before "}`}
		fixture.assertPayloads(t, immediate)

		fixture.runtime.finalizeEvents()
		finalized := slices.Concat(immediate, []string{`{"[redacted]t":"vault-"}`})
		fixture.assertPayloads(t, finalized)
		fixture.runtime.finalizeEvents()
		fixture.assertPayloads(t, finalized)
	})

	t.Run("nested_tail_after_key_registration", func(t *testing.T) {
		t.Parallel()
		fixture := newIssue107RuntimeFixture(t, []string{"vault-fixture-01"})

		first := `{"node-fixture":[{"stdout":"ready"}]}`
		fixture.emit(t, "tool_output", first)
		fixture.assertPayloads(t, []string{first})

		fixture.registerSecrets(t, "node-fixture")
		fixture.emit(t, "tool_output", `{"node-fixture":[{"stdout":"before vault-"}]}`)
		immediate := []string{first, `{"[redacted]":[{"stdout":"before "}]}`}
		fixture.assertPayloads(t, immediate)

		fixture.runtime.finalizeEvents()
		finalized := slices.Concat(immediate, []string{`{"[redacted]":[{"stdout":"vault-"}]}`})
		fixture.assertPayloads(t, finalized)
		fixture.runtime.finalizeEvents()
		fixture.assertPayloads(t, finalized)
	})

	t.Run("continuity_after_key_registration", func(t *testing.T) {
		t.Parallel()
		fixture := newIssue107RuntimeFixture(t, []string{"vault-fixture-01"})

		fixture.emit(t, "harness.assistant_message_delta", `{"text":"before vault-"}`)
		fixture.assertPayloads(t, []string{`{"text":"before "}`})

		fixture.registerSecrets(t, "tex")
		fixture.emit(t, "harness.assistant_message_delta", `{"text":"fixture-01 after"}`)
		expected := []string{`{"text":"before "}`, `{"[redacted]t":"[redacted] after"}`}
		fixture.assertPayloads(t, expected)

		fixture.runtime.finalizeEvents()
		fixture.assertPayloads(t, expected)
		fixture.runtime.finalizeEvents()
		fixture.assertPayloads(t, expected)
	})
}
