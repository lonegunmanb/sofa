package node

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/registry"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func nvidiaGPU(id string) sandboxspec.AllocatedDevice {
	return sandboxspec.AllocatedDevice{Vendor: "nvidia", Type: "gpu", ID: id}
}

// TestBuildDaemonStartNodeRequestForwardsLeaseAllocation pins slice 065's actor-boundary contract:
// the per-device allocation granted with the slot lease must reach the worker daemon, so the
// container runtime can emit per-device CDI flags and the host runtime can isolate
// CUDA_VISIBLE_DEVICES.
func TestBuildDaemonStartNodeRequestForwardsLeaseAllocation(t *testing.T) {
	claim := &registry.ClaimSlotResp{
		Granted:          true,
		LeaseID:          "lease-1",
		LeaseKey:         "key-1",
		ProcessID:        "proc-1",
		AllocatedDevices: []sandboxspec.AllocatedDevice{nvidiaGPU("0"), nvidiaGPU("1")},
	}
	spec := &DispatchSpec{RunID: "run-1", NodeAddr: "node-1"}

	req, err := NewNodeActor(Options{}).buildDaemonStartNodeRequest(context.Background(), spec, 7, claim, nil, nil, nil, nil, false, nil)
	require.NoError(t, err)

	require.Equal(t, []sandboxspec.AllocatedDevice{nvidiaGPU("0"), nvidiaGPU("1")}, req.AllocatedDevices)
	assert.Equal(t, uint64(7), req.Epoch)
}

// TestBuildDaemonStartNodeRequestFallsBackToDispatchAllocation covers the resume path, where the
// dispatch spec still carries the allocation of the epoch being resumed.
func TestBuildDaemonStartNodeRequestFallsBackToDispatchAllocation(t *testing.T) {
	claim := &registry.ClaimSlotResp{Granted: true, LeaseID: "lease-1"}
	spec := &DispatchSpec{
		RunID:            "run-1",
		NodeAddr:         "node-1",
		AllocatedDevices: []sandboxspec.AllocatedDevice{nvidiaGPU("GPU-abc")},
	}

	req, err := NewNodeActor(Options{}).buildDaemonStartNodeRequest(context.Background(), spec, 1, claim, nil, nil, nil, nil, false, nil)
	require.NoError(t, err)

	require.Equal(t, []sandboxspec.AllocatedDevice{nvidiaGPU("GPU-abc")}, req.AllocatedDevices)
}

// TestBuildDaemonStartNodeRequestKeepsNoAllocationNil proves the additive contract: with no
// allocation anywhere the request stays nil, preserving pre-065 behaviour byte for byte.
func TestBuildDaemonStartNodeRequestKeepsNoAllocationNil(t *testing.T) {
	claim := &registry.ClaimSlotResp{Granted: true, LeaseID: "lease-1"}
	spec := &DispatchSpec{RunID: "run-1", NodeAddr: "node-1"}

	req, err := NewNodeActor(Options{}).buildDaemonStartNodeRequest(context.Background(), spec, 1, claim, nil, nil, nil, nil, false, nil)
	require.NoError(t, err)

	assert.Nil(t, req.AllocatedDevices)
}

// TestBuildDaemonStartNodeRequestCopiesAllocation proves the request owns its slice: a later
// mutation of the claim must not retarget an in-flight node execution.
func TestBuildDaemonStartNodeRequestCopiesAllocation(t *testing.T) {
	claim := &registry.ClaimSlotResp{
		Granted:          true,
		LeaseID:          "lease-1",
		AllocatedDevices: []sandboxspec.AllocatedDevice{nvidiaGPU("0")},
	}
	spec := &DispatchSpec{RunID: "run-1", NodeAddr: "node-1"}

	req, err := NewNodeActor(Options{}).buildDaemonStartNodeRequest(context.Background(), spec, 1, claim, nil, nil, nil, nil, false, nil)
	require.NoError(t, err)
	claim.AllocatedDevices[0].ID = "9"

	assert.Equal(t, "0", req.AllocatedDevices[0].ID)
}

// allocatedDeviceJSONFields reports the fields of v whose JSON tag encodes allocated devices.
func allocatedDeviceJSONFields(v any) []string {
	typ := reflect.TypeOf(v)
	var found []string
	for i := 0; i < typ.NumField(); i++ {
		if strings.HasPrefix(typ.Field(i).Tag.Get("json"), "allocated_devices") {
			found = append(found, typ.Field(i).Name)
		}
	}
	return found
}

// TestOnlyDispatchSpecCarriesAllocation is the regression guard for QC-004: DispatchSpec is the
// single allocation carrier populated from the slot lease. StartOrResumeReq must not expose an
// allocated_devices wire field, because mergeDispatchSpec never reads it and any client-supplied
// value would be silently discarded instead of being honoured or rejected.
func TestOnlyDispatchSpecCarriesAllocation(t *testing.T) {
	assert.Equal(t, []string{"AllocatedDevices"}, allocatedDeviceJSONFields(DispatchSpec{}))
	assert.Empty(t, allocatedDeviceJSONFields(StartOrResumeReq{}))
}
