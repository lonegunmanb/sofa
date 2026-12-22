package runner_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// TestWorkerRunnerSharedEpochContainerLifecycle pins the slice-057 invariant: a container Work phase
// starts exactly ONE node container per (node, epoch) and every Work, Gatekeeper and QC round of the
// epoch runs inside it, so container-private caches survive rework rounds.
func TestWorkerRunnerSharedEpochContainerLifecycle(t *testing.T) {
	// The cache key is the container name, so a second container start can never observe a file the
	// first container wrote: persistence proves the rounds shared one container.
	const cachePath = "/tmp/build-cache/x"
	cache := map[string]bool{}
	workTurns := 0
	gatekeeperRounds := 0
	var containerName string

	workScript := func(t *testing.T, cfg harnessruntime.SessionConfig, req runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
		t.Helper()
		workTurns++
		// Assertions here must never call t.FailNow: this runs on the session goroutine, and a
		// Goexit would starve the turn channel and hang the node instead of failing the test.
		if req.NodeContainer == nil {
			t.Error("a container Work session must target the shared node container")
		} else {
			key := req.NodeContainer.ContainerName + ":" + cachePath
			if workTurns == 1 {
				// Round 1 builds a container-private cache entry; every later round must still see it.
				cache[key] = true
			} else if !cache[key] {
				t.Errorf("rework Work round %d must still see the cache written by round 1", workTurns)
			}
		}
		require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "summary.md"), []byte("ok"), 0o644))
		invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		return harnessruntime.TurnSummary{FinalContent: "done"}, nil
	}
	qcScript := func(t *testing.T, cfg harnessruntime.SessionConfig, req runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
		t.Helper()
		if req.NodeContainer == nil {
			t.Error("a container QC session must target the shared node container")
		} else if !cache[req.NodeContainer.ContainerName+":"+cachePath] {
			t.Error("QC round must still see the cache written by Work round 1")
		}
		invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
		return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
	}

	// One gatekeeper failure forces a second Work round plus a second gatekeeper and QC round.
	h := newNestingHarness(t, nestingOptions{
		gatekeeperFailures: []*sandboxruntime.GatekeeperFailure{{
			Name:             "unit",
			Command:          []string{"go", "test", "./..."},
			ExitCode:         1,
			ExpectedExitCode: 0,
			Stderr:           "FAIL",
		}},
		workSessions: 2,
		qcSessions:   2,
		workScript:   workScript,
		qcScript:     qcScript,
	})
	h.engine.onStartNode = func(spec sandboxruntime.NodeContainerSpec) {
		containerName = spec.ContainerName
	}
	h.engine.onRun = func(spec sandboxruntime.GatekeeperRunSpec) {
		gatekeeperRounds++
		require.Equal(t, containerName, spec.ExistingContainerName,
			"gatekeeper round %d must exec into the epoch container instead of starting its own", gatekeeperRounds)
		if gatekeeperRounds == 1 {
			return
		}
		require.True(t, cache[spec.ExistingContainerName+":"+cachePath],
			"gatekeeper round %d must still see the cache written by Work round 1", gatekeeperRounds)
	}

	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	require.Len(t, h.engine.nodeContainers, 1, "one epoch must own exactly one node container")
	require.Len(t, h.engine.stoppedContainers, 1, "the epoch container must be stopped exactly once")
	require.NotEmpty(t, containerName)
	assert.Equal(t, []string{containerName}, h.engine.stoppedContainers)
	assert.GreaterOrEqual(t, workTurns, 2, "the gatekeeper failure must have forced a rework round")
	assert.GreaterOrEqual(t, gatekeeperRounds, 2)

	for i, req := range h.launcher.requests {
		require.NotNilf(t, req.NodeContainer, "session %d (%s) must exec into the shared container", i, req.Phase)
		assert.Equal(t, containerName, req.NodeContainer.ContainerName, "session %d (%s) must reuse the epoch container", i, req.Phase)
	}
	for i, spec := range h.engine.calls {
		assert.Equal(t, containerName, spec.ExistingContainerName, "gatekeeper run %d must reuse the epoch container", i)
		assert.Empty(t, spec.NestingStorageVolume, "gatekeeper run %d must never mount the work image store", i)
	}

	// Every closed Work/QC session and every gatekeeper run is followed by a reap of the orphans it
	// may have left behind in the shared container.
	require.NotEmpty(t, h.engine.reapedContainers)
	assert.GreaterOrEqual(t, len(h.engine.reapedContainers), workTurns+gatekeeperRounds+len(h.qcTurns))
	for i, name := range h.engine.reapedContainers {
		assert.Equal(t, containerName, name, "reap %d must target the epoch container", i)
	}
}

// TestWorkerRunnerSharedEpochContainerStopsOnFailure pins the teardown guarantee for a failing node:
// the deferred stop still runs exactly once and its error never rewrites the decided status.
func TestWorkerRunnerSharedEpochContainerStopsOnFailure(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{
		workScript: func(t *testing.T, _ harnessruntime.SessionConfig, _ runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
			return harnessruntime.TurnSummary{}, errors.New("harness exploded")
		},
	})

	_, err := h.run(t)
	require.Error(t, err)
	require.Len(t, h.engine.nodeContainers, 1)
	require.Len(t, h.engine.stoppedContainers, 1, "a failed node must still tear the epoch container down")
	assert.Equal(t, h.engine.nodeContainers[0].ContainerName, h.engine.stoppedContainers[0])
}

// TestWorkerRunnerSharedEpochContainerStartFailureFailsNode pins the fail-closed start: a runtime that
// cannot start the epoch container fails the node before any session runs.
func TestWorkerRunnerSharedEpochContainerStartFailureFailsNode(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{})
	h.engine.startNodeErrs = []error{errors.New("no space left on device")}

	outcome, err := h.run(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "start shared node container")
	assert.Contains(t, err.Error(), "no space left on device")
	assert.Equal(t, runner.StatusFailed, outcome.Status)
	assert.Empty(t, h.launcher.requests, "no session may start when the epoch container cannot be started")
	assert.Empty(t, h.engine.stoppedContainers, "a container that never started must not be stopped")
}

// TestWorkerRunnerSharedEpochContainerQCTamperIsRejected pins the read-only QC window of the shared
// container: a QC session that writes through the mount fails the node with the frozen text.
func TestWorkerRunnerSharedEpochContainerQCTamperIsRejected(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{
		qcScript: func(t *testing.T, cfg harnessruntime.SessionConfig, req runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ArtifactsDir, "forged.json"), []byte("{}"), 0o644))
			invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
			return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
		},
	})

	outcome, err := h.run(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "worker runner: qc workspace tampered during read-only QC round 1: artifacts: forged.json")
	assert.Equal(t, runner.StatusFailed, outcome.Status)
	require.Len(t, h.engine.stoppedContainers, 1, "a tampered node must still be torn down")
}

// TestWorkerRunnerSharedEpochContainerQCImportsTamperIsRejected pins the second fatal root: an
// imports mutation still fails the node with the frozen text, because the verdict reads them.
func TestWorkerRunnerSharedEpochContainerQCImportsTamperIsRejected(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{
		qcScript: func(t *testing.T, cfg harnessruntime.SessionConfig, req runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.ImportsDir, "forged.txt"), []byte("x"), 0o644))
			invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
			return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
		},
	})

	outcome, err := h.run(t)
	require.Error(t, err)
	assert.Equal(t, "worker runner: qc workspace tampered during read-only QC round 1: imports: forged.txt", err.Error())
	assert.Equal(t, runner.StatusFailed, outcome.Status)
	require.Len(t, h.engine.stoppedContainers, 1, "a tampered node must still be torn down")
}

// TestWorkerRunnerContainerQCWorkspaceWritesAreRestored pins issue-15: a QC round that writes an
// ignored cache and an untracked source file no longer fails the node. The workspace is restored to
// the recorded pre-QC boundary commit and the reverted paths surface as one session warning.
func TestWorkerRunnerContainerQCWorkspaceWritesAreRestored(t *testing.T) {
	var warnings []string
	var cachePath string
	h := newNestingHarness(t, nestingOptions{
		qcScript: func(t *testing.T, cfg harnessruntime.SessionConfig, req runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
			t.Helper()
			cacheDir := filepath.Join(req.MountLayout.HostWorkspaceDir, "web", "node_modules", ".vite", "vitest")
			require.NoError(t, os.MkdirAll(cacheDir, 0o755))
			cachePath = filepath.Join(cacheDir, "results.json")
			require.NoError(t, os.WriteFile(cachePath, []byte("{}"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(req.MountLayout.HostWorkspaceDir, "qc_scratch.go"), []byte("package scratch\n"), 0o644))
			invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
			return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
		},
	})
	// Only the untracked source file is reverted: the `.gitignore`d cache is not even reported by the
	// restore, exactly like the real `git clean -fd` restore.
	h.git.qcRestorePaths = []string{"qc_scratch.go"}
	// The runner deletes the ephemeral exec root when the node returns, so the on-disk state is
	// inspected while the restore warning is emitted, i.e. right after the restore ran.
	var cacheSurvived, scratchGone bool
	h.request.OnEvent = func(ev harnessruntime.Event) {
		if ev.Kind != harnessruntime.EventSessionWarning {
			return
		}
		warnings = append(warnings, ev.ErrorMessage)
		if _, statErr := os.Stat(cachePath); statErr == nil {
			cacheSurvived = true
		}
		if _, statErr := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(cachePath))))), "qc_scratch.go")); os.IsNotExist(statErr) {
			scratchGone = true
		}
	}

	outcome, err := h.run(t)
	require.NoError(t, err)
	assert.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)

	boundaries := h.git.qcBoundarySnapshot()
	require.NotEmpty(t, boundaries, "the pre-QC boundary commit must be recorded before the round")
	lastBoundary := boundaries[len(boundaries)-1]
	restores := h.git.qcRestoreSnapshot()
	require.NotEmpty(t, restores, "the QC workspace write must trigger a host restore")
	lastRestore := restores[len(restores)-1]
	assert.Equal(t, lastBoundary.headSHA, lastRestore.commitSHA, "the restore must target the recorded pre-QC SHA")
	assert.Equal(t, lastBoundary.workspaceDir, lastRestore.workspaceDir)
	assert.Equal(t, []string{
		"worker runner: container qc round 1 restored workspace changes: qc_scratch.go",
	}, warnings)

	require.NotEmpty(t, cachePath)
	assert.True(t, strings.HasPrefix(cachePath, lastRestore.workspaceDir+string(os.PathSeparator)),
		"the cache must be written inside the workspace that is restored")
	assert.True(t, cacheSurvived, "the ignored tool cache written during the round must survive the restore")
	assert.True(t, scratchGone, "the untracked source file must be restored away")
}

// TestWorkerRunnerContainerQCRestoreFailuresNeverFailTheNode pins C7: an unavailable boundary commit,
// an unavailable restore surface and a failing restore each warn exactly once and let the node finish
// with its normal verdict.
func TestWorkerRunnerContainerQCRestoreFailuresNeverFailTheNode(t *testing.T) {
	cases := []struct {
		name          string
		arrange       func(*nestingHarness)
		expected      string
		restoreRanFor bool
	}{
		{
			name:     "boundary commit failure",
			arrange:  func(h *nestingHarness) { h.git.qcBoundaryErr = errors.New("git qc boundary commit: index locked") },
			expected: "worker runner: container qc round 1: restore workspace failed: git qc boundary commit: index locked",
		},
		{
			name: "restore error",
			arrange: func(h *nestingHarness) {
				h.git.qcRestoreErr = errors.New("git qc workspace restore: 1 workspace path(s) survived")
			},
			expected:      "worker runner: container qc round 1: restore workspace failed: git qc workspace restore: 1 workspace path(s) survived",
			restoreRanFor: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var warnings []string
			h := newNestingHarness(t, nestingOptions{})
			// Drop the gatekeeper so exactly one audited window (the QC round) is under test.
			h.request.Worker.QC.Gatekeepers = nil
			tc.arrange(h)
			h.request.OnEvent = func(ev harnessruntime.Event) {
				if ev.Kind == harnessruntime.EventSessionWarning {
					warnings = append(warnings, ev.ErrorMessage)
				}
			}

			outcome, err := h.run(t)
			require.NoError(t, err, "an unrestorable QC window must never fail the node")
			assert.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)
			assert.Equal(t, []string{tc.expected}, warnings,
				"every unavailable restore must warn exactly once")
			if !tc.restoreRanFor {
				assert.Empty(t, h.git.qcRestoreSnapshot(), "no restore may run without a trusted anchor")
			}
		})
	}
}

// TestWorkerRunnerSharedEpochContainerReapFailureIsAWarning pins that a failed reap never invalidates
// a node: the container is destroyed with the epoch, so the failure is only a session warning.
func TestWorkerRunnerSharedEpochContainerReapFailureIsAWarning(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{})
	h.engine.reapErrs = []error{errors.New("exec: process already gone")}
	var warnings []string
	h.request.OnEvent = func(ev harnessruntime.Event) {
		if ev.Kind == harnessruntime.EventSessionWarning {
			warnings = append(warnings, ev.ErrorMessage)
		}
	}

	outcome, err := h.run(t)
	require.NoError(t, err)
	assert.Equal(t, runner.StatusSucceeded, outcome.Status)
	require.NotEmpty(t, warnings)
	assert.Contains(t, warnings[0], "reap node container")
}

// TestWorkerRunnerHostRuntimeSkipsNodeContainer pins runtime parity: a host sandbox never starts,
// reaps or stops a node container and keeps the per-round `qc-workspace-r<n>` shallow clone.
func TestWorkerRunnerHostRuntimeSkipsNodeContainer(t *testing.T) {
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}
	hostGit := &hostQCFakeGitAdapter{fakeGitAdapter: fakeGit}

	var workReq, qcReq runner.SessionLaunchRequest
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				workReq = req
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "w-host-nodeskip", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				qcReq = req
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "qc-host-nodeskip", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
						return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
					}}, nil
				}}
			},
		},
	}

	engine := &mockSandboxEngine{}
	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp, GitAdapter: hostGit, BlobStore: blobStore,
		SandboxEngine: engine, SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(context.Background(), runner.NodeExecutionRequest{
		RunID: "run-host-nodeskip", NodeAddr: "worker.hostnodeskip", Epoch: 1,
		RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
		Sandboxes: qcHostSandboxes(), Harnesses: hostHarnesses(),
		TempRoot: t.TempDir(),
		Worker: workerspec.Config{
			Sandbox:      baseSandboxRef("host"),
			Harness:      baseHarnessRef("copilot"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Prompt:       cty.StringVal("go"),
			QC: &workerspec.QCConfig{
				Criteria:    cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
				MaxQCRounds: 1,
				Gatekeepers: []workerspec.GatekeeperConfig{{Name: "unit", Command: []string{"git", "status"}, WorkingDir: ".", Timeout: "1m"}},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)

	assert.Empty(t, engine.nodeContainers, "a host sandbox must never start a node container")
	assert.Empty(t, engine.stoppedContainers, "a host sandbox must never stop a node container")
	assert.Empty(t, engine.reapedContainers, "a host sandbox must never reap node container processes")
	assert.Empty(t, engine.execCalls, "host gatekeepers must not exec into a node container")
	assert.Nil(t, workReq.NodeContainer, "a host Work session must not target a node container")
	assert.Nil(t, qcReq.NodeContainer, "a host QC session must not target a node container")

	qcWS := qcReq.MountLayout.HostWorkspaceDir
	require.NotEmpty(t, qcWS)
	assert.Equal(t, "qc-workspace-r1", filepath.Base(qcWS), "host QC must keep the per-round shallow clone")
	assert.NotEqual(t, workReq.MountLayout.HostWorkspaceDir, qcWS)
}

// TestWorkerRunnerContainerGatekeeperWorkspaceWritesAreRestored pins QC-003: a container gatekeeper
// that writes the workspace and still exits as expected is not a gatekeeper failure, so it must not
// consume a rework. The restore still rolls the write back and warns once.
func TestWorkerRunnerContainerGatekeeperWorkspaceWritesAreRestored(t *testing.T) {
	var warnings []string
	h := newNestingHarness(t, nestingOptions{maxGatekeeperReworks: 1})
	var forgedPath string
	h.engine.onRun = func(spec sandboxruntime.GatekeeperRunSpec) {
		forgedPath = filepath.Join(spec.HostWorkspaceDir, "allowed", "forged.txt")
		require.NoError(t, os.MkdirAll(filepath.Dir(forgedPath), 0o755))
		require.NoError(t, os.WriteFile(forgedPath, []byte("forged"), 0o644))
	}
	h.git.qcRestorePaths = []string{"allowed/forged.txt"}
	h.request.OnEvent = func(ev harnessruntime.Event) {
		if ev.Kind == harnessruntime.EventSessionWarning {
			warnings = append(warnings, ev.ErrorMessage)
		}
	}

	outcome, err := h.run(t)
	require.NoError(t, err)
	assert.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)
	require.NotEmpty(t, forgedPath, "the gatekeeper must have run")
	require.Len(t, h.engine.batches, 1,
		"a gatekeeper that only wrote the workspace must not consume a rework budget")
	assert.Len(t, h.workTurns, 1, "a workspace write must not send the node back to Work")
	require.Len(t, h.engine.stoppedContainers, 1, "the epoch container must be stopped exactly once")
	assert.Equal(t, []string{
		"worker runner: container qc round 1 restored workspace changes: allowed/forged.txt",
	}, warnings, "a gatekeeper workspace write must surface exactly one restore warning")
	require.NotEmpty(t, h.git.qcRestoreSnapshot(), "the workspace write must trigger a host restore")
}

// TestWorkerRunnerContainerGatekeepersAreGuardedPerCommand pins QC-003's ordering guarantee: every
// gatekeeper command gets its own snapshot/reap/verify boundary, so a daemon spawned by command N is
// reaped before command N+1 starts and no command runs unguarded.
func TestWorkerRunnerContainerGatekeepersAreGuardedPerCommand(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{})
	h.request.Worker.QC.Gatekeepers = []workerspec.GatekeeperConfig{
		{Name: "lint", Command: []string{"true"}},
		{Name: "unit", Command: []string{"true"}},
		{Name: "vet", Command: []string{"true"}},
	}

	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)

	require.Len(t, h.engine.batches, 3, "each gatekeeper command must be dispatched on its own boundary")
	for i, batch := range h.engine.batches {
		require.Lenf(t, batch, 1, "gatekeeper dispatch %d must carry exactly one command", i)
		assert.Equal(t, []string{"lint", "unit", "vet"}[i], batch[0].Name, "gatekeepers must keep their declared order")
	}

	// Three command boundaries plus the Work and QC session boundaries must each reap.
	assert.GreaterOrEqual(t, len(h.engine.reapedContainers), 3+1+1)
	require.Len(t, h.engine.stoppedContainers, 1, "the epoch container must be stopped exactly once")
}

// TestWorkerRunnerSharedEpochContainerStopsOnPause pins QC-008: a node that hands control back to a
// human still tears the live shared container down exactly once, on a context that is still usable.
func TestWorkerRunnerSharedEpochContainerStopsOnPause(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{
		workScript: func(t *testing.T, cfg harnessruntime.SessionConfig, _ runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
			t.Helper()
			invokeToolMustOK(t, cfg, session.ToolSofaPauseForHuman, map[string]any{"reason": "needs a human decision"})
			return harnessruntime.TurnSummary{FinalContent: "paused"}, nil
		},
	})

	outcome, err := h.run(t)
	require.NoError(t, err, "a pause is not a failure")
	require.Equal(t, runner.StatusWaitingHuman, outcome.Status)

	require.Len(t, h.engine.nodeContainers, 1)
	require.Len(t, h.engine.stoppedContainers, 1, "a paused node must tear the epoch container down exactly once")
	assert.Equal(t, h.engine.nodeContainers[0].ContainerName, h.engine.stoppedContainers[0])
	require.Len(t, h.engine.stopNodeCtxErrs, 1)
	assert.NoError(t, h.engine.stopNodeCtxErrs[0], "teardown must run on a live context")
}

// TestWorkerRunnerSharedEpochContainerStopsOnCancellation pins QC-008's harder case: teardown must
// still run exactly once, on a fresh bounded context, after the node context is already cancelled.
func TestWorkerRunnerSharedEpochContainerStopsOnCancellation(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel deterministically right after the container started, before any session can reuse it.
	h.engine.onStartNode = func(sandboxruntime.NodeContainerSpec) { cancel() }

	_, err := h.runner.Run(ctx, h.request)
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)

	require.Len(t, h.engine.nodeContainers, 1)
	require.Len(t, h.engine.stoppedContainers, 1, "a cancelled node must still tear the epoch container down exactly once")
	assert.Equal(t, h.engine.nodeContainers[0].ContainerName, h.engine.stoppedContainers[0])
	require.Len(t, h.engine.stopNodeCtxErrs, 1)
	assert.NoError(t, h.engine.stopNodeCtxErrs[0], "teardown must run on a fresh context the caller cancellation cannot poison")
}

// TestWorkerRunnerContainerQCNegotiationWorkspaceWritesAreRestored pins issue-15 for the negotiation
// window: a QC-negotiation turn that writes the epoch workspace is rolled back with exactly one
// warning, the node keeps its normal verdict, and the ruling it made is still persisted.
func TestWorkerRunnerContainerQCNegotiationWorkspaceWritesAreRestored(t *testing.T) {
	var warnings []string
	qcTurns := 0
	negotiationWorkTurns := 0
	h := newNestingHarness(t, nestingOptions{
		maxQCReworks: 2,
		workSessions: 4,
		qcSessions:   3,
		workNegotiationScript: func(t *testing.T, cfg harnessruntime.SessionConfig, _ runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
			negotiationWorkTurns++
			// Round 1 disputes the blocker, round 2 accepts it so the node reworks instead of
			// exhausting the negotiation budget.
			action := "dispute"
			if negotiationWorkTurns > 1 {
				action = "accept"
			}
			invokeToolMustOK(t, cfg, session.ToolSofaQCRespondReview, map[string]any{
				"decisions": []map[string]any{{
					"issue_id":  "QC-001",
					"action":    action,
					"rationale": "worker analysis of QC-001",
				}},
			})
			return harnessruntime.TurnSummary{FinalContent: action}, nil
		},
		qcNegotiationScript: func(t *testing.T, cfg harnessruntime.SessionConfig, req runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
			// The negotiation turn writes one untracked source file into the epoch workspace. This runs
			// on the session goroutine, so failures are reported without t.FailNow.
			if err := os.WriteFile(filepath.Join(req.MountLayout.HostWorkspaceDir, "negotiation_scratch.go"), []byte("package negotiation\n"), 0o644); err != nil {
				t.Errorf("write negotiation scratch file: %v", err)
			}
			invokeToolMustOK(t, cfg, session.ToolSofaQCResolveDisputes, map[string]any{
				"rulings": []map[string]any{{
					"issue_id":  "QC-001",
					"ruling":    "uphold",
					"rationale": "the blocker remains valid",
				}},
			})
			return harnessruntime.TurnSummary{FinalContent: "upheld"}, nil
		},
		qcScript: func(t *testing.T, cfg harnessruntime.SessionConfig, _ runner.SessionLaunchRequest) (harnessruntime.TurnSummary, error) {
			qcTurns++
			if qcTurns == 1 {
				invokeToolMustOK(t, cfg, session.ToolSofaQCOpenIssues, map[string]any{
					"issues": []map[string]any{{
						"criterion":         "c",
						"code":              "blocker",
						"message":           "real blocker",
						"realistic_trigger": "A production caller hits the blocked path.",
						"repro_snippet":     "Handle(Request{Payload: nil})",
						"repair_hint":       "Reject a nil payload before Handle dereferences it.",
					}},
				})
				invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
					"decision": "revise",
					"summary":  "blocker found",
				})
				return harnessruntime.TurnSummary{FinalContent: "revise"}, nil
			}
			invokeToolMustOK(t, cfg, session.ToolSofaQCResolveIssues, map[string]any{
				"ids":                 []string{"QC-001"},
				"resolution_evidence": "verified repair",
			})
			invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{
				"decision": "pass",
				"summary":  "all blockers fixed",
			})
			return harnessruntime.TurnSummary{FinalContent: "pass"}, nil
		},
	})
	// The gatekeeper window is not the subject here, so only the QC windows are under test.
	h.request.Worker.QC.Gatekeepers = nil
	h.request.Worker.QC.ReviseTriage = nil
	h.request.Worker.QC.MaxQCNegotiationRounds = 2
	h.request.OnEvent = func(ev harnessruntime.Event) {
		if ev.Kind == harnessruntime.EventSessionWarning {
			warnings = append(warnings, ev.ErrorMessage)
		}
	}
	h.git.qcRestorePaths = []string{"negotiation_scratch.go"}

	outcome, err := h.run(t)
	require.NoError(t, err)
	assert.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)
	require.Len(t, h.phases("qc-negotiation"), 1, "one negotiation window must have been audited")

	boundaries := h.git.qcBoundarySnapshot()
	require.Len(t, boundaries, 3, "QC round 1, negotiation and QC round 2 each need an anchor")
	assert.Equal(t, 2, boundaries[2].round, "the final anchor belongs to QC round 2")
	restores := h.git.qcRestoreSnapshot()
	require.Len(t, restores, 3, "every audited window must restore")
	assert.Equal(t, boundaries[1].headSHA, restores[1].commitSHA,
		"the negotiation restore must target its own pre-round anchor")
	assert.Equal(t, []string{
		"worker runner: container qc round 1 restored workspace changes: negotiation_scratch.go",
	}, warnings, "only the negotiation write must surface a restore warning")
}

// TestWorkerRunnerNodeContainerTargetRoutesKataThroughNerdctl pins slice 138: an isolated-kernel
// sandbox never becomes the runtime binary name, and the loopback TCP plugin transport is enabled
// even on Linux, because a Kata MicroVM cannot forward host AF_UNIX connects.
func TestWorkerRunnerNodeContainerTargetRoutesKataThroughNerdctl(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{})
	sandboxes := h.request.Sandboxes
	sandboxes["sandbox.work"] = sandboxspec.SandboxConfig{Runtime: "katacontainer", Image: "golang:1.27", Network: "bridge"}
	sandboxes["sandbox.qc"] = sandboxspec.SandboxConfig{Runtime: "katacontainer", Image: "alpine:latest", Network: "bridge"}
	h.request.Sandboxes = sandboxes
	h.request.HostOS = "linux"
	h.request.Worker.QC.Gatekeepers = nil

	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, outcome.FailureReason)
	require.NotEmpty(t, h.launcher.requests)

	for i, req := range h.launcher.requests {
		require.NotNilf(t, req.NodeContainer, "session %d (%s) must exec into the shared container", i, req.Phase)
		assert.Equal(t, "nerdctl", req.NodeContainer.RuntimeBin,
			"session %d (%s) must dispatch katacontainer through nerdctl", i, req.Phase)
		assert.True(t, req.NodeContainer.UseTCPPlugin,
			"session %d (%s) must use the loopback TCP plugin transport", i, req.Phase)
		assert.Empty(t, req.NodeContainer.PluginSocketDir,
			"session %d (%s) must not rely on a unix socket mount", i, req.Phase)
	}

	require.Len(t, h.engine.nodeContainers, 1)
	assert.True(t, h.engine.nodeContainers[0].PublishPluginPort,
		"the node container must publish the loopback plugin port")
	assert.Empty(t, h.engine.nodeContainers[0].PluginSocketDir,
		"the node container must not mount a plugin socket directory")
}

// TestNodeContainerTargetRoleAndPluginPortForRole pins slice 155's role routing: an expert phase must
// resolve to its own role directory and to its own loopback plugin port, so the expert harnesses can
// run concurrently with the work/qc roles instead of colliding on port 19500.
func TestNodeContainerTargetRoleAndPluginPortForRole(t *testing.T) {
	t.Parallel()

	target := &runner.NodeContainerTarget{
		ContainerName:        "sofa-node-0123456789ab",
		HostOS:               "darwin",
		RuntimeBin:           "podman",
		HostPluginPort:       49152,
		ExtraHostPluginPorts: map[int]int{19501: 49161, 19502: 49162},
	}

	for _, tc := range []struct {
		phase         string
		wantRole      string
		wantContainer int
		wantHostPort  int
		wantOK        bool
	}{
		{phase: "work", wantRole: "work", wantContainer: 19500, wantHostPort: 49152, wantOK: true},
		{phase: "work-rework", wantRole: "work", wantContainer: 19500, wantHostPort: 49152, wantOK: true},
		{phase: "gatekeeper", wantRole: "work", wantContainer: 19500, wantHostPort: 49152, wantOK: true},
		{phase: "qc", wantRole: "qc", wantContainer: 19500, wantHostPort: 49152, wantOK: true},
		{phase: "qc-rework", wantRole: "qc", wantContainer: 19500, wantHostPort: 49152, wantOK: true},
		{phase: "expert1", wantRole: "expert1", wantContainer: 19501, wantHostPort: 49161, wantOK: true},
		{phase: "expert1-review", wantRole: "expert1", wantContainer: 19501, wantHostPort: 49161, wantOK: true},
		{phase: "expert2", wantRole: "expert2", wantContainer: 19502, wantHostPort: 49162, wantOK: true},
	} {
		tc := tc
		t.Run(tc.phase, func(t *testing.T) {
			t.Parallel()

			role := target.Role(tc.phase)
			assert.Equal(t, tc.wantRole, role)
			containerPort, hostPort, ok := target.PluginPortForRole(role)
			assert.Equal(t, tc.wantContainer, containerPort)
			assert.Equal(t, tc.wantHostPort, hostPort)
			assert.Equal(t, tc.wantOK, ok)
		})
	}

	// A missing publication (linux unix-socket mode or an undiscovered expert port) is never "ok".
	unixTarget := &runner.NodeContainerTarget{HostOS: "linux"}
	containerPort, hostPort, ok := unixTarget.PluginPortForRole(sandboxruntime.NodeWorkRole)
	assert.Equal(t, sandboxruntime.ContainerPluginPort, containerPort)
	assert.Zero(t, hostPort)
	assert.False(t, ok)
	_, _, ok = unixTarget.PluginPortForRole(sandboxruntime.NodeExpert1Role)
	assert.False(t, ok)
	_, _, ok = unixTarget.PluginPortForRole("unknown-role")
	assert.False(t, ok)
}
