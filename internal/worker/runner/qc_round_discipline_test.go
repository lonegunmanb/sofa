package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestReviseTriage_OpenedInRoundProjectionAndRules(t *testing.T) {
	t.Parallel()

	prompt := BuildReviseTriagePrompt(ReviseTriagePromptInput{
		Round:             2,
		TaskGoal:          "Implement feature X",
		QCCriteria:        map[string]string{"correctness": "must work"},
		GatekeeperSummary: "PASS",
		Issues: []session.QCIssue{
			{
				ID:               "QC-001",
				OpenedRound:      1,
				HintUpdateCount:  2,
				Criterion:        "correctness",
				Code:             "R1_BUG",
				Message:          "round 1 finding",
				RealisticTrigger: "caller passes nil",
				ReproSnippet:     "F(nil)",
				RepairHint:       "Guard nil.",
			},
			{
				ID:               "QC-002",
				OpenedRound:      2,
				Criterion:        "correctness",
				Code:             "R2_NEW",
				Message:          "brand-new round 2 finding",
				RealisticTrigger: "rare edge",
				ReproSnippet:     "F(edge)",
				RepairHint:       "Handle edge.",
			},
			{
				ID:        "QC-003",
				Criterion: "correctness",
				Code:      "LEGACY",
				Message:   "legacy issue without opened_round",
			},
		},
	})

	// Rules must explicitly instruct revise_triage to use opened_in_round >= 2 and hint_update_count >= 1.
	assert.Contains(t, prompt, "`opened_in_round`")
	assert.Contains(t, prompt, "`opened_in_round >= 2`")
	assert.Contains(t, prompt, "`hint_update_count >= 1`")
	assert.Contains(t, prompt, "goalpost-moving")

	// Extract and parse <untrusted_qc_issues> JSON array to verify exact wire projection.
	start := strings.Index(prompt, "<untrusted_qc_issues>\n")
	require.GreaterOrEqual(t, start, 0)
	body := prompt[start+len("<untrusted_qc_issues>\n"):]
	end := strings.Index(body, "\n</untrusted_qc_issues>")
	require.GreaterOrEqual(t, end, 0)

	var decoded []map[string]any
	require.NoError(t, json.Unmarshal([]byte(body[:end]), &decoded))
	require.Len(t, decoded, 3)

	assert.Equal(t, float64(1), decoded[0]["opened_in_round"])
	assert.Equal(t, float64(2), decoded[0]["hint_update_count"])
	assert.Equal(t, float64(2), decoded[1]["opened_in_round"])
	assert.NotContains(t, decoded[1], "hint_update_count", "zero HintUpdateCount must be omitted via omitempty")
	assert.NotContains(t, decoded[2], "opened_in_round", "zero OpenedRound must be omitted via omitempty")
	assert.NotContains(t, decoded[2], "hint_update_count", "zero HintUpdateCount must be omitted via omitempty")
}

func TestBuildQCPromptWithPrevSHA_ScopedVerificationMandate(t *testing.T) {
	t.Parallel()

	const prevSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	criteria := map[string]string{"correctness": "Code compiles and passes unit tests."}
	ledger, err := session.NewQCLedger(criteria)
	require.NoError(t, err)
	ledger.SetCurrentRound(1)
	_, err = ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "correctness",
		Code:             "NIL_BUG",
		Message:          "nil deref",
		Severity:         session.QCSeverityBlocker,
		RealisticTrigger: "caller passes nil",
		ReproSnippet:     "Handle(nil)",
		RepairHint:       "Guard nil. Regression test: call Handle(nil).",
		ReproFile:        "r1_nil_test.go",
	}})
	require.NoError(t, err)

	t.Run("round 1 without prevSHA uses exhaustive single-pass scan", func(t *testing.T) {
		prompt := buildQCPromptWithPrevSHALayout(nil, "", 1, criteria, ledger, "", testContainerPromptLayout())
		assert.Contains(t, prompt, "Round 1 Audit Discipline (Exhaustive Single-Pass Scan):")
		assert.NotContains(t, prompt, "git diff ")
	})

	t.Run("round 1 WITH valid prevSHA (resumed epoch) activates scoped verification and git diff", func(t *testing.T) {
		prompt := buildQCPromptWithPrevSHALayout(nil, "", 1, criteria, ledger, prevSHA, testContainerPromptLayout())
		assert.Contains(t, prompt, "Round 2+ Audit Discipline (Convergence & Regression Verification):")
		assert.Contains(t, prompt, "`git diff "+prevSHA+"..HEAD`")
		assert.Contains(t, prompt, "repro_file: r1_nil_test.go")
		assert.Contains(t, prompt, "sofa_qc_resolve_issues")
		assert.Contains(t, prompt, "never swap `repro_file` on an existing `issue_id`")
		assert.Contains(t, prompt, "Do NOT re-audit unchanged pre-existing code")
		assert.Contains(t, prompt, "opened_in_round")
		assert.Contains(t, prompt, session.ToolSofaQCUpdateIssueHint)
		assert.NotContains(t, prompt, "Round 1 Audit Discipline (Exhaustive Single-Pass Scan):")
	})

	t.Run("round 2 with valid prevSHA renders scoped verification mandate", func(t *testing.T) {
		prompt := buildQCPromptWithPrevSHALayout(nil, "", 2, criteria, ledger, prevSHA, testContainerPromptLayout())
		assert.Contains(t, prompt, "`git diff "+prevSHA+"..HEAD`")
		assert.Contains(t, prompt, "repro_file: r1_nil_test.go")
		assert.Contains(t, prompt, "sofa_qc_open_issues")
		assert.Contains(t, prompt, "/.sofa/qc-repros/")
	})

	t.Run("malformed prevSHA is never interpolated into git diff", func(t *testing.T) {
		malicious := "--evil; rm -rf /"
		prompt := buildQCPromptWithPrevSHALayout(nil, "", 2, criteria, ledger, malicious, testContainerPromptLayout())
		assert.NotContains(t, prompt, malicious)
		assert.Contains(t, prompt, "the latest incremental rework diff")

		// Round 1 with malformed prevSHA stays in Round 1 mode rather than trusting garbage.
		r1Prompt := buildQCPromptWithPrevSHALayout(nil, "", 1, criteria, ledger, malicious, testContainerPromptLayout())
		assert.NotContains(t, r1Prompt, malicious)
		assert.Contains(t, r1Prompt, "Round 1 Audit Discipline (Exhaustive Single-Pass Scan):")
	})
}

type roundDisciplineGitAdapter struct {
	git.Adapter
	headSHAs []string
	headIdx  int
}

func (g *roundDisciplineGitAdapter) ResolveBranchSHA(context.Context, string, string, git.AuthConfig) (string, error) {
	return "1111111111111111111111111111111111111111", nil
}
func (g *roundDisciplineGitAdapter) PrepareWorkspace(_ context.Context, _, _, _, destDir string, _ git.AuthConfig) error {
	return os.MkdirAll(destDir, 0o755)
}
func (g *roundDisciplineGitAdapter) StatusPaths(context.Context, string) ([]git.ChangedPath, error) {
	return nil, nil
}
func (g *roundDisciplineGitAdapter) CommitAllAndPush(context.Context, string, string, string, string, git.AuthConfig) (string, bool, error) {
	return "3333333333333333333333333333333333333333", false, nil
}
func (g *roundDisciplineGitAdapter) SquashCommitsSinceBase(_ context.Context, _ string, _ string, finalSHA string, _ string) (string, bool, error) {
	return finalSHA, true, nil
}
func (g *roundDisciplineGitAdapter) PushCommit(context.Context, string, string, string, string, string, git.AuthConfig) error {
	return nil
}
func (g *roundDisciplineGitAdapter) FetchCheckpointBranch(context.Context, string, string, string, git.AuthConfig) (string, error) {
	return "", nil
}
func (g *roundDisciplineGitAdapter) CheckoutCommit(context.Context, string, string) error {
	return nil
}
func (g *roundDisciplineGitAdapter) HeadSHA(context.Context, string) (string, error) {
	if len(g.headSHAs) == 0 {
		return "2222222222222222222222222222222222222222", nil
	}
	idx := g.headIdx
	if idx >= len(g.headSHAs) {
		idx = len(g.headSHAs) - 1
	}
	g.headIdx++
	return g.headSHAs[idx], nil
}
func (g *roundDisciplineGitAdapter) RevertPaths(context.Context, string, []string) error { return nil }
func (g *roundDisciplineGitAdapter) BranchContainsSHA(_ context.Context, _, branch, sha string, _ git.AuthConfig) (string, bool, error) {
	if strings.HasPrefix(branch, "sofa/ckpt/") {
		return sha, true, nil
	}
	return "", false, nil
}
func (g *roundDisciplineGitAdapter) EnsureSofaExclude(context.Context, string) error { return nil }
func (g *roundDisciplineGitAdapter) CloneShallowSnapshot(_ context.Context, _, destDir string) error {
	return os.MkdirAll(destDir, 0o755)
}
func (g *roundDisciplineGitAdapter) SyncWorktreeChanges(context.Context, string, string) error {
	return nil
}

type roundDisciplineLauncher struct {
	openers []func(SessionLaunchRequest) harnessruntime.Opener
	idx     int
}

func (l *roundDisciplineLauncher) Launch(_ context.Context, req SessionLaunchRequest) (SessionHandle, error) {
	if l.idx >= len(l.openers) {
		return nil, context.DeadlineExceeded
	}
	op := l.openers[l.idx](req)
	l.idx++
	return &roundDisciplineHandle{opener: op}, nil
}

type roundDisciplineHandle struct{ opener harnessruntime.Opener }

func (h *roundDisciplineHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *roundDisciplineHandle) ContainerID() string           { return "" }
func (h *roundDisciplineHandle) Close() error                  { return nil }

type roundDisciplineOpener struct {
	onOpen func(harnessruntime.SessionConfig) (harnessruntime.Session, error)
}

func (o *roundDisciplineOpener) Capabilities(context.Context) (harnessruntime.Capabilities, error) {
	return harnessruntime.Capabilities{ProtocolVersion: 2, BuiltinTools: []harnessruntime.BuiltinToolSpec{{Name: "bash"}}}, nil
}
func (o *roundDisciplineOpener) Open(_ context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	return o.onOpen(cfg)
}

type roundDisciplineSession struct {
	id     string
	cfg    harnessruntime.SessionConfig
	onTurn func(string, harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error)
}

func (s *roundDisciplineSession) ID() string { return s.id }
func (s *roundDisciplineSession) Capabilities() harnessruntime.Capabilities {
	return harnessruntime.Capabilities{ProtocolVersion: 2, BuiltinTools: []harnessruntime.BuiltinToolSpec{{Name: "bash"}}}
}
func (s *roundDisciplineSession) RunTurn(_ context.Context, prompt string, _ func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
	return s.onTurn(prompt, s.cfg)
}
func (s *roundDisciplineSession) ReadMCPResource(context.Context, string, string) ([]harnessruntime.MCPResourceContent, error) {
	return nil, nil
}
func (s *roundDisciplineSession) Resume(context.Context) error { return nil }
func (s *roundDisciplineSession) Flush(context.Context) error  { return nil }
func (s *roundDisciplineSession) Abort(context.Context) error  { return nil }
func (s *roundDisciplineSession) Close(context.Context) error  { return nil }

type roundDisciplineTriageSpy struct {
	mu       []ReviseTriageRequest
	onCalled func(ReviseTriageRequest) (ReviseTriageAssessment, error)
}

func (s *roundDisciplineTriageSpy) Complete(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
	s.mu = append(s.mu, req)
	return s.onCalled(req)
}

// TestQCRoundDiscipline_RunnerIntegration_Adversarial exercises all 5 mechanical adversarial
// probes end-to-end across WorkerRunner, QCLedger, and revise_triage:
//   - Probe 1 (Sibling entrypoints): Multi-round Work -> QC R1 -> Work -> QC R2 verifies fresh QC
//     session on Round 2 (empty ResumeSessionID/SessionID) while Work still resumes its session.
//   - Probe 2 (Key-space & epoch boundary): Resumed Epoch 2 Round 1 with ResetQCRounds=true
//     retains prevQCRoundSHA from Epoch 1 and stamps cumulative opened_in_round=5 for new issues.
//   - Probe 3 (Independent oracle & persistence survival): ControlPlane QCLedger snapshot persists
//     last_audited_sha and prior_audit_rounds across epoch restart and feeds them into Round 2+ QC
//     prompt and revise_triage.
//   - Probe 4 (Fault-rollback purity): Rejected repro_file swap in Round 2 leaves QC-001's locked
//     repro_file intact and does not corrupt the ledger before resolution.
//   - Probe 5 (Zero-bypass production assembly): Uses real NewWorkerRunner, LocalNodeControlPlane,
//     FSStore, and real host qc-repros files validated through os.OpenRoot.
func TestQCRoundDiscipline_RunnerIntegration_Adversarial(t *testing.T) {
	const (
		shaRound1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		shaRound2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		validHint = "Closure: handle nil. Fix: check req == nil. Regression test: call Handle(nil) and assert error."
	)

	t.Run("Probe1_3_4_5_FreshQCSessionPrevRoundSHAAndReproLock", func(t *testing.T) {
		ctx := context.Background()
		tempRoot := t.TempDir()
		cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{
			InitialEpoch:        1,
			OwnerNode:           "worker.impl",
			CheckpointStatePath: filepath.Join(tempRoot, "cp.json"),
		})
		require.NoError(t, err)
		blobStore, err := blob.NewLocalStore(filepath.Join(tempRoot, "blobs"))
		require.NoError(t, err)
		artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
		fakeGit := &roundDisciplineGitAdapter{headSHAs: []string{shaRound1, shaRound2}}

		var (
			qcConfigs []harnessruntime.SessionConfig
			qcPrompts []string
			swapOut   harnessruntime.ToolOutput
		)
		invokeTool := func(t *testing.T, cfg harnessruntime.SessionConfig, name string, payload map[string]any) harnessruntime.ToolOutput {
			t.Helper()
			raw, err := json.Marshal(payload)
			require.NoError(t, err)
			out, err := cfg.ToolHandlers[name](ctx, harnessruntime.ToolInvocation{ToolCallID: "tc-" + name, ToolName: name, ArgumentsJSON: raw})
			require.NoError(t, err)
			return out
		}

		launcher := &roundDisciplineLauncher{
			openers: []func(SessionLaunchRequest) harnessruntime.Opener{
				// 1. Work attempt 1
				func(SessionLaunchRequest) harnessruntime.Opener {
					return &roundDisciplineOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						return &roundDisciplineSession{
							id: "work-1", cfg: cfg,
							onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								out := invokeTool(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "initial impl"})
								assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
								return harnessruntime.TurnSummary{FinalContent: "done"}, nil
							},
						}, nil
					}}
				},
				// 2. QC Round 1: writes r1_bug_test.go, opens QC-001 with repro_file, submits revise.
				func(req SessionLaunchRequest) harnessruntime.Opener {
					return &roundDisciplineOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						qcConfigs = append(qcConfigs, cfg)
						return &roundDisciplineSession{
							id: "qc-sess-r1", cfg: cfg,
							onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								qcPrompts = append(qcPrompts, prompt)
								reprosDir := ""
								for _, mount := range req.MountLayout.ExtraMounts {
									if mount.Target == ContainerQCReprosDir {
										reprosDir = mount.Source
									}
								}
								require.NotEmpty(t, reprosDir)
								require.NoError(t, os.WriteFile(filepath.Join(reprosDir, "r1_bug_test.go"), []byte("package p\n"), 0o644))
								require.NoError(t, os.WriteFile(filepath.Join(reprosDir, "r2_swap_test.go"), []byte("package p\n"), 0o644))
								out := invokeTool(t, cfg, session.ToolSofaQCOpenIssues, map[string]any{
									"issues": []map[string]any{{
										"criterion":         "correctness",
										"code":              "NIL_BUG",
										"message":           "nil deref",
										"severity":          "blocker",
										"realistic_trigger": "caller passes nil",
										"repro_snippet":     "Handle(nil)",
										"repair_hint":       validHint,
										"repro_file":        "r1_bug_test.go",
									}},
								})
								assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
								out = invokeTool(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
									"decision": "revise",
									"summary":  "fix nil deref",
								})
								assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
								return harnessruntime.TurnSummary{FinalContent: "revise"}, nil
							},
						}, nil
					}}
				},
				// 3. Work attempt 2
				func(SessionLaunchRequest) harnessruntime.Opener {
					return &roundDisciplineOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						return &roundDisciplineSession{
							id: "work-1", cfg: cfg,
							onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								out := invokeTool(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "fixed nil deref"})
								assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
								return harnessruntime.TurnSummary{FinalContent: "done"}, nil
							},
						}, nil
					}}
				},
				// 4. QC Round 2: fresh session, tries illegal repro_file swap (rejected), then resolves QC-001 & passes.
				func(SessionLaunchRequest) harnessruntime.Opener {
					return &roundDisciplineOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						qcConfigs = append(qcConfigs, cfg)
						return &roundDisciplineSession{
							id: "qc-sess-r2", cfg: cfg,
							onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								qcPrompts = append(qcPrompts, prompt)
								swapOut = invokeTool(t, cfg, session.ToolSofaQCUpdateIssueHint, map[string]any{
									"issue_id":    "QC-001",
									"repair_hint": validHint,
									"repro_file":  "r2_swap_test.go",
								})
								out := invokeTool(t, cfg, session.ToolSofaQCResolveIssues, map[string]any{
									"ids":                 []string{"QC-001"},
									"resolution_evidence": "r1_bug_test.go now passes",
								})
								assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
								out = invokeTool(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
									"decision": "pass",
									"summary":  "verified fix",
								})
								assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
								return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
							},
						}, nil
					}}
				},
			},
		}

		r, err := NewWorkerRunner(WorkerRunnerDeps{
			ControlPlane:    cp,
			GitAdapter:      fakeGit,
			BlobStore:       blobStore,
			ArtifactSvc:     artSvc,
			SandboxEngine:   &sandboxruntime.HostEngine{},
			SessionLauncher: launcher,
		})
		require.NoError(t, err)

		outcome, err := r.Run(ctx, NodeExecutionRequest{
			RunID:       "run-disc-1",
			NodeAddr:    "worker.impl",
			Epoch:       1,
			RepoURL:     "https://example.invalid/repo.git",
			BasedSource: "main",
			TempRoot:    tempRoot,
			Sandboxes: map[string]sandboxspec.SandboxConfig{
				"sandbox.local": {Runtime: sandboxspec.HostRuntime},
			},
			Harnesses: map[string]harnessspec.HarnessConfig{
				"harness.h": {Name: "copilot"},
			},
			Worker: workerspec.Config{
				Sandbox:      cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("sandbox.local")}),
				Harness:      cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("harness.h")}),
				Model:        "gpt-5",
				SystemPrompt: cty.StringVal("sys"),
				Prompt:       cty.StringVal("implement"),
				QC: &workerspec.QCConfig{
					Criteria:    cty.MapVal(map[string]cty.Value{"correctness": cty.StringVal("must pass")}),
					MaxQCRounds: 3,
				},
			},
		})
		require.NoError(t, err)
		require.Equal(t, StatusSucceeded, outcome.Status)

		// Probe 1: Round 2 QC MUST start a fresh session (no ResumeSessionID / SessionID from Round 1).
		require.Len(t, qcConfigs, 2)
		assert.Empty(t, qcConfigs[0].ResumeSessionID)
		assert.Empty(t, qcConfigs[1].ResumeSessionID, "Round 2 QC must not resume Round 1 QC session")
		assert.Empty(t, qcConfigs[1].SessionID, "Round 2 QC must not reuse Round 1 QC session ID")

		// Probe 3: Round 1 prompt uses Round 1 scan; Round 2 prompt includes git diff <shaRound1>..HEAD.
		require.Len(t, qcPrompts, 2)
		assert.Contains(t, qcPrompts[0], "Round 1 Audit Discipline (Exhaustive Single-Pass Scan):")
		assert.Contains(t, qcPrompts[1], "`git diff "+shaRound1+"..HEAD`")
		assert.Contains(t, qcPrompts[1], "repro_file: r1_bug_test.go")

		// Probe 4: Swapping repro_file in Round 2 was rejected at the tool seam.
		assert.Contains(t, swapOut.TextResultForLLM, `"accepted":false`)
		assert.Contains(t, swapOut.TextResultForLLM, "locked")

		// Probe 3: Persisted QCLedger snapshot records shaRound2 as LastAuditedSHA.
		snapBytes, err := cp.LoadQCLedgerSnapshot(ctx)
		require.NoError(t, err)
		var restored session.QCLedger
		require.NoError(t, restored.Restore(snapBytes))
		assert.Equal(t, shaRound2, restored.LastAuditedSHA())
	})

	t.Run("Probe2_ResumedEpochStaysScopedAndStampsCumulativeOpenedInRound", func(t *testing.T) {
		ctx := context.Background()
		tempRoot := t.TempDir()
		cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{
			InitialEpoch:        2,
			OwnerNode:           "worker.impl",
			CheckpointStatePath: filepath.Join(tempRoot, "cp.json"),
		})
		require.NoError(t, err)

		// Seed Epoch 1 ledger snapshot after 4 QC rounds ending at shaRound1.
		seedLedger, err := session.NewQCLedger(map[string]string{"correctness": "must pass"})
		require.NoError(t, err)
		seedLedger.SetCurrentRound(4)
		seedLedger.SetLastAuditedSHA(shaRound1)
		seedSnap, err := seedLedger.Snapshot()
		require.NoError(t, err)
		require.NoError(t, cp.SaveQCLedgerSnapshot(ctx, 2, seedSnap))

		blobStore, err := blob.NewLocalStore(filepath.Join(tempRoot, "blobs"))
		require.NoError(t, err)
		artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
		fakeGit := &roundDisciplineGitAdapter{headSHAs: []string{shaRound2}}

		var (
			capturedQCPrompt string
			triageCaptured   ReviseTriageRequest
		)
		triageSpy := &roundDisciplineTriageSpy{
			onCalled: func(req ReviseTriageRequest) (ReviseTriageAssessment, error) {
				triageCaptured = req
				return ReviseTriageAssessment{
					Decisions: []ReviseTriageDecision{{
						IssueID:   "QC-001",
						Decision:  ReviseTriageDecisionDowngradeToNit,
						Rationale: "goalpost-moving on untouched code in resumed epoch",
					}},
				}, nil
			},
		}

		invokeTool := func(t *testing.T, cfg harnessruntime.SessionConfig, name string, payload map[string]any) harnessruntime.ToolOutput {
			t.Helper()
			raw, err := json.Marshal(payload)
			require.NoError(t, err)
			out, err := cfg.ToolHandlers[name](ctx, harnessruntime.ToolInvocation{ToolCallID: "tc-" + name, ToolName: name, ArgumentsJSON: raw})
			require.NoError(t, err)
			return out
		}

		launcher := &roundDisciplineLauncher{
			openers: []func(SessionLaunchRequest) harnessruntime.Opener{
				func(SessionLaunchRequest) harnessruntime.Opener {
					return &roundDisciplineOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						return &roundDisciplineSession{
							id: "work-e2", cfg: cfg,
							onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								out := invokeTool(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "resumed fix"})
								assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
								return harnessruntime.TurnSummary{FinalContent: "done"}, nil
							},
						}, nil
					}}
				},
				func(SessionLaunchRequest) harnessruntime.Opener {
					return &roundDisciplineOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						return &roundDisciplineSession{
							id: "qc-e2-r1", cfg: cfg,
							onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								capturedQCPrompt = prompt
								out := invokeTool(t, cfg, session.ToolSofaQCOpenIssues, map[string]any{
									"issues": []map[string]any{{
										"criterion":         "correctness",
										"code":              "LATE_EDGE",
										"message":           "new edge case in resumed epoch",
										"severity":          "blocker",
										"realistic_trigger": "caller path",
										"repro_snippet":     "Edge()",
										"repair_hint":       validHint,
									}},
								})
								assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
								out = invokeTool(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
									"decision": "revise",
									"summary":  "new edge case",
								})
								assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
								return harnessruntime.TurnSummary{FinalContent: "revise"}, nil
							},
						}, nil
					}}
				},
			},
		}

		r, err := NewWorkerRunner(WorkerRunnerDeps{
			ControlPlane:    cp,
			GitAdapter:      fakeGit,
			BlobStore:       blobStore,
			ArtifactSvc:     artSvc,
			SandboxEngine:   &sandboxruntime.HostEngine{},
			SessionLauncher: launcher,
			ReviseTriage:    triageSpy,
		})
		require.NoError(t, err)

		outcome, err := r.Run(ctx, NodeExecutionRequest{
			RunID:                     "run-disc-2",
			NodeAddr:                  "worker.impl",
			Epoch:                     2,
			RepoURL:                   "https://example.invalid/repo.git",
			BasedSource:               "main",
			TempRoot:                  tempRoot,
			ResumeInheritedCheckpoint: true,
			ResetQCRounds:             true,
			Sandboxes: map[string]sandboxspec.SandboxConfig{
				"sandbox.local": {Runtime: sandboxspec.HostRuntime},
			},
			Harnesses: map[string]harnessspec.HarnessConfig{
				"harness.h": {Name: "copilot"},
			},
			ModelProviders: map[string]provider.Config{
				"model_provider.qc": {Type: provider.TypeOpenAI, Endpoint: "https://example.invalid/v1"},
			},
			Worker: workerspec.Config{
				Sandbox:      cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("sandbox.local")}),
				Harness:      cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("harness.h")}),
				Model:        "gpt-5",
				SystemPrompt: cty.StringVal("sys"),
				Prompt:       cty.StringVal("implement"),
				QC: &workerspec.QCConfig{
					Criteria:    cty.MapVal(map[string]cty.Value{"correctness": cty.StringVal("must pass")}),
					MaxQCRounds: 6,
					ReviseTriage: &workerspec.QCReviseTriageSpec{
						ModelProvider:    cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("model_provider.qc")}),
						ModelProviderSet: true,
						Model:            "gpt-5",
					},
				},
			},
		})
		require.NoError(t, err)
		require.Equal(t, StatusSucceeded, outcome.Status)

		// Epoch 2 Round 1 MUST stay in Scoped Verification + git diff <shaRound1>..HEAD mode.
		assert.Contains(t, capturedQCPrompt, "Round 2+ Audit Discipline (Convergence & Regression Verification):")
		assert.Contains(t, capturedQCPrompt, "`git diff "+shaRound1+"..HEAD`")
		assert.NotContains(t, capturedQCPrompt, "Round 1 Audit Discipline (Exhaustive Single-Pass Scan):")

		// Revise triage MUST see cumulative Round=5 and opened_in_round=5.
		assert.Equal(t, 5, triageCaptured.Input.Round)
		require.Len(t, triageCaptured.Input.Issues, 1)
		assert.Equal(t, 5, triageCaptured.Input.Issues[0].OpenedRound)
		triagePrompt := BuildReviseTriagePrompt(triageCaptured.Input)
		assert.Contains(t, triagePrompt, `"opened_in_round":5`)
	})
}
