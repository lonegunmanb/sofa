package runner_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/blob"
	harnessinstaller "github.com/lonegunmanb/sofa/internal/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	runner "github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
)

// hostQCFakeGitAdapter builds a realistic shallow clone so QC isolation assertions can inspect it.
type hostQCFakeGitAdapter struct {
	*fakeGitAdapter
	cloneSrcs []string
	cloneDsts []string
	syncCalls []string
}

func (h *hostQCFakeGitAdapter) EnsureSofaExclude(_ context.Context, workspaceDir string) error {
	infoDir := filepath.Join(workspaceDir, ".git", "info")
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(infoDir, "exclude"), []byte("/.sofa/\n"), 0o644)
}

func (h *hostQCFakeGitAdapter) CloneShallowSnapshot(_ context.Context, src, dest string) error {
	h.cloneSrcs = append(h.cloneSrcs, src)
	h.cloneDsts = append(h.cloneDsts, dest)
	if err := os.MkdirAll(filepath.Join(dest, ".git", "info"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dest, ".git", "shallow"), []byte("0000\n"), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dest, "README.md"), []byte("# clone\n"), 0o644)
}

func (h *hostQCFakeGitAdapter) SyncWorktreeChanges(_ context.Context, src, dest string) error {
	h.syncCalls = append(h.syncCalls, src+"->"+dest)
	return nil
}

// qcHostSandboxes returns a catalog whose QC phase runs on the host runtime.
func qcHostSandboxes() map[string]sandboxspec.SandboxConfig {
	catalog := testSandboxes()
	catalog["sandbox.host"] = sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"}
	catalog["sandbox.qc.host"] = sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"}
	return catalog
}

func normalizeArchForHost() string {
	switch goruntime.GOARCH {
	case "amd64", "arm64", "386", "arm":
		return goruntime.GOARCH
	}
	return "amd64"
}

func TestWorkerRunnerHostQCUsesShallowCloneWorkspace(t *testing.T) {
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}
	hostGit := &hostQCFakeGitAdapter{fakeGitAdapter: fakeGit}

	var (
		workReq    runner.SessionLaunchRequest
		qcReq      runner.SessionLaunchRequest
		qcCfg      harnessruntime.SessionConfig
		qcWS       string
		qcShallow  bool
		qcStateOK  bool
		qcExcluded bool
	)
	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				workReq = req
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "w-host-qc", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				qcReq = req
				qcWS = req.MountLayout.HostWorkspaceDir
				if info, statErr := os.Stat(filepath.Join(qcWS, ".git", "shallow")); statErr == nil && !info.IsDir() {
					qcShallow = true
				}
				importsOK := false
				if info, statErr := os.Stat(req.MountLayout.ImportsDir); statErr == nil && info.IsDir() {
					importsOK = true
				}
				artifactsOK := false
				if info, statErr := os.Stat(req.MountLayout.ArtifactsDir); statErr == nil && info.IsDir() {
					artifactsOK = true
				}
				qcStateOK = importsOK && artifactsOK
				if raw, readErr := os.ReadFile(filepath.Join(qcWS, ".git", "info", "exclude")); readErr == nil {
					qcExcluded = strings.Contains(string(raw), "/.sofa/")
				}
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					qcCfg = cfg
					return &scriptedSession{id: "qc-host", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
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

	workSandbox := baseSandboxRef("host")
	qcSandbox := baseSandboxRef("qc.host")
	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID: "run-host-qc", NodeAddr: "worker.hostqc", Epoch: 1,
		RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
		Sandboxes: qcHostSandboxes(), Harnesses: hostHarnesses(),
		TempRoot: t.TempDir(),
		Worker: workerspec.Config{
			Sandbox:      workSandbox,
			Harness:      baseHarnessRef("copilot"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Prompt:       cty.StringVal("go"),
			QC: &workerspec.QCConfig{
				Sandbox:     qcSandbox,
				Criteria:    cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
				MaxQCRounds: 1,
				Gatekeepers: []workerspec.GatekeeperConfig{{Name: "unit", Command: []string{"git", "status"}, WorkingDir: ".", Timeout: "1m"}},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)

	mainWS := workReq.MountLayout.HostWorkspaceDir
	require.NotEmpty(t, mainWS)
	require.NotEmpty(t, qcWS)
	assert.NotEqual(t, mainWS, qcWS, "QC must never be handed the main workspace")
	assert.Equal(t, "qc-workspace-r1", filepath.Base(qcWS))
	assert.Equal(t, filepath.Dir(mainWS), filepath.Dir(qcWS), "the QC clone must live beside the main workspace under execRoot")

	assert.True(t, qcShallow, "the QC clone must be a shallow clone (.git/shallow)")
	assert.True(t, qcStateOK, "the QC clone must carry .sofa/imports and .sofa/artifacts")
	assert.True(t, qcExcluded, "the QC clone must exclude /.sofa/")

	assert.Equal(t, ".", qcReq.MountLayout.WorkingDir)
	assert.Equal(t, qcWS, qcCfg.WorkingDirectory)
	assert.Equal(t, qcWS, qcReq.MountLayout.HostWorkspaceDir)
	assert.Equal(t, filepath.Join(qcWS, ".sofa", "imports"), qcReq.MountLayout.ImportsDir)
	assert.Equal(t, filepath.Join(qcWS, ".sofa", "artifacts"), qcReq.MountLayout.ArtifactsDir)

	// Gatekeepers run against the clone, never the main workspace.
	var qcGatekeepers int
	for _, call := range engine.calls {
		if call.HostWorkspaceDir == mainWS {
			continue
		}
		qcGatekeepers++
		assert.Equal(t, qcWS, call.HostWorkspaceDir)
		assert.Equal(t, filepath.Join(qcWS, ".sofa", "imports"), call.ImportsDir)
		assert.Equal(t, filepath.Join(qcWS, ".sofa", "artifacts"), call.ArtifactsDir)
	}
	assert.Equal(t, 1, qcGatekeepers, "the QC gatekeeper must run inside the clone")

	assert.Equal(t, []string{mainWS}, hostGit.cloneSrcs)
	assert.Equal(t, []string{mainWS + "->" + qcWS}, hostGit.syncCalls)

	// The main workspace must survive QC untouched and stay free of cloned QC scratch state.
	_, statErr := os.Stat(filepath.Join(mainWS, "README.md"))
	assert.True(t, os.IsNotExist(statErr), "clone content must not leak into the main workspace")
}

func TestWorkerRunnerHostQCDetectsTamper(t *testing.T) {
	ctx := context.Background()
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
					return &scriptedSession{id: "w-tamper", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
						return harnessruntime.TurnSummary{FinalContent: "done"}, nil
					}}, nil
				}}
			},
			func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
				clone := req.MountLayout.HostWorkspaceDir
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "qc-tamper", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						if writeErr := os.WriteFile(filepath.Join(clone, "tampered.txt"), []byte("x"), 0o644); writeErr != nil {
							return harnessruntime.TurnSummary{}, writeErr
						}
						invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
						return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
					}}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp, GitAdapter: hostGit, BlobStore: blobStore,
		SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID: "run-tamper", NodeAddr: "worker.tamper", Epoch: 1,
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
				Sandbox:     baseSandboxRef("qc.host"),
				Criteria:    cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
				MaxQCRounds: 1,
			},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "worker runner: qc workspace tampered during read-only QC round 1: tampered.txt")
	require.Equal(t, runner.StatusFailed, out.Status)
}

func TestWorkerRunnerMixedPhasePlatformsAndLaunchers(t *testing.T) {
	hostPlat := harnessinstaller.Platform{OS: goruntime.GOOS, Arch: normalizeArchForHost()}

	cases := []struct {
		name        string
		workSandbox string
		qcSandbox   string
		wantWork    harnessinstaller.Platform
		wantQC      harnessinstaller.Platform
	}{
		{
			name:        "host work with container QC",
			workSandbox: "host",
			qcSandbox:   "qc",
			wantWork:    hostPlat,
			wantQC:      harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
		},
		{
			name:        "container work with host QC",
			workSandbox: "work",
			qcSandbox:   "qc.host",
			wantWork:    harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
			wantQC:      hostPlat,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
			require.NoError(t, err)
			cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
			require.NoError(t, err)

			fakeGit := newFakeGitAdapter(shaBase)
			fakeGit.nextCommitSHAs = []string{shaCkpt1}
			hostGit := &hostQCFakeGitAdapter{fakeGitAdapter: fakeGit}

			var (
				workPlat harnessinstaller.Platform
				qcPlat   harnessinstaller.Platform
				workRuns int
			)
			launcher := &scriptedSessionLauncher{
				openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
					func(phase string, req runner.SessionLaunchRequest) harnessruntime.Opener {
						workPlat = req.Platform
						workRuns++
						assert.Equal(t, "work", phase)
						return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
							return &scriptedSession{id: "w-mixed", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
								return harnessruntime.TurnSummary{FinalContent: "done"}, nil
							}}, nil
						}}
					},
					func(phase string, req runner.SessionLaunchRequest) harnessruntime.Opener {
						qcPlat = req.Platform
						assert.Equal(t, "qc", phase)
						return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
							return &scriptedSession{id: "qc-mixed", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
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

			out, err := r.Run(ctx, runner.NodeExecutionRequest{
				RunID: "run-mixed", NodeAddr: "worker.mixed", Epoch: 1,
				RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
				Sandboxes: qcHostSandboxes(), Harnesses: hostHarnesses(),
				TempRoot: t.TempDir(),
				Worker: workerspec.Config{
					Sandbox:      baseSandboxRef(tc.workSandbox),
					Harness:      baseHarnessRef("copilot"),
					Model:        "gpt-5",
					SystemPrompt: cty.StringVal("sys"),
					Prompt:       cty.StringVal("go"),
					QC: &workerspec.QCConfig{
						Sandbox:     baseSandboxRef(tc.qcSandbox),
						Criteria:    cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
						MaxQCRounds: 1,
					},
				},
			})
			require.NoError(t, err)
			require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)
			require.Equal(t, 1, workRuns)
			require.Equal(t, tc.wantWork, workPlat, "work phase platform")
			require.Equal(t, tc.wantQC, qcPlat, "qc phase platform")
		})
	}
}

func TestWorkerRunnerHostQCRejectsNonHostGitAdapter(t *testing.T) {
	ctx := context.Background()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)

	fakeGit := newFakeGitAdapter(shaBase)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}

	launcher := &scriptedSessionLauncher{
		openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
			func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
				return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
					return &scriptedSession{id: "qc-nohost", cfg: cfg}, nil
				}}
			},
		},
	}

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane: cp, GitAdapter: fakeGit, BlobStore: blobStore,
		SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
	})
	require.NoError(t, err)

	out, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID: "run-nohost", NodeAddr: "worker.nohost", Epoch: 1,
		RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
		Sandboxes: qcHostSandboxes(), Harnesses: hostHarnesses(),
		TempRoot: t.TempDir(),
		Worker: workerspec.Config{
			Sandbox:      baseSandboxRef("host"),
			Harness:      baseHarnessRef("copilot"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Prompt:       cty.StringVal("go"),
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), runner.ErrHostWorkspaceGitUnsupported.Error())
	require.Equal(t, runner.StatusFailed, out.Status)
}

// TestWorkerRunnerMixedRuntimeQCSeesWorkState asserts that the host QC clone receives the exact
// Work-phase artifact and import bytes for both mixed-runtime directions. Container Work stores
// `.sofa/{artifacts,imports}` under the runner exec root, host Work stores them inside the
// workspace; both must reach the QC clone unchanged.
func TestWorkerRunnerMixedRuntimeQCSeesWorkState(t *testing.T) {
	const (
		artifactRel = "report.json"
		artifactVal = `{"status":"ok","tool":"work"}`
		importRel   = "dep.txt"
		importVal   = "pinned dependency payload"
	)

	cases := []struct {
		name        string
		workSandbox string
		hostWork    bool
	}{
		{name: "container work with host QC", workSandbox: "work", hostWork: false},
		{name: "host work with host QC", workSandbox: "host", hostWork: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tempRoot := t.TempDir()
			runID := "run-mixed-state"
			blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
			require.NoError(t, err)
			cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
			require.NoError(t, err)

			fakeGit := newFakeGitAdapter(shaBase)
			fakeGit.nextCommitSHAs = []string{shaCkpt1}
			hostGit := &hostQCFakeGitAdapter{fakeGitAdapter: fakeGit}

			var (
				workStateArtifacts string
				workStateImports   string
				qcArtifactBytes    []byte
				qcImportBytes      []byte
			)

			launcher := &scriptedSessionLauncher{
				openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
					func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
						return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
							return &scriptedSession{id: "w-state", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								if tc.hostWork {
									workStateArtifacts = filepath.Join(cfg.WorkingDirectory, filepath.FromSlash(workerspec.HostArtifactsRoot))
									workStateImports = filepath.Join(cfg.WorkingDirectory, filepath.FromSlash(workerspec.HostImportsRoot))
								} else {
									matches, globErr := filepath.Glob(filepath.Join(tempRoot, runID, "*", "artifacts"))
									require.NoError(t, globErr)
									require.Len(t, matches, 1)
									workStateArtifacts = matches[0]
									workStateImports = filepath.Join(filepath.Dir(matches[0]), "imports")
								}
								require.NoError(t, os.WriteFile(filepath.Join(workStateArtifacts, artifactRel), []byte(artifactVal), 0o644))
								require.NoError(t, os.WriteFile(filepath.Join(workStateImports, importRel), []byte(importVal), 0o644))
								invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
								return harnessruntime.TurnSummary{FinalContent: "done"}, nil
							}}, nil
						}}
					},
					func(_ string, req runner.SessionLaunchRequest) harnessruntime.Opener {
						qcArtifactBytes, _ = os.ReadFile(filepath.Join(req.MountLayout.ArtifactsDir, artifactRel))
						qcImportBytes, _ = os.ReadFile(filepath.Join(req.MountLayout.ImportsDir, importRel))
						return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
							return &scriptedSession{id: "qc-state", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
								return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
							}}, nil
						}}
					},
				},
			}

			r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
				ControlPlane: cp, GitAdapter: hostGit, BlobStore: blobStore,
				SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
			})
			require.NoError(t, err)

			out, err := r.Run(ctx, runner.NodeExecutionRequest{
				RunID: runID, NodeAddr: "worker.state", Epoch: 1,
				RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
				Sandboxes: qcHostSandboxes(), Harnesses: hostHarnesses(),
				TempRoot: tempRoot,
				Worker: workerspec.Config{
					Sandbox:      baseSandboxRef(tc.workSandbox),
					Harness:      baseHarnessRef("copilot"),
					Model:        "gpt-5",
					SystemPrompt: cty.StringVal("sys"),
					Prompt:       cty.StringVal("go"),
					QC: &workerspec.QCConfig{
						Sandbox:     baseSandboxRef("qc.host"),
						Criteria:    cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
						MaxQCRounds: 1,
					},
				},
			})
			require.NoError(t, err)
			require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)
			assert.Equal(t, artifactVal, string(qcArtifactBytes), "qc clone artifacts")
			assert.Equal(t, importVal, string(qcImportBytes), "qc clone imports")
		})
	}
}

// TestWorkerRunnerHostQCGatekeeperMutationIsTamper asserts that a gatekeeper which mutates the host
// QC clone can never become the state QC audits. The baseline is captured before the gatekeepers
// run, so the mutation is reported as tampering for both LLM QC rounds and gatekeeper-only rounds.
func TestWorkerRunnerHostQCGatekeeperMutationIsTamper(t *testing.T) {
	cases := []struct {
		name     string
		criteria cty.Value
	}{
		{name: "llm qc round", criteria: cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")})},
		{name: "gatekeeper only round", criteria: cty.NullVal(cty.Map(cty.String))},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tempRoot := t.TempDir()
			blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
			require.NoError(t, err)
			cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
			require.NoError(t, err)

			fakeGit := newFakeGitAdapter(shaBase)
			fakeGit.nextCommitSHAs = []string{shaCkpt1}
			hostGit := &hostQCFakeGitAdapter{fakeGitAdapter: fakeGit}

			var qcLaunched bool
			launcher := &scriptedSessionLauncher{
				openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
					func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
						return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
							return &scriptedSession{id: "w-gk", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
								return harnessruntime.TurnSummary{FinalContent: "done"}, nil
							}}, nil
						}}
					},
					func(_ string, _ runner.SessionLaunchRequest) harnessruntime.Opener {
						qcLaunched = true
						return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
							return &scriptedSession{id: "qc-gk", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
								return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
							}}, nil
						}}
					},
				},
			}

			engine := &mockSandboxEngine{
				onRun: func(spec sandboxruntime.GatekeeperRunSpec) {
					// Simulate a gatekeeper that rewrites an artifact and ignores the clean-tree rule.
					require.NoError(t, os.WriteFile(filepath.Join(spec.ArtifactsDir, "report.json"), []byte(`{"status":"forged"}`), 0o644))
				},
			}

			r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
				ControlPlane: cp, GitAdapter: hostGit, BlobStore: blobStore,
				SandboxEngine: engine, SessionLauncher: launcher,
			})
			require.NoError(t, err)

			out, err := r.Run(ctx, runner.NodeExecutionRequest{
				RunID: "run-gk-tamper", NodeAddr: "worker.gk", Epoch: 1,
				RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
				Sandboxes: qcHostSandboxes(), Harnesses: hostHarnesses(),
				TempRoot: tempRoot,
				Worker: workerspec.Config{
					Sandbox:      baseSandboxRef("host"),
					Harness:      baseHarnessRef("copilot"),
					Model:        "gpt-5",
					SystemPrompt: cty.StringVal("sys"),
					Prompt:       cty.StringVal("go"),
					QC: &workerspec.QCConfig{
						Sandbox:              baseSandboxRef("qc.host"),
						Criteria:             tc.criteria,
						MaxQCRounds:          1,
						MaxGatekeeperReworks: 0,
						Gatekeepers: []workerspec.GatekeeperConfig{{
							Name:             "mutator",
							Command:          []string{"true"},
							RequireCleanTree: false,
						}},
					},
				},
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "worker runner: qc workspace tampered during read-only QC round 1:")
			require.Equal(t, runner.StatusFailed, out.Status)
			assert.False(t, qcLaunched, "QC must not run against a mutated clone")
		})
	}
}

// TestWorkerRunnerHostQCGatekeeperTamperPrecedesGatekeeperOutcome asserts that a gatekeeper which
// mutates the host QC clone is always reported as tampering. The successful-gatekeeper exit was
// already covered; the error, rework, exhausted-fallback and plain-failure exits returned or
// published before the baseline was verified, so the tamper was silently ignored.
func TestWorkerRunnerHostQCGatekeeperTamperPrecedesGatekeeperOutcome(t *testing.T) {
	failure := func() *sandboxruntime.GatekeeperFailure {
		return &sandboxruntime.GatekeeperFailure{
			Name:             "mutator",
			Command:          []string{"false"},
			ExitCode:         1,
			ExpectedExitCode: 0,
		}
	}
	cases := []struct {
		name       string
		errs       []error
		failures   []*sandboxruntime.GatekeeperFailure
		reworks    int
		reworksSet bool
		fallback   *workerspec.FallbackConfig
	}{
		{name: "gatekeeper error", errs: []error{errors.New("gatekeeper runtime exploded")}},
		{name: "gatekeeper rework", failures: []*sandboxruntime.GatekeeperFailure{failure()}, reworks: 1, reworksSet: true},
		{
			name:       "gatekeeper exhausted fallback",
			failures:   []*sandboxruntime.GatekeeperFailure{failure()},
			reworksSet: true,
			fallback: &workerspec.FallbackConfig{
				Name:      "degraded",
				On:        []string{"gatekeeper_exhausted"},
				Target:    "worker.other",
				Artifacts: []string{"report"},
			},
		},
		{name: "gatekeeper plain failure", failures: []*sandboxruntime.GatekeeperFailure{failure()}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tempRoot := t.TempDir()
			blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
			require.NoError(t, err)
			cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
			require.NoError(t, err)

			fakeGit := newFakeGitAdapter(shaBase)
			fakeGit.nextCommitSHAs = []string{shaCkpt1}
			hostGit := &hostQCFakeGitAdapter{fakeGitAdapter: fakeGit}

			var qcLaunched bool
			// Opens by phase, not by call order: without the fix a tamper triggers a rework Work
			// turn, and a positional opener list would hand that turn the QC opener and deadlock.
			launcher := &scriptedSessionLauncher{
				openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
					func(phase string, req runner.SessionLaunchRequest) harnessruntime.Opener {
						if phase == "qc" {
							qcLaunched = true
							return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
								return &scriptedSession{id: "qc-gk-exit", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
									invokeToolMustOK(t, cfg, session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
									return harnessruntime.TurnSummary{FinalContent: "ok"}, nil
								}}, nil
							}}
						}
						return &scriptedOpener{onOpen: func(cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
							return &scriptedSession{id: "w-gk-exit", cfg: cfg, onTurn: func(_ string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								dir := req.MountLayout.ArtifactsDir
								require.NoError(t, os.MkdirAll(dir, 0o755))
								require.NoError(t, os.WriteFile(filepath.Join(dir, "report.json"), []byte(`{"status":"ok"}`), 0o644))
								invokeToolMustOK(t, cfg, session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
								return harnessruntime.TurnSummary{FinalContent: "done"}, nil
							}}, nil
						}}
					},
				},
			}

			engine := &mockSandboxEngine{
				errs:     tc.errs,
				failures: tc.failures,
				onRun: func(spec sandboxruntime.GatekeeperRunSpec) {
					require.NoError(t, os.WriteFile(filepath.Join(spec.ArtifactsDir, "report.json"), []byte(`{"status":"forged"}`), 0o644))
				},
			}

			r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
				ControlPlane: cp, GitAdapter: hostGit, BlobStore: blobStore,
				SandboxEngine: engine, SessionLauncher: launcher,
			})
			require.NoError(t, err)

			var fallbacks []workerspec.FallbackConfig
			if tc.fallback != nil {
				fallbacks = []workerspec.FallbackConfig{*tc.fallback}
			}
			out, err := r.Run(ctx, runner.NodeExecutionRequest{
				RunID: "run-gk-exit", NodeAddr: "worker.gk.exit", Epoch: 1,
				RepoURL: "https://github.com/acme/repo.git", BasedSource: "main",
				Sandboxes: qcHostSandboxes(), Harnesses: hostHarnesses(),
				TempRoot: tempRoot,
				Worker: workerspec.Config{
					Sandbox:      baseSandboxRef("host"),
					Harness:      baseHarnessRef("copilot"),
					Model:        "gpt-5",
					SystemPrompt: cty.StringVal("sys"),
					Prompt:       cty.StringVal("go"),
					Artifacts: map[string]workerspec.Artifact{
						"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
					},
					Fallbacks: fallbacks,
					QC: &workerspec.QCConfig{
						Sandbox:                 baseSandboxRef("qc.host"),
						Criteria:                cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
						MaxQCRounds:             1,
						MaxGatekeeperReworks:    tc.reworks,
						MaxGatekeeperReworksSet: tc.reworksSet,
						Gatekeepers: []workerspec.GatekeeperConfig{{
							Name:             "mutator",
							Command:          []string{"false"},
							RequireCleanTree: false,
						}},
					},
				},
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "worker runner: qc workspace tampered during read-only QC round 1:")
			require.Equal(t, runner.StatusFailed, out.Status)
			assert.Empty(t, out.FallbackArtifacts, "a tampered clone must never be published through a fallback")
			assert.Empty(t, out.FallbackName)
			assert.False(t, qcLaunched, "QC must not run against a mutated clone")
			assert.Len(t, launcher.requests, 1, "a tamper must not trigger a rework Work turn")
		})
	}
}
