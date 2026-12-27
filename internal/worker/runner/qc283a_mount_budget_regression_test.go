package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const qc283aNonRootImage = "registry.example/nonroot:1000"

type qc283aNearLimitFixture struct {
	cfg         runConfig
	req         NodeExecutionRequest
	roots       *runRoots
	params      nodeContainerStartParams
	workHarness string
	captured    []sandboxruntime.NodeContainerSpec
}

func qc283aStageNearLimitFixture(t *testing.T, runtimeName, base string) *qc283aNearLimitFixture {
	t.Helper()
	cacheDir := stage16FixtureDir(t, filepath.Join(base, "cache"))
	cacheMounts := []sandboxspec.MountSpec{{Source: cacheDir, Target: "/cache", ReadOnly: true}}
	writable := make([]string, 0, 11)
	for index := 0; index < 11; index++ {
		writable = append(writable, fmt.Sprintf("generated-dir-%02d/**", index))
	}
	cfg := runConfig{
		hostOS:      "linux",
		workHarness: harnessspec.HarnessConfig{Name: "work"},
		workSandbox: sandboxspec.SandboxConfig{
			Runtime: runtimeName,
			Image:   qc283aNonRootImage,
			Network: "bridge",
			Mounts:  cacheMounts,
		},
	}
	req := NodeExecutionRequest{
		RunID:     "qc283a-near-limit",
		NodeAddr:  "worker.qc283a",
		Epoch:     2,
		TempRoot:  base,
		BundleDir: filepath.Join(base, "bundle"),
		Worker:    workerspec.Config{WritablePaths: writable},
	}
	require.NoError(t, os.MkdirAll(filepath.Join(req.BundleDir, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(req.BundleDir, "config", "worker.hcl"), []byte("# bundle\n"), 0o644))
	roots := computeRunRoots(req, &cfg)
	t.Cleanup(roots.clearContainerMountSources)
	require.NoError(t, createRunRootDirs(roots, &cfg))
	stage16CreateWorkspace(t, roots.workspaceDir, writable)
	reproDir := filepath.Join(roots.sofaRWRoot, "qc-repros")
	require.NoError(t, os.MkdirAll(reproDir, 0o777))
	require.NoError(t, os.WriteFile(filepath.Join(reproDir, "r1_keep.go"), []byte("package qc\n"), 0o644))

	f := &qc283aNearLimitFixture{cfg: cfg, req: req, roots: roots}
	f.workHarness = issue167ExactLengthDir(t, filepath.Join(base, "wh"), 146)
	origPrepare := prepareNodeHarnessDir
	t.Cleanup(func() { prepareNodeHarnessDir = origPrepare })
	prepareNodeHarnessDir = func(context.Context, harnessspec.HarnessConfig, harnessinstaller.Platform, harnessinstaller.ResolveOptions) (string, error) {
		return f.workHarness, nil
	}
	origStart := startNodeContainerFn
	t.Cleanup(func() { startNodeContainerFn = origStart })
	startNodeContainerFn = func(_ context.Context, _ sandboxruntime.Engine, spec sandboxruntime.NodeContainerSpec) (sandboxruntime.NodeContainerHandle, error) {
		f.captured = append(f.captured, spec)
		return sandboxruntime.NodeContainerHandle{ContainerName: "qc283a-node"}, nil
	}
	st := &runState{
		cfg:              cfg,
		req:              req,
		roots:            *roots,
		workWorkspaceDir: roots.workspaceDir,
		workPlatform:     harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
	}
	require.NoError(t, stageRunBundle(st))
	f.params = st.nodeContainerStartParams(nil, nil, nil)
	f.params.Sandbox = cfg.workSandbox
	f.params.WritablePaths = writable
	f.params.SofaRORootDir = roots.sofaRORoot
	f.params.SofaRWRootDir = roots.sofaRWRoot
	f.params.QCReprosDir = roots.qcReprosDir
	return f
}

func TestQC283ADualRootNearLimitBudgetAndQCRepros(t *testing.T) {
	for _, runtimeName := range []string{sandboxspec.NerdctlRuntime, sandboxspec.KataRuntime} {
		t.Run(runtimeName, func(t *testing.T) {
			shortBase := stage16ShortTempBase(t, "qc283a-")
			probe := computeRunRoots(NodeExecutionRequest{
				RunID: "qc283a-near-limit", NodeAddr: "worker.qc283a", Epoch: 2, TempRoot: shortBase,
			}, &runConfig{})
			suffixLen := len(probe.execRoot) - len(shortBase)
			base := issue167ExactLengthDir(t, filepath.Join(shortBase, "b"), sandboxspec.WorstCaseMountHostPathBytes-suffixLen)
			stage16NerdctlTOML(t, base)
			f := qc283aStageNearLimitFixture(t, runtimeName, base)
			require.Len(t, f.roots.execRoot, sandboxspec.WorstCaseMountHostPathBytes)
			target, err := (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), f.params)
			require.NoError(t, err)
			require.NotNil(t, target)
			require.True(t, target.DualRoot)
			require.Len(t, f.captured, 1)
			spec := f.captured[0]
			assert.Equal(t, qc283aNonRootImage, spec.Sandbox.Image)
			descriptors, err := sandboxruntime.NodeContainerMountDescriptors(spec, "")
			require.NoError(t, err)
			runtimeBudget := sandboxspec.RenderedNerdctlMountBudgetForDriver(runtimeName, spec.Sandbox.Driver, descriptors)
			opts := sandboxspec.DualRootMountBudgetOptions{
				DistinctHarnesses: 1,
				WorkspaceRoot:     f.roots.workspaceDir,
			}
			planBudget := sandboxspec.DualRootNerdctlMountBudgetForDriver(
				runtimeName, spec.Sandbox.Driver, spec.Sandbox.Mounts, f.params.WritablePaths,
				len(f.roots.execRoot), opts,
			)
			assert.Equal(t, 17, planBudget.MountCount)
			assert.Equal(t, planBudget.MountCount, runtimeBudget.MountCount)
			assert.Equal(t, planBudget.LabelBytes, runtimeBudget.LabelBytes)
			assert.Greater(t, planBudget.LabelBytes, sandboxspec.ContainerdMountLabelByteLimit-200)
			assert.LessOrEqual(t, planBudget.LabelBytes, sandboxspec.ContainerdMountLabelByteLimit)
			require.NoError(t, sandboxspec.ValidateRenderedNerdctlMountBudgetForDriver(runtimeName, spec.Sandbox.Driver, descriptors))
			qc283aAssertDualRootQCRepros(t, f.roots, descriptors)
		})
	}
}

func qc283aAssertDualRootQCRepros(t *testing.T, roots *runRoots, descriptors []sandboxspec.MountDescriptor) {
	t.Helper()
	var rw *sandboxspec.MountDescriptor
	for index := range descriptors {
		if descriptors[index].Target == sandboxruntime.ContainerSofaRWRoot {
			rw = &descriptors[index]
		}
		assert.NotEqual(t, ContainerQCReprosDir, descriptors[index].Target)
		assert.NotEqual(t, "/.sofa/qc-repros", descriptors[index].Target)
	}
	require.NotNil(t, rw)
	assert.False(t, rw.ReadOnly)
	assert.Equal(t, roots.sofaRWRoot, rw.Source)
	_, err := os.Stat(filepath.Join(rw.Source, "qc-repros", "r1_keep.go"))
	require.NoError(t, err)
	assert.Equal(t, sandboxruntime.ContainerRWQCReprosDir, qcReprosPromptRootFor("docker", roots.qcReprosDir, true))
	env := withQCReprosEnv(map[string]string{"KEEP": "1"}, sandboxruntime.ContainerRWQCReprosDir)
	assert.Equal(t, sandboxruntime.ContainerRWQCReprosDir, env[QCReprosEnvVar])
	assert.Equal(t, "1", env["KEEP"])
	assert.Contains(t, qcReprosExtraMountsFor(roots.qcReprosDir, false, false), sandboxruntime.BindMount{
		Source: roots.qcReprosDir, Target: ContainerQCReprosDir, ReadOnly: false,
	})
	assert.Nil(t, qcReprosExtraMountsFor(roots.qcReprosDir, false, true))
}

type qc283aRecordingRunner struct {
	runs [][]string
}

func (r *qc283aRecordingRunner) Run(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
	r.runs = append(r.runs, slices.Clone(args))
	return "", "", 0, nil
}

func qc283aExecCommand(t *testing.T, args []string, container string) []string {
	t.Helper()
	index := slices.Index(args, container)
	require.GreaterOrEqual(t, index, 0, "missing container %q in %v", container, args)
	return slices.Clone(args[index+1:])
}

func qc283aSharedGatekeeperCommand(t *testing.T, runner *qc283aRecordingRunner, spec sandboxruntime.GatekeeperRunSpec, command []string) []string {
	t.Helper()
	runner.runs = nil
	engine := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{Runner: runner})
	failure, err := engine.RunGatekeepers(context.Background(), spec, []corespec.GatekeeperConfig{{
		Name: "qc283a-shared", Command: command, Timeout: "3s",
	}})
	require.NoError(t, err)
	require.Nil(t, failure)
	require.Len(t, runner.runs, 1)
	return qc283aExecCommand(t, runner.runs[0], spec.ExistingContainerName)
}

type qc283aToolCall struct {
	containerID string
	command     []string
}

func qc283aToolRecorder(calls *[]qc283aToolCall) func(string) toolruntime.ContainerExecFunc {
	return func(containerID string) toolruntime.ContainerExecFunc {
		return func(_ context.Context, _ string, command []string, _ map[string]string, _ []byte) (string, string, int, error) {
			*calls = append(*calls, qc283aToolCall{containerID: containerID, command: slices.Clone(command)})
			return `{"ok":true}`, "", 0, nil
		}
	}
}

func qc283aExternalBinding(program []string) toolruntime.ToolBinding {
	return toolruntime.ToolBinding{Spec: toolruntime.ToolSpecDTO{
		ID:         "read",
		Kind:       "external",
		Program:    program,
		InputType:  json.RawMessage(`["object",{}]`),
		OutputType: json.RawMessage(`["object",{"ok":"bool"}]`),
	}}
}

func qc283aInvokeExternal(t *testing.T, exec *toolruntime.Executor, calls *[]qc283aToolCall, program []string) qc283aToolCall {
	t.Helper()
	*calls = nil
	result, err := exec.Invoke(context.Background(), qc283aExternalBinding(program), []byte(`{}`))
	require.NoError(t, err)
	require.True(t, result.Accepted, result.ToolOutput.HandlerError)
	require.Len(t, *calls, 1)
	return (*calls)[0]
}

type qc283aSessionHandle struct {
	containerID string
}

func (h qc283aSessionHandle) Opener() harnessruntime.Opener { return nil }
func (h qc283aSessionHandle) ContainerID() string           { return h.containerID }
func (h qc283aSessionHandle) Close() error                  { return nil }

func TestQC283ASharedGatekeeperAndToolBundleResolution(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "workspace")
	sofaRO := filepath.Join(base, "sofa-ro")
	sofaRW := filepath.Join(base, "sofa-rw")
	bundle := filepath.Join(sofaRO, "bundle")
	imports := filepath.Join(sofaRO, "imports")
	artifacts := filepath.Join(sofaRW, "artifacts")
	for _, dir := range []string{ws, filepath.Join(bundle, "config"), imports, artifacts} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "config", "check.sh"), []byte("exit 0\n"), 0o644))

	gatekeeperSpec := sandboxruntime.GatekeeperRunSpec{
		Sandbox:               sandboxspec.SandboxConfig{Runtime: "docker", Image: qc283aNonRootImage, Network: "bridge"},
		HostOS:                "linux",
		HostWorkspaceDir:      ws,
		BundleDir:             bundle,
		ImportsDir:            imports,
		ArtifactsDir:          artifacts,
		ExistingContainerName: "qc283a-shared-node",
	}
	runner := &qc283aRecordingRunner{}
	assert.Equal(t, []string{"sh", sandboxruntime.ContainerROBundleDir + "/config/check.sh"},
		qc283aSharedGatekeeperCommand(t, runner, gatekeeperSpec, []string{"sh", "config/check.sh"}))
	assert.Equal(t, []string{"sh", sandboxruntime.ContainerROBundleDir + "/config/check.sh"},
		qc283aSharedGatekeeperCommand(t, runner, gatekeeperSpec, []string{"sh", "/.sofa/bundle/config/check.sh"}))

	calls := make([]qc283aToolCall, 0, 8)
	workerRunner := &WorkerRunner{deps: WorkerRunnerDeps{ToolExecFactory: qc283aToolRecorder(&calls)}}
	workIPC := filepath.Join(sofaRW, "tool-ipc", sandboxruntime.NodeWorkRole)
	qcIPC := filepath.Join(sofaRW, "tool-ipc", sandboxruntime.NodeQCRole)
	expertPaths := expertRolePathsForDualRoot(sofaRO, sofaRW, sandboxruntime.NodeExpert1Role)
	for _, dir := range []string{workIPC, qcIPC, expertPaths.ToolIPCDir} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	workExec, err := workerRunner.workAttemptToolExecutor(context.Background(), workAttemptParams{
		Req:               NodeExecutionRequest{BundleDir: bundle},
		WorkspaceDir:      ws,
		ImportsDir:        imports,
		ToolBindings:      []toolruntime.ToolBinding{qc283aExternalBinding([]string{"sh", "config/check.sh"})},
		ToolIPCDir:        workIPC,
		ContainerToolsDir: sandboxruntime.ContainerROToolsDir + "/" + sandboxruntime.NodeWorkRole,
	}, "qc283a-shared-node")
	require.NoError(t, err)
	qcReq := NodeExecutionRequest{BundleDir: bundle}
	qcExec, err := workerRunner.qcRoundToolExecutor(context.Background(), qcReq, qcRoundParams{
		QCSandbox:         sandboxspec.SandboxConfig{Runtime: "docker", Image: qc283aNonRootImage, Network: "bridge"},
		WorkspaceDir:      ws,
		ImportsDir:        imports,
		ToolIPCDir:        qcIPC,
		ContainerToolsDir: sandboxruntime.ContainerROToolsDir + "/" + sandboxruntime.NodeQCRole,
		Req:               qcReq,
	}, "qc283a-shared-node", []toolruntime.ToolBinding{qc283aExternalBinding([]string{"sh", "config/check.sh"})}, preparedSessionSkills{})
	require.NoError(t, err)
	expertExec, err := workerRunner.buildDuoExpertToolExecutor(context.Background(), duoReviewArbitrationParams{
		Req:          NodeExecutionRequest{BundleDir: bundle},
		ImportsDir:   imports,
		WorkspaceDir: ws,
		QCSandbox:    sandboxspec.SandboxConfig{Runtime: "docker", Image: qc283aNonRootImage, Network: "bridge"},
		DualRoot:     true,
		SofaRORoot:   sofaRO,
		SofaRWRoot:   sofaRW,
	}, resolvedDuoReviewExpert{
		Role:     sandboxruntime.NodeExpert1Role,
		Bindings: []toolruntime.ToolBinding{qc283aExternalBinding([]string{"sh", "config/check.sh"})},
		Paths:    expertPaths,
	}, qc283aSessionHandle{containerID: "qc283a-shared-node"}, ws, false)
	require.NoError(t, err)

	executors := map[string]*toolruntime.Executor{"work": workExec, "qc": qcExec, "expert": expertExec}
	for name, exec := range executors {
		call := qc283aInvokeExternal(t, exec, &calls, []string{"sh", "config/check.sh"})
		assert.Equal(t, []string{"sh", sandboxruntime.ContainerROBundleDir + "/config/check.sh"}, call.command, name)
		assert.Equal(t, "qc283a-shared-node", call.containerID, name)
		call = qc283aInvokeExternal(t, exec, &calls, []string{"sh", "/.sofa/bundle/config/check.sh"})
		assert.Equal(t, []string{"sh", sandboxruntime.ContainerROBundleDir + "/config/check.sh"}, call.command, name+" legacy")
	}

	require.NoError(t, os.MkdirAll(filepath.Join(ws, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "check.sh"), []byte("workspace\n"), 0o644))
	assert.Equal(t, []string{"sh", "config/check.sh"},
		qc283aSharedGatekeeperCommand(t, runner, gatekeeperSpec, []string{"sh", "config/check.sh"}))
	for name, exec := range executors {
		call := qc283aInvokeExternal(t, exec, &calls, []string{"sh", "config/check.sh"})
		assert.Equal(t, []string{"sh", "config/check.sh"}, call.command, name+" workspace precedence")
	}

	harnessDir := filepath.Join(base, "harness")
	require.NoError(t, os.MkdirAll(harnessDir, 0o755))
	descriptors, err := sandboxruntime.NodeContainerMountDescriptors(sandboxruntime.NodeContainerSpec{
		Sandbox:          gatekeeperSpec.Sandbox,
		HostOS:           "linux",
		HostWorkspaceDir: ws,
		BundleDir:        bundle,
		ImportsDir:       imports,
		ArtifactsDir:     artifacts,
		WorkHarnessDir:   harnessDir,
		QCHarnessDir:     harnessDir,
		SofaRORootDir:    sofaRO,
		SofaRWRootDir:    sofaRW,
	}, "")
	require.NoError(t, err)
	var roSource string
	for _, descriptor := range descriptors {
		assert.NotEqual(t, "/.sofa/bundle", descriptor.Target)
		assert.NotEqual(t, ContainerQCReprosDir, descriptor.Target)
		if strings.HasPrefix(descriptor.Target, "/.sofa/") {
			assert.True(t,
				descriptor.Target == sandboxruntime.ContainerSofaRORoot ||
					descriptor.Target == sandboxruntime.ContainerSofaRWRoot ||
					strings.HasPrefix(descriptor.Target, sandboxruntime.ContainerHarnessDir+"/"),
				"unexpected legacy alias mount target %q", descriptor.Target)
		}
		if descriptor.Target == sandboxruntime.ContainerSofaRORoot {
			roSource = descriptor.Source
			assert.True(t, descriptor.ReadOnly)
		}
	}
	require.Equal(t, sofaRO, roSource)
	assert.FileExists(t, filepath.Join(roSource, "bundle", "config", "check.sh"))
	reproDir := filepath.Join(sofaRW, "qc-repros")
	require.NoError(t, os.MkdirAll(reproDir, 0o777))
	require.NoError(t, os.WriteFile(filepath.Join(reproDir, "r1_keep.go"), []byte("package qc\n"), 0o644))
	qc283aAssertDualRootQCRepros(t, &runRoots{sofaRWRoot: sofaRW, qcReprosDir: reproDir}, descriptors)
}
