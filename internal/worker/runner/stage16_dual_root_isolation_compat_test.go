package runner

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	plan "github.com/lonegunmanb/sofa/internal/plan"
	session "github.com/lonegunmanb/sofa/internal/session"
	ctyvalidator "github.com/lonegunmanb/sofa/internal/tool/ctyvalidator"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func stage16SidecarRecord(execRoot string) LiveSessionRecord {
	return LiveSessionRecord{
		Role:                SidecarRoleQC,
		SessionID:           "sess-stage16",
		SupportsSessionFork: true,
		HarnessName:         "claude",
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: sandboxspec.NerdctlRuntime,
			Image:   "golang:1.27",
			Network: "bridge",
		},
		ExecRoot:            execRoot,
		HostWorkspaceDir:    filepath.Join(execRoot, "workspace"),
		HostSessionStoreDir: filepath.Join(execRoot, "sofa-rw", "session-store", "qc"),
		ArtifactsDir:        filepath.Join(execRoot, "sofa-rw", "artifacts"),
		BundleDir:           filepath.Join(execRoot, "sofa-ro", "bundle"),
		ImportsDir:          filepath.Join(execRoot, "sofa-ro", "imports"),
		HarnessDir:          filepath.Join(execRoot, "harness"),
	}
}

type stage16Volume struct {
	source string
	target string
	mode   string
}

func stage16ExtractVolumes(t *testing.T, args []string) []stage16Volume {
	t.Helper()
	volumes := make([]stage16Volume, 0, len(args)/2)
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "-v" && args[i] != "--volume" {
			continue
		}
		raw := args[i+1]
		modeSep := strings.LastIndex(raw, ":")
		require.Greater(t, modeSep, 0, "unexpected volume flag %q", raw)
		targetSep := strings.LastIndex(raw[:modeSep], ":")
		require.Greater(t, targetSep, 0, "unexpected volume flag %q", raw)
		volumes = append(volumes, stage16Volume{
			source: filepath.Clean(raw[:targetSep]),
			target: raw[targetSep+1 : modeSep],
			mode:   raw[modeSep+1:],
		})
	}
	return volumes
}

func TestStage16ExtractVolumesParsesDriveQualifiedSource(t *testing.T) {
	rawSource := `C:/tmp/sofa-rw/session-store/qc`
	rawFlag := rawSource + ":" + sandboxruntime.ContainerRWSessionStoreDir + ":rw"
	volumes := stage16ExtractVolumes(t, []string{"run", "-v", rawFlag, "alpine:latest"})
	require.Len(t, volumes, 1)
	assert.Equal(t, filepath.Clean(rawSource), volumes[0].source)
	assert.Equal(t, sandboxruntime.ContainerRWSessionStoreDir, volumes[0].target)
	assert.Equal(t, "rw", volumes[0].mode)
}

func TestStage16SidecarExecutorReadOnlyIsolation(t *testing.T) {
	execRoot := t.TempDir()
	rec := stage16SidecarRecord(execRoot)
	for _, dir := range []string{rec.HostWorkspaceDir, rec.HostSessionStoreDir, rec.ArtifactsDir, rec.BundleDir, rec.ImportsDir, rec.HarnessDir} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}

	exec := &SidecarExecutor{HostOS: "linux"}
	req := exec.launchRequest(rec, false)
	layout := req.MountLayout
	assert.Empty(t, layout.SofaRORootDir, "sidecar must never mount the whole /.sofa/ro root")
	assert.Empty(t, layout.SofaRWRootDir, "sidecar must never mount the whole /.sofa/rw root")
	assert.Nil(t, layout.Sandbox.ContainerNesting, "sidecar must not carry nesting plumbing")
	assert.True(t, layout.ReadOnlyWorkspace)
	assert.Equal(t, rec.HostSessionStoreDir, layout.SessionStoreDir)
	assert.Equal(t, rec.ArtifactsDir, layout.ArtifactsDir)
	assert.True(t, layout.ReadOnlyArtifacts)

	args, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)
	volumes := stage16ExtractVolumes(t, args)
	var sawStore, sawArtifacts bool
	for _, volume := range volumes {
		assert.NotEqual(t, sandboxruntime.ContainerSofaRWRoot, volume.target, "sidecar must not bind the whole sofa-rw root")
		assert.NotEqual(t, sandboxruntime.ContainerSofaRORoot, volume.target, "sidecar must not bind the whole sofa-ro root")
		if volume.source == filepath.Clean(rec.HostSessionStoreDir) {
			sawStore = true
			assert.Equal(t, "/.sofa/session-store", volume.target)
			assert.Equal(t, "rw", volume.mode)
		}
		if volume.source == filepath.Clean(rec.ArtifactsDir) {
			sawArtifacts = true
			assert.Equal(t, "/.sofa/artifacts", volume.target)
			assert.Equal(t, "ro", volume.mode)
		}
	}
	assert.True(t, sawStore, "sidecar must mount the target role session-store read-write")
	assert.True(t, sawArtifacts, "sidecar must mount artifacts read-only")

	hostRec := rec
	hostRec.Sandbox = sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime}
	hostReq := exec.launchRequest(hostRec, true)
	assert.Empty(t, hostReq.MountLayout.SofaRWRootDir)
	assert.Empty(t, hostReq.MountLayout.SessionStoreDir)
}

func TestStage16LegacyAndCanonicalPathScopeCompatibility(t *testing.T) {
	stage16AssertQCPathScopeCompatibility(t)
	stage16AssertQuotePathCompatibility(t)
	stage16AssertPlanSkillPathCompatibility(t)
}

func stage16AssertQCPathScopeCompatibility(t *testing.T) {
	t.Helper()
	roots := session.PathScopeRoots{}
	for _, raw := range []string{
		"/.sofa/rw/artifacts/logs/summary.txt",
		"/.sofa/artifacts/logs/summary.txt",
		".sofa/rw/artifacts/logs/summary.txt",
		".sofa/artifacts/logs/summary.txt",
	} {
		_, artifact, ok := session.ResolveQCPathScope(raw, roots)
		assert.True(t, ok, raw)
		assert.True(t, artifact, raw)
	}
	for _, raw := range []string{
		"/.sofa/rw/artifacts-evil/logs/summary.txt",
		"/.sofa/artifacts-evil/logs/summary.txt",
		"/etc/passwd",
	} {
		_, _, ok := session.ResolveQCPathScope(raw, roots)
		assert.False(t, ok, raw)
	}
	rel, artifact, ok := session.ResolveQCPathScope("/workspace/src/main.go:12", roots)
	require.True(t, ok)
	assert.False(t, artifact)
	assert.Equal(t, "src/main.go", rel)
}

func stage16AssertQuotePathCompatibility(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	imports := filepath.Join(root, "imports")
	bundle := filepath.Join(root, "bundle")
	skills := filepath.Join(root, "skills")
	for _, dir := range []string{workspace, filepath.Join(imports, "pkg"), filepath.Join(bundle, "skills"), skills} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(imports, "pkg", "a.go"), []byte("hello import"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "skills", "x.md"), []byte("hello bundle"), 0o644))

	qc := toolruntime.QuoteContext{
		WorkspaceDir: workspace,
		ImportsDir:   imports,
		BundleDir:    bundle,
		SkillDirs:    []string{skills},
	}
	validator := ctyvalidator.New()
	spec := stage16QuoteToolSpec()
	input := json.RawMessage(`{}`)

	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "canonical imports", path: "/.sofa/ro/imports/pkg/a.go"},
		{name: "legacy imports", path: "/.sofa/imports/pkg/a.go"},
		{name: "canonical bundle", path: "/.sofa/ro/bundle/skills/x.md"},
		{name: "legacy bundle", path: "/.sofa/bundle/skills/x.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := stage16QuoteOutput(t, tc.path, "hello")
			issues := validator.VerifyOutput(spec, qc, input, output)
			assert.Empty(t, issues, "quote path %q must be accepted", tc.path)
		})
	}
	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "imports prefix boundary", path: "/.sofa/ro/imports-evil/pkg/a.go"},
		{name: "bundle prefix boundary", path: "/.sofa/ro/bundle-evil/skills/x.md"},
		{name: "rw artifacts boundary", path: "/.sofa/rw/artifacts-evil/summary.txt"},
		{name: "imports traversal", path: "/.sofa/ro/imports/../secret.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := stage16QuoteOutput(t, tc.path, "hello")
			issues := validator.VerifyOutput(spec, qc, input, output)
			require.NotEmpty(t, issues, "quote path %q must be rejected", tc.path)
			assert.Equal(t, "quote_verification_failed", issues[0].Code)
		})
	}
}

func stage16QuoteToolSpec() toolruntime.ToolSpecDTO {
	return toolruntime.ToolSpecDTO{
		Kind:       "go",
		InputType:  json.RawMessage(`["object",{}]`),
		OutputType: json.RawMessage(`["object",{"quotes":["list",["object",{"path":"string","exact_quote":"string"}]]}]`),
		QuotePaths: [][]string{{"quotes", "[]"}},
	}
}

func stage16QuoteOutput(t *testing.T, path, exactQuote string) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"quotes": []map[string]string{{"path": path, "exact_quote": exactQuote}},
	})
	require.NoError(t, err)
	return encoded
}

func stage16WorkerSkillPlan(t *testing.T, configDir string, skillDirs []string) *plan.Plan {
	t.Helper()
	values := make([]cty.Value, 0, len(skillDirs))
	for _, dir := range skillDirs {
		values = append(values, cty.StringVal(dir))
	}
	cfg := cty.ObjectVal(map[string]cty.Value{
		"skill_directories": cty.ListVal(values),
	})
	planned, err := plan.New(plan.Args{
		Directory:  configDir,
		BundlePath: "config",
		Nodes: []plan.NodeSpec{{
			Address:          "worker.stage16",
			CanonicalAddress: "worker.stage16",
			Kind:             "worker",
			Config:           cfg,
		}},
	})
	require.NoError(t, err)
	return planned
}

func stage16AssertPlanSkillPathCompatibility(t *testing.T) {
	t.Helper()
	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "worker.hcl"), []byte("# config\n"), 0o644))
	planned := stage16WorkerSkillPlan(t, configDir, []string{"/.sofa/ro/imports/skills", "/.sofa/imports/skills"})
	archivePath := filepath.Join(t.TempDir(), "skills.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{
		ConfigDir:     configDir,
		RootSourceDir: configDir,
	}))

	loaded, err := plan.LoadArchive(archivePath, filepath.Join(t.TempDir(), "extract"), plan.LoadArchiveOptions{
		MaxSingleFileBytes: 1 << 20,
		MaxTotalBytes:      1 << 20,
		MaxEntries:         256,
	})
	require.NoError(t, err)
	require.Len(t, loaded.Plan.Nodes(), 1)
	got := loaded.Plan.Nodes()[0].Config.GetAttr("skill_directories")
	require.True(t, got.IsKnown() && !got.IsNull())
	normalized := make([]string, 0, 2)
	for it := got.ElementIterator(); it.Next(); {
		_, v := it.Element()
		normalized = append(normalized, v.AsString())
	}
	assert.ElementsMatch(t, []string{"/.sofa/ro/imports/skills", "/.sofa/imports/skills"}, normalized)

	for _, tc := range []struct {
		name string
		dir  string
	}{
		{name: "prefix traversal escape", dir: "/.sofa/ro/imports/../artifacts-evil"},
		{name: "prefix boundary escape", dir: "/.sofa/imports-evil/skills"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			escapePlan := stage16WorkerSkillPlan(t, configDir, []string{tc.dir})
			err := plan.SaveArchive(filepath.Join(t.TempDir(), "escape.sofaplan"), escapePlan, plan.ArchiveSource{
				ConfigDir:     configDir,
				RootSourceDir: configDir,
			})
			require.Error(t, err, "skill directory %q must be rejected", tc.dir)
		})
	}
}

func TestStage16DualRootBlockingScriptAndQCGuard(t *testing.T) {
	_, _, spec := stage301aSofaDualRootFixture(t)
	script := stage301aSofaStartupScript(t, spec)
	trapIdx := strings.Index(script, "trap 'exit 0' TERM INT;")
	lnIdx := strings.Index(script, "ln -sfn")
	require.GreaterOrEqual(t, trapIdx, 0, "blocking script must register its TERM/INT trap")
	require.Greater(t, lnIdx, trapIdx, "trap must be registered before creating compatibility symlinks")
	assert.Contains(t, script, "if [ -w /.sofa ]", "symlink compatibility must be best-effort for non-root images")
	assert.Equal(t, 1, strings.Count(script, "ln -sfn"), "each compatibility symlink must be created independently in one loop")
	assert.Contains(t, script, "|| true")
	for _, pair := range []string{
		"artifacts:rw/artifacts",
		"imports:ro/imports",
		"bundle:ro/bundle",
		"qc-repros:rw/qc-repros",
		"prev_epoch:ro/prev_epoch",
	} {
		assert.Contains(t, script, pair, "missing compatibility symlink %s", pair)
	}

	stage16AssertContainerQCGuardTamperDetection(t)
}

func stage16AssertContainerQCGuardTamperDetection(t *testing.T) {
	t.Helper()
	execRoot := t.TempDir()
	workspace := filepath.Join(execRoot, "workspace")
	artifacts := filepath.Join(execRoot, "sofa-rw", "artifacts")
	imports := filepath.Join(execRoot, "sofa-ro", "imports")
	repros := filepath.Join(execRoot, "sofa-rw", "qc-repros")
	for _, dir := range []string{workspace, artifacts, imports, repros} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(artifacts, "report.txt"), []byte("original"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(imports, "input.txt"), []byte("input"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repros, "repro.sh"), []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.Chmod(repros, 0o777))

	state := hostQCStateDirs{ArtifactsDir: artifacts, ImportsDir: imports, QCReprosDir: repros}
	target := &NodeContainerTarget{ContainerName: "stage16-qc-guard"}

	t.Run("artifacts tamper detected", func(t *testing.T) {
		guard, err := captureContainerQCGuard(target, workspace, state, 1, nil)
		require.NoError(t, err)
		require.NoError(t, guard.verify())
		require.NoError(t, os.WriteFile(filepath.Join(artifacts, "report.txt"), []byte("tampered"), 0o644))
		t.Cleanup(func() { _ = os.WriteFile(filepath.Join(artifacts, "report.txt"), []byte("original"), 0o644) })
		err = guard.verify()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tampered")
		assert.Contains(t, err.Error(), "artifacts")
	})

	t.Run("qc-repros tamper detected", func(t *testing.T) {
		guard, err := captureContainerQCGuard(target, workspace, state, 2, nil)
		require.NoError(t, err)
		require.NoError(t, guard.verify())
		require.NoError(t, os.WriteFile(filepath.Join(repros, "repro.sh"), []byte("#!/bin/sh\necho tampered\n"), 0o755))
		t.Cleanup(func() { _ = os.WriteFile(filepath.Join(repros, "repro.sh"), []byte("#!/bin/sh\n"), 0o755) })
		err = guard.verify()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tampered")
		assert.Contains(t, err.Error(), "qc-repros")
	})

	t.Run("artifacts root removal detected", func(t *testing.T) {
		guard, err := captureContainerQCGuard(target, workspace, state, 3, nil)
		require.NoError(t, err)
		require.NoError(t, guard.verify())
		require.NoError(t, os.RemoveAll(artifacts))
		t.Cleanup(func() {
			_ = os.MkdirAll(artifacts, 0o755)
			_ = os.WriteFile(filepath.Join(artifacts, "report.txt"), []byte("original"), 0o644)
		})
		err = guard.verify()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tampered")
		assert.Contains(t, err.Error(), "artifacts")
	})

	t.Run("artifacts root replacement detected", func(t *testing.T) {
		guard, err := captureContainerQCGuard(target, workspace, state, 6, nil)
		require.NoError(t, err)
		require.NoError(t, guard.verify())
		moved := artifacts + ".moved"
		require.NoError(t, os.Rename(artifacts, moved))
		require.NoError(t, os.MkdirAll(artifacts, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(artifacts, "replacement.txt"), []byte("replacement"), 0o644))
		t.Cleanup(func() {
			_ = os.RemoveAll(artifacts)
			_ = os.Rename(moved, artifacts)
		})
		err = guard.verify()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tampered")
		assert.Contains(t, err.Error(), "artifacts")
	})

	t.Run("qc-repros root replacement detected", func(t *testing.T) {
		guard, err := captureContainerQCGuard(target, workspace, state, 4, nil)
		require.NoError(t, err)
		require.NoError(t, guard.verify())
		moved := repros + ".moved"
		require.NoError(t, os.Rename(repros, moved))
		require.NoError(t, os.MkdirAll(repros, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(repros, "replacement.txt"), []byte("replacement"), 0o644))
		t.Cleanup(func() {
			_ = os.RemoveAll(repros)
			_ = os.Rename(moved, repros)
		})
		err = guard.verify()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tampered")
		assert.Contains(t, err.Error(), "qc-repros")
	})

	t.Run("qc-repros root removal detected", func(t *testing.T) {
		guard, err := captureContainerQCGuard(target, workspace, state, 7, nil)
		require.NoError(t, err)
		require.NoError(t, guard.verify())
		require.NoError(t, os.RemoveAll(repros))
		t.Cleanup(func() {
			_ = os.MkdirAll(repros, 0o777)
			_ = os.Chmod(repros, 0o777)
			_ = os.WriteFile(filepath.Join(repros, "repro.sh"), []byte("#!/bin/sh\n"), 0o755)
		})
		err = guard.verify()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tampered")
		assert.Contains(t, err.Error(), "qc-repros")
	})

	t.Run("artifacts root metadata tamper detected", func(t *testing.T) {
		if goruntime.GOOS == "windows" {
			t.Skip("POSIX directory mode bits are not available on Windows")
		}
		guard, err := captureContainerQCGuard(target, workspace, state, 3, nil)
		require.NoError(t, err)
		require.NoError(t, guard.verify())
		require.NoError(t, os.Chmod(artifacts, 0o777))
		t.Cleanup(func() { _ = os.Chmod(artifacts, 0o755) })
		err = guard.verify()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tampered")
		assert.Contains(t, err.Error(), "artifacts")
	})

	t.Run("qc-repros root metadata tamper detected", func(t *testing.T) {
		if goruntime.GOOS == "windows" {
			t.Skip("POSIX directory mode bits are not available on Windows")
		}
		guard, err := captureContainerQCGuard(target, workspace, state, 5, nil)
		require.NoError(t, err)
		require.NoError(t, guard.verify())
		require.NoError(t, os.Chmod(repros, 0o755))
		t.Cleanup(func() { _ = os.Chmod(repros, 0o777) })
		err = guard.verify()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tampered")
		assert.Contains(t, err.Error(), "qc-repros")
	})
}

func TestStage16DualRootCompatibilityLoopContinuesAfterLinkFailure(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("POSIX /bin/sh compatibility loop regression runs on POSIX hosts")
	}
	shell, err := exec.LookPath("sh")
	require.NoError(t, err)
	realLn, err := exec.LookPath("ln")
	require.NoError(t, err)
	root := t.TempDir()
	for _, dir := range []string{"rw/artifacts", "ro/imports", "ro/bundle", "rw/qc-repros", "ro/prev_epoch"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o755))
	}
	// A symlink at the first destination passes the script's replacement guard, and the fake `ln`
	// makes only that link fail so the test proves the loop still reaches the later entries.
	require.NoError(t, os.Symlink("rw/artifacts", filepath.Join(root, "artifacts")))
	fakeBin := t.TempDir()
	fakeLn := filepath.Join(fakeBin, "ln")
	require.NoError(t, os.WriteFile(fakeLn, []byte("#!/bin/sh\ncase \"$*\" in\n  *"+filepath.Join(root, "artifacts")+"*) exit 1 ;;\nesac\nexec \""+realLn+"\" \"$@\"\n"), 0o755))
	_, _, spec := stage301aSofaDualRootFixture(t)
	script := strings.ReplaceAll(stage301aSofaStartupScript(t, spec), "/.sofa", root)
	if idx := strings.Index(script, "while :;"); idx >= 0 {
		script = script[:idx]
	}
	cmd := exec.Command(shell, "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, runErr := cmd.CombinedOutput()
	require.NoError(t, runErr, "compatibility loop script failed: %s", out)
	for _, name := range []string{"imports", "bundle", "qc-repros", "prev_epoch"} {
		info, lstatErr := os.Lstat(filepath.Join(root, name))
		require.NoError(t, lstatErr, name)
		assert.NotZero(t, info.Mode()&os.ModeSymlink, "later compatibility symlink %s must be created after an earlier link fails", name)
	}
}
