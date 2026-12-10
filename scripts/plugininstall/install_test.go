package plugininstall

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNamesFlagSplitsAndTrimsCommaSeparatedValues(t *testing.T) {
	var flag NamesFlag
	for _, raw := range []string{" codex , Claude ", "agy", ""} {
		if err := flag.Set(raw); err != nil {
			t.Fatalf("Set(%q): %v", raw, err)
		}
	}
	got := strings.Join(flag, ",")
	if got != "codex,claude,agy" {
		t.Fatalf("parsed -only = %q, want %q", got, "codex,claude,agy")
	}
	if flag.String() != got {
		t.Fatalf("String() = %q, want %q", flag.String(), got)
	}
}

func TestResolveSelectionDefaultsToAllFourPlugins(t *testing.T) {
	selected, err := ResolveSelection(nil)
	if err != nil {
		t.Fatalf("ResolveSelection(nil): %v", err)
	}
	if len(selected) != 4 {
		t.Fatalf("selected %d plugins, want 4: %v", len(selected), selected)
	}
	for _, name := range Names {
		if !selected[name] {
			t.Fatalf("plugin %q not selected by default", name)
		}
	}
}

func TestResolveSelectionAcceptsEveryKnownPlugin(t *testing.T) {
	for _, name := range Names {
		selected, err := ResolveSelection([]string{name})
		if err != nil {
			t.Fatalf("ResolveSelection(%q): %v", name, err)
		}
		if !selected[name] || len(selected) != 1 {
			t.Fatalf("ResolveSelection(%q) = %v, want only %q", name, selected, name)
		}
	}
}

func TestResolveSelectionRejectsUnknownPlugin(t *testing.T) {
	for _, bad := range []string{"codexx", "gemini", "copilot,agy,codex,claude,nope"} {
		requested, _ := parseForTest(bad)
		if _, err := ResolveSelection(requested); err == nil {
			t.Fatalf("ResolveSelection(%q) accepted an unknown plugin", bad)
		}
	}
}

func parseForTest(raw string) ([]string, error) {
	var flag NamesFlag
	if err := flag.Set(raw); err != nil {
		return nil, err
	}
	return flag, nil
}

func TestCodexBundleArgsForwardSourceAndTai(t *testing.T) {
	args := CodexBundleArgs("/stage", "linux", "arm64", "", "/src/fakecodex")
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"./scripts/build-bundle.go",
		"-out /stage",
		"-os linux",
		"-arch arm64",
		"-codexsrc /src/fakecodex",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("codex args %q missing %q", joined, want)
		}
	}
	if strings.Contains(joined, "-codexbin") {
		t.Fatalf("codex args %q must not carry -codexbin when -codex-src is set", joined)
	}
}

func TestCodexBundleArgsForwardPrebuiltBinaryAndOmitSource(t *testing.T) {
	args := CodexBundleArgs("/stage", "darwin", "amd64", "/opt/codex", "")
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "-codexbin /opt/codex") {
		t.Fatalf("codex args %q missing -codexbin", joined)
	}
	if strings.Contains(joined, "-codexsrc") {
		t.Fatalf("codex args %q must not carry -codexsrc when -codex-linux-bin is set", joined)
	}
}

func TestCodexBundleArgsFallBackToPinnedRelease(t *testing.T) {
	joined := strings.Join(CodexBundleArgs("/stage", "linux", "amd64", "", ""), " ")
	if strings.Contains(joined, "-codexbin") || strings.Contains(joined, "-codexsrc") {
		t.Fatalf("codex args %q must not override the pinned release download", joined)
	}
}

func TestClaudeBundleArgsForwardSkipSDK(t *testing.T) {
	withSkip := strings.Join(ClaudeBundleArgs("/stage", "linux", "amd64", true), " ")
	if !strings.Contains(withSkip, "--skip-sdk") {
		t.Fatalf("claude args %q missing --skip-sdk", withSkip)
	}
	if !strings.Contains(withSkip, "--os linux") || !strings.Contains(withSkip, "--arch amd64") {
		t.Fatalf("claude args %q missing platform flags", withSkip)
	}
	withoutSkip := strings.Join(ClaudeBundleArgs("/stage", "linux", "amd64", false), " ")
	if strings.Contains(withoutSkip, "--skip-sdk") {
		t.Fatalf("claude args %q must not skip the SDK by default", withoutSkip)
	}
}

func TestStageDirUsesOSArchRename(t *testing.T) {
	got := StageDir("/plugins/sofa-harness-claude", "linux", "arm64")
	if want := filepath.Join("/plugins/sofa-harness-claude", "linux_arm64"); got != want {
		t.Fatalf("StageDir = %q, want %q", got, want)
	}
}

func TestEntryNamesMatchPlatformConventions(t *testing.T) {
	if got := CodexEntryName("windows"); got != "sofa-harness-codex.exe" {
		t.Fatalf("CodexEntryName(windows) = %q", got)
	}
	if got := CodexEntryName("linux"); got != "sofa-harness-codex" {
		t.Fatalf("CodexEntryName(linux) = %q", got)
	}
	if got := ClaudeEntryName("windows"); got != "sofa-harness-claude.cmd" {
		t.Fatalf("ClaudeEntryName(windows) = %q", got)
	}
	if got := ClaudeEntryName("linux"); got != "sofa-harness-claude" {
		t.Fatalf("ClaudeEntryName(linux) = %q", got)
	}
}

func TestResolveCodexSrcAcceptsADirectory(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "fakecodex")
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	resolved, err := ResolveCodexSrc(dir, src, func(string) (string, error) {
		t.Fatal("go must not be consulted for an existing directory")
		return "", nil
	})
	if err != nil {
		t.Fatalf("ResolveCodexSrc: %v", err)
	}
	if resolved != src {
		t.Fatalf("ResolveCodexSrc = %q, want %q", resolved, src)
	}
}

func TestResolveCodexSrcResolvesGoPackagePatterns(t *testing.T) {
	moduleDir := t.TempDir()
	resolved, err := ResolveCodexSrc(moduleDir, "scripts/testdata/fakecodex", func(name string) (string, error) {
		if name != "go" {
			t.Fatalf("lookPath(%q), want go", name)
		}
		return "/usr/bin/go", nil
	})
	// The package does not exist in an empty module dir, so go list must fail
	// closed rather than silently returning the pattern.
	if err == nil {
		t.Fatalf("ResolveCodexSrc accepted a non-existent package and returned %q", resolved)
	}
}

func TestResolveCodexSrcRejectsEmpty(t *testing.T) {
	if _, err := ResolveCodexSrc(t.TempDir(), "   ", func(string) (string, error) { return "/usr/bin/go", nil }); err == nil {
		t.Fatal("ResolveCodexSrc accepted an empty -codex-src")
	}
}

func TestVerifyRegularEntrypointAcceptsA0755Launcher(t *testing.T) {
	dir := t.TempDir()
	launcher := filepath.Join(dir, "sofa-harness-claude")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := VerifyRegularEntrypoint(dir, "sofa-harness-claude"); err != nil {
		t.Fatalf("VerifyRegularEntrypoint: %v", err)
	}
}

func TestVerifyRegularEntrypointRejectsSymlinksAndNonExecutables(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "real"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := VerifyRegularEntrypoint(dir, "linked"); err == nil {
		t.Fatal("VerifyRegularEntrypoint accepted a symlink entrypoint")
	}
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(filepath.Join(dir, "plain"), []byte("#!/bin/sh\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := VerifyRegularEntrypoint(dir, "plain"); err == nil {
			t.Fatal("VerifyRegularEntrypoint accepted a non-executable entrypoint")
		}
	}
	if err := VerifyRegularEntrypoint(dir, "missing"); err == nil {
		t.Fatal("VerifyRegularEntrypoint accepted a missing entrypoint")
	}
}

func TestVerifyTreeHasNoSymlinksRejectsLinkButAcceptsIsolatedTree(t *testing.T) {
	clean := t.TempDir()
	if err := os.MkdirAll(filepath.Join(clean, "python", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clean, "python", "bin", "python3"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := VerifyTreeHasNoSymlinks(clean); err != nil {
		t.Fatalf("VerifyTreeHasNoSymlinks(clean): %v", err)
	}
	if err := os.Symlink("python3", filepath.Join(clean, "python", "bin", "python")); err != nil {
		t.Fatal(err)
	}
	if err := VerifyTreeHasNoSymlinks(clean); err == nil {
		t.Fatal("VerifyTreeHasNoSymlinks accepted a symlink")
	}
}

func TestResolveCodexSrcResolvesGoPackagePatternsInARealModule(t *testing.T) {
	moduleDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(moduleDir, "go.mod"), []byte("module example.com/stub\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(moduleDir, "subpkg")
	if err := os.Mkdir(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resolved, err := ResolveCodexSrc(moduleDir, "./subpkg", func(name string) (string, error) {
		return "/usr/bin/" + name, nil
	})
	if err != nil {
		t.Fatalf("ResolveCodexSrc: %v", err)
	}
	realPkg, err := filepath.EvalSymlinks(pkgDir)
	if err != nil {
		t.Fatal(err)
	}
	realResolved, err := filepath.EvalSymlinks(resolved)
	if err != nil {
		t.Fatalf("resolved %q is not a real path: %v", resolved, err)
	}
	if realResolved != realPkg {
		t.Fatalf("ResolveCodexSrc = %q, want %q", realResolved, realPkg)
	}
}
