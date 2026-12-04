package runner_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/git"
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

// qcHostSandboxes returns a catalog containing a host-runtime worker sandbox.
func qcHostSandboxes() map[string]sandboxspec.SandboxConfig {
	catalog := testSandboxes()
	catalog["sandbox.host"] = sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"}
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
				Criteria:    cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
				MaxQCRounds: 1,
			},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "worker runner: qc workspace tampered during read-only QC round 1: tampered.txt")
	require.Equal(t, runner.StatusFailed, out.Status)
}

// TestWorkerRunnerWorkAndQCShareOnePlatform replaces the removed mixed-phase matrix: QC and
// Gatekeeper always run in the owning worker's sandbox, so both phases necessarily resolve the
// same target platform and the same launcher.
func TestWorkerRunnerWorkAndQCShareOnePlatform(t *testing.T) {
	hostPlat := harnessinstaller.Platform{OS: goruntime.GOOS, Arch: normalizeArchForHost()}
	containerPlat := harnessinstaller.Platform{OS: "linux", Arch: "amd64"}

	cases := []struct {
		name        string
		workSandbox string
		want        harnessinstaller.Platform
	}{
		{name: "host work sandbox", workSandbox: "host", want: hostPlat},
		{name: "container work sandbox", workSandbox: "work", want: containerPlat},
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

			r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
				ControlPlane: cp, GitAdapter: hostGit, BlobStore: blobStore,
				SandboxEngine: &mockSandboxEngine{}, SessionLauncher: launcher,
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
						Criteria:    cty.MapVal(map[string]cty.Value{"c": cty.StringVal("ok")}),
						MaxQCRounds: 1,
					},
				},
			})
			require.NoError(t, err)
			require.Equal(t, runner.StatusSucceeded, out.Status, out.FailureReason)
			require.Equal(t, 1, workRuns)
			require.Equal(t, tc.want, workPlat, "work phase platform")
			require.Equal(t, tc.want, qcPlat, "qc phase platform")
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

// TestWorkerRunnerQCSeesWorkState asserts that QC sees the exact Work-phase artifact and import
// bytes. Container Work stores `.sofa/{artifacts,imports}` under the runner exec root and mounts
// them into the QC container; host Work stores them inside the workspace and the QC clone copies
// that state. Both must reach QC unchanged.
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
		{name: "container work with container QC", workSandbox: "work", hostWork: false},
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

// initQCGitRepo creates a real repository with a committed `.gitignore` and a tracked source file,
// so the container QC restore contract is exercised against the actual Git CLI rather than a mock.
func initQCGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	qcGit(t, dir, "init", "-q")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("web/node_modules/\n__pycache__/\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
	qcGit(t, dir, "add", "-A")
	qcGitCommit(t, dir, "base")
	return dir
}

// qcGit runs git in dir and returns trimmed stdout.
func qcGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// qcBareGit runs a Git command against a bare repository through GIT_DIR, which the host's
// `safe.bareRepository=explicit` policy requires.
func qcBareGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_DIR="+dir)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// qcGitCommit commits with explicit author overrides so the test passes without a global identity.
func qcGitCommit(t *testing.T, dir, message string) string {
	t.Helper()
	return qcGit(t, dir,
		"-c", "user.name=sofa-test",
		"-c", "user.email=sofa-test@sofa.local",
		"-c", "commit.gpgsign=false",
		"commit", "--no-verify", "-m", message)
}

// TestContainerQCBoundaryAndRestorePreservesIgnoredCaches pins C3: the restore reverts tracked and
// untracked source edits while every `.gitignore`d tool cache written during the round survives.
func TestContainerQCBoundaryAndRestorePreservesIgnoredCaches(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for the container QC restore contract")
	}
	ctx := context.Background()
	dir := initQCGitRepo(t)
	adapter := git.NewCLIAdapter(git.CLIAdapterOptions{})

	preHead, err := adapter.HeadSHA(ctx, dir)
	require.NoError(t, err)
	boundary, err := adapter.CommitQCBoundary(ctx, dir, 1)
	require.NoError(t, err)
	assert.Equal(t, preHead, boundary.Anchor,
		"a clean worktree needs no synthetic boundary commit, so the anchor stays at HEAD")
	assert.False(t, boundary.Synthetic)

	// QC tooling writes an ignored cache, a tracked edit and a stray source file during the window.
	cachePath := filepath.Join(dir, "web", "node_modules", ".vite", "vitest", "results.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(cachePath), 0o755))
	require.NoError(t, os.WriteFile(cachePath, []byte(`{"numTotalTests":1}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // qc\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "internal", "gen"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "internal", "gen", "out.go"), []byte("package gen\n"), 0o644))

	restored, err := adapter.RestoreWorkspaceToCommit(ctx, dir, boundary)
	require.NoError(t, err)
	assert.Equal(t, []string{"internal/gen/out.go", "main.go"}, restored,
		"the warning payload must list exactly the reverted paths, sorted, and never the ignored cache")

	content, err := os.ReadFile(filepath.Join(dir, "main.go"))
	require.NoError(t, err)
	assert.Equal(t, "package main\n", string(content), "the tracked file must be back at its committed content")
	_, statErr := os.Stat(filepath.Join(dir, "internal", "gen", "out.go"))
	assert.True(t, os.IsNotExist(statErr), "the untracked source file must be cleaned, got %v", statErr)
	_, statErr = os.Stat(cachePath)
	assert.NoError(t, statErr, "the ignored tool cache written during the window must survive the restore")

	head, err := adapter.HeadSHA(ctx, dir)
	require.NoError(t, err)
	assert.Equal(t, boundary.Anchor, head)
	changed, err := adapter.StatusPaths(ctx, dir)
	require.NoError(t, err)
	assert.Empty(t, changed, "the restored worktree must be clean")
}

// TestContainerQCBoundaryRestorePreservesUncommittedWorkState pins C5: the QC boundary commit is a
// reset anchor for the exact pre-round worktree, so uncommitted Work survives the restore.
func TestContainerQCBoundaryRestorePreservesUncommittedWorkState(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for the container QC restore contract")
	}
	ctx := context.Background()
	dir := initQCGitRepo(t)
	adapter := git.NewCLIAdapter(git.CLIAdapterOptions{})

	// `complete_work` never commits, so the QC window opens on a dirty worktree.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // work\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "src", "feature.go"), []byte("package src\n"), 0o644))

	baseHead, err := adapter.HeadSHA(ctx, dir)
	require.NoError(t, err)
	boundary, err := adapter.CommitQCBoundary(ctx, dir, 2)
	require.NoError(t, err)
	require.True(t, git.IsValidCommitSHA(boundary.Anchor))
	assert.True(t, boundary.Synthetic, "a dirty worktree must be materialized as a boundary commit")
	assert.NotEqual(t, baseHead, boundary.Anchor)
	assert.Equal(t, baseHead, boundary.PreHead, "the pre-round head must be recorded for the rewind")

	// The QC round adds junk, deletes the untracked Work file and rewrites the tracked file.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "qc_junk.txt"), []byte("junk\n"), 0o644))
	require.NoError(t, os.Remove(filepath.Join(dir, "src", "feature.go")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // qc\n"), 0o644))

	restored, err := adapter.RestoreWorkspaceToCommit(ctx, dir, boundary)
	require.NoError(t, err)
	assert.Equal(t, []string{"main.go", "qc_junk.txt", "src/feature.go"}, restored)

	content, err := os.ReadFile(filepath.Join(dir, "main.go"))
	require.NoError(t, err)
	assert.Equal(t, "package main // work\n", string(content), "the pre-round Work edit must survive")
	feature, err := os.ReadFile(filepath.Join(dir, "src", "feature.go"))
	require.NoError(t, err, "the pre-round untracked Work file must be restored")
	assert.Equal(t, "package src\n", string(feature))
	_, statErr := os.Stat(filepath.Join(dir, "qc_junk.txt"))
	assert.True(t, os.IsNotExist(statErr), "QC junk must be cleaned, got %v", statErr)

	head, err := adapter.HeadSHA(ctx, dir)
	require.NoError(t, err)
	assert.Equal(t, baseHead, head,
		"the restore must rewind HEAD to the pre-round head so the boundary commit stays unpublished")
	assert.NotContains(t, qcGit(t, dir, "rev-list", "--all"), boundary.Anchor,
		"the synthetic boundary commit must be unreachable from every ref")
	changed, err := adapter.StatusPaths(ctx, dir)
	require.NoError(t, err)
	assert.Len(t, changed, 2,
		"the pre-round Work changes must stay staged so the next checkpoint publishes exactly them")
}

// TestContainerQCBoundaryStaysOutOfCheckpointAndPublishedHistory pins QC-001: the restore anchor is
// local bookkeeping and must never reach the remote checkpoint branch or the squashed work branch.
// A non-nested container run checkpoints and publishes exactly this workspace, so the test drives the
// real adapter over a real worktree and a real bare remote.
func TestContainerQCBoundaryStaysOutOfCheckpointAndPublishedHistory(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for the container QC restore contract")
	}
	ctx := context.Background()
	adapter := git.NewCLIAdapter(git.CLIAdapterOptions{})

	remote := t.TempDir()
	qcGit(t, remote, "init", "--bare", "-q")
	seed := t.TempDir()
	qcGit(t, seed, "init", "-q")
	require.NoError(t, os.WriteFile(filepath.Join(seed, ".gitignore"), []byte("node_modules/\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(seed, "main.go"), []byte("package main\n"), 0o644))
	qcGit(t, seed, "add", "-A")
	qcGitCommit(t, seed, "base")
	baseSHA := qcGit(t, seed, "rev-parse", "HEAD")
	qcGit(t, seed, "push", remote, "HEAD:refs/heads/main")
	qcBareGit(t, remote, "symbolic-ref", "HEAD", "refs/heads/main")

	work := filepath.Join(t.TempDir(), "work-workspace")
	qcGit(t, t.TempDir(), "clone", "-q", remote, work)
	qcGit(t, work, "config", "user.name", "sofa-test")
	qcGit(t, work, "config", "user.email", "sofa-test@sofa.local")
	qcGit(t, work, "config", "commit.gpgsign", "false")

	// The Work turn leaves an uncommitted edit, which is what the QC boundary must capture.
	require.NoError(t, os.WriteFile(filepath.Join(work, "main.go"), []byte("package main // work\n"), 0o644))
	boundary, err := adapter.CommitQCBoundary(ctx, work, 1)
	require.NoError(t, err)
	require.True(t, boundary.Synthetic)
	assert.Equal(t, baseSHA, boundary.PreHead)

	// The QC round writes junk and an ignored cache.
	require.NoError(t, os.WriteFile(filepath.Join(work, "qc_junk.txt"), []byte("junk\n"), 0o644))
	cachePath := filepath.Join(work, "node_modules", ".cache", "results.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(cachePath), 0o755))
	require.NoError(t, os.WriteFile(cachePath, []byte("{}"), 0o644))
	restored, err := adapter.RestoreWorkspaceToCommit(ctx, work, boundary)
	require.NoError(t, err)
	assert.Equal(t, []string{"qc_junk.txt"}, restored)
	assert.NotContains(t, qcGit(t, work, "rev-list", "--all"), boundary.Anchor,
		"the boundary commit must be unreachable as soon as the restore rewinds HEAD")

	// The ordinary checkpoint publishes the pre-round Work state to the epoch checkpoint branch.
	checkpointSHA, committed, err := adapter.CommitAllAndPush(ctx, work, remote, "main", "sofa checkpoint 1", git.AuthConfig{})
	require.NoError(t, err)
	require.True(t, committed, "the pre-round Work edit must still be committed by the checkpoint")
	assert.Equal(t, baseSHA, qcBareGit(t, remote, "rev-parse", "refs/heads/main~1"),
		"the checkpoint must be a direct child of the base commit, never of the QC boundary commit")
	remoteLog := qcBareGit(t, remote, "log", "--format=%s", "refs/heads/main")
	assert.NotContains(t, remoteLog, "sofa qc boundary",
		"the remote checkpoint branch must never contain a QC boundary commit")
	assert.Equal(t, "2", qcBareGit(t, remote, "rev-list", "--count", "refs/heads/main"))
	assert.NotContains(t, qcBareGit(t, remote, "rev-list", "refs/heads/main"), boundary.Anchor)

	// The final publication squashes BaseSHA..HEAD into one commit; the boundary must stay absent.
	squashedSHA, squashed, err := adapter.SquashCommitsSinceBase(ctx, work, baseSHA, checkpointSHA, "sofa(run) worker: epoch 1")
	require.NoError(t, err)
	require.True(t, squashed)
	assert.Equal(t, baseSHA, qcGit(t, work, "rev-parse", squashedSHA+"^"))
	assert.Equal(t, qcGit(t, work, "rev-parse", checkpointSHA+"^{tree}"), qcGit(t, work, "rev-parse", squashedSHA+"^{tree}"))
	assert.NotContains(t, qcGit(t, work, "rev-list", squashedSHA), boundary.Anchor,
		"the squashed work branch must not carry the QC boundary commit")
	assert.NoError(t, adapter.PushCommit(ctx, work, remote, "work", squashedSHA, "", git.AuthConfig{}))
	assert.NotContains(t, qcBareGit(t, remote, "rev-list", "refs/heads/work"), boundary.Anchor,
		"the published work branch must not carry the QC boundary commit")
}

// TestContainerQCRestoreReportsExactPathsAndRejectsLeftovers pins QC-005: the restore reports the
// exact path identities Git recorded and turns a path it could not remove into a restore failure.
func TestContainerQCRestoreReportsExactPathsAndRejectsLeftovers(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for the container QC restore contract")
	}
	ctx := context.Background()
	adapter := git.NewCLIAdapter(git.CLIAdapterOptions{})

	t.Run("whitespace filenames keep their identity", func(t *testing.T) {
		dir := initQCGitRepo(t)
		boundary, err := adapter.CommitQCBoundary(ctx, dir, 1)
		require.NoError(t, err)
		for _, name := range []string{" lead.txt", "trail.txt "} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644))
		}
		restored, err := adapter.RestoreWorkspaceToCommit(ctx, dir, boundary)
		require.NoError(t, err)
		assert.Equal(t, []string{" lead.txt", "trail.txt "}, restored,
			"Git filenames must be reported verbatim, never trimmed or collapsed")
		for _, name := range []string{" lead.txt", "trail.txt "} {
			_, statErr := os.Stat(filepath.Join(dir, name))
			assert.True(t, os.IsNotExist(statErr), "%q must be reverted, got %v", name, statErr)
		}
	})

	t.Run("a nested repository left behind is a restore failure", func(t *testing.T) {
		dir := initQCGitRepo(t)
		boundary, err := adapter.CommitQCBoundary(ctx, dir, 2)
		require.NoError(t, err)
		nested := filepath.Join(dir, "vendored", "lib")
		require.NoError(t, os.MkdirAll(nested, 0o755))
		qcGit(t, nested, "init", "-q")
		require.NoError(t, os.WriteFile(filepath.Join(nested, "lib.go"), []byte("package lib\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // qc\n"), 0o644))

		restored, err := adapter.RestoreWorkspaceToCommit(ctx, dir, boundary)
		require.Error(t, err, "a path the restore could not remove must never be reported as reverted")
		assert.Nil(t, restored)
		assert.Contains(t, err.Error(), "git qc workspace restore:")
		_, statErr := os.Stat(filepath.Join(nested, "lib.go"))
		assert.NoError(t, statErr, "single-force git clean intentionally skips a nested repository")
		content, readErr := os.ReadFile(filepath.Join(dir, "main.go"))
		require.NoError(t, readErr)
		assert.Equal(t, "package main\n", string(content),
			"the tracked edit must still be reverted by the failed restore")
	})
}

// TestContainerQCGuardSnapshotsOnlyArtifactsAndImports pins C1/C2: workspace mutations are not
// fatal, while the artifact and import roots still fail with the byte-exact frozen text.
func TestContainerQCGuardSnapshotsOnlyArtifactsAndImports(t *testing.T) {
	root := t.TempDir()
	workspaceDir := filepath.Join(root, "workspace")
	artifactsDir := filepath.Join(root, "artifacts")
	importsDir := filepath.Join(root, "imports")
	for _, dir := range []string{workspaceDir, artifactsDir, importsDir} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "seed.txt"), []byte("seed"), 0o644))
	}

	t.Run("workspace write passes", func(t *testing.T) {
		guard, err := runner.NewContainerQCGuardForTest(workspaceDir, artifactsDir, importsDir, 1, nil)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(workspaceDir, "qc_scratch.txt"), []byte("scratch"), 0o644))
		assert.NoError(t, guard.Verify(), "a workspace write must never fail the node any more")
	})

	t.Run("artifacts tamper is fatal", func(t *testing.T) {
		guard, err := runner.NewContainerQCGuardForTest(workspaceDir, artifactsDir, importsDir, 2, nil)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(artifactsDir, "forged.json"), []byte("{}"), 0o644))
		require.EqualError(t, guard.Verify(),
			"worker runner: qc workspace tampered during read-only QC round 2: artifacts: forged.json")
	})

	t.Run("imports tamper is fatal", func(t *testing.T) {
		guard, err := runner.NewContainerQCGuardForTest(workspaceDir, artifactsDir, importsDir, 3, nil)
		require.NoError(t, err)
		require.NoError(t, os.Remove(filepath.Join(importsDir, "seed.txt")))
		require.EqualError(t, guard.Verify(),
			"worker runner: qc workspace tampered during read-only QC round 3: imports: seed.txt")
	})
}

// TestContainerQCGuardDetectsProtectedRootMutations pins C2's `.` path for a mutated, re-typed or
// removed `artifacts` / `imports` root, which descendant comparison alone cannot observe.
func TestContainerQCGuardDetectsProtectedRootMutations(t *testing.T) {
	root := t.TempDir()
	workspaceDir := filepath.Join(root, "workspace")
	artifactsDir := filepath.Join(root, "artifacts")
	importsDir := filepath.Join(root, "imports")
	for _, dir := range []string{workspaceDir, artifactsDir, importsDir} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(workspaceDir, "seed.txt"), []byte("seed"), 0o644))

	t.Run("artifacts root mode change is fatal", func(t *testing.T) {
		guard, err := runner.NewContainerQCGuardForTest(workspaceDir, artifactsDir, importsDir, 1, nil)
		require.NoError(t, err)
		require.NoError(t, os.Chmod(artifactsDir, 0o700))
		require.EqualError(t, guard.Verify(),
			"worker runner: qc workspace tampered during read-only QC round 1: artifacts: .")
		require.NoError(t, os.Chmod(artifactsDir, 0o755))
	})

	t.Run("imports root removal is fatal", func(t *testing.T) {
		guard, err := runner.NewContainerQCGuardForTest(workspaceDir, artifactsDir, importsDir, 2, nil)
		require.NoError(t, err)
		require.NoError(t, os.Remove(importsDir))
		require.EqualError(t, guard.Verify(),
			"worker runner: qc workspace tampered during read-only QC round 2: imports: .")
		require.NoError(t, os.Mkdir(importsDir, 0o755))
	})

	t.Run("artifacts root replaced by a regular file is fatal", func(t *testing.T) {
		guard, err := runner.NewContainerQCGuardForTest(workspaceDir, artifactsDir, importsDir, 3, nil)
		require.NoError(t, err)
		require.NoError(t, os.Remove(artifactsDir))
		require.NoError(t, os.WriteFile(artifactsDir, []byte("forged"), 0o644))
		require.EqualError(t, guard.Verify(),
			"worker runner: qc workspace tampered during read-only QC round 3: artifacts: .")
		require.NoError(t, os.Remove(artifactsDir))
		require.NoError(t, os.Mkdir(artifactsDir, 0o755))
	})

	t.Run("host runtime keeps its descendant-only snapshot", func(t *testing.T) {
		guard, err := runner.NewHostQCGuardForTest(workspaceDir, artifactsDir, importsDir, 4)
		require.NoError(t, err)
		require.NoError(t, os.Chmod(importsDir, 0o700))
		assert.NoError(t, guard.Verify(), "host-runtime QC semantics must stay unchanged")
		require.NoError(t, os.Chmod(importsDir, 0o755))
	})
}

// unavailableRestoreErr is the exact C7 text for a node whose Git adapter cannot restore the
// audited workspace.
const unavailableRestoreErr = "git adapter does not support container qc workspace restore"

// TestContainerQCGuardRestoreOutcomes pins C7: every unavailable or failed restore warns exactly once
// and never fails the node, while a real restore reports the reverted paths once.
func TestContainerQCGuardRestoreOutcomes(t *testing.T) {
	root := t.TempDir()
	workspaceDir := filepath.Join(root, "workspace")
	artifactsDir := filepath.Join(root, "artifacts")
	importsDir := filepath.Join(root, "imports")
	for _, dir := range []string{workspaceDir, artifactsDir, importsDir} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	ctx := context.Background()

	collect := func(t *testing.T) (*[]string, func(string, string)) {
		t.Helper()
		var warnings []string
		return &warnings, func(_, text string) { warnings = append(warnings, text) }
	}

	t.Run("no restorer configured", func(t *testing.T) {
		guard, err := runner.NewContainerQCGuardForTest(workspaceDir, artifactsDir, importsDir, 1, nil)
		require.NoError(t, err)
		warnings, warn := collect(t)
		outcome := guard.Restore(ctx, 1, warn)
		assert.True(t, outcome.Failed)
		assert.Empty(t, outcome.Restored)
		require.Len(t, *warnings, 1, "an unavailable restore must warn exactly once")
		assert.Equal(t, "worker runner: container qc round 1: restore workspace failed: "+unavailableRestoreErr, (*warnings)[0])
	})

	t.Run("boundary commit failure", func(t *testing.T) {
		guard, err := runner.NewContainerQCGuardForTest(workspaceDir, artifactsDir, importsDir, 2, nil)
		require.NoError(t, err)
		guard.SetBoundaryErrorForTest(errors.New("boom"))
		warnings, warn := collect(t)
		outcome := guard.Restore(ctx, 2, warn)
		assert.True(t, outcome.Failed)
		require.Len(t, *warnings, 1)
		assert.Equal(t, "worker runner: container qc round 2: restore workspace failed: boom", (*warnings)[0])
	})

	t.Run("empty anchor", func(t *testing.T) {
		guard, err := runner.NewContainerQCGuardForTest(workspaceDir, artifactsDir, importsDir, 3, &scriptedQCWorkspaceRestorer{})
		require.NoError(t, err)
		guard.SetBoundaryForTest(git.QCBoundary{})
		warnings, warn := collect(t)
		outcome := guard.Restore(ctx, 3, warn)
		assert.True(t, outcome.Failed)
		require.Len(t, *warnings, 1)
		assert.Contains(t, (*warnings)[0], "no restore anchor returned")
	})

	t.Run("restore error", func(t *testing.T) {
		restorer := &scriptedQCWorkspaceRestorer{restoreErr: errors.New("reset exploded")}
		guard, err := runner.NewContainerQCGuardForTest(workspaceDir, artifactsDir, importsDir, 4, restorer)
		require.NoError(t, err)
		warnings, warn := collect(t)
		outcome := guard.Restore(ctx, 4, warn)
		assert.True(t, outcome.Failed)
		require.Len(t, *warnings, 1)
		assert.Equal(t, "worker runner: container qc round 4: restore workspace failed: reset exploded", (*warnings)[0])
	})

	t.Run("successful restore reports sorted paths once", func(t *testing.T) {
		restorer := &scriptedQCWorkspaceRestorer{restored: []string{"b.go", "a.go", "b.go"}}
		guard, err := runner.NewContainerQCGuardForTest(workspaceDir, artifactsDir, importsDir, 5, restorer)
		require.NoError(t, err)
		warnings, warn := collect(t)
		outcome := guard.Restore(ctx, 5, warn)
		assert.False(t, outcome.Failed)
		assert.Equal(t, []string{"b.go", "a.go", "b.go"}, outcome.Restored)
		require.Len(t, *warnings, 1)
		assert.Equal(t, "worker runner: container qc round 5 restored workspace changes: a.go, b.go", (*warnings)[0])
	})

	t.Run("clean window stays silent", func(t *testing.T) {
		restorer := &scriptedQCWorkspaceRestorer{}
		guard, err := runner.NewContainerQCGuardForTest(workspaceDir, artifactsDir, importsDir, 6, restorer)
		require.NoError(t, err)
		warnings, warn := collect(t)
		outcome := guard.Restore(ctx, 6, warn)
		assert.False(t, outcome.Failed)
		assert.Empty(t, *warnings, "an ignored-cache-only window must not warn")
	})
}

// scriptedQCWorkspaceRestorer scripts one container QC restore without touching Git.
type scriptedQCWorkspaceRestorer struct {
	restored   []string
	restoreErr error
}

func (s *scriptedQCWorkspaceRestorer) CommitQCBoundary(_ context.Context, _ string, _ int) (git.QCBoundary, error) {
	return git.QCBoundary{Anchor: strings.Repeat("a", 40), PreHead: strings.Repeat("b", 40)}, nil
}

func (s *scriptedQCWorkspaceRestorer) RestoreWorkspaceToCommit(_ context.Context, _ string, _ git.QCBoundary) ([]string, error) {
	if s.restoreErr != nil {
		return nil, s.restoreErr
	}
	return s.restored, nil
}
