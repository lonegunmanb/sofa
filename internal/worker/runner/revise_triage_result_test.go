package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/session"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/redact"
)

func reviseTriageResultEvents(t *testing.T, events []harnessruntime.Event) []harnessruntime.Event {
	t.Helper()
	out := make([]harnessruntime.Event, 0)
	for _, event := range events {
		if event.Kind != EventKindReviseTriageResult {
			continue
		}
		assert.Equal(t, reviseTriageAuditActor, event.SessionRole)
		assert.Equal(t, ReviseTriageResultKind, harnessEventKindName(event.Kind))
		out = append(out, event)
	}
	return out
}

func parseReviseTriageResultEvents(t *testing.T, events []harnessruntime.Event) []ReviseTriageResultSummary {
	t.Helper()
	raw := reviseTriageResultEvents(t, events)
	out := make([]ReviseTriageResultSummary, 0, len(raw))
	for _, event := range raw {
		parsed, ok := ParseReviseTriageResult(event.Text)
		require.True(t, ok, "result event text must be valid structured JSON: %s", event.Text)
		out = append(out, parsed)
	}
	return out
}

func newRoundOneTriageLedger(t *testing.T) (*session.QCLedger, map[string]string) {
	t.Helper()
	criteria := map[string]string{"quality": "Implementation quality"}
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	ledger.SetCurrentRound(1)
	_, err = ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "BUG",
		Message:          "missing nil guard",
		Severity:         session.QCSeverityBlocker,
		RealisticTrigger: "caller sends a nil payload",
		ReproSnippet:     "if payload == nil { return Handle(payload.Field) }",
		RepairHint:       "Return a validation error when payload is nil before dereferencing payload.Field.",
	}})
	require.NoError(t, err)
	return ledger, criteria
}

func TestReviseTriageResult_AllOutcomesEmitSummary(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name            string
		build           func(blockers []session.QCIssue) ReviseTriageAssessment
		wantDowngraded  int
		wantUpheld      int
		wantAllPedantic bool
		wantActions     []string
		wantReasons     []string
	}{
		{
			name: "zero downgrades all upheld",
			build: func(blockers []session.QCIssue) ReviseTriageAssessment {
				return ReviseTriageAssessment{Decisions: []ReviseTriageDecision{
					{IssueID: blockers[0].ID, Decision: ReviseTriageDecisionKeepBlocker, Rationale: "nil guard is required"},
					{IssueID: blockers[1].ID, Decision: ReviseTriageDecisionKeepBlocker, Rationale: "flag documentation is required"},
				}}
			},
			wantDowngraded:  0,
			wantUpheld:      2,
			wantAllPedantic: false,
			wantActions:     []string{"keep", "keep"},
			wantReasons:     []string{"nil guard is required", "flag documentation is required"},
		},
		{
			name: "partial downgrade",
			build: func(blockers []session.QCIssue) ReviseTriageAssessment {
				return ReviseTriageAssessment{Decisions: []ReviseTriageDecision{
					{IssueID: blockers[0].ID, Decision: ReviseTriageDecisionDowngradeToNit, Rationale: "not a functional defect"},
					{IssueID: blockers[1].ID, Decision: ReviseTriageDecisionKeepBlocker, Rationale: "must still be fixed"},
				}}
			},
			wantDowngraded:  1,
			wantUpheld:      1,
			wantAllPedantic: false,
			wantActions:     []string{"downgrade", "keep"},
			wantReasons:     []string{"not a functional defect", "must still be fixed"},
		},
		{
			name: "full downgrade",
			build: func(blockers []session.QCIssue) ReviseTriageAssessment {
				return ReviseTriageAssessment{Decisions: []ReviseTriageDecision{
					{IssueID: blockers[0].ID, Decision: ReviseTriageDecisionDowngradeToNit, Rationale: "style-only follow-up"},
					{IssueID: blockers[1].ID, Decision: ReviseTriageDecisionDowngradeToNit, Rationale: "documentation follow-up"},
				}}
			},
			wantDowngraded:  2,
			wantUpheld:      0,
			wantAllPedantic: true,
			wantActions:     []string{"downgrade", "downgrade"},
			wantReasons:     []string{"style-only follow-up", "documentation follow-up"},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger, criteria := newTriageLedger(t)
			blockers := ledger.OpenBlockerIssuesSnapshot()
			require.Len(t, blockers, 2)
			completer := funcReviseTriageCompleter(func(context.Context, ReviseTriageRequest) (ReviseTriageAssessment, error) {
				return tc.build(blockers), nil
			})
			r, _ := newTriageRunnerWithControlPlane(t, completer)
			var events []harnessruntime.Event
			st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)

			_, err := r.runReviseTriageGate(context.Background(), st, newQCReviseResult(ledger))
			require.NoError(t, err)

			raw := reviseTriageResultEvents(t, events)
			require.Len(t, raw, 1)
			assert.Equal(t, EventKindReviseTriageResult, raw[0].Kind)
			assert.Equal(t, reviseTriageAuditActor, raw[0].SessionRole)
			assert.Equal(t, 2, raw[0].Round)

			parsed := parseReviseTriageResultEvents(t, events)
			require.Len(t, parsed, 1)
			result := parsed[0]
			assert.Equal(t, 2, result.Round)
			assert.Equal(t, 2, result.EvaluatedCount)
			assert.Equal(t, tc.wantDowngraded, result.DowngradedCount)
			assert.Equal(t, tc.wantUpheld, result.UpheldCount)
			assert.Equal(t, tc.wantAllPedantic, result.AllPedantic)
			assert.GreaterOrEqual(t, result.DurationMs, int64(0))
			assert.False(t, result.Skipped)
			assert.Empty(t, result.SkipReason)
			require.Len(t, result.Decisions, 2)
			for index, decision := range result.Decisions {
				assert.Equal(t, blockers[index].ID, decision.IssueID)
				assert.Equal(t, tc.wantActions[index], decision.Action)
				assert.Equal(t, tc.wantReasons[index], decision.Reason)
			}

			payload := harnessEventPayloadFor(raw[0], nil)
			assert.Equal(t, ReviseTriageResultKind, payload.Kind)
			assert.Equal(t, reviseTriageAuditActor, payload.SessionRole)
			assert.Equal(t, 2, payload.Round)
			assert.Equal(t, raw[0].Text, payload.Text)
		})
	}
}

func TestReviseTriageResult_Round2BypassEmitsSkippedSummary(t *testing.T) {
	t.Parallel()
	ledger, criteria := newRoundOneTriageLedger(t)
	blockers := ledger.OpenBlockerIssuesSnapshot()
	calls := 0
	completer := funcReviseTriageCompleter(func(context.Context, ReviseTriageRequest) (ReviseTriageAssessment, error) {
		calls++
		return ReviseTriageAssessment{Decisions: []ReviseTriageDecision{{
			IssueID: blockers[0].ID, Decision: ReviseTriageDecisionKeepBlocker, Rationale: "still required",
		}}}, nil
	})
	r, _ := newTriageRunnerWithControlPlane(t, completer)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	st.qcRound = 1
	reviseResult := func(summary string) *session.QCResult {
		return &session.QCResult{
			SessionID:  "qc-session-1",
			Verdict:    session.QCVerdict{Decision: "revise", Summary: summary},
			OpenIssues: ledger.OpenIssuesSnapshot(),
		}
	}

	_, err := r.maybeRunReviseTriageGate(context.Background(), st, reviseResult("unchanged verdict rationale"), false)
	require.NoError(t, err)
	require.Equal(t, 1, calls)

	st.qcRound = 2
	ledger.SetCurrentRound(2)
	require.False(t, ledger.HasNewBlockerOrHintUpdateInRound(st.effectiveQCAuditRound()))
	_, err = r.maybeRunReviseTriageGate(context.Background(), st, reviseResult(" \tunchanged verdict rationale\n"), false)
	require.NoError(t, err)
	require.Equal(t, 1, calls, "unchanged Round 2 verdict must bypass triage")

	raw := reviseTriageResultEvents(t, events)
	require.Len(t, raw, 2)
	parsed := parseReviseTriageResultEvents(t, events)
	require.Len(t, parsed, 2)
	assert.False(t, parsed[0].Skipped)
	assert.Equal(t, 1, parsed[0].Round)

	skipped := parsed[1]
	assert.True(t, skipped.Skipped)
	assert.Contains(t, skipped.SkipReason, "no new blocker")
	assert.Equal(t, 2, skipped.Round)
	assert.Equal(t, 2, raw[1].Round)
	assert.Zero(t, skipped.EvaluatedCount)
	assert.Zero(t, skipped.DowngradedCount)
	assert.Zero(t, skipped.UpheldCount)
	assert.Empty(t, skipped.Decisions)
	assert.Empty(t, sessionWarningEvents(events))

	payload := harnessEventPayloadFor(raw[1], nil)
	assert.Equal(t, ReviseTriageResultKind, payload.Kind)
	assert.Equal(t, reviseTriageAuditActor, payload.SessionRole)
	assert.Equal(t, 2, payload.Round)
}

func TestReviseTriageResult_InvalidSecondBatchEmitsFallbackSummary(t *testing.T) {
	t.Parallel()
	criteria := map[string]string{"quality": "Implementation quality"}
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	ledger.SetCurrentRound(2)
	inputs := make([]session.QCIssueInput, 0, 16)
	for i := 0; i < 16; i++ {
		inputs = append(inputs, session.QCIssueInput{
			Criterion:        "quality",
			Code:             "BUG",
			Message:          fmt.Sprintf("%02d:%s", i, strings.Repeat("m", 158)),
			Severity:         session.QCSeverityBlocker,
			Path:             "internal/session/qc_ledger.go",
			Evidence:         strings.Repeat("e", 520),
			RealisticTrigger: strings.Repeat("t", 180),
			ReproSnippet:     fmt.Sprintf("repro-%02d:%s", i, strings.Repeat("x", 700)),
			RepairHint:       "Validate the batched issue input and add a regression test.",
		})
	}
	_, err = ledger.OpenIssues(inputs)
	require.NoError(t, err)
	blockers := ledger.OpenBlockerIssuesSnapshot()
	require.Len(t, blockers, 16)

	calls := 0
	completer := funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
		calls++
		if calls == 1 {
			decisions := make([]ReviseTriageDecision, 0, len(req.Input.Issues))
			for _, issue := range req.Input.Issues {
				decisions = append(decisions, ReviseTriageDecision{
					IssueID:  issue.ID,
					Decision: ReviseTriageDecisionKeepBlocker,
				})
			}
			return ReviseTriageAssessment{Decisions: decisions}, nil
		}
		return ReviseTriageAssessment{Decisions: []ReviseTriageDecision{{
			IssueID:   "QC-UNKNOWN",
			Decision:  ReviseTriageDecisionDowngradeToNit,
			Rationale: "invalid batch",
		}}}, nil
	})
	r, _ := newTriageRunnerWithControlPlane(t, completer)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)

	_, err = r.runReviseTriageGate(context.Background(), st, newQCReviseResult(ledger))
	require.NoError(t, err)
	require.Equal(t, 2, calls, "invalid second batch must stop triage after two batch attempts")

	raw := reviseTriageResultEvents(t, events)
	require.Len(t, raw, 1)
	assert.Equal(t, 2, raw[0].Round)
	parsed := parseReviseTriageResultEvents(t, events)
	require.Len(t, parsed, 1)
	result := parsed[0]
	assert.Equal(t, 2, result.Round)
	assert.Equal(t, len(blockers), result.EvaluatedCount)
	assert.Zero(t, result.DowngradedCount)
	assert.Equal(t, len(blockers), result.UpheldCount)
	assert.False(t, result.AllPedantic)
	assert.False(t, result.Skipped)
	require.Len(t, result.Decisions, len(blockers))
	for i, decision := range result.Decisions {
		assert.Equal(t, blockers[i].ID, decision.IssueID)
		assert.Equal(t, reviseTriageActionKeep, decision.Action)
		assert.Contains(t, decision.Reason, "invalid assessment")
	}
	warnings := sessionWarningEvents(events)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Text, "invalid assessment")
}

func TestReviseTriageResult_RedactsReasonsThroughContextRedactor(t *testing.T) {
	t.Parallel()
	const secret = "SUPERSECRET-207-abc123"
	ledger, criteria := newTriageLedger(t)
	blockers := ledger.OpenBlockerIssuesSnapshot()
	completer := funcReviseTriageCompleter(func(context.Context, ReviseTriageRequest) (ReviseTriageAssessment, error) {
		return ReviseTriageAssessment{Decisions: []ReviseTriageDecision{
			{IssueID: blockers[0].ID, Decision: ReviseTriageDecisionDowngradeToNit, Rationale: "downgrade leaks " + secret},
			{IssueID: blockers[1].ID, Decision: ReviseTriageDecisionKeepBlocker, Rationale: "keep leaks " + secret},
		}}, nil
	})
	r, _ := newTriageRunnerWithControlPlane(t, completer)
	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	ctx := WithSecretRedactor(context.Background(), redact.NewStrict([]string{secret}))

	_, err := r.runReviseTriageGate(ctx, st, newQCReviseResult(ledger))
	require.NoError(t, err)

	raw := reviseTriageResultEvents(t, events)
	require.Len(t, raw, 1)
	assert.NotContains(t, raw[0].Text, secret)
	assert.NotContains(t, raw[0].Text, "SUPERSECRET")

	parsed := parseReviseTriageResultEvents(t, events)
	require.Len(t, parsed, 1)
	require.Len(t, parsed[0].Decisions, 2)
	for _, decision := range parsed[0].Decisions {
		assert.NotContains(t, decision.Reason, secret)
		assert.NotContains(t, decision.Reason, "SUPERSECRET")
		assert.NotEmpty(t, decision.Reason)
	}

	payload := harnessEventPayloadFor(raw[0], nil)
	assert.NotContains(t, payload.Text, secret)
	encodedPayload, err := json.Marshal(payload)
	require.NoError(t, err)
	assert.NotContains(t, string(encodedPayload), secret)
}
