// Command package-release-plugins builds the self-contained copilot, codex, and
// claude harness bundles and archives each one as
// sofa-harness-<name>_<os>_<arch>.zip.
//
// It deliberately delegates to the plugin-owned bundlers so the release ZIP has
// exactly the same layout the runtime installer expects:
//
//	~/.sofa/plugins/sofa-harness-<name>/<os>_<arch>/
package main

import (
	"archive/zip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const defaultPluginsOutDir = "dist/plugins"

var releasePlugins = []string{"copilot", "codex", "claude"}

type releaseTarget struct {
	OS   string
	Arch string
}

func main() {
	pluginFlag := flag.String("plugin", "all", "plugin name, comma-separated names, or all (copilot, codex, claude)")
	osFlag := flag.String("os", runtime.GOOS, "target GOOS (linux, darwin, windows)")
	archFlag := flag.String("arch", runtime.GOARCH, "target GOARCH (amd64, arm64)")
	outDir := flag.String("out", defaultPluginsOutDir, "output directory for sofa-harness-<name>_<os>_<arch>.zip")
	flag.Parse()

	plugins, err := parsePlugins(*pluginFlag)
	if err != nil {
		fatalf("%v", err)
	}
	target, err := validateReleaseTarget(*osFlag, *archFlag)
	if err != nil {
		fatalf("%v", err)
	}
	repoRoot, err := findRepoRoot()
	if err != nil {
		fatalf("%v", err)
	}
	outAbs, err := filepath.Abs(*outDir)
	if err != nil {
		fatalf("resolve output directory %q: %v", *outDir, err)
	}

	for _, plugin := range plugins {
		archivePath, err := packagePlugin(repoRoot, outAbs, plugin, target)
		if err != nil {
			fatalf("package %s for %s/%s: %v", plugin, target.OS, target.Arch, err)
		}
		fmt.Printf("Packaged %s\n", archivePath)
	}
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "package-release-plugins: "+format+"\n", args...)
	os.Exit(1)
}

func parsePlugins(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("-plugin must not be empty")
	}
	if raw == "all" {
		return append([]string(nil), releasePlugins...), nil
	}
	supported := make(map[string]bool, len(releasePlugins))
	for _, name := range releasePlugins {
		supported[name] = true
	}
	seen := make(map[string]bool)
	var plugins []string
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			return nil, fmt.Errorf("-plugin %q contains an empty name", raw)
		}
		if !supported[name] {
			return nil, fmt.Errorf("unsupported plugin %q: expected copilot, codex, or claude", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("plugin %q listed more than once", name)
		}
		seen[name] = true
		plugins = append(plugins, name)
	}
	return plugins, nil
}

func validateReleaseTarget(targetOS, arch string) (releaseTarget, error) {
	switch targetOS {
	case "linux", "darwin", "windows":
	default:
		return releaseTarget{}, fmt.Errorf("unsupported -os %q: expected linux, darwin, or windows", targetOS)
	}
	switch arch {
	case "amd64", "arm64":
	default:
		return releaseTarget{}, fmt.Errorf("unsupported -arch %q: expected amd64 or arm64", arch)
	}
	return releaseTarget{OS: targetOS, Arch: arch}, nil
}

func pluginArchiveName(plugin, targetOS, arch string) string {
	return fmt.Sprintf("sofa-harness-%s_%s_%s.zip", plugin, targetOS, arch)
}

func packagePlugin(repoRoot, outDir, plugin string, target releaseTarget) (string, error) {
	staging, err := os.MkdirTemp("", "sofa-release-"+plugin+"-*")
	if err != nil {
		return "", fmt.Errorf("create staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(staging) }()

	if err := runBundler(repoRoot, plugin, target, staging); err != nil {
		return "", err
	}
	bundleDir := filepath.Join(staging, "sofa-harness-"+plugin)
	info, err := os.Stat(bundleDir)
	if err != nil {
		return "", fmt.Errorf("bundler did not create %q: %w", bundleDir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("bundler output %q is not a directory", bundleDir)
	}

	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return "", fmt.Errorf("create output directory %q: %w", outDir, err)
	}
	archivePath := filepath.Join(outDir, pluginArchiveName(plugin, target.OS, target.Arch))
	if err := writeBundleZip(bundleDir, archivePath, target.OS); err != nil {
		return "", err
	}
	return archivePath, nil
}

func runBundler(repoRoot, plugin string, target releaseTarget, staging string) error {
	pluginRoot := filepath.Join(repoRoot, "plugins", "sofa-harness-"+plugin)
	var cmd *exec.Cmd
	switch plugin {
	case "copilot", "codex":
		//nolint:gosec // G204: release packaging invokes the repository's own Go build-bundle script
		cmd = exec.CommandContext(context.Background(), "go", "run", "./scripts/build-bundle.go",
			"-out", staging, "-os", target.OS, "-arch", target.Arch)
	case "claude":
		python := strings.TrimSpace(os.Getenv("SOFA_PYTHON"))
		if python == "" {
			python = "python3"
			if runtime.GOOS == "windows" {
				python = "python"
			}
		}
		wheelPath, err := buildNibSDKWheel(repoRoot, staging, python)
		if err != nil {
			return fmt.Errorf("build nib-harness-sdk wheel: %w", err)
		}
		//nolint:gosec // G204: release packaging invokes the repository's own Python build-bundle script
		cmd = exec.CommandContext(context.Background(), python, "scripts/build_linux_bundle.py",
			"--out", staging, "--os", target.OS, "--arch", target.Arch,
			"--nib-sdk-wheel", wheelPath)
	default:
		return fmt.Errorf("unsupported plugin %q", plugin)
	}
	cmd.Dir = pluginRoot
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run %s bundler: %w", plugin, err)
	}
	return nil
}

// buildNibSDKWheel builds a local wheel for nib/sdk/python into a temp dir under
// staging so sofa-harness-claude bundles the exact workspace SDK without querying PyPI.
func buildNibSDKWheel(repoRoot, staging, python string) (string, error) {
	sdkDir := filepath.Join(repoRoot, "nib", "sdk", "python")
	wheelDir := filepath.Join(staging, "nib-sdk-wheel")
	if err := os.MkdirAll(wheelDir, 0o750); err != nil {
		return "", fmt.Errorf("create wheel dir: %w", err)
	}
	var cmd *exec.Cmd
	if uvBin, err := exec.LookPath("uv"); err == nil && uvBin != "" {
		//nolint:gosec // G204: invokes uv on the workspace nib/sdk/python directory
		cmd = exec.CommandContext(context.Background(), uvBin, "build", "--wheel", "--out-dir", wheelDir, sdkDir)
	} else {
		//nolint:gosec // G204: invokes python -m pip wheel on the workspace nib/sdk/python directory
		cmd = exec.CommandContext(context.Background(), python, "-m", "pip", "wheel", "--no-deps", "--wheel-dir", wheelDir, sdkDir)
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	if err := cmd.Run(); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(wheelDir)
	if err != nil {
		return "", fmt.Errorf("read wheel dir: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(strings.ToLower(entry.Name()), ".whl") {
			return filepath.Join(wheelDir, entry.Name()), nil
		}
	}
	return "", fmt.Errorf("no .whl file produced in %q", wheelDir)
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("getwd: %w", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "cmd", "sofa")); err == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not locate sofa repository root from %q", dir)
		}
		dir = parent
	}
}

// writeBundleZip archives bundleRoot with deterministic metadata. On non-Windows
// targets executable entries get mode 0755 in the ZIP external attributes so the
// installer extracts them runnable even when the release was assembled on a
// filesystem that dropped Unix permission bits.
func writeBundleZip(bundleRoot, zipPath, targetOS string) error {
	bundleRoot, err := filepath.Abs(bundleRoot)
	if err != nil {
		return fmt.Errorf("resolve bundle root %q: %w", bundleRoot, err)
	}
	if err := os.MkdirAll(filepath.Dir(zipPath), 0o750); err != nil {
		return fmt.Errorf("create archive parent: %w", err)
	}
	//nolint:gosec // G304: zipPath is the release archive path built from validated OS/arch flags
	out, err := os.OpenFile(zipPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create archive %q: %w", zipPath, err)
	}
	writer := zip.NewWriter(out)
	walkErr := filepath.WalkDir(bundleRoot, func(filePath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect %q: %w", filePath, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("bundle must not contain symlinks: %q", filePath)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("bundle entry %q must be a regular file", filePath)
		}
		rel, err := filepath.Rel(bundleRoot, filePath)
		if err != nil {
			return fmt.Errorf("relativize %q: %w", filePath, err)
		}
		rel = filepath.ToSlash(rel)
		mode := fs.FileMode(0o644)
		if isExecutableBundleEntry(rel, info.Mode(), targetOS) {
			mode = 0o755
		}
		header := &zip.FileHeader{Name: rel, Method: zip.Deflate}
		header.SetModTime(time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC))
		header.SetMode(mode)
		dest, err := writer.CreateHeader(header)
		if err != nil {
			return fmt.Errorf("create archive entry %q: %w", rel, err)
		}
		//nolint:gosec // G304: filePath is a regular file walked under the resolved bundleRoot
		src, err := os.Open(filePath)
		if err != nil {
			return fmt.Errorf("open %q: %w", filePath, err)
		}
		_, copyErr := io.Copy(dest, src)
		closeErr := src.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			return fmt.Errorf("write archive entry %q: %w", rel, err)
		}
		return nil
	})
	closeWriterErr := writer.Close()
	closeFileErr := out.Close()
	if err := errors.Join(walkErr, closeWriterErr, closeFileErr); err != nil {
		return fmt.Errorf("write archive %q: %w", zipPath, err)
	}
	return nil
}

func isExecutableBundleEntry(rel string, mode fs.FileMode, targetOS string) bool {
	if targetOS == "windows" {
		return false
	}
	if mode.Perm()&0o111 != 0 {
		return true
	}
	if !strings.Contains(rel, "/") && strings.HasPrefix(rel, "sofa-harness-") {
		return true
	}
	if strings.HasPrefix(rel, "bin/") || strings.HasPrefix(rel, "python/bin/") {
		return true
	}
	if path.Base(rel) == "claude" && strings.Contains(rel, "_bundled/") {
		return true
	}
	return false
}
