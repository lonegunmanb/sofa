//go:build ignore

// Command install-local-plugins cross-builds and atomically installs local
// sofa-harness-copilot, sofa-harness-agy, sofa-harness-codex and
// sofa-harness-claude plugin bundles into
// <plugin-dir>/sofa-harness-<name>/<os>_<arch>/ so sofa server --dev and
// internal/harness/installer discover them directly in local plugin mode.
// -host installs for the current machine (equivalent to -os runtime.GOOS -arch runtime.GOARCH);
// every bundle is self-contained, so neither mode needs a pre-installed codex
// CLI, claude CLI or Python runtime.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	"github.com/lonegunmanb/sofa/scripts/plugininstall"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "install-local-plugins: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	defaultPluginDir := filepath.Join(".sofa", "plugins")
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		defaultPluginDir = filepath.Join(home, ".sofa", "plugins")
	}

	pluginDirFlag := flag.String("plugin-dir", defaultPluginDir, "destination plugin root directory")
	hostFlag := flag.Bool("host", false, "install for the current host OS/arch (equivalent to -os runtime.GOOS -arch runtime.GOARCH)")
	targetOSFlag := flag.String("os", "", "target operating system (linux, darwin or windows; defaults to linux)")
	archFlag := flag.String("arch", "", "target architecture (amd64 or arm64; auto-detected when empty)")
	runtimeBinFlag := flag.String("runtime-bin", "podman", "container runtime binary for platform detection")
	copilotBinFlag := flag.String("copilot-linux-bin", "", "path to a pre-downloaded Linux copilot binary (overrides copilot-sdk bundler)")
	copilotSrcFlag := flag.String("copilot-src", "", "Go package or local stub path to cross-compile as bin/copilot (overrides copilot-sdk bundler)")
	cacheDirFlag := flag.String("cache-dir", filepath.Join(".sofa", "cache"), "cache directory for plugin bundler artifacts")
	skipAgySDKFlag := flag.Bool("skip-agy-sdk", false, "pass --skip-sdk to the sofa-harness-agy bundler")
	codexBinFlag := flag.String("codex-linux-bin", "", "path to a pre-downloaded codex binary (overrides the pinned release download)")
	codexSrcFlag := flag.String("codex-src", "", "Go package or local stub directory cross-compiled as bin/codex (overrides the pinned release download)")
	skipClaudeSDKFlag := flag.Bool("skip-claude-sdk", false, "pass --skip-sdk to the sofa-harness-claude bundler")
	onlyFlag := &plugininstall.NamesFlag{}
	flag.Var(onlyFlag, "only", "optional filter: copilot, agy, codex, claude (repeatable or comma separated; empty installs all four)")
	printTargetFlag := flag.Bool("print-target", false, "print the resolved <os>/<arch> target and exit without building")
	flag.Parse()

	if strings.TrimSpace(*copilotBinFlag) != "" && strings.TrimSpace(*copilotSrcFlag) != "" {
		return errors.New("-copilot-linux-bin and -copilot-src are mutually exclusive")
	}

	if strings.TrimSpace(*codexBinFlag) != "" && strings.TrimSpace(*codexSrcFlag) != "" {
		return errors.New("-codex-linux-bin and -codex-src are mutually exclusive")
	}

	selected, err := plugininstall.ResolveSelection(*onlyFlag)
	if err != nil {
		return err
	}

	targetOS, arch, hostMode, err := resolveTargetPlatform(*hostFlag, strings.TrimSpace(*targetOSFlag), strings.TrimSpace(*archFlag), strings.TrimSpace(*runtimeBinFlag))
	if err != nil {
		return err
	}
	if *printTargetFlag {
		fmt.Printf("%s/%s (host mode: %t)\n", targetOS, arch, hostMode)
		return nil
	}

	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}

	pluginDir, err := filepath.Abs(strings.TrimSpace(*pluginDirFlag))
	if err != nil {
		return fmt.Errorf("resolve -plugin-dir: %w", err)
	}
	pluginDir = filepath.Clean(pluginDir)

	cacheDir := strings.TrimSpace(*cacheDirFlag)
	if !filepath.IsAbs(cacheDir) {
		cacheDir = filepath.Join(repoRoot, cacheDir)
	}
	cacheDir = filepath.Clean(cacheDir)

	fmt.Printf("Target platform: %s/%s (host mode: %t)\nPlugin dir: %s\n", targetOS, arch, hostMode, pluginDir)

	if selected["copilot"] {
		if err := buildAndInstallCopilot(repoRoot, pluginDir, cacheDir, targetOS, arch, strings.TrimSpace(*copilotBinFlag), strings.TrimSpace(*copilotSrcFlag)); err != nil {
			return fmt.Errorf("install sofa-harness-copilot: %w", err)
		}
	}
	if selected["agy"] {
		if err := buildAndInstallAgy(repoRoot, pluginDir, targetOS, arch, hostMode, *skipAgySDKFlag); err != nil {
			return fmt.Errorf("install sofa-harness-agy: %w", err)
		}
	}
	if selected["codex"] {
		if err := buildAndInstallCodex(repoRoot, pluginDir, targetOS, arch, strings.TrimSpace(*codexBinFlag), strings.TrimSpace(*codexSrcFlag)); err != nil {
			return fmt.Errorf("install sofa-harness-codex: %w", err)
		}
	}
	if selected["claude"] {
		if err := buildAndInstallClaude(repoRoot, pluginDir, targetOS, arch, *skipClaudeSDKFlag); err != nil {
			return fmt.Errorf("install sofa-harness-claude: %w", err)
		}
	}
	return nil
}

// resolveTargetPlatform validates -host/-os/-arch into an explicit target OS and architecture. -host
// enables host installation behaviour and supplies the host OS/arch as defaults, while an explicit -os or
// -arch always wins over the detected host value.
func resolveTargetPlatform(hostMode bool, explicitOS, explicitArch, runtimeBin string) (string, string, bool, error) {
	explicitOS = strings.ToLower(strings.TrimSpace(explicitOS))
	explicitArch = strings.ToLower(strings.TrimSpace(explicitArch))

	// Validate explicit selectors first so both modes report identical messages.
	if explicitOS != "" {
		switch explicitOS {
		case "linux", "darwin", "windows":
		default:
			return "", "", false, fmt.Errorf("unsupported -os %q: expected linux, darwin or windows", explicitOS)
		}
	}
	if explicitArch != "" && explicitArch != "amd64" && explicitArch != "arm64" {
		return "", "", false, fmt.Errorf("unsupported -arch %q: expected amd64 or arm64", explicitArch)
	}

	if !hostMode {
		arch, err := resolveTargetArch(explicitArch, runtimeBin)
		if err != nil {
			return "", "", false, err
		}
		targetOS := explicitOS
		if targetOS == "" {
			targetOS = "linux"
		}
		return targetOS, arch, false, nil
	}

	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return "", "", false, fmt.Errorf("unsupported host architecture %q: expected amd64 or arm64", runtime.GOARCH)
	}
	targetOS := explicitOS
	if targetOS == "" {
		targetOS = runtime.GOOS
	}
	arch := explicitArch
	if arch == "" {
		arch = runtime.GOARCH
	}
	return targetOS, arch, true, nil
}

// executableSuffix reports the platform executable suffix, ".exe" on windows only.
func executableSuffix(targetOS string) string {
	if targetOS == "windows" {
		return ".exe"
	}
	return ""
}

func findRepoRoot() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("getwd: %w", err)
	}
	dir := filepath.Clean(wd)
	for {
		copilotDir := filepath.Join(dir, "plugins", "sofa-harness-copilot", "scripts", "build-bundle.go")
		agDir := filepath.Join(dir, "plugins", "sofa-harness-agy", "scripts", "build_linux_bundle.py")
		if fileExists(copilotDir) && fileExists(agDir) {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("must run inside sofa repository root (could not locate plugins/sofa-harness-{copilot,agy} from %q)", wd)
		}
		dir = parent
	}
}

func resolveTargetArch(explicit, runtimeBin string) (string, error) {
	if explicit != "" {
		switch explicit {
		case "amd64", "arm64":
			return explicit, nil
		default:
			return "", fmt.Errorf("unsupported -arch %q: expected amd64 or arm64", explicit)
		}
	}
	if runtimeBin == "" {
		runtimeBin = "podman"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	engine := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{RuntimeBin: runtimeBin})
	if platform, err := engine.DetectPlatform(ctx); err == nil && platform.OS == "linux" {
		if platform.Arch == "amd64" || platform.Arch == "arm64" {
			return platform.Arch, nil
		}
	}
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
		return runtime.GOARCH, nil
	}
	return "amd64", nil
}

func buildAndInstallCopilot(repoRoot, pluginDir, cacheDir, targetOS, arch, copilotBin, copilotSrc string) error {
	const exeName = "sofa-harness-copilot"
	entryName := exeName + executableSuffix(targetOS)
	pluginBase := filepath.Join(pluginDir, exeName)
	if err := os.MkdirAll(pluginBase, 0o755); err != nil {
		return fmt.Errorf("create plugin base dir %q: %w", pluginBase, err)
	}

	stageParent, err := os.MkdirTemp(pluginBase, ".stage-*")
	if err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}
	defer func() { _ = removeAllSafe(stageParent) }()

	buildArgs := []string{
		"run", "-mod=readonly", "./scripts/build-bundle.go",
		"-out", stageParent,
		"-arch", arch,
	}
	// build-bundle defaults to linux, so only non-linux targets need the explicit -os selector.
	if targetOS != "linux" {
		if !buildBundleSupportsOSFlag(repoRoot) {
			return fmt.Errorf("plugins/%s/scripts/build-bundle.go does not support -os in this checkout, so a %s/%s bundle cannot be built; run this installer on a %s host with -host instead", exeName, targetOS, arch, targetOS)
		}
		buildArgs = append(buildArgs, "-os", targetOS)
	}

	hasSidecarOverride := copilotSrc != "" || copilotBin != ""
	if copilotSrc != "" {
		compiledBin, cleanup, handledLocal, err := tryCompileLocalCopilotStub(repoRoot, stageParent, copilotSrc, targetOS, arch)
		if err != nil {
			return err
		}
		defer cleanup()
		if handledLocal {
			buildArgs = append(buildArgs, "-copilotbin", compiledBin)
		} else {
			buildArgs = append(buildArgs, "-copilotsrc", copilotSrc)
		}
	} else if copilotBin != "" {
		resolvedBin, err := validateExplicitCopilotBin(copilotBin)
		if err != nil {
			return err
		}
		buildArgs = append(buildArgs, "-copilotbin", resolvedBin)
	} else {
		buildArgs = append(buildArgs, "-cache-dir", cacheDir)
	}

	copilotModuleDir := filepath.Join(repoRoot, "plugins", exeName)
	tmpModFile, err := prepareIsolatedGoPluginModFiles(repoRoot, copilotModuleDir, stageParent, exeName)
	if err != nil {
		return fmt.Errorf("prepare isolated go.mod/go.sum: %w", err)
	}

	cmd := exec.Command("go", buildArgs...)
	cmd.Dir = copilotModuleDir
	cmd.Env = withGoFlags(os.Environ(), "-modfile="+tmpModFile)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go %s: %w", strings.Join(buildArgs, " "), err)
	}

	stagedBundle := filepath.Join(stageParent, exeName)
	destDir := filepath.Join(pluginBase, targetOS+"_"+arch)
	if err := atomicReplaceDir(stagedBundle, destDir); err != nil {
		return err
	}
	if err := verifyRegularEntrypoint(destDir, entryName); err != nil {
		return err
	}
	if hasSidecarOverride {
		if err := verifyRegularEntrypoint(filepath.Join(destDir, "bin"), "copilot"+executableSuffix(targetOS)); err != nil {
			return err
		}
	}
	fmt.Printf("Installed %s/%s -> %s\n", targetOS, entryName, destDir)
	return nil
}

// buildBundleSupportsOSFlag reports whether the copilot bundler exposes an `-os` selector.
func buildBundleSupportsOSFlag(repoRoot string) bool {
	src, err := os.ReadFile(filepath.Join(repoRoot, "plugins", "sofa-harness-copilot", "scripts", "build-bundle.go"))
	if err != nil {
		return false
	}
	return strings.Contains(string(src), `flag.String("os"`)
}

func tryCompileLocalCopilotStub(repoRoot, stageParent, copilotSrc, targetOS, arch string) (string, func(), bool, error) {
	noop := func() {}
	candidate := copilotSrc
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(repoRoot, candidate)
	}
	info, err := os.Stat(candidate)
	if err != nil {
		return "", noop, false, nil
	}

	outBin := filepath.Join(stageParent, "copilot-stub-"+targetOS+"-"+arch+executableSuffix(targetOS))
	var cmd *exec.Cmd
	if info.IsDir() {
		if fileExists(filepath.Join(candidate, "go.mod")) {
			cmd = exec.Command("go", "build", "-trimpath", "-o", outBin, ".")
			cmd.Dir = candidate
		} else if isWithin(repoRoot, candidate) && fileExists(filepath.Join(repoRoot, "go.mod")) {
			rel, relErr := filepath.Rel(repoRoot, candidate)
			if relErr != nil {
				return "", noop, false, relErr
			}
			cmd = exec.Command("go", "build", "-mod=readonly", "-trimpath", "-o", outBin, "./"+filepath.ToSlash(rel))
			cmd.Dir = repoRoot
		} else {
			cmd = exec.Command("go", "build", "-trimpath", "-o", outBin, ".")
			cmd.Dir = candidate
			cmd.Env = append(os.Environ(), "GO111MODULE=off")
		}
	} else {
		cmd = exec.Command("go", "build", "-trimpath", "-o", outBin, candidate)
		cmd.Dir = filepath.Dir(candidate)
		if !fileExists(filepath.Join(filepath.Dir(candidate), "go.mod")) {
			cmd.Env = append(os.Environ(), "GO111MODULE=off")
		}
	}
	if len(cmd.Env) == 0 {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, "CGO_ENABLED=0", "GOOS="+targetOS, "GOARCH="+arch)
	out, buildErr := cmd.CombinedOutput()
	if buildErr != nil {
		return "", noop, true, fmt.Errorf("cross-compile -copilot-src %q: %w: %s", copilotSrc, buildErr, strings.TrimSpace(string(out)))
	}
	if err := os.Chmod(outBin, 0o755); err != nil {
		return "", noop, true, err
	}
	return outBin, func() { _ = os.Remove(outBin) }, true, nil
}

func validateExplicitCopilotBin(explicitBin string) (string, error) {
	abs, err := filepath.Abs(explicitBin)
	if err != nil {
		return "", fmt.Errorf("resolve -copilot-linux-bin %q: %w", explicitBin, err)
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return "", fmt.Errorf("inspect -copilot-linux-bin %q: %w", abs, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", fmt.Errorf("-copilot-linux-bin %q must be a non-empty regular file", abs)
	}
	return abs, nil
}

func buildAndInstallAgy(repoRoot, pluginDir, targetOS, arch string, hostMode, skipSDK bool) error {
	const exeName = "sofa-harness-agy"
	pluginBase := filepath.Join(pluginDir, exeName)
	if err := os.MkdirAll(pluginBase, 0o755); err != nil {
		return fmt.Errorf("create plugin base dir %q: %w", pluginBase, err)
	}

	stageParent, err := os.MkdirTemp(pluginBase, ".stage-*")
	if err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}
	defer func() { _ = removeAllSafe(stageParent) }()

	agDir := filepath.Join(repoRoot, "plugins", exeName)
	if hostMode {
		return installHostAgyEntrypoint(agDir, pluginBase, stageParent, targetOS, arch, exeName)
	}
	if targetOS != "linux" {
		return fmt.Errorf("container bundles for sofa-harness-agy support linux only (requested %s/%s); use -host for a native entrypoint", targetOS, arch)
	}
	scriptArgs := []string{"scripts/build_linux_bundle.py", "--out", stageParent, "--arch", arch}
	if skipSDK {
		scriptArgs = append(scriptArgs, "--skip-sdk")
	}

	var cmd *exec.Cmd
	if _, err := exec.LookPath("uv"); err == nil {
		uvArgs := append([]string{"run", "python"}, scriptArgs...)
		cmd = exec.Command("uv", uvArgs...)
	} else if _, err := exec.LookPath("python3"); err == nil {
		cmd = exec.Command("python3", scriptArgs...)
	} else if _, err := exec.LookPath("python"); err == nil {
		cmd = exec.Command("python", scriptArgs...)
	} else {
		return errors.New("neither uv, python3, nor python was found on PATH")
	}
	cmd.Dir = agDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build_linux_bundle.py failed: %w", err)
	}

	stagedBundle := filepath.Join(stageParent, exeName)
	destDir := filepath.Join(pluginBase, targetOS+"_"+arch)
	if err := atomicReplaceDir(stagedBundle, destDir); err != nil {
		return err
	}
	if err := verifyRegularEntrypoint(destDir, exeName); err != nil {
		return err
	}
	fmt.Printf("Installed %s/%s -> %s\n", targetOS, exeName, destDir)
	return nil
}

// installHostAgyEntrypoint stages a symlink-free launcher that runs the agy plugin
// from the local uv project (or its .venv) instead of a self-contained Linux python bundle.
func installHostAgyEntrypoint(agDir, pluginBase, stageParent, targetOS, arch, exeName string) error {
	if _, err := os.Stat(filepath.Join(agDir, "pyproject.toml")); err != nil {
		return fmt.Errorf("agy plugin source %q is missing pyproject.toml: %w", agDir, err)
	}

	entryName := exeName
	if targetOS == "windows" {
		entryName = exeName + ".cmd"
	}
	stagedBundle := filepath.Join(stageParent, exeName)
	if err := os.MkdirAll(stagedBundle, 0o755); err != nil {
		return fmt.Errorf("create staged host entrypoint dir %q: %w", stagedBundle, err)
	}
	entryPath := filepath.Join(stagedBundle, entryName)
	body := hostAgyLauncher(targetOS, agDir)
	if err := os.WriteFile(entryPath, []byte(body), 0o755); err != nil {
		return fmt.Errorf("write host entrypoint %q: %w", entryPath, err)
	}
	if targetOS != "windows" {
		if err := os.Chmod(entryPath, 0o755); err != nil {
			return fmt.Errorf("chmod host entrypoint %q: %w", entryPath, err)
		}
	}

	destDir := filepath.Join(pluginBase, targetOS+"_"+arch)
	if err := atomicReplaceDir(stagedBundle, destDir); err != nil {
		return err
	}
	if err := verifyRegularEntrypoint(destDir, entryName); err != nil {
		return err
	}
	fmt.Printf("Installed %s/%s -> %s\n", targetOS, entryName, destDir)
	return nil
}

// hostAgyLauncher renders the platform launcher body for the host agy entrypoint.
func hostAgyLauncher(targetOS, pluginDir string) string {
	if targetOS == "windows" {
		return strings.Join([]string{
			"@echo off",
			"setlocal",
			`set "PLUGIN_DIR=` + pluginDir + `"`,
			`set "PYTHONPATH=%PLUGIN_DIR%\src;%PLUGIN_DIR%\src\sofa_harness_agy\proto;%PYTHONPATH%"`,
			`if exist "%PLUGIN_DIR%\.venv\Scripts\python.exe" (`,
			`  "%PLUGIN_DIR%\.venv\Scripts\python.exe" -m sofa_harness_agy %*`,
			"  exit /b %ERRORLEVEL%",
			")",
			"where uv >nul 2>nul",
			"if %ERRORLEVEL%==0 (",
			`  uv run --project "%PLUGIN_DIR%" python -m sofa_harness_agy %*`,
			"  exit /b %ERRORLEVEL%",
			")",
			"python -m sofa_harness_agy %*",
			"exit /b %ERRORLEVEL%",
			"",
		}, "\r\n")
	}
	return strings.Join([]string{
		"#!/bin/sh",
		"set -eu",
		`PLUGIN_DIR="` + pluginDir + `"`,
		`PYTHONPATH="$PLUGIN_DIR/src:$PLUGIN_DIR/src/sofa_harness_agy/proto${PYTHONPATH:+:$PYTHONPATH}"`,
		"export PYTHONPATH",
		`if [ -x "$PLUGIN_DIR/.venv/bin/python3" ]; then`,
		`  exec "$PLUGIN_DIR/.venv/bin/python3" -m sofa_harness_agy "$@"`,
		"fi",
		"if command -v uv >/dev/null 2>&1; then",
		`  exec uv run --project "$PLUGIN_DIR" python -m sofa_harness_agy "$@"`,
		"fi",
		`exec python3 -m sofa_harness_agy "$@"`,
		"",
	}, "\n")
}

// buildAndInstallCodex stages the self-contained codex bundle: the plugin
// binary plus the official static bin/codex[.exe], so neither containers nor
// host mode needs a pre-installed codex CLI.
func buildAndInstallCodex(repoRoot, pluginDir, targetOS, arch, codexBin, codexSrc string) error {
	const exeName = "sofa-harness-codex"
	entryName := plugininstall.CodexEntryName(targetOS)
	pluginBase := filepath.Join(pluginDir, exeName)
	if err := os.MkdirAll(pluginBase, 0o755); err != nil {
		return fmt.Errorf("create plugin base dir %q: %w", pluginBase, err)
	}

	stageParent, err := os.MkdirTemp(pluginBase, ".stage-*")
	if err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}
	defer func() { _ = removeAllSafe(stageParent) }()

	moduleDir := filepath.Join(repoRoot, "plugins", exeName)
	// -codex-src accepts a directory or a Go package pattern; resolve both
	// against the plugin module before handing them to the bundler.
	if codexSrc != "" {
		resolvedSrc, resolveErr := plugininstall.ResolveCodexSrc(moduleDir, codexSrc, exec.LookPath)
		if resolveErr != nil {
			return resolveErr
		}
		codexSrc = resolvedSrc
	}
	if codexBin != "" {
		resolvedBin, resolveErr := validateExplicitBinary(codexBin, "codex")
		if resolveErr != nil {
			return resolveErr
		}
		codexBin = resolvedBin
	}

	buildArgs := plugininstall.CodexBundleArgs(stageParent, targetOS, arch, codexBin, codexSrc)
	tmpModFile, err := prepareIsolatedGoPluginModFiles(repoRoot, moduleDir, stageParent, exeName)
	if err != nil {
		return fmt.Errorf("prepare isolated go.mod/go.sum: %w", err)
	}

	cmd := exec.Command("go", buildArgs...)
	cmd.Dir = moduleDir
	cmd.Env = withGoFlags(os.Environ(), "-modfile="+tmpModFile)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go %s: %w", strings.Join(buildArgs, " "), err)
	}

	destDir := plugininstall.StageDir(pluginBase, targetOS, arch)
	if err := atomicReplaceDir(filepath.Join(stageParent, exeName), destDir); err != nil {
		return err
	}
	if err := verifyRegularEntrypoint(destDir, entryName); err != nil {
		return err
	}
	// The bundle must ship its own codex CLI: a host-installed one would
	// silently change behaviour between container and host runs.
	if err := plugininstall.VerifyRegularEntrypoint(filepath.Join(destDir, "bin"), "codex"+executableSuffix(targetOS)); err != nil {
		return err
	}
	fmt.Printf("Installed %s/%s -> %s\n", targetOS, entryName, destDir)
	return nil
}

// buildAndInstallClaude stages the self-contained claude bundle: standalone
// CPython 3.12 plus the claude-agent-sdk wheel with its vendored Claude Code
// binary, so no global claude CLI or Python is required.
func buildAndInstallClaude(repoRoot, pluginDir, targetOS, arch string, skipSDK bool) error {
	const exeName = "sofa-harness-claude"
	entryName := plugininstall.ClaudeEntryName(targetOS)
	pluginBase := filepath.Join(pluginDir, exeName)
	if err := os.MkdirAll(pluginBase, 0o755); err != nil {
		return fmt.Errorf("create plugin base dir %q: %w", pluginBase, err)
	}

	stageParent, err := os.MkdirTemp(pluginBase, ".stage-*")
	if err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}
	defer func() { _ = removeAllSafe(stageParent) }()

	claudeDir := filepath.Join(repoRoot, "plugins", exeName)
	if err := runPythonBundler(claudeDir, plugininstall.ClaudeBundleArgs(stageParent, targetOS, arch, skipSDK)); err != nil {
		return err
	}

	destDir := plugininstall.StageDir(pluginBase, targetOS, arch)
	if err := atomicReplaceDir(filepath.Join(stageParent, exeName), destDir); err != nil {
		return err
	}
	if err := verifyRegularEntrypoint(destDir, entryName); err != nil {
		return err
	}
	if err := plugininstall.VerifyTreeHasNoSymlinks(destDir); err != nil {
		return err
	}
	fmt.Printf("Installed %s/%s -> %s\n", targetOS, entryName, destDir)
	return nil
}

// runPythonBundler executes a plugin bundler script with uv when available and
// a plain python interpreter otherwise.
func runPythonBundler(scriptDir string, args []string) error {
	var cmd *exec.Cmd
	if _, err := exec.LookPath("uv"); err == nil {
		cmd = exec.Command("uv", append([]string{"run", "python"}, args...)...)
	} else if _, err := exec.LookPath("python3"); err == nil {
		cmd = exec.Command("python3", args...)
	} else if _, err := exec.LookPath("python"); err == nil {
		cmd = exec.Command("python", args...)
	} else {
		return errors.New("neither uv, python3, nor python was found on PATH")
	}
	cmd.Dir = scriptDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s failed: %w", filepath.Base(args[0]), err)
	}
	return nil
}

// validateExplicitBinary resolves and sanity-checks an explicitly supplied binary.
func validateExplicitBinary(explicitBin, name string) (string, error) {
	resolved, err := filepath.Abs(strings.TrimSpace(explicitBin))
	if err != nil {
		return "", fmt.Errorf("resolve -%s binary: %w", name, err)
	}
	info, statErr := os.Stat(resolved)
	if statErr != nil {
		return "", fmt.Errorf("stat -%s binary %q: %w", name, resolved, statErr)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("-%s binary %q must be a regular file", name, resolved)
	}
	return resolved, nil
}

func atomicReplaceDir(stagedDir, destDir string) error {
	if _, err := os.Stat(stagedDir); err != nil {
		return fmt.Errorf("staged bundle %q missing: %w", stagedDir, err)
	}
	parent := filepath.Dir(destDir)
	backupDir := filepath.Join(parent, ".backup-"+filepath.Base(destDir))
	_ = removeAllSafe(backupDir)

	hadExisting := false
	if _, err := os.Lstat(destDir); err == nil {
		hadExisting = true
		if err := os.Rename(winLongPath(destDir), winLongPath(backupDir)); err != nil {
			return fmt.Errorf("backup existing bundle %q: %w", destDir, err)
		}
	}

	if err := os.Rename(winLongPath(stagedDir), winLongPath(destDir)); err != nil {
		// Fallback to long-path-safe copy if rename fails across volumes or Windows handles.
		if copyErr := copyTreeSafe(stagedDir, destDir); copyErr != nil {
			if hadExisting {
				_ = os.Rename(winLongPath(backupDir), winLongPath(destDir))
			}
			return fmt.Errorf("activate bundle %q: rename=%v copy=%w", destDir, err, copyErr)
		}
	}
	if hadExisting {
		_ = removeAllSafe(backupDir)
	}
	return nil
}

func verifyRegularEntrypoint(dir, name string) error {
	p := filepath.Join(dir, name)
	info, err := os.Lstat(winLongPath(p))
	if err != nil {
		return fmt.Errorf("verify entrypoint %q: %w", p, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("entrypoint %q must be a regular non-symlink file", p)
	}
	return nil
}

func copyTreeSafe(srcRoot, dstRoot string) error {
	return filepath.WalkDir(winLongPath(srcRoot), func(srcPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(winLongPath(srcRoot), srcPath)
		if err != nil {
			return err
		}
		dstPath := dstRoot
		if rel != "." {
			dstPath = filepath.Join(dstRoot, rel)
		}
		if d.IsDir() {
			return os.MkdirAll(winLongPath(dstPath), 0o755)
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink %q in installed plugin bundle", srcPath)
		}
		if err := os.MkdirAll(winLongPath(filepath.Dir(dstPath)), 0o755); err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		in, err := os.Open(winLongPath(srcPath))
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		out, err := os.OpenFile(winLongPath(dstPath), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, in)
		closeErr := out.Close()
		return errors.Join(copyErr, closeErr)
	})
}

func removeAllSafe(path string) error {
	return os.RemoveAll(winLongPath(path))
}

func winLongPath(p string) string {
	if runtime.GOOS != "windows" {
		return p
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if strings.HasPrefix(abs, `\\?\`) || len(abs) < 240 {
		return abs
	}
	if strings.HasPrefix(abs, `\\`) {
		return `\\?\UNC\` + abs[2:]
	}
	return `\\?\` + abs
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func isWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// prepareIsolatedGoPluginModFiles rewrites the plugin module's `=> ../..`
// replace directive to an absolute repo path so it builds from a staging dir,
// and merges the plugin and root go.sum files into one temporary sum file.
func prepareIsolatedGoPluginModFiles(repoRoot, pluginModuleDir, stageParent, name string) (string, error) {
	modBytes, err := os.ReadFile(filepath.Join(pluginModuleDir, "go.mod"))
	if err != nil {
		return "", err
	}
	replaced := strings.ReplaceAll(string(modBytes), "=> ../..", "=> "+filepath.ToSlash(repoRoot))
	tmpMod := filepath.Join(stageParent, name+".mod")
	if err := os.WriteFile(tmpMod, []byte(replaced), 0o644); err != nil {
		return "", err
	}

	seen := make(map[string]struct{})
	var merged strings.Builder
	for _, sumPath := range []string{
		filepath.Join(pluginModuleDir, "go.sum"),
		filepath.Join(repoRoot, "go.sum"),
	} {
		data, readErr := os.ReadFile(sumPath)
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) {
				continue
			}
			return "", readErr
		}
		for _, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			merged.WriteString(trimmed)
			merged.WriteByte('\n')
		}
	}

	tmpSum := filepath.Join(stageParent, name+".sum")
	if err := os.WriteFile(tmpSum, []byte(merged.String()), 0o644); err != nil {
		return "", err
	}
	return tmpMod, nil
}

func withGoFlags(baseEnv []string, extraFlag string) []string {
	env := make([]string, 0, len(baseEnv)+1)
	existing := ""
	for _, item := range baseEnv {
		if k, v, ok := strings.Cut(item, "="); ok && strings.EqualFold(k, "GOFLAGS") {
			existing = strings.TrimSpace(v)
			continue
		}
		env = append(env, item)
	}
	combined := strings.TrimSpace(existing + " " + extraFlag)
	return append(env, "GOFLAGS="+combined)
}
