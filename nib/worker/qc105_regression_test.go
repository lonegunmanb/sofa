package worker

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type qc105EventSink struct {
	events []executor.Event
}

func (s *qc105EventSink) Emit(_ context.Context, event executor.Event) error {
	s.events = append(s.events, event)
	return nil
}

func qc105ResolvedSecrets(t *testing.T) *secrets.ResolvedSecrets {
	t.Helper()
	env := map[string]string{
		"SOFA_QC105_SEVEN":  "7",
		"SOFA_QC105_LBRACE": "{",
		"SOFA_QC105_RBRACE": "}",
		"SOFA_QC105_COLON":  ":",
		"SOFA_QC105_COMMA":  ",",
		"SOFA_QC105_Q9":     "q9",
	}
	refs := make([]model.SecretRef, 0, len(env))
	for key := range env {
		refs = append(refs, model.SecretRef{Name: key, Scope: model.SecretScopeRedactOnly, Source: key})
	}
	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			value, ok := env[key]
			return value, ok
		},
	}).Resolve(context.Background(), model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "qc105-event-sink"}, refs)
	require.NoError(t, err)
	return resolved
}

func TestQC105EventSinkPreservesSuccessfulResultJSONSchemaWithTokenSecrets(t *testing.T) {
	t.Parallel()

	resolved := qc105ResolvedSecrets(t)
	defer resolved.Clear()

	payload := json.RawMessage(`{"kind":"sofa.worker.outcome","status":"SUCCEEDED","task_id":"t1","result_json":{"count7":7,"ok":true,"nothing":null,"nested":{"note":"braces { } colons : commas , seven 7"},"items":[7,false,null,{"label":"seven 7"}],"diagnostic":"braces { } colons : commas , seven 7"}}`)
	sink := &qc105EventSink{}
	scrubbing := newScrubbingEventSinkWithOptions(sink, resolved, "sofa.worker.outcome", nil)
	require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{Type: "sofa.worker.outcome", Payload: payload}))
	require.Len(t, sink.events, 1)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(sink.events[0].Payload, &decoded))
	resultJSON, ok := decoded["result_json"].(map[string]any)
	require.True(t, ok, "successful result_json must stay a JSON object, got %T", decoded["result_json"])
	assert.Equal(t, float64(7), resultJSON["count7"])
	assert.Equal(t, true, resultJSON["ok"])
	assert.Nil(t, resultJSON["nothing"])
	nested, ok := resultJSON["nested"].(map[string]any)
	require.True(t, ok)
	note, _ := nested["note"].(string)
	assert.NotContains(t, note, "{")
	assert.NotContains(t, note, "}")
	assert.NotContains(t, note, ":")
	assert.NotContains(t, note, ",")
	assert.NotContains(t, note, "7")
	assert.Contains(t, note, redact.Placeholder)
	items, ok := resultJSON["items"].([]any)
	require.True(t, ok)
	require.Len(t, items, 4)
	assert.Equal(t, float64(7), items[0])
	assert.Equal(t, false, items[1])
	assert.Nil(t, items[2])
	last, ok := items[3].(map[string]any)
	require.True(t, ok)
	label, _ := last["label"].(string)
	assert.NotContains(t, label, "7")
	assert.Contains(t, label, redact.Placeholder)
	diagnostic, _ := resultJSON["diagnostic"].(string)
	assert.NotContains(t, diagnostic, "{")
	assert.NotContains(t, diagnostic, "7")
	assert.Contains(t, diagnostic, redact.Placeholder)
}

func TestQC105EventSinkStrictlyScrubsEventTypeWithShortSecret(t *testing.T) {
	t.Parallel()

	resolved := qc105ResolvedSecrets(t)
	defer resolved.Clear()

	sink := &qc105EventSink{}
	scrubbing := newScrubbingEventSinkWithOptions(sink, resolved, "sofa.worker.outcome", nil)
	require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
		Type:    "diag-q9-event",
		Payload: json.RawMessage(`{"message":"safe"}`),
	}))
	require.Len(t, sink.events, 1)
	assert.NotContains(t, sink.events[0].Type, "q9")
	assert.Contains(t, sink.events[0].Type, redact.Placeholder)
}

func TestQC105FiniteOutcomePayloadScrubsWithoutTypeCollisionOrTailLoss(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		payload     string
		wantKeys    []string
		wantValues  map[string]string
		assertValid bool
	}{
		{
			name:        "type collision preserves schema keys and exact ordinary values",
			payload:     `{"status":"SUCCEEDED","result_json":{"worker_label":"preserve-me","message":"safe"}}`,
			wantKeys:    []string{"worker_label", "message"},
			wantValues:  map[string]string{"worker_label": "preserve-me", "message": "safe"},
			assertValid: true,
		},
		{
			name:        "trailing bytes that prefix a registered pattern keep full suffix",
			payload:     `{"status":"SUCCEEDED","result_json":{"first":"preserve-me","second":"safe"}}`,
			wantKeys:    []string{"first", "second"},
			wantValues:  map[string]string{"first": "preserve-me", "second": "safe"},
			assertValid: true,
		},
		{
			name:        "value containing secret replaces only the secret portion",
			payload:     `{"status":"SUCCEEDED","result_json":{"worker_label":"prefix worker suffix","message":"worker"}}`,
			wantKeys:    []string{"worker_label", "message"},
			wantValues:  map[string]string{"worker_label": "prefix " + redact.Placeholder + " suffix", "message": redact.Placeholder},
			assertValid: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
				LookupEnv: func(key string) (string, bool) {
					if key == "SOFA_QC105_WORKER" {
						return "worker", true
					}
					return "", false
				},
			}).Resolve(context.Background(), model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "qc105-outcome-audit"}, []model.SecretRef{{
				Name:   "worker",
				Scope:  model.SecretScopeRedactOnly,
				Source: "SOFA_QC105_WORKER",
			}})
			require.NoError(t, err)
			defer resolved.Clear()

			sink := &qc105EventSink{}
			scrubbing := newScrubbingEventSinkWithOptions(sink, resolved, "sofa.worker.outcome", nil)
			require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
				Type:    "sofa.worker.outcome",
				Payload: json.RawMessage(tc.payload),
			}))
			require.Len(t, sink.events, 1)
			if tc.assertValid {
				assert.True(t, json.Valid(sink.events[0].Payload), "payload must remain valid JSON: %s", sink.events[0].Payload)
			}
			var decoded map[string]any
			require.NoError(t, json.Unmarshal(sink.events[0].Payload, &decoded))
			resultJSON, ok := decoded["result_json"].(map[string]any)
			require.True(t, ok, "result_json must remain an object, got %T (%s)", decoded["result_json"], sink.events[0].Payload)
			for _, key := range tc.wantKeys {
				_, exists := resultJSON[key]
				assert.True(t, exists, "expected result_json key %q to survive; got %v", key, resultJSON)
			}
			for key, want := range tc.wantValues {
				assert.Equal(t, want, resultJSON[key], "result_json[%q]", key)
			}
		})
	}
}
