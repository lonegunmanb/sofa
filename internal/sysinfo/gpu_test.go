package sysinfo

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nvidia-smi / Apple tool argument signatures used by the fake runner.
const (
	nvidiaQuerySig     = "nvidia-smi --query-gpu=index,uuid,name,memory.total,mig.mode.current --format=csv,noheader,nounits"
	nvidiaListSig      = "nvidia-smi -L"
	systemProfilerSig  = "system_profiler SPDisplaysDataType -json"
	sysctlMemSizeSig   = "sysctl -n hw.memsize"
	nvidiaBinary       = "nvidia-smi"
	systemProfilerBins = "system_profiler"
	sysctlBinary       = "sysctl"
)

// fakeGPUCommandRunner is a canned-output GPUCommandRunner so unit tests never spawn a
// real process and never require a GPU.
type fakeGPUCommandRunner struct {
	mu        sync.Mutex
	available map[string]bool
	outputs   map[string][]byte
	errs      map[string]error
	calls     []string
}

func newFakeGPUCommandRunner() *fakeGPUCommandRunner {
	return &fakeGPUCommandRunner{
		available: map[string]bool{},
		outputs:   map[string][]byte{},
		errs:      map[string]error{},
	}
}

func (f *fakeGPUCommandRunner) LookPath(file string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "lookpath:"+file)
	if f.available[file] {
		return "/usr/bin/" + file, true
	}
	return "", false
}

func (f *fakeGPUCommandRunner) CombinedOutput(_ context.Context, name string, args ...string) ([]byte, error) {
	sig := name
	if len(args) > 0 {
		sig += " " + strings.Join(args, " ")
	}
	f.mu.Lock()
	f.calls = append(f.calls, sig)
	f.mu.Unlock()
	if err := f.errs[sig]; err != nil {
		return f.outputs[sig], err
	}
	out, ok := f.outputs[sig]
	if !ok {
		return nil, fmt.Errorf("fakeGPUCommandRunner: unexpected command %q", sig)
	}
	return out, nil
}

func (f *fakeGPUCommandRunner) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeGPUCommandRunner) calledContains(substr string) bool {
	for _, call := range f.Calls() {
		if strings.Contains(call, substr) {
			return true
		}
	}
	return false
}

func TestProbeNVIDIAHomogeneousCardsAggregate(t *testing.T) {
	t.Parallel()

	runner := newFakeGPUCommandRunner()
	runner.available[nvidiaBinary] = true
	runner.outputs[nvidiaQuerySig] = []byte(
		"0, GPU-11111111-1111-1111-1111-111111111111, NVIDIA GeForce RTX 4090, 24564, Disabled\n" +
			"1, GPU-22222222-2222-2222-2222-222222222222, NVIDIA GeForce RTX 4090, 24564, Disabled\n",
	)

	groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{Runner: runner, GOOS: "linux"})
	require.NoError(t, err)
	require.Len(t, groups, 1)

	group := groups[0]
	assert.Equal(t, "nvidia", group.Vendor)
	assert.Equal(t, "gpu", group.Type)
	assert.Equal(t, "NVIDIA GeForce RTX 4090", group.Model)
	assert.Equal(t, "25757220864", group.Attributes["memory"])
	assert.Equal(t, "false", group.Attributes["is_mig"])
	require.Len(t, group.Instances, 2)
	assert.Equal(t, "GPU-11111111-1111-1111-1111-111111111111", group.Instances[0].ID)
	assert.Equal(t, "GPU-22222222-2222-2222-2222-222222222222", group.Instances[1].ID)
	assert.True(t, group.Instances[0].Healthy)
	assert.True(t, group.Instances[1].Healthy)
}

func TestProbeNVIDIAHeterogeneousCardsSplit(t *testing.T) {
	t.Parallel()

	runner := newFakeGPUCommandRunner()
	runner.available[nvidiaBinary] = true
	runner.outputs[nvidiaQuerySig] = []byte(
		"0, GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa, NVIDIA A100-SXM4-80GB, 81920, Disabled\n" +
			"1, GPU-bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb, NVIDIA L4, 23034, Disabled\n",
	)

	groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{Runner: runner, GOOS: "linux"})
	require.NoError(t, err)
	require.Len(t, groups, 2)

	assert.Equal(t, "NVIDIA A100-SXM4-80GB", groups[0].Model)
	assert.Equal(t, "NVIDIA L4", groups[1].Model)
	assert.Equal(t, int64(81920)*1024*1024, mustParseInt(t, groups[0].Attributes["memory"]))
	assert.Equal(t, int64(23034)*1024*1024, mustParseInt(t, groups[1].Attributes["memory"]))
	require.Len(t, groups[0].Instances, 1)
	require.Len(t, groups[1].Instances, 1)
	assert.NotEqual(t, groups[0].Instances[0].ID, groups[1].Instances[0].ID)
}

func TestProbeNVIDIAMIGInstancesReplaceParent(t *testing.T) {
	t.Parallel()

	const parentID = "GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	runner := newFakeGPUCommandRunner()
	runner.available[nvidiaBinary] = true
	runner.outputs[nvidiaQuerySig] = []byte(
		"0, " + parentID + ", NVIDIA A100-SXM4-80GB, 81920, Enabled\n",
	)
	runner.outputs[nvidiaListSig] = []byte(
		"GPU 0: NVIDIA A100-SXM4-80GB (UUID: " + parentID + ")\n" +
			"  MIG 1g.10gb     Device  0: (UUID: MIG-11111111-1111-1111-1111-111111111111)\n" +
			"  MIG 1g.10gb     Device  1: (UUID: MIG-22222222-2222-2222-2222-222222222222)\n" +
			"  MIG 1g.10gb     Device  2: (UUID: MIG-33333333-3333-3333-3333-333333333333)\n" +
			"  MIG 3g.40gb     Device  3: (UUID: MIG-44444444-4444-4444-4444-444444444444)\n",
	)

	groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{Runner: runner, GOOS: "linux"})
	require.NoError(t, err)

	// The blueprint's 3 x 1g.10gb + 1 x 3g.40gb layout must produce exactly two profile groups
	// in first-seen order, with the exact ordered UUID-to-memory mapping.
	require.Len(t, groups, 2, "MIG children aggregate by (model, profile memory, is_mig)")
	for _, group := range groups {
		assert.Equal(t, "nvidia", group.Vendor)
		assert.Equal(t, "gpu", group.Type)
		assert.Equal(t, "true", group.Attributes["is_mig"])
		assert.Equal(t, "NVIDIA A100-SXM4-80GB", group.Model)
	}

	tenGiB := groups[0]
	assert.Equal(t, "10737418240", tenGiB.Attributes["memory"], "1g.10gb must convert to 10 GiB")
	require.Len(t, tenGiB.Instances, 3)
	assert.Equal(t, []string{
		"MIG-11111111-1111-1111-1111-111111111111",
		"MIG-22222222-2222-2222-2222-222222222222",
		"MIG-33333333-3333-3333-3333-333333333333",
	}, []string{
		tenGiB.Instances[0].ID,
		tenGiB.Instances[1].ID,
		tenGiB.Instances[2].ID,
	}, "instances keep first-seen order and exact UUIDs")

	fortyGiB := groups[1]
	assert.Equal(t, "42949672960", fortyGiB.Attributes["memory"], "3g.40gb must convert to 40 GiB")
	require.Len(t, fortyGiB.Instances, 1)
	assert.Equal(t, "MIG-44444444-4444-4444-4444-444444444444", fortyGiB.Instances[0].ID)

	for _, group := range groups {
		for _, inst := range group.Instances {
			assert.True(t, inst.Healthy)
			assert.NotEqual(t, parentID, inst.ID, "MIG-enabled parent must never be a device instance")
		}
	}
}

func TestProbeNVIDIAIgnoredGPUIDs(t *testing.T) {
	t.Parallel()

	t.Run("whole non-MIG card", func(t *testing.T) {
		t.Parallel()
		runner := newFakeGPUCommandRunner()
		runner.available[nvidiaBinary] = true
		runner.outputs[nvidiaQuerySig] = []byte(
			"0, GPU-11111111-1111-1111-1111-111111111111, NVIDIA GeForce RTX 4090, 24564, Disabled\n" +
				"1, GPU-22222222-2222-2222-2222-222222222222, NVIDIA GeForce RTX 4090, 24564, Disabled\n",
		)
		groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{
			Runner:        runner,
			GOOS:          "linux",
			IgnoredGPUIDs: []string{"  gpu-11111111-1111-1111-1111-111111111111  "},
		})
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Instances, 1)
		assert.Equal(t, "GPU-22222222-2222-2222-2222-222222222222", groups[0].Instances[0].ID)
	})

	t.Run("single MIG uuid", func(t *testing.T) {
		t.Parallel()
		runner := migRunner()
		groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{
			Runner:        runner,
			GOOS:          "linux",
			IgnoredGPUIDs: []string{"MIG-11111111-1111-1111-1111-111111111111"},
		})
		require.NoError(t, err)
		assert.Equal(t, 3, countInstances(groups))
		for _, group := range groups {
			for _, inst := range group.Instances {
				assert.NotEqual(t, "MIG-11111111-1111-1111-1111-111111111111", inst.ID)
			}
		}
	})

	t.Run("MIG-enabled parent cascades", func(t *testing.T) {
		t.Parallel()
		runner := migRunner()
		groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{
			Runner:        runner,
			GOOS:          "linux",
			IgnoredGPUIDs: []string{"GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"},
		})
		require.NoError(t, err)
		assert.Empty(t, groups, "ignoring a MIG parent must drop every child")
	})
}

func migRunner() *fakeGPUCommandRunner {
	const parentID = "GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	runner := newFakeGPUCommandRunner()
	runner.available[nvidiaBinary] = true
	runner.outputs[nvidiaQuerySig] = []byte(
		"0, " + parentID + ", NVIDIA A100-SXM4-80GB, 81920, Enabled\n",
	)
	runner.outputs[nvidiaListSig] = []byte(
		"GPU 0: NVIDIA A100-SXM4-80GB (UUID: " + parentID + ")\n" +
			"  MIG 1g.10gb     Device  0: (UUID: MIG-11111111-1111-1111-1111-111111111111)\n" +
			"  MIG 1g.10gb     Device  1: (UUID: MIG-22222222-2222-2222-2222-222222222222)\n" +
			"  MIG 1g.10gb     Device  2: (UUID: MIG-33333333-3333-3333-3333-333333333333)\n" +
			"  MIG 3g.40gb     Device  3: (UUID: MIG-44444444-4444-4444-4444-444444444444)\n",
	)
	return runner
}

func TestProbeNVIDIAUnhealthyCardRetained(t *testing.T) {
	t.Parallel()

	const (
		unknownID = "GPU-11111111-1111-1111-1111-111111111111"
		errID     = "GPU-22222222-2222-2222-2222-222222222222"
	)
	runner := newFakeGPUCommandRunner()
	runner.available[nvidiaBinary] = true
	runner.outputs[nvidiaQuerySig] = []byte(
		"0, " + unknownID + ", Unknown Error, 24564, Disabled\n" +
			"1, " + errID + ", NVIDIA L4, ERR!, Disabled\n",
	)

	groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{Runner: runner, GOOS: "linux"})
	require.NoError(t, err)

	byID := map[string]struct {
		healthy bool
		desc    string
	}{}
	for _, group := range groups {
		for _, inst := range group.Instances {
			byID[inst.ID] = struct {
				healthy bool
				desc    string
			}{inst.Healthy, inst.HealthDesc}
		}
	}
	require.Contains(t, byID, unknownID)
	require.Contains(t, byID, errID)
	assert.False(t, byID[unknownID].healthy)
	assert.Equal(t, "Unknown Error", byID[unknownID].desc)
	assert.False(t, byID[errID].healthy)
	assert.Equal(t, "ERR!", byID[errID].desc)
}

func TestProbeNVIDIASilentWhenToolMissing(t *testing.T) {
	t.Parallel()

	runner := newFakeGPUCommandRunner()
	groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{Runner: runner, GOOS: "linux"})
	require.NoError(t, err)
	assert.Empty(t, groups)
	assert.False(t, runner.calledContains(nvidiaQuerySig))
}

func TestProbeAppleGPUOnlyWhenHostSandboxOnDarwinArm64(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		goos   string
		goarch string
		allow  bool
		want   bool
	}{
		{name: "darwin arm64 host sandbox on", goos: "darwin", goarch: "arm64", allow: true, want: true},
		{name: "darwin arm64 host sandbox off", goos: "darwin", goarch: "arm64", allow: false, want: false},
		{name: "darwin amd64 host sandbox on", goos: "darwin", goarch: "amd64", allow: true, want: false},
		{name: "linux arm64 host sandbox on", goos: "linux", goarch: "arm64", allow: true, want: false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runner := appleRunner()
			groups, err := ProbeAppleGPU(context.Background(), GPUProbeOptions{
				Runner:           runner,
				GOOS:             tc.goos,
				GOARCH:           tc.goarch,
				AllowHostSandbox: tc.allow,
			})
			require.NoError(t, err)
			if !tc.want {
				assert.Empty(t, groups)
				return
			}
			require.Len(t, groups, 1)
			group := groups[0]
			assert.Equal(t, "apple", group.Vendor)
			assert.Equal(t, "gpu", group.Type)
			assert.Equal(t, "Apple M4 Max", group.Model)
			assert.Equal(t, "137438953472", group.Attributes["memory"])
			assert.Equal(t, "false", group.Attributes["is_mig"])
			require.Len(t, group.Instances, 1)
			assert.Equal(t, "apple-gpu-0", group.Instances[0].ID)
			assert.True(t, group.Instances[0].Healthy)
		})
	}
}

func appleRunner() *fakeGPUCommandRunner {
	runner := newFakeGPUCommandRunner()
	runner.available[systemProfilerBins] = true
	runner.available[sysctlBinary] = true
	runner.outputs[systemProfilerSig] = []byte(`{"SPDisplaysDataType":[{"sppci_model":"Apple M4 Max"}]}`)
	runner.outputs[sysctlMemSizeSig] = []byte("137438953472\n")
	return runner
}

func TestProbeGPUsDispatchByPlatform(t *testing.T) {
	t.Parallel()

	t.Run("darwin never probes NVIDIA", func(t *testing.T) {
		t.Parallel()
		runner := appleRunner()
		groups, err := ProbeGPUs(context.Background(), GPUProbeOptions{
			Runner: runner, GOOS: "darwin", GOARCH: "arm64", AllowHostSandbox: true,
		})
		require.NoError(t, err)
		assert.Len(t, groups, 1)
		assert.False(t, runner.calledContains(nvidiaBinary), "darwin must not invoke nvidia-smi")
	})

	t.Run("linux never probes Apple", func(t *testing.T) {
		t.Parallel()
		runner := newFakeGPUCommandRunner()
		groups, err := ProbeGPUs(context.Background(), GPUProbeOptions{Runner: runner, GOOS: "linux", GOARCH: "arm64"})
		require.NoError(t, err)
		assert.Empty(t, groups)
		assert.False(t, runner.calledContains(systemProfilerBins), "linux must not invoke system_profiler")
	})

	t.Run("windows treats nvidia-smi as the gate", func(t *testing.T) {
		t.Parallel()
		runner := newFakeGPUCommandRunner()
		runner.available[nvidiaBinary] = true
		runner.outputs[nvidiaQuerySig] = []byte(
			"0, GPU-11111111-1111-1111-1111-111111111111, NVIDIA GeForce RTX 4090, 24564, Disabled\n",
		)
		groups, err := ProbeGPUs(context.Background(), GPUProbeOptions{Runner: runner, GOOS: "windows"})
		require.NoError(t, err)
		require.Len(t, groups, 1)
		assert.True(t, runner.calledContains(nvidiaQuerySig))
	})
}

func countInstances(groups []wontonsched.NodeDeviceGroup) int {
	total := 0
	for _, group := range groups {
		total += len(group.Instances)
	}
	return total
}

func mustParseInt(t *testing.T, raw string) int64 {
	t.Helper()
	value, err := strconv.ParseInt(raw, 10, 64)
	require.NoError(t, err)
	return value
}

// A partially failing `--query-gpu` still prints the rows nvidia-smi managed to read. The
// frozen contract requires those parsed groups to survive next to the degradation error.
func TestProbeNVIDIAPartialQueryFailurePreservesGroups(t *testing.T) {
	t.Parallel()

	runner := newFakeGPUCommandRunner()
	runner.available[nvidiaBinary] = true
	runner.outputs[nvidiaQuerySig] = []byte(
		"0, GPU-11111111-1111-1111-1111-111111111111, NVIDIA GeForce RTX 4090, 24564, Disabled\n",
	)
	runner.errs[nvidiaQuerySig] = errors.New("nvidia-smi: retrying after Xid 79")

	groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{Runner: runner, GOOS: "linux"})
	require.Error(t, err, "a query failure must still be reported as a degradation")
	assert.Contains(t, err.Error(), "Xid 79")

	require.Len(t, groups, 1, "rows nvidia-smi already printed must survive the failure")
	group := groups[0]
	assert.Equal(t, "nvidia", group.Vendor)
	assert.Equal(t, "gpu", group.Type)
	assert.Equal(t, "NVIDIA GeForce RTX 4090", group.Model)
	assert.Equal(t, "25757220864", group.Attributes["memory"])
	assert.Equal(t, "false", group.Attributes["is_mig"])
	require.Len(t, group.Instances, 1)
	assert.Equal(t, "GPU-11111111-1111-1111-1111-111111111111", group.Instances[0].ID)
	assert.True(t, group.Instances[0].Healthy)
}

// A partial query that surfaces MIG-enabled parents must still keep the parent
// non-allocatable while returning the degradation error.
func TestProbeNVIDIAPartialQueryFailureMIGParentStaysNonAllocatable(t *testing.T) {
	t.Parallel()

	runner := newFakeGPUCommandRunner()
	runner.available[nvidiaBinary] = true
	runner.outputs[nvidiaQuerySig] = []byte(
		"0, GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa, NVIDIA A100-SXM4-80GB, 81920, Enabled\n",
	)
	runner.errs[nvidiaQuerySig] = errors.New("nvidia-smi: partial query failure")
	runner.outputs[nvidiaListSig] = []byte(
		"GPU 0: NVIDIA A100-SXM4-80GB (UUID: GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa)\n" +
			"  MIG 1g.10gb     Device  0: (UUID: MIG-11111111-1111-1111-1111-111111111111)\n",
	)

	groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{Runner: runner, GOOS: "linux"})
	require.Error(t, err, "the partial query failure must still be reported")
	assert.Contains(t, err.Error(), "partial query failure")

	require.Len(t, groups, 1, "only MIG children are allocatable")
	assert.Equal(t, "true", groups[0].Attributes["is_mig"])
	require.Len(t, groups[0].Instances, 1)
	assert.Equal(t, "MIG-11111111-1111-1111-1111-111111111111", groups[0].Instances[0].ID)
	for _, group := range groups {
		for _, instance := range group.Instances {
			assert.NotEqual(t, "GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", instance.ID,
				"a MIG-enabled parent must never be allocatable")
		}
	}
}

// A query that fails without emitting any usable row degrades to no devices plus an error.
func TestProbeNVIDIATotalQueryFailureReturnsError(t *testing.T) {
	t.Parallel()

	runner := newFakeGPUCommandRunner()
	runner.available[nvidiaBinary] = true
	runner.errs[nvidiaQuerySig] = errors.New("nvidia-smi: driver not loaded")

	groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{Runner: runner, GOOS: "linux"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "driver not loaded")
	assert.Empty(t, groups)
}

// A partially failing MIG listing still prints the partitions nvidia-smi managed to read.
// Those children must survive next to the degradation error, and the MIG-enabled parent must
// never become allocatable.
func TestProbeNVIDIAMIGListFailureKeepsParsedGroups(t *testing.T) {
	t.Parallel()

	const parentUUID = "GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	runner := newFakeGPUCommandRunner()
	runner.available[nvidiaBinary] = true
	runner.outputs[nvidiaQuerySig] = []byte(
		"0, GPU-11111111-1111-1111-1111-111111111111, NVIDIA GeForce RTX 4090, 24564, Disabled\n" +
			"1, " + parentUUID + ", NVIDIA A100-SXM4-80GB, 81920, Enabled\n",
	)
	runner.outputs[nvidiaListSig] = []byte(
		"GPU 0: NVIDIA GeForce RTX 4090 (UUID: GPU-11111111-1111-1111-1111-111111111111)\n" +
			"GPU 1: NVIDIA A100-SXM4-80GB (UUID: " + parentUUID + ")\n" +
			"  MIG 1g.10gb     Device  0: (UUID: MIG-11111111-1111-1111-1111-111111111111)\n",
	)
	runner.errs[nvidiaListSig] = errors.New("nvidia-smi: MIG listing unavailable")

	groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{Runner: runner, GOOS: "linux"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MIG listing unavailable")

	physical := findDeviceGroup(t, groups, false)
	assert.Equal(t, "NVIDIA GeForce RTX 4090", physical.Model)
	require.Len(t, physical.Instances, 1)
	assert.Equal(t, "GPU-11111111-1111-1111-1111-111111111111", physical.Instances[0].ID)

	mig := findDeviceGroup(t, groups, true)
	require.Len(t, mig.Instances, 1, "the MIG child printed before the listing failure must survive")
	assert.Equal(t, "MIG-11111111-1111-1111-1111-111111111111", mig.Instances[0].ID)
	assert.Equal(t, "10737418240", mig.Attributes["memory"])

	for _, group := range groups {
		for _, instance := range group.Instances {
			assert.NotEqual(t, parentUUID, instance.ID,
				"a MIG-enabled parent must never be allocatable, even on a failed listing")
		}
	}
}

// A failed query and a failed listing must both be reported: a later step joins errors rather
// than replacing them.
func TestProbeNVIDIABothQueryAndListFailureJoinErrors(t *testing.T) {
	t.Parallel()

	const parentUUID = "GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	runner := newFakeGPUCommandRunner()
	runner.available[nvidiaBinary] = true
	runner.outputs[nvidiaQuerySig] = []byte(
		"0, " + parentUUID + ", NVIDIA A100-SXM4-80GB, 81920, Enabled\n",
	)
	runner.errs[nvidiaQuerySig] = errors.New("nvidia-smi: partial query failure")
	runner.outputs[nvidiaListSig] = []byte(
		"GPU 0: NVIDIA A100-SXM4-80GB (UUID: " + parentUUID + ")\n" +
			"  MIG 1g.10gb     Device  0: (UUID: MIG-22222222-2222-2222-2222-222222222222)\n",
	)
	runner.errs[nvidiaListSig] = errors.New("nvidia-smi: MIG listing unavailable")

	groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{Runner: runner, GOOS: "linux"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "partial query failure", "the query degradation must survive")
	assert.Contains(t, err.Error(), "MIG listing unavailable", "the listing degradation must be joined")

	mig := findDeviceGroup(t, groups, true)
	require.Len(t, mig.Instances, 1)
	assert.Equal(t, "MIG-22222222-2222-2222-2222-222222222222", mig.Instances[0].ID)
	for _, group := range groups {
		for _, instance := range group.Instances {
			assert.NotEqual(t, parentUUID, instance.ID)
		}
	}
}

// findDeviceGroup returns the single group with the requested is_mig flag.
func findDeviceGroup(t *testing.T, groups []wontonsched.NodeDeviceGroup, isMIG bool) wontonsched.NodeDeviceGroup {
	t.Helper()
	want := "false"
	if isMIG {
		want = "true"
	}
	var matches []wontonsched.NodeDeviceGroup
	for _, group := range groups {
		if group.Attributes["is_mig"] == want {
			matches = append(matches, group)
		}
	}
	require.Len(t, matches, 1, "expected exactly one group with is_mig=%s in %v", want, groups)
	return matches[0]
}

// Apple probing never fabricates a device: every failure mode degrades to nil, nil.
func TestProbeAppleGPUDegradesSilently(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		setup func(*fakeGPUCommandRunner)
	}{
		{
			name: "system_profiler missing",
			setup: func(r *fakeGPUCommandRunner) {
				delete(r.available, systemProfilerBins)
			},
		},
		{
			name: "sysctl missing",
			setup: func(r *fakeGPUCommandRunner) {
				delete(r.available, sysctlBinary)
			},
		},
		{
			name: "system_profiler fails",
			setup: func(r *fakeGPUCommandRunner) {
				r.errs[systemProfilerSig] = errors.New("system_profiler: bo_sppci_model failed")
			},
		},
		{
			name: "sysctl fails",
			setup: func(r *fakeGPUCommandRunner) {
				r.errs[sysctlMemSizeSig] = errors.New("sysctl: hw.memsize unavailable")
			},
		},
		{
			name: "empty displays list",
			setup: func(r *fakeGPUCommandRunner) {
				r.outputs[systemProfilerSig] = []byte(`{"SPDisplaysDataType":[]}`)
			},
		},
		{
			name: "empty model string",
			setup: func(r *fakeGPUCommandRunner) {
				r.outputs[systemProfilerSig] = []byte(`{"SPDisplaysDataType":[{"sppci_model":"   "}]}`)
			},
		},
		{
			name: "unparsable profiler JSON",
			setup: func(r *fakeGPUCommandRunner) {
				r.outputs[systemProfilerSig] = []byte("not json at all")
			},
		},
		{
			name: "unparsable memory size",
			setup: func(r *fakeGPUCommandRunner) {
				r.outputs[sysctlMemSizeSig] = []byte("not-a-number\n")
			},
		},
		{
			name: "zero memory size",
			setup: func(r *fakeGPUCommandRunner) {
				r.outputs[sysctlMemSizeSig] = []byte("0\n")
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runner := appleRunner()
			tc.setup(runner)

			groups, err := ProbeAppleGPU(context.Background(), GPUProbeOptions{
				Runner:           runner,
				GOOS:             "darwin",
				GOARCH:           "arm64",
				AllowHostSandbox: true,
			})
			require.NoError(t, err, "apple degradation must never surface an error")
			assert.Empty(t, groups, "apple degradation must never fabricate a device")
		})
	}
}

// All four unhealthy sentinels are retained with the raw value as HealthDesc.
func TestProbeNVIDIAUnhealthyValueTable(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{"Unknown Error", "ERR!", "[N/A]", "N/A"} {
		raw := raw
		t.Run(raw, func(t *testing.T) {
			t.Parallel()

			const uuid = "GPU-11111111-1111-1111-1111-111111111111"
			runner := newFakeGPUCommandRunner()
			runner.available[nvidiaBinary] = true
			runner.outputs[nvidiaQuerySig] = []byte(
				"0, " + uuid + ", NVIDIA L4, " + raw + ", Disabled\n",
			)

			groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{Runner: runner, GOOS: "linux"})
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Len(t, groups[0].Instances, 1)
			assert.Equal(t, uuid, groups[0].Instances[0].ID, "an unhealthy card is never dropped")
			assert.False(t, groups[0].Instances[0].Healthy)
			assert.Equal(t, raw, groups[0].Instances[0].HealthDesc)
		})
	}
}

// nvidia-smi quotes model names that contain commas; the quotes must not leak into the model.
func TestProbeNVIDIAPhysicalQuotedModelName(t *testing.T) {
	t.Parallel()

	const uuid = "GPU-11111111-1111-1111-1111-111111111111"
	runner := newFakeGPUCommandRunner()
	runner.available[nvidiaBinary] = true
	runner.outputs[nvidiaQuerySig] = []byte(
		`0, ` + uuid + `, "NVIDIA A100-SXM4, 80GB", 81920, Disabled` + "\n",
	)

	groups, err := ProbeNVIDIADevices(context.Background(), GPUProbeOptions{Runner: runner, GOOS: "linux"})
	require.NoError(t, err)
	require.Len(t, groups, 1, "a quoted model name must not shift the CSV fields")
	assert.Equal(t, "NVIDIA A100-SXM4, 80GB", groups[0].Model)
	assert.Equal(t, "85899345920", groups[0].Attributes["memory"], "81920 MiB must convert to bytes")
	require.Len(t, groups[0].Instances, 1)
	assert.Equal(t, uuid, groups[0].Instances[0].ID)
}

// MIG profile memory accepts GiB and MiB suffixes.
func TestProbeNVIDIAMIGProfileMemory(t *testing.T) {
	t.Parallel()

	cases := []struct {
		profile string
		want    uint64
		wantOK  bool
	}{
		{profile: "1g.10gb", want: 10 * 1024 * 1024 * 1024, wantOK: true},
		{profile: "3g.40gb", want: 40 * 1024 * 1024 * 1024, wantOK: true},
		{profile: "7g.80gb", want: 80 * 1024 * 1024 * 1024, wantOK: true},
		{profile: "1g.5gb", want: 5 * 1024 * 1024 * 1024, wantOK: true},
		{profile: "1g.512mb", want: 512 * 1024 * 1024, wantOK: true},
		{profile: "4g.2048mb", want: 2048 * 1024 * 1024, wantOK: true},
		{profile: "1g", wantOK: false},
		{profile: "unknown", wantOK: false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.profile, func(t *testing.T) {
			t.Parallel()
			got, ok := parseMIGProfileMemory(tc.profile)
			assert.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				assert.Equal(t, tc.want, got)
			}
		})
	}
}
