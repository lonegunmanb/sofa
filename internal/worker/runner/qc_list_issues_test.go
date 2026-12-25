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
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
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

func qcListWorkScript(prompts *[]string, listOutputs *[]string, listCall int) duoPhaseScript {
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

func qcListProbeQCScript(prompts *[]string, listOutputs *[]string, resolveOnPass bool) duoPhaseScript {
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
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work": qcListWorkScript(&workPrompts, &workLists, 1),
		"qc":   qcListProbeQCScript(&qcPrompts, &qcLists, true),
	})

	outcome, err := runDuoNode(t, duoWorkerConfig(99, 3, false, false, false), launcher, &mockSandboxEngine{})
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

func TestWorkerRunnerDuoArbitrationReworkListIssuesStripsRepairHints(t *testing.T) {
	var workPrompts, workLists, qcPrompts []string
	var qcListOutput []string
	barrier := newExpertBarrier()
	qcRevise := qcListProbeQCScript(&qcPrompts, &qcListOutput, false)
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work": qcListWorkScript(&workPrompts, &workLists, 1),
		"qc": func(call int, req runner.SessionLaunchRequest) harnessruntime.Opener {
			if call == 0 {
				return qcRevise(call, req)
			}
			return qcPassAfterResolvingScript(&qcPrompts, 1)(call, req)
		},
		"expert1": expertScript(barrier, upholdOpinion("expert1 upholds", []string{"quality"}, "expert one plan"), false),
		"expert2": expertScript(barrier, upholdOpinion("expert2 upholds", []string{"quality"}, "expert two plan"), false),
	})

	outcome, err := runDuoNode(t, duoWorkerConfig(1, 3, false, false, false), launcher, &mockSandboxEngine{})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	require.Len(t, workLists, 1)
	assert.NotContains(t, workLists[0], `"repair_hint"`)
	assert.NotContains(t, workLists[0], repairHintText)
	assert.Contains(t, workLists[0], `"id":"QC-001"`)
	assert.Contains(t, workLists[0], `"status":"open"`)
	assert.Contains(t, workLists[0], `"open_count":1`)
	require.Len(t, workPrompts, 2)
	assert.NotContains(t, workPrompts[1], repairHintText)
}

func TestWorkerRunnerArbitrationResumeWorkListIssuesStripsRepairHints(t *testing.T) {
	ctx := context.Background()
	cp, fakeGit, blobStore := seededDuoResumeCheckpoint(t, ctx)
	fakeGit.nextCommitSHAs = []string{shaCkpt2, shaCkpt3, testSHA(4)}

	var workPrompts, workLists, qcPrompts []string
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work": qcListWorkScript(&workPrompts, &workLists, 0),
		"qc":   qcPassAfterResolvingScript(&qcPrompts, 0),
	})
	outcome, err := runArbitrationResume(t, cp, fakeGit, blobStore, launcher,
		duoWorkerConfig(2, 3, true, false, false),
		&runner.ArbitrationResumeDirective{
			Action:             runner.ArbitrationDirectiveAdoptExpert1,
			SelectedExpertRole: "expert1",
			SelectedPlan:       adoptedPlan,
			TriggerRound:       2,
		}, "")
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	require.Len(t, workLists, 1)
	assert.NotContains(t, workLists[0], `"repair_hint"`)
	assert.NotContains(t, workLists[0], repairHintText)
	assert.Contains(t, workLists[0], `"id":"QC-001"`)
	assert.Contains(t, workLists[0], `"status":"open"`)
	assert.Contains(t, workLists[0], `"open_count":1`)
	require.Len(t, workPrompts, 1)
	assert.NotContains(t, workPrompts[0], repairHintText)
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

func TestWorkerRunnerPostArbitrationGatekeeperRetryKeepsRepairHintsStripped(t *testing.T) {
	ctx := context.Background()
	cp, fakeGit, blobStore := seededDuoResumeCheckpoint(t, ctx)
	fakeGit.nextCommitSHAs = []string{shaCkpt2, shaCkpt3, testSHA(4), testSHA(5), testSHA(6)}

	worker := duoWorkerConfig(2, 3, true, false, true)
	worker.QC.MaxGatekeeperReworks = 1
	engine := &mockSandboxEngine{failures: []*sandboxruntime.GatekeeperFailure{{
		Name:     "unit",
		Command:  []string{"go", "test", "./..."},
		ExitCode: 1,
		Stderr:   "gatekeeper failed",
	}}}

	var workPrompts, workSysPrompts []string
	var workLists [][]string
	workScript := func(call int, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{id: fmt.Sprintf("work-gk-retry-%d", call+1), cfg: cfg, onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				workPrompts = append(workPrompts, prompt)
				workSysPrompts = append(workSysPrompts, cfg.SystemPrompt)
				var outputs []string
				for _, args := range []map[string]any{{}, {"status": "all"}} {
					out, err := invokeRunnerHostTool(cfg, session.ToolSofaQCListIssues, args)
					if err != nil {
						return harnessruntime.TurnSummary{}, err
					}
					outputs = append(outputs, out.TextResultForLLM)
				}
				workLists = append(workLists, outputs)
				if err := callTool(cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"}); err != nil {
					return harnessruntime.TurnSummary{}, err
				}
				return harnessruntime.TurnSummary{FinalContent: "done"}, nil
			}}, nil
		}}
	}
	var qcPrompts []string
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work": workScript,
		"qc":   qcPassAfterResolvingScript(&qcPrompts, 0),
	})
	outcome, err := runArbitrationResumeIn(t, cp, fakeGit, blobStore, launcher, engine, worker,
		&runner.ArbitrationResumeDirective{
			Action:             runner.ArbitrationDirectiveAdoptExpert1,
			SelectedExpertRole: "expert1",
			SelectedPlan:       adoptedPlan,
			TriggerRound:       2,
		}, "", hostSandboxes(), hostHarnesses())
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)
	require.Len(t, workLists, 2)
	for attempt, outputs := range workLists {
		require.Len(t, outputs, 2)
		for _, out := range outputs {
			assert.Contains(t, out, `"id":"QC-001"`, "attempt %d", attempt+1)
			assert.NotContains(t, out, repairHintText, "attempt %d", attempt+1)
			assert.NotContains(t, out, `"repair_hint"`, "attempt %d", attempt+1)
		}
	}
	for attempt := range workSysPrompts {
		assert.NotContains(t, workSysPrompts[attempt], repairHintText, "system prompt attempt %d", attempt+1)
		assert.NotContains(t, workPrompts[attempt], repairHintText, "turn prompt attempt %d", attempt+1)
	}
}

func TestWorkerRunnerRestoredArbitrationLedgerKeepsRepairHintsStripped(t *testing.T) {
	const newQCHint = "NEW_QC_REPAIR_HINT"
	cases := []struct {
		name         string
		configure    func(*testing.T, *session.QCLedger)
		qcResolve    []string
		wantStripped bool
	}{
		{
			name: "pending fresh qc",
			configure: func(_ *testing.T, ledger *session.QCLedger) {
				ledger.MarkArbitrationExecuted(true)
			},
			wantStripped: true,
		},
		{
			name: "e3 without fresh qc",
			configure: func(_ *testing.T, ledger *session.QCLedger) {
				ledger.MarkArbitrationExecuted(false)
			},
			qcResolve:    []string{"QC-001"},
			wantStripped: true,
		},
		{
			name: "after fresh qc superseded old issues",
			configure: func(t *testing.T, ledger *session.QCLedger) {
				ledger.MarkArbitrationExecuted(true)
				ledger.SupersedeAllOpenIssues(session.QCSupersededByArbitrationReason, 3)
				ledger.SetCurrentRound(3)
				_, err := ledger.OpenIssues([]session.QCIssueInput{{
					Criterion:        "quality",
					Code:             "NEW_BLOCKER",
					Message:          "new post-arbitration blocker",
					RepairHint:       newQCHint,
					Severity:         session.QCSeverityBlocker,
					RealisticTrigger: "A production caller hits the new post-arbitration path.",
					ReproSnippet:     "invokePostArbitrationPath()",
				}})
				require.NoError(t, err)
			},
			qcResolve:    []string{"QC-002"},
			wantStripped: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cp, fakeGit, blobStore := seededDuoResumeCheckpointWithLedger(t, ctx, func(ledger *session.QCLedger) {
				tc.configure(t, ledger)
			})
			fakeGit.nextCommitSHAs = []string{shaCkpt2, shaCkpt3, testSHA(4), testSHA(5), testSHA(6)}

			var workPrompts, workSysPrompts, listOutputs []string
			workScript := func(call int, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: fmt.Sprintf("work-recovered-%d", call+1), cfg: cfg, onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						workPrompts = append(workPrompts, prompt)
						workSysPrompts = append(workSysPrompts, cfg.SystemPrompt)
						for _, args := range []map[string]any{{}, {"status": "all"}} {
							out, err := invokeRunnerHostTool(cfg, session.ToolSofaQCListIssues, args)
							if err != nil {
								return harnessruntime.TurnSummary{}, err
							}
							listOutputs = append(listOutputs, out.TextResultForLLM)
						}
						if err := callTool(cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"}); err != nil {
							return harnessruntime.TurnSummary{}, err
						}
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			}
			qcScript := func(_ int, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "qc-recovered", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						if len(tc.qcResolve) > 0 {
							if err := callTool(cfg, session.ToolSofaQCResolveIssues, map[string]any{
								"ids":                 tc.qcResolve,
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
					}}, nil
				}}
			}
			launcher := newDuoLauncher(map[string]duoPhaseScript{
				"work": workScript,
				"qc":   qcScript,
			})
			outcome, err := runArbitrationResumeIn(t, cp, fakeGit, blobStore, launcher, &mockSandboxEngine{},
				duoWorkerConfig(2, 3, true, false, false), nil, "", hostSandboxes(), hostHarnesses())
			require.NoError(t, err)
			require.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)
			require.Len(t, listOutputs, 2)
			require.Len(t, workPrompts, 1)
			require.Len(t, workSysPrompts, 1)
			if tc.wantStripped {
				for _, out := range listOutputs {
					assert.Contains(t, out, `"id":"QC-001"`)
					assert.NotContains(t, out, repairHintText)
					assert.NotContains(t, out, `"repair_hint"`)
				}
				assert.NotContains(t, workPrompts[0], repairHintText)
				assert.NotContains(t, workSysPrompts[0], repairHintText)
			} else {
				assert.Contains(t, listOutputs[0], newQCHint)
				assert.NotContains(t, listOutputs[0], repairHintText)
				assert.Contains(t, listOutputs[1], newQCHint)
				assert.NotContains(t, listOutputs[1], repairHintText)
				assert.Contains(t, workPrompts[0], newQCHint)
				assert.NotContains(t, workPrompts[0], repairHintText)
				assert.Contains(t, workSysPrompts[0], newQCHint)
				assert.NotContains(t, workSysPrompts[0], repairHintText)
			}
		})
	}
}

func TestWorkerRunnerFreshQCListAllSuppressesSupersededRepairHints(t *testing.T) {
	ctx := context.Background()
	cp, fakeGit, blobStore := seededDuoResumeCheckpoint(t, ctx)
	fakeGit.nextCommitSHAs = []string{shaCkpt2, shaCkpt3, testSHA(4), testSHA(5)}

	const freshQCHint = "FRESH_QC_REPAIR_HINT"
	var freshAllBefore, freshAllAfter, freshSystemPrompt string
	qcScript := func(_ int, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			freshSystemPrompt = cfg.SystemPrompt
			return &scriptedSession{id: "qc-fresh-list", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				outBefore, err := invokeRunnerHostTool(cfg, session.ToolSofaQCListIssues, map[string]any{"status": "all"})
				if err != nil {
					return harnessruntime.TurnSummary{}, err
				}
				freshAllBefore = outBefore.TextResultForLLM
				if err := callTool(cfg, session.ToolSofaQCOpenIssues, map[string]any{
					"issues": []map[string]any{{
						"criterion":         "quality",
						"code":              "FRESH_FINDING",
						"message":           "new fresh finding",
						"repair_hint":       freshQCHint,
						"realistic_trigger": "A production request triggers the fresh finding path.",
						"repro_snippet":     "triggerFreshFindingPath()",
					}},
				}); err != nil {
					return harnessruntime.TurnSummary{}, err
				}
				outAfter, err := invokeRunnerHostTool(cfg, session.ToolSofaQCListIssues, map[string]any{"status": "all"})
				if err != nil {
					return harnessruntime.TurnSummary{}, err
				}
				freshAllAfter = outAfter.TextResultForLLM
				if err := callTool(cfg, session.ToolSofaQCResolveIssues, map[string]any{
					"ids":                 []string{"QC-002"},
					"resolution_evidence": "verified repair",
				}); err != nil {
					return harnessruntime.TurnSummary{}, err
				}
				if err := callTool(cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
					"decision": "pass",
					"summary":  "clean",
				}); err != nil {
					return harnessruntime.TurnSummary{}, err
				}
				return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
			}}, nil
		}}
	}
	var workPrompts []string
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work": workScript(&workPrompts, "e3 done"),
		"qc":   qcScript,
	})
	outcome, err := runArbitrationResume(t, cp, fakeGit, blobStore, launcher,
		duoWorkerConfig(2, 3, true, false, false),
		&runner.ArbitrationResumeDirective{
			Action:             runner.ArbitrationDirectiveAdoptExpert1,
			SelectedExpertRole: "expert1",
			SelectedPlan:       adoptedPlan,
			TriggerRound:       2,
		}, "")
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)
	assert.Contains(t, freshAllBefore, `"id":"QC-001"`)
	assert.Contains(t, freshAllBefore, `"status":"resolved"`)
	assert.NotContains(t, freshAllBefore, `"repair_hint"`)
	assert.NotContains(t, freshAllBefore, repairHintText)
	assert.NotContains(t, freshSystemPrompt, repairHintText)
	assert.Contains(t, freshAllAfter, `"id":"QC-002"`)
	assert.Contains(t, freshAllAfter, `"repair_hint":"`+freshQCHint+`"`)
	assert.NotContains(t, freshAllAfter, repairHintText)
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
	_, handlers := nibsession.WorkProtocolTools(gates, nibsession.WorkProtocolOptions{
		HasCustomTerminate: true,
		ExtraTools:         session.QCListIssuesWorkExtraTools(ledger, false),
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
