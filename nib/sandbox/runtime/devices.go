package runtime

import (
	"fmt"
	"regexp"
	"strings"
)

// allocatedDeviceIDPattern is the charset slice 065 allows for a CDI device ID. Anything else is
// rejected before the ID is spliced into a container argument or an environment value, so an
// unvalidated grant can never be interpreted as extra CLI syntax or an environment escape.
var allocatedDeviceIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)

// envCUDAVisibleDevices and envNVIDIAVisibleDevices are the two variables a host subprocess reads
// to discover accelerators.
const (
	envCUDAVisibleDevices   = "CUDA_VISIBLE_DEVICES"
	envNVIDIAVisibleDevices = "NVIDIA_VISIBLE_DEVICES"
)

// NormalizeAllocatedDevices validates the scheduler's device assignment. The granted IDs are the
// only devices a workload may observe, so a blank, malformed, or duplicated ID is a hard error
// rather than something the runtime silently drops: dropping one ID would shrink the assignment
// below the granted count, and forwarding a malformed one would corrupt the container arguments.
func NormalizeAllocatedDevices(ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	normalized := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for i, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, fmt.Errorf("allocated device %d is blank", i)
		}
		if !allocatedDeviceIDPattern.MatchString(id) {
			return nil, fmt.Errorf("allocated device %q contains characters outside the CDI device-ID charset", id)
		}
		if _, duplicate := seen[id]; duplicate {
			return nil, fmt.Errorf("allocated device %q is assigned more than once", id)
		}
		seen[id] = struct{}{}
		normalized = append(normalized, id)
	}
	return normalized, nil
}

// HostDeviceVisibilityEnv returns the environment entries that pin accelerator visibility for a
// host-executed subprocess. An assigned lease exposes exactly the granted IDs, in allocation
// order; an unassigned lease masks every physical GPU with an empty CUDA_VISIBLE_DEVICES (and
// NVIDIA_VISIBLE_DEVICES=none for tooling that consults it) so a CPU-only workload cannot see
// accelerators it does not own (slice 065 §3.2).
func HostDeviceVisibilityEnv(allocated []string) ([]string, error) {
	ids, err := NormalizeAllocatedDevices(allocated)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []string{envCUDAVisibleDevices + "=", envNVIDIAVisibleDevices + "=none"}, nil
	}
	return []string{envCUDAVisibleDevices + "=" + strings.Join(ids, ",")}, nil
}

// ApplyHostDeviceVisibility pins accelerator visibility over an already-sanitized host base
// environment. The pins REPLACE any inherited value instead of being appended: an inherited
// CUDA_VISIBLE_DEVICES would otherwise leak the whole node device set into a lease that was
// granted a subset of it (or none at all).
func ApplyHostDeviceVisibility(environ []string, allocated []string) ([]string, error) {
	pins, err := HostDeviceVisibilityEnv(allocated)
	if err != nil {
		return nil, err
	}
	pinnedKeys := make(map[string]struct{}, len(pins))
	for _, entry := range pins {
		key, _, _ := strings.Cut(entry, "=")
		pinnedKeys[strings.ToUpper(key)] = struct{}{}
	}
	out := make([]string, 0, len(environ)+len(pins))
	for _, entry := range environ {
		key, _, hasValue := strings.Cut(entry, "=")
		if hasValue {
			if _, overridden := pinnedKeys[strings.ToUpper(key)]; overridden {
				continue
			}
		}
		out = append(out, entry)
	}
	return append(out, pins...), nil
}
