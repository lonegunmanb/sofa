package runner

import (
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"

	arbitratorspec "github.com/lonegunmanb/sofa/internal/arbitrator/spec"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertPathPerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	if goruntime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	require.NoError(t, err, path)
	assert.Equal(t, want, info.Mode().Perm(), path)
}

func TestDualRootContainerLayoutAndPermissions(t *testing.T) {
	cfg := &runConfig{
		workIsHost: false,
		hostOS:     "linux",
		duo:        &arbitratorspec.DuoReviewConfig{},
	}
	req := NodeExecutionRequest{
		RunID:    "run-dual-root",
		NodeAddr: "worker.a",
		Epoch:    1,
		TempRoot: t.TempDir(),
	}
	roots := computeRunRoots(req, cfg)
	t.Cleanup(roots.clearContainerMountSources)
	require.NoError(t, createRunRootDirs(roots, cfg))

	assertPathPerm(t, roots.execRoot, 0o700)
	assertPathPerm(t, roots.sofaRORoot, 0o755)
	assertPathPerm(t, roots.sofaRWRoot, 0o755)
	for _, dir := range []string{
		roots.toolIPCRoot,
		roots.workToolIPCDir,
		roots.qcToolIPCDir,
		roots.expert1Paths.ToolIPCDir,
		roots.expert2Paths.ToolIPCDir,
	} {
		assertPathPerm(t, dir, 0o711)
	}
	assertPathPerm(t, roots.qcReprosDir, 0o777)

	execRoot := roots.execRoot
	assert.Equal(t, filepath.Join(execRoot, "sofa-ro", "bundle"), roots.bundleDir)
	assert.Equal(t, filepath.Join(execRoot, "sofa-ro", "prev_epoch"), roots.previousEpochDir)
	assert.Equal(t, filepath.Join(execRoot, "sofa-ro", "imports"), roots.importsDir)
	assert.Equal(t, filepath.Join(execRoot, "sofa-ro", "skills"), roots.skillsRoot)
	assert.Equal(t, filepath.Join(execRoot, "sofa-ro", "skills", "work"), roots.workSkillsRoot)
	assert.Equal(t, filepath.Join(execRoot, "sofa-ro", "skills", "qc"), roots.qcSkillsRoot)
	assert.Equal(t, filepath.Join(execRoot, "sofa-ro", "skills", "expert1"), roots.expert1Paths.SkillsDir)
	assert.Equal(t, filepath.Join(execRoot, "sofa-ro", "tools", "work"), roots.workToolsDir)
	assert.Equal(t, filepath.Join(execRoot, "sofa-ro", "tools", "qc"), roots.qcToolsDir)
	assert.Equal(t, filepath.Join(execRoot, "sofa-ro", "tools", "expert2"), roots.expert2Paths.ToolsDir)
	assert.Equal(t, filepath.Join(execRoot, "sofa-rw", "artifacts"), roots.artifactsDir)
	assert.Equal(t, filepath.Join(execRoot, "sofa-rw", "session-store", "work"), roots.workStoreDir)
	assert.Equal(t, filepath.Join(execRoot, "sofa-rw", "session-store", "qc"), roots.qcStoreDir)
	assert.Equal(t, filepath.Join(execRoot, "sofa-rw", "session-store", "expert1"), roots.expert1Paths.StoreDir)
	assert.Equal(t, filepath.Join(execRoot, "sofa-rw", "tool-ipc"), roots.toolIPCRoot)
	assert.Equal(t, filepath.Join(execRoot, "sofa-rw", "qc-repros"), roots.qcReprosDir)
	assert.Equal(t, filepath.Join(execRoot, "sofa-rw", "plugin"), roots.pluginSocketDir)

	for _, dir := range []string{
		roots.bundleDir, roots.previousEpochDir, roots.importsDir, roots.artifactsDir,
		roots.workStoreDir, roots.qcStoreDir, roots.workToolsDir, roots.qcToolsDir,
		roots.skillsRoot, roots.workSkillsRoot, roots.qcSkillsRoot, roots.pluginSocketDir,
		roots.expert1Paths.StoreDir, roots.expert1Paths.ToolsDir, roots.expert1Paths.SkillsDir,
		roots.expert2Paths.StoreDir, roots.expert2Paths.ToolsDir, roots.expert2Paths.SkillsDir,
	} {
		info, err := os.Stat(dir)
		require.NoError(t, err, dir)
		assert.True(t, info.IsDir(), dir)
	}

	st := &runState{roots: *roots, cfg: *cfg}
	params := st.nodeContainerStartParams(nil, nil, nil)
	assert.Equal(t, roots.skillsRoot, params.SkillsRootDir)
	assert.Empty(t, params.BundleDir, "an absent bundle must not add a legacy /.sofa/bundle mount")
	st.req.BundleDir = roots.bundleDir
	params = st.nodeContainerStartParams(nil, nil, nil)
	assert.Equal(t, roots.bundleDir, params.BundleDir)
	assert.Equal(t, roots.importsDir, params.ImportsDir)
	assert.Equal(t, roots.artifactsDir, params.ArtifactsDir)
	assert.Equal(t, roots.workStoreDir, params.WorkStoreDir)
	assert.Equal(t, roots.qcStoreDir, params.QCStoreDir)
	assert.Equal(t, roots.workSkillsRoot, filepath.Join(params.SkillsRootDir, sandboxruntime.NodeWorkRole))
	assert.Equal(t, roots.qcSkillsRoot, filepath.Join(params.SkillsRootDir, sandboxruntime.NodeQCRole))
}

func TestStageBundleDirRejectsSymlinks(t *testing.T) {
	t.Run("nested symlink", func(t *testing.T) {
		src := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(src, "config"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(src, "config", "ok.txt"), []byte("ok"), 0o644))
		require.NoError(t, os.Symlink(
			filepath.Join(src, "config", "ok.txt"),
			filepath.Join(src, "config", "link.txt"),
		))
		dest := filepath.Join(t.TempDir(), "bundle")
		err := stageBundleDir(src, dest)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "symlink")
		_, statErr := os.Lstat(filepath.Join(dest, "config", "link.txt"))
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	})
	t.Run("source root symlink", func(t *testing.T) {
		real := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(real, "ok.txt"), []byte("ok"), 0o644))
		linkDir := filepath.Join(t.TempDir(), "bundle-link")
		require.NoError(t, os.Symlink(real, linkDir))
		err := stageBundleDir(linkDir, filepath.Join(t.TempDir(), "bundle"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "symlink")
	})
}

func newBundleSource(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(src, "config", "skills", "alpha"), 0o700))
	plainPath := filepath.Join(src, "config", "plain.txt")
	require.NoError(t, os.WriteFile(plainPath, []byte("plain"), 0o644))
	require.NoError(t, os.Chmod(plainPath, 0o644))
	execPath := filepath.Join(src, "config", "skills", "alpha", "run.sh")
	require.NoError(t, os.WriteFile(execPath, []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.Chmod(execPath, 0o755))
	return src
}

func hardlinkSupported(t *testing.T, dir string) bool {
	t.Helper()
	if goruntime.GOOS == "windows" {
		return false
	}
	probeSrc := filepath.Join(dir, "hardlink-probe-src")
	probeDst := filepath.Join(dir, "hardlink-probe-dst")
	if err := os.WriteFile(probeSrc, []byte("probe"), 0o600); err != nil {
		return false
	}
	t.Cleanup(func() {
		_ = os.Remove(probeSrc)
		_ = os.Remove(probeDst)
	})
	return os.Link(probeSrc, probeDst) == nil
}

func TestStageBundleDirCopiesAndFallsBack(t *testing.T) {
	t.Run("hardlink preferred", func(t *testing.T) {
		src := newBundleSource(t)
		dest := filepath.Join(t.TempDir(), "bundle")
		require.NoError(t, stageBundleDir(src, dest))
		plainDest := filepath.Join(dest, "config", "plain.txt")
		got, err := os.ReadFile(plainDest)
		require.NoError(t, err)
		assert.Equal(t, "plain", string(got))
		if goruntime.GOOS != "windows" {
			assertPathPerm(t, plainDest, 0o644)
			assertPathPerm(t, filepath.Join(dest, "config", "skills", "alpha", "run.sh"), 0o755)
			assertPathPerm(t, filepath.Join(dest, "config", "skills", "alpha"), 0o755)
		}
		if hardlinkSupported(t, filepath.Dir(dest)) {
			srcInfo, srcErr := os.Stat(filepath.Join(src, "config", "plain.txt"))
			require.NoError(t, srcErr)
			destInfo, destErr := os.Stat(plainDest)
			require.NoError(t, destErr)
			assert.True(t, os.SameFile(srcInfo, destInfo), "already-normalized bundle files should be hardlinked")
		}
	})
	t.Run("copy fallback when link fails", func(t *testing.T) {
		src := newBundleSource(t)
		orig := stageBundleLinkFn
		t.Cleanup(func() { stageBundleLinkFn = orig })
		linkCalls := 0
		stageBundleLinkFn = func(oldname, newname string) error {
			linkCalls++
			return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: errors.New("cross-device link")}
		}
		dest := filepath.Join(t.TempDir(), "bundle")
		require.NoError(t, stageBundleDir(src, dest))
		assert.GreaterOrEqual(t, linkCalls, 2)
		got, err := os.ReadFile(filepath.Join(dest, "config", "plain.txt"))
		require.NoError(t, err)
		assert.Equal(t, "plain", string(got))
		if goruntime.GOOS != "windows" {
			assertPathPerm(t, filepath.Join(dest, "config", "plain.txt"), 0o644)
			assertPathPerm(t, filepath.Join(dest, "config", "skills", "alpha", "run.sh"), 0o755)
		}
	})
}

func TestStageBundleDirNormalizesModesWithoutMutatingSource(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "input")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "config"), 0o700))

	configPath := filepath.Join(src, "config", "worker.hcl")
	configBytes := []byte("# owner-only config\n")
	require.NoError(t, os.WriteFile(configPath, configBytes, 0o600))
	require.NoError(t, os.Chmod(configPath, 0o600))

	scriptPath := filepath.Join(src, "config", "run.sh")
	scriptBytes := []byte("#!/bin/sh\necho ok\n")
	require.NoError(t, os.WriteFile(scriptPath, scriptBytes, 0o700))
	require.NoError(t, os.Chmod(scriptPath, 0o700))

	normalizedPath := filepath.Join(src, "config", "already.txt")
	normalizedBytes := []byte("already normalized\n")
	require.NoError(t, os.WriteFile(normalizedPath, normalizedBytes, 0o644))
	require.NoError(t, os.Chmod(normalizedPath, 0o644))

	orig := stageBundleLinkFn
	t.Cleanup(func() { stageBundleLinkFn = orig })
	var linkedSources []string
	stageBundleLinkFn = func(oldname, newname string) error {
		linkedSources = append(linkedSources, filepath.Base(oldname))
		return orig(oldname, newname)
	}

	dest := filepath.Join(base, "stage")
	require.NoError(t, stageBundleDir(src, dest))

	assertPathPerm(t, configPath, 0o600)
	assertPathPerm(t, scriptPath, 0o700)
	assertPathPerm(t, normalizedPath, 0o644)
	assertPathPerm(t, filepath.Join(dest, "config", "worker.hcl"), 0o644)
	assertPathPerm(t, filepath.Join(dest, "config", "run.sh"), 0o755)
	assertPathPerm(t, filepath.Join(dest, "config", "already.txt"), 0o644)

	stagedConfig, err := os.ReadFile(filepath.Join(dest, "config", "worker.hcl"))
	require.NoError(t, err)
	assert.Equal(t, configBytes, stagedConfig)
	stagedScript, err := os.ReadFile(filepath.Join(dest, "config", "run.sh"))
	require.NoError(t, err)
	assert.Equal(t, scriptBytes, stagedScript)
	stagedNormalized, err := os.ReadFile(filepath.Join(dest, "config", "already.txt"))
	require.NoError(t, err)
	assert.Equal(t, normalizedBytes, stagedNormalized)

	assert.Equal(t, []string{"already.txt"}, linkedSources, "only already-normalized sources may be hardlinked")
	if hardlinkSupported(t, base) {
		for _, name := range []string{"worker.hcl", "run.sh"} {
			srcInfo, srcErr := os.Stat(filepath.Join(src, "config", name))
			require.NoError(t, srcErr)
			dstInfo, dstErr := os.Stat(filepath.Join(dest, "config", name))
			require.NoError(t, dstErr)
			assert.False(t, os.SameFile(srcInfo, dstInfo), "normalized %s must be copied to keep source permissions unchanged", name)
		}
		srcInfo, srcErr := os.Stat(normalizedPath)
		require.NoError(t, srcErr)
		dstInfo, dstErr := os.Stat(filepath.Join(dest, "config", "already.txt"))
		require.NoError(t, dstErr)
		assert.True(t, os.SameFile(srcInfo, dstInfo), "already-normalized source should retain hardlink inode identity")
	}
}

func TestStageRunBundleContainerAndHost(t *testing.T) {
	src := newBundleSource(t)

	containerState := &runState{
		cfg:   runConfig{workIsHost: false},
		req:   NodeExecutionRequest{BundleDir: src},
		roots: runRoots{bundleDir: filepath.Join(t.TempDir(), "sofa-ro", "bundle")},
	}
	require.NoError(t, stageRunBundle(containerState))
	assert.Equal(t, containerState.roots.bundleDir, containerState.req.BundleDir)
	_, err := os.Stat(filepath.Join(containerState.roots.bundleDir, "config", "plain.txt"))
	require.NoError(t, err)

	hostState := &runState{
		cfg:   runConfig{workIsHost: true},
		req:   NodeExecutionRequest{BundleDir: src},
		roots: runRoots{bundleDir: filepath.Join(t.TempDir(), "host-bundle")},
	}
	require.NoError(t, stageRunBundle(hostState))
	assert.Equal(t, src, hostState.req.BundleDir)
	_, hostErr := os.Stat(hostState.roots.bundleDir)
	assert.ErrorIs(t, hostErr, os.ErrNotExist)
}

func TestDualRootHostModeLayoutUnchanged(t *testing.T) {
	cfg := &runConfig{workIsHost: true, hostOS: "linux"}
	req := NodeExecutionRequest{
		RunID:     "run-host",
		NodeAddr:  "worker.h",
		Epoch:     1,
		TempRoot:  t.TempDir(),
		BundleDir: filepath.Join(t.TempDir(), "bundle"),
	}
	roots := computeRunRoots(req, cfg)
	t.Cleanup(roots.clearContainerMountSources)
	assert.Empty(t, roots.sofaRORoot)
	assert.Empty(t, roots.sofaRWRoot)
	assert.Equal(t, filepath.Join(roots.workspaceDir, workerspec.HostImportsRoot), roots.importsDir)
	assert.Equal(t, filepath.Join(roots.workspaceDir, workerspec.HostArtifactsRoot), roots.artifactsDir)
	assert.Equal(t, filepath.Join(roots.execRoot, "work-session-store"), roots.workStoreDir)
	assert.Equal(t, filepath.Join(roots.execRoot, "qc-session-store"), roots.qcStoreDir)
	assert.Equal(t, filepath.Join(roots.execRoot, "tools", "work"), roots.workToolsDir)
	assert.Equal(t, filepath.Join(roots.execRoot, "tools", "qc"), roots.qcToolsDir)
	assert.Equal(t, filepath.Join(roots.execRoot, "skills"), roots.skillsRoot)
	assert.Equal(t, filepath.Join(roots.execRoot, "skills", "work"), roots.workSkillsRoot)
	assert.Equal(t, filepath.Join(roots.execRoot, "skills", "qc"), roots.qcSkillsRoot)
	assert.Equal(t, filepath.Join(roots.execRoot, "plugin-sock"), roots.pluginSocketDir)
	assert.Equal(t, filepath.Join(roots.execRoot, "tool-ipc"), roots.toolIPCRoot)
	assert.Equal(t, filepath.Join(roots.execRoot, "tool-ipc", "work"), roots.workToolIPCDir)
	assert.Equal(t, filepath.Join(roots.execRoot, "tool-ipc", "qc"), roots.qcToolIPCDir)
	assert.Equal(t, filepath.Join(roots.execRoot, "qc-repros"), roots.qcReprosDir)
	assert.Equal(t, filepath.Join(roots.execRoot, "prev-epoch-ref"), roots.previousEpochDir)
	assert.Equal(t, req.BundleDir, roots.bundleDir)

	require.NoError(t, createRunRootDirs(roots, cfg))
	for _, dir := range []string{roots.workspaceDir, roots.importsDir, roots.artifactsDir} {
		info, err := os.Stat(dir)
		require.NoError(t, err, dir)
		assert.True(t, info.IsDir(), dir)
	}
	for _, forbidden := range []string{
		filepath.Join(roots.execRoot, "sofa-ro"),
		filepath.Join(roots.execRoot, "sofa-rw"),
	} {
		_, err := os.Stat(forbidden)
		assert.ErrorIs(t, err, os.ErrNotExist, forbidden)
	}
}

func TestExpertRolePathsAndPrepareQCRoundSkillsDualRoot(t *testing.T) {
	execRoot := t.TempDir()
	sofaRO := filepath.Join(execRoot, "sofa-ro")
	sofaRW := filepath.Join(execRoot, "sofa-rw")
	dual := expertRolePathsForDualRoot(sofaRO, sofaRW, sandboxruntime.NodeExpert1Role)
	assert.Equal(t, filepath.Join(sofaRW, "session-store", "expert1"), dual.StoreDir)
	assert.Equal(t, filepath.Join(sofaRO, "tools", "expert1"), dual.ToolsDir)
	assert.Equal(t, filepath.Join(sofaRO, "skills", "expert1"), dual.SkillsDir)
	assert.Equal(t, filepath.Join(sofaRW, "tool-ipc", "expert1"), dual.ToolIPCDir)

	legacy := expertRolePathsFor(execRoot, sandboxruntime.NodeExpert1Role)
	assert.Equal(t, filepath.Join(execRoot, "expert1-session-store"), legacy.StoreDir)
	assert.Equal(t, filepath.Join(execRoot, "tools", "expert1"), legacy.ToolsDir)
	assert.Equal(t, filepath.Join(execRoot, "skills", "expert1"), legacy.SkillsDir)
	assert.Equal(t, filepath.Join(execRoot, "tool-ipc", "expert1"), legacy.ToolIPCDir)

	params := duoReviewArbitrationParams{ExecRoot: execRoot, Expert1Paths: dual}
	assert.Equal(t, dual, params.expertPathsFor(sandboxruntime.NodeExpert1Role))
	params = duoReviewArbitrationParams{ExecRoot: execRoot}
	assert.Equal(t, legacy, params.expertPathsFor(sandboxruntime.NodeExpert1Role))
	params = duoReviewArbitrationParams{ExecRoot: execRoot, SofaRORoot: sofaRO, SofaRWRoot: sofaRW}
	assert.Equal(t, dual, params.expertPathsFor(sandboxruntime.NodeExpert1Role))

	bundleDir := filepath.Join(t.TempDir(), "bundle")
	writeSkill := func(name string) {
		dir := filepath.Join(bundleDir, "config", "skills", name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+name+"\n---\n"), 0o644))
	}
	writeSkill("alpha")
	writeSkill("beta")
	qcCfg := &workerspec.QCConfig{
		SkillDirectories: []string{"config/skills"},
		DisabledSkills:   []string{"alpha"},
	}
	req := NodeExecutionRequest{BundleDir: bundleDir}
	qcSkillsRoot := filepath.Join(sofaRO, "skills", "qc")
	qcParams := qcRoundParams{
		Round:               1,
		ExecRoot:            execRoot,
		WorkspaceDir:        filepath.Join(execRoot, "workspace"),
		ImportsDir:          filepath.Join(sofaRO, "imports"),
		QCSkillsRoot:        qcSkillsRoot,
		ContainerSkillsRoot: sandboxruntime.ContainerROSkillsDir + "/" + sandboxruntime.NodeQCRole,
	}
	qcSandbox := sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine", Network: "bridge"}
	prepared, err := prepareQCRoundSkills(req, qcParams, qcCfg, qcSandbox)
	require.NoError(t, err)
	assert.Equal(t, qcSkillsRoot, prepared.HostSkillsDir)
	_, statErr := os.Stat(filepath.Join(qcSkillsRoot, "dir-00", "beta", "SKILL.md"))
	require.NoError(t, statErr)
	_, alphaErr := os.Stat(filepath.Join(qcSkillsRoot, "dir-00", "alpha"))
	assert.ErrorIs(t, alphaErr, os.ErrNotExist)

	qcParams.QCSkillsRoot = ""
	prepared, err = prepareQCRoundSkills(req, qcParams, qcCfg, qcSandbox)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(execRoot, "skills", "qc"), prepared.HostSkillsDir)
}
