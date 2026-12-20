// Package plugininstall holds the pure, unit-testable decisions behind
// scripts/install-local-plugins.go: which plugins to build, what arguments the
// plugin bundlers receive, and where a staged bundle is published. Keeping this
// logic importable lets `go test ./...` cover it offline, while the
// ignore-tagged installer command only performs the heavy builds.
package plugininstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Names lists the four installable external harness plugins.
var Names = []string{"copilot", "agy", "codex", "claude"}

// NamesFlag collects a repeatable, comma-separated -only selection.
type NamesFlag []string

func (f *NamesFlag) String() string { return strings.Join(*f, ",") }

func (f *NamesFlag) Set(value string) error {
	for _, part := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(strings.ToLower(part)); trimmed != "" {
			*f = append(*f, trimmed)
		}
	}
	return nil
}

// ResolveSelection validates -only values and returns the plugin set to install.
// An empty request selects every plugin.
func ResolveSelection(requested []string) (map[string]bool, error) {
	selected := make(map[string]bool, len(Names))
	if len(requested) == 0 {
		for _, name := range Names {
			selected[name] = true
		}
		return selected, nil
	}
	for _, name := range requested {
		if !isKnown(name) {
			return nil, fmt.Errorf("unsupported -only %q: expected copilot, agy, codex or claude", name)
		}
		selected[name] = true
	}
	return selected, nil
}

func isKnown(name string) bool {
	for _, candidate := range Names {
		if name == candidate {
			return true
		}
	}
	return false
}

// StageDir is the published location of a plugin bundle for one platform.
func StageDir(pluginBase, targetOS, arch string) string {
	return filepath.Join(pluginBase, targetOS+"_"+arch)
}

// CodexEntryName is the codex harness entrypoint file name for targetOS.
func CodexEntryName(targetOS string) string {
	if targetOS == "windows" {
		return "sofa-harness-codex.exe"
	}
	return "sofa-harness-codex"
}

// ClaudeEntryName is the claude harness entrypoint file name for targetOS.
func ClaudeEntryName(targetOS string) string {
	if targetOS == "windows" {
		return "sofa-harness-claude.cmd"
	}
	return "sofa-harness-claude"
}

// CodexBundleArgs builds the scripts/build-bundle.go argument list for codex.
func CodexBundleArgs(stageParent, targetOS, arch, codexBin, codexSrc string) []string {
	args := []string{
		"run", "-mod=readonly", "./scripts/build-bundle.go",
		"-out", stageParent,
		"-os", targetOS,
		"-arch", arch,
	}
	switch {
	case codexSrc != "":
		args = append(args, "-codexsrc", codexSrc)
	case codexBin != "":
		args = append(args, "-codexbin", codexBin)
	}
	return args
}

// ClaudeBundleArgs builds the build_linux_bundle.py argument list for claude.
func ClaudeBundleArgs(stageParent, targetOS, arch string, skipSDK bool) []string {
	args := []string{
		"scripts/build_linux_bundle.py",
		"--os", targetOS,
		"--arch", arch,
		"--out", stageParent,
	}
	if skipSDK {
		args = append(args, "--skip-sdk")
	}
	return args
}

// ResolveCodexSrc accepts either an existing directory or a Go package pattern
// (resolved with `go list -f {{.Dir}}`) and returns an absolute directory.
func ResolveCodexSrc(moduleDir, src string, lookPath func(string) (string, error)) (string, error) {
	trimmed := strings.TrimSpace(src)
	if trimmed == "" {
		return "", errors.New("empty -codex-src")
	}
	if info, err := os.Stat(trimmed); err == nil && info.IsDir() {
		return filepath.Abs(trimmed)
	}
	if _, err := lookPath("go"); err != nil {
		return "", fmt.Errorf("-codex-src %q is not a directory and go is unavailable to resolve it: %w", src, err)
	}
	//nolint:gosec // G204: invokes the vetted go toolchain to resolve an operator-supplied package pattern
	cmd := exec.CommandContext(context.Background(), "go", "list", "-f", "{{.Dir}}", trimmed)
	cmd.Dir = moduleDir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go list -f {{.Dir}} %q: %w", trimmed, err)
	}
	resolved := strings.TrimSpace(string(out))
	if resolved == "" {
		return "", fmt.Errorf("go list -f {{.Dir}} %q returned no directory", trimmed)
	}
	return resolved, nil
}

// VerifyRegularEntrypoint asserts dir/name is a regular, non-symlink executable.
func VerifyRegularEntrypoint(dir, name string) error {
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("missing entrypoint %q: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("entrypoint %q must not be a symlink", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("entrypoint %q must be a regular file", path)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("entrypoint %q is not executable", path)
	}
	return nil
}

// VerifyTreeHasNoSymlinks asserts a staged bundle contains no symlinks, which
// container mounts must never expose.
func VerifyTreeHasNoSymlinks(root string) error {
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("staged bundle contains a symlink: %q", path)
		}
		return nil
	})
}
