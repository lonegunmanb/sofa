package runner

import (
	"context"
	"fmt"
	"os"
	goruntime "runtime"
	"time"

	harnessinstaller "github.com/lonegunmanb/sofa/internal/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	toolruntime "github.com/lonegunmanb/sofa/internal/tool/runtime"
)

// defaultHostStartTimeout bounds how long the host subprocess opener waits for the plugin handshake.
const defaultHostStartTimeout = 30 * time.Second

// HostSessionLauncher starts a harness plugin as a host subprocess and stages go_tools into an
// absolute host tools directory. It implements SessionLauncher for sandbox { runtime = "host" }.
type HostSessionLauncher struct {
	Installer    *harnessinstaller.Installer
	Compiler     *toolruntime.Compiler
	ToolCacheDir string
	BaseEnv      func() []string
	StartTimeout time.Duration
}

func (l *HostSessionLauncher) baseEnv() []string {
	if l.BaseEnv != nil {
		return l.BaseEnv()
	}
	return sandboxruntime.SanitizeHostBaseEnv(os.Environ())
}

// hostHarnessEnv resolves the environment of the host harness subprocess: the launcher's base
// environment with accelerator visibility pinned to the lease's assignment (slice 065 §3.2). The
// pins replace inherited values so a host workload can never observe a device it was not granted.
func hostHarnessEnv(baseEnv []string, allocated []string) ([]string, error) {
	return sandboxruntime.ApplyHostDeviceVisibility(baseEnv, allocated)
}

// Launch prepares the harness plugin for the host platform, compiles go_tools natively, and starts
// the plugin subprocess rooted at the phase workspace directory.
func (l *HostSessionLauncher) Launch(ctx context.Context, req SessionLaunchRequest) (SessionHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	platform, err := hostPlatform()
	if err != nil {
		return nil, fmt.Errorf("resolve host platform: %w", err)
	}
	if req.Platform.OS != "" && req.Platform.Arch != "" {
		platform = req.Platform
	}

	inst := l.Installer
	if inst == nil {
		inst = harnessinstaller.NewInstaller()
	}
	prepared, err := inst.Prepare(ctx, req.Harness, platform, req.ResolveOpts)
	if err != nil {
		return nil, fmt.Errorf("prepare harness %q: %w", req.Harness.Name, err)
	}

	if len(req.GoTools) > 0 {
		comp := l.Compiler
		if comp == nil {
			comp = toolruntime.NewCompiler(toolruntime.CompilerOptions{
				CacheDir:   l.ToolCacheDir,
				TargetOS:   platform.OS,
				TargetArch: platform.Arch,
			})
		}
		compiled := make([]toolruntime.CompiledTool, 0, len(req.GoTools))
		for _, toolSpec := range req.GoTools {
			ct, err := comp.Compile(ctx, toolSpec)
			if err != nil {
				return nil, fmt.Errorf("compile go_tool %q: %w", toolSpec.ID, err)
			}
			compiled = append(compiled, ct)
		}
		if err := toolruntime.StageToolsDir(ctx, req.MountLayout.ToolsDir, compiled); err != nil {
			return nil, fmt.Errorf("stage tools dir: %w", err)
		}
	}

	timeout := l.StartTimeout
	if timeout <= 0 {
		timeout = defaultHostStartTimeout
	}
	// The host harness subprocess inherits the base environment, so accelerator visibility has to
	// be pinned here: an unassigned lease must not see the node's physical GPUs and an assigned
	// lease must see exactly the granted IDs (never the inherited full device set).
	baseEnv, err := hostHarnessEnv(l.baseEnv(), req.MountLayout.AllocatedDevices)
	if err != nil {
		return nil, fmt.Errorf("host harness %q device visibility: %w", req.Harness.Name, err)
	}
	opener, err := harnessruntime.NewHostSubprocessOpener(
		prepared.HostPath,
		req.MountLayout.HostWorkspaceDir,
		baseEnv,
		harnessruntime.OpenerOptions{
			Logger:       req.PluginLogger,
			SyncStderr:   req.PluginStderr,
			StartTimeout: timeout,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("open host harness %q: %w", req.Harness.Name, err)
	}
	return &hostSessionHandle{opener: opener}, nil
}

type hostSessionHandle struct {
	opener *harnessruntime.GRPCClientOpener
}

func (h *hostSessionHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *hostSessionHandle) ContainerID() string           { return "" }
func (h *hostSessionHandle) Close() error {
	if h.opener == nil {
		return nil
	}
	return h.opener.Close()
}

// DispatchSessionLauncher routes a launch to the host or container launcher based on
// req.Sandbox.Runtime. It never falls back from host to container.
type DispatchSessionLauncher struct {
	Host      SessionLauncher
	Container SessionLauncher
}

func (d *DispatchSessionLauncher) Launch(ctx context.Context, req SessionLaunchRequest) (SessionHandle, error) {
	runtimeName := req.Sandbox.Runtime
	if runtimeName == sandboxspec.HostRuntime {
		if d.Host == nil {
			return nil, fmt.Errorf("worker runner: no session launcher configured for sandbox runtime %q", sandboxspec.HostRuntime)
		}
		return d.Host.Launch(ctx, req)
	}
	if !isContainerSandboxRuntime(runtimeName) {
		return nil, fmt.Errorf("worker runner: cannot launch %s session for unsupported sandbox runtime %q", req.Phase, runtimeName)
	}
	if d.Container == nil {
		return nil, fmt.Errorf("worker runner: no session launcher configured for sandbox runtime %q", runtimeName)
	}
	return d.Container.Launch(ctx, req)
}

// isContainerSandboxRuntime reports whether a sandbox runtime value selects a container engine.
func isContainerSandboxRuntime(runtimeName string) bool {
	switch runtimeName {
	case "", "podman", "docker", "nerdctl", "kirk":
		return true
	default:
		return false
	}
}

// hostPlatform returns the validated platform of the current process.
func hostPlatform() (harnessinstaller.Platform, error) {
	p := harnessinstaller.Platform{OS: goruntime.GOOS, Arch: normalizeHostArch(goruntime.GOARCH)}
	if err := p.Validate(); err != nil {
		return harnessinstaller.Platform{}, err
	}
	return p, nil
}

// normalizeHostArch maps runtime.GOARCH onto the architectures the harness plugins are published
// for, defaulting deterministically to amd64 for anything unrecognised.
func normalizeHostArch(arch string) string {
	switch arch {
	case "amd64", "arm64", "386", "arm", "riscv64":
		return arch
	default:
		return "amd64"
	}
}
