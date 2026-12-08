package runtime

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
)

const (
	KataOCIRuntime   = "io.containerd.kata.v2"
	GVisorOCIRuntime = "io.containerd.runsc.v1"
)

// ContainerBackend is the exact CLI + OCI runtime combination that owns one sandbox runtime.
type ContainerBackend struct {
	SandboxRuntime         string
	CLIBin                 string
	OCIRuntime             string
	ExtraRunFlags          []string
	RequiresDetachedExec   bool
	SupportsRmTimeout      bool
	DisablePodmanHTTPProxy bool
	IsolatedKernel         bool
}

// ResolveContainerBackend maps a `sandbox.runtime` value onto the container CLI and OCI runtime
// that must serve it. explicitRuntimeBin overrides only CLIBin so flag semantics stay predictable.
func ResolveContainerBackend(sandboxRuntime, explicitRuntimeBin string) (ContainerBackend, error) {
	rt := strings.ToLower(strings.TrimSpace(sandboxRuntime))
	var b ContainerBackend
	switch rt {
	case "", sandboxspec.PodmanRuntime:
		b = ContainerBackend{
			SandboxRuntime:         sandboxspec.PodmanRuntime,
			CLIBin:                 "podman",
			SupportsRmTimeout:      true,
			DisablePodmanHTTPProxy: true,
		}
	case sandboxspec.DockerRuntime:
		b = ContainerBackend{
			SandboxRuntime: sandboxspec.DockerRuntime,
			CLIBin:         "docker",
		}
	case sandboxspec.NerdctlRuntime:
		b = ContainerBackend{
			SandboxRuntime: sandboxspec.NerdctlRuntime,
			CLIBin:         "nerdctl",
		}
	case sandboxspec.KataRuntime:
		b = ContainerBackend{
			SandboxRuntime: sandboxspec.KataRuntime,
			CLIBin:         "nerdctl",
			OCIRuntime:     KataOCIRuntime,
			IsolatedKernel: true,
		}
	case sandboxspec.GVisorRuntime:
		b = ContainerBackend{
			SandboxRuntime:       sandboxspec.GVisorRuntime,
			CLIBin:               "nerdctl",
			OCIRuntime:           GVisorOCIRuntime,
			ExtraRunFlags:        []string{"--log-driver=none"},
			RequiresDetachedExec: true,
			IsolatedKernel:       true,
		}
	case "kirk":
		b = ContainerBackend{
			SandboxRuntime: "kirk",
			CLIBin:         "kirk",
		}
	default:
		return ContainerBackend{}, fmt.Errorf("unsupported container sandbox runtime %q", sandboxRuntime)
	}
	if override := strings.TrimSpace(explicitRuntimeBin); override != "" {
		b.CLIBin = override
	}
	return b, nil
}

// RequiresTCPPluginTransport reports whether go-plugin must use 127.0.0.1::<port> TCP + AutoMTLS
// instead of a bind-mounted Unix domain socket. Non-Linux hosts and isolated-kernel Linux runtimes
// (Kata MicroVM virtiofs, gVisor Sentry) cannot forward host AF_UNIX connect() across kernels.
func RequiresTCPPluginTransport(hostOS, sandboxRuntime string) bool {
	h := strings.ToLower(strings.TrimSpace(hostOS))
	return h != "linux" || sandboxspec.IsIsolatedKernelRuntime(sandboxRuntime)
}

// NormalizePublishedLoopbackAddr parses the first non-empty line of `<runtime> port <c> <port>`
// (supporting "127.0.0.1:49152", "0.0.0.0:49152", "[::]:49152", and nerdctl's "19500/tcp -> 0.0.0.0:49152")
// into ("127.0.0.1:<port>", <port>, nil).
func NormalizePublishedLoopbackAddr(raw string) (string, int, error) {
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if idx := strings.LastIndex(trimmed, "->"); idx >= 0 {
			trimmed = strings.TrimSpace(trimmed[idx+2:])
		}
		colonIdx := strings.LastIndex(trimmed, ":")
		if colonIdx < 0 || colonIdx == len(trimmed)-1 {
			return "", 0, fmt.Errorf("container runtime reported malformed port mapping %q", line)
		}
		port, err := strconv.Atoi(strings.TrimSpace(trimmed[colonIdx+1:]))
		if err != nil || port <= 0 || port > 65535 {
			return "", 0, fmt.Errorf("container runtime reported malformed port mapping %q", line)
		}
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), port, nil
	}
	return "", 0, fmt.Errorf("container runtime returned empty port mapping")
}
