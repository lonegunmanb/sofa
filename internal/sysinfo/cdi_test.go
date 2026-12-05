package sysinfo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cdiMissingSpecMessage is the operator-facing remediation text required verbatim by the
// blueprint. It is duplicated here so the test fails if the wording drifts.
const cdiMissingSpecMessage = `NVIDIA GPU detected on host, but container CDI specification for "nvidia.com/gpu" was not found in /etc/cdi or /var/run/cdi; generate it with "sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml" or pass --disable-gpu to start as a CPU-only worker`

const cdiNVIDIASpecYAML = `cdiVersion: 0.5.0
kind: nvidia.com/gpu
devices:
  - name: "0"
    containerEdits:
      env:
        - NVIDIA_VISIBLE_DEVICES=0
  - name: "1"
    containerEdits:
      env:
        - NVIDIA_VISIBLE_DEVICES=1
`

func cdiTestNVIDIADevices() []wontonsched.NodeDeviceGroup {
	return []wontonsched.NodeDeviceGroup{{
		Vendor:     "nvidia",
		Type:       "gpu",
		Model:      "NVIDIA L4",
		Attributes: map[string]string{"memory": "25757220864", "is_mig": "false"},
		Instances: []wontonsched.DeviceInstance{
			{ID: "GPU-11111111-1111-1111-1111-111111111111"},
		},
	}}
}

func cdiTestAppleDevices() []wontonsched.NodeDeviceGroup {
	return []wontonsched.NodeDeviceGroup{{
		Vendor:     "apple",
		Type:       "gpu",
		Model:      "Apple M3 Max",
		Attributes: map[string]string{"memory": "38654705664", "is_mig": "false"},
		Instances:  []wontonsched.DeviceInstance{{ID: "apple-gpu-0"}},
	}}
}

func writeCDIFile(t *testing.T, dir, name, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
}

func TestEnsureNVIDIACDIAcceptsGeneratedSpec(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"nvidia.yaml", "nvidia.yml"} {
		name := name
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeCDIFile(t, dir, name, cdiNVIDIASpecYAML)

			require.NoError(t, EnsureNVIDIACDI(CDIOptions{
				SearchDirs: []string{dir},
				Devices:    cdiTestNVIDIADevices(),
			}))
		})
	}
}

func TestEnsureNVIDIACDIAcceptsJSONSpec(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"lowercase-devices": `{"cdiVersion":"0.5.0","kind":"nvidia.com/gpu","devices":[{"name":"0"}]}`,
		// PascalCase `Devices` is the shape emitted by some generators; the kind is still
		// required because the CDI specification mandates it for a usable spec.
		"pascal-case-devices": `{"cdiVersion":"0.5.0","kind":"nvidia.com/gpu","Devices":[{"Name":"0"}]}`,
	} {
		name, body := name, body
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeCDIFile(t, dir, "nvidia.json", body)
			require.NoError(t, EnsureNVIDIACDI(CDIOptions{SearchDirs: []string{dir}, Devices: cdiTestNVIDIADevices()}))
		})
	}
}

// TestEnsureNVIDIACDIFollowsSymlinkedSpec guards the /var/run/cdi case: the directory itself
// holds a symlink whose target is the real generated spec, so file classification must resolve
// the link target instead of rejecting the entry as non-regular.
func TestEnsureNVIDIACDIFollowsSymlinkedSpec(t *testing.T) {
	t.Parallel()

	targetDir := t.TempDir()
	writeCDIFile(t, targetDir, "nvidia.yaml", cdiNVIDIASpecYAML)

	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(targetDir, "nvidia.yaml"), filepath.Join(dir, "nvidia.yaml")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	require.NoError(t, EnsureNVIDIACDI(CDIOptions{SearchDirs: []string{dir}, Devices: cdiTestNVIDIADevices()}))
}

func TestEnsureNVIDIACDIFailsWhenSpecMissing(t *testing.T) {
	t.Parallel()

	cases := map[string]func(t *testing.T) []string{
		"missing-dir": func(t *testing.T) []string {
			return []string{filepath.Join(t.TempDir(), "does-not-exist")}
		},
		"empty-dir": func(t *testing.T) []string {
			return []string{t.TempDir()}
		},
		"empty-devices": func(t *testing.T) []string {
			dir := t.TempDir()
			writeCDIFile(t, dir, "nvidia.yaml", "cdiVersion: 0.5.0\nkind: nvidia.com/gpu\ndevices: []\n")
			return []string{dir}
		},
		"other-vendor-only": func(t *testing.T) []string {
			dir := t.TempDir()
			writeCDIFile(t, dir, "amd.yaml", "cdiVersion: 0.5.0\nkind: amd.com/gpu\ndevices:\n  - name: \"0\"\n")
			writeCDIFile(t, dir, "amd.json", `{"kind":"amd.com/gpu","devices":[{"name":"0"}]}`)
			return []string{dir}
		},
		// A CDI spec without a top-level kind is not a spec a runtime can resolve, so a
		// kind-less document must never satisfy the NVIDIA requirement.
		"yaml-without-kind": func(t *testing.T) []string {
			dir := t.TempDir()
			writeCDIFile(t, dir, "nvidia.yaml", "cdiVersion: 0.5.0\ndevices:\n  - name: \"0\"\n")
			return []string{dir}
		},
		"json-without-kind": func(t *testing.T) []string {
			dir := t.TempDir()
			writeCDIFile(t, dir, "devices.json", `{"Devices":[{"Name":"0"}]}`)
			return []string{dir}
		},
		// A mapping under `devices` is not a device list, even though it is non-empty.
		"yaml-devices-mapping": func(t *testing.T) []string {
			dir := t.TempDir()
			writeCDIFile(t, dir, "nvidia.yaml", "cdiVersion: 0.5.0\nkind: nvidia.com/gpu\ndevices:\n  foo: bar\n")
			return []string{dir}
		},
		"json-devices-mapping": func(t *testing.T) []string {
			dir := t.TempDir()
			writeCDIFile(t, dir, "nvidia.json", `{"kind":"nvidia.com/gpu","devices":{"foo":"bar"}}`)
			return []string{dir}
		},
		"yaml-devices-scalar": func(t *testing.T) []string {
			dir := t.TempDir()
			writeCDIFile(t, dir, "nvidia.yaml", "cdiVersion: 0.5.0\nkind: nvidia.com/gpu\ndevices: nope\n")
			return []string{dir}
		},
		// A runtime resolves the CDI kind literally, so a differently cased or padded kind
		// registers no "nvidia.com/gpu" namespace and must not satisfy the gate.
		"yaml-upper-case-kind": func(t *testing.T) []string {
			dir := t.TempDir()
			writeCDIFile(t, dir, "nvidia.yaml", "cdiVersion: 0.5.0\nkind: NVIDIA.COM/GPU\ndevices:\n  - name: \"0\"\n")
			return []string{dir}
		},
		"yaml-padded-kind": func(t *testing.T) []string {
			dir := t.TempDir()
			writeCDIFile(t, dir, "nvidia.yaml", "cdiVersion: 0.5.0\nkind: \"  nvidia.com/gpu  \"\ndevices:\n  - name: \"0\"\n")
			return []string{dir}
		},
		"json-upper-case-kind": func(t *testing.T) []string {
			dir := t.TempDir()
			writeCDIFile(t, dir, "nvidia.json", `{"kind":"NVIDIA.COM/GPU","devices":[{"name":"0"}]}`)
			return []string{dir}
		},
		"json-padded-kind": func(t *testing.T) []string {
			dir := t.TempDir()
			writeCDIFile(t, dir, "nvidia.json", `{"kind":"  nvidia.com/gpu  ","devices":[{"name":"0"}]}`)
			return []string{dir}
		},
		"undecodable": func(t *testing.T) []string {
			dir := t.TempDir()
			writeCDIFile(t, dir, "broken.yaml", "kind: [unterminated\n")
			return []string{dir}
		},
		"only-irrelevant-extensions": func(t *testing.T) []string {
			dir := t.TempDir()
			writeCDIFile(t, dir, "nvidia.txt", cdiNVIDIASpecYAML)
			return []string{dir}
		},
	}

	for name, dirs := range cases {
		dirs := dirs
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := EnsureNVIDIACDI(CDIOptions{SearchDirs: dirs(t), Devices: cdiTestNVIDIADevices()})
			require.Error(t, err)
			assert.Equal(t, cdiMissingSpecMessage, err.Error())
		})
	}
}

func TestEnsureNVIDIACDISkipsWhenNoNVIDIAGPU(t *testing.T) {
	t.Parallel()

	missing := []string{filepath.Join(t.TempDir(), "nope")}
	cases := map[string][]wontonsched.NodeDeviceGroup{
		"cpu-only":  nil,
		"apple-gpu": cdiTestAppleDevices(),
		"nvidia-zero-instances": {
			{Vendor: "nvidia", Type: "gpu", Model: "NVIDIA L4", Attributes: map[string]string{"memory": "1"}},
		},
		"other-vendor": {
			{Vendor: "amd", Type: "gpu", Model: "MI300", Instances: []wontonsched.DeviceInstance{{ID: "amd-0"}}},
		},
	}

	for name, devices := range cases {
		devices := devices
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.NoError(t, EnsureNVIDIACDI(CDIOptions{SearchDirs: missing, Devices: devices}))
		})
	}
}

func TestDisableGPUSkipsValidationAndClearsDevices(t *testing.T) {
	t.Parallel()

	opts := CDIOptions{
		SearchDirs: []string{filepath.Join(t.TempDir(), "nope")},
		Devices:    cdiTestNVIDIADevices(),
		DisableGPU: true,
	}
	require.NoError(t, EnsureNVIDIACDI(opts))
	assert.Empty(t, opts.ReportDevices())

	enabled := CDIOptions{Devices: cdiTestNVIDIADevices()}
	assert.Equal(t, cdiTestNVIDIADevices(), enabled.ReportDevices())
}

func TestDefaultCDISearchDirs(t *testing.T) {
	t.Parallel()

	assert.Equal(t, []string{"/etc/cdi", "/var/run/cdi"}, DefaultCDISearchDirs)
}

func TestHasContainerRuntime(t *testing.T) {
	t.Parallel()

	for _, runtimeName := range []string{"docker", "nerdctl", "podman", "PODMAN"} {
		assert.True(t, HasContainerRuntime(map[string]string{"runtime": runtimeName}), runtimeName)
	}
	for _, attrs := range []map[string]string{
		nil,
		{},
		{"runtime": ""},
		{"runtime": "host"},
		{"runtime": "containerd"},
	} {
		assert.False(t, HasContainerRuntime(attrs), "%v", attrs)
	}
}

func TestEnsureNVIDIACDIIgnoresDirectories(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "nested.yaml"), 0o755))
	err := EnsureNVIDIACDI(CDIOptions{SearchDirs: []string{dir}, Devices: cdiTestNVIDIADevices()})
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), `"nvidia.com/gpu"`))
}

func TestHasContainerRuntimeMatchesJoinedProbeAttribute(t *testing.T) {
	t.Parallel()

	assert.True(t, HasContainerRuntime(map[string]string{"runtime": "docker,podman"}))
	assert.True(t, HasContainerRuntime(map[string]string{"runtime": "host,nerdctl"}))
	assert.False(t, HasContainerRuntime(map[string]string{"runtime": "host"}))
	assert.False(t, HasContainerRuntime(map[string]string{"runtime": "host,containerd"}))
}
