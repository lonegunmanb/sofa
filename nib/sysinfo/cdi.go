package sysinfo

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/lonegunmanb/sofa/nib/sched"

	"gopkg.in/yaml.v3"
)

// NVIDIACDIKind is the CDI kind registered by `nvidia-ctk cdi generate`.
//
// A host that reports NVIDIA GPUs can only hand them to a container when the runtime is given a
// CDI specification for this kind. EnsureNVIDIACDI is the startup self-check for that
// prerequisite; it is pure file I/O (no os/exec, no CGo) and never mutates the probed devices.
const NVIDIACDIKind = "nvidia.com/gpu"

// DefaultCDISearchDirs are the vendor-agnostic CDI spec directories scanned at startup.
var DefaultCDISearchDirs = []string{"/etc/cdi", "/var/run/cdi"}

// cdiMissingNVIDIAGPUError is the operator-facing remediation text. It must stay verbatim:
// operators (and the CLI tests) match on the `nvidia-ctk` command and the `--disable-gpu`
// escape hatch.
const cdiMissingNVIDIAGPUError = `NVIDIA GPU detected on host, but container CDI specification for "nvidia.com/gpu" was not found in /etc/cdi or /var/run/cdi; generate it with "sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml" or pass --disable-gpu to start as a CPU-only worker`

// CDIOptions describes one startup CDI validation.
type CDIOptions struct {
	// SearchDirs overrides the CDI spec directories. Empty falls back to DefaultCDISearchDirs.
	SearchDirs []string
	// Devices is the probed host device list (slice 063). Validation is skipped when it
	// carries no allocatable NVIDIA GPU.
	Devices []sched.NodeDeviceGroup
	// DisableGPU turns the node into a CPU-only node: no probing, no validation, no devices.
	DisableGPU bool
}

// ReportDevices returns the devices this node should report. `--disable-gpu` reports none.
func (o CDIOptions) ReportDevices() []sched.NodeDeviceGroup {
	if o.DisableGPU {
		return nil
	}
	return o.Devices
}

// EnsureNVIDIACDI verifies that a CDI specification exposing "nvidia.com/gpu" exists whenever
// the host advertises an NVIDIA GPU. It returns nil for CPU-only hosts, GPU-only-Apple hosts,
// and disabled GPUs, so a plain machine never fails to start.
func EnsureNVIDIACDI(opts CDIOptions) error {
	if opts.DisableGPU || !hasAllocatableNVIDIAGPU(opts.Devices) {
		return nil
	}
	dirs := opts.SearchDirs
	if len(dirs) == 0 {
		dirs = DefaultCDISearchDirs
	}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if cdiDirHasNVIDIADevices(dir) {
			return nil
		}
	}
	return errors.New(cdiMissingNVIDIAGPUError)
}

// HasContainerRuntime reports whether the probe found a container runtime. The `host`
// pseudo-runtime runs the agent directly on the host and needs no CDI specification.
func HasContainerRuntime(attributes map[string]string) bool {
	// Probe joins every detected candidate with ",", so a host with both podman and docker
	// reports "docker,podman".
	for _, candidate := range strings.Split(attributes["runtime"], ",") {
		switch strings.ToLower(strings.TrimSpace(candidate)) {
		case "docker", "katacontainer", "nerdctl", "podman":
			return true
		}
	}
	return false
}

func hasAllocatableNVIDIAGPU(devices []sched.NodeDeviceGroup) bool {
	for _, group := range devices {
		if !strings.EqualFold(strings.TrimSpace(group.Vendor), "nvidia") {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(group.Type), "gpu") {
			continue
		}
		if len(group.Instances) > 0 {
			return true
		}
	}
	return false
}

// cdiDirHasNVIDIADevices reports whether dir holds at least one usable NVIDIA CDI spec.
// Missing/unreadable directories and unusable files simply do not contribute.
func cdiDirHasNVIDIADevices(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		switch strings.ToLower(filepath.Ext(entry.Name())) {
		case ".yaml", ".yml", ".json":
		default:
			continue
		}
		// Classify by the resolved mode, not by os.ReadDir's DirEntry: a FIFO or socket named
		// `*.yaml` would block os.ReadFile until a writer appears, and startup must never hang
		// on a non-regular entry. os.Stat follows symlinks, so `/var/run/cdi` links to the real
		// generated spec still count.
		info, statErr := os.Stat(path)
		if statErr != nil || !info.Mode().IsRegular() {
			continue
		}
		if cdiSpecFileHasNVIDIADevices(path, strings.EqualFold(filepath.Ext(entry.Name()), ".json")) {
			return true
		}
	}
	return false
}

func cdiSpecFileHasNVIDIADevices(path string, isJSON bool) bool {
	//nolint:gosec // G304: path is enumerated from the configured CDI search directory; symlinks are intentionally followed
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	doc := map[string]any{}
	if isJSON {
		if err := json.Unmarshal(data, &doc); err != nil {
			return false
		}
	} else if err := yaml.Unmarshal(data, &doc); err != nil {
		return false
	}
	return cdiDocumentHasNVIDIADevices(doc)
}

// cdiDocumentHasNVIDIADevices accepts a document only when it names the NVIDIA CDI kind and
// resolves a real, non-empty device list. A CDI spec without a top-level `kind` cannot be
// addressed by a runtime (`--device nvidia.com/gpu=...`), a mapping or scalar under `devices` is
// not a device list, and the kind itself is resolved literally by the runtime — a differently
// cased or whitespace-padded value registers no `nvidia.com/gpu` namespace — so all of them are
// rejected.
func cdiDocumentHasNVIDIADevices(doc map[string]any) bool {
	kind, ok := lookupCDIKey(doc, "kind")
	if !ok || cdiString(kind) != NVIDIACDIKind {
		return false
	}
	devices, ok := lookupCDIKey(doc, "devices")
	if !ok {
		return false
	}
	return cdiDeviceListLen(devices) > 0
}

func lookupCDIKey(doc map[string]any, key string) (any, bool) {
	for _, candidate := range []string{key, strings.ToUpper(key[:1]) + key[1:]} {
		if value, ok := doc[candidate]; ok {
			return value, true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(doc)) {
		if strings.EqualFold(name, key) {
			return doc[name], true
		}
	}
	return nil, false
}

func cdiString(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

// cdiDeviceListLen counts the entries of a decoded device list. Only a sequence is a device
// list; a mapping or a scalar counts as empty so a `devices: {foo: bar}` document can never
// pass as a usable spec.
func cdiDeviceListLen(value any) int {
	if value == nil {
		return 0
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		return rv.Len()
	default:
		return 0
	}
}
