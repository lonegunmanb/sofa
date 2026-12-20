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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/scripts/plugininstall"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "install-local-plugins: %v\n", err)
		os.Exit(1)
	}
}

type installerConfig struct {
	pluginDir     string
	targetOS      string
	arch          string
	runtimeBin    string
	copilotBin    string
	copilotSrc    string
	cacheDir      string
	codexBin      string
	codexSrc      string
	skipAgySDK    bool
	skipClaudeSDK bool
	nibSDKWheel   string
	host          bool
	printTarget   bool
	only          plugininstall.NamesFlag
}

func parseInstallerFlags() (installerConfig, error) {
	defaultPluginDir := filepath.Join(".sofa", "plugins")
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		defaultPluginDir = filepath.Join(home, ".sofa", "plugins")
	}

	var cfg installerConfig
	flag.StringVar(&cfg.pluginDir, "plugin-dir", defaultPluginDir, "destination plugin root directory")
	flag.BoolVar(&cfg.host, "host", false, "install for the current host OS/arch (equivalent to -os runtime.GOOS -arch runtime.GOARCH)")
	flag.StringVar(&cfg.targetOS, "os", "", "target operating system (linux, darwin or windows; defaults to linux)")
	flag.StringVar(&cfg.arch, "arch", "", "target architecture (amd64 or arm64; auto-detected when empty)")
	flag.StringVar(&cfg.runtimeBin, "runtime-bin", "podman", "container runtime binary for platform detection")
	flag.StringVar(&cfg.copilotBin, "copilot-linux-bin", "", "path to a pre-downloaded Linux copilot binary (overrides copilot-sdk bundler)")
	flag.StringVar(&cfg.copilotSrc, "copilot-src", "", "Go package or local stub path to cross-compile as bin/copilot (overrides copilot-sdk bundler)")
	flag.StringVar(&cfg.cacheDir, "cache-dir", filepath.Join(".sofa", "cache"), "cache directory for plugin bundler artifacts")
	flag.BoolVar(&cfg.skipAgySDK, "skip-agy-sdk", false, "pass --skip-sdk to the sofa-harness-agy bundler")
	flag.StringVar(&cfg.codexBin, "codex-linux-bin", "", "path to a pre-downloaded codex binary (overrides the pinned release download)")
	flag.StringVar(&cfg.codexSrc, "codex-src", "", "Go package or local stub directory cross-compiled as bin/codex (overrides the pinned release download)")
	flag.BoolVar(&cfg.skipClaudeSDK, "skip-claude-sdk", false, "pass --skip-sdk to the sofa-harness-claude bundler")
	flag.StringVar(&cfg.nibSDKWheel, "nib-sdk-wheel", "", "path to a prebuilt nib-harness-sdk .whl (defaults to building/caching nib/sdk/python)")
	flag.Var(&cfg.only, "only", "optional filter: copilot, agy, codex, claude (repeatable or comma separated; empty installs all four)")
	flag.BoolVar(&cfg.printTarget, "print-target", false, "print the resolved <os>/<arch> target and exit without building")
	flag.Parse()

	if strings.TrimSpace(cfg.copilotBin) != "" && strings.TrimSpace(cfg.copilotSrc) != "" {
		return cfg, errors.New("-copilot-linux-bin and -copilot-src are mutually exclusive")
	}
	if strings.TrimSpace(cfg.codexBin) != "" && strings.TrimSpace(cfg.codexSrc) != "" {
		return cfg, errors.New("-codex-linux-bin and -codex-src are mutually exclusive")
	}
	return cfg, nil
}

func run() error {
	cfg, err := parseInstallerFlags()
	if err != nil {
		return err
	}
	selected, err := plugininstall.ResolveSelection(cfg.only)
	if err != nil {
		return err
	}
	targetOS, arch, hostMode, err := resolveTargetPlatform(cfg.host, strings.TrimSpace(cfg.targetOS), strings.TrimSpace(cfg.arch), strings.TrimSpace(cfg.runtimeBin))
	if err != nil {
		return err
	}
	if cfg.printTarget {
		fmt.Printf("%s/%s (host mode: %t)\n", targetOS, arch, hostMode)
		return nil
	}
	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}
	pluginDir, err := filepath.Abs(strings.TrimSpace(cfg.pluginDir))
	if err != nil {
		return fmt.Errorf("resolve -plugin-dir: %w", err)
	}
	pluginDir = filepath.Clean(pluginDir)
	cacheDir := strings.TrimSpace(cfg.cacheDir)
	if !filepath.IsAbs(cacheDir) {
		cacheDir = filepath.Join(repoRoot, cacheDir)
	}
	cacheDir = filepath.Clean(cacheDir)
	fmt.Printf("Target platform: %s/%s (host mode: %t)\nPlugin dir: %s\n", targetOS, arch, hostMode, pluginDir)
	nibSDKWheel, cleanupNibSDKWheel, err := prepareNibSDKWheel(repoRoot, cacheDir, selected, strings.TrimSpace(cfg.nibSDKWheel))
	if err != nil {
		return fmt.Errorf("prepare nib-harness-sdk wheel: %w", err)
	}
	defer cleanupNibSDKWheel()
	return installSelectedPlugins(cfg, selected, repoRoot, pluginDir, cacheDir, targetOS, arch, hostMode, nibSDKWheel)
}

func installSelectedPlugins(cfg installerConfig, selected map[string]bool, repoRoot, pluginDir, cacheDir, targetOS, arch string, hostMode bool, nibSDKWheel string) error {
	if selected["copilot"] {
		if err := buildAndInstallCopilot(repoRoot, pluginDir, cacheDir, targetOS, arch, strings.TrimSpace(cfg.copilotBin), strings.TrimSpace(cfg.copilotSrc)); err != nil {
			return fmt.Errorf("install sofa-harness-copilot: %w", err)
		}
	}
	if selected["agy"] {
		if err := buildAndInstallAgy(repoRoot, pluginDir, targetOS, arch, hostMode, cfg.skipAgySDK, nibSDKWheel); err != nil {
			return fmt.Errorf("install sofa-harness-agy: %w", err)
		}
	}
	if selected["codex"] {
		if err := buildAndInstallCodex(repoRoot, pluginDir, targetOS, arch, strings.TrimSpace(cfg.codexBin), strings.TrimSpace(cfg.codexSrc)); err != nil {
			return fmt.Errorf("install sofa-harness-codex: %w", err)
		}
	}
	if selected["claude"] {
		if err := buildAndInstallClaude(repoRoot, pluginDir, targetOS, arch, cfg.skipClaudeSDK, nibSDKWheel); err != nil {
			return fmt.Errorf("install sofa-harness-claude: %w", err)
		}
	}
	return nil
}

const nibSDKDistribution = "nib-harness-sdk"

func prepareNibSDKWheel(repoRoot, cacheDir string, selected map[string]bool, explicitWheel string) (string, func(), error) {
	if !selected["claude"] && !selected["agy"] {
		return "", func() {}, nil
	}
	cachePath, err := ensureNibSDKWheel(repoRoot, cacheDir, explicitWheel)
	if err != nil || explicitWheel != "" || cachePath == "" {
		return cachePath, func() {}, err
	}
	privateDir, err := os.MkdirTemp("", "sofa-nib-sdk-wheel-*")
	if err != nil {
		return "", func() {}, fmt.Errorf("create private nib-sdk wheel dir: %w", err)
	}
	privatePath := filepath.Join(privateDir, filepath.Base(cachePath))
	if err := copyRegularFile(cachePath, privatePath); err != nil {
		_ = removeAllSafe(privateDir)
		return "", func() {}, fmt.Errorf("stage private nib-harness-sdk wheel copy: %w", err)
	}
	return privatePath, func() { _ = removeAllSafe(privateDir) }, nil
}

// ensureNibSDKWheel returns a standard PEP 517 nib-harness-sdk wheel keyed by
// a manifest of the current SDK source paths and contents.
func ensureNibSDKWheel(repoRoot, cacheDir, explicitWheel string) (string, error) {
	if explicitWheel != "" {
		return validateNibSDKWheel(explicitWheel)
	}
	sdkDir := filepath.Join(repoRoot, "nib", "sdk", "python")
	manifest, err := nibSDKSourceManifest(sdkDir)
	if err != nil {
		return "", fmt.Errorf("hash nib-harness-sdk sources: %w", err)
	}
	wheelDir := filepath.Join(cacheDir, "nib-harness-sdk")
	entryDir := filepath.Join(wheelDir, manifest)
	if cached, ok := findCachedNibSDKWheel(entryDir); ok {
		fmt.Printf("Using cached nib-harness-sdk wheel: %s\n", cached)
		return cached, nil
	}
	return buildAndCacheNibSDKWheel(sdkDir, wheelDir, manifest)
}

func validateNibSDKWheel(explicit string) (string, error) {
	abs, err := filepath.Abs(explicit)
	if err != nil {
		return "", fmt.Errorf("resolve -nib-sdk-wheel %q: %w", explicit, err)
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return "", fmt.Errorf("inspect -nib-sdk-wheel %q: %w", abs, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", fmt.Errorf("-nib-sdk-wheel %q must be a non-empty regular file", abs)
	}
	if strings.ToLower(filepath.Ext(abs)) != ".whl" {
		return "", fmt.Errorf("-nib-sdk-wheel %q must be a .whl file", abs)
	}
	return abs, nil
}

func ignoredNibSDKSourceDir(name string) bool {
	switch name {
	case "__pycache__", ".venv", "build", "dist", ".pytest_cache", ".ruff_cache", ".mypy_cache", ".git":
		return true
	}
	return strings.HasSuffix(name, ".egg-info")
}

func nibSDKSourcePaths(sdkDir string) ([]string, error) {
	var rels []string
	err := filepath.WalkDir(sdkDir, func(filePath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if filePath != sdkDir && ignoredNibSDKSourceDir(entry.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink %q is not allowed in nib/sdk/python", filePath)
		}
		if strings.HasSuffix(entry.Name(), ".pyc") || strings.HasSuffix(entry.Name(), ".pyo") {
			return nil
		}
		rel, err := filepath.Rel(sdkDir, filePath)
		if err != nil {
			return err
		}
		rels = append(rels, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(rels)
	return rels, nil
}

func nibSDKSourceManifest(sdkDir string) (string, error) {
	rels, err := nibSDKSourcePaths(sdkDir)
	if err != nil {
		return "", err
	}
	digest := sha256.New()
	for _, rel := range rels {
		data, err := os.ReadFile(filepath.Join(sdkDir, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		digest.Write([]byte(rel))
		digest.Write([]byte{0})
		digest.Write(data)
		digest.Write([]byte{0})
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func copyNibSDKCleanSource(sdkDir, dstDir string) error {
	rels, err := nibSDKSourcePaths(sdkDir)
	if err != nil {
		return err
	}
	for _, rel := range rels {
		data, err := os.ReadFile(filepath.Join(sdkDir, filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		target := filepath.Join(dstDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func findCachedNibSDKWheel(wheelDir string) (string, bool) {
	entries, err := os.ReadDir(wheelDir)
	if err != nil {
		return "", false
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, strings.ReplaceAll(nibSDKDistribution, "-", "_")+"-") || !strings.HasSuffix(name, ".whl") {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		return filepath.Join(wheelDir, name), true
	}
	return "", false
}

func buildAndCacheNibSDKWheel(sdkDir, wheelDir, manifest string) (string, error) {
	if err := os.MkdirAll(wheelDir, 0o755); err != nil {
		return "", fmt.Errorf("create nib-sdk wheel cache dir %q: %w", wheelDir, err)
	}
	stageRoot, err := os.MkdirTemp("", "sofa-nib-sdk-build-*")
	if err != nil {
		return "", fmt.Errorf("create wheel staging dir: %w", err)
	}
	defer func() { _ = removeAllSafe(stageRoot) }()

	stagedSrc := filepath.Join(stageRoot, "src")
	if err := copyNibSDKCleanSource(sdkDir, stagedSrc); err != nil {
		return "", fmt.Errorf("stage clean nib-harness-sdk sources: %w", err)
	}
	outDir := filepath.Join(stageRoot, "dist")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", fmt.Errorf("create wheel output dir: %w", err)
	}
	if err := runNibSDKWheelBuild(stagedSrc, outDir); err != nil {
		return "", err
	}
	built, ok := findCachedNibSDKWheel(outDir)
	if !ok {
		return "", fmt.Errorf("nib-harness-sdk wheel build produced no .whl in %q", outDir)
	}
	finalPath, err := publishNibSDKWheel(wheelDir, manifest, built)
	if err != nil {
		return "", err
	}
	fmt.Printf("Built nib-harness-sdk wheel: %s\n", finalPath)
	return finalPath, nil
}

func publishNibSDKWheel(wheelDir, manifest, built string) (string, error) {
	finalDir := filepath.Join(wheelDir, manifest)
	if cached, ok := findCachedNibSDKWheel(finalDir); ok {
		return cached, nil
	}
	publishDir, err := os.MkdirTemp(wheelDir, ".publish-*")
	if err != nil {
		return "", fmt.Errorf("create wheel publish dir: %w", err)
	}
	defer func() { _ = removeAllSafe(publishDir) }()
	published := filepath.Join(publishDir, filepath.Base(built))
	if err := copyRegularFile(built, published); err != nil {
		return "", fmt.Errorf("stage nib-harness-sdk wheel for publish: %w", err)
	}
	if err := os.Rename(publishDir, finalDir); err != nil {
		if cached, ok := findCachedNibSDKWheel(finalDir); ok {
			return cached, nil
		}
		return "", fmt.Errorf("publish nib-harness-sdk wheel cache entry %q: %w", finalDir, err)
	}
	return filepath.Join(finalDir, filepath.Base(built)), nil
}

func copyRegularFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o644)
}

func nibSDKWheelUVArgs(sdkDir, outDir string) []string {
	return []string{"build", "--wheel", "--out-dir", outDir, sdkDir}
}

func nibSDKWheelPipArgs(sdkDir, outDir string) []string {
	return []string{"-m", "pip", "wheel", "--no-deps", "--wheel-dir", outDir, sdkDir}
}

func runNibSDKWheelBuild(sdkDir, outDir string) error {
	var cmd *exec.Cmd
	if _, err := exec.LookPath("uv"); err == nil {
		cmd = exec.CommandContext(context.Background(), "uv", nibSDKWheelUVArgs(sdkDir, outDir)...)
	} else if _, err := exec.LookPath("python3"); err == nil {
		cmd = exec.CommandContext(context.Background(), "python3", nibSDKWheelPipArgs(sdkDir, outDir)...)
	} else if _, err := exec.LookPath("python"); err == nil {
		cmd = exec.CommandContext(context.Background(), "python", nibSDKWheelPipArgs(sdkDir, outDir)...)
	} else {
		return errors.New("neither uv, python3, nor python was found on PATH to build nib-harness-sdk wheel")
	}
	cmd.Dir = sdkDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build nib-harness-sdk wheel: %w", err)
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

func buildAndInstallAgy(repoRoot, pluginDir, targetOS, arch string, hostMode, skipSDK bool, nibWheel string) error {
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
	if hostMode && targetOS != "linux" {
		return installHostAgyEntrypoint(agDir, pluginBase, stageParent, targetOS, arch, exeName, nibWheel)
	}
	if targetOS != "linux" {
		return fmt.Errorf("container bundles for sofa-harness-agy support linux only (requested %s/%s); use -host for a native entrypoint", targetOS, arch)
	}
	scriptArgs := agyBundleArgs(stageParent, arch, skipSDK, nibWheel)
	if err := runPythonBundler(agDir, scriptArgs); err != nil {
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
func installHostAgyEntrypoint(agDir, pluginBase, stageParent, targetOS, arch, exeName, nibWheel string) error {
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
	python := resolveHostAgyPython(agDir)
	if nibWheel != "" {
		if err := stageNibSDKWheel(nibWheel, stagedBundle, python); err != nil {
			return fmt.Errorf("stage nib-harness-sdk wheel for host install: %w", err)
		}
	}
	entryPath := filepath.Join(stagedBundle, entryName)
	body := hostAgyLauncher(targetOS, agDir, python)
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

func stageNibSDKWheel(wheelPath, stagedBundle, python string) error {
	sitePackages := filepath.Join(stagedBundle, "site-packages")
	if err := os.MkdirAll(sitePackages, 0o755); err != nil {
		return fmt.Errorf("create staged host site-packages %q: %w", sitePackages, err)
	}
	if err := installNibSDKHostEnvironment(wheelPath, sitePackages, python); err != nil {
		return err
	}
	wheelsDir := filepath.Join(stagedBundle, "wheels")
	if err := os.MkdirAll(wheelsDir, 0o755); err != nil {
		return err
	}
	return copyRegularFile(wheelPath, filepath.Join(wheelsDir, filepath.Base(wheelPath)))
}

func installNibSDKHostEnvironment(wheelPath, targetDir, python string) error {
	if python == "" {
		return errors.New("no Python interpreter found to install the nib-harness-sdk host environment")
	}
	var uvErr error
	if _, err := exec.LookPath("uv"); err == nil {
		args := []string{"pip", "install", "--target", targetDir, "--python", python, wheelPath}
		if uvErr = runHostWheelInstall("uv pip install", "uv", args, true); uvErr == nil {
			return nil
		}
	}
	args := []string{"-m", "pip", "install", "--target", targetDir, wheelPath}
	if err := runHostWheelInstall("pip install", python, args, false); err != nil {
		if uvErr != nil {
			return fmt.Errorf("install nib-harness-sdk host environment: %w", errors.Join(uvErr, err))
		}
		return fmt.Errorf("install nib-harness-sdk host environment: %w", err)
	}
	return nil
}

func runHostWheelInstall(label, binary string, args []string, useUV bool) error {
	env, extraArgs := hostWheelInstallEnv(useUV)
	cmd := exec.CommandContext(context.Background(), binary, append(args, extraArgs...)...)
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s failed: %w", label, err)
	}
	return nil
}

func wheelInstallEnv() []string {
	var env []string
	for _, item := range os.Environ() {
		key, value, ok := strings.Cut(item, "=")
		if ok && (strings.HasPrefix(key, "UV_") || strings.HasPrefix(key, "PIP_")) && strings.TrimSpace(value) == "" {
			continue
		}
		env = append(env, item)
	}
	return env
}

func hostWheelInstallEnv(useUV bool) ([]string, []string) {
	env := wheelInstallEnv()
	findLinksPIP := envValue(env, "PIP_FIND_LINKS")
	findLinksUV := envValue(env, "UV_FIND_LINKS")
	indexPIP := strings.TrimSpace(envValue(env, "PIP_INDEX_URL"))
	indexUV := strings.TrimSpace(envValue(env, "UV_INDEX_URL"))
	noIndexPIP := strings.TrimSpace(envValue(env, "PIP_NO_INDEX"))
	noIndexUV := strings.TrimSpace(envValue(env, "UV_NO_INDEX"))
	if useUV {
		if strings.TrimSpace(findLinksUV) == "" && strings.TrimSpace(findLinksPIP) != "" {
			env = setEnvValue(env, "UV_FIND_LINKS", findLinksPIP)
		}
		if indexUV == "" && indexPIP != "" {
			env = setEnvValue(env, "UV_INDEX_URL", indexPIP)
		}
		noIndex := envTruthy(noIndexPIP)
		if noIndexUV != "" {
			noIndex = envTruthy(noIndexUV)
		}
		if noIndex {
			return env, []string{"--no-index"}
		}
		return env, nil
	}
	if strings.TrimSpace(findLinksPIP) == "" && strings.TrimSpace(findLinksUV) != "" {
		env = setEnvValue(env, "PIP_FIND_LINKS", findLinksUV)
	}
	if indexPIP == "" && indexUV != "" {
		env = setEnvValue(env, "PIP_INDEX_URL", indexUV)
	}
	if noIndexPIP == "" && (envTruthy(noIndexUV) || envTruthy(envValue(env, "UV_OFFLINE"))) {
		env = setEnvValue(env, "PIP_NO_INDEX", "1")
	}
	return env, nil
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if value, ok := strings.CutPrefix(env[i], prefix); ok {
			return value
		}
	}
	return ""
}

func setEnvValue(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			out = append(out, item)
		}
	}
	return append(out, prefix+value)
}

func resolveHostAgyPython(pluginDir string) string {
	if candidate := checkoutAgyVenvPython(pluginDir); candidate != "" {
		return candidate
	}
	if candidate := uvProjectPython(pluginDir); candidate != "" {
		return candidate
	}
	for _, name := range hostPythonPathCandidates() {
		if resolved, err := exec.LookPath(name); err == nil {
			if abs, absErr := filepath.Abs(resolved); absErr == nil {
				return abs
			}
			return resolved
		}
	}
	return ""
}

func checkoutAgyVenvPython(pluginDir string) string {
	candidates := []string{
		filepath.Join(pluginDir, ".venv", "bin", "python3"),
		filepath.Join(pluginDir, ".venv", "bin", "python"),
	}
	if runtime.GOOS == "windows" {
		candidates = []string{filepath.Join(pluginDir, ".venv", "Scripts", "python.exe")}
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return ""
}

func uvProjectPython(pluginDir string) string {
	uvPath, err := exec.LookPath("uv")
	if err != nil {
		return ""
	}
	cmd := exec.CommandContext(context.Background(), uvPath, "python", "find")
	cmd.Dir = pluginDir
	cmd.Env = wheelInstallEnv()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	candidate := strings.TrimSpace(string(out))
	if candidate == "" {
		return ""
	}
	info, statErr := os.Stat(candidate)
	if statErr != nil || !info.Mode().IsRegular() {
		return ""
	}
	if abs, absErr := filepath.Abs(candidate); absErr == nil {
		return abs
	}
	return candidate
}

func hostPythonPathCandidates() []string {
	if runtime.GOOS == "windows" {
		return []string{"python", "python3"}
	}
	return []string{"python3", "python"}
}

func envTruthy(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// hostAgyLauncher renders the platform launcher body for the host agy entrypoint.
func hostAgyLauncher(targetOS, pluginDir, python string) string {
	uvPythonArg := ""
	if python != "" && !isWithin(filepath.Join(pluginDir, ".venv"), python) {
		uvPythonArg = " --python " + python
	}
	if targetOS == "windows" {
		uvPythonArg = strings.ReplaceAll(uvPythonArg, ` --python `, ` --python "`)
		if uvPythonArg != "" {
			uvPythonArg += `"`
		}
		fallback := python
		if fallback == "" {
			fallback = "python"
		}
		return strings.Join([]string{
			"@echo off",
			"setlocal",
			`set "BUNDLE_DIR=%~dp0"`,
			`set "PLUGIN_DIR=` + pluginDir + `"`,
			`set "PYTHONPATH=%BUNDLE_DIR%site-packages;%PLUGIN_DIR%\src;%PLUGIN_DIR%\src\sofa_harness_agy\proto;%PYTHONPATH%"`,
			`if exist "%PLUGIN_DIR%\.venv\Scripts\python.exe" (`,
			`  "%PLUGIN_DIR%\.venv\Scripts\python.exe" -m sofa_harness_agy %*`,
			"  exit /b %ERRORLEVEL%",
			")",
			"where uv >nul 2>nul",
			"if %ERRORLEVEL%==0 (",
			`  uv run --project "%PLUGIN_DIR%"` + uvPythonArg + ` python -m sofa_harness_agy %*`,
			"  exit /b %ERRORLEVEL%",
			")",
			`"` + fallback + `" -m sofa_harness_agy %*`,
			"exit /b %ERRORLEVEL%",
			"",
		}, "\r\n")
	}
	quotedPython := shellQuote(python)
	fallback := "python3"
	if python != "" {
		fallback = quotedPython
	}
	if uvPythonArg != "" {
		uvPythonArg = " --python " + quotedPython
	}
	return strings.Join([]string{
		"#!/bin/sh",
		"set -eu",
		`BUNDLE_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"`,
		`PLUGIN_DIR=` + shellQuote(pluginDir),
		`PYTHONPATH="$BUNDLE_DIR/site-packages:$PLUGIN_DIR/src:$PLUGIN_DIR/src/sofa_harness_agy/proto${PYTHONPATH:+:$PYTHONPATH}"`,
		"export PYTHONPATH",
		`if [ -x "$PLUGIN_DIR/.venv/bin/python3" ]; then`,
		`  exec "$PLUGIN_DIR/.venv/bin/python3" -m sofa_harness_agy "$@"`,
		"fi",
		"if command -v uv >/dev/null 2>&1; then",
		`  exec uv run --project "$PLUGIN_DIR"` + uvPythonArg + ` python -m sofa_harness_agy "$@"`,
		"fi",
		`exec ` + fallback + ` -m sofa_harness_agy "$@"`,
		"",
	}, "\n")
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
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
func buildAndInstallClaude(repoRoot, pluginDir, targetOS, arch string, skipSDK bool, nibWheel string) error {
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
	if err := runPythonBundler(claudeDir, claudeBundleArgs(stageParent, targetOS, arch, skipSDK, nibWheel)); err != nil {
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
func claudeBundleArgs(stageParent, targetOS, arch string, skipSDK bool, nibWheel string) []string {
	args := plugininstall.ClaudeBundleArgs(stageParent, targetOS, arch, skipSDK)
	if strings.TrimSpace(nibWheel) != "" {
		args = append(args, "--nib-sdk-wheel", nibWheel)
	}
	return args
}

func agyBundleArgs(stageParent, arch string, skipSDK bool, nibWheel string) []string {
	args := []string{"scripts/build_linux_bundle.py", "--out", stageParent, "--arch", arch}
	if skipSDK {
		args = append(args, "--skip-sdk")
	}
	if strings.TrimSpace(nibWheel) != "" {
		args = append(args, "--nib-sdk-wheel", nibWheel)
	}
	return args
}

func runPythonBundler(scriptDir string, args []string) error {
	var cmd *exec.Cmd
	if _, err := exec.LookPath("uv"); err == nil {
		cmd = exec.CommandContext(context.Background(), "uv", append([]string{"run", "--no-project", "python"}, args...)...)
	} else if _, err := exec.LookPath("python3"); err == nil {
		cmd = exec.CommandContext(context.Background(), "python3", args...)
	} else if _, err := exec.LookPath("python"); err == nil {
		cmd = exec.CommandContext(context.Background(), "python", args...)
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
