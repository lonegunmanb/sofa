package installer

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func pluginDirAncestors(dir string) []string {
	clean := filepath.Clean(dir)
	var ancestors []string
	for {
		parent := filepath.Dir(clean)
		if parent == clean {
			return append(ancestors, parent)
		}
		ancestors = append(ancestors, parent)
		clean = parent
	}
}

func validateTrustedPluginAncestors(dir, label string) error {
	chain := append(pluginDirAncestors(dir), dir)
	seen := make(map[string]struct{}, len(chain))
	for _, ancestor := range chain {
		if _, ok := seen[ancestor]; ok {
			continue
		}
		seen[ancestor] = struct{}{}
		info, err := os.Lstat(ancestor)
		if err != nil {
			return fmt.Errorf("inspect %s parent directory %q: %w", label, ancestor, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s parent directory %q must not be a symlink", label, ancestor)
		}
		if !pluginPathTrustedAncestor(ancestor, info) {
			return fmt.Errorf("%s parent directory %q is not trusted", label, ancestor)
		}
	}
	return nil
}

func resolveTrustedPluginPath(abs, leafLabel, parentLabel string) (string, os.FileInfo, error) {
	info, err := os.Lstat(abs)
	if err != nil {
		return "", nil, fmt.Errorf("inspect %s %q: %w", leafLabel, abs, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", nil, fmt.Errorf("%s %q must not be a symlink", leafLabel, abs)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", nil, fmt.Errorf("resolve %s %q: %w", leafLabel, abs, err)
	}
	resolvedInfo, err := os.Lstat(resolved)
	if err != nil {
		return "", nil, fmt.Errorf("inspect resolved %s %q: %w", leafLabel, resolved, err)
	}
	if resolvedInfo.Mode()&os.ModeSymlink != 0 {
		return "", nil, fmt.Errorf("%s %q must not be a symlink", leafLabel, abs)
	}
	if !os.SameFile(info, resolvedInfo) {
		return "", nil, fmt.Errorf("%s %q changed while validating", leafLabel, abs)
	}
	if err := validateTrustedPluginAncestors(filepath.Dir(resolved), parentLabel); err != nil {
		return "", nil, err
	}
	return resolved, resolvedInfo, nil
}

func verifyTrustedPluginRoot(root *os.Root, resolved string, expected os.FileInfo, leafLabel string) error {
	handle, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("open %s handle %q: %w", leafLabel, resolved, err)
	}
	defer func() { _ = handle.Close() }()
	info, err := handle.Stat()
	if err != nil {
		return fmt.Errorf("inspect %s handle %q: %w", leafLabel, resolved, err)
	}
	if !os.SameFile(expected, info) {
		return fmt.Errorf("%s %q changed while opening", leafLabel, resolved)
	}
	if !info.IsDir() || !pluginPathOwnedAndControlledHandle(handle, info) {
		return fmt.Errorf("%s %q is not owned and exclusively writable by the current account", leafLabel, resolved)
	}
	return nil
}

func openTrustedPluginDir(abs, leafLabel, parentLabel string) (*os.Root, string, error) {
	resolved, info, err := resolveTrustedPluginPath(abs, leafLabel, parentLabel)
	if err != nil {
		return nil, "", err
	}
	if !info.IsDir() {
		return nil, "", fmt.Errorf("%s %q is not a directory", leafLabel, abs)
	}
	if !pluginPathOwnedAndControlled(resolved, info) {
		return nil, "", fmt.Errorf("%s %q is not owned and exclusively writable by the current account", leafLabel, abs)
	}
	root, err := os.OpenRoot(resolved)
	if err != nil {
		return nil, "", fmt.Errorf("open %s %q: %w", leafLabel, abs, err)
	}
	if err := verifyTrustedPluginRoot(root, resolved, info, leafLabel); err != nil {
		_ = root.Close()
		return nil, "", err
	}
	return root, resolved, nil
}

func createTrustedPluginDirIfMissing(abs string, mode os.FileMode) error {
	info, err := os.Lstat(abs)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("harness cache path %q must not be a symlink", abs)
		}
		if !info.IsDir() {
			return fmt.Errorf("harness cache path %q is not a directory", abs)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect harness cache directory %q: %w", abs, err)
	}
	anchor := filepath.Dir(abs)
	for {
		parentInfo, parentErr := os.Stat(anchor)
		if parentErr == nil {
			if !parentInfo.IsDir() {
				return fmt.Errorf("harness cache parent %q is not a directory", anchor)
			}
			resolvedAnchor, resolveErr := filepath.EvalSymlinks(anchor)
			if resolveErr != nil {
				return fmt.Errorf("resolve harness cache parent directory %q: %w", anchor, resolveErr)
			}
			if err := validateTrustedPluginAncestors(resolvedAnchor, "harness cache"); err != nil {
				return err
			}
			break
		}
		if !errors.Is(parentErr, os.ErrNotExist) {
			return fmt.Errorf("inspect harness cache parent directory %q: %w", anchor, parentErr)
		}
		next := filepath.Dir(anchor)
		if next == anchor {
			return fmt.Errorf("no existing ancestor for harness cache directory %q", abs)
		}
		anchor = next
	}
	if err := os.MkdirAll(abs, mode); err != nil {
		return fmt.Errorf("create harness cache parent %q: %w", abs, err)
	}
	resolved, leafInfo, err := resolveTrustedPluginPath(abs, "harness cache directory", "harness cache")
	if err != nil {
		return err
	}
	if !leafInfo.IsDir() {
		return fmt.Errorf("harness cache path %q is not a directory", abs)
	}
	if !pluginPathOwnedAndControlled(resolved, leafInfo) {
		return fmt.Errorf("harness cache directory %q is not owned and exclusively writable by the current account", abs)
	}
	if err := securePluginCachePath(resolved, mode, true); err != nil {
		return fmt.Errorf("secure harness cache directory %q: %w", resolved, err)
	}
	return nil
}

func ensureTrustedPluginCacheParent(parent string) (*os.Root, string, error) {
	if strings.TrimSpace(parent) == "" {
		return nil, "", errors.New("harness cache parent is empty")
	}
	abs, err := filepath.Abs(parent)
	if err != nil {
		return nil, "", fmt.Errorf("resolve harness cache parent %q: %w", parent, err)
	}
	clean := filepath.Clean(abs)
	if err := createTrustedPluginDirIfMissing(clean, 0o750); err != nil {
		return nil, "", err
	}
	return openTrustedPluginDir(clean, "harness cache directory", "harness cache")
}

func openTrustedPluginCacheDir(cacheDir string) (*os.Root, string, error) {
	if strings.TrimSpace(cacheDir) == "" {
		return nil, "", errors.New("harness cache directory is empty")
	}
	abs, err := filepath.Abs(cacheDir)
	if err != nil {
		return nil, "", fmt.Errorf("resolve harness cache directory %q: %w", cacheDir, err)
	}
	return openTrustedPluginDir(filepath.Clean(abs), "harness cache directory", "harness cache")
}

func openTrustedPluginFileInDir(root *os.Root, dirResolved, name, label string) (*os.File, error) {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return nil, fmt.Errorf("invalid %s name %q", label, name)
	}
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, fmt.Errorf("inspect %s %q: %w", label, name, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s %q must not be a symlink", label, name)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s %q is not a regular file", label, name)
	}
	path := filepath.Join(dirResolved, name)
	if !pluginPathOwnedAndControlled(path, info) {
		return nil, fmt.Errorf("%s %q is not owned and exclusively writable by the current account", label, path)
	}
	file, err := openPluginRegularNoFollow(root, name)
	if err != nil {
		return nil, err
	}
	handleInfo, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("inspect %s handle %q: %w", label, path, err)
	}
	if !os.SameFile(info, handleInfo) {
		_ = file.Close()
		return nil, fmt.Errorf("%s %q changed while opening", label, path)
	}
	if !handleInfo.Mode().IsRegular() || !pluginPathOwnedAndControlledHandle(file, handleInfo) {
		_ = file.Close()
		return nil, fmt.Errorf("%s %q is not owned and exclusively writable by the current account", label, path)
	}
	return file, nil
}

func removePluginCacheDir(cacheDir string) error {
	abs, err := filepath.Abs(cacheDir)
	if err != nil {
		return fmt.Errorf("resolve plugin cache %q: %w", cacheDir, err)
	}
	base := filepath.Base(abs)
	if base == "." || base == ".." || strings.ContainsAny(base, `/\`) {
		return fmt.Errorf("invalid plugin cache directory name %q", base)
	}
	if _, err := os.Lstat(abs); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("inspect stale plugin cache %q: %w", abs, err)
	}
	parentRoot, _, err := openTrustedPluginDir(filepath.Dir(abs), "harness cache directory", "harness cache")
	if err != nil {
		return err
	}
	defer func() { _ = parentRoot.Close() }()
	if err := parentRoot.RemoveAll(base); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("purge stale plugin cache %q: %w", abs, err)
	}
	return nil
}

func pluginTempName(prefix string) (string, error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(suffix[:]), nil
}

func addTempPluginDir(root *os.Root, prefix string, mode os.FileMode) (string, error) {
	for range 16 {
		name, err := pluginTempName(prefix)
		if err != nil {
			return "", err
		}
		if err := root.Mkdir(name, mode); err == nil {
			return name, nil
		} else if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", errors.New("could not allocate unique plugin staging directory")
}

func readTrustedPluginMarker(root *os.Root, dirResolved, name string) (string, error) {
	file, err := openTrustedPluginFileInDir(root, dirResolved, name, "plugin cache marker")
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, 1024))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}
