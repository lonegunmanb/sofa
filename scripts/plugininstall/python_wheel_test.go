package plugininstall

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	slice247InstallerOnce sync.Once
	slice247InstallerDir  string
	slice247InstallerBin  string
	slice247InstallerErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if slice247InstallerDir != "" {
		_ = os.RemoveAll(slice247InstallerDir)
	}
	os.Exit(code)
}

func slice247RepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func slice247WriteFile(t *testing.T, filePath, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(filePath), err)
	}
	if err := os.WriteFile(filePath, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", filePath, err)
	}
}

func slice247BuildInstaller(t *testing.T, repoRoot string) string {
	t.Helper()
	slice247InstallerOnce.Do(func() {
		dir, err := os.MkdirTemp("", "sofa-plugininstall-bin-*")
		if err != nil {
			slice247InstallerErr = err
			return
		}
		slice247InstallerDir = dir
		bin := filepath.Join(dir, "install-local-plugins")
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		cmd := exec.Command("go", "build", "-o", bin, "./scripts/install-local-plugins.go")
		cmd.Dir = repoRoot
		if out, buildErr := cmd.CombinedOutput(); buildErr != nil {
			slice247InstallerErr = fmt.Errorf("build installer: %w\n%s", buildErr, out)
			return
		}
		slice247InstallerBin = bin
	})
	if slice247InstallerErr != nil {
		t.Fatal(slice247InstallerErr)
	}
	return slice247InstallerBin
}

func slice247RunInstaller(t *testing.T, bin, cwd string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = cwd
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func slice247MakeWheel(t *testing.T, dir, name string, files map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir wheel dir: %v", err)
	}
	target := filepath.Join(dir, name)
	handle, err := os.Create(target)
	if err != nil {
		t.Fatalf("create wheel %s: %v", target, err)
	}
	writer := zip.NewWriter(handle)
	for entry, content := range files {
		part, createErr := writer.Create(entry)
		if createErr != nil {
			t.Fatalf("write wheel entry %s: %v", entry, createErr)
		}
		if _, writeErr := part.Write([]byte(content)); writeErr != nil {
			t.Fatalf("write wheel entry content %s: %v", entry, writeErr)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close wheel writer: %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("close wheel file: %v", err)
	}
	return target
}

func slice247WheelNames(t *testing.T, wheelPath string) map[string]bool {
	t.Helper()
	reader, err := zip.OpenReader(wheelPath)
	if err != nil {
		t.Fatalf("open wheel %s: %v", wheelPath, err)
	}
	defer func() { _ = reader.Close() }()
	names := make(map[string]bool, len(reader.File))
	for _, file := range reader.File {
		names[file.Name] = true
	}
	return names
}

func slice247FindWheels(t *testing.T, root string) []string {
	t.Helper()
	var wheels []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".whl") {
			wheels = append(wheels, path)
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("walk %s: %v", root, err)
	}
	return wheels
}

const slice247TestBackend = `import base64
import hashlib
import os
import time
import zipfile

DIST = "nib_harness_sdk"
VERSION = "0.1.0"
WHEEL_NAME = DIST + "-" + VERSION + "-py3-none-any.whl"
DIST_INFO = DIST + "-" + VERSION + ".dist-info"


def _collect():
    root = os.path.dirname(os.path.abspath(__file__))
    files = {}
    for base in ("src/nib_harness_sdk", "build/lib/nib_harness_sdk"):
        folder = os.path.join(root, base)
        if not os.path.isdir(folder):
            continue
        for dirpath, _, names in os.walk(folder):
            for name in sorted(names):
                full = os.path.join(dirpath, name)
                rel = os.path.relpath(full, folder).replace(os.sep, "/")
                with open(full, "rb") as handle:
                    files["nib_harness_sdk/" + rel] = handle.read()
    files[DIST_INFO + "/METADATA"] = b"Metadata-Version: 2.1\nName: nib-harness-sdk\nVersion: 0.1.0\n"
    files[DIST_INFO + "/WHEEL"] = b"Wheel-Version: 1.0\nGenerator: test\nRoot-Is-Purelib: true\nTag: py3-none-any\n"
    record = []
    for name in sorted(files):
        digest = base64.urlsafe_b64encode(hashlib.sha256(files[name]).digest()).rstrip(b"=").decode("ascii")
        record.append(name + ",sha256=" + digest + "," + str(len(files[name])))
    record.append(DIST_INFO + "/RECORD,,")
    files[DIST_INFO + "/RECORD"] = ("\n".join(record) + "\n").encode("utf-8")
    return files


def get_requires_for_build_wheel(config_settings=None):
    return []


def prepare_metadata_for_build_wheel(metadata_directory, config_settings=None):
    folder = os.path.join(metadata_directory, DIST_INFO)
    os.makedirs(folder, exist_ok=True)
    with open(os.path.join(folder, "METADATA"), "w", encoding="utf-8") as handle:
        handle.write("Metadata-Version: 2.1\nName: nib-harness-sdk\nVersion: 0.1.0\n")
    with open(os.path.join(folder, "WHEEL"), "w", encoding="utf-8") as handle:
        handle.write("Wheel-Version: 1.0\nGenerator: test\nRoot-Is-Purelib: true\nTag: py3-none-any\n")
    return DIST_INFO


def build_wheel(wheel_directory, config_settings=None, metadata_directory=None):
    marker = os.environ.get("SLICE247_BUILD_MARKER")
    if marker:
        with open(marker, "w", encoding="utf-8") as handle:
            handle.write("started")
    delay = float(os.environ.get("SLICE247_BUILD_DELAY", "0") or "0")
    if delay > 0:
        time.sleep(delay)
    files = _collect()
    target = os.path.join(wheel_directory, WHEEL_NAME)
    with zipfile.ZipFile(target, "w", zipfile.ZIP_DEFLATED) as archive:
        for name in sorted(files):
            archive.writestr(name, files[name])
    return WHEEL_NAME
`

func slice247MakeOverlayRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	slice247WriteFile(t, filepath.Join(repo, "plugins", "sofa-harness-copilot", "scripts", "build-bundle.go"), "package main\n")
	slice247WriteFile(t, filepath.Join(repo, "plugins", "sofa-harness-agy", "scripts", "build_linux_bundle.py"), "#!/usr/bin/env python3\n")
	slice247WriteFile(t, filepath.Join(repo, "plugins", "sofa-harness-agy", "pyproject.toml"), "[project]\nname = \"sofa-harness-agy\"\nversion = \"0.0.0\"\n")
	sdk := filepath.Join(repo, "nib", "sdk", "python")
	slice247WriteFile(t, filepath.Join(sdk, "pyproject.toml"), `[build-system]
requires = []
build-backend = "backend"
backend-path = ["."]

[project]
name = "nib-harness-sdk"
version = "0.1.0"
requires-python = ">=3.10"
`)
	slice247WriteFile(t, filepath.Join(sdk, "backend.py"), slice247TestBackend)
	slice247WriteFile(t, filepath.Join(sdk, "src", "nib_harness_sdk", "__init__.py"), "VALUE = 'first'\n")
	slice247WriteFile(t, filepath.Join(sdk, "src", "nib_harness_sdk", "stale_probe.py"), "PROBE = 1\n")
	slice247WriteFile(t, filepath.Join(sdk, "build", "lib", "nib_harness_sdk", "ghost.py"), "# stale build output\n")
	slice247WriteFile(t, filepath.Join(sdk, "src", "nib_harness_sdk.egg-info", "SOURCES.txt"), "stale\n")
	return repo
}

func TestSlice247AgyHostStagesNibSDKWheelWithoutCheckoutImportPath(t *testing.T) {
	repoRoot := slice247RepoRoot(t)
	bin := slice247BuildInstaller(t, repoRoot)
	wheel := slice247MakeWheel(t, t.TempDir(), "nib_harness_sdk-0.1.0-py3-none-any.whl", map[string]string{
		"nib_harness_sdk/__init__.py":              "MARKER = 'staged-sdk'\n",
		"nib_harness_sdk-0.1.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: nib-harness-sdk\nVersion: 0.1.0\n",
		"nib_harness_sdk-0.1.0.dist-info/WHEEL":    "Wheel-Version: 1.0\nTag: py3-none-any\n",
		"nib_harness_sdk-0.1.0.dist-info/RECORD":   "nib_harness_sdk/__init__.py,,\n",
	})

	t.Run("darwin", func(t *testing.T) {
		pluginDir := t.TempDir()
		out, err := slice247RunInstaller(t, bin, repoRoot,
			"-host", "-os", "darwin", "-arch", "arm64", "-only", "agy",
			"-plugin-dir", pluginDir, "-cache-dir", t.TempDir(), "-nib-sdk-wheel", wheel)
		if err != nil {
			t.Fatalf("installer failed: %v\n%s", err, out)
		}
		dest := filepath.Join(pluginDir, "sofa-harness-agy", "darwin_arm64")
		launcher := filepath.Join(dest, "sofa-harness-agy")
		info, statErr := os.Lstat(launcher)
		if statErr != nil {
			t.Fatalf("missing darwin launcher: %v\n%s", statErr, out)
		}
		if info.Mode()&os.ModeSymlink != 0 || info.Mode()&0o111 == 0 {
			t.Fatalf("darwin launcher mode = %v, want regular executable", info.Mode())
		}
		body, readErr := os.ReadFile(launcher)
		if readErr != nil {
			t.Fatalf("read launcher: %v", readErr)
		}
		launcherText := string(body)
		if !strings.Contains(launcherText, `BUNDLE_DIR=`) || !strings.Contains(launcherText, "/site-packages") {
			t.Fatalf("darwin launcher does not reference staged site-packages:\n%s", launcherText)
		}
		stagedModule := filepath.Join(dest, "site-packages", "nib_harness_sdk", "__init__.py")
		if _, statErr := os.Stat(stagedModule); statErr != nil {
			t.Fatalf("staged SDK module missing: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(dest, "wheels", filepath.Base(wheel))); statErr != nil {
			t.Fatalf("staged wheel copy missing: %v", statErr)
		}
		if python, lookErr := exec.LookPath("python3"); lookErr == nil {
			probe := exec.Command(python, "-c", "import nib_harness_sdk; print(nib_harness_sdk.MARKER); print(nib_harness_sdk.__file__)")
			probe.Dir = t.TempDir()
			probe.Env = append(slice247FilterEnv(os.Environ(), "PYTHONPATH"), "PYTHONPATH="+filepath.Join(dest, "site-packages"))
			probeOut, probeErr := probe.CombinedOutput()
			if probeErr != nil {
				t.Fatalf("import staged SDK failed: %v\n%s", probeErr, probeOut)
			}
			text := string(probeOut)
			if !strings.Contains(text, "staged-sdk") {
				t.Fatalf("unexpected staged import output: %s", text)
			}
			stagedDest := filepath.Clean(filepath.Join(dest, "site-packages"))
			if !strings.Contains(text, stagedDest) {
				t.Fatalf("staged import did not resolve under %s: %s", stagedDest, text)
			}
			if strings.Contains(text, filepath.Join("nib", "sdk", "python")) {
				t.Fatalf("staged import resolved from checkout path: %s", text)
			}
		}
	})

	t.Run("windows", func(t *testing.T) {
		pluginDir := t.TempDir()
		out, err := slice247RunInstaller(t, bin, repoRoot,
			"-host", "-os", "windows", "-arch", "amd64", "-only", "agy",
			"-plugin-dir", pluginDir, "-cache-dir", t.TempDir(), "-nib-sdk-wheel", wheel)
		if err != nil {
			t.Fatalf("installer failed: %v\n%s", err, out)
		}
		dest := filepath.Join(pluginDir, "sofa-harness-agy", "windows_amd64")
		launcher := filepath.Join(dest, "sofa-harness-agy.cmd")
		body, readErr := os.ReadFile(launcher)
		if readErr != nil {
			t.Fatalf("missing windows launcher: %v\n%s", readErr, out)
		}
		text := string(body)
		if !strings.Contains(text, "BUNDLE_DIR") || !strings.Contains(text, "site-packages") {
			t.Fatalf("windows launcher does not use staged site-packages:\n%s", text)
		}
		if _, statErr := os.Stat(filepath.Join(dest, "site-packages", "nib_harness_sdk", "__init__.py")); statErr != nil {
			t.Fatalf("windows staged SDK module missing: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(dest, "wheels", filepath.Base(wheel))); statErr != nil {
			t.Fatalf("windows staged wheel copy missing: %v", statErr)
		}
	})
}

func slice247FilterEnv(environ []string, key string) []string {
	prefix := key + "="
	filtered := make([]string, 0, len(environ))
	for _, entry := range environ {
		if !strings.HasPrefix(entry, prefix) {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func slice247Env(mutate map[string]string, remove ...string) []string {
	env := os.Environ()
	for key := range mutate {
		env = slice247FilterEnv(env, key)
	}
	for _, key := range remove {
		env = slice247FilterEnv(env, key)
	}
	for key, value := range mutate {
		if value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func slice247RunInstallerEnv(t *testing.T, bin, cwd string, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = cwd
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func slice247PathDirWithTools(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		resolved, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("%s not available on PATH", name)
		}
		if symlinkErr := os.Symlink(resolved, filepath.Join(dir, name)); symlinkErr != nil {
			t.Fatalf("symlink %s into restricted PATH: %v", name, symlinkErr)
		}
	}
	return dir
}

func slice247WheelEntry(t *testing.T, wheelPath, entry string) string {
	t.Helper()
	reader, err := zip.OpenReader(wheelPath)
	if err != nil {
		t.Fatalf("open wheel %s: %v", wheelPath, err)
	}
	defer func() { _ = reader.Close() }()
	for _, file := range reader.File {
		if file.Name != entry {
			continue
		}
		handle, openErr := file.Open()
		if openErr != nil {
			t.Fatalf("open wheel entry %s: %v", entry, openErr)
		}
		data, readErr := io.ReadAll(handle)
		_ = handle.Close()
		if readErr != nil {
			t.Fatalf("read wheel entry %s: %v", entry, readErr)
		}
		return string(data)
	}
	t.Fatalf("wheel %s missing entry %s", wheelPath, entry)
	return ""
}

type slice247UVPython struct {
	Version      string `json:"version"`
	VersionParts struct {
		Major int `json:"major"`
		Minor int `json:"minor"`
	} `json:"version_parts"`
	Path string `json:"path"`
}

func slice247InstalledUVPythons(t *testing.T) []slice247UVPython {
	t.Helper()
	out, err := exec.Command("uv", "python", "list", "--only-installed", "--output-format", "json").Output()
	if err != nil {
		t.Skipf("uv python list failed: %v", err)
	}
	var installs []slice247UVPython
	if unmarshalErr := json.Unmarshal(out, &installs); unmarshalErr != nil {
		t.Fatalf("parse uv python list JSON: %v\n%s", unmarshalErr, out)
	}
	return installs
}

func slice247PythonFacts(t *testing.T, python string) (string, string, string) {
	t.Helper()
	script := `import sys, sysconfig; print("%d.%d" % sys.version_info[:2]); print(sysconfig.get_platform().replace("-", "_").replace(".", "_"))`
	out, err := exec.Command(python, "-c", script).CombinedOutput()
	if err != nil {
		t.Fatalf("query python facts for %s: %v\n%s", python, err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		t.Fatalf("unexpected python facts for %s: %q", python, out)
	}
	return lines[0], lines[1], python
}

func TestSlice247WheelCacheManifestInvalidatesOnDeletionAndExcludesStaleBuildOutput(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		if _, pipErr := exec.LookPath("python3"); pipErr != nil {
			t.Skip("neither uv nor python3 available for PEP 517 wheel build")
		}
	}
	bin := slice247BuildInstaller(t, slice247RepoRoot(t))
	repo := slice247MakeOverlayRepo(t)
	cacheA := filepath.Join(t.TempDir(), "cache-a")
	pluginDirA := t.TempDir()
	baseArgs := func(cacheDir, pluginDir string) []string {
		return []string{
			"-host", "-os", "darwin", "-arch", "arm64", "-only", "agy",
			"-plugin-dir", pluginDir, "-cache-dir", cacheDir,
		}
	}

	out1, err := slice247RunInstaller(t, bin, repo, baseArgs(cacheA, pluginDirA)...)
	if err != nil {
		t.Fatalf("first install failed: %v\n%s", err, out1)
	}
	if !strings.Contains(out1, "Built nib-harness-sdk wheel:") {
		t.Fatalf("first run did not build wheel:\n%s", out1)
	}
	wheelsA := slice247FindWheels(t, filepath.Join(cacheA, "nib-harness-sdk"))
	if len(wheelsA) != 1 {
		t.Fatalf("first run cache wheels = %v, want exactly one", wheelsA)
	}
	names1 := slice247WheelNames(t, wheelsA[0])
	if !names1["nib_harness_sdk/__init__.py"] || !names1["nib_harness_sdk/stale_probe.py"] {
		t.Fatalf("first wheel missing expected sources: %v", names1)
	}
	if names1["nib_harness_sdk/ghost.py"] {
		t.Fatalf("first wheel included stale build/lib output: %v", names1)
	}

	sdkDir := filepath.Join(repo, "nib", "sdk", "python")
	ghost := filepath.Join(sdkDir, "build", "lib", "nib_harness_sdk", "ghost.py")
	later := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(ghost, later, later); err != nil {
		t.Fatalf("chtimes ignored build output: %v", err)
	}
	out2, err := slice247RunInstaller(t, bin, repo, baseArgs(cacheA, pluginDirA)...)
	if err != nil {
		t.Fatalf("cached install failed: %v\n%s", err, out2)
	}
	if !strings.Contains(out2, "Using cached nib-harness-sdk wheel:") {
		t.Fatalf("unchanged rerun did not reuse cache:\n%s", out2)
	}
	if got := slice247FindWheels(t, filepath.Join(cacheA, "nib-harness-sdk")); len(got) != 1 || got[0] != wheelsA[0] {
		t.Fatalf("cached wheel changed: got %v, want [%s]", got, wheelsA[0])
	}

	if err := os.Remove(filepath.Join(sdkDir, "src", "nib_harness_sdk", "stale_probe.py")); err != nil {
		t.Fatalf("remove deleted SDK module: %v", err)
	}
	out3, err := slice247RunInstaller(t, bin, repo, baseArgs(cacheA, pluginDirA)...)
	if err != nil {
		t.Fatalf("install after deletion failed: %v\n%s", err, out3)
	}
	if !strings.Contains(out3, "Built nib-harness-sdk wheel:") {
		t.Fatalf("deletion did not invalidate cache:\n%s", out3)
	}
	wheelsA2 := slice247FindWheels(t, filepath.Join(cacheA, "nib-harness-sdk"))
	if len(wheelsA2) != 2 {
		t.Fatalf("cache after deletion = %v, want independent old %s and new manifest entry", wheelsA2, wheelsA[0])
	}
	var rebuiltWheel string
	for _, wheelPath := range wheelsA2 {
		if wheelPath != wheelsA[0] {
			rebuiltWheel = wheelPath
		}
	}
	if rebuiltWheel == "" {
		t.Fatalf("deletion rebuild did not publish a distinct manifest wheel: %v", wheelsA2)
	}
	if oldNames := slice247WheelNames(t, wheelsA[0]); !oldNames["nib_harness_sdk/stale_probe.py"] {
		t.Fatalf("old manifest cache entry was pruned or mutated: %v", oldNames)
	}
	names3 := slice247WheelNames(t, rebuiltWheel)
	if names3["nib_harness_sdk/stale_probe.py"] || names3["nib_harness_sdk/ghost.py"] {
		t.Fatalf("rebuilt reused-cache wheel retained deleted/stale modules: %v", names3)
	}
	if stagedDeleted := filepath.Join(pluginDirA, "sofa-harness-agy", "darwin_arm64", "site-packages", "nib_harness_sdk", "stale_probe.py"); fileExistsForSlice247(stagedDeleted) {
		t.Fatalf("staged host bundle retained deleted module %s", stagedDeleted)
	}

	freshCache := filepath.Join(t.TempDir(), "cache-b")
	pluginDirB := t.TempDir()
	out4, err := slice247RunInstaller(t, bin, repo, baseArgs(freshCache, pluginDirB)...)
	if err != nil {
		t.Fatalf("fresh-cache install failed: %v\n%s", err, out4)
	}
	if !strings.Contains(out4, "Built nib-harness-sdk wheel:") {
		t.Fatalf("fresh cache did not build:\n%s", out4)
	}
	wheelsB := slice247FindWheels(t, filepath.Join(freshCache, "nib-harness-sdk"))
	if len(wheelsB) != 1 {
		t.Fatalf("fresh cache wheels = %v, want exactly one", wheelsB)
	}
	names4 := slice247WheelNames(t, wheelsB[0])
	if names4["nib_harness_sdk/stale_probe.py"] || names4["nib_harness_sdk/ghost.py"] {
		t.Fatalf("fresh-cache wheel retained deleted/stale modules: %v", names4)
	}
}

func TestSlice247SkipFlagsRunBundlersWithNoProjectVenvOrVendorPackages(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	bin := slice247BuildInstaller(t, slice247RepoRoot(t))
	repo := t.TempDir()
	slice247WriteFile(t, filepath.Join(repo, "plugins", "sofa-harness-copilot", "scripts", "build-bundle.go"), "package main\n")
	bundlerTemplate := `import pathlib
import sys

bundle = sys.argv[1]
args = sys.argv[2:]
print("BUNDLER_ARGS=" + " ".join(args))
out = None
for index, value in enumerate(args):
    if value == "--out":
        out = args[index + 1]
if not out:
    raise SystemExit("missing --out")
root = pathlib.Path(out) / bundle
root.mkdir(parents=True, exist_ok=True)
entry = root / bundle
entry.write_text("#!/bin/sh\nexit 0\n")
entry.chmod(0o755)
`
	claudeScript := strings.Replace(bundlerTemplate, "bundle = sys.argv[1]\nargs = sys.argv[2:]", `bundle = "sofa-harness-claude"
args = sys.argv[1:]`, 1)
	agyScript := strings.Replace(bundlerTemplate, "bundle = sys.argv[1]\nargs = sys.argv[2:]", `bundle = "sofa-harness-agy"
args = sys.argv[1:]`, 1)
	slice247WriteFile(t, filepath.Join(repo, "plugins", "sofa-harness-claude", "scripts", "build_linux_bundle.py"), claudeScript)
	slice247WriteFile(t, filepath.Join(repo, "plugins", "sofa-harness-claude", "pyproject.toml"), "[project]\nname = \"sofa-harness-claude\"\nversion = \"0.0.0\"\ndependencies = [\"definitely-not-installed-vendor-sdk==999\"]\n")
	slice247WriteFile(t, filepath.Join(repo, "plugins", "sofa-harness-agy", "scripts", "build_linux_bundle.py"), agyScript)
	slice247WriteFile(t, filepath.Join(repo, "plugins", "sofa-harness-agy", "pyproject.toml"), "[project]\nname = \"sofa-harness-agy\"\nversion = \"0.0.0\"\ndependencies = [\"definitely-not-installed-vendor-sdk==999\"]\n")
	wheel := slice247MakeWheel(t, t.TempDir(), "nib_harness_sdk-0.1.0-py3-none-any.whl", map[string]string{
		"nib_harness_sdk/__init__.py": "MARKER = 'skip'\n",
	})
	t.Setenv("UV_OFFLINE", "1")
	pluginDir := t.TempDir()
	out, err := slice247RunInstaller(t, bin, repo,
		"-host", "-only", "agy,claude", "-skip-agy-sdk", "-skip-claude-sdk",
		"-plugin-dir", pluginDir, "-cache-dir", t.TempDir(), "-nib-sdk-wheel", wheel)
	if err != nil {
		t.Fatalf("skip install with no project venv failed: %v\n%s", err, out)
	}
	for _, want := range []string{"BUNDLER_ARGS=", "--skip-sdk", "--nib-sdk-wheel", wheel} {
		if !strings.Contains(out, want) {
			t.Fatalf("bundler invocation output missing %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "BUNDLER_ARGS=") != 2 {
		t.Fatalf("expected both claude and agy bundlers to run:\n%s", out)
	}
	for _, entry := range []string{
		filepath.Join(pluginDir, "sofa-harness-agy", "linux_amd64", "sofa-harness-agy"),
		filepath.Join(pluginDir, "sofa-harness-claude", "linux_amd64", "sofa-harness-claude"),
	} {
		if info, statErr := os.Stat(entry); statErr != nil || info.Mode()&0o111 == 0 {
			t.Fatalf("installed entrypoint %s missing or not executable: %v", entry, statErr)
		}
	}
}

func TestSlice247ConcurrentInstallsShareCacheWithoutPruningActiveBuild(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	bin := slice247BuildInstaller(t, slice247RepoRoot(t))
	repo := slice247MakeOverlayRepo(t)
	cacheDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "build-started")

	startInstall := func(pluginDir string, delay string, withMarker bool) (*exec.Cmd, *bytes.Buffer) {
		cmd := exec.Command(bin, "-host", "-os", "darwin", "-arch", "arm64", "-only", "agy",
			"-plugin-dir", pluginDir, "-cache-dir", cacheDir)
		cmd.Dir = repo
		env := append(slice247FilterEnv(os.Environ(), "SLICE247_BUILD_DELAY"), "SLICE247_BUILD_DELAY="+delay)
		if withMarker {
			env = append(slice247FilterEnv(env, "SLICE247_BUILD_MARKER"), "SLICE247_BUILD_MARKER="+marker)
		} else {
			env = slice247FilterEnv(env, "SLICE247_BUILD_MARKER")
		}
		cmd.Env = env
		buf := &bytes.Buffer{}
		cmd.Stdout = buf
		cmd.Stderr = buf
		if err := cmd.Start(); err != nil {
			t.Fatalf("start installer: %v", err)
		}
		return cmd, buf
	}

	pluginDirA := t.TempDir()
	cmdA, bufA := startInstall(pluginDirA, "1.2", true)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for first worker build to start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	pluginDirB := t.TempDir()
	cmdB, bufB := startInstall(pluginDirB, "0.05", false)

	errA := cmdA.Wait()
	errB := cmdB.Wait()
	outBufA, outBufB := bufA.Bytes(), bufB.Bytes()
	if errA != nil {
		t.Fatalf("first concurrent install failed: %v\n%s", errA, outBufA)
	}
	if errB != nil {
		t.Fatalf("second concurrent install failed: %v\n%s", errB, outBufB)
	}
	for _, pluginDir := range []string{pluginDirA, pluginDirB} {
		staged := filepath.Join(pluginDir, "sofa-harness-agy", "darwin_arm64", "site-packages", "nib_harness_sdk", "__init__.py")
		content, readErr := os.ReadFile(staged)
		if readErr != nil {
			t.Fatalf("concurrent install missing staged SDK %s: %v\nA:\n%s\nB:\n%s", staged, readErr, outBufA, outBufB)
		}
		if !strings.Contains(string(content), "first") {
			t.Fatalf("concurrent install staged unexpected SDK %s: %s", staged, content)
		}
	}
	wheelRoot := filepath.Join(cacheDir, "nib-harness-sdk")
	if wheels := slice247FindWheels(t, wheelRoot); len(wheels) != 1 {
		t.Fatalf("shared cache wheels = %v, want exactly one", wheels)
	}
	entries, readErr := os.ReadDir(wheelRoot)
	if readErr != nil {
		t.Fatalf("read cache dir: %v", readErr)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			t.Fatalf("shared cache retained transient entry %q", entry.Name())
		}
	}
}

func slice247PythonPurelib(t *testing.T, python string) string {
	t.Helper()
	cmd := exec.Command(python, "-c", "import sys, sysconfig; print(sysconfig.get_paths()['purelib'])")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("query purelib for %s: %v\n%s", python, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestSlice247AgyNativeHostInstallsSDKDependenciesIntoBundleEnvironment(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	python3, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	bin := slice247BuildInstaller(t, slice247RepoRoot(t))
	repo := slice247MakeOverlayRepo(t)
	agDir := filepath.Join(repo, "plugins", "sofa-harness-agy")
	slice247WriteFile(t, filepath.Join(agDir, "src", "sofa_harness_agy", "__init__.py"), "")
	slice247WriteFile(t, filepath.Join(agDir, "src", "sofa_harness_agy", "__main__.py"), `import nib_harness_sdk
print("PLUGIN_SDK=" + nib_harness_sdk.MARKER)
print("PLUGIN_DEP=" + nib_harness_sdk.DEP_VERSION)
`)
	venvDir := filepath.Join(agDir, ".venv")
	venvCmd := exec.Command("uv", "venv", "--python", python3, venvDir)
	if out, err := venvCmd.CombinedOutput(); err != nil {
		t.Fatalf("create checkout agy venv: %v\n%s", err, out)
	}
	venvPython := filepath.Join(venvDir, "bin", "python3")
	if runtime.GOOS == "windows" {
		venvPython = filepath.Join(venvDir, "Scripts", "python.exe")
	}
	purelib := slice247PythonPurelib(t, venvPython)
	slice247WriteFile(t, filepath.Join(purelib, "slice247dep", "__init__.py"), "VERSION = '1.0'\n")
	slice247WriteFile(t, filepath.Join(purelib, "slice247dep-1.0.dist-info", "METADATA"), "Metadata-Version: 2.1\nName: slice247dep\nVersion: 1.0\n")
	conflictFile := filepath.Join(purelib, "slice247dep", "__init__.py")
	conflictBefore, err := os.ReadFile(conflictFile)
	if err != nil {
		t.Fatalf("read checkout conflict dependency: %v", err)
	}

	wheelhouse := t.TempDir()
	slice247MakeWheel(t, wheelhouse, "slice247dep-2.0-py3-none-any.whl", map[string]string{
		"slice247dep/__init__.py":            "VERSION = '2.0'\n",
		"slice247dep-2.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: slice247dep\nVersion: 2.0\n",
		"slice247dep-2.0.dist-info/WHEEL":    "Wheel-Version: 1.0\nTag: py3-none-any\n",
		"slice247dep-2.0.dist-info/RECORD":   "",
	})
	sdkWheel := slice247MakeWheel(t, t.TempDir(), "nib_harness_sdk-0.1.0-py3-none-any.whl", map[string]string{
		"nib_harness_sdk/__init__.py": `import slice247dep
if slice247dep.VERSION != '2.0':
    raise RuntimeError('conflicting slice247dep ' + slice247dep.VERSION)
MARKER = 'staged-real-deps'
DEP_VERSION = slice247dep.VERSION
`,
		"nib_harness_sdk-0.1.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: nib-harness-sdk\nVersion: 0.1.0\nRequires-Dist: slice247dep>=2.0\n",
		"nib_harness_sdk-0.1.0.dist-info/WHEEL":    "Wheel-Version: 1.0\nTag: py3-none-any\n",
		"nib_harness_sdk-0.1.0.dist-info/RECORD":   "",
	})

	t.Setenv("PIP_FIND_LINKS", wheelhouse)
	t.Setenv("PIP_NO_INDEX", "1")
	t.Setenv("UV_FIND_LINKS", "")
	t.Setenv("UV_NO_INDEX", "")
	t.Setenv("UV_OFFLINE", "")
	t.Setenv("UV_CACHE_DIR", t.TempDir())

	installHost := func(t *testing.T, targetOS, arch string) string {
		t.Helper()
		pluginDir := t.TempDir()
		out, installErr := slice247RunInstaller(t, bin, repo,
			"-host", "-os", targetOS, "-arch", arch, "-only", "agy",
			"-plugin-dir", pluginDir, "-cache-dir", t.TempDir(), "-nib-sdk-wheel", sdkWheel)
		if installErr != nil {
			t.Fatalf("native %s installer failed: %v\n%s", targetOS, installErr, out)
		}
		dest := filepath.Join(pluginDir, "sofa-harness-agy", targetOS+"_"+arch)
		if _, statErr := os.Stat(filepath.Join(dest, "site-packages", "slice247dep", "__init__.py")); statErr != nil {
			t.Fatalf("native %s staged SDK dependency missing: %v\n%s", targetOS, statErr, out)
		}
		return dest
	}

	t.Run("darwin launcher shadows conflicting checkout dependency", func(t *testing.T) {
		dest := installHost(t, "darwin", "arm64")
		launcher := filepath.Join(dest, "sofa-harness-agy")
		cmd := exec.Command(launcher)
		cmd.Dir = t.TempDir()
		cmd.Env = slice247FilterEnv(os.Environ(), "PYTHONPATH")
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("native agy launcher failed: %v\n%s", runErr, out)
		}
		if !strings.Contains(string(out), "PLUGIN_SDK=staged-real-deps") || !strings.Contains(string(out), "PLUGIN_DEP=2.0") {
			t.Fatalf("launcher did not use bundle-local SDK dependencies:\n%s", out)
		}
		after, readErr := os.ReadFile(conflictFile)
		if readErr != nil {
			t.Fatalf("checkout venv conflict dependency was removed: %v", readErr)
		}
		if string(after) != string(conflictBefore) {
			t.Fatalf("checkout venv conflict dependency was modified: got %q want %q", after, conflictBefore)
		}
		if _, statErr := os.Stat(filepath.Join(purelib, "nib_harness_sdk")); statErr == nil {
			t.Fatalf("checkout venv was mutated with staged nib_harness_sdk")
		}
	})

	t.Run("windows stages declared dependencies and launcher path", func(t *testing.T) {
		dest := installHost(t, "windows", "amd64")
		dep, readErr := os.ReadFile(filepath.Join(dest, "site-packages", "slice247dep", "__init__.py"))
		if readErr != nil || !strings.Contains(string(dep), "2.0") {
			t.Fatalf("windows staged dependency mismatch: %v %q", readErr, dep)
		}
		body, readErr := os.ReadFile(filepath.Join(dest, "sofa-harness-agy.cmd"))
		if readErr != nil {
			t.Fatalf("read windows launcher: %v", readErr)
		}
		if !strings.Contains(string(body), "%BUNDLE_DIR%site-packages") {
			t.Fatalf("windows launcher does not prioritize bundle site-packages:\n%s", body)
		}
	})
}

func slice247WriteAgyApp(t *testing.T, repo, pythonPin string) string {
	t.Helper()
	agDir := filepath.Join(repo, "plugins", "sofa-harness-agy")
	slice247WriteFile(t, filepath.Join(agDir, "pyproject.toml"),
		"[project]\nname = \"sofa-harness-agy\"\nversion = \"0.0.0\"\nrequires-python = \">=3.8\"\n")
	if pythonPin != "" {
		slice247WriteFile(t, filepath.Join(agDir, ".python-version"), pythonPin+"\n")
	}
	slice247WriteFile(t, filepath.Join(agDir, "src", "sofa_harness_agy", "__init__.py"), "")
	slice247WriteFile(t, filepath.Join(agDir, "src", "sofa_harness_agy", "__main__.py"), `import sys
import nib_harness_sdk
import slice247dep
print("PLUGIN_SDK=" + nib_harness_sdk.MARKER)
print("PLUGIN_DEP=" + slice247dep.VERSION)
print("PLUGIN_PY=%d.%d" % sys.version_info[:2])
`)
	return agDir
}

func slice247HostAgyArgs(pluginDir, cacheDir, wheel string) []string {
	return []string{
		"-host", "-os", "darwin", "-arch", "arm64", "-only", "agy",
		"-plugin-dir", pluginDir, "-cache-dir", cacheDir, "-nib-sdk-wheel", wheel,
	}
}

func slice247WritePureDepWheel(t *testing.T, wheelhouse string) {
	t.Helper()
	slice247MakeWheel(t, wheelhouse, "slice247dep-2.0-py3-none-any.whl", map[string]string{
		"slice247dep/__init__.py":            "VERSION = '2.0'\n",
		"slice247dep-2.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: slice247dep\nVersion: 2.0\n",
		"slice247dep-2.0.dist-info/WHEEL":    "Wheel-Version: 1.0\nTag: py3-none-any\n",
		"slice247dep-2.0.dist-info/RECORD":   "",
	})
}

func slice247WriteSDKWheelRequiringDep(t *testing.T, dir, marker string) string {
	t.Helper()
	return slice247MakeWheel(t, dir, "nib_harness_sdk-0.1.0-py3-none-any.whl", map[string]string{
		"nib_harness_sdk/__init__.py": `import slice247dep
if slice247dep.VERSION != '2.0':
    raise RuntimeError('unexpected slice247dep ' + slice247dep.VERSION)
MARKER = '` + marker + `'
`,
		"nib_harness_sdk-0.1.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: nib-harness-sdk\nVersion: 0.1.0\nRequires-Dist: slice247dep>=2.0\n",
		"nib_harness_sdk-0.1.0.dist-info/WHEEL":    "Wheel-Version: 1.0\nTag: py3-none-any\n",
		"nib_harness_sdk-0.1.0.dist-info/RECORD":   "",
	})
}

func TestSlice247ConcurrentDistinctManifestsKeepIndependentCacheEntries(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		if _, pipErr := exec.LookPath("python3"); pipErr != nil {
			t.Skip("neither uv nor python3 available for PEP 517 wheel build")
		}
	}
	bin := slice247BuildInstaller(t, slice247RepoRoot(t))
	repoA := slice247MakeOverlayRepo(t)
	repoB := slice247MakeOverlayRepo(t)
	slice247WriteFile(t, filepath.Join(repoA, "nib", "sdk", "python", "src", "nib_harness_sdk", "__init__.py"), "REVISION = 'a'\n")
	slice247WriteFile(t, filepath.Join(repoB, "nib", "sdk", "python", "src", "nib_harness_sdk", "__init__.py"), "REVISION = 'b'\n")
	cacheDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "revision-a-build")

	start := func(repo, pluginDir, delay string, withMarker bool) (*exec.Cmd, *bytes.Buffer) {
		cmd := exec.Command(bin, "-host", "-os", "darwin", "-arch", "arm64", "-only", "agy",
			"-plugin-dir", pluginDir, "-cache-dir", cacheDir)
		cmd.Dir = repo
		env := append(slice247FilterEnv(os.Environ(), "SLICE247_BUILD_DELAY"), "SLICE247_BUILD_DELAY="+delay)
		if withMarker {
			env = append(slice247FilterEnv(env, "SLICE247_BUILD_MARKER"), "SLICE247_BUILD_MARKER="+marker)
		} else {
			env = slice247FilterEnv(env, "SLICE247_BUILD_MARKER")
		}
		cmd.Env = env
		buf := &bytes.Buffer{}
		cmd.Stdout = buf
		cmd.Stderr = buf
		if err := cmd.Start(); err != nil {
			t.Fatalf("start installer: %v", err)
		}
		return cmd, buf
	}

	pluginDirA := t.TempDir()
	cmdA, bufA := start(repoA, pluginDirA, "0.8", true)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, statErr := os.Stat(marker); statErr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for revision A build marker")
		}
		time.Sleep(10 * time.Millisecond)
	}
	pluginDirB := t.TempDir()
	cmdB, bufB := start(repoB, pluginDirB, "0.05", false)
	errA, errB := cmdA.Wait(), cmdB.Wait()
	outA, outB := bufA.Bytes(), bufB.Bytes()
	if errA != nil {
		t.Fatalf("revision A install failed: %v\n%s", errA, outA)
	}
	if errB != nil {
		t.Fatalf("revision B install failed: %v\n%s", errB, outB)
	}
	for _, item := range []struct {
		pluginDir string
		revision  string
	}{
		{pluginDirA, "'a'"},
		{pluginDirB, "'b'"},
	} {
		content, readErr := os.ReadFile(filepath.Join(item.pluginDir, "sofa-harness-agy", "darwin_arm64", "site-packages", "nib_harness_sdk", "__init__.py"))
		if readErr != nil || !strings.Contains(string(content), "REVISION = "+item.revision) {
			t.Fatalf("staged revision %s mismatch: %v %q", item.revision, readErr, content)
		}
	}
	wheels := slice247FindWheels(t, filepath.Join(cacheDir, "nib-harness-sdk"))
	if len(wheels) != 2 {
		t.Fatalf("cache wheels = %v, want two independent manifest entries", wheels)
	}
	for _, want := range []string{"REVISION = 'a'", "REVISION = 'b'"} {
		found := false
		for _, wheel := range wheels {
			if strings.Contains(slice247WheelEntry(t, wheel, "nib_harness_sdk/__init__.py"), want) {
				found = true
			}
		}
		if !found {
			t.Fatalf("cache wheels %v missing revision content %q", wheels, want)
		}
	}
}

func TestSlice247AgyNativeHostUsesProjectInterpreterForStagingAndLaunch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX launcher ABI test")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	pathPython, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	pathVersion, _, _ := slice247PythonFacts(t, pathPython)
	var candidate string
	for _, install := range slice247InstalledUVPythons(t) {
		if install.Path == "" || !fileExistsForSlice247(install.Path) {
			continue
		}
		version := fmt.Sprintf("%d.%d", install.VersionParts.Major, install.VersionParts.Minor)
		if version != pathVersion {
			candidate = install.Path
			break
		}
	}
	if candidate == "" {
		t.Skip("no installed interpreter differs from PATH python3")
	}
	altVersion, platformTag, _ := slice247PythonFacts(t, candidate)
	if altVersion == pathVersion {
		t.Skip("no ABI-distinct interpreter available")
	}
	repo := slice247MakeOverlayRepo(t)
	slice247WriteAgyApp(t, repo, altVersion)
	abi := strings.ReplaceAll(altVersion, ".", "")
	tag := fmt.Sprintf("cp%s-cp%s-%s", abi, abi, platformTag)
	wheelhouse := t.TempDir()
	slice247MakeWheel(t, wheelhouse, "slice247dep-2.0-"+tag+".whl", map[string]string{
		"slice247dep/__init__.py":            "VERSION = '2.0'\n",
		"slice247dep-2.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: slice247dep\nVersion: 2.0\n",
		"slice247dep-2.0.dist-info/WHEEL":    "Wheel-Version: 1.0\nTag: " + tag + "\n",
		"slice247dep-2.0.dist-info/RECORD":   "",
	})
	sdkWheel := slice247WriteSDKWheelRequiringDep(t, t.TempDir(), "project-interpreter")
	bin := slice247BuildInstaller(t, slice247RepoRoot(t))
	installEnv := slice247Env(map[string]string{
		"PIP_FIND_LINKS": wheelhouse,
		"PIP_NO_INDEX":   "1",
		"UV_CACHE_DIR":   t.TempDir(),
	}, "UV_FIND_LINKS", "UV_NO_INDEX", "UV_OFFLINE", "UV_INDEX_URL", "PIP_INDEX_URL", "PIP_EXTRA_INDEX_URL", "UV_EXTRA_INDEX_URL")
	pluginDir := t.TempDir()
	out, installErr := slice247RunInstallerEnv(t, bin, repo, installEnv,
		slice247HostAgyArgs(pluginDir, t.TempDir(), sdkWheel)...)
	if installErr != nil {
		t.Fatalf("installer with uv-pinned %s (PATH %s) failed: %v\n%s", altVersion, pathVersion, installErr, out)
	}
	dest := filepath.Join(pluginDir, "sofa-harness-agy", "darwin_arm64")
	dep, readErr := os.ReadFile(filepath.Join(dest, "site-packages", "slice247dep", "__init__.py"))
	if readErr != nil || !strings.Contains(string(dep), "2.0") {
		t.Fatalf("staged ABI dependency missing: %v %q", readErr, dep)
	}
	launcher := filepath.Join(dest, "sofa-harness-agy")
	cmd := exec.Command(launcher)
	cmd.Dir = t.TempDir()
	cmd.Env = slice247Env(map[string]string{"UV_CACHE_DIR": t.TempDir()},
		"PYTHONPATH", "PIP_FIND_LINKS", "PIP_NO_INDEX", "UV_FIND_LINKS", "UV_INDEX_URL")
	launchOut, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("launcher failed: %v\n%s", runErr, launchOut)
	}
	for _, want := range []string{"PLUGIN_SDK=project-interpreter", "PLUGIN_DEP=2.0", "PLUGIN_PY=" + altVersion} {
		if !strings.Contains(string(launchOut), want) {
			t.Fatalf("launcher output missing %q:\n%s", want, launchOut)
		}
	}
}

func TestSlice247AgyNativeHostUsesUvManagedPythonWithoutPathInterpreter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX restricted PATH test")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	dirOut, err := exec.Command("uv", "python", "dir").Output()
	if err != nil {
		t.Skipf("uv python dir failed: %v", err)
	}
	managedDir := strings.TrimSpace(string(dirOut))
	managed := ""
	for _, install := range slice247InstalledUVPythons(t) {
		if install.Path != "" && fileExistsForSlice247(install.Path) && slice247WithinPath(managedDir, install.Path) {
			managed = install.Path
			break
		}
	}
	if managed == "" {
		t.Skip("no uv-managed Python installed")
	}
	version, _, _ := slice247PythonFacts(t, managed)
	repo := slice247MakeOverlayRepo(t)
	slice247WriteAgyApp(t, repo, version)
	wheelhouse := t.TempDir()
	slice247WritePureDepWheel(t, wheelhouse)
	sdkWheel := slice247WriteSDKWheelRequiringDep(t, t.TempDir(), "uv-managed-python")
	restricted := slice247PathDirWithTools(t, "uv", "dirname", "sh")
	bin := slice247BuildInstaller(t, slice247RepoRoot(t))
	installEnv := slice247Env(map[string]string{
		"PATH":           restricted,
		"PIP_FIND_LINKS": wheelhouse,
		"PIP_NO_INDEX":   "1",
		"UV_CACHE_DIR":   t.TempDir(),
	}, "UV_FIND_LINKS", "UV_NO_INDEX", "UV_OFFLINE", "UV_INDEX_URL", "PIP_INDEX_URL", "PIP_EXTRA_INDEX_URL", "UV_EXTRA_INDEX_URL")
	pluginDir := t.TempDir()
	out, installErr := slice247RunInstallerEnv(t, bin, repo, installEnv,
		slice247HostAgyArgs(pluginDir, t.TempDir(), sdkWheel)...)
	if installErr != nil {
		t.Fatalf("installer with uv-managed Python %s and no PATH interpreter failed: %v\n%s", managed, installErr, out)
	}
	dest := filepath.Join(pluginDir, "sofa-harness-agy", "darwin_arm64")
	launcher := filepath.Join(dest, "sofa-harness-agy")
	cmd := exec.Command(launcher)
	cmd.Dir = t.TempDir()
	cmd.Env = slice247Env(map[string]string{
		"PATH":         restricted,
		"UV_CACHE_DIR": t.TempDir(),
	}, "PYTHONPATH", "PIP_FIND_LINKS", "PIP_NO_INDEX", "UV_FIND_LINKS", "UV_INDEX_URL")
	launchOut, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("launcher with uv-managed Python failed: %v\n%s", runErr, launchOut)
	}
	for _, want := range []string{"PLUGIN_SDK=uv-managed-python", "PLUGIN_DEP=2.0", "PLUGIN_PY=" + version} {
		if !strings.Contains(string(launchOut), want) {
			t.Fatalf("launcher output missing %q:\n%s", want, launchOut)
		}
	}
}

func TestSlice247AgyNativeHostHonorsRelativeOfflineWheelhouse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX relative wheelhouse test")
	}
	repo := slice247MakeOverlayRepo(t)
	slice247WriteAgyApp(t, repo, "")
	wheelhouse := filepath.Join(repo, "wheelhouse")
	slice247WritePureDepWheel(t, wheelhouse)
	sdkWheel := slice247WriteSDKWheelRequiringDep(t, t.TempDir(), "relative-wheelhouse")
	bin := slice247BuildInstaller(t, slice247RepoRoot(t))
	mutate := map[string]string{
		"PIP_FIND_LINKS": "./wheelhouse",
		"PIP_NO_INDEX":   "1",
		"UV_CACHE_DIR":   t.TempDir(),
	}
	removals := []string{
		"UV_FIND_LINKS", "UV_NO_INDEX", "UV_OFFLINE", "UV_INDEX_URL", "PIP_INDEX_URL",
		"PIP_EXTRA_INDEX_URL", "UV_EXTRA_INDEX_URL",
	}
	runCase := func(t *testing.T, env []string, launchEnv []string) {
		t.Helper()
		pluginDir := t.TempDir()
		out, installErr := slice247RunInstallerEnv(t, bin, repo, env,
			slice247HostAgyArgs(pluginDir, t.TempDir(), sdkWheel)...)
		if installErr != nil {
			t.Fatalf("installer failed with relative offline wheelhouse: %v\n%s", installErr, out)
		}
		dest := filepath.Join(pluginDir, "sofa-harness-agy", "darwin_arm64")
		dep, readErr := os.ReadFile(filepath.Join(dest, "site-packages", "slice247dep", "__init__.py"))
		if readErr != nil || !strings.Contains(string(dep), "2.0") {
			t.Fatalf("relative wheelhouse dependency missing: %v %q", readErr, dep)
		}
		cmd := exec.Command(filepath.Join(dest, "sofa-harness-agy"))
		cmd.Dir = t.TempDir()
		cmd.Env = launchEnv
		launchOut, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("launcher failed: %v\n%s", runErr, launchOut)
		}
		if !strings.Contains(string(launchOut), "PLUGIN_SDK=relative-wheelhouse") || !strings.Contains(string(launchOut), "PLUGIN_DEP=2.0") {
			t.Fatalf("launcher did not import relative-wheelhouse SDK:\n%s", launchOut)
		}
	}
	t.Run("uv", func(t *testing.T) {
		if _, err := exec.LookPath("uv"); err != nil {
			t.Skip("uv not available")
		}
		env := slice247Env(mutate, removals...)
		launchEnv := slice247Env(map[string]string{"UV_CACHE_DIR": t.TempDir()},
			"PYTHONPATH", "PIP_FIND_LINKS", "PIP_NO_INDEX")
		runCase(t, env, launchEnv)
	})
	t.Run("pip fallback", func(t *testing.T) {
		if err := os.RemoveAll(filepath.Join(repo, "plugins", "sofa-harness-agy", ".venv")); err != nil {
			t.Fatalf("remove uv-created checkout venv: %v", err)
		}
		restricted := slice247PathDirWithTools(t, "python3", "dirname", "sh")
		caseMutate := map[string]string{
			"PATH":           restricted,
			"PIP_FIND_LINKS": "./wheelhouse",
			"PIP_NO_INDEX":   "1",
		}
		env := slice247Env(caseMutate, removals...)
		launchEnv := slice247Env(map[string]string{"PATH": restricted},
			"PYTHONPATH", "PIP_FIND_LINKS", "PIP_NO_INDEX")
		runCase(t, env, launchEnv)
	})
}

func TestSlice247AgyNativeHostInstallErrorsRedactIndexCredentials(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX restricted PATH credential test")
	}
	repo := slice247MakeOverlayRepo(t)
	slice247WriteAgyApp(t, repo, "")
	sdkWheel := slice247MakeWheel(t, t.TempDir(), "nib_harness_sdk-0.1.0-py3-none-any.whl", map[string]string{
		"nib_harness_sdk/__init__.py":              "MARKER = 'unused'\n",
		"nib_harness_sdk-0.1.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: nib-harness-sdk\nVersion: 0.1.0\nRequires-Dist: slice247unavailablepkg>=9.9.9\n",
		"nib_harness_sdk-0.1.0.dist-info/WHEEL":    "Wheel-Version: 1.0\nTag: py3-none-any\n",
		"nib_harness_sdk-0.1.0.dist-info/RECORD":   "",
	})
	bin := slice247BuildInstaller(t, slice247RepoRoot(t))
	const secret = "slice247secrettoken"
	removals := []string{
		"PIP_FIND_LINKS", "PIP_NO_INDEX", "PIP_INDEX_URL", "PIP_EXTRA_INDEX_URL",
		"UV_FIND_LINKS", "UV_NO_INDEX", "UV_INDEX_URL", "UV_EXTRA_INDEX_URL", "UV_OFFLINE",
	}
	checkFailure := func(t *testing.T, env []string) {
		t.Helper()
		out, installErr := slice247RunInstallerEnv(t, bin, repo, env,
			slice247HostAgyArgs(t.TempDir(), t.TempDir(), sdkWheel)...)
		if installErr == nil {
			t.Fatalf("expected dependency installation failure, got success:\n%s", out)
		}
		if strings.Contains(out, secret) || strings.Contains(installErr.Error(), secret) {
			t.Fatalf("installer leaked private index credentials:\nerr=%v\nout=%s", installErr, out)
		}
		if !strings.Contains(out, "slice247unavailablepkg") && !strings.Contains(installErr.Error(), "slice247unavailablepkg") {
			t.Fatalf("expected real resolution failure for slice247unavailablepkg:\nerr=%v\nout=%s", installErr, out)
		}
	}
	fastEnv := func(extra map[string]string) map[string]string {
		env := map[string]string{
			"UV_CACHE_DIR":                  t.TempDir(),
			"UV_HTTP_RETRIES":               "0",
			"UV_HTTP_TIMEOUT":               "1",
			"PIP_RETRIES":                   "0",
			"PIP_TIMEOUT":                   "1",
			"PIP_DISABLE_PIP_VERSION_CHECK": "1",
		}
		for key, value := range extra {
			env[key] = value
		}
		return env
	}
	t.Run("pip index url with uv and pip", func(t *testing.T) {
		if _, err := exec.LookPath("uv"); err != nil {
			t.Skip("uv not available")
		}
		env := slice247Env(fastEnv(map[string]string{
			"PIP_INDEX_URL": "https://ciuser:" + secret + "@127.0.0.1:1/simple",
		}), removals...)
		checkFailure(t, env)
	})
	t.Run("uv index url with uv and pip", func(t *testing.T) {
		if _, err := exec.LookPath("uv"); err != nil {
			t.Skip("uv not available")
		}
		env := slice247Env(fastEnv(map[string]string{
			"UV_INDEX_URL": "https://ciuser:" + secret + "@127.0.0.1:1/simple",
		}), removals...)
		checkFailure(t, env)
	})
	t.Run("pip fallback only", func(t *testing.T) {
		restricted := slice247PathDirWithTools(t, "python3", "dirname", "sh")
		env := slice247Env(fastEnv(map[string]string{
			"PATH":          restricted,
			"PIP_INDEX_URL": "https://ciuser:" + secret + "@127.0.0.1:1/simple",
		}), removals...)
		checkFailure(t, env)
	})
}

func slice247WithinPath(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func fileExistsForSlice247(filePath string) bool {
	_, err := os.Stat(filePath)
	return err == nil
}
