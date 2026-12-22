package runner_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// emittingSession is a scripted session whose turns can emit streaming events, unlike the shared
// scriptedSession double that discards the onEvent callback.
type emittingSession struct {
	id     string
	cfg    harnessruntime.SessionConfig
	onTurn func(cfg harnessruntime.SessionConfig, emit func(harnessruntime.Event)) (harnessruntime.TurnSummary, error)
}

func (s *emittingSession) ID() string { return s.id }

func (s *emittingSession) RunTurn(_ context.Context, _ string, emit func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
	return s.onTurn(s.cfg, emit)
}

func (s *emittingSession) Abort(_ context.Context) error  { return nil }
func (s *emittingSession) Resume(_ context.Context) error { return nil }
func (s *emittingSession) Flush(_ context.Context) error  { return nil }

func (s *emittingSession) ReadMCPResource(_ context.Context, _, _ string) ([]harnessruntime.MCPResourceContent, error) {
	return nil, nil
}

func (s *emittingSession) Close(_ context.Context) error { return nil }

func TestWorkerRunnerTagsWorkerQCRoundsModelsAndGatekeeperEvents(t *testing.T) {
	ctx := context.Background()
	tempRoot := filepath.Join(t.TempDir(), "runner-tmp")
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	repoURL := "https://github.com/acme/repo.git"
	runID := "run-logs"
	nodeAddr := "worker.logs"

	ledger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       ledger,
		OwnerNode:    nodeAddr,
	})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}

	var (
		mu     sync.Mutex
		events []harnessruntime.Event
	)
	onEvent := func(ev harnessruntime.Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			// Work attempt 1.
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &emittingSession{id: "work-sess-1", cfg: cfg, onTurn: func(cfg harnessruntime.SessionConfig, emit func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
						if emit != nil {
							emit(harnessruntime.Event{Kind: harnessruntime.EventAssistantMessageDelta, Text: "work chunk"})
						}
						require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "report.json"), []byte(`{"ok":true}`), 0o644))
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
			// QC round 1.
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &emittingSession{id: "qc-sess-1", cfg: cfg, onTurn: func(cfg harnessruntime.SessionConfig, emit func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
						if emit != nil {
							emit(harnessruntime.Event{Kind: harnessruntime.EventAssistantReasoningDelta, Text: "qc reason"})
						}
						invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
						return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
					}}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		ArtifactSvc:     artSvc,
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:          runID,
		NodeAddr:       nodeAddr,
		Epoch:          1,
		RepoURL:        repoURL,
		BasedSource:    "main",
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		TempRoot:       tempRoot,
		OnEvent:        onEvent,
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("work"),
			Harness:       baseHarnessRef("copilot"),
			ModelProvider: baseProviderRef("openai"),
			Model:         "gpt-5",
			Profile:       "work-profile",
			SystemPrompt:  cty.StringVal("sys"),
			Prompt:        cty.StringVal("implement feature"),
			Artifacts: map[string]workerspec.Artifact{
				"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
			},
			QC: &workerspec.QCConfig{
				Criteria:    cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
				Harness:     baseHarnessRef("antigravity"),
				MaxQCRounds: 1,
				Gatekeepers: []workerspec.GatekeeperConfig{
					{Name: "unit", Command: []string{"go", "test", "./..."}, WorkingDir: ".", Timeout: "5m", ExpectExitCode: 0},
				},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	mu.Lock()
	collected := make([]harnessruntime.Event, len(events))
	copy(collected, events)
	mu.Unlock()
	require.NotEmpty(t, collected)

	var workerSeen, qcSeen bool
	for _, ev := range collected {
		switch ev.SessionRole {
		case "worker":
			workerSeen = true
			assert.Equal(t, 1, ev.Round, "first work attempt must be round 1")
			assert.Equal(t, "gpt-5", ev.Model)
			assert.Equal(t, "work-sess-1", ev.SessionID)
		case "qc":
			qcSeen = true
			assert.Equal(t, 1, ev.Round, "first QC round must be round 1")
			assert.Equal(t, "gpt-5", ev.Model, "QC model must inherit the worker model when unset")
			assert.Equal(t, "qc-sess-1", ev.SessionID)
		}
	}
	assert.True(t, workerSeen, "expected at least one worker event")
	assert.True(t, qcSeen, "expected at least one qc event")

	var gatekeeperStarts, gatekeeperResults int
	for _, ev := range collected {
		if ev.SessionRole != "gatekeeper" {
			continue
		}
		assert.Equal(t, 1, ev.Round, "first gatekeeper attempt must be round 1")
		assert.Empty(t, ev.SessionID, "gatekeeper lifecycle events have no agent session")
		switch ev.Kind {
		case harnessruntime.EventGatekeeperStart:
			gatekeeperStarts++
		case harnessruntime.EventGatekeeperResult:
			gatekeeperResults++
		}
	}
	assert.Equal(t, 1, gatekeeperStarts, "expected one gatekeeper_start event")
	assert.Equal(t, 1, gatekeeperResults, "expected one gatekeeper_result event")
}

// TestWorkerRunnerAttributesReworkRoundsAndExplicitQCModel covers non-first rounds: a QC revise
// verdict drives a second work attempt and a second QC round, and an explicit qc.model wins over the
// inherited worker model.
func TestWorkerRunnerAttributesReworkRoundsAndExplicitQCModel(t *testing.T) {
	ctx := context.Background()
	tempRoot := filepath.Join(t.TempDir(), "runner-tmp")
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	repoURL := "https://github.com/acme/repo.git"
	nodeAddr := "worker.rework"

	ledger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch: 1,
		Ledger:       ledger,
		OwnerNode:    nodeAddr,
	})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}

	var (
		mu     sync.Mutex
		events []harnessruntime.Event
	)
	onEvent := func(ev harnessruntime.Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	writeReport := func(dir string, body string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "report.json"), []byte(body), 0o644))
	}
	workOpener := func(sessID string, report map[string]any) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
		return func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				return &emittingSession{id: sessID, cfg: cfg, onTurn: func(cfg harnessruntime.SessionConfig, emit func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
					if emit != nil {
						emit(harnessruntime.Event{Kind: harnessruntime.EventAssistantMessageDelta, Text: "chunk"})
					}
					writeReport(req.MountLayout.ArtifactsDir, `{"ok":true}`)
					invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, report)
					return harnessruntime.TurnSummary{FinalContent: "done"}, nil
				}}, nil
			}}
		}
	}
	qcOpener := func(sessID string, revise bool) func(string, runner.SessionLaunchRequest) harnessruntime.Opener {
		return func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
			return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
				return &emittingSession{id: sessID, cfg: cfg, onTurn: func(cfg harnessruntime.SessionConfig, emit func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
					if emit != nil {
						emit(harnessruntime.Event{Kind: harnessruntime.EventAssistantReasoningDelta, Text: "reason"})
					}
					if revise {
						invokeToolMustOK(t, cfg, session.ToolSofaQCOpenIssues, map[string]any{
							"issues": []map[string]any{{
								"criterion":         "quality",
								"code":              "missing_edge_case",
								"message":           "handle empty input",
								"realistic_trigger": "A production caller passes empty input.",
								"repro_snippet":     "Handle(Request{Payload: []byte{}})",
								"repair_hint":       "Reject an empty payload before Handle dereferences it and cover it with a regression test.",
							}},
						})
						invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
							"decision": "revise",
							"summary":  "needs edge case fix",
						})
						return harnessruntime.TurnSummary{FinalContent: "revise"}, nil
					}
					invokeToolMustOK(t, cfg, session.ToolSofaQCResolveIssues, map[string]any{
						"ids":                 []string{"QC-001"},
						"resolution_evidence": "verified edge case fixed",
					})
					invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
						"decision": "pass",
						"summary":  "all criteria satisfied",
					})
					return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
				}}, nil
			}}
		}
	}

	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			workOpener("work-sess-1", map[string]any{"summary": "first"}),
			qcOpener("qc-sess-1", true),
			workOpener("work-sess-2", map[string]any{"summary": "second"}),
			qcOpener("qc-sess-2", false),
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      fakeGit,
		BlobStore:       blobStore,
		ArtifactSvc:     artSvc,
		SandboxEngine:   &mockSandboxEngine{failures: []*sandboxruntime.GatekeeperFailure{nil, nil}},
		SessionLauncher: launcher,
	})
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:          "run-rework-logs",
		NodeAddr:       nodeAddr,
		Epoch:          1,
		RepoURL:        repoURL,
		BasedSource:    "main",
		Sandboxes:      testSandboxes(),
		Harnesses:      testHarnesses(),
		ModelProviders: testProviders(),
		TempRoot:       tempRoot,
		OnEvent:        onEvent,
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("work"),
			Harness:       baseHarnessRef("copilot"),
			ModelProvider: baseProviderRef("openai"),
			Model:         "gpt-5",
			Profile:       "work-profile",
			SystemPrompt:  cty.StringVal("sys"),
			Prompt:        cty.StringVal("implement feature"),
			Artifacts: map[string]workerspec.Artifact{
				"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
			},
			QC: &workerspec.QCConfig{
				Criteria:    cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
				Harness:     baseHarnessRef("antigravity"),
				Model:       "qc-explicit",
				MaxQCRounds: 2,
				Gatekeepers: []workerspec.GatekeeperConfig{
					{Name: "unit", Command: []string{"go", "test", "./..."}, WorkingDir: ".", Timeout: "5m", ExpectExitCode: 0},
				},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	mu.Lock()
	collected := make([]harnessruntime.Event, len(events))
	copy(collected, events)
	mu.Unlock()

	workerRounds := map[int]harnessruntime.Event{}
	qcRounds := map[int]harnessruntime.Event{}
	var gatekeeperStartRounds, gatekeeperResultRounds []int
	for _, ev := range collected {
		switch ev.SessionRole {
		case "worker":
			workerRounds[ev.Round] = ev
		case "qc":
			qcRounds[ev.Round] = ev
		case "gatekeeper":
			switch ev.Kind {
			case harnessruntime.EventGatekeeperStart:
				gatekeeperStartRounds = append(gatekeeperStartRounds, ev.Round)
			case harnessruntime.EventGatekeeperResult:
				gatekeeperResultRounds = append(gatekeeperResultRounds, ev.Round)
			}
		}
	}

	require.Len(t, workerRounds, 2, "expected one attempt per rework round")
	assert.Equal(t, "gpt-5", workerRounds[1].Model)
	assert.Equal(t, "work-sess-1", workerRounds[1].SessionID)
	assert.Equal(t, "gpt-5", workerRounds[2].Model)
	assert.Equal(t, "work-sess-2", workerRounds[2].SessionID)

	require.Len(t, qcRounds, 2, "expected two QC rounds")
	assert.Equal(t, "qc-explicit", qcRounds[1].Model, "explicit qc.model must override the worker model")
	assert.Equal(t, "qc-sess-1", qcRounds[1].SessionID)
	assert.Equal(t, "qc-explicit", qcRounds[2].Model, "explicit qc.model must survive into later rounds")
	assert.Equal(t, "qc-sess-2", qcRounds[2].SessionID)

	assert.Equal(t, []int{1, 2}, gatekeeperStartRounds)
	assert.Equal(t, []int{1, 2}, gatekeeperResultRounds)
}

// TestWorkerRunnerEmitsGatekeeperFailureLifecycle covers the terminal gatekeeper exits: a failing
// gatekeeper and a gatekeeper that returns an execution error both emit exactly one
// gatekeeper_start and one gatekeeper_failure tagged with the 1-based gatekeeper attempt.
func TestWorkerRunnerEmitsGatekeeperFailureLifecycle(t *testing.T) {
	runCase := func(t *testing.T, engine *mockSandboxEngine, wantErr bool) []harnessruntime.Event {
		t.Helper()
		ctx := context.Background()
		tempRoot := filepath.Join(t.TempDir(), "runner-tmp")
		blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
		require.NoError(t, err)
		artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
		repoURL := "https://github.com/acme/repo.git"
		nodeAddr := "worker.gklogs"

		ledger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
		cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
			InitialEpoch: 1,
			Ledger:       ledger,
			OwnerNode:    nodeAddr,
		})
		require.NoError(t, err)

		fakeGit := newFakeGitAdapter(shaBase)
		fakeGit.nextCommitSHAs = []string{shaCkpt1}

		var (
			mu     sync.Mutex
			events []harnessruntime.Event
		)
		launcher := &scriptedSessionLauncher{
			openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
				func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
					return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
						return &emittingSession{id: "work-sess-1", cfg: cfg, onTurn: func(cfg harnessruntime.SessionConfig, emit func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
							if emit != nil {
								emit(harnessruntime.Event{Kind: harnessruntime.EventAssistantMessageDelta, Text: "chunk"})
							}
							require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "report.json"), []byte(`{"ok":true}`), 0o644))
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
			ArtifactSvc:     artSvc,
			SandboxEngine:   engine,
			SessionLauncher: launcher,
		})
		require.NoError(t, err)

		outcome, runErr := r.Run(ctx, runner.NodeExecutionRequest{
			RunID:          "run-gk-logs",
			NodeAddr:       nodeAddr,
			Epoch:          1,
			RepoURL:        repoURL,
			BasedSource:    "main",
			Sandboxes:      testSandboxes(),
			Harnesses:      testHarnesses(),
			ModelProviders: testProviders(),
			TempRoot:       tempRoot,
			OnEvent: func(ev harnessruntime.Event) {
				mu.Lock()
				events = append(events, ev)
				mu.Unlock()
			},
			Worker: workerspec.Config{
				Sandbox:       baseSandboxRef("work"),
				Harness:       baseHarnessRef("copilot"),
				ModelProvider: baseProviderRef("openai"),
				Model:         "gpt-5",
				Profile:       "work-profile",
				SystemPrompt:  cty.StringVal("sys"),
				Prompt:        cty.StringVal("implement feature"),
				Artifacts: map[string]workerspec.Artifact{
					"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
				},
				QC: &workerspec.QCConfig{
					Criteria:                cty.MapVal(map[string]cty.Value{"quality": cty.StringVal("must pass")}),
					Harness:                 baseHarnessRef("antigravity"),
					MaxQCRounds:             1,
					MaxGatekeeperReworks:    0,
					MaxGatekeeperReworksSet: true,
					Gatekeepers: []workerspec.GatekeeperConfig{
						{Name: "unit", Command: []string{"go", "test", "./..."}, WorkingDir: ".", Timeout: "5m", ExpectExitCode: 0},
					},
				},
			},
		})
		if wantErr {
			require.Error(t, runErr)
		} else {
			require.NoError(t, runErr)
		}
		assert.Equal(t, runner.StatusFailed, outcome.Status)

		mu.Lock()
		defer mu.Unlock()
		out := make([]harnessruntime.Event, len(events))
		copy(out, events)
		return out
	}

	t.Run("gatekeeper failure", func(t *testing.T) {
		engine := &mockSandboxEngine{failures: []*sandboxruntime.GatekeeperFailure{{
			Name:             "unit",
			Command:          []string{"go", "test", "./..."},
			ExitCode:         1,
			ExpectedExitCode: 0,
			Stderr:           "FAIL: TestFeature",
		}}}
		events := runCase(t, engine, false)

		var starts, failures int
		for _, ev := range events {
			if ev.SessionRole != "gatekeeper" {
				continue
			}
			assert.Equal(t, 1, ev.Round, "terminal gatekeeper failure is attempt 1")
			assert.Empty(t, ev.SessionID)
			assert.Empty(t, ev.Model)
			switch ev.Kind {
			case harnessruntime.EventGatekeeperStart:
				starts++
			case harnessruntime.EventGatekeeperFailure:
				failures++
				assert.Contains(t, ev.Text, "FAIL: TestFeature")
			}
		}
		assert.Equal(t, 1, starts)
		assert.Equal(t, 1, failures)
	})

	t.Run("gatekeeper execution error", func(t *testing.T) {
		engine := &mockSandboxEngine{errs: []error{errors.New("gatekeeper exploded")}}
		events := runCase(t, engine, true)

		var starts, failures int
		for _, ev := range events {
			if ev.SessionRole != "gatekeeper" {
				continue
			}
			assert.Equal(t, 1, ev.Round)
			switch ev.Kind {
			case harnessruntime.EventGatekeeperStart:
				starts++
			case harnessruntime.EventGatekeeperFailure:
				failures++
				assert.Contains(t, ev.Text, "gatekeeper exploded")
			case harnessruntime.EventGatekeeperResult:
				t.Fatalf("a failed gatekeeper must not emit gatekeeper_result")
			}
		}
		assert.Equal(t, 1, starts)
		assert.Equal(t, 1, failures)
	})
}
