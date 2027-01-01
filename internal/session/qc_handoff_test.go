package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func qcHandoffResult(out runtime.ToolOutput) (bool, string, error) {
	if out.ResultType != runtime.HostToolResultSuccess {
		return false, out.TextResultForLLM, handoffTestFailure("unexpected host tool result type %d: %s", out.ResultType, out.TextResultForLLM)
	}
	var payload struct {
		Accepted bool     `json:"accepted"`
		Issues   []string `json:"issues"`
		Message  string   `json:"message"`
	}
	if err := json.NewDecoder(strings.NewReader(out.TextResultForLLM)).Decode(&payload); err != nil {
		return false, out.TextResultForLLM, fmt.Errorf("parse handoff output: %w (raw: %s)", err, out.TextResultForLLM)
	}
	detail := strings.TrimSpace(strings.Join(append(payload.Issues, payload.Message), "\n"))
	return payload.Accepted, detail, nil
}

func qcHandoffTestArgs() map[string]any {
	return map[string]any{
		"audited_files":       []string{"internal/foo/bar.go"},
		"verified_findings":   []string{"QC-001 blocker: missing nil guard in Handler.Handle"},
		"open_issue_ids":      []string{"QC-001"},
		"overlay_test_design": "Add an overlay test TestOverlayNilGuard that invokes Handler.Handle(nil) on the frozen commit",
		"overlay_test_status": "designed; not run yet",
		"remaining_checks":    []string{"run TestOverlayNilGuard and finish auditing internal/foo/handler.go"},
	}
}

func qcHandoffTestLedger(open []QCIssue, all []QCIssue) *qcListIssuesFakeLedger {
	return &qcListIssuesFakeLedger{
		criteria: map[string]string{"correctness": "QC blocker criteria"},
		open:     open,
		all:      all,
	}
}

func qcHandoffTestCaps() runtime.Capabilities {
	return withV2TestCapabilities(runtime.Capabilities{
		HarnessName:             "qc-handoff-test",
		DenyFeedbackMode:        runtime.DenyFeedbackInline,
		SupportsPostToolContext: true,
	})
}

func qcSubmitVerdictTurn(
	decision string,
) handoffTestTurn {
	return func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		_ func(runtime.Event),
	) (runtime.TurnSummary, error) {
		out, err := handoffInvokeHost(tctx, cfg, "qc-verdict", ToolSofaQCSubmitVerdict, map[string]any{
			"decision": decision,
			"summary":  "QC audit completed after handoff",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("qc verdict failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "qc-verdict-turn", FinalContent: "done"}, nil
	}
}

func TestQCHandoff_ContextPressureRotatesFreshSessionInSameRound(t *testing.T) {
	ctx := context.Background()
	openIssue := QCIssue{
		ID:               "QC-001",
		Criterion:        "correctness",
		Code:             "BLOCKER",
		Message:          "nil guard missing in Handler.Handle",
		Path:             "internal/foo/bar.go:42",
		Severity:         "blocker",
		RealisticTrigger: "nil payload reaches Handler.Handle from production caller",
		OpenedRound:      3,
	}
	resolvedIssue := QCIssue{
		ID:                 "QC-002",
		Criterion:          "correctness",
		Code:               "NIT",
		Message:            "already resolved style finding",
		Path:               "internal/foo/baz.go:7",
		Severity:           "nit",
		Resolved:           true,
		ResolvedRound:      2,
		ResolutionEvidence: "fixed in commit abc123",
		NegotiationHistory: []QCNegotiationEntry{{Round: 2, Actor: "worker", Action: "dispute", Rationale: "prior-triage-ruling-xyz"}},
	}
	ledger := qcHandoffTestLedger([]QCIssue{openIssue}, []QCIssue{openIssue, resolvedIssue})

	var openedMu sync.Mutex
	var openedIDs []string
	var eventsMu sync.Mutex
	var events []runtime.Event
	onOpened := func(id string, _ runtime.Capabilities) {
		openedMu.Lock()
		openedIDs = append(openedIDs, id)
		openedMu.Unlock()
	}
	onEvent := func(ev runtime.Event) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	}

	sess1 := newHandoffTestSession("qc-1", func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		emit func(runtime.Event),
	) (runtime.TurnSummary, error) {
		emit(handoffPressureEvent(164000, 200000, 0.82))
		pre, err := handoffInvokePreTool(tctx, cfg, "qc-drain-read", "read_file", runtime.ToolCategoryRead, "")
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if !pre.Allow {
			return runtime.TurnSummary{}, handoffTestFailure("QC read-only tool must be allowed during handoff grace: %q", pre.DenyReason)
		}
		if _, err := handoffInvokePostTool(tctx, cfg, "qc-drain-read", "read_file", true, ""); err != nil {
			return runtime.TurnSummary{}, err
		}
		out, err := handoffInvokeHost(tctx, cfg, "qc-handoff-1", ToolSofaQCHandoff, qcHandoffTestArgs())
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		accepted, detail, err := qcHandoffResult(out)
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if !accepted {
			return runtime.TurnSummary{}, handoffTestFailure("QC handoff failed: %s", detail)
		}
		return s.waitAborted(tctx)
	})

	sess2 := newHandoffTestSession("qc-2", func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		emit func(runtime.Event),
	) (runtime.TurnSummary, error) {
		emit(runtime.Event{Kind: runtime.EventAssistantReasoningDelta, Text: "resuming QC after handoff"})
		pre, err := handoffInvokePreTool(tctx, cfg, "qc-post-rotate-write", "write_file", runtime.ToolCategoryWrite, "")
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if pre.Allow {
			return runtime.TurnSummary{}, handoffTestFailure("QC rotated session must remain read-only and deny workspace writes")
		}
		out, err := handoffInvokeHost(tctx, cfg, "qc-verdict", ToolSofaQCSubmitVerdict, map[string]any{
			"decision": "revise",
			"summary":  "QC audit completed after handoff",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("qc verdict failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "qc-turn-2", FinalContent: "done"}, nil
	})

	opener := &handoffTestOpener{caps: qcHandoffTestCaps(), sessions: []*handoffTestSession{sess1, sess2}}
	res, err := RunQCPhase(ctx, QCSessionConfig{
		Opener:              opener,
		BaseSession:         runtime.SessionConfig{SessionID: "saturated-qc-session"},
		Prompt:              "Original QC goal: audit frozen commit for issue #138",
		Ledger:              ledger,
		SessionRole:         "qc",
		Round:               3,
		OnEvent:             onEvent,
		OnSessionOpened:     onOpened,
		SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeQCCompleted, res.Outcome.Status)
	assert.Equal(t, "revise", res.Verdict.Decision)
	assert.Equal(t, "qc-2", res.SessionID)

	assert.Equal(t, 1, sess1.aborts(), "saturated QC session must be aborted on handoff")
	assert.Equal(t, 1, sess1.closes(), "saturated QC session must be closed before opening a fresh one")
	require.Equal(t, 2, opener.openCount())
	configs := opener.openConfigs()
	assert.Equal(t, "saturated-qc-session", configs[0].SessionID)
	assert.Empty(t, configs[1].SessionID, "fresh QC session must not resume the saturated session")
	assert.Empty(t, configs[1].ResumeSessionID, "fresh QC session must start at 0% load")

	openedMu.Lock()
	ids := append([]string(nil), openedIDs...)
	openedMu.Unlock()
	assert.Equal(t, []string{"qc-1", "qc-2"}, ids)

	handoffPrompt := sess2.promptAt(0)
	assert.Contains(t, handoffPrompt, "[QC CONTEXT HANDOFF]")
	assert.Contains(t, handoffPrompt, "SAME QC round")
	assert.Contains(t, handoffPrompt, "Original QC goal: audit frozen commit for issue #138")
	for _, expected := range []string{
		"internal/foo/bar.go",
		"missing nil guard in Handler.Handle",
		"TestOverlayNilGuard",
		"designed; not run yet",
		"finish auditing internal/foo/handler.go",
		"QC-001",
		"QC-002",
		"prior-triage-ruling-xyz",
		"sofa_qc_submit_verdict",
	} {
		assert.Contains(t, handoffPrompt, expected)
	}

	// The handoff itself must not mutate the ledger; only the final verdict submission does.
	assert.Equal(t, []string{"SubmitVerdict"}, ledger.mutationNames())
	assert.Equal(t, []QCIssue{openIssue}, ledger.OpenIssuesSnapshot(), "open QC issue ledger must survive rotation")
	allIssues := ledger.AllIssues()
	require.Len(t, allIssues, 2)
	assert.Equal(t, "prior-triage-ruling-xyz", allIssues[1].NegotiationHistory[0].Rationale,
		"prior triage rulings must survive rotation")

	eventsMu.Lock()
	var resumed []runtime.Event
	for _, ev := range events {
		if ev.Text == "resuming QC after handoff" {
			resumed = append(resumed, ev)
		}
	}
	eventsMu.Unlock()
	require.Len(t, resumed, 1)
	assert.Equal(t, 3, resumed[0].Round, "fresh QC session must stay in the same QC round")
	assert.Equal(t, "qc", resumed[0].SessionRole)
}

func TestQCHandoff_GraceAllowsReadOnlyThenRequiresHandoff(t *testing.T) {
	ctx := context.Background()
	ledger := qcHandoffTestLedger(nil, nil)
	sess1 := newHandoffTestSession("qc-grace-1", func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		emit func(runtime.Event),
	) (runtime.TurnSummary, error) {
		emit(handoffPressureEvent(164000, 200000, 0.82))
		for i := 0; i < DefaultHandoffGraceToolCalls; i++ {
			callID := "qc-grace-read-" + string(rune('a'+i))
			preview := "rg symbol" + string(rune('a'+i)) + " internal/foo"
			pre, err := handoffInvokePreTool(tctx, cfg, callID, "shell", runtime.ToolCategoryExec, preview)
			if err != nil {
				return runtime.TurnSummary{}, err
			}
			if !pre.Allow {
				return runtime.TurnSummary{}, handoffTestFailure("grace call %d must be allowed: %q", i, pre.DenyReason)
			}
			if _, err := handoffInvokePostTool(tctx, cfg, callID, "shell", true, preview); err != nil {
				return runtime.TurnSummary{}, err
			}
		}
		denied, err := handoffInvokePreTool(tctx, cfg, "qc-grace-exhausted", "shell", runtime.ToolCategoryExec, "rg symbolz internal/foo")
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if denied.Allow {
			return runtime.TurnSummary{}, handoffTestFailure("call after grace must be denied until sofa_qc_handoff is recorded")
		}
		if !strings.Contains(denied.DenyReason, ToolSofaQCHandoff) {
			return runtime.TurnSummary{}, handoffTestFailure("deny reason must instruct %s: %q", ToolSofaQCHandoff, denied.DenyReason)
		}
		out, err := handoffInvokeHost(tctx, cfg, "qc-grace-handoff", ToolSofaQCHandoff, qcHandoffTestArgs())
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		accepted, detail, err := qcHandoffResult(out)
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if !accepted {
			return runtime.TurnSummary{}, handoffTestFailure("handoff must remain callable after grace: %s", detail)
		}
		readyDenied, err := handoffInvokePreTool(tctx, cfg, "qc-after-handoff", "read_file", runtime.ToolCategoryRead, "")
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if readyDenied.Allow || !strings.Contains(readyDenied.DenyReason, "handoff recorded") {
			return runtime.TurnSummary{}, handoffTestFailure("tools must be denied after handoff is recorded, allow=%v reason=%q", readyDenied.Allow, readyDenied.DenyReason)
		}
		return s.waitAborted(tctx)
	})
	sess2 := newHandoffTestSession("qc-grace-2", qcSubmitVerdictTurn("pass"))
	opener := &handoffTestOpener{caps: qcHandoffTestCaps(), sessions: []*handoffTestSession{sess1, sess2}}
	res, err := RunQCPhase(ctx, QCSessionConfig{
		Opener:              opener,
		Prompt:              "QC grace test",
		Ledger:              ledger,
		SessionRole:         "qc",
		Round:               1,
		SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeQCCompleted, res.Outcome.Status)
	assert.Equal(t, 1, sess1.aborts())
	require.Equal(t, 2, opener.openCount())
}

func TestQCHandoff_RotationCapPreventsInfiniteQCLoop(t *testing.T) {
	ctx := context.Background()
	makeRotationTurn := func() handoffTestTurn {
		return func(
			tctx context.Context,
			s *handoffTestSession,
			cfg runtime.SessionConfig,
			_ string,
			emit func(runtime.Event),
		) (runtime.TurnSummary, error) {
			emit(handoffPressureEvent(164000, 200000, 0.82))
			out, err := handoffInvokeHost(tctx, cfg, s.id+"-handoff", ToolSofaQCHandoff, qcHandoffTestArgs())
			if err != nil {
				return runtime.TurnSummary{}, err
			}
			accepted, detail, err := qcHandoffResult(out)
			if err != nil {
				return runtime.TurnSummary{}, err
			}
			if !accepted {
				return runtime.TurnSummary{}, handoffTestFailure("handoff failed: %s", detail)
			}
			return s.waitAborted(tctx)
		}
	}
	require.Equal(t, 2, DefaultMaxQCHandoffRotations)
	sessions := make([]*handoffTestSession, 0, DefaultMaxQCHandoffRotations+1)
	for i := 0; i < DefaultMaxQCHandoffRotations; i++ {
		sessions = append(sessions, newHandoffTestSession("qc-cap-rot-"+string(rune('1'+i)), makeRotationTurn()))
	}
	final := newHandoffTestSession("qc-cap-final", func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		emit func(runtime.Event),
	) (runtime.TurnSummary, error) {
		emit(handoffPressureEvent(164000, 200000, 0.82))
		pre, err := handoffInvokePreTool(tctx, cfg, "qc-cap-read", "read_file", runtime.ToolCategoryRead, "")
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if !pre.Allow {
			return runtime.TurnSummary{}, handoffTestFailure("rotation cap must stop entering draining, read denied: %q", pre.DenyReason)
		}
		if _, err := handoffInvokePostTool(tctx, cfg, "qc-cap-read", "read_file", true, ""); err != nil {
			return runtime.TurnSummary{}, err
		}
		rejected, err := handoffInvokeHost(tctx, cfg, "qc-cap-handoff", ToolSofaQCHandoff, qcHandoffTestArgs())
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		accepted, detail, err := qcHandoffResult(rejected)
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if accepted {
			return runtime.TurnSummary{}, handoffTestFailure("handoff must be rejected once QC rotation cap is exhausted")
		}
		if !strings.Contains(detail, "watermark") {
			return runtime.TurnSummary{}, handoffTestFailure("rejection must explain the handoff watermark, got: %s", detail)
		}
		return qcSubmitVerdictTurn("pass")(tctx, nil, cfg, "", emit)
	})
	sessions = append(sessions, final)
	opener := &handoffTestOpener{caps: qcHandoffTestCaps(), sessions: sessions}
	res, err := RunQCPhase(ctx, QCSessionConfig{
		Opener:              opener,
		Prompt:              "QC rotation cap test",
		Ledger:              qcHandoffTestLedger(nil, nil),
		SessionRole:         "qc",
		Round:               2,
		SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeQCCompleted, res.Outcome.Status)
	assert.Equal(t, DefaultMaxQCHandoffRotations+1, opener.openCount(), "QC may rotate at most the configured cap per round")
	for _, rotated := range sessions[:DefaultMaxQCHandoffRotations] {
		assert.Equal(t, 1, rotated.aborts())
		assert.Equal(t, 1, rotated.closes())
	}
	assert.Equal(t, 0, final.aborts(), "final QC session must not be aborted once the cap is exhausted")
}

func TestQCHandoff_ScrubsSecretsAndRejectsInvalidOrPrematureHandoffs(t *testing.T) {
	ctx := context.Background()
	const secret = "ghp_qcHandoffSecretToken1234567890"
	redactor := redact.NewStrict([]string{secret})
	ledger := qcHandoffTestLedger(nil, nil)
	sess1 := newHandoffTestSession("qc-redact-1", func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		emit func(runtime.Event),
	) (runtime.TurnSummary, error) {
		premature, err := handoffInvokeHost(tctx, cfg, "qc-premature-handoff", ToolSofaQCHandoff, qcHandoffTestArgs())
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		accepted, detail, err := qcHandoffResult(premature)
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if accepted {
			return runtime.TurnSummary{}, handoffTestFailure("sofa_qc_handoff must be rejected before context pressure enters draining")
		}
		if !strings.Contains(detail, "watermark") {
			return runtime.TurnSummary{}, handoffTestFailure("premature rejection must explain the watermark: %s", detail)
		}
		emit(handoffPressureEvent(164000, 200000, 0.82))
		invalidArgs := qcHandoffTestArgs()
		invalidArgs["remaining_checks"] = []string{}
		invalid, err := handoffInvokeHost(tctx, cfg, "qc-invalid-handoff", ToolSofaQCHandoff, invalidArgs)
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		accepted, detail, err = qcHandoffResult(invalid)
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if accepted {
			return runtime.TurnSummary{}, handoffTestFailure("sofa_qc_handoff must reject a summary without remaining_checks")
		}
		if !strings.Contains(detail, "remaining_checks") {
			return runtime.TurnSummary{}, handoffTestFailure("invalid summary rejection must explain remaining_checks: %s", detail)
		}
		args := qcHandoffTestArgs()
		args["audited_files"] = []string{"internal/foo/secret.go containing " + secret}
		args["verified_findings"] = []string{"verified with token " + secret}
		out, err := handoffInvokeHost(tctx, cfg, "qc-redact-handoff", ToolSofaQCHandoff, args)
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		accepted, detail, err = qcHandoffResult(out)
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if !accepted {
			return runtime.TurnSummary{}, handoffTestFailure("redacted handoff failed: %s", detail)
		}
		return s.waitAborted(tctx)
	})
	sess2 := newHandoffTestSession("qc-redact-2", qcSubmitVerdictTurn("pass"))
	opener := &handoffTestOpener{caps: qcHandoffTestCaps(), sessions: []*handoffTestSession{sess1, sess2}}
	res, err := RunQCPhase(ctx, QCSessionConfig{
		Opener:              opener,
		Prompt:              "QC redaction test with " + secret,
		Ledger:              ledger,
		Scrub:               redactor.Scrub,
		SessionRole:         "qc",
		Round:               1,
		SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeQCCompleted, res.Outcome.Status)
	require.Equal(t, 2, opener.openCount())
	handoffPrompt := sess2.promptAt(0)
	assert.NotContains(t, handoffPrompt, secret, "handoff summary and prompt must be redacted")
	assert.Contains(t, handoffPrompt, "[redacted]")
	assert.Contains(t, handoffPrompt, "secret.go")
	assert.Equal(t, []string{"SubmitVerdict"}, ledger.mutationNames(),
		"rejected handoffs and accepted handoff must not mutate the QC ledger")
}

func qcHandoffAfterPressureTurn(args map[string]any) handoffTestTurn {
	return func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		emit func(runtime.Event),
	) (runtime.TurnSummary, error) {
		emit(handoffPressureEvent(164000, 200000, 0.82))
		out, err := handoffInvokeHost(tctx, cfg, s.id+"-handoff", ToolSofaQCHandoff, args)
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		accepted, detail, err := qcHandoffResult(out)
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if !accepted {
			return runtime.TurnSummary{}, handoffTestFailure("QC handoff failed: %s", detail)
		}
		return s.waitAborted(tctx)
	}
}

func qcReadTurn(
	ctx context.Context,
	cfg runtime.SessionConfig,
	callID, toolName, preview string,
) (runtime.PostToolUseOutput, error) {
	pre, err := handoffInvokePreTool(ctx, cfg, callID, toolName, runtime.ToolCategoryExec, preview)
	if err != nil {
		return runtime.PostToolUseOutput{}, err
	}
	if !pre.Allow {
		return runtime.PostToolUseOutput{}, handoffTestFailure("read call %s must be allowed: %q", callID, pre.DenyReason)
	}
	return handoffInvokePostTool(ctx, cfg, callID, toolName, true, preview)
}

func TestQCHandoff_CodexSuppressionStillGetsVisibleGuidanceBeforeRotation(t *testing.T) {
	t.Run("five_sequential_shell_reads", func(t *testing.T) {
		caps := qcHandoffTestCaps()
		caps.SupportsPostToolContext = false
		sess1 := newHandoffTestSession("qc-codex-1", func(
			tctx context.Context,
			s *handoffTestSession,
			cfg runtime.SessionConfig,
			_ string,
			emit func(runtime.Event),
		) (runtime.TurnSummary, error) {
			if s.turns() == 1 {
				emit(handoffPressureEvent(164000, 200000, 0.82))
				for i := 0; i < DefaultHandoffGraceToolCalls; i++ {
					callID := "codex-read-" + string(rune('a'+i))
					preview := "rg codex" + string(rune('a'+i)) + " internal/foo"
					if _, err := qcReadTurn(tctx, cfg, callID, "shell", preview); err != nil {
						return runtime.TurnSummary{}, err
					}
				}
				return runtime.TurnSummary{TurnID: "codex-turn-1", FinalContent: "finished five shell reads"}, nil
			}
			guidance := s.promptAt(1)
			if !strings.Contains(guidance, ToolSofaQCHandoff) || !strings.Contains(guidance, "[QC HANDOFF 80%]") {
				return runtime.TurnSummary{}, handoffTestFailure("next QC prompt must carry model-visible handoff guidance, got: %s", guidance)
			}
			out, err := handoffInvokeHost(tctx, cfg, "codex-handoff", ToolSofaQCHandoff, qcHandoffTestArgs())
			if err != nil {
				return runtime.TurnSummary{}, err
			}
			accepted, detail, err := qcHandoffResult(out)
			if err != nil {
				return runtime.TurnSummary{}, err
			}
			if !accepted {
				return runtime.TurnSummary{}, handoffTestFailure("handoff failed: %s", detail)
			}
			return s.waitAborted(tctx)
		})
		sess2 := newHandoffTestSession("qc-codex-2", qcSubmitVerdictTurn("pass"))
		opener := &handoffTestOpener{caps: caps, sessions: []*handoffTestSession{sess1, sess2}}
		res, err := RunQCPhase(context.Background(), QCSessionConfig{
			Opener:              opener,
			Prompt:              "QC Codex five shell reads test",
			Ledger:              qcHandoffTestLedger(nil, nil),
			SessionRole:         "qc",
			Round:               1,
			SessionCloseTimeout: time.Second,
		})
		require.NoError(t, err)
		assert.Equal(t, OutcomeQCCompleted, res.Outcome.Status)
		require.Equal(t, 2, sess1.turns(), "the model must get a next turn to see handoff guidance before rotation")
		assert.Contains(t, sess1.promptAt(1), "[QC HANDOFF 80%]")
		assert.Contains(t, sess1.promptAt(1), ToolSofaQCHandoff)
		assert.Equal(t, 1, sess1.aborts())
		assert.Equal(t, 1, sess1.closes())
		assert.Equal(t, 2, opener.openCount())
	})

	t.Run("watermark_at_turn_end", func(t *testing.T) {
		caps := qcHandoffTestCaps()
		caps.SupportsPostToolContext = false
		sess1 := newHandoffTestSession("qc-turnend-1", func(
			tctx context.Context,
			s *handoffTestSession,
			cfg runtime.SessionConfig,
			_ string,
			emit func(runtime.Event),
		) (runtime.TurnSummary, error) {
			if s.turns() == 1 {
				emit(handoffPressureEvent(164000, 200000, 0.82))
				return runtime.TurnSummary{TurnID: "turnend-turn-1", FinalContent: "turn ended at watermark"}, nil
			}
			guidance := s.promptAt(1)
			if !strings.Contains(guidance, ToolSofaQCHandoff) || !strings.Contains(guidance, "[QC HANDOFF 80%]") {
				return runtime.TurnSummary{}, handoffTestFailure("turn-boundary pressure must surface handoff guidance in the next QC prompt, got: %s", guidance)
			}
			out, err := handoffInvokeHost(tctx, cfg, "turnend-handoff", ToolSofaQCHandoff, qcHandoffTestArgs())
			if err != nil {
				return runtime.TurnSummary{}, err
			}
			accepted, detail, err := qcHandoffResult(out)
			if err != nil {
				return runtime.TurnSummary{}, err
			}
			if !accepted {
				return runtime.TurnSummary{}, handoffTestFailure("handoff failed: %s", detail)
			}
			return s.waitAborted(tctx)
		})
		sess2 := newHandoffTestSession("qc-turnend-2", qcSubmitVerdictTurn("pass"))
		opener := &handoffTestOpener{caps: caps, sessions: []*handoffTestSession{sess1, sess2}}
		res, err := RunQCPhase(context.Background(), QCSessionConfig{
			Opener:              opener,
			Prompt:              "QC turn-end watermark test",
			Ledger:              qcHandoffTestLedger(nil, nil),
			SessionRole:         "qc",
			Round:               1,
			SessionCloseTimeout: time.Second,
		})
		require.NoError(t, err)
		assert.Equal(t, OutcomeQCCompleted, res.Outcome.Status)
		require.Equal(t, 2, sess1.turns())
		assert.Contains(t, sess1.promptAt(1), "[QC HANDOFF 80%]")
		assert.Equal(t, 1, sess1.aborts())
		assert.Equal(t, 2, opener.openCount())
	})
}

func TestQCHandoff_MountedLedgerToolsStayExemptAtGraceBoundary(t *testing.T) {
	openIssue := QCIssue{
		ID:        "QC-001",
		Criterion: "correctness",
		Code:      "BLOCKER",
		Message:   "nil guard missing in Handler.Handle",
		Path:      "internal/foo/bar.go:42",
		Severity:  "blocker",
	}
	ledger := qcHandoffTestLedger([]QCIssue{openIssue}, []QCIssue{openIssue})
	sess1 := newHandoffTestSession("qc-ledger-1", func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		emit func(runtime.Event),
	) (runtime.TurnSummary, error) {
		emit(handoffPressureEvent(164000, 200000, 0.82))
		for i := 0; i < DefaultHandoffGraceToolCalls-1; i++ {
			callID := "ledger-read-" + string(rune('a'+i))
			preview := "rg ledger" + string(rune('a'+i)) + " internal/foo"
			if _, err := qcReadTurn(tctx, cfg, callID, "shell", preview); err != nil {
				return runtime.TurnSummary{}, err
			}
		}
		firstList, err := handoffInvokeHost(tctx, cfg, "list-1", ToolSofaQCListIssues, map[string]any{})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if firstList.ResultType != runtime.HostToolResultSuccess || !strings.Contains(firstList.TextResultForLLM, "QC-001") {
			return runtime.TurnSummary{}, handoffTestFailure("sofa_qc_list_issues must work during grace: type=%d text=%s", firstList.ResultType, firstList.TextResultForLLM)
		}
		if _, err := qcReadTurn(tctx, cfg, "ledger-read-final", "shell", "rg ledgerFinal internal/foo"); err != nil {
			return runtime.TurnSummary{}, handoffTestFailure("ledger call must not consume the last grace slot: %v", err)
		}
		secondList, err := handoffInvokeHost(tctx, cfg, "list-2", ToolSofaQCListIssues, map[string]any{})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if secondList.ResultType != runtime.HostToolResultSuccess || !strings.Contains(secondList.TextResultForLLM, "QC-001") {
			return runtime.TurnSummary{}, handoffTestFailure("sofa_qc_list_issues must stay available at zero grace: type=%d text=%s", secondList.ResultType, secondList.TextResultForLLM)
		}
		denied, err := handoffInvokePreTool(tctx, cfg, "ledger-read-denied", "shell", runtime.ToolCategoryExec, "rg ledgerDenied internal/foo")
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if denied.Allow || !strings.Contains(denied.DenyReason, ToolSofaQCHandoff) {
			return runtime.TurnSummary{}, handoffTestFailure("ordinary read must still be denied at grace boundary, allow=%v reason=%q", denied.Allow, denied.DenyReason)
		}
		out, err := handoffInvokeHost(tctx, cfg, "ledger-handoff", ToolSofaQCHandoff, qcHandoffTestArgs())
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		accepted, detail, err := qcHandoffResult(out)
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if !accepted {
			return runtime.TurnSummary{}, handoffTestFailure("handoff must remain callable: %s", detail)
		}
		return s.waitAborted(tctx)
	})
	sess2 := newHandoffTestSession("qc-ledger-2", qcSubmitVerdictTurn("pass"))
	opener := &handoffTestOpener{caps: qcHandoffTestCaps(), sessions: []*handoffTestSession{sess1, sess2}}
	res, err := RunQCPhase(context.Background(), QCSessionConfig{
		Opener:              opener,
		Prompt:              "QC ledger grace boundary test",
		Ledger:              ledger,
		SessionRole:         "qc",
		Round:               1,
		SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeQCCompleted, res.Outcome.Status)
	assert.Equal(t, 2, opener.openCount())
	assert.Equal(t, []string{"SubmitVerdict"}, ledger.mutationNames(),
		"sofa_qc_list_issues must be a read-only protocol call")
}

func TestQCHandoff_ContinuationGuidanceHonorsOverlayStatus(t *testing.T) {
	cases := []struct {
		name     string
		status   string
		want     []string
		unwanted []string
	}{
		{
			name:     "completed",
			status:   "completed in session ov-123",
			want:     []string{"Reuse the recorded overlay test result", "do NOT run or restart the overlay test"},
			unwanted: []string{"Run or finish the single already-designed overlay test"},
		},
		{
			name:     "completed_process_no_longer_running",
			status:   "Completed in exec session 712, exit code 0; process is no longer running.",
			want:     []string{"Reuse the recorded overlay test result"},
			unwanted: []string{"Run or finish the single already-designed overlay test", "already in flight"},
		},
		{
			name:     "completed_started_once_and_finished",
			status:   "Started once in exec session 712 and finished with exit code 1; two cases reproduced.",
			want:     []string{"Reuse the recorded overlay test result"},
			unwanted: []string{"Run or finish the single already-designed overlay test", "already in flight"},
		},
		{
			name:     "completed_passed_exit_status",
			status:   "passed; exit status 0, session 712",
			want:     []string{"Reuse the recorded overlay test result"},
			unwanted: []string{"Run or finish the single already-designed overlay test"},
		},
		{
			name:     "running",
			status:   "running under session ov-456",
			want:     []string{"already in flight", "recover the existing process result"},
			unwanted: []string{"Run or finish the single already-designed overlay test"},
		},
		{
			name:     "not_run",
			status:   "designed; not run yet",
			want:     []string{"Run or finish the single already-designed overlay test once"},
			unwanted: []string{"Reuse the recorded overlay test result"},
		},
		{
			name:     "not_started_design_recorded",
			status:   "not started; design recorded",
			want:     []string{"Run or finish the single already-designed overlay test once"},
			unwanted: []string{"Reuse the recorded overlay test result"},
		},
		{
			name:     "not_yet_started_finished_writing_test",
			status:   "Not yet started; finished writing the overlay test.",
			want:     []string{"Run or finish the single already-designed overlay test once"},
			unwanted: []string{"Reuse the recorded overlay test result"},
		},
		{
			name:     "unknown_status_is_conditional",
			status:   "outcome noted elsewhere",
			want:     []string{"Use the submitted overlay test status above to decide what to do"},
			unwanted: []string{"Run or finish the single already-designed overlay test"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := qcHandoffTestArgs()
			args["overlay_test_status"] = tc.status
			sess1 := newHandoffTestSession("qc-overlay-1", qcHandoffAfterPressureTurn(args))
			sess2 := newHandoffTestSession("qc-overlay-2", qcSubmitVerdictTurn("pass"))
			opener := &handoffTestOpener{caps: qcHandoffTestCaps(), sessions: []*handoffTestSession{sess1, sess2}}
			res, err := RunQCPhase(context.Background(), QCSessionConfig{
				Opener:              opener,
				Prompt:              "QC overlay guidance test",
				Ledger:              qcHandoffTestLedger(nil, nil),
				SessionRole:         "qc",
				Round:               1,
				SessionCloseTimeout: time.Second,
			})
			require.NoError(t, err)
			assert.Equal(t, OutcomeQCCompleted, res.Outcome.Status)
			require.Equal(t, 2, opener.openCount())
			prompt := sess2.promptAt(0)
			assert.Contains(t, prompt, tc.status)
			for _, want := range tc.want {
				assert.Contains(t, prompt, want)
			}
			for _, unwanted := range tc.unwanted {
				assert.NotContains(t, prompt, unwanted)
			}
		})
	}
}

func TestQCHandoff_SeedReplayedAfterTransportBreakBeforeDelivery(t *testing.T) {
	sess1 := newHandoffTestSession("qc-seed-1", qcHandoffAfterPressureTurn(qcHandoffTestArgs()))
	sess2 := newHandoffTestSession("qc-seed-2", func(
		context.Context,
		*handoffTestSession,
		runtime.SessionConfig,
		string,
		func(runtime.Event),
	) (runtime.TurnSummary, error) {
		return runtime.TurnSummary{}, status.Error(codes.Unavailable, "transport broke before first fresh QC turn delivery")
	})
	sess3 := newHandoffTestSession("qc-seed-3", qcSubmitVerdictTurn("pass"))
	opener := &handoffTestOpener{caps: qcHandoffTestCaps(), sessions: []*handoffTestSession{sess1, sess2, sess3}}
	res, err := RunQCPhase(context.Background(), QCSessionConfig{
		Opener:              opener,
		Prompt:              "QC seed retry test",
		Ledger:              qcHandoffTestLedger(nil, nil),
		RetryPolicy:         provider.RetryPolicy{LifecycleRetries: 1, ModelCallRetries: 1, Interval: time.Millisecond, MaxInterval: 4 * time.Millisecond},
		Sleep:               func(context.Context, time.Duration) error { return nil },
		Jitter:              func(time.Duration) time.Duration { return 0 },
		SessionRole:         "qc",
		Round:               2,
		SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeQCCompleted, res.Outcome.Status)
	assert.Equal(t, "qc-seed-3", res.SessionID)
	require.Equal(t, 3, opener.openCount())
	resumedPrompt := sess3.promptAt(0)
	assert.Contains(t, resumedPrompt, "[QC CONTEXT HANDOFF]")
	assert.Contains(t, resumedPrompt, "TestOverlayNilGuard")
	assert.Contains(t, resumedPrompt, "designed; not run yet")
	assert.NotEqual(t, defaultContinuationPrompt, resumedPrompt)
}

func TestQCHandoff_RedactsBeforeTruncation(t *testing.T) {
	const (
		summarySecret = "ghp_SUMMARYBoundarySecret1234567890"
		ledgerSecret  = "ghp_LEDGERBoundarySecret1234567890"
	)
	redactor := redact.NewStrict([]string{summarySecret, ledgerSecret})
	args := qcHandoffTestArgs()
	args["audited_files"] = []string{"internal/foo/secret_" + summarySecret + ".go"}
	args["verified_findings"] = []string{strings.Repeat("a", maxQCHandoffItemChars-8) + summarySecret + " tail"}
	issue := QCIssue{
		ID:        "QC-001",
		Criterion: "correctness",
		Code:      "BLOCKER",
		Message:   strings.Repeat("b", maxQCHandoffPromptChars-8) + ledgerSecret + " tail",
		Path:      "internal/foo/bar.go:42",
		Severity:  "blocker",
	}
	ledger := qcHandoffTestLedger([]QCIssue{issue}, []QCIssue{issue})
	sess1 := newHandoffTestSession("qc-boundary-1", qcHandoffAfterPressureTurn(args))
	sess2 := newHandoffTestSession("qc-boundary-2", qcSubmitVerdictTurn("pass"))
	opener := &handoffTestOpener{caps: qcHandoffTestCaps(), sessions: []*handoffTestSession{sess1, sess2}}
	res, err := RunQCPhase(context.Background(), QCSessionConfig{
		Opener:              opener,
		Prompt:              "QC redaction boundary test",
		Ledger:              ledger,
		Scrub:               redactor.Scrub,
		SessionRole:         "qc",
		Round:               1,
		SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeQCCompleted, res.Outcome.Status)
	require.Equal(t, 2, opener.openCount())
	prompt := sess2.promptAt(0)
	for _, secret := range []string{summarySecret, ledgerSecret} {
		assert.NotContains(t, prompt, secret)
		assert.NotContains(t, prompt, secret[:8], "a secret fragment crossing the truncation boundary must not leak")
	}
	assert.Contains(t, prompt, "[redacted]")
}

func TestQCHandoff_MultilingualSummaryStaysValidUTF8ThroughProtoPrompt(t *testing.T) {
	args := qcHandoffTestArgs()
	args["verified_findings"] = []string{strings.Repeat("审查", 400)}
	args["overlay_test_design"] = strings.Repeat("测试设计", 500)
	sess1 := newHandoffTestSession("qc-utf8-1", qcHandoffAfterPressureTurn(args))
	sess2 := newHandoffTestSession("qc-utf8-2", qcSubmitVerdictTurn("pass"))
	opener := &handoffTestOpener{caps: qcHandoffTestCaps(), sessions: []*handoffTestSession{sess1, sess2}}
	res, err := RunQCPhase(context.Background(), QCSessionConfig{
		Opener:              opener,
		Prompt:              "QC multilingual truncation test",
		Ledger:              qcHandoffTestLedger(nil, nil),
		SessionRole:         "qc",
		Round:               1,
		SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeQCCompleted, res.Outcome.Status)
	require.Equal(t, 2, opener.openCount())
	prompt := sess2.promptAt(0)
	assert.True(t, utf8.ValidString(prompt), "formatted QC handoff prompt must stay valid UTF-8")
	assert.Contains(t, prompt, "…[truncated]")
	raw, err := proto.Marshal(&harnessv2.StartTurnRequest{
		SessionId: "qc-utf8-2",
		TurnId:    "qc-utf8-turn-1",
		Prompt:    prompt,
	})
	require.NoError(t, err, "proto3 StartTurnRequest.prompt must accept the multilingual handoff prompt")
	assert.NotEmpty(t, raw)
}
