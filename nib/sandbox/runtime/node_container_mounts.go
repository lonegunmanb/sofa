package runtime

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/lonegunmanb/sofa/nib/brand"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
)

// ManagedContainerMountDescriptors returns the resolved mount descriptors rendered by
// buildRunArgsWithNesting for one managed container, in launcher order. It mirrors the same
// system, proxy, role, nesting-sidecar, and workspace mount branches so the executor can validate
// the exact containerd nerdctl/mounts label before starting the container.
func ManagedContainerMountDescriptors(spec ManagedContainerSpec, tlsTempRoot string) ([]sandboxspec.MountDescriptor, error) {
	layout, err := ManagedContainerLayout(spec)
	if err != nil {
		return nil, err
	}
	descriptors, err := appendSandboxAndSystemMountDescriptors(nil, layout)
	if err != nil {
		return nil, err
	}
	descriptors, err = appendProxyAndRoleMountDescriptors(descriptors, layout)
	if err != nil {
		return nil, err
	}
	volumeCfg := sandboxspec.DefaultNerdctlVolumeStoreConfig()
	if layout.Sandbox.ContainerNesting != nil && sandboxspec.NerdctlMountBudgetAppliesForDriver(layout.Sandbox.Runtime, layout.Sandbox.Driver) {
		resolved, resolveErr := ResolveNerdctlVolumeStoreConfig()
		if resolveErr != nil {
			return nil, resolveErr
		}
		volumeCfg = resolved
	}
	descriptors, err = appendNestingMountDescriptors(descriptors, layout, tlsTempRoot, volumeCfg)
	if err != nil {
		return nil, err
	}
	workspaceMounts, err := nodeContainerWorkspaceMountDescriptorsWithEphemeralForBrand(
		layout.HostWorkspaceDir,
		layout.ReadOnlyWorkspace,
		layout.WritablePaths,
		layout.EphemeralWritablePaths,
		layout.Brand,
	)
	if err != nil {
		return nil, err
	}
	return append(descriptors, workspaceMounts...), nil
}

func appendSandboxAndSystemMountDescriptors(descriptors []sandboxspec.MountDescriptor, layout SessionMountLayout) ([]sandboxspec.MountDescriptor, error) {
	if err := layout.validateDualRootConfig(); err != nil {
		return nil, err
	}
	containerRoot, err := NormalizeContainerRoot(layout.ContainerRoot)
	if err != nil {
		return nil, err
	}
	for _, mount := range layout.Sandbox.Mounts {
		absSource, err := filepath.Abs(mount.Source)
		if err != nil {
			return nil, fmt.Errorf("resolve sandbox mount source %q: %w", mount.Source, err)
		}
		source := filepath.Clean(absSource)
		target := path.Clean(mount.Target)
		if mount.Overlay {
			if err := validateSandboxOverlayMount(layout.Sandbox.Runtime, source, target); err != nil {
				return nil, err
			}
		}
		descriptors = append(descriptors, sandboxspec.MountDescriptor{
			Source:   source,
			Target:   target,
			ReadOnly: mount.ReadOnly,
		})
	}
	var mountErr error
	if layout.isDualRoot() {
		descriptors, mountErr = appendDualRootSystemMountDescriptors(descriptors, layout)
	} else {
		descriptors, mountErr = appendLegacySystemMountDescriptors(descriptors, layout, containerRoot)
	}
	if mountErr != nil {
		return nil, mountErr
	}
	return appendExtraMountDescriptors(descriptors, layout.ExtraMounts)
}

func appendLegacySystemMountDescriptors(descriptors []sandboxspec.MountDescriptor, layout SessionMountLayout, containerRoot string) ([]sandboxspec.MountDescriptor, error) {
	artifactsRO := layout.ReadOnlyWorkspace || layout.ReadOnlyArtifacts
	systemMounts := []struct {
		hostDir  string
		target   string
		readOnly bool
	}{
		{layout.BundleDir, path.Join(containerRoot, "bundle"), true},
		{layout.SkillsDir, path.Join(containerRoot, "skills"), true},
		{layout.ImportsDir, path.Join(containerRoot, "imports"), true},
		{layout.ArtifactsDir, path.Join(containerRoot, "artifacts"), artifactsRO},
		{layout.PreviousEpochDir, path.Join(containerRoot, "prev_epoch"), true},
		{layout.ToolsDir, path.Join(containerRoot, "tools"), true},
		{layout.ToolIPCDir, path.Join(containerRoot, "tool-ipc"), false},
		{layout.HarnessDir, path.Join(containerRoot, "harness"), true},
		{layout.SessionStoreDir, path.Join(containerRoot, "session-store"), false},
		{layout.PluginSocketDir, path.Join(containerRoot, "plugin"), false},
	}
	for _, mount := range systemMounts {
		trimmed := strings.TrimSpace(mount.hostDir)
		if trimmed == "" {
			continue
		}
		absDir, err := filepath.Abs(trimmed)
		if err != nil {
			return nil, fmt.Errorf("resolve mount %q for %s: %w", trimmed, mount.target, err)
		}
		descriptors = append(descriptors, sandboxspec.MountDescriptor{
			Source:   filepath.Clean(absDir),
			Target:   mount.target,
			ReadOnly: mount.readOnly,
		})
	}
	return descriptors, nil
}

func appendExtraMountDescriptors(descriptors []sandboxspec.MountDescriptor, mounts []BindMount) ([]sandboxspec.MountDescriptor, error) {
	for _, mount := range mounts {
		if strings.TrimSpace(mount.Source) == "" {
			return nil, fmt.Errorf("extra mount source for %s is required", mount.Target)
		}
		target, err := normalizeContainerMountTarget(mount.Target)
		if err != nil {
			return nil, fmt.Errorf("extra mount: %w", err)
		}
		absSource, err := filepath.Abs(mount.Source)
		if err != nil {
			return nil, fmt.Errorf("resolve extra mount source %q: %w", mount.Source, err)
		}
		descriptors = append(descriptors, sandboxspec.MountDescriptor{
			Source:   filepath.Clean(absSource),
			Target:   target,
			ReadOnly: mount.ReadOnly,
		})
	}
	return descriptors, nil
}

// appendDualRootSystemMountDescriptors renders only the two dual security-domain root mounts,
// mirroring appendDualRootSystemMountArgs in launcher order.
func appendDualRootSystemMountDescriptors(descriptors []sandboxspec.MountDescriptor, layout SessionMountLayout) ([]sandboxspec.MountDescriptor, error) {
	roTarget, rwTarget := brandedDualRootTargets(layout.ContainerRoot)
	roots := []struct {
		hostDir  string
		target   string
		readOnly bool
	}{
		{layout.nibRORootDir(), roTarget, true},
		{layout.nibRWRootDir(), rwTarget, false},
	}
	for _, root := range roots {
		absDir, err := filepath.Abs(strings.TrimSpace(root.hostDir))
		if err != nil {
			return nil, fmt.Errorf("resolve dual-root mount %q for %s: %w", root.hostDir, root.target, err)
		}
		descriptors = append(descriptors, sandboxspec.MountDescriptor{
			Source:   filepath.Clean(absDir),
			Target:   root.target,
			ReadOnly: root.readOnly,
		})
	}
	return descriptors, nil
}

func appendProxyAndRoleMountDescriptors(descriptors []sandboxspec.MountDescriptor, layout SessionMountLayout) ([]sandboxspec.MountDescriptor, error) {
	if layout.LLMProxySocketPath != "" {
		absSocket, err := filepath.Abs(layout.LLMProxySocketPath)
		if err != nil {
			return nil, fmt.Errorf("resolve llm proxy socket path %q: %w", layout.LLMProxySocketPath, err)
		}
		descriptors = append(descriptors, sandboxspec.MountDescriptor{
			Source:   filepath.Clean(absSocket),
			Target:   ContainerLLMProxySocketPath,
			ReadOnly: true,
		})
	}
	for _, mount := range layout.RoleMounts {
		if strings.TrimSpace(mount.Source) == "" {
			return nil, fmt.Errorf("role mount source for %s is required", mount.Target)
		}
		target, err := normalizeContainerMountTarget(mount.Target)
		if err != nil {
			return nil, fmt.Errorf("role mount: %w", err)
		}
		absSource, err := filepath.Abs(mount.Source)
		if err != nil {
			return nil, fmt.Errorf("resolve role mount source %q: %w", mount.Source, err)
		}
		descriptors = append(descriptors, sandboxspec.MountDescriptor{
			Source:   filepath.Clean(absSource),
			Target:   target,
			ReadOnly: mount.ReadOnly,
		})
	}
	return descriptors, nil
}

func appendNestingMountDescriptors(descriptors []sandboxspec.MountDescriptor, layout SessionMountLayout, tlsTempRoot string, volumeCfg sandboxspec.NerdctlVolumeStoreConfig) ([]sandboxspec.MountDescriptor, error) {
	if layout.Sandbox.ContainerNesting == nil {
		return descriptors, nil
	}
	containerRoot, err := NormalizeContainerRoot(layout.ContainerRoot)
	if err != nil {
		return nil, err
	}
	if sandboxspec.IsIsolatedKernelRuntime(layout.Sandbox.Runtime) {
		_, tmpVol := nestingVolumeNamesFor(layout.brandConfig(), layout.ContainerName)
		tmpDescriptor := nerdctlNamedVolumeDescriptor(tmpVol, "/tmp", volumeCfg)
		if layout.isDualRoot() {
			// The mTLS client PKI is staged into <NibRORootDir>/engine-tls and reaches the primary
			// container through the read-only root mount, so only the shared /tmp volume is added.
			return append(descriptors, tmpDescriptor), nil
		}
		return append(descriptors,
			sandboxspec.MountDescriptor{
				Source:   isolatedSidecarTLSClientDir(tlsTempRoot),
				Target:   NestingTLSClientDir(containerRoot),
				ReadOnly: true,
			},
			tmpDescriptor,
		), nil
	}
	sockVol, tmpVol := nestingVolumeNamesFor(layout.brandConfig(), layout.ContainerName)
	return append(descriptors,
		nerdctlNamedVolumeDescriptor(sockVol, ContainerNestingSocketDir, volumeCfg),
		nerdctlNamedVolumeDescriptor(tmpVol, "/tmp", volumeCfg),
	), nil
}

func nerdctlNamedVolumeDescriptor(volumeName, target string, volumeCfg sandboxspec.NerdctlVolumeStoreConfig) sandboxspec.MountDescriptor {
	return sandboxspec.MountDescriptor{
		Source:     volumeCfg.NamedVolumeMountPath(volumeName),
		Target:     target,
		Volume:     true,
		VolumeName: volumeName,
	}
}

func isolatedSidecarTLSClientDir(tlsTempRoot string) string {
	root := strings.TrimSpace(tlsTempRoot)
	if root == "" {
		root = os.TempDir()
	}
	// os.MkdirTemp("nib-etls-*") appends at most ten decimal digits to the pattern.
	return filepath.Join(root, "nib-etls-"+strings.Repeat("0", 10), "client")
}

// nodeContainerWorkspaceMountDescriptors mirrors ComputeWorkspaceMounts without mutating the
// workspace so callers can size the label before the container engine starts.
func nodeContainerWorkspaceMountDescriptors(hostWorkspace string, readOnlyWorkspace bool, writablePaths []string) ([]sandboxspec.MountDescriptor, error) {
	return nodeContainerWorkspaceMountDescriptorsWithEphemeral(hostWorkspace, readOnlyWorkspace, writablePaths, nil)
}

// nodeContainerWorkspaceMountDescriptorsWithEphemeral mirrors
// ComputeWorkspaceMountsWithEphemeral without mutating the workspace so callers can compute the
// exact rendered descriptor set before the container engine starts. Ephemeral roots are narrowed
// to their deepest literal directory and validated fail-closed against symlink escapes.
func nodeContainerWorkspaceMountDescriptorsWithEphemeral(
	hostWorkspace string,
	readOnlyWorkspace bool,
	writablePaths, ephemeralPaths []string,
) ([]sandboxspec.MountDescriptor, error) {
	return nodeContainerWorkspaceMountDescriptorsWithEphemeralForBrand(
		hostWorkspace, readOnlyWorkspace, writablePaths, ephemeralPaths, brand.Config{},
	)
}

func nodeContainerWorkspaceMountDescriptorsWithEphemeralForBrand(
	hostWorkspace string,
	readOnlyWorkspace bool,
	writablePaths, ephemeralPaths []string,
	cfg brand.Config,
) ([]sandboxspec.MountDescriptor, error) {
	if strings.TrimSpace(hostWorkspace) == "" {
		return nil, fmt.Errorf("host workspace directory is required")
	}
	absWorkspace, err := filepath.Abs(hostWorkspace)
	if err != nil {
		return nil, fmt.Errorf("resolve host workspace %q: %w", hostWorkspace, err)
	}
	absWorkspace = filepath.Clean(absWorkspace)
	workspace := sandboxspec.MountDescriptor{Source: absWorkspace, Target: DefaultContainerWorkingDir}
	git := sandboxspec.MountDescriptor{
		Source:   filepath.Join(absWorkspace, ".git"),
		Target:   path.Join(DefaultContainerWorkingDir, ".git"),
		ReadOnly: true,
	}
	_, gitErr := os.Lstat(git.Source)
	gitExists := gitErr == nil
	normalizedEphemeral, err := validateAndNormalizeEphemeralWritablePathsForBrand(ephemeralPaths, cfg)
	if err != nil {
		return nil, err
	}
	if err := ValidateEphemeralRootsForBrand(absWorkspace, normalizedEphemeral, cfg); err != nil {
		return nil, err
	}

	if readOnlyWorkspace {
		workspace.ReadOnly = true
		return []sandboxspec.MountDescriptor{workspace}, nil
	}
	fullWorkspace := func() []sandboxspec.MountDescriptor {
		if gitExists {
			return []sandboxspec.MountDescriptor{workspace, git}
		}
		return []sandboxspec.MountDescriptor{workspace}
	}
	if writablePaths == nil {
		return fullWorkspace(), nil
	}
	if len(writablePaths) == 0 {
		ephemeralMounts, fallback, err := nodeContainerEphemeralSubMounts(absWorkspace, normalizedEphemeral)
		if err != nil {
			return nil, err
		}
		if fallback {
			return fullWorkspace(), nil
		}
		workspace.ReadOnly = true
		mounts := []sandboxspec.MountDescriptor{workspace}
		mounts = appendDeduplicatedMountDescriptors(mounts, ephemeralMounts)
		return mounts, nil
	}
	normalized := writablePaths
	if globs, normalizeErr := validateAndNormalizeWritablePaths(writablePaths); normalizeErr == nil {
		normalized = globs
	}
	subMounts, fallback, err := nodeContainerWritableSubMounts(absWorkspace, normalized)
	if err != nil {
		return nil, err
	}
	if fallback {
		return fullWorkspace(), nil
	}
	ephemeralMounts, ephemeralFallback, err := nodeContainerEphemeralSubMounts(absWorkspace, normalizedEphemeral)
	if err != nil {
		return nil, err
	}
	if ephemeralFallback {
		return fullWorkspace(), nil
	}
	workspace.ReadOnly = true
	mounts := make([]sandboxspec.MountDescriptor, 0, 2+len(subMounts)+len(ephemeralMounts))
	mounts = append(mounts, workspace)
	mounts = append(mounts, subMounts...)
	mounts = appendDeduplicatedMountDescriptors(mounts, ephemeralMounts)
	if gitExists {
		mounts = append(mounts, git)
	}
	return mounts, nil
}

func appendDeduplicatedMountDescriptors(base, extra []sandboxspec.MountDescriptor) []sandboxspec.MountDescriptor {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]struct{}, len(base))
	for _, mount := range base {
		seen[mount.Target] = struct{}{}
	}
	for _, mount := range extra {
		if _, duplicate := seen[mount.Target]; duplicate {
			continue
		}
		seen[mount.Target] = struct{}{}
		base = append(base, mount)
	}
	return base
}

func nodeContainerEphemeralSubMounts(absWorkspace string, normalized []string) ([]sandboxspec.MountDescriptor, bool, error) {
	if len(normalized) == 0 {
		return nil, false, nil
	}
	seen := make(map[string]struct{}, len(normalized))
	mounts := make([]sandboxspec.MountDescriptor, 0, len(normalized))
	for _, pattern := range normalized {
		literal, mustBeDir, rootWildcard := ephemeralLiteralRoot(pattern)
		if rootWildcard {
			return nil, true, nil
		}
		hostRel, err := nodeContainerEphemeralMountRel(absWorkspace, literal, mustBeDir)
		if err != nil {
			return nil, false, err
		}
		target := path.Join(DefaultContainerWorkingDir, hostRel)
		if _, duplicate := seen[target]; duplicate {
			continue
		}
		seen[target] = struct{}{}
		mounts = append(mounts, sandboxspec.MountDescriptor{
			Source: filepath.Join(absWorkspace, filepath.FromSlash(hostRel)),
			Target: target,
		})
	}
	return mounts, false, nil
}

// nodeContainerEphemeralMountRel models prepareEphemeralMountRoot without creating directories.
func nodeContainerEphemeralMountRel(absWorkspace, literal string, mustBeDir bool) (string, error) {
	parts := strings.Split(literal, "/")
	existingPrefix := ""
	for index := range parts {
		prefix := strings.Join(parts[:index+1], "/")
		info, err := os.Lstat(filepath.Join(absWorkspace, filepath.FromSlash(prefix)))
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("ephemeral_writable_paths root %q must not be a symlink", prefix)
			}
			if index < len(parts)-1 {
				if !info.IsDir() {
					return "", fmt.Errorf("ephemeral_writable_paths prefix %q is not a directory", prefix)
				}
				existingPrefix = prefix
				continue
			}
			if mustBeDir && !info.IsDir() {
				return "", fmt.Errorf("ephemeral_writable_paths root %q must be a directory", prefix)
			}
			return prefix, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("inspect ephemeral_writable_paths root %q: %w", prefix, err)
		}
		if mustBeDir {
			return literal, nil
		}
		if existingPrefix != "" {
			return existingPrefix, nil
		}
		return parts[0], nil
	}
	return literal, nil
}

// nodeContainerWritableSubMounts mirrors computeWorkspaceSubMounts without mutating the
// workspace. It reports fallback when the launcher would mount the full writable workspace.
func nodeContainerWritableSubMounts(absWorkspace string, normalized []string) ([]sandboxspec.MountDescriptor, bool, error) {
	seen := make(map[string]struct{}, len(normalized))
	// ComputeWorkspaceMounts creates a missing top-level directory when an earlier multi-segment
	// writable path names it (for example "generated/report.txt"), so a later single-segment
	// literal ("generated") sees an existing directory instead of falling back to the full
	// workspace. Model those pending mkdirs without mutating the filesystem.
	pendingDirs := make(map[string]struct{}, len(normalized))
	subMounts := make([]sandboxspec.MountDescriptor, 0, len(normalized))
	for _, raw := range normalized {
		first := nodeWritableTopLevel(raw)
		if first == "." || nodeHasGlobMeta(first) {
			return nil, true, nil
		}
		if _, pending := pendingDirs[first]; !pending {
			pendingDir, fallback, err := nodeWritableRootState(absWorkspace, first, strings.Contains(raw, "/"))
			if err != nil {
				return nil, false, err
			}
			if fallback {
				return nil, true, nil
			}
			if pendingDir {
				pendingDirs[first] = struct{}{}
			}
		}
		if _, duplicate := seen[first]; duplicate {
			continue
		}
		seen[first] = struct{}{}
		subMounts = append(subMounts, sandboxspec.MountDescriptor{
			Source: filepath.Join(absWorkspace, first),
			Target: path.Join(DefaultContainerWorkingDir, first),
		})
	}
	return subMounts, false, nil
}

func nodeWritableRootState(absWorkspace, first string, multiSegment bool) (pendingDir, fallback bool, err error) {
	info, lstatErr := os.Lstat(filepath.Join(absWorkspace, first))
	switch {
	case lstatErr == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return false, false, fmt.Errorf("writable_paths root %q is a symlink", first)
		}
		if multiSegment && !info.IsDir() {
			return false, false, fmt.Errorf("writable_paths root %q is not a directory", first)
		}
		return false, false, nil
	case os.IsNotExist(lstatErr):
		if multiSegment {
			return true, false, nil
		}
		// ComputeWorkspaceMounts falls back to the full workspace when a
		// single-segment writable root does not exist yet.
		return false, true, nil
	default:
		return false, false, fmt.Errorf("inspect writable_paths root %q: %w", first, lstatErr)
	}
}

func nodeWritableTopLevel(raw string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/")
	cleaned = strings.TrimPrefix(cleaned, "./")
	cleaned = strings.Trim(cleaned, "/")
	if cleaned == "" {
		return "."
	}
	return strings.SplitN(cleaned, "/", 2)[0]
}

func nodeHasGlobMeta(segment string) bool {
	return strings.ContainsAny(segment, "*?[")
}
