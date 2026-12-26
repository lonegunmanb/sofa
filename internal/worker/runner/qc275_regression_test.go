package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type qc275NerdctlCase struct {
	cfg         runConfig
	req         NodeExecutionRequest
	roots       *runRoots
	st          *runState
	staged      nodeContainerStartParams
	legacy      nodeContainerStartParams
	workHarness string
	qcHarness   string
	starts      int
	captured    []sandboxruntime.NodeContainerSpec
}

func newQC275NerdctlCase(t *testing.T) *qc275NerdctlCase {
	t.Helper()
	base := issue167ShortTempBase(t, "s275-")
	tc := &qc275NerdctlCase{
		cfg: runConfig{
			hostOS:      "linux",
			workHarness: harnessspec.HarnessConfig{Name: "work"},
			workSandbox: sandboxspec.SandboxConfig{
				Runtime: sandboxspec.NerdctlRuntime,
				Image:   "golang:1.27",
				Network: "bridge",
			},
		},
		req: NodeExecutionRequest{
			RunID:    "production-run",
			NodeAddr: "worker.docs",
			Epoch:    1,
			TempRoot: base,
			Worker:   workerspec.Config{WritablePaths: []string{"src/**"}},
		},
	}
	part := len(computeRunRoots(tc.req, &tc.cfg).execRoot) - len(base)
	tc.req.TempRoot = issue167ExactLengthDir(t, filepath.Join(base, "t"), 173-part)
	require.Len(t, computeRunRoots(tc.req, &tc.cfg).execRoot, 173)
	tc.req.BundleDir = issue167ExactLengthDir(t, filepath.Join(base, "b"), 45)
	require.NoError(t, os.MkdirAll(filepath.Join(tc.req.BundleDir, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tc.req.BundleDir, "config", "worker.hcl"), []byte("# staged bundle\n"), 0o644))
	tc.workHarness = issue167ExactLengthDir(t, filepath.Join(base, "wh"), 100)
	tc.qcHarness = issue167ExactLengthDir(t, filepath.Join(base, "qh"), 100)
	tc.installStubs(t)
	tc.prepareRootsAndParams(t)
	return tc
}

func (tc *qc275NerdctlCase) installStubs(t *testing.T) {
	t.Helper()
	origPrepare := prepareNodeHarnessDir
	t.Cleanup(func() { prepareNodeHarnessDir = origPrepare })
	prepareNodeHarnessDir = func(_ context.Context, cfg harnessspec.HarnessConfig, _ harnessinstaller.Platform, _ harnessinstaller.ResolveOptions) (string, error) {
		if cfg.Name == "qc" {
			return tc.qcHarness, nil
		}
		return tc.workHarness, nil
	}
	origStart := startNodeContainerFn
	t.Cleanup(func() { startNodeContainerFn = origStart })
	startNodeContainerFn = func(_ context.Context, _ sandboxruntime.Engine, spec sandboxruntime.NodeContainerSpec) (sandboxruntime.NodeContainerHandle, error) {
		tc.starts++
		tc.captured = append(tc.captured, spec)
		return sandboxruntime.NodeContainerHandle{ContainerName: "s275-node"}, nil
	}
}

func (tc *qc275NerdctlCase) prepareRootsAndParams(t *testing.T) {
	t.Helper()
	tc.roots = computeRunRoots(tc.req, &tc.cfg)
	t.Cleanup(tc.roots.clearContainerMountSources)
	require.NoError(t, createRunRootDirs(tc.roots, &tc.cfg))
	for _, name := range []string{".git", "src"} {
		require.NoError(t, os.MkdirAll(filepath.Join(tc.roots.workspaceDir, name), 0o700))
	}
	tc.st = &runState{
		cfg:              tc.cfg,
		req:              tc.req,
		roots:            *tc.roots,
		workWorkspaceDir: tc.roots.workspaceDir,
		workPlatform:     harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
	}
	require.NoError(t, stageRunBundle(tc.st))
	tc.staged = tc.st.nodeContainerStartParams(&harnessspec.HarnessConfig{Name: "qc"}, nil, nil)
	tc.legacy = tc.staged
	tc.legacy.SofaRORootDir = ""
	tc.legacy.SofaRWRootDir = ""
	tc.legacy.BundleDir = tc.req.BundleDir
	tc.legacy.ImportsDir = filepath.Join(tc.roots.execRoot, "imports")
	tc.legacy.ArtifactsDir = filepath.Join(tc.roots.execRoot, "artifacts")
	tc.legacy.SkillsRootDir = filepath.Join(tc.roots.execRoot, "skills")
	tc.legacy.WorkToolsDir = filepath.Join(tc.roots.execRoot, "tools", "work")
	tc.legacy.QCToolsDir = filepath.Join(tc.roots.execRoot, "tools", "qc")
	tc.legacy.WorkStoreDir = filepath.Join(tc.roots.execRoot, "work-session-store")
	tc.legacy.QCStoreDir = filepath.Join(tc.roots.execRoot, "qc-session-store")
	tc.legacy.WorkToolIPCDir = filepath.Join(tc.roots.execRoot, "tool-ipc", "work")
	tc.legacy.QCToolIPCDir = filepath.Join(tc.roots.execRoot, "tool-ipc", "qc")
	tc.legacy.QCReprosDir = filepath.Join(tc.roots.execRoot, "qc-repros")
	tc.legacy.PluginSocketDir = filepath.Join(tc.roots.execRoot, "plugin-sock")
}

func TestQC275NerdctlStagedMountLayoutFitsAndReachesLauncher(t *testing.T) {
	tc := newQC275NerdctlCase(t)
	require.NotEmpty(t, tc.roots.mountSourceDir, "nerdctl mount sources must use short worker-private symlinks")
	legacyBytes := issue167RenderedMountBytes(t, tc.legacy, tc.workHarness, tc.qcHarness)
	stagedBytes := issue167RenderedMountBytes(t, tc.staged, tc.workHarness, tc.qcHarness)
	require.Equal(t, 3976, legacyBytes)
	require.NotEmpty(t, tc.staged.SofaRORootDir)
	require.NotEmpty(t, tc.staged.SofaRWRootDir)
	require.LessOrEqual(t, stagedBytes, 2100, "dual-root staged nerdctl layout must be far below the legacy 4096-byte ceiling")
	require.Less(t, stagedBytes, legacyBytes)
	require.LessOrEqualf(t, stagedBytes, sandboxspec.ContainerdMountLabelByteLimit,
		"staged nerdctl layout must keep the legacy plan within budget: legacy=%d staged=%d", legacyBytes, stagedBytes)
	assertQC275DualRootMountIsolation(t, tc)
	assertQC275ShortMountAliasesResolve(t, tc)

	target, err := (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), tc.staged)
	require.NoError(t, err)
	require.NotNil(t, target)
	require.Equal(t, 1, tc.starts, "the fitting staged nerdctl plan must reach the launcher")
	require.Len(t, tc.captured, 1)
	launcherBytes := issue167LauncherMountLabelBytes(t, tc.captured[0])
	require.Equal(t, stagedBytes, launcherBytes, "launcher rendered mount label must match the preflight budget")
	require.LessOrEqual(t, launcherBytes, sandboxspec.ContainerdMountLabelByteLimit)
	assert.Equal(t, tc.staged.BundleDir, tc.captured[0].BundleDir)
	assert.Equal(t, tc.staged.WorkStoreDir, tc.captured[0].WorkSessionStoreDir)
	assert.Equal(t, tc.staged.PluginSocketDir, tc.captured[0].PluginSocketDir)
	assert.Equal(t, tc.staged.SofaRORootDir, tc.captured[0].SofaRORootDir)
	assert.Equal(t, tc.staged.SofaRWRootDir, tc.captured[0].SofaRWRootDir)

	aliasDir := tc.roots.mountSourceDir
	tc.roots.clearContainerMountSources()
	_, statErr := os.Stat(aliasDir)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "epoch cleanup must remove the short mount-source symlink directory")
}

func assertQC275DualRootMountIsolation(t *testing.T, tc *qc275NerdctlCase) {
	t.Helper()
	stagedSpec := newNodeContainerSpec(tc.staged, tc.workHarness, tc.qcHarness, tc.staged.PluginSocketDir, false, "", "")
	stagedDescriptors, err := sandboxruntime.NodeContainerMountDescriptors(stagedSpec, "")
	require.NoError(t, err)
	var sawRO, sawRW, sawHarness bool
	aliased := 0
	for i, descriptor := range stagedDescriptors {
		target := descriptor.Target
		for _, legacy := range []string{
			"/.sofa/bundle", "/.sofa/imports", "/.sofa/artifacts", "/.sofa/skills",
			"/.sofa/tools", "/.sofa/session-store", "/.sofa/tool-ipc", "/.sofa/plugin",
			"/.sofa/qc-repros", "/.sofa/prev_epoch", "/.sofa/harness/work", "/.sofa/harness/qc",
		} {
			assert.NotEqual(t, legacy, target, "dual-root layout must not mount legacy target %s", legacy)
		}
		switch target {
		case sandboxruntime.ContainerSofaRORoot:
			sawRO = true
			assert.True(t, descriptor.ReadOnly)
		case sandboxruntime.ContainerSofaRWRoot:
			sawRW = true
			assert.False(t, descriptor.ReadOnly)
		case sandboxruntime.ContainerHarnessSlotDir(0), sandboxruntime.ContainerHarnessSlotDir(1):
			sawHarness = true
			assert.True(t, descriptor.ReadOnly)
		}
		if strings.HasPrefix(target, "/workspace") {
			continue
		}
		if strings.HasPrefix(target, sandboxruntime.ContainerHarnessDir+"/") {
			assert.Contains(t, []string{filepath.Clean(tc.workHarness), filepath.Clean(tc.qcHarness)}, filepath.Clean(descriptor.Source))
			continue
		}
		if strings.HasPrefix(target, sandboxruntime.ContainerSofaRORoot) || strings.HasPrefix(target, sandboxruntime.ContainerSofaRWRoot) {
			resolved, evalErr := filepath.EvalSymlinks(descriptor.Source)
			require.NoError(t, evalErr, "mount %d source %q", i, descriptor.Source)
			assert.True(t, strings.HasPrefix(resolved, tc.roots.sofaRORoot+string(filepath.Separator)) ||
				strings.HasPrefix(resolved, tc.roots.sofaRWRoot+string(filepath.Separator)) ||
				resolved == tc.roots.sofaRORoot || resolved == tc.roots.sofaRWRoot,
				"mount %d source %q resolved outside staged dual roots: %q", i, descriptor.Source, resolved)
			aliased++
		}
	}
	assert.True(t, sawRO, "dual-root layout must mount /.sofa/ro read-only")
	assert.True(t, sawRW, "dual-root layout must mount /.sofa/rw read-write")
	assert.True(t, sawHarness, "dual-root layout must mount deduplicated harness slots")
	assert.GreaterOrEqual(t, aliased, 2, "both dual-root mounts must bind through short staged aliases")
}

func assertQC275ShortMountAliasesResolve(t *testing.T, tc *qc275NerdctlCase) {
	t.Helper()
	pairs := []struct{ path, target string }{
		{tc.staged.BundleDir, tc.roots.bundleDir},
		{tc.staged.ImportsDir, tc.roots.importsDir},
		{tc.staged.ArtifactsDir, tc.roots.artifactsDir},
		{tc.staged.SkillsRootDir, tc.roots.skillsRoot},
		{tc.staged.WorkToolsDir, tc.roots.workToolsDir},
		{tc.staged.QCToolsDir, tc.roots.qcToolsDir},
		{tc.staged.WorkStoreDir, tc.roots.workStoreDir},
		{tc.staged.QCStoreDir, tc.roots.qcStoreDir},
		{tc.staged.WorkToolIPCDir, tc.roots.workToolIPCDir},
		{tc.staged.QCToolIPCDir, tc.roots.qcToolIPCDir},
		{tc.staged.QCReprosDir, tc.roots.qcReprosDir},
		{tc.staged.PluginSocketDir, tc.roots.pluginSocketDir},
	}
	for _, pair := range pairs {
		assert.True(t, strings.HasPrefix(pair.path, tc.roots.mountSourceDir+string(filepath.Separator)), pair.path)
		resolved, err := filepath.EvalSymlinks(pair.path)
		require.NoError(t, err, pair.path)
		assert.Equal(t, pair.target, resolved, pair.path)
	}
}

func TestQC275HostQCSkillsKeepRoundLocalTrees(t *testing.T) {
	base := t.TempDir()
	bundle := filepath.Join(base, "input")
	writeQC275BundleSkills(t, bundle, "alpha", "beta")
	cfg := runConfig{
		workIsHost: true,
		qcIsHost:   true,
		qcSandbox:  sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime},
		hostOS:     "linux",
	}
	req := NodeExecutionRequest{BundleDir: bundle, TempRoot: base}
	st := &runState{cfg: cfg, req: req, roots: *computeRunRoots(req, &cfg)}
	qc := &workerspec.QCConfig{SkillDirectories: []string{"config/skills"}, DisabledSkills: []string{"alpha"}}

	for _, round := range []int{1, 2} {
		st.qcRound = round
		params := st.qcRoundParams(nil, "", qcRoundConvergence{})
		require.Empty(t, params.QCSkillsRoot, "host QC must not reuse the shared node-container skills root")
		skills, err := prepareQCRoundSkills(req, params, qc, cfg.qcSandbox)
		require.NoError(t, err)
		wantDir := filepath.Join(st.roots.execRoot, fmt.Sprintf("qc-skills-r%d", round))
		require.Equal(t, wantDir, skills.HostSkillsDir)
		assertQC275QCSkillsTreeHasBetaOnly(t, wantDir)
	}
	assertQC275ContainerQCSkillsRoot(t)
}

func writeQC275BundleSkills(t *testing.T, bundle string, names ...string) {
	t.Helper()
	for _, name := range names {
		dir := filepath.Join(bundle, "config", "skills", name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+name+"\n---\n"), 0o644))
	}
}

func assertQC275QCSkillsTreeHasBetaOnly(t *testing.T, root string) {
	t.Helper()
	_, err := os.Stat(filepath.Join(root, "dir-00", "beta", "SKILL.md"))
	require.NoError(t, err)
	_, alphaErr := os.Stat(filepath.Join(root, "dir-00", "alpha"))
	assert.ErrorIs(t, alphaErr, os.ErrNotExist)
}

func assertQC275ContainerQCSkillsRoot(t *testing.T) {
	t.Helper()
	base := t.TempDir()
	bundle := filepath.Join(base, "input")
	writeQC275BundleSkills(t, bundle, "alpha", "beta")
	cfg := runConfig{
		hostOS:      "linux",
		workSandbox: sandboxspec.SandboxConfig{Runtime: sandboxspec.DockerRuntime, Image: "alpine", Network: "bridge"},
		qcSandbox:   sandboxspec.SandboxConfig{Runtime: sandboxspec.DockerRuntime, Image: "alpine", Network: "bridge"},
	}
	req := NodeExecutionRequest{BundleDir: bundle, TempRoot: base}
	roots := computeRunRoots(req, &cfg)
	st := &runState{cfg: cfg, req: req, roots: *roots, nodeContainer: &NodeContainerTarget{}}
	st.initContainerDirs()
	st.qcRound = 1
	params := st.qcRoundParams(nil, "", qcRoundConvergence{})
	wantSkillsRoot := filepath.Join(roots.sofaRORoot, "skills", sandboxruntime.NodeQCRole)
	require.Equal(t, wantSkillsRoot, params.QCSkillsRoot)
	require.Equal(t, sandboxruntime.ContainerROSkillsDir+"/"+sandboxruntime.NodeQCRole, params.ContainerSkillsRoot)
	qc := &workerspec.QCConfig{SkillDirectories: []string{"config/skills"}, DisabledSkills: []string{"alpha"}}
	skills, err := prepareQCRoundSkills(req, params, qc, cfg.qcSandbox)
	require.NoError(t, err)
	require.Equal(t, wantSkillsRoot, skills.HostSkillsDir)
	assertQC275QCSkillsTreeHasBetaOnly(t, skills.HostSkillsDir)
}

func newQC275DiskControlPlane(t *testing.T) (*LocalNodeControlPlane, string, string) {
	t.Helper()
	root := t.TempDir()
	statePath := filepath.Join(root, "board.json")
	checkpointPath := filepath.Join(root, "checkpoints.json")
	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{
		InitialEpoch:        1,
		StatePath:           statePath,
		CheckpointStatePath: checkpointPath,
	})
	require.NoError(t, err)
	return cp, statePath, checkpointPath
}

func reloadQC275ControlPlane(t *testing.T, statePath, checkpointPath string) *LocalNodeControlPlane {
	t.Helper()
	cp, err := NewLocalNodeControlPlane(LocalNodeControlPlaneOptions{
		InitialEpoch:        1,
		StatePath:           statePath,
		CheckpointStatePath: checkpointPath,
	})
	require.NoError(t, err)
	return cp
}

func TestQC275CheckpointBeginLinearizesWithEpochAdvance(t *testing.T) {
	t.Run("stale begin after advance leaves no record", func(t *testing.T) {
		cp, statePath, checkpointPath := newQC275DiskControlPlane(t)
		require.NoError(t, cp.AdvanceEpoch(2))
		_, err := cp.BeginCheckpoint(t.Context(), 1, "sofa/node/epoch-1", strings.Repeat("a", 40), session.DiaryInput{Completed: []string{"edited docs"}})
		require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)
		records, listErr := reloadQC275ControlPlane(t, statePath, checkpointPath).ListCheckpoints(t.Context())
		require.NoError(t, listErr)
		require.Empty(t, records)
	})
	t.Run("winning begin persists nonzero timeline position", func(t *testing.T) {
		cp, statePath, checkpointPath := newQC275DiskControlPlane(t)
		seq, err := cp.BeginCheckpoint(t.Context(), 1, "sofa/node/epoch-1", strings.Repeat("a", 40), session.DiaryInput{Completed: []string{"edited docs"}})
		require.NoError(t, err)
		require.NotZero(t, seq)
		require.NoError(t, cp.AdvanceEpoch(2))
		records, listErr := reloadQC275ControlPlane(t, statePath, checkpointPath).ListCheckpoints(t.Context())
		require.NoError(t, listErr)
		require.Len(t, records, 1)
		require.Equal(t, seq, records[0].Seq)
		require.NotZero(t, records[0].TimelineSeq)
	})
	t.Run("overlapped begin and advance remain linearizable", func(t *testing.T) {
		for range 16 {
			assertQC275CheckpointOverlap(t)
		}
	})
}

func assertQC275CheckpointOverlap(t *testing.T) {
	t.Helper()
	cp, statePath, checkpointPath := newQC275DiskControlPlane(t)
	cp.mu.Lock()
	beginDone := make(chan error, 1)
	go func() {
		_, err := cp.BeginCheckpoint(t.Context(), 1, "sofa/node/epoch-1", strings.Repeat("a", 40), session.DiaryInput{Completed: []string{"edited docs"}})
		beginDone <- err
	}()
	advanceDone := make(chan error, 1)
	go func() { advanceDone <- cp.AdvanceEpoch(2) }()
	time.Sleep(10 * time.Millisecond)
	cp.mu.Unlock()
	beginErr := waitQC275Err(t, beginDone)
	require.NoError(t, waitQC275Err(t, advanceDone))
	records, err := reloadQC275ControlPlane(t, statePath, checkpointPath).ListCheckpoints(t.Context())
	require.NoError(t, err)
	if errors.Is(beginErr, checkpoint.ErrStaleEpoch) {
		require.Empty(t, records, "a fenced begin must leave no durable pending checkpoint")
		return
	}
	require.NoError(t, beginErr)
	require.Len(t, records, 1)
	require.NotZero(t, records[0].TimelineSeq, "a winning begin must persist a nonzero TimelineSeq")
}

func waitQC275Err(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for concurrent control-plane operation")
		return nil
	}
}

type qc275BindResult struct {
	sha string
	err error
}

func waitQC275Bind(t *testing.T, ch <-chan qc275BindResult) qc275BindResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for concurrent migration bind")
		return qc275BindResult{}
	}
}

func TestQC275ConcurrentMigrationBindReturnsAuthoritativeWinner(t *testing.T) {
	repoURL := "https://example.com/team/repo.git"
	branch := "sofa/node/epoch-1"
	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)
	for range 16 {
		cp, statePath, checkpointPath := newQC275DiskControlPlane(t)
		start := make(chan struct{})
		results := make(chan qc275BindResult, 2)
		for _, candidate := range []string{shaA, shaB} {
			go func(sha string) {
				<-start
				got, err := cp.BindMigrationStart(t.Context(), 1, repoURL, branch, sha)
				results <- qc275BindResult{sha: got, err: err}
			}(candidate)
		}
		close(start)
		first, second := waitQC275Bind(t, results), waitQC275Bind(t, results)
		require.NoError(t, first.err)
		require.NoError(t, second.err, "competing same-epoch bind must return the authoritative first winner")
		require.Equal(t, first.sha, second.sha)
		require.Contains(t, []string{shaA, shaB}, first.sha)

		reloaded := reloadQC275ControlPlane(t, statePath, checkpointPath)
		winning, ok, err := reloaded.GetMigrationStart(t.Context(), 1)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, first.sha, winning)
		loser := shaA
		if winning == shaA {
			loser = shaB
		}
		require.NoError(t, reloaded.RegisterCheckpointBranch(t.Context(), 1, repoURL, branch, winning))
		branchErr := reloaded.RegisterCheckpointBranch(t.Context(), 1, repoURL, branch, loser)
		require.Error(t, branchErr)
		assert.Contains(t, branchErr.Error(), winning)
	}
}

func TestQC275PluginSocketDirGatedByTransport(t *testing.T) {
	cases := []struct {
		name      string
		hostOS    string
		runtime   string
		wantMount bool
	}{
		{name: "linux uds docker", hostOS: "linux", runtime: sandboxspec.DockerRuntime, wantMount: true},
		{name: "linux uds nerdctl", hostOS: "linux", runtime: sandboxspec.NerdctlRuntime, wantMount: true},
		{name: "isolated kernel kata", hostOS: "linux", runtime: sandboxspec.KataRuntime, wantMount: false},
		{name: "windows tcp docker", hostOS: "windows", runtime: sandboxspec.DockerRuntime, wantMount: false},
		{name: "darwin tcp nerdctl", hostOS: "darwin", runtime: sandboxspec.NerdctlRuntime, wantMount: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertQC275PluginSocketTransport(t, tc.hostOS, tc.runtime, tc.wantMount)
		})
	}
}

func assertQC275PluginSocketTransport(t *testing.T, hostOS, runtimeName string, wantMount bool) {
	t.Helper()
	cfg := &runConfig{
		hostOS: hostOS,
		workSandbox: sandboxspec.SandboxConfig{
			Runtime: runtimeName,
			Image:   "alpine",
			Network: "bridge",
		},
	}
	req := NodeExecutionRequest{RunID: "run-plugin", NodeAddr: "worker.p", Epoch: 1, TempRoot: t.TempDir()}
	roots := computeRunRoots(req, cfg)
	t.Cleanup(roots.clearContainerMountSources)
	require.NoError(t, createRunRootDirs(roots, cfg))
	wantTCP := sandboxruntime.RequiresTCPPluginTransport(hostOS, runtimeName)
	require.Equal(t, !wantMount, wantTCP, "test matrix consistency")

	dialDir, err := preparePluginSocketDialDir(roots, cfg)
	require.NoError(t, err)
	roots.pluginSocketDialDir = dialDir
	if wantTCP {
		assert.Empty(t, dialDir)
		_, statErr := os.Stat(roots.pluginSocketDir)
		assert.ErrorIs(t, statErr, os.ErrNotExist, "TCP transport must not create sofa-rw/plugin")
	} else {
		require.NotEmpty(t, dialDir)
		t.Cleanup(func() { _ = os.Remove(dialDir) })
		target, readErr := os.Readlink(dialDir)
		require.NoError(t, readErr)
		assert.Equal(t, roots.pluginSocketDir, target)
		info, statErr := os.Stat(roots.pluginSocketDir)
		require.NoError(t, statErr)
		assert.True(t, info.IsDir())
	}

	st := &runState{cfg: *cfg, req: req, roots: *roots, workWorkspaceDir: roots.workspaceDir}
	params := st.nodeContainerStartParams(nil, nil, nil)
	if wantTCP {
		assert.Empty(t, params.PluginSocketDir)
	} else {
		require.NotEmpty(t, params.PluginSocketDir)
		resolved, evalErr := filepath.EvalSymlinks(params.PluginSocketDir)
		require.NoError(t, evalErr)
		assert.Equal(t, roots.pluginSocketDir, resolved)
	}

	spec := newNodeContainerSpec(params, t.TempDir(), t.TempDir(), params.PluginSocketDir, wantTCP, "", "")
	descriptors, err := sandboxruntime.NodeContainerMountDescriptors(spec, "")
	require.NoError(t, err)
	hasRWRoot := false
	for _, descriptor := range descriptors {
		assert.NotEqual(t, "/.sofa/plugin", descriptor.Target, "dual-root layout must not mount the legacy plugin directory")
		if descriptor.Target == sandboxruntime.ContainerSofaRWRoot {
			hasRWRoot = true
			assert.False(t, descriptor.ReadOnly)
		}
	}
	assert.True(t, hasRWRoot, "dual-root layout must always mount /.sofa/rw")
}
