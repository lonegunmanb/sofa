// SPDX-License-Identifier: MPL-2.0
// Copyright (c) openwonton/openwonton contributors
// Portions ported and trimmed from github.com/openwonton/openwonton.
// See the LICENSE file in this directory for the full license text.

package wontonsched

import (
	"reflect"
	"testing"
)

func gpuGroup(vendor, model, memory, isMIG string, ids ...string) NodeDeviceGroup {
	instances := make([]DeviceInstance, 0, len(ids))
	for _, id := range ids {
		instances = append(instances, DeviceInstance{ID: id, Healthy: true})
	}
	return NodeDeviceGroup{
		Vendor:     vendor,
		Type:       "gpu",
		Model:      model,
		Attributes: map[string]string{"memory": memory, "is_mig": isMIG},
		Instances:  instances,
	}
}

func eightGPUs() []NodeDeviceGroup {
	return []NodeDeviceGroup{gpuGroup("nvidia", "NVIDIA H100 80GB HBM3", "80g", "false",
		"GPU-0", "GPU-1", "GPU-2", "GPU-3", "GPU-4", "GPU-5", "GPU-6", "GPU-7")}
}

func TestAssignPartialLeaseSkipsAllocated(t *testing.T) {
	acc := NewDeviceAccounter(eightGPUs(), []string{"GPU-0", "GPU-1"})

	assignments, ok := acc.Assign([]RequestedDevice{{Name: "gpu", Count: 2}})
	if !ok {
		t.Fatalf("Assign() = _, false; want true")
	}
	if len(assignments) != 1 {
		t.Fatalf("len(assignments) = %d, want 1", len(assignments))
	}
	if got, want := assignments[0].DeviceIDs, []string{"GPU-2", "GPU-3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("DeviceIDs = %v, want %v", got, want)
	}
	for _, id := range assignments[0].DeviceIDs {
		if id == "GPU-0" || id == "GPU-1" {
			t.Fatalf("Assign returned already-leased device %q", id)
		}
	}
}

func TestAssignMixedModelsConstraint(t *testing.T) {
	groups := []NodeDeviceGroup{
		gpuGroup("nvidia", "NVIDIA RTX 4090", "24g", "false", "GPU-0", "GPU-1"),
		gpuGroup("nvidia", "NVIDIA H100 80GB HBM3", "80g", "false", "GPU-2", "GPU-3"),
	}
	acc := NewDeviceAccounter(groups, nil)

	assignments, ok := acc.Assign([]RequestedDevice{{
		Name:        "gpu",
		Count:       1,
		Constraints: []Constraint{{LTarget: "memory", Operand: ">=", RTarget: "40g"}},
	}})
	if !ok {
		t.Fatalf("Assign() = _, false; want true")
	}
	if got, want := assignments[0].DeviceIDs, []string{"GPU-2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("DeviceIDs = %v, want only an H100 id %v", got, want)
	}
}

func TestAssignMixedModelsAffinity(t *testing.T) {
	groups := []NodeDeviceGroup{
		gpuGroup("nvidia", "NVIDIA RTX 4090", "24g", "false", "GPU-0", "GPU-1"),
		gpuGroup("nvidia", "NVIDIA H100 80GB HBM3", "80g", "false", "GPU-2", "GPU-3"),
	}
	acc := NewDeviceAccounter(groups, nil)

	assignments, ok := acc.Assign([]RequestedDevice{{
		Name:  "gpu",
		Count: 1,
		Affinities: []Affinity{{
			Constraint: Constraint{LTarget: "model", Operand: "regexp", RTarget: "H100"},
			Weight:     80,
		}},
	}})
	if !ok {
		t.Fatalf("Assign() = _, false; want true")
	}
	if got, want := assignments[0].DeviceIDs, []string{"GPU-2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("DeviceIDs = %v, want the H100 id %v (affinity must beat id order)", got, want)
	}
}

func TestAssignMIGAndFullGPUCoexist(t *testing.T) {
	groups := []NodeDeviceGroup{
		gpuGroup("nvidia", "NVIDIA A100-SXM4-80GB", "80g", "false", "GPU-0", "GPU-1"),
		gpuGroup("nvidia", "NVIDIA A100-SXM4-80GB MIG 3g.40gb", "40g", "true", "MIG-GPU-0", "MIG-GPU-1"),
	}
	acc := NewDeviceAccounter(groups, []string{"GPU-1"})

	migAssignments, ok := acc.Assign([]RequestedDevice{{
		Name:        "nvidia/gpu",
		Count:       1,
		Constraints: []Constraint{{LTarget: "is_mig", Operand: "=", RTarget: "true"}},
	}})
	if !ok {
		t.Fatalf("MIG Assign() = _, false; want true")
	}
	if got, want := migAssignments[0].DeviceIDs, []string{"MIG-GPU-0"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("MIG DeviceIDs = %v, want %v", got, want)
	}

	fullAssignments, ok := acc.Assign([]RequestedDevice{{
		Name:        "nvidia/gpu",
		Count:       1,
		Constraints: []Constraint{{LTarget: "is_mig", Operand: "=", RTarget: "false"}},
	}})
	if !ok {
		t.Fatalf("full-card Assign() = _, false; want true")
	}
	if got, want := fullAssignments[0].DeviceIDs, []string{"GPU-0"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("full-card DeviceIDs = %v, want %v", got, want)
	}

	allocated := acc.Allocated()
	if !reflect.DeepEqual(allocated, []string{"GPU-0", "GPU-1", "MIG-GPU-0"}) {
		t.Fatalf("Allocated() = %v, want [GPU-0 GPU-1 MIG-GPU-0]", allocated)
	}
}

func TestAssignSkipsUnhealthy(t *testing.T) {
	groups := eightGPUs()
	groups[0].Instances[2].Healthy = false
	groups[0].Instances[2].HealthDesc = "ecc error"

	acc := NewDeviceAccounter(groups, []string{"GPU-0", "GPU-1"})
	assignments, ok := acc.Assign([]RequestedDevice{{Name: "gpu", Count: 2}})
	if !ok {
		t.Fatalf("Assign() = _, false; want true")
	}
	if got, want := assignments[0].DeviceIDs, []string{"GPU-3", "GPU-4"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("DeviceIDs = %v, want %v (unhealthy GPU-2 must be skipped)", got, want)
	}
}

func TestAssignInsufficientHealthyCount(t *testing.T) {
	groups := []NodeDeviceGroup{gpuGroup("nvidia", "NVIDIA H100 80GB HBM3", "80g", "false",
		"GPU-0", "GPU-1", "GPU-2", "GPU-3")}
	acc := NewDeviceAccounter(groups, []string{"GPU-0", "GPU-1"})

	if assignments, ok := acc.Assign([]RequestedDevice{{Name: "gpu", Count: 3}}); ok || assignments != nil {
		t.Fatalf("Assign(count=3) = %v, %v; want nil, false", assignments, ok)
	}
	if got := acc.Allocated(); !reflect.DeepEqual(got, []string{"GPU-0", "GPU-1"}) {
		t.Fatalf("Allocated() after failed call = %v; want no mutation", got)
	}

	assignments, ok := acc.Assign([]RequestedDevice{{Name: "gpu", Count: 2}})
	if !ok {
		t.Fatalf("Assign(count=2) = _, false; want true")
	}
	if got, want := assignments[0].DeviceIDs, []string{"GPU-2", "GPU-3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("DeviceIDs = %v, want %v", got, want)
	}
}

func TestAssignNoDoubleAllocationWithinRequest(t *testing.T) {
	groups := []NodeDeviceGroup{gpuGroup("nvidia", "NVIDIA H100 80GB HBM3", "80g", "false",
		"GPU-0", "GPU-1", "GPU-2", "GPU-3")}
	acc := NewDeviceAccounter(groups, nil)

	assignments, ok := acc.Assign([]RequestedDevice{
		{Name: "gpu", Count: 2},
		{Name: "gpu", Count: 2},
	})
	if !ok {
		t.Fatalf("Assign() = _, false; want true")
	}
	if len(assignments) != 2 {
		t.Fatalf("len(assignments) = %d, want 2", len(assignments))
	}
	seen := map[string]bool{}
	for _, assignment := range assignments {
		for _, id := range assignment.DeviceIDs {
			if seen[id] {
				t.Fatalf("device %q allocated twice in one call: %v", id, assignments)
			}
			seen[id] = true
		}
	}
	if len(seen) != 4 {
		t.Fatalf("distinct ids = %d, want 4: %v", len(seen), assignments)
	}
}

func TestAssignAtomicFailureNoMutation(t *testing.T) {
	groups := []NodeDeviceGroup{gpuGroup("nvidia", "NVIDIA H100 80GB HBM3", "80g", "false",
		"GPU-0", "GPU-1", "GPU-2")}
	acc := NewDeviceAccounter(groups, nil)

	assignments, ok := acc.Assign([]RequestedDevice{
		{Name: "gpu", Count: 2},
		{Name: "nvidia/gpu/WRONG", Count: 1},
	})
	if ok || assignments != nil {
		t.Fatalf("Assign() = %v, %v; want nil, false", assignments, ok)
	}
	if got := acc.Allocated(); len(got) != 0 {
		t.Fatalf("Allocated() after failed call = %v; want empty", got)
	}

	assignments, ok = acc.Assign([]RequestedDevice{{Name: "gpu", Count: 2}})
	if !ok {
		t.Fatalf("Assign(count=2) = _, false; want true")
	}
	if got, want := assignments[0].DeviceIDs, []string{"GPU-0", "GPU-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("DeviceIDs = %v, want %v", got, want)
	}
}

func TestAssignRejectsInvalidCountAndName(t *testing.T) {
	groups := []NodeDeviceGroup{gpuGroup("nvidia", "NVIDIA H100 80GB HBM3", "80g", "false",
		"GPU-0", "GPU-1", "GPU-2")}
	acc := NewDeviceAccounter(groups, nil)

	tests := []struct {
		name string
		req  RequestedDevice
	}{
		{"zero count", RequestedDevice{Name: "gpu", Count: 0}},
		{"negative count", RequestedDevice{Name: "gpu", Count: -1}},
		{"empty name", RequestedDevice{Name: "", Count: 1}},
		{"four segment name", RequestedDevice{Name: "nvidia/gpu/x/y", Count: 1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assignments, ok := acc.Assign([]RequestedDevice{tc.req})
			if ok || assignments != nil {
				t.Fatalf("Assign(%+v) = %v, %v; want nil, false", tc.req, assignments, ok)
			}
			if got := acc.Allocated(); len(got) != 0 {
				t.Fatalf("Allocated() after rejected request = %v; want empty", got)
			}
		})
	}
}

func TestAssignDeterministic(t *testing.T) {
	groups := []NodeDeviceGroup{
		gpuGroup("nvidia", "NVIDIA RTX 4090", "24g", "false", "GPU-0", "GPU-1"),
		gpuGroup("nvidia", "NVIDIA H100 80GB HBM3", "80g", "false", "GPU-2", "GPU-3"),
	}
	requests := []RequestedDevice{{
		Name:  "gpu",
		Count: 2,
		Affinities: []Affinity{{
			Constraint: Constraint{LTarget: "model", Operand: "regexp", RTarget: "H100"},
			Weight:     80,
		}},
	}}

	first, firstOK := NewDeviceAccounter(groups, nil).Assign(requests)
	if !firstOK {
		t.Fatalf("first Assign() = _, false; want true")
	}
	for i := 0; i < 5; i++ {
		got, ok := NewDeviceAccounter(groups, nil).Assign(requests)
		if !ok {
			t.Fatalf("run %d Assign() = _, false; want true", i)
		}
		if !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d = %v, want %v", i, got, first)
		}
	}
}

func TestNewDeviceAccounterNoPanic(t *testing.T) {
	t.Run("nil inputs", func(t *testing.T) {
		acc := NewDeviceAccounter(nil, nil)
		if got := acc.Allocated(); len(got) != 0 {
			t.Fatalf("Allocated() = %v, want empty", got)
		}
		if assignments, ok := acc.Assign(nil); !ok || len(assignments) != 0 {
			t.Fatalf("Assign(nil) = %v, %v; want empty, true", assignments, ok)
		}
		if assignments, ok := acc.Assign([]RequestedDevice{{Name: "gpu", Count: 1}}); ok || assignments != nil {
			t.Fatalf("Assign(no groups) = %v, %v; want nil, false", assignments, ok)
		}
	})

	t.Run("group with zero instances", func(t *testing.T) {
		acc := NewDeviceAccounter([]NodeDeviceGroup{gpuGroup("nvidia", "NVIDIA H100 80GB HBM3", "80g", "false")}, nil)
		if assignments, ok := acc.Assign([]RequestedDevice{{Name: "gpu", Count: 1}}); ok || assignments != nil {
			t.Fatalf("Assign(empty group) = %v, %v; want nil, false", assignments, ok)
		}
	})

	t.Run("duplicate ids across groups", func(t *testing.T) {
		groups := []NodeDeviceGroup{
			gpuGroup("nvidia", "NVIDIA H100 80GB HBM3", "80g", "false", "GPU-0"),
			gpuGroup("nvidia", "NVIDIA H100 80GB HBM3", "80g", "false", "GPU-0"),
		}
		acc := NewDeviceAccounter(groups, nil)
		assignments, ok := acc.Assign([]RequestedDevice{{Name: "gpu", Count: 1}})
		if !ok {
			t.Fatalf("Assign() = _, false; want true")
		}
		if got, want := assignments[0].DeviceIDs, []string{"GPU-0"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("DeviceIDs = %v, want %v", got, want)
		}
		if assignments, ok := acc.Assign([]RequestedDevice{{Name: "gpu", Count: 1}}); ok || assignments != nil {
			t.Fatalf("second Assign() = %v, %v; want nil, false (one logical device)", assignments, ok)
		}
	})
}
