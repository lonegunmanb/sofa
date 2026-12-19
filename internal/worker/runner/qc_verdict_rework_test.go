package runner

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/session"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

func TestQCVerdictSummaryBuilderIsDeterministic(t *testing.T) {
	t.Parallel()
	verdict := session.QCVerdict{Decision: " PASS ", Summary: " clean "}
	issues := []session.QCIssue{
		{ID: "qc-1", Criterion: "correctness", Code: "NIT", Severity: session.QCSeveritySuggestion, Message: "nit"},
	}
	first := BuildQCRoundVerdictSummary(2, verdict, issues)
	time.Sleep(time.Millisecond)
	second := BuildQCRoundVerdictSummary(2, verdict, issues)
	assert.Equal(t, first, second, "builder must not read the wall clock")
	assert.True(t, first.Timestamp.IsZero())

	var emitted []harnessruntime.Event
	st := &runState{
		req:     NodeExecutionRequest{OnEvent: func(ev harnessruntime.Event) { emitted = append(emitted, ev) }},
		qcRound: 2,
	}
	st.emitQCVerdictSummary(verdict, issues)
	require.Len(t, emitted, 1)
	parsed, ok := ParseQCRoundVerdictSummary(emitted[0].Text)
	require.True(t, ok)
	assert.False(t, parsed.Timestamp.IsZero(), "emitter stamps the emission time")
	assert.Equal(t, time.UTC, parsed.Timestamp.Location())
}

func TestForwardHarnessEventsQCVerdictRedactsStructuredPayload(t *testing.T) {
	t.Parallel()
	const (
		quoteSecret  = `"`
		braceSecret  = `}Z4$worker-fixture`
		opaqueSecret = `opaque-token-XYZ`
	)
	ctx := context.Background()
	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			switch key {
			case "SOFA_QC_QUOTE":
				return quoteSecret, true
			case "SOFA_QC_BRACE":
				return braceSecret, true
			case "SOFA_QC_OPAQUE":
				return opaqueSecret, true
			default:
				return "", false
			}
		},
	}).Resolve(ctx, model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "task-qc"}, []model.SecretRef{
		{Name: "quote", Scope: model.SecretScopeRedactOnly, Source: "SOFA_QC_QUOTE"},
		{Name: "brace", Scope: model.SecretScopeRedactOnly, Source: "SOFA_QC_BRACE"},
		{Name: "opaque", Scope: model.SecretScopeRedactOnly, Source: "SOFA_QC_OPAQUE"},
	})
	require.NoError(t, err)

	at := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	events := &outcomeEventCapture{}
	emit, flush := forwardHarnessEvents(ctx, events, resolved)

	round1 := BuildQCRoundVerdictSummary(1, session.QCVerdict{
		Decision: "pass",
		Summary:  `clean " quoted summary ` + opaqueSecret,
	}, []session.QCIssue{{
		ID: "qc-1", Criterion: "c", Code: "N", Severity: session.QCSeveritySuggestion,
		Message: "brace " + braceSecret + " issue",
	}})
	round1.Timestamp = at
	raw1, err := json.Marshal(round1)
	require.NoError(t, err)
	emit(harnessruntime.Event{
		TimestampUnixNano: at.UnixNano(), Kind: EventKindQCVerdictSummary, SessionRole: "qc", Round: 1, Text: string(raw1),
	})
	flush()

	round2 := BuildQCRoundVerdictSummary(2, session.QCVerdict{
		Decision: "revise",
		Summary:  "revise " + braceSecret,
	}, []session.QCIssue{{
		ID: "qc-2", Criterion: "c", Code: "N", Severity: session.QCSeverityBlocker,
		Message: `quote ` + quoteSecret + ` again`,
	}})
	round2.Timestamp = at.Add(time.Minute)
	raw2, err := json.Marshal(round2)
	require.NoError(t, err)
	emit(harnessruntime.Event{
		TimestampUnixNano: at.Add(time.Minute).UnixNano(), Kind: EventKindQCVerdictSummary, SessionRole: "qc", Round: 2, Text: string(raw2),
	})
	flush()

	require.Len(t, events.events, 2, "each QC round must emit exactly one verdict event")
	wantDecisions := []string{"pass", "revise"}
	wantIssues := []int{1, 1}
	for index, event := range events.events {
		assert.Equal(t, "harness."+QCVerdictSummaryKind, event.Type)
		var payload harnessEventPayload
		require.NoError(t, json.Unmarshal(event.Payload, &payload))
		assert.Equal(t, QCVerdictSummaryKind, payload.Kind)
		assert.Empty(t, payload.Text, "verdict must use the finite result subtree, not streaming text")
		require.NotEmpty(t, payload.Result)
		encoded := string(event.Payload)
		assert.NotContains(t, encoded, braceSecret)
		assert.NotContains(t, encoded, opaqueSecret)
		parsed, ok := ParseQCRoundVerdictSummary(string(payload.Result))
		require.True(t, ok, string(payload.Result))
		assert.Equal(t, wantDecisions[index], parsed.Decision)
		assert.Equal(t, index+1, parsed.Round)
		require.Len(t, parsed.Issues, wantIssues[index])
		assert.Contains(t, parsed.Summary, "[redacted]")
		for _, issue := range parsed.Issues {
			assert.Contains(t, issue.Message, "[redacted]")
			assert.NotContains(t, issue.Message, quoteSecret)
		}
	}

	var round1Raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(events.events[0].Payload, &round1Raw))
	_, hasText := round1Raw["text"]
	assert.False(t, hasText, "top-level text field must be omitted")
	assert.Contains(t, round1Raw, "result")
}

func TestQCVerdictRework_AuthorizedShortSecretsKeepDecisionAndResultKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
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
			}).Resolve(ctx, model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "task-qc"}, []model.SecretRef{{
				Name: "fixture", Scope: model.SecretScopeRedactOnly, Source: "SOFA_QC_FIXTURE",
			}})
			require.NoError(t, err)
			defer resolved.Clear()

			events := &outcomeEventCapture{}
			emit, flush := forwardHarnessEvents(ctx, events, resolved)
			summary := BuildQCRoundVerdictSummary(1, session.QCVerdict{
				Decision: "pass",
				Summary:  "clean " + tc.secret,
			}, []session.QCIssue{})
			summary.Timestamp = at
			raw, err := json.Marshal(summary)
			require.NoError(t, err)
			emit(harnessruntime.Event{
				TimestampUnixNano: at.UnixNano(), Kind: EventKindQCVerdictSummary, SessionRole: "qc", Round: 1, Text: string(raw),
			})
			flush()

			require.Len(t, events.events, 1, "each QC round must emit exactly one verdict event")
			var envelope map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(events.events[0].Payload, &envelope))
			_, hasResult := envelope["result"]
			assert.True(t, hasResult, "result schema key must be present: %s", string(events.events[0].Payload))
			_, hasText := envelope["text"]
			assert.False(t, hasText, "verdict must not use streaming text")
			var payload harnessEventPayload
			require.NoError(t, json.Unmarshal(events.events[0].Payload, &payload))
			parsed, ok := ParseQCRoundVerdictSummary(string(payload.Result))
			require.True(t, ok, string(payload.Result))
			assert.Equal(t, "pass", parsed.Decision)
			assert.Equal(t, 1, parsed.Round)
			assert.Contains(t, parsed.Summary, "[redacted]")
			assert.NotContains(t, parsed.Summary, tc.secret)
		})
	}
}
