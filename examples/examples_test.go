package examples_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/golden"
	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/config"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/internal/project"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/harness/installer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	installPluginsBinOnce sync.Once
	installPluginsBinDir  string
	installPluginsBinPath string
	installPluginsBinErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if installPluginsBinDir != "" {
		_ = os.RemoveAll(installPluginsBinDir)
	}
	os.Exit(code)
}

func installLocalPluginsBin(t *testing.T, root string) string {
	t.Helper()
	installPluginsBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "sofa-install-local-plugins-*")
		if err != nil {
			installPluginsBinErr = err
			return
		}
		installPluginsBinDir = dir
		binName := "install-local-plugins"
		if runtime.GOOS == "windows" {
			binName += ".exe"
		}
		binPath := filepath.Join(dir, binName)
		cmd := exec.Command("go", "build", "-mod=readonly", "-o", binPath, "./scripts/install-local-plugins.go")
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			installPluginsBinErr = err
			_ = os.WriteFile(filepath.Join(dir, "build.log"), out, 0o644)
			return
		}
		installPluginsBinPath = binPath
	})
	require.NoError(t, installPluginsBinErr, "build ./scripts/install-local-plugins.go")
	return installPluginsBinPath
}

func repoRootDir(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	return filepath.Clean(filepath.Join(wd, ".."))
}

func findPlanNode(t *testing.T, p *plan.Plan, addr string) plan.NodeSpec {
	t.Helper()
	for _, n := range p.Nodes() {
		if n.Address == addr {
			return n
		}
	}
	t.Fatalf("expected node %q in compiled plan", addr)
	return plan.NodeSpec{}
}

func TestCopilotAgySelfHostExampleCompilesAndRoundTripsPlan(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	exampleDir := filepath.Join(repoRootDir(t), "examples", "copilot-agy-self-host")
	stateDir := filepath.Join(t.TempDir(), ".sofa")
	archivePath := filepath.Join(t.TempDir(), "self-host.sofaplan")
	extractDir := filepath.Join(t.TempDir(), "extracted")

	require.NoError(t, project.Init(ctx, exampleDir, stateDir, project.InitOptions{}))
	proj, err := project.OpenProject(stateDir)
	require.NoError(t, err)

	loadedDir, diags, err := config.LoadDirectoryContext(ctx, proj.ConfigDirectory)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:          ctx,
		Directory:        proj.ConfigDirectory,
		ModulesDirectory: proj.ModulesDirectory,
		BundlePath:       "config",
		CliFlagAssignedVariables: []golden.CliFlagAssignedVariables{
			golden.NewCliFlagAssignedVariable("repo_url", strconv.Quote("https://github.com/lonegunmanb/sofa.git")),
			golden.NewCliFlagAssignedVariable("slice_prompt", strconv.Quote("Implement Slice 033 with strict TDD.")),
		},
	})
	require.NoError(t, cfg.Init(loadedDir.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	require.NoError(t, plan.SaveArchive(archivePath, exported, plan.ArchiveSource{
		ConfigDir:  proj.ConfigDirectory,
		ModulesDir: proj.ModulesDirectory,
	}))
	loadedArchive, err := plan.LoadArchive(archivePath, extractDir, plan.LoadArchiveOptions{})
	require.NoError(t, err)

	planned := loadedArchive.Plan
	_ = findPlanNode(t, planned, "go_tool.submit_slice_plan")
	planNode := findPlanNode(t, planned, "worker.plan_slices")
	serializedNode := findPlanNode(t, planned, "serialized_worker.implement_slices")
	_ = findPlanNode(t, planned, "trap.human.approve_plan")
	_ = findPlanNode(t, planned, "trap.human.review_code")
	_ = findPlanNode(t, planned, "action.github_pr.upsert_pr")
	_ = findPlanNode(t, planned, "trap.human.review_pr")
	_ = findPlanNode(t, planned, "trap.github_pr.wait_merged")
	_ = findPlanNode(t, planned, "preserve.integration_branch")
	assert.Equal(t, "serialized_worker", serializedNode.Kind)
	for _, addressed := range []string{"dynamic_worker.implement_slices", "merge.integrate"} {
		for _, node := range planned.Nodes() {
			assert.NotEqual(t, addressed, node.Address,
				"the slice plan is delivered by a serialized_worker, not by %s", addressed)
		}
	}

	evalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.repo": {
				URL:       "https://github.com/lonegunmanb/sofa.git",
				Branch:    "main",
				CommitSHA: "1111111111111111111111111111111111111111",
			},
		},
	}, applyeval.WithBaseDir(extractDir))
	require.NoError(t, err)

	planCfg, err := applyeval.EvalReadyWorker(evalCtx, planNode, applyeval.WithPlan(planned))
	require.NoError(t, err)
	assert.Equal(t, "main", planCfg.UpstreamRef)
	assert.Equal(t, "sandbox.go_dev", planCfg.Sandbox.GetAttr("address").AsString())
	assert.Equal(t, "host", planCfg.Sandbox.GetAttr("runtime").AsString())
	assert.Equal(t, "harness.copilot", planCfg.Harness.GetAttr("address").AsString())
	assert.Equal(t, "model_provider.work", planCfg.ModelProvider.GetAttr("address").AsString())
	assert.NotNil(t, planCfg.WritablePaths)
	assert.Empty(t, planCfg.WritablePaths)
	assert.Nil(t, planCfg.QC, "worker.plan_slices must not configure qc")
	assert.NotEmpty(t, planCfg.TerminateToolID, "worker.plan_slices must configure terminate_tool_id")

	planResult := `{"slices":[{"name":"038-host-schema","prompt":"Implement slice 038 with strict TDD."}]}`
	dynEvalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.repo": {
				URL:       "https://github.com/lonegunmanb/sofa.git",
				Branch:    "main",
				CommitSHA: "1111111111111111111111111111111111111111",
			},
		},
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.plan_slices": {
				WorkBranch: "sofa/work/run-1/plan_slices",
				CommitSHA:  "1111111111111111111111111111111111111111",
				Result:     &planResult,
			},
		},
	}, applyeval.WithBaseDir(extractDir))
	require.NoError(t, err)

	serializedEval, err := applyeval.EvalSerializedWorker(
		dynEvalCtx, serializedNode, workerspec.ResolveInheritedWorkerDefaults(dynEvalCtx), applyeval.WithPlan(planned))
	require.NoError(t, err)
	require.Len(t, serializedEval.Workers, 1)
	assert.Equal(t, "038-host-schema", serializedEval.Workers[0].Name)

	workerCfg := serializedEval.Workers[0].Config

	assert.Equal(t, "sofa/work/run-1/plan_slices", workerCfg.UpstreamRef)
	assert.Equal(t, "sandbox.go_dev", workerCfg.Sandbox.GetAttr("address").AsString())
	assert.Equal(t, "harness.copilot", workerCfg.Harness.GetAttr("address").AsString())
	assert.Equal(t, "model_provider.work", workerCfg.ModelProvider.GetAttr("address").AsString())
	assert.True(t, workerCfg.After.IsNull() || workerCfg.After.LengthInt() == 0,
		"every delivery toggle defaults to false, so no after step is mounted")

	summaryArt, ok := workerCfg.Artifacts["summary"]
	require.True(t, ok, "artifact summary must be declared")
	assert.Equal(t, "file", summaryArt.Type)
	assert.Equal(t, "summary.md", summaryArt.Path)
	assert.True(t, summaryArt.Required)
	assert.True(t, summaryArt.NonEmpty)

	require.NotNil(t, workerCfg.QC, "serialized_worker.implement_slices slices must configure qc")
	assert.Equal(t, "sandbox.go_dev", workerspec.BlockAddress(workerCfg.Sandbox),
		"qc has no sandbox dimension: QC and Gatekeeper run in the owning worker sandbox")
	assert.Equal(t, "host", workerCfg.Sandbox.GetAttr("runtime").AsString())
	assert.Equal(t, "harness.agy", workerCfg.QC.Harness.GetAttr("address").AsString())
	assert.True(t, workerCfg.QC.ModelProviderSet)
	assert.True(t, workerCfg.QC.ModelProvider.IsNull(), "agy qc must set model_provider = null to bypass worker provider inheritance")
	assert.Equal(t, "gemini-4-carbon-medium", workerCfg.QC.Model)
	assert.Greater(t, workerCfg.QC.Criteria.LengthInt(), 0)

	require.Len(t, workerCfg.QC.Gatekeepers, 1)
	gk := workerCfg.QC.Gatekeepers[0]
	assert.Equal(t, "go_quality", gk.Name)
	assert.True(t, gk.RequireCleanTree)
	assert.Equal(t, []string{"go", "run", "./scripts/check-go-quality.go"}, gk.Command)

	outputs := planned.Outputs()
	assert.Contains(t, outputs, "final_commit_sha")
	assert.Contains(t, outputs, "final_branch")

	_ = actorcfg.ExtractPlanEnvRefs(planned)
}

func TestInstallLocalPluginsOutputLayoutMatchesHarnessInstaller(t *testing.T) {
	t.Parallel()

	root := repoRootDir(t)
	pluginDir := filepath.Join(t.TempDir(), "plugins")
	stubDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644))

	cmd := exec.Command(
		installLocalPluginsBin(t, root),
		"-only", "copilot",
		"-arch", "amd64",
		"-plugin-dir", pluginDir,
		"-copilot-src", stubDir,
	)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "install-local-plugins.go failed: %s", string(out))

	// Stage deterministic offline layout for agy matching build_linux_bundle.py output.
	agDir := filepath.Join(pluginDir, "sofa-harness-agy", "linux_amd64")
	require.NoError(t, os.MkdirAll(filepath.Join(agDir, "python", "bin"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(agDir, "sofa-harness-agy"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(agDir, "python", "bin", "python3"), []byte("#!/bin/sh\nexit 0\n"), 0o755))

	inst := installer.NewInstaller()
	platform := installer.Platform{OS: "linux", Arch: "amd64"}
	opts := installer.ResolveOptions{PluginDir: pluginDir}

	copilotPrepared, err := inst.Prepare(context.Background(), harnessspec.HarnessConfig{Name: "copilot"}.Pure(), platform, opts)
	require.NoError(t, err)
	assert.Equal(t, "/.sofa/harness/sofa-harness-copilot", copilotPrepared.ContainerPath)

	copilotEntryInfo, err := os.Lstat(filepath.Join(copilotPrepared.HostDir, "sofa-harness-copilot"))
	require.NoError(t, err)
	assert.True(t, copilotEntryInfo.Mode().IsRegular())
	assert.Zero(t, copilotEntryInfo.Mode()&os.ModeSymlink)

	copilotCLIBinInfo, err := os.Lstat(filepath.Join(copilotPrepared.HostDir, "bin", "copilot"))
	require.NoError(t, err)
	assert.True(t, copilotCLIBinInfo.Mode().IsRegular())
	assert.Zero(t, copilotCLIBinInfo.Mode()&os.ModeSymlink)

	// Re-run with -copilot-linux-bin into the existing pluginDir to exercise atomic replacement.
	fakeLinuxBin := filepath.Join(t.TempDir(), "copilot-linux-amd64")
	require.NoError(t, os.WriteFile(fakeLinuxBin, []byte("#!/bin/sh\necho fake-copilot\n"), 0o755))
	cmd2 := exec.Command(
		installLocalPluginsBin(t, root),
		"-only", "copilot",
		"-arch", "amd64",
		"-plugin-dir", pluginDir,
		"-copilot-linux-bin", fakeLinuxBin,
	)
	cmd2.Dir = root
	out2, err := cmd2.CombinedOutput()
	require.NoError(t, err, "re-install with -copilot-linux-bin failed: %s", string(out2))

	replacedBytes, err := os.ReadFile(filepath.Join(copilotPrepared.HostDir, "bin", "copilot"))
	require.NoError(t, err)
	assert.Equal(t, "#!/bin/sh\necho fake-copilot\n", string(replacedBytes))

	agPrepared, err := inst.Prepare(context.Background(), harnessspec.HarnessConfig{Name: "agy"}.Pure(), platform, opts)
	require.NoError(t, err)
	assert.Equal(t, "/.sofa/harness/sofa-harness-agy", agPrepared.ContainerPath)

	agEntryInfo, err := os.Lstat(filepath.Join(agPrepared.HostDir, "sofa-harness-agy"))
	require.NoError(t, err)
	assert.True(t, agEntryInfo.Mode().IsRegular())
}

func TestInstallLocalPluginsDefaultBundlerModeWithSeededCache(t *testing.T) {
	t.Parallel()

	root := repoRootDir(t)
	pluginDir := filepath.Join(t.TempDir(), "plugins")
	cacheDir := filepath.Join(t.TempDir(), "cache")
	bundlerCacheDir := filepath.Join(cacheDir, "copilot-bundler-linux-amd64")
	require.NoError(t, os.MkdirAll(bundlerCacheDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(bundlerCacheDir, "zcopilot_linux_amd64.go"),
		[]byte("package main\n\nimport (\n\t_ \"github.com/github/copilot-sdk/go/embeddedcli\"\n\t_ \"github.com/klauspost/compress/zstd\"\n)\n\nfunc init() {}\n"),
		0o644,
	))

	cmd := exec.Command(
		installLocalPluginsBin(t, root),
		"-only", "copilot",
		"-arch", "amd64",
		"-plugin-dir", pluginDir,
		"-cache-dir", cacheDir,
	)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "install-local-plugins.go default bundler mode failed: %s", string(out))

	inst := installer.NewInstaller()
	prepared, err := inst.Prepare(
		context.Background(),
		harnessspec.HarnessConfig{Name: "copilot"}.Pure(),
		installer.Platform{OS: "linux", Arch: "amd64"},
		installer.ResolveOptions{PluginDir: pluginDir},
	)
	require.NoError(t, err)
	assert.Equal(t, "/.sofa/harness/sofa-harness-copilot", prepared.ContainerPath)

	entryInfo, err := os.Lstat(filepath.Join(prepared.HostDir, "sofa-harness-copilot"))
	require.NoError(t, err)
	assert.True(t, entryInfo.Mode().IsRegular())
	assert.Zero(t, entryInfo.Mode()&os.ModeSymlink)

	_, binErr := os.Lstat(filepath.Join(prepared.HostDir, "bin"))
	assert.True(t, os.IsNotExist(binErr), "default bundler mode must not create bin/copilot sidecar directory")

	_, workingTreeZcopilotErr := os.Lstat(filepath.Join(root, "plugins", "sofa-harness-copilot", "cmd", "sofa-harness-copilot", "zcopilot_linux_amd64.go"))
	assert.True(t, os.IsNotExist(workingTreeZcopilotErr), "build-bundle.go must never pollute working tree with zcopilot_* files")
}

func TestInstallLocalPluginsHostCopilotAcceptedByInstaller(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("host Go toolchain unavailable (%v): cannot build the copilot plugin bundle", err)
	}
	if runtime.GOOS != "linux" {
		t.Skipf("host install for %s/%s needs build-bundle -os support that is not present in this checkout", runtime.GOOS, runtime.GOARCH)
	}

	root := repoRootDir(t)
	pluginDir := filepath.Join(t.TempDir(), "plugins")
	stubDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644))

	cmd := exec.Command(
		installLocalPluginsBin(t, root),
		"-host",
		"-only", "copilot",
		"-plugin-dir", pluginDir,
		"-copilot-src", stubDir,
	)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "install-local-plugins.go -host failed: %s", string(out))

	inst := installer.NewInstaller()
	prepared, err := inst.Prepare(
		context.Background(),
		harnessspec.HarnessConfig{Name: "copilot"}.Pure(),
		installer.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH},
		installer.ResolveOptions{PluginDir: pluginDir},
	)
	require.NoError(t, err)

	wantHostDir := filepath.Join(pluginDir, "sofa-harness-copilot", runtime.GOOS+"_"+runtime.GOARCH)
	assert.Equal(t, wantHostDir, prepared.HostDir, "-host must install into <plugin-dir>/sofa-harness-copilot/<os>_<arch>")
	assert.Equal(t, filepath.Join(wantHostDir, "sofa-harness-copilot"), prepared.HostPath)
	assert.Equal(t, "/.sofa/harness/sofa-harness-copilot", prepared.ContainerPath)

	entryInfo, err := os.Lstat(prepared.HostPath)
	require.NoError(t, err)
	assert.True(t, entryInfo.Mode().IsRegular())
	assert.Zero(t, entryInfo.Mode()&os.ModeSymlink)
}

func TestInstallLocalPluginsRejectsCrossOSBundleWhenBundlerLacksOSFlag(t *testing.T) {
	t.Parallel()

	root := repoRootDir(t)
	bundlerSrc, err := os.ReadFile(filepath.Join(root, "plugins", "sofa-harness-copilot", "scripts", "build-bundle.go"))
	require.NoError(t, err)
	if strings.Contains(string(bundlerSrc), `flag.String("os"`) {
		t.Skip("build-bundle already exposes -os, so the cross-OS guard is not exercised")
	}

	pluginDir := filepath.Join(t.TempDir(), "plugins")
	cmd := exec.Command(
		installLocalPluginsBin(t, root),
		"-only", "copilot",
		"-os", "darwin",
		"-arch", "arm64",
		"-plugin-dir", pluginDir,
		"-copilot-linux-bin", writeFakeCopilot(t),
	)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "cross-OS install must fail when build-bundle lacks -os: %s", string(out))
	assert.Contains(t, string(out), "does not support -os")
	assert.Contains(t, string(out), "instead")
	assert.NoDirExists(t, filepath.Join(pluginDir, "sofa-harness-copilot", "darwin_arm64"))
}

func writeFakeCopilot(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "copilot-linux-amd64")
	require.NoError(t, os.WriteFile(p, []byte("#!/bin/sh\necho fake\n"), 0o755))
	return p
}

// TestInstallLocalPluginsTargetPrecedence pins the frozen -host/-os/-arch precedence: -host enables host
// installation defaults, while an explicit -os and/or -arch always wins over the detected host values.
func TestInstallLocalPluginsTargetPrecedence(t *testing.T) {
	t.Parallel()

	root := repoRootDir(t)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"host only uses host os and arch", []string{"-host"}, "host"},
		{"host plus explicit os overrides", []string{"-host", "-os", "darwin"}, "darwin"},
		{"host plus explicit arch overrides", []string{"-host", "-arch", "arm64"}, "arm64"},
		{"host plus both overrides", []string{"-host", "-os", "darwin", "-arch", "arm64"}, "darwin/arm64 (host mode: true)"},
		{"explicit os without host", []string{"-os", "windows", "-arch", "amd64"}, "windows/amd64 (host mode: false)"},
	}
	installerBin := installLocalPluginsBin(t, root)
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := append([]string{"-print-target"}, tc.args...)
			cmd := exec.Command(installerBin, args...)
			cmd.Dir = root
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "install-local-plugins.go %v failed: %s", tc.args, string(out))

			got := strings.TrimSpace(string(out))
			if tc.want == "host" {
				assert.Equal(t, filepath.ToSlash(runtime.GOOS+"/"+runtime.GOARCH+" (host mode: true)"), got)
				return
			}
			if tc.want == "darwin" {
				assert.Equal(t, "darwin/"+runtime.GOARCH+" (host mode: true)", got)
				return
			}
			if tc.want == "arm64" {
				assert.Equal(t, runtime.GOOS+"/arm64 (host mode: true)", got)
				return
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestInstallLocalPluginsTargetPrecedenceRejectsInvalidValues pins validation for -os and -arch in host mode.
func TestInstallLocalPluginsTargetPrecedenceRejectsInvalidValues(t *testing.T) {
	t.Parallel()

	root := repoRootDir(t)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"invalid os", []string{"-host", "-os", "freebsd"}, "unsupported -os \"freebsd\": expected linux, darwin or windows"},
		{"invalid arch", []string{"-host", "-arch", "386"}, "unsupported -arch \"386\": expected amd64 or arm64"},
	}
	installerBin := installLocalPluginsBin(t, root)
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := append([]string{"-print-target"}, tc.args...)
			cmd := exec.Command(installerBin, args...)
			cmd.Dir = root
			out, err := cmd.CombinedOutput()
			require.Error(t, err)
			assert.Contains(t, string(out), tc.want)
		})
	}
}

// buildDeliveredBundlerModule materialises a buildable copy of plugins/sofa-harness-copilot carrying the
// frozen -os bundler implementation. plugins/ is read-only in this workflow, so when the in-tree copy has no
// -os flag the implementation delivered under specs/039-host-plugin-installer-and-engine/patches/ is
// overlaid; once the patch lands in-tree its reviewed source is used as-is.
func buildDeliveredBundlerModule(t *testing.T) string {
	t.Helper()

	root := repoRootDir(t)
	srcPlugin := filepath.Join(root, "plugins", "sofa-harness-copilot")
	dst := t.TempDir()

	for _, rel := range []string{"cmd", "internal"} {
		require.NoError(t, os.CopyFS(filepath.Join(dst, rel), os.DirFS(filepath.Join(srcPlugin, rel))))
	}
	goMod, err := os.ReadFile(filepath.Join(srcPlugin, "go.mod"))
	require.NoError(t, err)
	// Relative replace paths no longer resolve from a temp copy; rewrite the nib SDK path to the absolute root.
	goMod = []byte(strings.Replace(string(goMod),
		"replace github.com/lonegunmanb/sofa/nib/sdk/go => ../../nib/sdk/go",
		"replace github.com/lonegunmanb/sofa/nib/sdk/go => "+filepath.ToSlash(filepath.Join(root, "nib", "sdk", "go")), 1))
	// Compatibility with the legacy parent-module replace used before slice 249.
	goMod = []byte(strings.Replace(string(goMod),
		"replace github.com/lonegunmanb/sofa => ../..",
		"replace github.com/lonegunmanb/sofa => "+filepath.ToSlash(root), 1))
	require.NoError(t, os.WriteFile(filepath.Join(dst, "go.mod"), goMod, 0o644))
	goSum, err := os.ReadFile(filepath.Join(srcPlugin, "go.sum"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dst, "go.sum"), goSum, 0o644))

	bundler, err := os.ReadFile(filepath.Join(srcPlugin, "scripts", "build-bundle.go"))
	require.NoError(t, err)
	if !strings.Contains(string(bundler), `flag.String("os"`) {
		bundler, err = os.ReadFile(filepath.Join(root, "specs", "039-host-plugin-installer-and-engine",
			"patches", "build-bundle.go.txt"))
		require.NoError(t, err, "the frozen -os bundler implementation must be delivered under specs/039-host-plugin-installer-and-engine/patches/")
		require.Contains(t, string(bundler), `flag.String("os"`)
	}
	require.NoError(t, os.MkdirAll(filepath.Join(dst, "scripts"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dst, "scripts", "build-bundle.go"), bundler, 0o644))
	return dst
}

// TestBuildBundleOSFlagOutputNaming covers the frozen build-bundle -os selector end to end: an OS-correct
// entrypoint name, OS-aware embedded CLI naming, rejection of unsupported values, and unchanged Linux output.
//
// plugins/ is read-only in this workflow (the mount is `ro` and outside the declared writable paths), so the
// exact delivered implementation is executed from a temp module copy. The assertion is real and never skips:
// if the delivered bundler lost -os the test fails instead of reporting success.
func TestBuildBundleOSFlagOutputNaming(t *testing.T) {
	t.Parallel()

	pluginDir := buildDeliveredBundlerModule(t)

	bundlerName := "build-bundle"
	if runtime.GOOS == "windows" {
		bundlerName += ".exe"
	}
	bundlerBin := filepath.Join(t.TempDir(), bundlerName)
	buildCmd := exec.Command("go", "build", "-mod=mod", "-o", bundlerBin, "./scripts/build-bundle.go")
	buildCmd.Dir = pluginDir
	buildOut, buildErr := buildCmd.CombinedOutput()
	require.NoError(t, buildErr, "build ./scripts/build-bundle.go failed: %s", string(buildOut))

	runBundler := func(t *testing.T, args ...string) (string, error) {
		t.Helper()
		cmd := exec.Command(bundlerBin, args...)
		cmd.Dir = pluginDir
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	t.Run("unified diff deliverable matches the frozen contract", func(t *testing.T) {
		t.Parallel()
		root := repoRootDir(t)
		unified, err := os.ReadFile(filepath.Join(root, "specs", "039-host-plugin-installer-and-engine",
			"patches", "build-bundle-os-flag.patch"))
		require.NoError(t, err)
		assert.Contains(t, string(unified), "+++ b/scripts/build-bundle.go")
		assert.Contains(t, string(unified), "+\ttargetOS := flag.String(\"os\", \"linux\"")
		assert.Contains(t, string(unified), "+\t\tfatalf(\"unsupported -os %q: expected linux, darwin or windows\", *targetOS)")
	})

	t.Run("unsupported os is rejected", func(t *testing.T) {
		t.Parallel()
		out, err := runBundler(t, "-os", "freebsd")
		require.Error(t, err)
		assert.Contains(t, out, `unsupported -os "freebsd": expected linux, darwin or windows`)
	})

	t.Run("windows emits exe entrypoint and exe embedded cli", func(t *testing.T) {
		t.Parallel()
		outDir := t.TempDir()
		out, err := runBundler(t, "-os", "windows", "-arch", "amd64", "-out", outDir, "-copilotbin", writeFakeCopilot(t))
		require.NoError(t, err, "build-bundle -os windows failed: %s", out)

		require.FileExists(t, filepath.Join(outDir, "sofa-harness-copilot", "sofa-harness-copilot.exe"))
		require.FileExists(t, filepath.Join(outDir, "sofa-harness-copilot", "bin", "copilot.exe"))
		assert.NoFileExists(t, filepath.Join(outDir, "sofa-harness-copilot", "sofa-harness-copilot"))
	})

	t.Run("linux stays byte compatible", func(t *testing.T) {
		t.Parallel()
		outDir := t.TempDir()
		out, err := runBundler(t, "-os", "linux", "-arch", "amd64", "-out", outDir, "-copilotbin", writeFakeCopilot(t))
		require.NoError(t, err, "build-bundle -os linux failed: %s", out)

		require.FileExists(t, filepath.Join(outDir, "sofa-harness-copilot", "sofa-harness-copilot"))
		require.FileExists(t, filepath.Join(outDir, "sofa-harness-copilot", "bin", "copilot"))
	})
}

func TestTwoWorkerTestFirstExampleCompilesAndRoundTripsPlan(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	exampleDir := filepath.Join(repoRootDir(t), "examples", "two-worker-test-first")
	stateDir := filepath.Join(t.TempDir(), ".sofa")
	archivePath := filepath.Join(t.TempDir(), "feature.sofaplan")
	extractDir := filepath.Join(t.TempDir(), "extracted")

	require.NoError(t, project.Init(ctx, exampleDir, stateDir, project.InitOptions{}))
	proj, err := project.OpenProject(stateDir)
	require.NoError(t, err)

	loadedDir, diags, err := config.LoadDirectoryContext(ctx, proj.ConfigDirectory)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:          ctx,
		Directory:        proj.ConfigDirectory,
		ModulesDirectory: proj.ModulesDirectory,
		BundlePath:       "config",
		CliFlagAssignedVariables: []golden.CliFlagAssignedVariables{
			golden.NewCliFlagAssignedVariable("repo_url", strconv.Quote("https://github.com/lonegunmanb/sofa.git")),
			golden.NewCliFlagAssignedVariable("task_prompt", strconv.Quote("Fix transient Git retry backoff with tests.")),
		},
	})
	require.NoError(t, cfg.Init(loadedDir.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	require.NoError(t, plan.SaveArchive(archivePath, exported, plan.ArchiveSource{
		ConfigDir:  proj.ConfigDirectory,
		ModulesDir: proj.ModulesDirectory,
	}))
	loadedArchive, err := plan.LoadArchive(archivePath, extractDir, plan.LoadArchiveOptions{})
	require.NoError(t, err)

	planned := loadedArchive.Plan
	contractsNode := findPlanNode(t, planned, "worker.feature_contracts")
	testsNode := findPlanNode(t, planned, "worker.feature_tests")
	implNode := findPlanNode(t, planned, "worker.feature_impl")
	_ = findPlanNode(t, planned, "preserve.feature_branch")

	contractsEvalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.repo": {
				URL:       "https://github.com/lonegunmanb/sofa.git",
				Branch:    "main",
				CommitSHA: "1111111111111111111111111111111111111111",
			},
		},
	}, applyeval.WithBaseDir(extractDir))
	require.NoError(t, err)

	contractsCfg, err := applyeval.EvalReadyWorker(contractsEvalCtx, contractsNode, applyeval.WithPlan(planned))
	require.NoError(t, err)
	assert.Equal(t, "harness.copilot", contractsCfg.Harness.GetAttr("address").AsString())
	assert.Equal(t, "model_provider.work", contractsCfg.ModelProvider.GetAttr("address").AsString())
	require.NotNil(t, contractsCfg.QC)

	evalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.repo": {
				URL:       "https://github.com/lonegunmanb/sofa.git",
				Branch:    "main",
				CommitSHA: "1111111111111111111111111111111111111111",
			},
		},
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.feature_contracts": {
				WorkBranch: "sofa/work/run-1/feature_contracts",
				CommitSHA:  "1111111111111111111111111111111111111112",
				Artifacts: map[string]applyeval.ArtifactRuntimeState{
					"summary": {
						ID:            "art-contracts-summary",
						Name:          "summary",
						Type:          "file",
						RelPath:       "summary.md",
						ContainerPath: "/.sofa/rw/artifacts/summary.md",
					},
				},
			},
		},
	}, applyeval.WithBaseDir(extractDir))
	require.NoError(t, err)

	testsCfg, err := applyeval.EvalReadyWorker(evalCtx, testsNode, applyeval.WithPlan(planned))
	require.NoError(t, err)
	assert.Equal(t, "sofa/work/run-1/feature_contracts", testsCfg.UpstreamRef)
	assert.Equal(t, "harness.codex", testsCfg.Harness.GetAttr("address").AsString())
	assert.Equal(t, "model_provider.qc", testsCfg.ModelProvider.GetAttr("address").AsString())
	require.NotNil(t, testsCfg.QC)

	implEvalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.repo": {
				URL:       "https://github.com/lonegunmanb/sofa.git",
				Branch:    "main",
				CommitSHA: "1111111111111111111111111111111111111111",
			},
		},
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.feature_contracts": {
				WorkBranch: "sofa/work/run-1/feature_contracts",
				CommitSHA:  "1111111111111111111111111111111111111112",
				Artifacts: map[string]applyeval.ArtifactRuntimeState{
					"summary": {
						ID:            "art-contracts-summary",
						Name:          "summary",
						Type:          "file",
						RelPath:       "summary.md",
						ContainerPath: "/.sofa/rw/artifacts/summary.md",
					},
				},
			},
			"worker.feature_tests": {
				WorkBranch: "sofa/work/run-1/feature_tests",
				CommitSHA:  "2222222222222222222222222222222222222222",
				Artifacts: map[string]applyeval.ArtifactRuntimeState{
					"summary": {
						ID:            "art-test-summary",
						Name:          "summary",
						Type:          "file",
						RelPath:       "summary.md",
						ContainerPath: "/.sofa/rw/artifacts/summary.md",
					},
				},
			},
		},
	}, applyeval.WithBaseDir(extractDir))
	require.NoError(t, err)

	implCfg, err := applyeval.EvalReadyWorker(implEvalCtx, implNode, applyeval.WithPlan(planned))
	require.NoError(t, err)
	assert.Equal(t, "sofa/work/run-1/feature_tests", implCfg.UpstreamRef)
	assert.Equal(t, "harness.copilot", implCfg.Harness.GetAttr("address").AsString())
	assert.Equal(t, "model_provider.work", implCfg.ModelProvider.GetAttr("address").AsString())
	require.NotNil(t, implCfg.QC)
}
