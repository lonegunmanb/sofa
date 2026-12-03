package runner_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/blob"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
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

// TestWorkerRunnerContainerGatekeeperCleanTreeTamperIsRejected pins QC-003's masking case: a
// clean-tree gatekeeper restores the write it detected before reporting it, so only the engine's
// dirty-file report still carries the evidence. Container mode must fail the node immediately with
// the frozen text instead of degrading the violation into an ordinary rework round.
func TestWorkerRunnerContainerGatekeeperCleanTreeTamperIsRejected(t *testing.T) {
	h := newNestingHarness(t, nestingOptions{
		gatekeeperFailures: []*sandboxruntime.GatekeeperFailure{{
			Name:       "unit",
			DirtyFiles: []string{"allowed/forged.txt"},
		}},
		maxGatekeeperReworks: 2,
	})

	outcome, err := h.run(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "worker runner: qc workspace tampered during read-only QC round 1: workspace: allowed/forged.txt")
	assert.Equal(t, runner.StatusFailed, outcome.Status)
	require.Len(t, h.engine.calls, 1, "a restored clean-tree violation must fail before another gatekeeper command or rework round")
	require.Len(t, h.engine.stoppedContainers, 1, "a tampered node must still be torn down")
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
