package sysinfo

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/lonegunmanb/sofa/nib/sched"
)

const (
	appleSystemProfiler = "system_profiler"
	appleSysctl         = "sysctl"
	appleGPUInstanceID  = "apple-gpu-0"
)

// ProbeAppleGPU reports exactly one apple/gpu group on Apple Silicon when host sandbox is
// allowed. Any missing tool, failing command, or unparsable model degrades to nil, nil so no
// device is ever fabricated.
func ProbeAppleGPU(ctx context.Context, opts GPUProbeOptions) ([]sched.NodeDeviceGroup, error) {
	if opts.goos() != "darwin" || opts.goarch() != "arm64" || !opts.AllowHostSandbox {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runner := opts.runner()
	if _, ok := runner.LookPath(appleSystemProfiler); !ok {
		return nil, nil
	}
	if _, ok := runner.LookPath(appleSysctl); !ok {
		return nil, nil
	}

	profileOut, err := runner.CombinedOutput(ctx, appleSystemProfiler, "SPDisplaysDataType", "-json")
	if err != nil {
		return nil, nil //nolint:nilerr // a failed probe intentionally degrades to no devices, never a fabricated one
	}
	model, ok := parseAppleGPUModel(profileOut)
	if !ok {
		return nil, nil
	}

	memOut, err := runner.CombinedOutput(ctx, appleSysctl, "-n", "hw.memsize")
	if err != nil {
		return nil, nil //nolint:nilerr // a failed probe intentionally degrades to no devices, never a fabricated one
	}
	memoryBytes, ok := parseAppleMemoryBytes(memOut)
	if !ok {
		return nil, nil
	}

	return []sched.NodeDeviceGroup{
		{
			Vendor: "apple",
			Type:   "gpu",
			Model:  model,
			Attributes: map[string]string{
				"memory": strconv.FormatUint(memoryBytes, 10),
				"is_mig": "false",
			},
			Instances: []sched.DeviceInstance{
				{ID: appleGPUInstanceID, Healthy: true},
			},
		},
	}, nil
}

func parseAppleGPUModel(out []byte) (string, bool) {
	var doc struct {
		Displays []struct {
			Model string `json:"sppci_model"`
		} `json:"SPDisplaysDataType"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return "", false
	}
	for _, display := range doc.Displays {
		if model := strings.TrimSpace(display.Model); model != "" {
			return model, true
		}
	}
	return "", false
}

func parseAppleMemoryBytes(out []byte) (uint64, bool) {
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return 0, false
	}
	n, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil || n == 0 {
		return 0, false
	}
	return n, true
}
