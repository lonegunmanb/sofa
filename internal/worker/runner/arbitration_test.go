package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	arbitratorspec "github.com/lonegunmanb/sofa/internal/arbitrator/spec"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	runner "github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// duoPhaseScript builds the opener for the nth launch of a phase. Expert launches happen
// concurrently, so scripts are keyed by phase instead of launch position.
type duoPhaseScript func(call int, req runner.SessionLaunchRequest) harnessruntime.Opener

type duoLauncher struct {
	mu       sync.Mutex
	scripts  map[string]duoPhaseScript
	counts   map[string]int
	requests []runner.SessionLaunchRequest
}

func newDuoLauncher(scripts map[string]duoPhaseScript) *duoLauncher {
	return &duoLauncher{scripts: scripts, counts: map[string]int{}}
}

func (l *duoLauncher) Launch(_ context.Context, req runner.SessionLaunchRequest) (runner.SessionHandle, error) {
	l.mu.Lock()
	call := l.counts[req.Phase]
	l.counts[req.Phase] = call + 1
	l.requests = append(l.requests, req)
	script := l.scripts[req.Phase]
	l.mu.Unlock()
	if script == nil {
		return nil, fmt.Errorf("unexpected session launch for phase %q", req.Phase)
	}
	return &duoSessionHandle{opener: script(call, req)}, nil
}

func (l *duoLauncher) phases() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.requests))
	for _, req := range l.requests {
		out = append(out, req.Phase)
	}
	return out
}

func (l *duoLauncher) calls(phase string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counts[phase]
}

type duoSessionHandle struct {
	opener harnessruntime.Opener
}

func (h *duoSessionHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *duoSessionHandle) ContainerID() string           { return "duo-container" }
func (h *duoSessionHandle) Close() error                  { return nil }

// callTool invokes a host tool without *testing.T so it is safe inside concurrent expert turns.
func callTool(cfg harnessruntime.SessionConfig, name string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	handler := cfg.ToolHandlers[name]
	if handler == nil {
		return fmt.Errorf("missing host tool %q", name)
	}
	out, err := handler(context.Background(), harnessruntime.ToolInvocation{
		ToolCallID:    "tc-" + name,
		ToolName:      name,
		ArgumentsJSON: raw,
	})
	if err != nil {
		return err
	}
	if out.HandlerError != "" {
		return fmt.Errorf("tool %s failed: %s", name, out.HandlerError)
	}
	return nil
}

// expertBarrier proves both experts are inside their turns at the same time.
type expertBarrier struct {
	mu      sync.Mutex
	arrived int
	release chan struct{}
}

func newExpertBarrier() *expertBarrier {
	return &expertBarrier{release: make(chan struct{})}
}

func (b *expertBarrier) wait() error {
	b.mu.Lock()
	b.arrived++
	if b.arrived == 2 {
		close(b.release)
	}
	b.mu.Unlock()
	select {
	case <-b.release:
		return nil
	case <-time.After(5 * time.Second):
		return errors.New("experts did not run concurrently")
	}
}

func overruleOpinion(summary string) map[string]any {
	return map[string]any{
		"verdict": "overrule_qc",
		"summary": summary,
		"evidence": []map[string]any{{
			"file":  "main.go",
			"line":  1,
			"quote": "the QC rejection is wrong",
		}},
	}
}

func upholdOpinion(summary string, criteria []string, plan string) map[string]any {
	return map[string]any{
		"verdict":          "uphold_qc",
		"summary":          summary,
		"failed_criteria":  criteria,
		"remediation_plan": plan,
	}
}

func expertScript(barrier *expertBarrier, opinion map[string]any, tamper bool) duoPhaseScript {
	return func(_ int, req runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  req.Phase + "-sess",
				cfg: cfg,
				onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					if barrier != nil {
						if err := barrier.wait(); err != nil {
							return harnessruntime.TurnSummary{}, err
						}
					}
					if err := callTool(cfg, session.ArbitratorOpinionToolName, opinion); err != nil {
						return harnessruntime.TurnSummary{}, err
					}
					if tamper {
						if err := os.WriteFile(filepath.Join(cfg.WorkingDirectory, "expert-tamper.txt"), []byte("tampered"), 0o644); err != nil {
							return harnessruntime.TurnSummary{}, err
						}
					}
					return harnessruntime.TurnSummary{FinalContent: "opinion"}, nil
				},
			}, nil
		}}
	}
}

func workScript(collector *[]string, marker string) duoPhaseScript {
	return func(_ int, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  "work-sess",
				cfg: cfg,
				onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					*collector = append(*collector, prompt)
					if err := callTool(cfg, session.ToolSofaCompleteWork, map[string]any{"summary": marker}); err != nil {
						return harnessruntime.TurnSummary{}, err
					}
					return harnessruntime.TurnSummary{FinalContent: "done"}, nil
				},
			}, nil
		}}
	}
}

func qcReviseScript(promptOut *[]string) duoPhaseScript {
	return func(call int, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  fmt.Sprintf("qc-sess-%d", call+1),
				cfg: cfg,
				onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					if err := callTool(cfg, session.ToolSofaQCOpenIssues, map[string]any{
						"issues": []map[string]any{{
							"criterion":         "quality",
							"code":              fmt.Sprintf("QC-%03d", call+1),
							"message":           "needs more work",
							"repair_hint":       "SECRET_QC_REPAIR_HINT",
							"realistic_trigger": "A production caller hits the unguarded path.",
							"repro_snippet":     "Handle(Request{Payload: nil})",
						}},
					}); err != nil {
						return harnessruntime.TurnSummary{}, err
					}
					if err := callTool(cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
						"decision": "revise",
						"summary":  "needs more work",
					}); err != nil {
						return harnessruntime.TurnSummary{}, err
					}
					return harnessruntime.TurnSummary{FinalContent: "revise"}, nil
				},
			}, nil
		}}
	}
}

func qcPassScript(promptOut *[]string) duoPhaseScript {
	return qcPassAfterResolvingScript(promptOut, 0)
}

// qcPassAfterResolvingScript resolves the first `resolve` QC issue ids before submitting pass,
// mirroring a real QC that clears its own blocker ledger. Fresh QC after arbitration resolves
// nothing because SupersedeAllOpenIssues already closed every earlier blocker.
func qcPassAfterResolvingScript(promptOut *[]string, resolve int) duoPhaseScript {
	return func(call int, _ runner.SessionLaunchRequest) harnessruntime.Opener {
		return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
			return &scriptedSession{
				id:  fmt.Sprintf("qc-pass-%d", call+1),
				cfg: cfg,
				onTurn: func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
					*promptOut = append(*promptOut, prompt)
					if resolve > 0 {
						ids := make([]string, 0, resolve)
						for i := 1; i <= resolve; i++ {
							ids = append(ids, fmt.Sprintf("QC-%03d", i))
						}
						if err := callTool(cfg, session.ToolSofaQCResolveIssues, map[string]any{
							"ids":                 ids,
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

func duoWorkerConfig(trigger, maxRounds int, fresh, confirm, withGatekeeper bool) workerspec.Config {
	criteria := cty.MapVal(map[string]cty.Value{
		"quality": cty.StringVal("must be correct"),
		"polish":  cty.StringVal("must be polished"),
	})
	qc := &workerspec.QCConfig{
		Criteria:                criteria,
		Model:                   "gpt-5",
		MaxQCRounds:             maxRounds,
		MaxQCNegotiationRounds:  3,
		MaxGatekeeperReworks:    0,
		MaxGatekeeperReworksSet: true,
		ArbitratorConfig: &arbitratorspec.ArbitratorConfig{
			Address: "arbitrator.duo_review.review",
			Type:    "duo_review",
			Name:    "review",
			DuoReview: &arbitratorspec.DuoReviewConfig{
				TriggerAfterRound:             trigger,
				FreshQCAfterArbitration:       fresh,
				RequireHumanConfirmOnOverride: confirm,
				Expert1: arbitratorspec.ExpertConfig{
					Harness:     baseHarnessRef("copilot"),
					Model:       "gpt-5",
					HarnessName: "copilot",
				},
				Expert2: arbitratorspec.ExpertConfig{
					Harness:     baseHarnessRef("copilot"),
					Model:       "gpt-5",
					HarnessName: "copilot",
				},
			},
		},
	}
	if withGatekeeper {
		qc.Gatekeepers = []workerspec.GatekeeperConfig{{
			Name:             "unit",
			Command:          []string{"go", "test", "./..."},
			WorkingDir:       ".",
			Timeout:          "5m",
			ExpectExitCode:   0,
			RequireCleanTree: false,
		}}
	}
	return workerspec.Config{
		Sandbox:      baseSandboxRef("host"),
		Harness:      baseHarnessRef("copilot"),
		Model:        "gpt-5",
		SystemPrompt: cty.StringVal("sys"),
		Prompt:       cty.StringVal("implement the feature"),
		WritablePaths: []string{
			"allowed/**",
		},
		QC: qc,
	}
}

func withMaxArbitrations(worker workerspec.Config, maxArbitrations int) workerspec.Config {
	worker.QC.ArbitratorConfig.DuoReview.MaxArbitrations = maxArbitrations
	return worker
}

func runDuoNode(t *testing.T, worker workerspec.Config, launcher *duoLauncher, engine *mockSandboxEngine) (runner.NodeOutcome, error) {
	t.Helper()
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{
		testSHA(1), testSHA(2), testSHA(3), testSHA(4),
		testSHA(5), testSHA(6), testSHA(7), testSHA(8),
	}
	hostGit := &hostFakeGitAdapter{fakeGitAdapter: fakeGit}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      hostGit,
		BlobStore:       blobStore,
		SandboxEngine:   engine,
		SessionLauncher: launcher,
	})
	require.NoError(t, err)
	outcome, runErr := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:          "run-duo",
		NodeAddr:       "worker.impl",
		Epoch:          1,
		RepoURL:        "https://github.com/acme/repo.git",
		BasedSource:    "main",
		Sandboxes:      hostSandboxes(),
		Harnesses:      hostHarnesses(),
		ModelProviders: testProviders(),
		TempRoot:       t.TempDir(),
		Worker:         worker,
	})
	return outcome, runErr
}

// testSHA returns a distinct valid 40-hex commit SHA.
func testSHA(n int) string {
	return fmt.Sprintf("%040x", n)
}

// Test 1: a failed e2 Gatekeeper hard-vetoes arbitration, so no expert is ever launched.
func TestWorkerRunnerDuoReviewGatekeeperVetoSkipsExperts(t *testing.T) {
	var workPrompts []string
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work": workScript(&workPrompts, "done"),
		"qc":   qcReviseScript(nil),
	})
	engine := &mockSandboxEngine{failures: []*sandboxruntime.GatekeeperFailure{
		nil,
		{Name: "unit", Command: []string{"go", "test"}, ExitCode: 1, ExpectedExitCode: 0, Stderr: "FAIL"},
		{Name: "unit", Command: []string{"go", "test"}, ExitCode: 1, ExpectedExitCode: 0, Stderr: "FAIL"},
	}}
	outcome, err := runDuoNode(t, duoWorkerConfig(2, 2, false, false, true), launcher, engine)
	require.NoError(t, err)
	require.Equal(t, runner.StatusFailed, outcome.Status)
	assert.Zero(t, launcher.calls("expert1"), "a failed Gatekeeper must veto arbitration")
	assert.Zero(t, launcher.calls("expert2"))
}

// Test 2: configuring an arbitrator forces the Worker<->QC negotiation loop off even when the
// archived max_qc_negotiation_rounds is positive.
func TestWorkerRunnerDuoReviewDisablesNegotiation(t *testing.T) {
	var workPrompts []string
	var qcPassPrompts []string
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work": workScript(&workPrompts, "done"),
		"qc": func(call int, req runner.SessionLaunchRequest) harnessruntime.Opener {
			if call == 0 {
				return qcReviseScript(nil)(call, req)
			}
			return qcPassAfterResolvingScript(&qcPassPrompts, 1)(call, req)
		},
	})
	outcome, err := runDuoNode(t, duoWorkerConfig(2, 2, false, false, false), launcher, &mockSandboxEngine{})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	assert.Equal(t, 2, launcher.calls("work"), "negotiation must not launch extra Work turns")
	assert.Equal(t, 2, launcher.calls("qc"))
	assert.Zero(t, launcher.calls("expert1"))
	require.Len(t, workPrompts, 2)
	assert.Contains(t, workPrompts[1], "needs more work")
}

// Test 3: two overrule_qc experts pass the node immediately without an e3 rework.
func TestWorkerRunnerDuoReviewPassOverridePublishes(t *testing.T) {
	var workPrompts []string
	barrier := newExpertBarrier()
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work":    workScript(&workPrompts, "done"),
		"qc":      qcReviseScript(nil),
		"expert1": expertScript(barrier, overruleOpinion("expert1 overrules"), false),
		"expert2": expertScript(barrier, overruleOpinion("expert2 overrules"), false),
	})
	outcome, err := runDuoNode(t, duoWorkerConfig(1, 2, false, false, false), launcher, &mockSandboxEngine{})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	assert.Equal(t, 1, launcher.calls("work"), "pass_override must skip e3")
	assert.Equal(t, 1, launcher.calls("qc"))
	assert.Equal(t, 1, launcher.calls("expert1"))
	assert.Equal(t, 1, launcher.calls("expert2"))
}

// Test 4: the confirm_override_human route pauses with the durable arbitration payload.
func TestWorkerRunnerDuoReviewOverrideRequiresHumanPauses(t *testing.T) {
	var workPrompts []string
	barrier := newExpertBarrier()
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work":    workScript(&workPrompts, "done"),
		"qc":      qcReviseScript(nil),
		"expert1": expertScript(barrier, overruleOpinion("expert1 overrules"), false),
		"expert2": expertScript(barrier, overruleOpinion("expert2 overrules"), false),
	})
	outcome, err := runDuoNode(t, duoWorkerConfig(1, 2, false, true, false), launcher, &mockSandboxEngine{})
	require.NoError(t, err)
	require.Equal(t, runner.StatusWaitingHuman, outcome.Status)
	require.NotNil(t, outcome.ArbitrationDecision)
	assert.True(t, outcome.ArbitrationDecision.IsOverrideConfirm)
	assert.Equal(t, 1, outcome.ArbitrationDecision.TriggerRound)
	require.NotNil(t, outcome.ArbitrationDecision.Expert1)
	require.NotNil(t, outcome.ArbitrationDecision.Expert2)
	assert.NotZero(t, outcome.ArbitrationDecision.CheckpointSeq, "the pause checkpoint Seq must be fingerprinted")
	assert.True(t, git.IsValidCommitSHA(outcome.ArbitrationDecision.FinalSHA), "the pause checkpoint final SHA must be fingerprinted")
	assert.False(t, outcome.ArbitrationDecision.HasArtifacts)
	assert.Empty(t, outcome.ArbitrationDecision.ArtifactsSHA256)
}

// Test 5: uphold/uphold with equal criteria enters e3 with a RepairHint-free arbitration prompt,
// then a stateless fresh QC with no remembered blockers converges to SUCCEEDED.
func TestWorkerRunnerDuoReviewProceedE3AndFreshQC(t *testing.T) {
	var workPrompts []string
	var qcPassPrompts []string
	var qcCfgs []harnessruntime.SessionConfig
	qcScript := qcReviseScript(nil)
	barrier := newExpertBarrier()
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work": workScript(&workPrompts, "done"),
		"qc": func(call int, req runner.SessionLaunchRequest) harnessruntime.Opener {
			if call == 2 {
				opener := qcPassScript(&qcPassPrompts)(call, req)
				return captureQCSessionConfig(opener, &qcCfgs)
			}
			opener := qcScript(call, req)
			return captureQCSessionConfig(opener, &qcCfgs)
		},
		"expert1": expertScript(barrier, upholdOpinion("expert1 upholds", []string{"quality"}, "expert one plan"), false),
		"expert2": expertScript(barrier, upholdOpinion("expert2 upholds", []string{"quality"}, "expert two plan"), false),
	})
	outcome, err := runDuoNode(t, duoWorkerConfig(2, 3, true, false, false), launcher, &mockSandboxEngine{})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	require.Equal(t, 3, launcher.calls("work"))
	require.Equal(t, 3, launcher.calls("qc"))
	require.Len(t, workPrompts, 3)
	// The e3 rework prompt drops the stale QC RepairHint and renders both expert plans.
	assert.NotContains(t, workPrompts[2], "SECRET_QC_REPAIR_HINT")
	assert.Contains(t, workPrompts[2], "expert one plan")
	assert.Contains(t, workPrompts[2], "expert two plan")
	// The fresh QC never resumes an earlier session and receives the arbitration audit prompt.
	require.Len(t, qcCfgs, 3)
	assert.Empty(t, qcCfgs[2].SessionID)
	assert.Empty(t, qcCfgs[2].ResumeSessionID)
	require.Len(t, qcPassPrompts, 1)
	assert.Contains(t, qcPassPrompts[0], "Fresh QC Audit After Arbitration")
}

func captureQCSessionConfig(opener harnessruntime.Opener, out *[]harnessruntime.SessionConfig) harnessruntime.Opener {
	return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
		*out = append(*out, cfg)
		return opener.Open(context.Background(), cfg)
	}}
}

// Test 6a/6b: both split reasons pause for a human with the frozen split reason.
func TestWorkerRunnerDuoReviewSplitPauses(t *testing.T) {
	cases := []struct {
		name       string
		expert1    map[string]any
		expert2    map[string]any
		splitCause string
	}{
		{
			name:       "verdict_conflict",
			expert1:    overruleOpinion("expert1 overrules"),
			expert2:    upholdOpinion("expert2 upholds", []string{"quality"}, "fix quality"),
			splitCause: session.ArbitrationSplitReasonVerdictConflict,
		},
		{
			name:       "criteria_mismatch",
			expert1:    upholdOpinion("expert1 upholds", []string{"quality"}, "fix quality"),
			expert2:    upholdOpinion("expert2 upholds", []string{"polish"}, "fix polish"),
			splitCause: session.ArbitrationSplitReasonCriteriaMismatch,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var workPrompts []string
			barrier := newExpertBarrier()
			launcher := newDuoLauncher(map[string]duoPhaseScript{
				"work":    workScript(&workPrompts, "done"),
				"qc":      qcReviseScript(nil),
				"expert1": expertScript(barrier, tc.expert1, false),
				"expert2": expertScript(barrier, tc.expert2, false),
			})
			outcome, err := runDuoNode(t, duoWorkerConfig(1, 2, false, false, false), launcher, &mockSandboxEngine{})
			require.NoError(t, err)
			require.Equal(t, runner.StatusWaitingHuman, outcome.Status)
			require.NotNil(t, outcome.ArbitrationDecision)
			assert.Equal(t, tc.splitCause, outcome.ArbitrationDecision.SplitReason)
			assert.False(t, outcome.ArbitrationDecision.IsOverrideConfirm)
			assert.Equal(t, 1, outcome.ArbitrationDecision.ArbitrationsUsed)
			assert.Equal(t, arbitratorspec.DefaultMaxArbitrations, outcome.ArbitrationDecision.MaxArbitrations)
			assert.NotZero(t, outcome.ArbitrationDecision.CheckpointSeq)
			assert.True(t, git.IsValidCommitSHA(outcome.ArbitrationDecision.FinalSHA))
		})
	}
}

// Test 7a: duo_review arbitrates on every triggering QC rejection while budget remains.
func TestWorkerRunnerDuoReviewRunsMultipleArbitrationsThenPasses(t *testing.T) {
	var workPrompts []string
	var qcPassPrompts []string
	barrier := newExpertBarrier()
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work": workScript(&workPrompts, "done"),
		"qc": func(call int, req runner.SessionLaunchRequest) harnessruntime.Opener {
			if call < 3 {
				return qcReviseScript(nil)(call, req)
			}
			return qcPassScript(&qcPassPrompts)(call, req)
		},
		"expert1": expertScript(barrier, upholdOpinion("expert1 upholds", []string{"quality", "polish"}, "expert one plan"), false),
		"expert2": expertScript(barrier, upholdOpinion("expert2 upholds", []string{"quality"}, "expert two plan"), false),
	})
	outcome, err := runDuoNode(t, withMaxArbitrations(duoWorkerConfig(2, 4, true, false, false), 2), launcher, &mockSandboxEngine{})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	assert.Equal(t, 2, launcher.calls("expert1"))
	assert.Equal(t, 2, launcher.calls("expert2"))
	require.Len(t, workPrompts, 4)
	assert.Contains(t, workPrompts[2], "expert one plan")
	assert.Contains(t, workPrompts[2], "expert two plan")
}

// Test 7b: an exhausted duo_review budget pauses in WAITING_HUMAN instead of failing or burning
// another blind rework round.
func TestWorkerRunnerDuoReviewExhaustedBudgetPausesForHuman(t *testing.T) {
	var workPrompts []string
	barrier := newExpertBarrier()
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work":    workScript(&workPrompts, "done"),
		"qc":      qcReviseScript(nil),
		"expert1": expertScript(barrier, upholdOpinion("expert1 upholds", []string{"quality"}, "fix quality"), false),
		"expert2": expertScript(barrier, upholdOpinion("expert2 upholds", []string{"quality"}, "fix quality too"), false),
	})
	outcome, err := runDuoNode(t, withMaxArbitrations(duoWorkerConfig(2, 4, false, false, false), 2), launcher, &mockSandboxEngine{})
	require.NoError(t, err)
	require.Equal(t, runner.StatusWaitingHuman, outcome.Status)
	require.NotNil(t, outcome.ArbitrationDecision)
	assert.True(t, outcome.ArbitrationDecision.IsBudgetExhausted)
	assert.Equal(t, 2, outcome.ArbitrationDecision.ArbitrationsUsed)
	assert.Equal(t, 2, outcome.ArbitrationDecision.MaxArbitrations)
	assert.Equal(t, 4, outcome.ArbitrationDecision.TriggerRound)
	assert.NotEmpty(t, outcome.ArbitrationDecision.FailedCriteria)
	assert.NotZero(t, outcome.ArbitrationDecision.CheckpointSeq)
	assert.True(t, git.IsValidCommitSHA(outcome.ArbitrationDecision.FinalSHA))
	assert.Contains(t, outcome.PauseReason, "budget exhausted")
	assert.Equal(t, 2, launcher.calls("expert1"))
	assert.Equal(t, 2, launcher.calls("expert2"))
	assert.Equal(t, 4, launcher.calls("work"), "exhaustion must not start another blind rework round")
	assert.Equal(t, 4, launcher.calls("qc"))
}

// Test 8: a host expert that writes into its read-only clone fails the node immediately.
func TestWorkerRunnerDuoReviewHostTamperFails(t *testing.T) {
	var workPrompts []string
	barrier := newExpertBarrier()
	launcher := newDuoLauncher(map[string]duoPhaseScript{
		"work":    workScript(&workPrompts, "done"),
		"qc":      qcReviseScript(nil),
		"expert1": expertScript(barrier, overruleOpinion("expert1 overrules"), true),
		"expert2": expertScript(barrier, overruleOpinion("expert2 overrules"), false),
	})
	outcome, err := runDuoNode(t, duoWorkerConfig(1, 2, false, false, false), launcher, &mockSandboxEngine{})
	require.Error(t, err)
	require.Equal(t, runner.StatusFailed, outcome.Status)
	assert.Contains(t, err.Error(), "isolation violation")
}
