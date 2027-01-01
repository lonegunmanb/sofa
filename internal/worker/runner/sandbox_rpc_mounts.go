package runner

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lonegunmanb/sofa/nib/brand"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	sb "github.com/lonegunmanb/sofa/nib/worker/executor"
)

// sandboxRPCEngineOptions maps local paths to mount names. The host capability
// allowlist remains authoritative.
type sandboxRPCEngineOptions struct {
	NamedMountPaths map[string]string
}

type sandboxRPCMountTranslator struct {
	caps sb.SandboxCapabilities
	opts sandboxRPCEngineOptions
}

func (t sandboxRPCMountTranslator) translate(mounts []sandboxruntime.BindMount) ([]sb.ContainerMount, error) {
	out := make([]sb.ContainerMount, 0, len(mounts))
	for _, mount := range mounts {
		translated, err := t.translateOne(mount)
		if err != nil {
			return nil, err
		}
		out = append(out, translated)
	}
	return moveWorkspaceGitMountLast(out), nil
}

func (t sandboxRPCMountTranslator) translateOne(mount sandboxruntime.BindMount) (sb.ContainerMount, error) {
	if mount.Overlay {
		return sb.ContainerMount{}, fmt.Errorf(
			"sandbox mount %q: overlay = true cannot be represented over the sandbox RPC mount wire format (container mounts only carry a read_only flag); use runtime = %q with the embedded container engine",
			mount.Target, sandboxspec.PodmanRuntime,
		)
	}
	if name, ok := t.namedMountName(mount.Source); ok {
		if name == "" {
			return sb.ContainerMount{}, fmt.Errorf("named host mount for %q has an empty name", mount.Source)
		}
		if !rpcContainsString(t.caps.NamedHostMounts, name) {
			return sb.ContainerMount{}, fmt.Errorf("named host mount %q is not authorized: %w", name, sb.ErrSandboxPermissionDenied)
		}
		return sb.ContainerMount{
			NamedMount:    name,
			ContainerPath: mount.Target,
			ReadOnly:      true,
		}, nil
	}
	subpath, err := scratchRelativeMountSubpath(t.caps.ScratchDir, mount.Source)
	if err != nil {
		return sb.ContainerMount{}, err
	}
	return sb.ContainerMount{
		HostSubpath:   subpath,
		ContainerPath: mount.Target,
		ReadOnly:      mount.ReadOnly,
	}, nil
}

func (t sandboxRPCMountTranslator) namedMountName(source string) (string, bool) {
	if name, ok := strings.CutPrefix(source, "named:"); ok {
		return name, true
	}
	if t.opts.NamedMountPaths != nil {
		if name, ok := t.opts.NamedMountPaths[source]; ok {
			return name, true
		}
	}
	return "", false
}

func scratchRelativeMountSubpath(scratchDir, source string) (string, error) {
	root := strings.TrimSpace(scratchDir)
	if root == "" {
		return "", fmt.Errorf("sandbox mount source %q cannot be translated without scratch_dir", source)
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(source))
	if err != nil {
		return "", fmt.Errorf("sandbox mount source %q is outside scratch_dir: %w", source, err)
	}
	if rel == "." || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("sandbox mount source %q escapes scratch_dir", source)
	}
	return filepath.ToSlash(rel), nil
}

func moveWorkspaceGitMountLast(mounts []sb.ContainerMount) []sb.ContainerMount {
	gitMounts := make([]sb.ContainerMount, 0, 1)
	rest := make([]sb.ContainerMount, 0, len(mounts))
	for _, mount := range mounts {
		if mount.ContainerPath == sandboxruntime.DefaultContainerWorkingDir+"/.git" {
			gitMounts = append(gitMounts, mount)
			continue
		}
		rest = append(rest, mount)
	}
	if len(gitMounts) == 0 {
		return mounts
	}
	return append(rest, gitMounts...)
}

func managedMountSources(spec sandboxruntime.ManagedContainerSpec) ([]sandboxruntime.BindMount, error) {
	if err := spec.Sandbox.ValidateMounts(); err != nil {
		return nil, err
	}
	workspaceMounts, err := sandboxruntime.ComputeWorkspaceMountsWithEphemeralForBrand(
		spec.HostWorkspaceDir, spec.ReadOnlyWorkspace, spec.WritablePaths, spec.EphemeralWritablePaths, brand.DefaultSofa(),
	)
	if err != nil {
		return nil, err
	}
	mounts := make([]sandboxruntime.BindMount, 0, len(workspaceMounts)+len(spec.SystemMounts)+len(spec.RoleMounts)+len(spec.Sandbox.Mounts)+1)
	mounts = append(mounts, workspaceMounts...)
	mounts = append(mounts, spec.SystemMounts...)
	mounts = append(mounts, spec.RoleMounts...)
	for _, mount := range spec.Sandbox.Mounts {
		mounts = append(mounts, sandboxruntime.BindMount{
			Source:   mount.Source,
			Target:   mount.Target,
			ReadOnly: mount.ReadOnly,
			Overlay:  mount.Overlay,
		})
	}
	if !spec.PublishPluginPort && spec.PluginSocketDir != "" {
		mounts = append(mounts, sandboxruntime.BindMount{
			Source: spec.PluginSocketDir,
			Target: sandboxruntime.ContainerPluginDirForRoot(spec.ContainerRoot),
		})
	}
	return mounts, nil
}

func ephemeralMountSources(spec sandboxruntime.CommandBatchSpec) ([]sandboxruntime.BindMount, error) {
	if err := spec.Sandbox.ValidateMounts(); err != nil {
		return nil, err
	}
	workspaceMounts, err := sandboxruntime.ComputeWorkspaceMountsWithEphemeralForBrand(
		spec.HostWorkspaceDir, false, nil, spec.EphemeralWritablePaths, brand.DefaultSofa(),
	)
	if err != nil {
		return nil, err
	}
	root, err := sandboxruntime.NormalizeContainerRoot(spec.ContainerRoot)
	if err != nil {
		return nil, err
	}
	bundleRoot := strings.TrimSpace(spec.ContainerBundleRoot)
	if bundleRoot == "" {
		bundleRoot = root + "/bundle"
	}
	mounts := make([]sandboxruntime.BindMount, 0, len(workspaceMounts)+4+len(spec.Sandbox.Mounts))
	mounts = append(mounts, workspaceMounts...)
	if spec.BundleDir != "" {
		mounts = append(mounts, sandboxruntime.BindMount{Source: spec.BundleDir, Target: bundleRoot, ReadOnly: true})
	}
	if spec.ImportsDir != "" {
		mounts = append(mounts, sandboxruntime.BindMount{Source: spec.ImportsDir, Target: root + "/imports", ReadOnly: true})
	}
	if spec.ArtifactsDir != "" {
		mounts = append(mounts, sandboxruntime.BindMount{Source: spec.ArtifactsDir, Target: root + "/artifacts", ReadOnly: true})
	}
	for _, mount := range spec.Sandbox.Mounts {
		mounts = append(mounts, sandboxruntime.BindMount{
			Source:   mount.Source,
			Target:   mount.Target,
			ReadOnly: mount.ReadOnly,
			Overlay:  mount.Overlay,
		})
	}
	return mounts, nil
}

func buildManagedSandboxRequest(spec sandboxruntime.ManagedContainerSpec, caps sb.SandboxCapabilities) (sb.SandboxCreateRequest, error) {
	nested := spec.Sandbox.ContainerNesting != nil
	if nested && !caps.DockerNestingAllowed {
		return sb.SandboxCreateRequest{}, fmt.Errorf("docker_nesting is not authorized by host policy: %w", sb.ErrSandboxPermissionDenied)
	}
	resources, err := sandboxResourcesFor(spec.Sandbox.Resources, spec.AllocatedDevices)
	if err != nil {
		return sb.SandboxCreateRequest{}, err
	}
	return sb.SandboxCreateRequest{
		Runtime:       spec.Sandbox.Runtime,
		Driver:        spec.Sandbox.Driver,
		Network:       spec.Sandbox.Network,
		DockerNesting: nested,
		Resources:     resources,
	}, nil
}

func buildManagedContainerRequest(
	spec sandboxruntime.ManagedContainerSpec,
	sandboxID string,
	caps sb.SandboxCapabilities,
	opts sandboxRPCEngineOptions,
	useLLMProxy bool,
) (sb.ContainerCreateRequest, []int, error) {
	mounts, err := managedMountSources(spec)
	if err != nil {
		return sb.ContainerCreateRequest{}, nil, err
	}
	translated, err := sandboxRPCMountTranslator{caps: caps, opts: opts}.translate(mounts)
	if err != nil {
		return sb.ContainerCreateRequest{}, nil, err
	}
	exposePorts, extraPorts, err := managedExposePorts(spec)
	if err != nil {
		return sb.ContainerCreateRequest{}, nil, err
	}
	workingDir, err := sandboxruntime.ResolveContainerWorkDir(spec.WorkingDir)
	if err != nil {
		return sb.ContainerCreateRequest{}, nil, err
	}
	entrypoint := strings.TrimSpace(spec.Entrypoint)
	if entrypoint == "" {
		entrypoint = "/bin/sh"
	}
	roleName := spec.ContainerName
	if roleName == "" {
		roleName = "managed"
	}
	return sb.ContainerCreateRequest{
		SandboxID:   sandboxID,
		RoleName:    roleName,
		Image:       spec.Sandbox.Image,
		Command:     []string{entrypoint},
		Args:        []string{"-c", sandboxruntime.NodeContainerBlockingScript},
		WorkingDir:  workingDir,
		Env:         managedContainerEnv(spec),
		Mounts:      translated,
		ExposePorts: exposePorts,
		UseLLMProxy: useLLMProxy,
	}, extraPorts, nil
}

func managedContainerEnv(spec sandboxruntime.ManagedContainerSpec) map[string]string {
	home := strings.TrimSpace(spec.HomeDir)
	if home == "" {
		home = sandboxruntime.DefaultContainerHomeDir
	}
	env := map[string]string{
		"HOME":               home,
		"TMPDIR":             "/tmp",
		"GIT_OPTIONAL_LOCKS": "0",
	}
	for key, value := range spec.Env {
		env[key] = value
	}
	return env
}

func managedExposePorts(spec sandboxruntime.ManagedContainerSpec) ([]uint32, []int, error) {
	if !spec.PublishPluginPort {
		return nil, nil, nil
	}
	seen := make(map[int]struct{}, len(spec.ExtraPluginPorts)+1)
	ports := make([]int, 0, len(spec.ExtraPluginPorts)+1)
	addPort := func(port int) error {
		if port <= 0 || port > 65535 {
			return fmt.Errorf("extra plugin port %d must be a valid TCP port", port)
		}
		if _, dup := seen[port]; dup {
			return nil
		}
		seen[port] = struct{}{}
		ports = append(ports, port)
		return nil
	}
	if err := addPort(sandboxruntime.ContainerPluginPort); err != nil {
		return nil, nil, err
	}
	for _, port := range spec.ExtraPluginPorts {
		if err := addPort(port); err != nil {
			return nil, nil, err
		}
	}
	expose := make([]uint32, 0, len(ports))
	extra := make([]int, 0, len(ports))
	for _, port := range ports {
		expose = append(expose, uint32(port)) //nolint:gosec // G115: addPort validates every port is in 1..65535
		if port != sandboxruntime.ContainerPluginPort {
			extra = append(extra, port)
		}
	}
	return expose, extra, nil
}

func backfillManagedPluginPorts(
	extraPorts []int,
	publishPluginPort bool,
	forwarded map[uint32]uint32,
) (int, map[int]int) {
	hostPluginPort := 0
	if publishPluginPort {
		hostPluginPort = int(forwarded[uint32(sandboxruntime.ContainerPluginPort)])
	}
	var extraHost map[int]int
	for _, port := range extraPorts {
		hostPort, ok := forwarded[uint32(port)] //nolint:gosec // G115: extraPorts comes from managedExposePorts after port validation
		if !ok {
			continue
		}
		if extraHost == nil {
			extraHost = make(map[int]int, len(extraPorts))
		}
		extraHost[port] = int(hostPort)
	}
	return hostPluginPort, extraHost
}

func sandboxResourcesFor(resources *sandboxspec.ResourcesSpec, devices []model.AllocatedDevice) (sb.SandboxResources, error) {
	if resources == nil && len(devices) == 0 {
		return sb.SandboxResources{}, nil
	}
	var out sb.SandboxResources
	if resources != nil {
		milliCPU, err := parseMilliCPU(resources.CPUs)
		if err != nil {
			return sb.SandboxResources{}, err
		}
		memoryBytes, err := parseMemoryBytes(resources.Memory)
		if err != nil {
			return sb.SandboxResources{}, err
		}
		out.MilliCPU = milliCPU
		out.MemoryBytes = memoryBytes
	}
	for _, device := range devices {
		if device.ID != "" {
			out.Devices = append(out.Devices, device.ID)
		}
	}
	return out, nil
}

func parseMilliCPU(raw string) (int64, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return 0, nil
	}
	if strings.HasSuffix(value, "m") {
		milli, err := strconv.ParseInt(strings.TrimSuffix(value, "m"), 10, 64)
		if err != nil || milli < 0 {
			return 0, fmt.Errorf("invalid cpu quantity %q", raw)
		}
		return milli, nil
	}
	cores, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(cores) || math.IsInf(cores, 0) || cores < 0 {
		return 0, fmt.Errorf("invalid cpu quantity %q", raw)
	}
	return int64(math.Round(cores * 1000)), nil
}

func parseMemoryBytes(raw string) (uint64, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return 0, nil
	}
	lower := strings.ToLower(value)
	multiplier := uint64(1)
	suffixes := []struct {
		suffix string
		mult   uint64
	}{
		{"kib", 1 << 10}, {"mib", 1 << 20}, {"gib", 1 << 30}, {"tib", 1 << 40},
		{"kb", 1 << 10}, {"mb", 1 << 20}, {"gb", 1 << 30}, {"tb", 1 << 40},
		{"k", 1 << 10}, {"m", 1 << 20}, {"g", 1 << 30}, {"t", 1 << 40},
		{"b", 1},
	}
	for _, candidate := range suffixes {
		if strings.HasSuffix(lower, candidate.suffix) {
			multiplier = candidate.mult
			value = strings.TrimSpace(value[:len(value)-len(candidate.suffix)])
			break
		}
	}
	amount, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(amount) || math.IsInf(amount, 0) || amount < 0 {
		return 0, fmt.Errorf("invalid memory quantity %q", raw)
	}
	return uint64(math.Round(amount * float64(multiplier))), nil
}

func rpcContainsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
