package runtime

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
)

// NodeContainerMountDescriptors returns the resolved mount descriptors rendered by
// buildRunArgsWithNesting for one shared node container, in launcher order. It mirrors the same
// system, proxy, role, nesting-sidecar, and workspace mount branches so the executor can validate
// the exact containerd nerdctl/mounts label before starting the container.
func NodeContainerMountDescriptors(spec NodeContainerSpec, tlsTempRoot string) ([]sandboxspec.MountDescriptor, error) {
	layout, err := NodeContainerLayout(spec)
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
	descriptors, err = appendNestingMountDescriptors(descriptors, layout, tlsTempRoot)
	if err != nil {
		return nil, err
	}
	workspaceMounts, err := nodeContainerWorkspaceMountDescriptors(layout.HostWorkspaceDir, layout.ReadOnlyWorkspace, layout.WritablePaths)
	if err != nil {
		return nil, err
	}
	return append(descriptors, workspaceMounts...), nil
}

func appendSandboxAndSystemMountDescriptors(descriptors []sandboxspec.MountDescriptor, layout SessionMountLayout) ([]sandboxspec.MountDescriptor, error) {
	for _, mount := range layout.Sandbox.Mounts {
		absSource, err := filepath.Abs(mount.Source)
		if err != nil {
			return nil, fmt.Errorf("resolve sandbox mount source %q: %w", mount.Source, err)
		}
		descriptors = append(descriptors, sandboxspec.MountDescriptor{
			Source:   filepath.Clean(absSource),
			Target:   path.Clean(mount.Target),
			ReadOnly: true,
		})
	}

	artifactsRO := layout.ReadOnlyWorkspace || layout.ReadOnlyArtifacts
	systemMounts := []struct {
		hostDir  string
		target   string
		readOnly bool
	}{
		{layout.BundleDir, "/.sofa/bundle", true},
		{layout.SkillsDir, "/.sofa/skills", true},
		{layout.ImportsDir, "/.sofa/imports", true},
		{layout.ArtifactsDir, "/.sofa/artifacts", artifactsRO},
		{layout.PreviousEpochDir, ContainerPreviousEpochDir, true},
		{layout.ToolsDir, "/.sofa/tools", true},
		{layout.ToolIPCDir, ContainerToolIPCDir, false},
		{layout.HarnessDir, "/.sofa/harness", true},
		{layout.SessionStoreDir, "/.sofa/session-store", false},
		{layout.PluginSocketDir, "/.sofa/plugin", false},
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
		absSource, err := filepath.Abs(mount.Source)
		if err != nil {
			return nil, fmt.Errorf("resolve role mount source %q: %w", mount.Source, err)
		}
		descriptors = append(descriptors, sandboxspec.MountDescriptor{
			Source:   filepath.Clean(absSource),
			Target:   path.Clean(mount.Target),
			ReadOnly: mount.ReadOnly,
		})
	}
	return descriptors, nil
}

func appendNestingMountDescriptors(descriptors []sandboxspec.MountDescriptor, layout SessionMountLayout, tlsTempRoot string) ([]sandboxspec.MountDescriptor, error) {
	if layout.Sandbox.ContainerNesting == nil {
		return descriptors, nil
	}
	if sandboxspec.IsIsolatedKernelRuntime(layout.Sandbox.Runtime) {
		_, tmpVol := nestingVolumeNames(layout.ContainerName)
		return append(descriptors,
			sandboxspec.MountDescriptor{
				Source:   isolatedSidecarTLSClientDir(tlsTempRoot),
				Target:   ContainerNestingTLSClientDir,
				ReadOnly: true,
			},
			sandboxspec.MountDescriptor{Source: tmpVol, Target: "/tmp", Volume: true},
		), nil
	}
	sockVol, tmpVol := nestingVolumeNames(layout.ContainerName)
	return append(descriptors,
		sandboxspec.MountDescriptor{Source: sockVol, Target: ContainerNestingSocketDir, Volume: true},
		sandboxspec.MountDescriptor{Source: tmpVol, Target: "/tmp", Volume: true},
	), nil
}

func isolatedSidecarTLSClientDir(tlsTempRoot string) string {
	root := strings.TrimSpace(tlsTempRoot)
	if root == "" {
		root = os.TempDir()
	}
	// os.MkdirTemp("sofa-etls-*") appends at most ten decimal digits to the pattern.
	return filepath.Join(root, "sofa-etls-"+strings.Repeat("0", 10), "client")
}

// nodeContainerWorkspaceMountDescriptors mirrors ComputeWorkspaceMounts without mutating the
// workspace so callers can size the label before the container engine starts.
func nodeContainerWorkspaceMountDescriptors(hostWorkspace string, readOnlyWorkspace bool, writablePaths []string) ([]sandboxspec.MountDescriptor, error) {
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
		workspace.ReadOnly = true
		return []sandboxspec.MountDescriptor{workspace}, nil
	}
	normalized := writablePaths
	if globs, normalizeErr := validateAndNormalizeWritablePaths(writablePaths); normalizeErr == nil {
		normalized = globs
	}
	seen := make(map[string]struct{}, len(normalized))
	subMounts := make([]sandboxspec.MountDescriptor, 0, len(normalized))
	for _, raw := range normalized {
		first := nodeWritableTopLevel(raw)
		if first == "." || nodeHasGlobMeta(first) {
			return fullWorkspace(), nil
		}
		if len(strings.Split(raw, "/")) == 1 {
			if _, err := os.Lstat(filepath.Join(absWorkspace, first)); err != nil {
				// ComputeWorkspaceMounts falls back to the full workspace when a single-segment
				// writable root does not exist yet.
				if os.IsNotExist(err) {
					return fullWorkspace(), nil
				}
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
	workspace.ReadOnly = true
	mounts := make([]sandboxspec.MountDescriptor, 0, 2+len(subMounts))
	mounts = append(mounts, workspace)
	mounts = append(mounts, subMounts...)
	if gitExists {
		mounts = append(mounts, git)
	}
	return mounts, nil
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
