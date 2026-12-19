package worker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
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

			sink := &qc105EventSink{}
			scrubbing := newScrubbingEventSink(sink, resolved)
			require.NoError(t, scrubbing.Emit(context.Background(), executor.Event{
				Type:    harnessQCVerdictSummaryType,
				Payload: raw,
			}))
			require.Len(t, sink.events, 1)

			var emitted map[string]any
			require.NoError(t, json.Unmarshal(sink.events[0].Payload, &emitted))
			assert.Equal(t, harnessQCVerdictSummaryType, sink.events[0].Type)
			assert.Equal(t, "qc_verdict_summary", emitted["kind"])
			assert.Equal(t, "qc", emitted["session_role"])
			result, ok := emitted["result"].(map[string]any)
			require.True(t, ok, "result schema key must survive redaction: %s", string(sink.events[0].Payload))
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
