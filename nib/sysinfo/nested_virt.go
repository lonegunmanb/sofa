package sysinfo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// NestedVirtMode is the operator override for the advertised cpu.nested_virt capability.
type NestedVirtMode string

const (
	NestedVirtAuto  NestedVirtMode = "auto"
	NestedVirtTrue  NestedVirtMode = "true"
	NestedVirtFalse NestedVirtMode = "false"

	// rdctlProbeTimeout bounds the Rancher Desktop VM probe so a wedged `rdctl shell`
	// (or a broken WSL proxy) can never delay worker startup.
	rdctlProbeTimeout = 3 * time.Second
)

// ParseNestedVirtMode normalizes an operator-supplied nested-virt literal.
func ParseNestedVirtMode(raw string) (NestedVirtMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return NestedVirtAuto, nil
	case "true":
		return NestedVirtTrue, nil
	case "false":
		return NestedVirtFalse, nil
	default:
		return "", fmt.Errorf("sysinfo: invalid nested-virt mode %q: want auto, true, or false", raw)
	}
}

// ContainerVMProbe describes low-level virtualization and containerd shim availability on the
// Linux kernel that actually hosts nerdctl/containerd (the host itself on Linux, or the Rancher
// Desktop VM on Windows/macOS).
type ContainerVMProbe struct {
	Available   bool
	HasKVM      bool
	NestedVirt  bool
	HasKataShim bool
	// DockerKataRegistered reports that the Docker daemon explicitly registers a Kata OCI runtime
	// in daemon.json. Docker Engine 23+ also invokes io.containerd.kata.v2 straight from PATH
	// without any registration, so this is only one of the independent Docker+Kata signals.
	DockerKataRegistered bool
}

// DockerRuntimeReader is an optional companion interface to HostReader that reports whether the
// Docker daemon itself registers a Kata OCI runtime. A reader that cannot answer it returns false,
// so injected fakes stay deterministic and never spawn a subprocess.
type DockerRuntimeReader interface {
	DockerKataRuntimeRegistered(ctx context.Context) (bool, error)
}

// VirtReader is an optional companion interface to HostReader (mirroring IPReader). A reader
// that cannot probe virtualization returns no probe, so injected fakes stay deterministic and
// never touch /dev/kvm, sysfs, or a subprocess.
type VirtReader interface {
	ProbeContainerVM(ctx context.Context) (ContainerVMProbe, error)
}

// linuxNestedParamPaths are the KVM module parameters exposing the nested capability.
var linuxNestedParamPaths = []string{
	"/sys/module/kvm_intel/parameters/nested",
	"/sys/module/kvm_amd/parameters/nested",
	"/sys/module/kvm_hv/parameters/nested",
	"/sys/module/kvm/parameters/nested",
}

// rdctlProbeScript mirrors probeLinuxContainerVM inside the Rancher Desktop VM: it exports the
// kvm=/nested=/kata= capability lines and keeps the Apple Silicon /proc/cpuinfo nv|nv2
// fallback plus the kata-static /opt/kata/bin discovery.
const rdctlProbeScript = `kvm=0; [ -c /dev/kvm ] && kvm=1; nv=0; saw=0; ` +
	`for f in /sys/module/kvm_*/parameters/nested /sys/module/kvm/parameters/nested; do ` +
	`if [ -r "$f" ]; then saw=1; v=$(tr -d "[:space:]" < "$f"); case "$v" in 1|Y|y) nv=1;; esac; fi; done; ` +
	`if [ "$kvm" = "1" ] && [ "$saw" = "0" ]; then case "$(uname -m)" in aarch64|arm64) ` +
	`awk -F: '/^Features[[:space:]]*:/ { for (i=1; i<=NF; i++) if ($i ~ /(^|[[:space:]])(nv|nv2)([[:space:]]|$)/) found=1 } END { exit(found ? 0 : 1) }' /proc/cpuinfo 2>/dev/null && nv=1 ;; esac; fi; ` +
	`kata=0; (command -v containerd-shim-kata-v2 >/dev/null 2>&1 || command -v kata-runtime >/dev/null 2>&1 || [ -x /opt/kata/bin/containerd-shim-kata-v2 ] || [ -x /usr/local/bin/containerd-shim-kata-v2 ]) && kata=1; ` +
	`printf "kvm=%d\nnested=%d\nkata=%d\n" "$kvm" "$nv" "$kata"`

// probeLinuxContainerVM inspects a Linux kernel through injected seams only, so the whole
// Intel/AMD/ARM64 matrix is testable on every platform without CGo or a subprocess.
func probeLinuxContainerVM(
	arch string,
	statFn func(string) (fs.FileInfo, error),
	readFileFn func(string) ([]byte, error),
	lookPathFn func(string) (string, bool),
) ContainerVMProbe {
	probe := ContainerVMProbe{Available: true}

	if info, err := statFn("/dev/kvm"); err == nil &&
		info.Mode()&os.ModeDevice != 0 && info.Mode()&os.ModeCharDevice != 0 {
		probe.HasKVM = true
	}

	probe.HasKataShim = shimOnPath(lookPathFn, "containerd-shim-kata-v2", "kata-runtime") ||
		isExecutableRegularFile(statFn, "/opt/kata/bin/containerd-shim-kata-v2") ||
		isExecutableRegularFile(statFn, "/usr/local/bin/containerd-shim-kata-v2")

	// Fail closed: without a real KVM character device a node can never provide L2 KVM,
	// whatever sysfs claims.
	if probe.HasKVM {
		probe.NestedVirt = detectLinuxNestedVirt(arch, readFileFn)
	}
	return probe
}

func shimOnPath(lookPathFn func(string) (string, bool), names ...string) bool {
	for _, name := range names {
		if _, ok := lookPathFn(name); ok {
			return true
		}
	}
	return false
}

// isExecutableRegularFile recognizes the kata-static / kata-deploy default install paths, which
// are not on PATH. Directories and non-executable files never count.
func isExecutableRegularFile(statFn func(string) (fs.FileInfo, error), path string) bool {
	info, err := statFn(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

// detectLinuxNestedVirt prefers the KVM module parameter and falls back to the ARM64
// /proc/cpuinfo feature tokens, which is the only signal Apple Silicon guests expose.
func detectLinuxNestedVirt(arch string, readFileFn func(string) ([]byte, error)) bool {
	sawParam := false
	for _, path := range linuxNestedParamPaths {
		raw, err := readFileFn(path)
		if err != nil {
			continue
		}
		sawParam = true
		switch strings.TrimSpace(string(raw)) {
		case "1", "Y", "y":
			return true
		}
	}
	if !sawParam && (arch == "arm64" || arch == "aarch64") {
		return linuxCPUFeaturesHaveNestedVirt(readFileFn)
	}
	return false
}

// linuxCPUFeaturesHaveNestedVirt matches whole `Features:` tokens so a `nvproxy`-style
// substring can never be mistaken for the ARM64 nested-virtualization feature.
func linuxCPUFeaturesHaveNestedVirt(readFileFn func(string) ([]byte, error)) bool {
	raw, err := readFileFn("/proc/cpuinfo")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "Features") {
			continue
		}
		_, value, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		for _, token := range strings.Fields(value) {
			if token == "nv" || token == "nv2" {
				return true
			}
		}
	}
	return false
}

// parseRdctlVMProbeOutput reads the capability lines emitted by rdctlProbeScript. Anything
// missing or malformed degrades to false.
func parseRdctlVMProbeOutput(raw string) ContainerVMProbe {
	probe := ContainerVMProbe{Available: true}
	for _, line := range strings.Split(raw, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		enabled := strings.TrimSpace(value) == "1"
		switch strings.TrimSpace(key) {
		case "kvm":
			probe.HasKVM = enabled
		case "nested":
			probe.NestedVirt = enabled
		case "kata":
			probe.HasKataShim = enabled
		}
	}
	return probe
}

// ProbeContainerVM uses the native kernel on Linux and, on Windows/macOS Rancher Desktop, asks
// the containerd host VM through `rdctl shell`. Only stdout is parsed so wsl.exe proxy warnings
// on stderr cannot corrupt the result.
func (r defaultHostReader) ProbeContainerVM(ctx context.Context) (ContainerVMProbe, error) {
	if runtime.GOOS == "linux" {
		return probeLinuxContainerVM(runtime.GOARCH, os.Stat, os.ReadFile, r.LookPath), nil
	}
	if _, ok := r.LookPath("nerdctl"); !ok {
		return ContainerVMProbe{}, nil
	}
	rdctlBin, ok := r.LookPath("rdctl")
	if !ok {
		return ContainerVMProbe{}, nil
	}

	probeCtx, cancel := context.WithTimeout(ctx, rdctlProbeTimeout)
	defer cancel()

	var stdoutBuf bytes.Buffer
	//nolint:gosec // G204: rdctlBin is resolved via LookPath from the vetted "rdctl" binary name
	cmd := exec.CommandContext(probeCtx, rdctlBin, "shell", "--", "sh", "-c", rdctlProbeScript)
	cmd.Stdout = &stdoutBuf
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		return ContainerVMProbe{}, fmt.Errorf("rdctl probe: %w", err)
	}
	return parseRdctlVMProbeOutput(stdoutBuf.String()), nil
}

// dockerRuntimesProbeTimeout bounds `docker info` so an unreachable daemon can never delay worker
// startup.
const dockerRuntimesProbeTimeout = 3 * time.Second

// DockerKataRuntimeRegistered asks the Docker daemon for its registered OCI runtimes and reports
// whether one of them is Kata. A missing docker CLI, an unreachable daemon, or a non-zero exit all
// degrade to false: Docker Engine 23+ can still run Kata from PATH without a daemon.json entry, and
// that path is covered by the shim + KVM probe.
func (r defaultHostReader) DockerKataRuntimeRegistered(ctx context.Context) (bool, error) {
	dockerBin, ok := r.LookPath("docker")
	if !ok {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, dockerRuntimesProbeTimeout)
	defer cancel()

	var stdoutBuf bytes.Buffer
	//nolint:gosec // G204: dockerBin is resolved via LookPath from the vetted "docker" binary name
	cmd := exec.CommandContext(probeCtx, dockerBin, "info", "--format", "{{json .Runtimes}}")
	cmd.Stdout = &stdoutBuf
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		return false, nil
	}
	return parseDockerRuntimesKataRuntime(stdoutBuf.String()), nil
}

// parseDockerRuntimesKataRuntime reads the JSON object `docker info --format '{{json .Runtimes}}'`
// prints ({"runc":{...},"io.containerd.kata.v2":{...}}) and reports whether any registered runtime
// name mentions Kata. Malformed or empty output degrades to false.
func parseDockerRuntimesKataRuntime(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var runtimes map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &runtimes); err != nil {
		return false
	}
	for name := range runtimes {
		if strings.Contains(strings.ToLower(name), "kata") {
			return true
		}
	}
	return false
}
