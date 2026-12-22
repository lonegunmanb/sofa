package runner_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/session"
	runner "github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

func qcHandoffCaps() harnessruntime.Capabilities {
	return runner.V2TestCapabilitiesForTest(harnessruntime.Capabilities{
		HarnessName:             "qc-handoff-test",
		DenyFeedbackMode:        harnessruntime.DenyFeedbackInline,
		SupportsPostToolContext: true,
	})
}

func decodeQCHandoffAccepted(out harnessruntime.ToolOutput) (bool, string, error) {
	if out.ResultType != harnessruntime.HostToolResultSuccess {
		return false, out.TextResultForLLM, fmt.Errorf("unexpected host tool result type %d: %s", out.ResultType, out.TextResultForLLM)
	}
	var payload struct {
		Accepted bool     `json:"accepted"`
		Issues   []string `json:"issues"`
		Message  string   `json:"message"`
	}
	if err := json.NewDecoder(strings.NewReader(out.TextResultForLLM)).Decode(&payload); err != nil {
		return false, out.TextResultForLLM, fmt.Errorf("parse qc handoff output: %w (raw: %s)", err, out.TextResultForLLM)
	}
	detail := strings.TrimSpace(strings.Join(append(payload.Issues, payload.Message), "\n"))
	return payload.Accepted, detail, nil
}

func qcIntegrationHandoffArgs() map[string]any {
	return map[string]any{
		"audited_files":       []string{"internal/foo/handler.go"},
		"verified_findings":   []string{"QC-001 missing nil guard in Handler.Handle"},
		"open_issue_ids":      []string{"QC-001"},
		"overlay_test_design": "Add TestOverlayNilGuard calling Handler.Handle(nil) on the frozen commit",
		"overlay_test_status": "designed; not run yet",
		"remaining_checks":    []string{"run TestOverlayNilGuard and finish auditing internal/foo/handler.go"},
	}
}

func newQCHandoffIntegrationRunner(t *testing.T, qcOpener harnessruntime.Opener) *runner.WorkerRunner {
	t.Helper()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}
	hostGit := &hostQCFakeGitAdapter{fakeGitAdapter: fakeGit}

	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "w-qc-handoff", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener { return qcOpener },
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      hostGit,
		BlobStore:       blobStore,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)
	return r
}

func qcHandoffIntegrationRequest(t *testing.T, onEvent func(harnessruntime.Event)) runner.NodeExecutionRequest {
	t.Helper()
	return runner.NodeExecutionRequest{
		RunID:       "run-qc-handoff",
		NodeAddr:    "worker.qchandoff",
		Epoch:       1,
		RepoURL:     "https://github.com/acme/repo.git",
		BasedSource: "main",
		Sandboxes:   qcHostSandboxes(),
		Harnesses:   hostHarnesses(),
		TempRoot:    t.TempDir(),
		OnEvent:     onEvent,
		Worker: workerspec.Config{
			Sandbox:               baseSandboxRef("host"),
			Harness:               baseHarnessRef("copilot"),
			Model:                 "gpt-5",
			SystemPrompt:          cty.StringVal("sys"),
			Prompt:                cty.StringVal("go"),
			ContextWindow:         128000,
			AutoCompactTokenLimit: 115200,
			QC: &workerspec.QCConfig{
				Criteria:    cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
				MaxQCRounds: 1,
				Gatekeepers: []workerspec.GatekeeperConfig{{Name: "unit", Command: []string{"git", "status"}, WorkingDir: ".", Timeout: "1m"}},
			},
		},
	}
}

func TestQCHandoff_IntegrationRotatesFreshQCSessionInSameRound(t *testing.T) {
	ctx := context.Background()
	var (
		eventsMu sync.Mutex
		events   []harnessruntime.Event
	)
	onEvent := func(ev harnessruntime.Event) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	}

	sess1 := newMatrixSession("qc-integ-1", func(
		tctx context.Context,
		s *matrixSession,
		cfg harnessruntime.SessionConfig,
		_ string,
		emit func(harnessruntime.Event),
	) (harnessruntime.TurnSummary, error) {
		openOut, err := matrixInvokeSessionHost(tctx, cfg, "qc-open", session.ToolSofaQCOpenIssues, map[string]any{
			"issues": []map[string]any{{
				"criterion":         "c",
				"code":              "MISSING_HANDOFF_GUARD",
				"message":           "missing nil guard in Handler.Handle",
				"repair_hint":       "add a nil guard before dereferencing payload",
				"realistic_trigger": "production caller passes a nil payload to Handler.Handle.",
				"repro_snippet":     "Handle(Request{Payload: nil})",
			}},
		})
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if openOut.ResultType != harnessruntime.HostToolResultSuccess {
			return harnessruntime.TurnSummary{}, fmt.Errorf("open qc issues failed: %s", openOut.TextResultForLLM)
		}
		emit(matrixPressureEvent(93000, 115200, 93000.0/115200.0))
		pre, _, err := matrixSessionRead(tctx, cfg, "qc-drain-read", "rg Handler internal/foo/handler.go")
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if !pre.Allow {
			return harnessruntime.TurnSummary{}, fmt.Errorf("QC read-only tool must be allowed during handoff grace: %q", pre.DenyReason)
		}
		out, err := matrixInvokeSessionHost(tctx, cfg, "qc-handoff-1", session.ToolSofaQCHandoff, qcIntegrationHandoffArgs())
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		accepted, detail, err := decodeQCHandoffAccepted(out)
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if !accepted {
			return harnessruntime.TurnSummary{}, fmt.Errorf("QC handoff failed: %s", detail)
		}
		return s.waitAborted(tctx)
	})

	sess2 := newMatrixSession("qc-integ-2", func(
		tctx context.Context,
		_ *matrixSession,
		cfg harnessruntime.SessionConfig,
		_ string,
		emit func(harnessruntime.Event),
	) (harnessruntime.TurnSummary, error) {
		emit(harnessruntime.Event{Kind: harnessruntime.EventAssistantReasoningDelta, Text: "qc fresh session resumed"})
		pre, err := cfg.PreToolUseHook(tctx, matrixPreToolInput("qc-post-rotate-write", "write_file", harnessruntime.ToolCategoryWrite, `{"path":"x"}`, ""))
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if pre.Allow {
			return harnessruntime.TurnSummary{}, fmt.Errorf("QC rotated session must remain read-only and deny workspace writes")
		}
		resolveOut, err := matrixInvokeSessionHost(tctx, cfg, "qc-resolve", session.ToolSofaQCResolveIssues, map[string]any{
			"ids":                 []string{"QC-001"},
			"resolution_evidence": "verified nil guard in fresh QC session",
		})
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if resolveOut.ResultType != harnessruntime.HostToolResultSuccess {
			return harnessruntime.TurnSummary{}, fmt.Errorf("resolve retained qc issue failed: %s", resolveOut.TextResultForLLM)
		}
		verdictOut, err := matrixInvokeSessionHost(tctx, cfg, "qc-verdict", session.ToolSofaQCSubmitVerdict, map[string]any{
			"decision": "pass",
			"summary":  "QC audit completed after handoff",
		})
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if verdictOut.ResultType != harnessruntime.HostToolResultSuccess {
			return harnessruntime.TurnSummary{}, fmt.Errorf("submit qc verdict failed: %s", verdictOut.TextResultForLLM)
		}
		return harnessruntime.TurnSummary{TurnID: "qc-integ-turn-2", FinalContent: "pass"}, nil
	})

	opener := &matrixOpener{caps: qcHandoffCaps(), sessions: []*matrixSession{sess1, sess2}}
	r := newQCHandoffIntegrationRunner(t, opener)
	out, err := r.Run(ctx, qcHandoffIntegrationRequest(t, onEvent))
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)

	assert.Equal(t, 1, sess1.aborts(), "saturated QC session must be aborted on handoff")
	assert.Equal(t, 1, sess1.closes(), "saturated QC session must be closed before opening a fresh one")
	assert.Equal(t, 0, sess2.aborts(), "fresh QC session must complete without preemption")
	require.Equal(t, 2, opener.openCount(), "QC must open exactly one fresh replacement session")

	configs := opener.openConfigs()
	assert.Empty(t, configs[1].SessionID, "fresh QC session must not resume the saturated session")
	assert.Empty(t, configs[1].ResumeSessionID, "fresh QC session must start at 0% load")
	assert.Equal(t, configs[0].WorkingDirectory, configs[1].WorkingDirectory, "frozen commit clone/workspace must be retained")
	assert.Equal(t, int64(128000), configs[1].ContextWindowTokens, "fresh QC session must keep context-pressure settings")
	assert.Equal(t, int64(115200), configs[1].AutoCompactTokenLimit, "fresh QC session must keep auto-compact threshold")

	handoffPrompt := sess2.promptAt(0)
	for _, expected := range []string{
		"[QC CONTEXT HANDOFF]",
		"SAME QC round",
		"frozen commit pin",
		"internal/foo/handler.go",
		"missing nil guard in Handler.Handle",
		"QC-001",
		"TestOverlayNilGuard",
		"designed; not run yet",
		"run TestOverlayNilGuard and finish auditing internal/foo/handler.go",
		"sofa_qc_submit_verdict",
	} {
		assert.Contains(t, handoffPrompt, expected)
	}

	eventsMu.Lock()
	var resumed []harnessruntime.Event
	for _, ev := range events {
		if ev.Text == "qc fresh session resumed" {
			resumed = append(resumed, ev)
		}
	}
	eventsMu.Unlock()
	require.Len(t, resumed, 1)
	assert.Equal(t, 1, resumed[0].Round, "fresh QC session must stay in the same QC round without incrementing round")
	assert.Equal(t, "qc", resumed[0].SessionRole)
}

func TestQCHandoff_IntegrationRotationCapPreventsInfiniteQCLoop(t *testing.T) {
	ctx := context.Background()
	makeRotationTurn := func() matrixTurn {
		return func(
			tctx context.Context,
			s *matrixSession,
			cfg harnessruntime.SessionConfig,
			_ string,
			emit func(harnessruntime.Event),
		) (harnessruntime.TurnSummary, error) {
			emit(matrixPressureEvent(93000, 115200, 93000.0/115200.0))
			out, err := matrixInvokeSessionHost(tctx, cfg, s.id+"-handoff", session.ToolSofaQCHandoff, qcIntegrationHandoffArgs())
			if err != nil {
				return harnessruntime.TurnSummary{}, err
			}
			accepted, detail, err := decodeQCHandoffAccepted(out)
			if err != nil {
				return harnessruntime.TurnSummary{}, err
			}
			if !accepted {
				return harnessruntime.TurnSummary{}, fmt.Errorf("QC handoff failed: %s", detail)
			}
			return s.waitAborted(tctx)
		}
	}

	sess1 := newMatrixSession("qc-cap-1", makeRotationTurn())
	sess2 := newMatrixSession("qc-cap-2", makeRotationTurn())
	sess3 := newMatrixSession("qc-cap-3", func(
		tctx context.Context,
		_ *matrixSession,
		cfg harnessruntime.SessionConfig,
		_ string,
		emit func(harnessruntime.Event),
	) (harnessruntime.TurnSummary, error) {
		emit(matrixPressureEvent(93000, 115200, 93000.0/115200.0))
		out, err := matrixInvokeSessionHost(tctx, cfg, "qc-cap-handoff", session.ToolSofaQCHandoff, qcIntegrationHandoffArgs())
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		accepted, detail, err := decodeQCHandoffAccepted(out)
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if accepted {
			return harnessruntime.TurnSummary{}, fmt.Errorf("handoff must be rejected once the QC rotation cap is exhausted")
		}
		if !strings.Contains(detail, "watermark") {
			return harnessruntime.TurnSummary{}, fmt.Errorf("rejection must explain the handoff watermark, got: %s", detail)
		}
		verdictOut, err := matrixInvokeSessionHost(tctx, cfg, "qc-cap-verdict", session.ToolSofaQCSubmitVerdict, map[string]any{
			"decision": "pass",
			"summary":  "QC audit completed on capped session",
		})
		if err != nil {
			return harnessruntime.TurnSummary{}, err
		}
		if verdictOut.ResultType != harnessruntime.HostToolResultSuccess {
			return harnessruntime.TurnSummary{}, fmt.Errorf("submit qc verdict failed: %s", verdictOut.TextResultForLLM)
		}
		return harnessruntime.TurnSummary{TurnID: "qc-cap-turn-3", FinalContent: "pass"}, nil
	})

	opener := &matrixOpener{caps: qcHandoffCaps(), sessions: []*matrixSession{sess1, sess2, sess3}}
	r := newQCHandoffIntegrationRunner(t, opener)
	out, err := r.Run(ctx, qcHandoffIntegrationRequest(t, nil))
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)

	require.Equal(t, 3, opener.openCount(), "QC may rotate at most the configured cap per round")
	assert.Equal(t, 1, sess1.aborts())
	assert.Equal(t, 1, sess1.closes())
	assert.Equal(t, 1, sess2.aborts())
	assert.Equal(t, 1, sess2.closes())
	assert.Equal(t, 0, sess3.aborts(), "final QC session must not be aborted once the cap is exhausted")
}
