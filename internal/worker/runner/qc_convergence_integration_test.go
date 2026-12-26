package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func initConvergenceGitRepo(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	runGit := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v failed: %s", args, string(out))
		return string(out)
	}
	require.NoError(t, os.MkdirAll(dir, 0o755))
	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	for rel, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial")
	return trimSHA(runGit("rev-parse", "HEAD"))
}

func commitConvergenceFile(t *testing.T, dir, rel, body, msg string) string {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	runGit := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v failed: %s", args, string(out))
		return string(out)
	}
	runGit("add", rel)
	runGit("commit", "-m", msg)
	return trimSHA(runGit("rev-parse", "HEAD"))
}

func trimSHA(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r' || s[len(s)-1] == ' ') {
		s = s[:len(s)-1]
	}
	return s
}

// convergenceGitAdapter uses a real local git repository so `git diff -U0 prev..HEAD` works
// end-to-end inside runQCRoundPhase.
type convergenceGitAdapter struct {
	roundDisciplineGitAdapter
	t         *testing.T
	originDir string
	workDir   string
}

func (g *convergenceGitAdapter) ResolveBranchSHA(context.Context, string, string, git.AuthConfig) (string, error) {
	cmd := exec.Command("git", "-C", g.originDir, "rev-parse", "HEAD")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("resolve head: %w: %s", err, string(out))
	}
	return trimSHA(string(out)), nil
}

func checkoutIntoExistingDir(srcDir, destDir string) error {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	runGit := func(args ...string) error {
		cmd := exec.Command("git", append([]string{"-C", destDir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git %v: %w: %s", args, err, string(out))
		}
		return nil
	}
	if err := runGit("init", "-b", "main"); err != nil {
		return err
	}
	if err := runGit("config", "user.email", "test@example.com"); err != nil {
		return err
	}
	if err := runGit("config", "user.name", "Test"); err != nil {
		return err
	}
	if err := runGit("remote", "add", "origin", srcDir); err != nil {
		return err
	}
	if err := runGit("fetch", "origin", "HEAD"); err != nil {
		return err
	}
	return runGit("checkout", "-f", "FETCH_HEAD")
}

func (g *convergenceGitAdapter) PrepareWorkspace(_ context.Context, _, _, _ string, destDir string, _ git.AuthConfig) error {
	g.workDir = destDir
	return checkoutIntoExistingDir(g.originDir, destDir)
}

func (g *convergenceGitAdapter) CloneShallowSnapshot(_ context.Context, srcDir, destDir string) error {
	return checkoutIntoExistingDir(srcDir, destDir)
}

func (g *convergenceGitAdapter) HeadSHA(_ context.Context, dir string) (string, error) {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "HEAD")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("head sha: %w: %s", err, string(out))
	}
	return trimSHA(string(out)), nil
}

func newConvergenceTestRequest(
	t *testing.T,
	maxRounds, freezeAfter int,
	quotas []int,
	grantedPaths []string,
) NodeExecutionRequest {
	t.Helper()
	provRef := cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("model_provider.qc"),
		"kind":    cty.StringVal("model_provider"),
		"name":    cty.StringVal("qc"),
	})
	rt := workerspec.DefaultQCReviseTriageSpec()
	rt.ModelProvider = provRef
	rt.ModelProviderSet = true
	rt.Model = "triage-model"

	return NodeExecutionRequest{
		RunID:    "run-conv",
		NodeAddr: "worker.conv",
		Epoch:    1,
		RepoURL:  "file:///origin",
		Worker: workerspec.Config{
			UpstreamRef:  "main",
			SystemPrompt: cty.StringVal("work system prompt"),
			Prompt:       cty.StringVal("implement feature"),
			Sandbox: cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("sandbox.host"),
				"kind":    cty.StringVal("sandbox"),
				"name":    cty.StringVal("host"),
			}),
			Harness: cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("harness.mock"),
				"kind":    cty.StringVal("harness"),
				"name":    cty.StringVal("mock"),
			}),
			QC: &workerspec.QCConfig{
				Criteria: cty.MapVal(map[string]cty.Value{
					"quality": cty.StringVal("Code must be correct"),
				}),
				MaxQCRounds:            maxRounds,
				FreezeAfterRound:       freezeAfter,
				BlockerQuotas:          quotas,
				MaxQCNegotiationRounds: 0,
				ReviseTriage:           rt,
			},
		},
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.host": {Runtime: sandboxspec.HostRuntime},
		},
		Harnesses: map[string]harnessspec.HarnessConfig{
			"harness.mock": {Name: "mock"},
		},
		ModelProviders: map[string]provider.Config{
			"model_provider.qc": {Type: "openai"},
		},
		GrantedWritablePaths: grantedPaths,
		TempRoot:             t.TempDir(),
	}
}

func invokeConvTool(t *testing.T, cfg harnessruntime.SessionConfig, name string, args any) harnessruntime.ToolOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	h, ok := cfg.ToolHandlers[name]
	require.True(t, ok, "tool %q must be mounted", name)
	out, err := h(context.Background(), harnessruntime.ToolInvocation{
		ToolCallID:    "tc-" + name,
		ToolName:      name,
		ArgumentsJSON: raw,
	})
	require.NoError(t, err)
	return out
}

type convergenceOpener struct {
	onOpen func(harnessruntime.SessionConfig) (harnessruntime.Session, error)
}

func (o *convergenceOpener) Capabilities(context.Context) (harnessruntime.Capabilities, error) {
	return harnessruntime.Capabilities{
		ProtocolVersion: 2,
		BuiltinTools: []harnessruntime.BuiltinToolSpec{
			{Name: "read_file", Category: harnessruntime.ToolCategoryRead},
		},
	}, nil
}

func (o *convergenceOpener) Open(_ context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	return o.onOpen(cfg)
}

func assertNonHostCap(t *testing.T, cfg harnessruntime.SessionConfig, expectedCap int) {
	t.Helper()
	for i := 1; i <= expectedCap; i++ {
		id := fmt.Sprintf("cap-%d", i)
		pre, err := cfg.PreToolUseHook(context.Background(), harnessruntime.PreToolUseInput{
			ToolCallID:     id,
			ToolName:       "read_file",
			Category:       harnessruntime.ToolCategoryRead,
			CommandPreview: fmt.Sprintf("pkg/file_%d.go", i),
		})
		assert.NoError(t, err)
		assert.True(t, pre.Allow, "call %d/%d should be allowed: %s", i, expectedCap, pre.DenyReason)
		if !pre.Allow {
			return
		}
		assert.NoError(t, cfg.PostToolUseHook(context.Background(), harnessruntime.PostToolUseInput{
			ToolCallID: id,
			ToolName:   "read_file",
			Succeeded:  true,
		}))
	}
	denied, err := cfg.PreToolUseHook(context.Background(), harnessruntime.PreToolUseInput{
		ToolCallID:     fmt.Sprintf("cap-%d", expectedCap+1),
		ToolName:       "read_file",
		Category:       harnessruntime.ToolCategoryRead,
		CommandPreview: "pkg/file_extra.go",
	})
	assert.NoError(t, err)
	assert.False(t, denied.Allow, "call %d must be denied by cap %d", expectedCap+1, expectedCap)
	assert.Contains(t, denied.DenyReason, fmt.Sprintf("non-host tool call cap (%d) reached", expectedCap))
}

func newConvBlobStore(t *testing.T) blob.Store {
	t.Helper()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	return store
}

func TestQCConvergence_FourRoundLifecycle(t *testing.T) {
	originDir := filepath.Join(t.TempDir(), "origin")
	initConvergenceGitRepo(t, originDir, map[string]string{
		"pkg/a.go": "package pkg\n\nfunc A() int {\n\treturn 1\n}\n",
		"pkg/b.go": "package pkg\n\nfunc B() int {\n\treturn 2\n}\n",
	})

	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	gitAdapter := &convergenceGitAdapter{t: t, originDir: originDir}

	triageCalls := 0
	triageSpy := &roundDisciplineTriageSpy{
		onCalled: func(req ReviseTriageRequest) (ReviseTriageAssessment, error) {
			triageCalls++
			decisions := make([]ReviseTriageDecision, 0, len(req.Input.Issues))
			for _, iss := range req.Input.Issues {
				if iss.Code == "PEDANTIC_R1" {
					decisions = append(decisions, ReviseTriageDecision{
						IssueID:   iss.ID,
						Decision:  ReviseTriageDecisionDowngradeToNit,
						Rationale: "over-engineering style nit",
					})
					continue
				}
				decisions = append(decisions, ReviseTriageDecision{
					IssueID:  iss.ID,
					Decision: ReviseTriageDecisionKeepBlocker,
				})
			}
			return ReviseTriageAssessment{Decisions: decisions}, nil
		},
	}

	workStep := func(commit bool) func(SessionLaunchRequest) harnessruntime.Opener {
		return func(SessionLaunchRequest) harnessruntime.Opener {
			return &convergenceOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				return &roundDisciplineSession{id: "work", cfg: cfg, onTurn: func(_ string, sc harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					if commit {
						commitConvergenceFile(t, gitAdapter.workDir, "pkg/a.go",
							"package pkg\n\nfunc A() int {\n\treturn 42\n}\n", "fix A")
					}
					invokeConvTool(t, sc, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
					return harnessruntime.TurnSummary{FinalContent: "done"}, nil
				}}, nil
			}}
		}
	}

	// QC Round 1: opens QC-001 (real) + QC-002 (pedantic -> downgraded by triage).
	qcR1 := func(SessionLaunchRequest) harnessruntime.Opener {
		return &convergenceOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &roundDisciplineSession{id: "qc-r1", cfg: cfg, onTurn: func(_ string, sc harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				assert.Contains(t, sc.ToolHandlers, session.ToolSofaQCUpdateIssueHint)
				out := invokeConvTool(t, sc, session.ToolSofaQCOpenIssues, map[string]any{
					"issues": []map[string]any{
						{
							"criterion":         "quality",
							"code":              "REAL_R1",
							"message":           "A returns wrong value",
							"path":              "pkg/a.go",
							"anchor_line":       4,
							"severity":          "blocker",
							"realistic_trigger": "caller calls A()",
							"repro_snippet":     "A() == 1",
							"repair_hint":       "Return 42. Regression test: assert A()==42.",
						},
						{
							"criterion":         "quality",
							"code":              "PEDANTIC_R1",
							"message":           "add doc comment",
							"path":              "pkg/b.go",
							"anchor_line":       3,
							"severity":          "blocker",
							"realistic_trigger": "reader reads code",
							"repro_snippet":     "missing comment",
							"repair_hint":       "Add comment. Regression test: lint passes.",
						},
					},
				})
				assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
				invokeConvTool(t, sc, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "revise", "summary": "r1 revise"})
				return harnessruntime.TurnSummary{FinalContent: "r1"}, nil
			}}, nil
		}}
	}

	// QC Round 2 (relRound=2, F=2): verifies Prior Triage Calibration Rulings in system prompt,
	// delta spans + quota in turn prompt, step cap 20, opens 1 in-delta blocker QC-003.
	qcR2 := func(SessionLaunchRequest) harnessruntime.Opener {
		return &convergenceOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &roundDisciplineSession{id: "qc-r2", cfg: cfg, onTurn: func(prompt string, sc harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				assert.Contains(t, sc.SystemPrompt, "Prior Triage Calibration Rulings")
				assert.Contains(t, sc.SystemPrompt, "PEDANTIC_R1")
				assert.Contains(t, prompt, "Remaining new `blocker` quota for this round: 2")
				assert.Contains(t, prompt, "`pkg/a.go`: lines 1-14")
				assertNonHostCap(t, sc, 20)
				out := invokeConvTool(t, sc, session.ToolSofaQCOpenIssues, map[string]any{
					"issues": []map[string]any{{
						"criterion":         "quality",
						"code":              "IN_DELTA_R2",
						"message":           "regression in A",
						"path":              "pkg/a.go",
						"anchor_line":       4,
						"severity":          "blocker",
						"realistic_trigger": "caller invokes A()",
						"repro_snippet":     "A() regression",
						"repair_hint":       "Fix regression. Regression test: test A().",
					}},
				})
				assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
				invokeConvTool(t, sc, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "revise", "summary": "r2 revise"})
				return harnessruntime.TurnSummary{FinalContent: "r2"}, nil
			}}, nil
		}}
	}

	// QC Round 3 (relRound=3 > F=2, FROZEN): verifies narrowed English prompt, no update_issue_hint,
	// restricted severity enum, scaled step cap 12 (2 open blockers), resolves QC-003, submits revise -> triage MUST be bypassed!
	qcR3 := func(SessionLaunchRequest) harnessruntime.Opener {
		return &convergenceOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &roundDisciplineSession{id: "qc-r3", cfg: cfg, onTurn: func(prompt string, sc harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				assert.NotContains(t, sc.ToolHandlers, session.ToolSofaQCUpdateIssueHint)
				assert.Contains(t, sc.SystemPrompt, "frozen verification round. ONLY run the locked ")
				assert.Contains(t, sc.SystemPrompt, "/qc-repros/* repros to verify whether existing open blockers are fixed")
				assert.NotContains(t, sc.SystemPrompt, "/.sofa/rw/qc-repros")
				assert.Contains(t, prompt, "frozen verification round. ONLY run the locked ")
				assert.Contains(t, prompt, "/qc-repros/* repros to verify whether existing open blockers are fixed")
				assert.NotContains(t, prompt, "/.sofa/rw/qc-repros")
				assert.Contains(t, sc.SystemPrompt, "do NOT resolve that blocker")
				for _, spec := range sc.HostTools {
					assert.NotEqual(t, session.ToolSofaQCUpdateIssueHint, spec.Name)
					if spec.Name == session.ToolSofaQCOpenIssues {
						assert.Contains(t, string(spec.ParametersJSONSchema), `"enum":["nit","suggestion"]`)
					}
				}
				assertNonHostCap(t, sc, 12)
				invokeConvTool(t, sc, session.ToolSofaQCResolveIssues, map[string]any{
					"ids":                 []string{"QC-003"},
					"resolution_evidence": "verified fixed",
				})
				invokeConvTool(t, sc, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "revise", "summary": "QC-001 still open"})
				return harnessruntime.TurnSummary{FinalContent: "r3"}, nil
			}}, nil
		}}
	}

	// QC Round 4 (relRound=4 > F=2, FROZEN): resolves QC-001 -> pass!
	qcR4 := func(SessionLaunchRequest) harnessruntime.Opener {
		return &convergenceOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &roundDisciplineSession{id: "qc-r4", cfg: cfg, onTurn: func(_ string, sc harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				invokeConvTool(t, sc, session.ToolSofaQCResolveIssues, map[string]any{
					"ids":                 []string{"QC-001"},
					"resolution_evidence": "verified fixed",
				})
				invokeConvTool(t, sc, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "all resolved"})
				return harnessruntime.TurnSummary{FinalContent: "r4"}, nil
			}}, nil
		}}
	}

	launcher := &roundDisciplineLauncher{
		openers: []func(SessionLaunchRequest) harnessruntime.Opener{
			workStep(false), qcR1,
			workStep(true), qcR2,
			workStep(false), qcR3,
			workStep(false), qcR4,
		},
	}

	r, err := NewWorkerRunner(WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      gitAdapter,
		BlobStore:       newConvBlobStore(t),
		SessionLauncher: launcher,
		ReviseTriage:    triageSpy,
	})
	require.NoError(t, err)

	outcome, runErr := r.Run(context.Background(), newConvergenceTestRequest(t, 4, 2, nil, nil))
	require.NoError(t, runErr)
	assert.Equal(t, StatusSucceeded, outcome.Status)
	// Triage ran in R1 (new blockers) and R2 (new in-delta blocker), and was BYPASSED in frozen R3!
	assert.Equal(t, 2, triageCalls)
}

func TestQCConvergence_Round2OutOfDeltaSilentlyDowngradedAllowsPass(t *testing.T) {
	originDir := filepath.Join(t.TempDir(), "origin")
	initConvergenceGitRepo(t, originDir, map[string]string{
		"pkg/a.go": "package pkg\n\nfunc A() int { return 1 }\n",
		"pkg/b.go": "package pkg\n\nfunc B() int { return 2 }\n",
	})

	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	gitAdapter := &convergenceGitAdapter{t: t, originDir: originDir}

	launcher := &roundDisciplineLauncher{
		openers: []func(SessionLaunchRequest) harnessruntime.Opener{
			// Work 1
			func(SessionLaunchRequest) harnessruntime.Opener {
				return &convergenceOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &roundDisciplineSession{id: "w1", cfg: cfg, onTurn: func(_ string, sc harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeConvTool(t, sc, session.ToolSofaCompleteWork, map[string]any{"summary": "w1"})
						return harnessruntime.TurnSummary{FinalContent: "w1"}, nil
					}}, nil
				}}
			},
			// QC R1: opens QC-001
			func(SessionLaunchRequest) harnessruntime.Opener {
				return &convergenceOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &roundDisciplineSession{id: "qc1", cfg: cfg, onTurn: func(_ string, sc harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeConvTool(t, sc, session.ToolSofaQCOpenIssues, map[string]any{
							"issues": []map[string]any{{
								"criterion":         "quality",
								"code":              "R1_BUG",
								"message":           "bug in A",
								"path":              "pkg/a.go",
								"anchor_line":       3,
								"severity":          "blocker",
								"realistic_trigger": "caller calls A()",
								"repro_snippet":     "A() != 2",
								"repair_hint":       "Return 2. Regression test: A()==2.",
							}},
						})
						invokeConvTool(t, sc, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "revise", "summary": "r1"})
						return harnessruntime.TurnSummary{FinalContent: "qc1"}, nil
					}}, nil
				}}
			},
			// Work 2: edits only pkg/a.go
			func(SessionLaunchRequest) harnessruntime.Opener {
				return &convergenceOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &roundDisciplineSession{id: "w2", cfg: cfg, onTurn: func(_ string, sc harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						commitConvergenceFile(t, gitAdapter.workDir, "pkg/a.go", "package pkg\n\nfunc A() int { return 2 }\n", "fix a")
						invokeConvTool(t, sc, session.ToolSofaCompleteWork, map[string]any{"summary": "w2"})
						return harnessruntime.TurnSummary{FinalContent: "w2"}, nil
					}}, nil
				}}
			},
			// QC R2: resolves QC-001, tries to open blocker on untouched pkg/b.go -> silently downgraded -> pass!
			func(SessionLaunchRequest) harnessruntime.Opener {
				return &convergenceOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &roundDisciplineSession{id: "qc2", cfg: cfg, onTurn: func(_ string, sc harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeConvTool(t, sc, session.ToolSofaQCResolveIssues, map[string]any{
							"ids":                 []string{"QC-001"},
							"resolution_evidence": "fixed",
						})
						out := invokeConvTool(t, sc, session.ToolSofaQCOpenIssues, map[string]any{
							"issues": []map[string]any{{
								"criterion":   "quality",
								"code":        "UNRELATED_B",
								"message":     "untouched file finding",
								"path":        "pkg/b.go",
								"anchor_line": 3,
								"severity":    "blocker",
							}},
						})
						assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
						assert.Contains(t, out.TextResultForLLM, `"auto_downgraded_reason":"outside_delta_diff"`)
						verdictOut := invokeConvTool(t, sc, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "0 open blockers"})
						assert.Contains(t, verdictOut.TextResultForLLM, `"accepted":true`)
						return harnessruntime.TurnSummary{FinalContent: "qc2"}, nil
					}}, nil
				}}
			},
		},
	}

	r, err := NewWorkerRunner(WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      gitAdapter,
		BlobStore:       newConvBlobStore(t),
		SessionLauncher: launcher,
		ReviseTriage: &roundDisciplineTriageSpy{
			onCalled: func(req ReviseTriageRequest) (ReviseTriageAssessment, error) {
				return ReviseTriageAssessment{
					Decisions: []ReviseTriageDecision{{IssueID: "QC-001", Decision: ReviseTriageDecisionKeepBlocker}},
				}, nil
			},
		},
	})
	require.NoError(t, err)

	outcome, runErr := r.Run(context.Background(), newConvergenceTestRequest(t, 4, 2, nil, nil))
	require.NoError(t, runErr)
	assert.Equal(t, StatusSucceeded, outcome.Status)
}

func TestQCConvergence_ScopeExpansionReopensIncrementalWindow(t *testing.T) {
	criteria := map[string]string{"quality": "Code must be correct"}
	seedLedger := func(t *testing.T) []byte {
		t.Helper()
		l, err := session.NewQCLedger(criteria)
		require.NoError(t, err)
		l.SetCurrentRound(2)
		l.ResetRoundForNewEpoch()
		snap, err := l.Snapshot()
		require.NoError(t, err)
		return snap
	}

	t.Run("normal epoch resume keeps FreezeBaselineRound unchanged (stays frozen)", func(t *testing.T) {
		cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: 2})
		require.NoError(t, err)
		require.NoError(t, cp.SaveQCLedgerSnapshot(context.Background(), 2, seedLedger(t)))
		r, err := NewWorkerRunner(WorkerRunnerDeps{
			ControlPlane: cp,
			GitAdapter:   &roundDisciplineGitAdapter{},
			BlobStore:    newConvBlobStore(t),
		})
		require.NoError(t, err)
		ledger, err := session.NewQCLedger(criteria)
		require.NoError(t, err)
		st := &runState{
			req:      newConvergenceTestRequest(t, 4, 2, nil, nil),
			qcLedger: ledger,
		}
		require.NoError(t, r.restoreQCLedgerSnapshot(context.Background(), st))
		assert.Equal(t, 0, st.qcLedger.FreezeBaselineRound())
		// Next round is effectiveRound=3 -> relRound=3 > F=2 (frozen).
		assert.Equal(t, 3, st.qcLedger.RelativeEffectiveRound(3))
	})

	t.Run("operator writable_paths grant advances FreezeBaselineRound to reopen incremental window", func(t *testing.T) {
		cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: 2})
		require.NoError(t, err)
		require.NoError(t, cp.SaveQCLedgerSnapshot(context.Background(), 2, seedLedger(t)))
		r, err := NewWorkerRunner(WorkerRunnerDeps{
			ControlPlane: cp,
			GitAdapter:   &roundDisciplineGitAdapter{},
			BlobStore:    newConvBlobStore(t),
		})
		require.NoError(t, err)
		ledger, err := session.NewQCLedger(criteria)
		require.NoError(t, err)
		st := &runState{
			req:      newConvergenceTestRequest(t, 4, 2, nil, []string{"pkg/newly_granted.go"}),
			qcLedger: ledger,
		}
		require.NoError(t, r.restoreQCLedgerSnapshot(context.Background(), st))
		assert.Equal(t, 1, st.qcLedger.FreezeBaselineRound())
		assert.Equal(t, 1, st.qcLedger.LastGrantedWritablePathsCount())
		// Next round is effectiveRound=3 -> relRound = 3 - 1 = 2 <= F=2 (incremental, not frozen!).
		assert.Equal(t, 2, st.qcLedger.RelativeEffectiveRound(3))
	})
}

func TestQCConvergence_UnfixedR1BlockerBypassesTriageInFrozenRoundsAndFails(t *testing.T) {
	originDir := filepath.Join(t.TempDir(), "origin")
	initConvergenceGitRepo(t, originDir, map[string]string{
		"pkg/a.go": "package pkg\n\nfunc A() int { return 1 }\n",
	})

	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	gitAdapter := &convergenceGitAdapter{t: t, originDir: originDir}

	triageCalls := 0
	triageSpy := &roundDisciplineTriageSpy{
		onCalled: func(req ReviseTriageRequest) (ReviseTriageAssessment, error) {
			triageCalls++
			return ReviseTriageAssessment{
				Decisions: []ReviseTriageDecision{{IssueID: "QC-001", Decision: ReviseTriageDecisionKeepBlocker}},
			}, nil
		},
	}

	workOpener := func(SessionLaunchRequest) harnessruntime.Opener {
		return &convergenceOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &roundDisciplineSession{id: "w", cfg: cfg, onTurn: func(_ string, sc harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				invokeConvTool(t, sc, session.ToolSofaCompleteWork, map[string]any{"summary": "attempted"})
				return harnessruntime.TurnSummary{FinalContent: "w"}, nil
			}}, nil
		}}
	}

	qcR1 := func(SessionLaunchRequest) harnessruntime.Opener {
		return &convergenceOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &roundDisciplineSession{id: "qc1", cfg: cfg, onTurn: func(_ string, sc harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				invokeConvTool(t, sc, session.ToolSofaQCOpenIssues, map[string]any{
					"issues": []map[string]any{{
						"criterion":         "quality",
						"code":              "STUBBORN_BUG",
						"message":           "still broken",
						"path":              "pkg/a.go",
						"anchor_line":       3,
						"severity":          "blocker",
						"realistic_trigger": "caller calls A()",
						"repro_snippet":     "A() == 1",
						"repair_hint":       "Fix A(). Regression test: assert A()==2.",
					}},
				})
				invokeConvTool(t, sc, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "revise", "summary": "r1"})
				return harnessruntime.TurnSummary{FinalContent: "qc1"}, nil
			}}, nil
		}}
	}

	qcFrozenRevise := func(SessionLaunchRequest) harnessruntime.Opener {
		return &convergenceOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &roundDisciplineSession{id: "qc-frozen", cfg: cfg, onTurn: func(_ string, sc harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
				assert.NotContains(t, sc.ToolHandlers, session.ToolSofaQCUpdateIssueHint)
				invokeConvTool(t, sc, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "revise", "summary": "still unfixed"})
				return harnessruntime.TurnSummary{FinalContent: "qc-frozen"}, nil
			}}, nil
		}}
	}

	// N=3, F=1 -> R1 normal, R2 frozen, R3 frozen -> deterministic FAILED.
	launcher := &roundDisciplineLauncher{
		openers: []func(SessionLaunchRequest) harnessruntime.Opener{
			workOpener, qcR1,
			workOpener, qcFrozenRevise,
			workOpener, qcFrozenRevise,
		},
	}

	r, err := NewWorkerRunner(WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      gitAdapter,
		BlobStore:       newConvBlobStore(t),
		SessionLauncher: launcher,
		ReviseTriage:    triageSpy,
	})
	require.NoError(t, err)

	outcome, runErr := r.Run(context.Background(), newConvergenceTestRequest(t, 3, 1, nil, nil))
	require.NoError(t, runErr)
	assert.Equal(t, StatusFailed, outcome.Status)
	assert.Equal(t, 1, triageCalls, "revise_triage must be bypassed in frozen rounds with no new blockers or hint updates")
}
