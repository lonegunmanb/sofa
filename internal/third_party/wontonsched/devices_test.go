// SPDX-License-Identifier: MPL-2.0
// Copyright (c) openwonton/openwonton contributors
// Portions ported and trimmed from github.com/openwonton/openwonton.
// See the LICENSE file in this directory for the full license text.

package wontonsched

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestParseDeviceName(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		wantVendor string
		wantType   string
		wantModel  string
		wantOK     bool
	}{
		{"type only", "gpu", "", "gpu", "", true},
		{"single segment is a type, not a vendor", "nvidia", "", "nvidia", "", true},
		{"vendor and type", "nvidia/gpu", "nvidia", "gpu", "", true},
		{"apple vendor", "apple/gpu", "apple", "gpu", "", true},
		{"vendor type model", "nvidia/gpu/NVIDIA A100-SXM4-80GB", "nvidia", "gpu", "NVIDIA A100-SXM4-80GB", true},
		{"empty", "", "", "", "", false},
		{"four segments", "nvidia/gpu/model/extra", "", "", "", false},
		{"leading empty segment", "/gpu", "", "", "", false},
		{"double slash", "nvidia//gpu", "", "", "", false},
		{"trailing slash", "gpu/", "", "", "", false},
		{"trailing slash after model", "nvidia/gpu/", "", "", "", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vendor, typ, model, ok := parseDeviceName(tc.raw)
			if ok != tc.wantOK {
				t.Fatalf("parseDeviceName(%q) ok = %v, want %v", tc.raw, ok, tc.wantOK)
			}
			if vendor != tc.wantVendor || typ != tc.wantType || model != tc.wantModel {
				t.Fatalf("parseDeviceName(%q) = (%q, %q, %q), want (%q, %q, %q)",
					tc.raw, vendor, typ, model, tc.wantVendor, tc.wantType, tc.wantModel)
			}
		})
	}
}

func TestNodeDeviceGroupMatchesName(t *testing.T) {
	nvidia := NodeDeviceGroup{Vendor: "nvidia", Type: "gpu", Model: "NVIDIA H100 80GB HBM3"}
	apple := NodeDeviceGroup{Vendor: "apple", Type: "gpu", Model: "Apple M4 Max"}

	tests := []struct {
		name  string
		group NodeDeviceGroup
		raw   string
		want  bool
	}{
		{"bare type matches nvidia", nvidia, "gpu", true},
		{"bare type matches apple", apple, "gpu", true},
		{"vendor type matches nvidia", nvidia, "nvidia/gpu", true},
		{"vendor type rejects apple", nvidia, "apple/gpu", false},
		{"vendor type matches apple", apple, "apple/gpu", true},
		{"vendor type rejects nvidia", apple, "nvidia/gpu", false},
		{"exact model matches", nvidia, "nvidia/gpu/NVIDIA H100 80GB HBM3", true},
		{"wrong model rejects", nvidia, "nvidia/gpu/WRONG", false},
		{"wrong vendor rejects", nvidia, "amd/gpu", false},
		{"empty rejects", nvidia, "", false},
		{"four segments reject", nvidia, "nvidia/gpu/model/extra", false},
		{"leading empty segment rejects", nvidia, "/gpu", false},
		{"double slash rejects", nvidia, "nvidia//gpu", false},
		{"trailing slash rejects", nvidia, "gpu/", false},
		{"trailing slash after model rejects", nvidia, "nvidia/gpu/", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.group.MatchesName(tc.raw); got != tc.want {
				t.Fatalf("%+v.MatchesName(%q) = %v, want %v", tc.group, tc.raw, got, tc.want)
			}
		})
	}
}

func TestNodeDeviceGroupDeviceAttributes(t *testing.T) {
	group := NodeDeviceGroup{
		Vendor: "nvidia",
		Type:   "gpu",
		Model:  "NVIDIA H100 80GB HBM3",
		Attributes: map[string]string{
			"memory": "85899345920",
			"is_mig": "false",
			"vendor": "spoofed-vendor",
			"type":   "spoofed-type",
			"model":  "spoofed-model",
		},
	}

	attrs := group.DeviceAttributes()
	want := map[string]string{
		"memory": "85899345920",
		"is_mig": "false",
		"vendor": "nvidia",
		"type":   "gpu",
		"model":  "NVIDIA H100 80GB HBM3",
	}
	if !reflect.DeepEqual(attrs, want) {
		t.Fatalf("DeviceAttributes() = %#v, want %#v", attrs, want)
	}

	attrs["memory"] = "mutated"
	attrs["extra"] = "leak"

	second := group.DeviceAttributes()
	if second["memory"] != "85899345920" {
		t.Fatalf("second DeviceAttributes() memory = %q, want original value", second["memory"])
	}
	if _, ok := second["extra"]; ok {
		t.Fatalf("second DeviceAttributes() leaked a key from a previous call")
	}
	if group.Attributes["memory"] != "85899345920" {
		t.Fatalf("group.Attributes was aliased: memory = %q", group.Attributes["memory"])
	}
	if group.Attributes["vendor"] != "spoofed-vendor" {
		t.Fatalf("group.Attributes was mutated: vendor = %q", group.Attributes["vendor"])
	}
}

func TestNodeDeviceGroupSatisfies(t *testing.T) {
	h100 := NodeDeviceGroup{
		Vendor:     "nvidia",
		Type:       "gpu",
		Model:      "NVIDIA H100 80GB HBM3",
		Attributes: map[string]string{"memory": "80g", "is_mig": "false"},
	}
	rtx := NodeDeviceGroup{
		Vendor:     "nvidia",
		Type:       "gpu",
		Model:      "NVIDIA RTX 4090",
		Attributes: map[string]string{"memory": "24g", "is_mig": "false"},
	}
	mig := NodeDeviceGroup{
		Vendor:     "nvidia",
		Type:       "gpu",
		Model:      "NVIDIA A100-SXM4-80GB MIG 3g.40gb",
		Attributes: map[string]string{"memory": "40g", "is_mig": "true"},
	}

	memory40 := Constraint{LTarget: "memory", Operand: ">=", RTarget: "40g"}
	migTrue := Constraint{LTarget: "is_mig", Operand: "=", RTarget: "true"}
	migFalse := Constraint{LTarget: "is_mig", Operand: "=", RTarget: "false"}
	malformed := Constraint{LTarget: "memory", Operand: "bogus", RTarget: "40g"}

	tests := []struct {
		name  string
		group NodeDeviceGroup
		req   RequestedDevice
		want  bool
	}{
		{"h100 satisfies memory >= 40g", h100, RequestedDevice{Name: "gpu", Count: 1, Constraints: []Constraint{memory40}}, true},
		{"rtx rejects memory >= 40g", rtx, RequestedDevice{Name: "gpu", Count: 1, Constraints: []Constraint{memory40}}, false},
		{"mig satisfies is_mig true", mig, RequestedDevice{Name: "nvidia/gpu", Count: 1, Constraints: []Constraint{migTrue}}, true},
		{"mig rejects is_mig false", mig, RequestedDevice{Name: "nvidia/gpu", Count: 1, Constraints: []Constraint{migFalse}}, false},
		{"full card satisfies is_mig false", h100, RequestedDevice{Name: "nvidia/gpu", Count: 1, Constraints: []Constraint{migFalse}}, true},
		{"malformed constraint is false", h100, RequestedDevice{Name: "gpu", Count: 1, Constraints: []Constraint{malformed}}, false},
		{"name mismatch is false", h100, RequestedDevice{Name: "apple/gpu", Count: 1}, false},
		{"no constraints matches name", h100, RequestedDevice{Name: "gpu", Count: 1}, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.group.Satisfies(tc.req); got != tc.want {
				t.Fatalf("%+v.Satisfies(%+v) = %v, want %v", tc.group, tc.req, got, tc.want)
			}
		})
	}
}

func TestDeviceInstanceJSON(t *testing.T) {
	healthy := DeviceInstance{ID: "GPU-0", Healthy: true}
	raw, err := json.Marshal(healthy)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal fields: %v", err)
	}
	if _, ok := fields["health_desc"]; ok {
		t.Fatalf("health_desc must be omitted when empty: %s", raw)
	}

	unhealthy := DeviceInstance{ID: "GPU-2", Healthy: false, HealthDesc: "ecc error"}
	raw, err = json.Marshal(unhealthy)
	if err != nil {
		t.Fatalf("marshal unhealthy: %v", err)
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal fields: %v", err)
	}
	if _, ok := fields["health_desc"]; !ok {
		t.Fatalf("health_desc must be present when set: %s", raw)
	}

	var roundTrip DeviceInstance
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatalf("round-trip unmarshal: %v", err)
	}
	if !reflect.DeepEqual(roundTrip, unhealthy) {
		t.Fatalf("round-trip = %+v, want %+v", roundTrip, unhealthy)
	}
}
