package worker

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

// AllocateScratchDir allocates a private directory for one task attempt.
func AllocateScratchDir(scratchRoot, namespace, taskID string, generation, attempt uint64) (string, error) {
	if namespace == "" || strings.TrimSpace(namespace) != namespace {
		return "", fmt.Errorf("%w: invalid namespace", executor.ErrSandboxInvalidArgument)
	}
	if taskID == "" || strings.TrimSpace(taskID) != taskID {
		return "", fmt.Errorf("%w: invalid task id", executor.ErrSandboxInvalidArgument)
	}
	if err := validateHostPath(scratchRoot); err != nil {
		return "", err
	}
	absRoot, err := filepath.Abs(scratchRoot)
	if err != nil {
		return "", fmt.Errorf("%w: resolve scratch root: %w", executor.ErrSandboxInvalidArgument, err)
	}
	absRoot = filepath.Clean(absRoot)
	if err := verifyScratchRoot(absRoot); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(absRoot)
	if err != nil {
		return "", fmt.Errorf("%w: open scratch root: %w", executor.ErrSandboxInvalidArgument, err)
	}
	defer func() { _ = root.Close() }()
	nsSlug := scratchSlug(namespace)
	taskSlug := scratchSlug(taskID)
	attemptName := fmt.Sprintf("g%d-a%d", generation, attempt)
	prefix := ""
	for _, component := range []string{nsSlug, taskSlug, attemptName} {
		prefix = path.Join(prefix, component)
		if err := ensureScratchComponent(root, prefix); err != nil {
			return "", err
		}
	}
	target := filepath.Join(absRoot, nsSlug, taskSlug, attemptName)
	if err := os.Chmod(target, 0o700); err != nil { //nolint:gosec // G302: scratch directories require owner-only rwx permissions
		return "", fmt.Errorf("%w: set scratch permissions: %w", executor.ErrSandboxPermissionDenied, err)
	}
	return target, nil
}

func verifyScratchRoot(absRoot string) error {
	info, err := os.Lstat(absRoot)
	if err != nil {
		return mapScratchRootError("inspect scratch root", err)
	}
	if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return fmt.Errorf("%w: scratch root must not be a symlink", executor.ErrSandboxPermissionDenied)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: scratch root must be a directory", executor.ErrSandboxInvalidArgument)
	}
	return nil
}

func ensureScratchComponent(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if err == nil {
		return validateScratchComponent(name, info)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return mapScratchRootError("inspect scratch component", err)
	}
	if mkErr := root.Mkdir(name, 0o700); mkErr != nil {
		if errors.Is(mkErr, os.ErrExist) {
			info, statErr := root.Lstat(name)
			if statErr != nil {
				return mapScratchRootError("inspect scratch component", statErr)
			}
			return validateScratchComponent(name, info)
		}
		return mapScratchRootError("create scratch component", mkErr)
	}
	return nil
}

func validateScratchComponent(name string, info fs.FileInfo) error {
	if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return fmt.Errorf("%w: scratch component %q must not be a symlink", executor.ErrSandboxPermissionDenied, name)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: scratch component %q must be a directory", executor.ErrSandboxPermissionDenied, name)
	}
	return nil
}

func mapScratchRootError(action string, err error) error {
	if errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("%w: %s: %w", executor.ErrSandboxPermissionDenied, action, err)
	}
	return fmt.Errorf("%w: %s: %w", executor.ErrSandboxInvalidArgument, action, err)
}

func scratchSlug(raw string) string {
	var builder strings.Builder
	builder.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if isScratchSlugByte(raw[i]) {
			builder.WriteByte(raw[i])
		} else {
			builder.WriteByte('_')
		}
	}
	body := strings.TrimLeft(builder.String(), "-")
	if len(body) > 32 {
		body = body[:32]
	}
	if body == "" {
		body = "id"
	}
	sum := sha256.Sum256([]byte(raw))
	return body + "-" + fmt.Sprintf("%x", sum[:4])
}

func isScratchSlugByte(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

// ResolveScratchSubpath resolves a path inside a task's scratch directory.
func ResolveScratchSubpath(scratchDir, rel string, createMissingDir bool) (string, error) {
	absScratchDir, err := verifyScratchDir(scratchDir)
	if err != nil {
		return "", err
	}
	cleaned, err := cleanScratchRelPath(rel)
	if err != nil {
		return "", err
	}
	if cleaned == "." {
		return absScratchDir, nil
	}
	root, err := os.OpenRoot(absScratchDir)
	if err != nil {
		return "", fmt.Errorf("%w: open scratch dir: %w", executor.ErrSandboxInvalidArgument, err)
	}
	defer func() { _ = root.Close() }()
	if err := walkScratchSubpath(root, cleaned, createMissingDir); err != nil {
		return "", err
	}
	return filepath.Join(absScratchDir, filepath.FromSlash(cleaned)), nil
}

func verifyScratchDir(scratchDir string) (string, error) {
	if scratchDir == "" || strings.TrimSpace(scratchDir) == "" {
		return "", fmt.Errorf("%w: empty scratch dir", executor.ErrSandboxInvalidArgument)
	}
	if strings.ContainsAny(scratchDir, "\x00\r\n") {
		return "", fmt.Errorf("%w: scratch dir contains a control character", executor.ErrSandboxInvalidArgument)
	}
	if !filepath.IsAbs(scratchDir) {
		return "", fmt.Errorf("%w: scratch dir must be absolute", executor.ErrSandboxInvalidArgument)
	}
	absDir, err := filepath.Abs(scratchDir)
	if err != nil {
		return "", fmt.Errorf("%w: resolve scratch dir: %w", executor.ErrSandboxInvalidArgument, err)
	}
	absDir = filepath.Clean(absDir)
	info, err := os.Lstat(absDir)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return "", fmt.Errorf("%w: inspect scratch dir: %w", executor.ErrSandboxPermissionDenied, err)
		}
		return "", fmt.Errorf("%w: inspect scratch dir: %w", executor.ErrSandboxInvalidArgument, err)
	}
	if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return "", fmt.Errorf("%w: scratch dir must not be a symlink", executor.ErrSandboxPermissionDenied)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: scratch dir must be a directory", executor.ErrSandboxInvalidArgument)
	}
	return absDir, nil
}

func cleanScratchRelPath(rel string) (string, error) {
	if rel == "" || strings.TrimSpace(rel) == "" {
		return "", fmt.Errorf("%w: empty scratch subpath", executor.ErrSandboxInvalidArgument)
	}
	if strings.ContainsAny(rel, "\x00\r\n\\:") {
		return "", fmt.Errorf("%w: scratch subpath contains a forbidden character", executor.ErrSandboxInvalidArgument)
	}
	if strings.HasPrefix(rel, "/") {
		return "", fmt.Errorf("%w: scratch subpath must be relative", executor.ErrSandboxInvalidArgument)
	}
	for _, segment := range strings.Split(rel, "/") {
		if segment == ".." {
			return "", fmt.Errorf("%w: scratch subpath must not contain parent segments", executor.ErrSandboxInvalidArgument)
		}
	}
	cleaned := path.Clean(rel)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: scratch subpath escapes scratch dir", executor.ErrSandboxInvalidArgument)
	}
	return cleaned, nil
}

func walkScratchSubpath(root *os.Root, cleaned string, createMissingDir bool) error {
	parts := strings.Split(cleaned, "/")
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		isLast := i == len(parts)-1
		info, err := root.Lstat(prefix)
		if errors.Is(err, os.ErrNotExist) {
			if !createMissingDir {
				return nil
			}
			if mkErr := root.Mkdir(prefix, 0o700); mkErr != nil {
				if !errors.Is(mkErr, os.ErrExist) {
					return mapScratchSubpathError(mkErr)
				}
				info, err = root.Lstat(prefix)
				if err != nil {
					return mapScratchSubpathError(err)
				}
				if err := validateScratchSubpathEntry(info, isLast); err != nil {
					return err
				}
			}
			continue
		}
		if err != nil {
			return mapScratchSubpathError(err)
		}
		if err := validateScratchSubpathEntry(info, isLast); err != nil {
			return err
		}
	}
	return nil
}

func validateScratchSubpathEntry(info fs.FileInfo, isLast bool) error {
	if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return fmt.Errorf("%w: scratch path contains a symlink", executor.ErrSandboxPermissionDenied)
	}
	if !isLast {
		if !info.IsDir() {
			return fmt.Errorf("%w: scratch path component is not a directory", executor.ErrSandboxInvalidArgument)
		}
		return nil
	}
	if info.IsDir() || info.Mode().IsRegular() || info.Mode()&os.ModeSocket != 0 {
		return nil
	}
	return fmt.Errorf("%w: unsupported scratch entry type", executor.ErrSandboxInvalidArgument)
}

func mapScratchSubpathError(err error) error {
	if errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("%w: %w", executor.ErrSandboxPermissionDenied, err)
	}
	return fmt.Errorf("%w: %w", executor.ErrSandboxInvalidArgument, err)
}

// ValidateContainerMounts checks and resolves the requested container mounts.
func ValidateContainerMounts(mounts []executor.ContainerMount, scratchDir string, nsPolicy ResolvedNamespacePolicy, namedMounts map[string]NamedHostMountSpec, nestingActive bool) ([]sandboxruntime.BindMount, error) {
	if len(mounts) == 0 {
		return nil, nil
	}
	binds := make([]sandboxruntime.BindMount, 0, len(mounts))
	seen := make(map[string]struct{}, len(mounts))
	for _, mount := range mounts {
		bind, err := resolveContainerMount(mount, scratchDir, nsPolicy, namedMounts, nestingActive)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[bind.Target]; dup {
			return nil, fmt.Errorf("%w: duplicate container target %q", executor.ErrSandboxInvalidArgument, bind.Target)
		}
		seen[bind.Target] = struct{}{}
		binds = append(binds, bind)
	}
	return binds, nil
}

func resolveContainerMount(mount executor.ContainerMount, scratchDir string, nsPolicy ResolvedNamespacePolicy, namedMounts map[string]NamedHostMountSpec, nestingActive bool) (sandboxruntime.BindMount, error) {
	hasScratch := mount.HostSubpath != ""
	hasNamed := mount.NamedMount != ""
	if hasScratch == hasNamed {
		return sandboxruntime.BindMount{}, fmt.Errorf("%w: container mount must set exactly one of host_subpath or named_mount", executor.ErrSandboxInvalidArgument)
	}
	target, err := validateContainerTarget(mount.ContainerPath, nestingActive)
	if err != nil {
		return sandboxruntime.BindMount{}, err
	}
	if hasNamed {
		source, err := resolveNamedHostMount(mount, nsPolicy, namedMounts)
		if err != nil {
			return sandboxruntime.BindMount{}, err
		}
		return sandboxruntime.BindMount{Source: source, Target: target, ReadOnly: true}, nil
	}
	source, err := ResolveScratchSubpath(scratchDir, mount.HostSubpath, true)
	if err != nil {
		return sandboxruntime.BindMount{}, err
	}
	return sandboxruntime.BindMount{Source: source, Target: target, ReadOnly: mount.ReadOnly}, nil
}

func resolveNamedHostMount(mount executor.ContainerMount, nsPolicy ResolvedNamespacePolicy, namedMounts map[string]NamedHostMountSpec) (string, error) {
	if !mount.ReadOnly {
		return "", fmt.Errorf("%w: named host mount %q must be read-only", executor.ErrSandboxPermissionDenied, mount.NamedMount)
	}
	if !slices.Contains(nsPolicy.AllowedNamedHostMounts, mount.NamedMount) {
		return "", fmt.Errorf("%w: named host mount %q is not allowed for this namespace", executor.ErrSandboxPermissionDenied, mount.NamedMount)
	}
	spec, ok := namedMounts[mount.NamedMount]
	if !ok || !spec.ReadOnly {
		return "", fmt.Errorf("%w: named host mount %q is not configured as read-only", executor.ErrSandboxPermissionDenied, mount.NamedMount)
	}
	if err := validateHostPath(spec.HostPath); err != nil {
		return "", fmt.Errorf("%w: named host mount %q has invalid host path", executor.ErrSandboxPermissionDenied, mount.NamedMount)
	}
	return spec.HostPath, nil
}

func validateContainerTarget(raw string, nestingActive bool) (string, error) {
	if raw == "" || strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%w: empty container path", executor.ErrSandboxInvalidArgument)
	}
	if strings.ContainsAny(raw, "\x00\r\n\\:") {
		return "", fmt.Errorf("%w: container path contains a forbidden character", executor.ErrSandboxInvalidArgument)
	}
	if !strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("%w: container path must be absolute", executor.ErrSandboxInvalidArgument)
	}
	for _, segment := range strings.Split(raw, "/") {
		if segment == ".." {
			return "", fmt.Errorf("%w: container path must not contain parent segments", executor.ErrSandboxInvalidArgument)
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "/" || !strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: container path %q is not allowed", executor.ErrSandboxInvalidArgument, raw)
	}
	if err := validateReservedContainerTarget(cleaned, nestingActive); err != nil {
		return "", err
	}
	return cleaned, nil
}

func validateReservedContainerTarget(cleaned string, nestingActive bool) error {
	if cleaned == "/.nib" {
		return fmt.Errorf("%w: container path %q is reserved", executor.ErrSandboxInvalidArgument, cleaned)
	}
	reserved := []string{"/.nib/llm-proxy.sock"}
	if nestingActive {
		reserved = append(reserved, "/.nib/engine", "/.nib/engine-tls")
	}
	for _, prefix := range reserved {
		if cleaned == prefix || strings.HasPrefix(cleaned, prefix+"/") {
			return fmt.Errorf("%w: container path %q is reserved", executor.ErrSandboxInvalidArgument, cleaned)
		}
	}
	return nil
}
