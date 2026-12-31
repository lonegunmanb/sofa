package runner_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/session"
	runner "github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

func invokeRunnerHostTool(cfg harnessruntime.SessionConfig, name string, args any) (harnessruntime.ToolOutput, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return harnessruntime.ToolOutput{}, err
	}
	handler := cfg.ToolHandlers[name]
	if handler == nil {
		return harnessruntime.ToolOutput{}, fmt.Errorf("missing host tool %q", name)
	}
	return handler(context.Background(), harnessruntime.ToolInvocation{
		ToolCallID:    "tc-" + name,
		ToolName:      name,
		ArgumentsJSON: raw,
	})
}

func qcListWorkScript(prompts *[]string, listOutputs *[]string, listCall int) qcListPhaseScript {
	return func(call int, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  fmt.Sprintf("work-qc-list-%d", call+1),
				cfg: cfg,
				onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					*prompts = append(*prompts, prompt)
					if call == listCall {
						out, err := invokeRunnerHostTool(cfg, session.ToolSofaQCListIssues, map[string]any{})
						if err != nil {
							return harnessruntime.TurnSummary{}, err
						}
						*listOutputs = append(*listOutputs, out.TextResultForLLM)
					}
					if err := callTool(cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"}); err != nil {
						return harnessruntime.TurnSummary{}, err
					}
					return harnessruntime.TurnSummary{FinalContent: "done"}, nil
				},
			}, nil
		}}
	}
}

func qcListProbeQCScript(prompts *[]string, listOutputs *[]string, resolveOnPass bool) qcListPhaseScript {
	return func(call int, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  fmt.Sprintf("qc-qc-list-%d", call+1),
				cfg: cfg,
				onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					*prompts = append(*prompts, prompt)
					out, err := invokeRunnerHostTool(cfg, session.ToolSofaQCListIssues, map[string]any{"status": "all"})
					if err != nil {
						return harnessruntime.TurnSummary{}, err
					}
					*listOutputs = append(*listOutputs, out.TextResultForLLM)
					if call == 0 {
						if err := callTool(cfg, session.ToolSofaQCOpenIssues, map[string]any{
							"issues": []map[string]any{{
								"criterion":         "quality",
								"code":              "MISSING_GUARD",
								"message":           "needs a guard",
								"repair_hint":       repairHintText,
								"realistic_trigger": "A production request exercises the unguarded path.",
								"repro_snippet":     "Handle(Request{Payload: nil})",
							}},
						}); err != nil {
							return harnessruntime.TurnSummary{}, err
						}
						if err := callTool(cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
							"decision": "revise",
							"summary":  "needs work",
						}); err != nil {
							return harnessruntime.TurnSummary{}, err
						}
						return harnessruntime.TurnSummary{FinalContent: "revise"}, nil
					}
					if resolveOnPass {
						if err := callTool(cfg, session.ToolSofaQCResolveIssues, map[string]any{
							"ids":                 []string{"QC-001"},
							"resolution_evidence": "verified repair",
						}); err != nil {
							return harnessruntime.TurnSummary{}, err
						}
					}
					if err := callTool(cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
						"decision": "pass",
						"summary":  "clean",
					}); err != nil {
						return harnessruntime.TurnSummary{}, err
					}
					return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
				},
			}, nil
		}}
	}
}

func TestWorkerRunnerWorkSessionMountsQCListIssuesDuringRework(t *testing.T) {
	var workPrompts, workLists, qcPrompts, qcLists []string
	launcher := newQCListPhaseLauncher(map[string]qcListPhaseScript{
		"work": qcListWorkScript(&workPrompts, &workLists, 1),
		"qc":   qcListProbeQCScript(&qcPrompts, &qcLists, true),
	})

	outcome, err := runQCListNode(t, qcListWorkerConfig(3), launcher, &mockSandboxEngine{})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	require.Len(t, workPrompts, 2)
	assert.Contains(t, workPrompts[1], session.ToolSofaQCListIssues)
	require.Len(t, workLists, 1)
	assert.Contains(t, workLists[0], `"open_count":1`)
	assert.Contains(t, workLists[0], `"id":"QC-001"`)
	assert.Contains(t, workLists[0], `"repair_hint":"`+repairHintText+`"`)

	require.Len(t, qcLists, 2)
	assert.Contains(t, qcPrompts[0], session.ToolSofaQCListIssues)
	assert.Contains(t, qcLists[0], `"open_count":0`)
	assert.Contains(t, qcLists[1], `"open_count":1`)
	assert.Contains(t, qcLists[1], `"repair_hint":"`+repairHintText+`"`)
}

func TestWorkerRunnerWorkWithoutQCLedgerOmitsQCListIssuesAndWatchdogHint(t *testing.T) {
	cases := []struct {
		name string
		qc   *workerspec.QCConfig
	}{
		{name: "no qc"},
		{name: "gatekeeper only", qc: &workerspec.QCConfig{
			Gatekeepers: []workerspec.GatekeeperConfig{{
				Name:       "unit",
				Command:    []string{"true"},
				WorkingDir: ".",
				Timeout:    "1m",
			}},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
			require.NoError(t, err)
			cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
			require.NoError(t, err)
			fakeGit := newFakeGitAdapter(shaBase)

			var workCfg harnessruntime.SessionConfig
			workOpened := false
			var payloads []map[string]any
			launcher := &scriptedSessionLauncher{
				openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
					func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
						return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
							workCfg = cfg
							workOpened = true
							return &scriptedSession{id: "work-no-ledger", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								for i := 0; i < 4; i++ {
									raw := invokeToolMustOK(t, cfg, session.ToolSofaCheckpoint, map[string]any{
										"completed":  []string{fmt.Sprintf("iteration %d", i+1)},
										"next_steps": []string{"continue"},
									})
									var payload map[string]any
									require.NoError(t, json.Unmarshal([]byte(raw), &payload))
									payloads = append(payloads, payload)
								}
								invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
								return harnessruntime.TurnSummary{FinalContent: "done"}, nil
							}}, nil
						}}
					},
				},
			}
			r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
				ControlPlane:    cp,
				GitAdapter:      fakeGit,
				BlobStore:       blobStore,
				SandboxEngine:   &mockSandboxEngine{},
				SessionLauncher: launcher,
			})
			require.NoError(t, err)

			out, err := r.Run(ctx, runner.NodeExecutionRequest{
				RunID:          "run-no-qc",
				NodeAddr:       "worker.no_qc",
				Epoch:          1,
				RepoURL:        "https://github.com/acme/repo.git",
				BasedSource:    "main",
				BaseSHA:        shaBase,
				Sandboxes:      testSandboxes(),
				Harnesses:      testHarnesses(),
				ModelProviders: testProviders(),
				TempRoot:       t.TempDir(),
				Worker: workerspec.Config{
					Sandbox:      baseSandboxRef("work"),
					Harness:      baseHarnessRef("copilot"),
					Model:        "gpt-5",
					SystemPrompt: cty.StringVal("sys"),
					Prompt:       cty.StringVal("build"),
					QC:           tc.qc,
				},
			})
			require.NoError(t, err)
			require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)
			require.True(t, workOpened)
			_, hasTool := workCfg.ToolHandlers[session.ToolSofaQCListIssues]
			assert.False(t, hasTool, "a nil ledger must not advertise sofa_qc_list_issues")
			assert.NotContains(t, workCfg.SystemPrompt, session.ToolSofaQCListIssues)
			require.Len(t, payloads, 4)
			warning, _ := payloads[3]["warning"].(string)
			guidance, _ := payloads[3]["guidance"].(string)
			assert.NotEmpty(t, warning)
			assert.NotContains(t, warning+" "+guidance, session.ToolSofaQCListIssues)
		})
	}
}

func TestWorkQCListIssuesToolOmitsSnippetOnlySecret(t *testing.T) {
	const secret = "repro-work-list-secret-4b8d"
	ledger, err := session.NewQCLedger(map[string]string{"quality": "must be correct"})
	require.NoError(t, err)
	ledger.SetCurrentRound(2)
	opened, err := ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "CREDENTIAL_LEAK",
		Severity:         session.QCSeverityBlocker,
		Path:             "internal/x.go",
		Message:          "credential appears in logs",
		RepairHint:       "redact the configured credential",
		RealisticTrigger: "A production request logs the configured credential.",
		ReproSnippet:     `print("` + secret + `")`,
	}})
	require.NoError(t, err)
	require.Len(t, opened, 1)

	gates := nibsession.NewGateController(nibsession.GateControllerConfig{})
	_, handlers := session.WorkProtocolTools(gates, session.WorkProtocolOptions{
		HasCustomTerminate: true,
		ExtraTools:         session.QCListIssuesWorkExtraTools(ledger),
	})
	handler := handlers[session.ToolSofaQCListIssues]
	require.NotNil(t, handler)
	out, err := handler(context.Background(), harnessruntime.ToolInvocation{
		ToolCallID:    "tc-work-list",
		ToolName:      session.ToolSofaQCListIssues,
		ArgumentsJSON: []byte(`{"status":"all"}`),
	})
	require.NoError(t, err)
	require.Equal(t, harnessruntime.HostToolResultSuccess, out.ResultType)
	assert.NotContains(t, out.TextResultForLLM, secret)
	assert.NotContains(t, out.TextResultForLLM, "repro_snippet")
	assert.Contains(t, out.TextResultForLLM, `"id":"QC-001"`)
	assert.Contains(t, out.TextResultForLLM, "credential appears in logs")
}
