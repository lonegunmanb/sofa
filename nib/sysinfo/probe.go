// Package sysinfo probes host hardware and derives the node attribute dictionary used
// when a worker registers its capacity with the control plane.
package sysinfo

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// runtimeCandidates is the fixed set of container runtimes probed with LookPath.
var runtimeCandidates = []string{"docker", "nerdctl", "podman"}

// HostReader abstracts every host-level read so tests can inject synthetic machines
// without touching the real filesystem or runtime.
type HostReader interface {
	NumCPU() int
	Hostname() (string, error)
	VirtualMemory(ctx context.Context) (uint64, error)
	CPUModel(ctx context.Context) (string, error)
	LookPath(file string) (string, bool)
}

// ProbeOptions configures one host probe.
type ProbeOptions struct {
	// Reader overrides the real host reader. Nil means defaultHostReader.
	Reader HostReader
	// Meta is the pre-validated operator label set, emitted as meta.<key>.
	Meta map[string]string
	// AllowHostSandbox appends "host" to the runtime attribute. Slice 061 owns the flag.
	AllowHostSandbox bool
	// AdvertiseIP overrides automatic host IP detection when non-empty.
	AdvertiseIP string
	// NestedVirtMode overrides the auto-detected cpu.nested_virt capability.
	NestedVirtMode NestedVirtMode
}

// HostInfo is the probed hardware plus its attribute dictionary.
type HostInfo struct {
	TotalMilliCPU    int64
	TotalMemoryBytes uint64
	Attributes       map[string]string
	// Warnings records non-fatal reader failures (hostname, CPU model).
	Warnings []string
}

func (defaultHostReader) NumCPU() int { return runtime.NumCPU() }

func (defaultHostReader) Hostname() (string, error) { return os.Hostname() }

func (defaultHostReader) LookPath(file string) (string, bool) {
	path, err := exec.LookPath(file)
	return path, err == nil
}

// ctxErr reports a canceled or expired caller context before any host read, preserving the
// pre-gopsutil behavior where an already-canceled context never probed the host.
func ctxErr(ctx context.Context, op string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("sysinfo: %s: %w", op, err)
	}
	return nil
}

// Probe collects host capacity and the built-in node attribute dictionary. A failing
// memory reader is returned as a warning error while every readable attribute survives,
// so startup can continue non-fatally without capacity. Probe never panics.
func Probe(ctx context.Context, opts ProbeOptions) (HostInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	reader := opts.Reader
	if reader == nil {
		reader = defaultHostReader{}
	}

	info := HostInfo{Attributes: make(map[string]string)}
	info.Attributes["os"] = runtime.GOOS
	info.Attributes["arch"] = runtime.GOARCH

	collectHostnameAttribute(reader, &info)
	collectIPAttribute(reader, opts, &info)
	collectCPUAttributes(ctx, reader, &info)
	memoryErr := collectMemoryAttributes(ctx, reader, &info)
	vmProbe := probeContainerVM(ctx, reader, &info)
	info.Attributes["cpu.nested_virt"] = resolveNestedVirtAttribute(opts.NestedVirtMode, vmProbe)

	collectRuntimeAttributes(reader, opts, vmProbe, &info)
	collectMetaAttributes(opts.Meta, info.Attributes)
	return info, memoryErr
}

func collectHostnameAttribute(reader HostReader, info *HostInfo) {
	hostname, err := reader.Hostname()
	if err != nil {
		info.Warnings = append(info.Warnings, fmt.Sprintf("hostname: %v", err))
		return
	}
	if h := strings.TrimSpace(hostname); h != "" {
		info.Attributes["hostname"] = h
	}
}

func collectIPAttribute(reader HostReader, opts ProbeOptions, info *HostInfo) {
	if adv := strings.TrimSpace(opts.AdvertiseIP); adv != "" {
		if normalized, err := NormalizeAdvertiseIP(adv); err != nil {
			info.Warnings = append(info.Warnings, fmt.Sprintf("ip: %v", err))
		} else if normalized != "" {
			info.Attributes["ip"] = normalized
		}
		return
	}
	ipReader, ok := reader.(IPReader)
	if !ok {
		return
	}
	ip, err := ipReader.IPAddress()
	if err != nil {
		info.Warnings = append(info.Warnings, fmt.Sprintf("ip: %v", err))
		return
	}
	// Reader output goes through the same canonicalization as an explicit
	// override: attributes["ip"] must never carry a mapped or non-IP value.
	trimmed := strings.TrimSpace(ip)
	if trimmed == "" {
		return
	}
	if normalized, normErr := NormalizeAdvertiseIP(trimmed); normErr != nil {
		info.Warnings = append(info.Warnings, fmt.Sprintf("ip: %v", normErr))
	} else if normalized != "" {
		info.Attributes["ip"] = normalized
	}
}

func collectCPUAttributes(ctx context.Context, reader HostReader, info *HostInfo) {
	cores := reader.NumCPU()
	if cores > 0 {
		info.TotalMilliCPU = int64(cores) * 1000
		info.Attributes["cpu.cores"] = strconv.Itoa(cores)
	} else {
		info.Warnings = append(info.Warnings, "logical cpu count unavailable")
	}

	if model, err := reader.CPUModel(ctx); err != nil {
		info.Warnings = append(info.Warnings, fmt.Sprintf("cpu model: %v", err))
	} else if m := strings.TrimSpace(model); m != "" {
		info.Attributes["cpu.model"] = m
	}
}

func collectMemoryAttributes(ctx context.Context, reader HostReader, info *HostInfo) error {
	totalMemory, err := reader.VirtualMemory(ctx)
	switch {
	case err != nil:
		return fmt.Errorf("sysinfo: probe host memory: %w", err)
	case totalMemory == 0:
		// Zero without an error means the reader could not determine a total. Treat it
		// exactly like a reader failure so memory.total stays omitted and capacity is
		// reported as unavailable instead of zero.
		return fmt.Errorf("sysinfo: probe host memory: reader reported zero total memory")
	default:
		info.TotalMemoryBytes = totalMemory
		info.Attributes["memory.total"] = strconv.FormatUint(totalMemory, 10)
		return nil
	}
}

func probeContainerVM(ctx context.Context, reader HostReader, info *HostInfo) ContainerVMProbe {
	var vmProbe ContainerVMProbe
	if virtReader, ok := reader.(VirtReader); ok {
		probed, vmErr := virtReader.ProbeContainerVM(ctx)
		if vmErr != nil {
			// Virtualization probing is an enhancement: a failure degrades to false and
			// never blocks worker startup.
			info.Warnings = append(info.Warnings, fmt.Sprintf("container vm: %v", vmErr))
		} else {
			vmProbe = probed
		}
	}
	// The Docker daemon's registered runtimes are a second, independent Kata signal: Engine 23+
	// invokes io.containerd.kata.v2 from PATH without any daemon.json entry.
	if dockerReader, ok := reader.(DockerRuntimeReader); ok {
		if registered, dockerErr := dockerReader.DockerKataRuntimeRegistered(ctx); dockerErr != nil {
			info.Warnings = append(info.Warnings, fmt.Sprintf("docker runtimes: %v", dockerErr))
		} else if registered {
			vmProbe.DockerKataRegistered = true
		}
	}
	return vmProbe
}

func collectRuntimeAttributes(reader HostReader, opts ProbeOptions, vmProbe ContainerVMProbe, info *HostInfo) {
	runtimeSet, kataDrivers := detectRuntimes(reader, opts.AllowHostSandbox, vmProbe)
	if len(runtimeSet) > 0 {
		info.Attributes["runtime"] = strings.Join(runtimeSet, ",")
	}
	if len(kataDrivers) > 0 {
		info.Attributes[attrKataDriver] = strings.Join(kataDrivers, ",")
	}
}

func collectMetaAttributes(meta map[string]string, attrs map[string]string) {
	metaKeys := make([]string, 0, len(meta))
	for key := range meta {
		metaKeys = append(metaKeys, key)
	}
	sort.Strings(metaKeys)
	for _, key := range metaKeys {
		attrs["meta."+key] = meta[key]
	}
}

// resolveNestedVirtAttribute applies the operator mode override, or the auto result when the
// reader could not probe the host.
func resolveNestedVirtAttribute(mode NestedVirtMode, probe ContainerVMProbe) string {
	switch mode {
	case NestedVirtTrue:
		return "true"
	case NestedVirtFalse:
		return "false"
	default:
		if probe.Available && probe.HasKVM && probe.NestedVirt {
			return "true"
		}
		return "false"
	}
}

// attrKataDriver is the worker capability attribute listing every CLI that can drive the Kata OCI
// runtime. It mirrors sandboxspec.AttrKataDriver without coupling sysinfo to the sandbox spec.
const attrKataDriver = "kata.driver"

// detectRuntimes returns a sorted, de-duplicated runtime set discovered through LookPath plus the
// Kata CLIs capable of driving an isolated kernel on this host.
//
// Kata is never assumed to be nerdctl-only: Docker Engine 23+ invokes io.containerd.kata.v2 from
// PATH without a daemon.json entry, so a docker CLI combined with the Kata shim and /dev/kvm is an
// equally valid driver, and an explicit daemon.json registration covers the remaining case. A host
// with both CLIs advertises both drivers so the scheduler can match either sandbox.driver value.
func detectRuntimes(reader HostReader, allowHostSandbox bool, vmProbe ContainerVMProbe) (runtimes, kataDrivers []string) {
	found := make([]string, 0, len(runtimeCandidates)+3)
	for _, candidate := range runtimeCandidates {
		if _, ok := reader.LookPath(candidate); ok {
			found = append(found, candidate)
		}
	}
	kataCapable := vmProbe.Available && vmProbe.HasKataShim && vmProbe.HasKVM
	if _, ok := reader.LookPath("nerdctl"); ok && kataCapable {
		kataDrivers = append(kataDrivers, "nerdctl")
	}
	_, hasDockerCLI := reader.LookPath("docker")
	if hasDockerCLI && (kataCapable || vmProbe.DockerKataRegistered) {
		kataDrivers = append(kataDrivers, "docker")
	}
	if len(kataDrivers) > 0 {
		found = append(found, "katacontainer")
	}
	if allowHostSandbox {
		found = append(found, "host")
	}
	sort.Strings(found)
	sort.Strings(kataDrivers)
	return found, kataDrivers
}

var metaKeyPattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

// ParseMeta validates repeated --meta key=value pairs. Keys must be non-empty and match
// ^[a-zA-Z0-9_.-]+$; values may be empty; duplicate keys are last-wins.
func ParseMeta(pairs []string) (map[string]string, error) {
	meta := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			return nil, fmt.Errorf("sysinfo: invalid --meta %q: want key=value", pair)
		}
		if key == "" {
			return nil, fmt.Errorf("sysinfo: invalid --meta %q: key must not be empty", pair)
		}
		if !metaKeyPattern.MatchString(key) {
			return nil, fmt.Errorf("sysinfo: invalid --meta key %q: only letters, digits, '.', '_' and '-' are allowed", key)
		}
		meta[key] = value
	}
	return meta, nil
}
