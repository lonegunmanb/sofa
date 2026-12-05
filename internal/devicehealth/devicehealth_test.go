package devicehealth_test

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/devicehealth"
	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
)

func group(vendor, model string, attributes map[string]string, instances ...wontonsched.DeviceInstance) wontonsched.NodeDeviceGroup {
	return wontonsched.NodeDeviceGroup{
		Vendor:     vendor,
		Type:       "gpu",
		Model:      model,
		Attributes: attributes,
		Instances:  instances,
	}
}

func instance(id string, healthy bool, desc string) wontonsched.DeviceInstance {
	return wontonsched.DeviceInstance{ID: id, Healthy: healthy, HealthDesc: desc}
}

func TestCloneDetachesNestedState(t *testing.T) {
	source := []wontonsched.NodeDeviceGroup{
		group("nvidia", "A100", map[string]string{"memory": "40960"}, instance("gpu-0", true, "")),
		group("amd", "MI300", map[string]string{"memory": "196608"}, instance("gpu-1", false, "Unknown Error")),
	}

	cloned := devicehealth.Clone(source)
	if len(cloned) != len(source) {
		t.Fatalf("Clone() returned %d groups, want %d", len(cloned), len(source))
	}
	cloned[0].Attributes["memory"] = "1"
	cloned[0].Model = "mutated"
	cloned[0].Instances[0].ID = "mutated"
	cloned[1].Instances[0].Healthy = true

	if got := source[0].Attributes["memory"]; got != "40960" {
		t.Fatalf("mutating the clone's attributes changed the source: memory = %q", got)
	}
	if got := source[0].Model; got != "A100" {
		t.Fatalf("mutating the clone's model changed the source: %q", got)
	}
	if got := source[0].Instances[0].ID; got != "gpu-0" {
		t.Fatalf("mutating the clone's instance changed the source: %q", got)
	}
	if source[1].Instances[0].Healthy {
		t.Fatal("mutating the clone's healthy flag changed the source")
	}
}

func TestCloneNormalisesEmptyAttributes(t *testing.T) {
	cloned := devicehealth.Clone([]wontonsched.NodeDeviceGroup{
		group("nvidia", "A100", map[string]string{}, instance("gpu-0", true, "")),
	})
	if cloned[0].Attributes != nil {
		t.Fatalf("Clone() kept an empty non-nil attributes map: %#v", cloned[0].Attributes)
	}
	if got := devicehealth.Clone(nil); got != nil {
		t.Fatalf("Clone(nil) = %#v, want nil", got)
	}
}

func TestOverlayHealthIdentityRule(t *testing.T) {
	cached := []wontonsched.NodeDeviceGroup{
		group("nvidia", "A100", map[string]string{"memory": "40960"},
			instance("gpu-0", true, ""), instance("gpu-1", true, "")),
		group("amd", "MI300", map[string]string{"memory": "196608"}, instance("gpu-amd", true, "")),
	}

	tests := []struct {
		name      string
		reported  []wontonsched.NodeDeviceGroup
		healthy   map[string]bool
		desc      map[string]string
		modelKept map[string]string
	}{
		{
			name: "full tuple match applies health",
			reported: []wontonsched.NodeDeviceGroup{
				group("nvidia", "A100", map[string]string{"memory": "40960"}, instance("gpu-1", false, "Unknown Error")),
			},
			healthy:   map[string]bool{"gpu-0": true, "gpu-1": false, "gpu-amd": true},
			desc:      map[string]string{"gpu-1": "Unknown Error"},
			modelKept: map[string]string{"gpu-0": "A100", "gpu-1": "A100", "gpu-amd": "MI300"},
		},
		{
			name: "same vendor rename still applies health",
			reported: []wontonsched.NodeDeviceGroup{
				group("nvidia", "A100-PCIE", map[string]string{"memory": "81920"}, instance("gpu-0", false, "PCIe link lost")),
			},
			healthy:   map[string]bool{"gpu-0": false, "gpu-1": true, "gpu-amd": true},
			desc:      map[string]string{"gpu-0": "PCIe link lost"},
			modelKept: map[string]string{"gpu-0": "A100", "gpu-1": "A100", "gpu-amd": "MI300"},
		},
		{
			name: "foreign vendor report is ignored",
			reported: []wontonsched.NodeDeviceGroup{
				group("amd", "MI300", map[string]string{"memory": "196608"}, instance("gpu-0", false, "lost")),
			},
			healthy:   map[string]bool{"gpu-0": true, "gpu-1": true, "gpu-amd": true},
			desc:      map[string]string{"gpu-0": "", "gpu-amd": ""},
			modelKept: map[string]string{"gpu-0": "A100", "gpu-1": "A100", "gpu-amd": "MI300"},
		},
		{
			name: "absent instances and groups keep cached health",
			reported: []wontonsched.NodeDeviceGroup{
				group("nvidia", "A100", map[string]string{"memory": "40960"}, instance("gpu-9", false, "ghost")),
			},
			healthy:   map[string]bool{"gpu-0": true, "gpu-1": true, "gpu-amd": true},
			desc:      map[string]string{"gpu-0": "", "gpu-1": ""},
			modelKept: map[string]string{"gpu-0": "A100", "gpu-1": "A100", "gpu-amd": "MI300"},
		},
		{
			name:      "empty report leaves everything untouched",
			reported:  nil,
			healthy:   map[string]bool{"gpu-0": true, "gpu-1": true, "gpu-amd": true},
			desc:      map[string]string{"gpu-0": ""},
			modelKept: map[string]string{"gpu-0": "A100", "gpu-1": "A100", "gpu-amd": "MI300"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			merged := devicehealth.OverlayHealth(cached, tt.reported)
			if len(merged) != len(cached) {
				t.Fatalf("OverlayHealth() returned %d groups, want %d", len(merged), len(cached))
			}
			for _, g := range merged {
				for _, inst := range g.Instances {
					if want, ok := tt.healthy[inst.ID]; ok && inst.Healthy != want {
						t.Fatalf("instance %q healthy = %v, want %v", inst.ID, inst.Healthy, want)
					}
					if want, ok := tt.desc[inst.ID]; ok && inst.HealthDesc != want {
						t.Fatalf("instance %q health desc = %q, want %q", inst.ID, inst.HealthDesc, want)
					}
					if want, ok := tt.modelKept[inst.ID]; ok && g.Model != want {
						t.Fatalf("instance %q kept group model %q, want cached %q", inst.ID, g.Model, want)
					}
				}
			}
		})
	}
}

func TestOverlayHealthResolvesDuplicateKeysByInstance(t *testing.T) {
	cached := []wontonsched.NodeDeviceGroup{
		group("nvidia", "A100", map[string]string{"memory": "40960"}, instance("gpu-0", true, "")),
		group("nvidia", "A100", map[string]string{"memory": "40960"}, instance("gpu-1", true, "")),
	}
	reported := []wontonsched.NodeDeviceGroup{
		group("nvidia", "A100", map[string]string{"memory": "40960"}, instance("gpu-1", false, "ECC error")),
	}

	merged := devicehealth.OverlayHealth(cached, reported)
	if !merged[0].Instances[0].Healthy || merged[0].Instances[0].HealthDesc != "" {
		t.Fatalf("first same-key group was disturbed: %#v", merged[0].Instances)
	}
	if merged[1].Instances[0].Healthy || merged[1].Instances[0].HealthDesc != "ECC error" {
		t.Fatalf("second same-key group did not receive the report: %#v", merged[1].Instances)
	}
}

// TestOverlayHealthRejectsDelimiterCollision pins that group identity is field-wise. A
// delimiter-joined key makes (nvidia, gpu, A|B) and (nvidia|gpu, A, B) compare equal, so the
// full-tuple branch would apply a foreign report without ever consulting the vendor rule.
func TestOverlayHealthRejectsDelimiterCollision(t *testing.T) {
	cached := []wontonsched.NodeDeviceGroup{{
		Vendor:     "nvidia",
		Type:       "gpu",
		Model:      "A|B",
		Attributes: map[string]string{"memory": "40960", "is_mig": "false"},
		Instances:  []wontonsched.DeviceInstance{instance("gpu-shared", true, "")},
	}}
	reported := []wontonsched.NodeDeviceGroup{{
		Vendor:     "nvidia|gpu",
		Type:       "A",
		Model:      "B",
		Attributes: map[string]string{"memory": "40960", "is_mig": "false"},
		Instances:  []wontonsched.DeviceInstance{instance("gpu-shared", false, "foreign report")},
	}}

	merged := devicehealth.OverlayHealth(cached, reported)
	if len(merged) != 1 || len(merged[0].Instances) != 1 {
		t.Fatalf("OverlayHealth() returned %#v, want the single cached group", merged)
	}
	if !merged[0].Instances[0].Healthy || merged[0].Instances[0].HealthDesc != "" {
		t.Fatalf("a colliding tuple overwrote cached health: %#v", merged[0].Instances[0])
	}
	if merged[0].Model != "A|B" {
		t.Fatalf("cached group metadata changed: model = %q", merged[0].Model)
	}
}

func TestOverlayHealthDoesNotAliasInputsOrOutputs(t *testing.T) {
	cached := []wontonsched.NodeDeviceGroup{
		group("nvidia", "A100", map[string]string{"memory": "40960"}, instance("gpu-0", true, "")),
	}
	reported := []wontonsched.NodeDeviceGroup{
		group("nvidia", "A100", map[string]string{"memory": "40960"}, instance("gpu-0", false, "ECC error")),
	}

	merged := devicehealth.OverlayHealth(cached, reported)
	merged[0].Attributes["memory"] = "1"
	merged[0].Instances[0].ID = "mutated"
	reported[0].Instances[0].HealthDesc = "mutated"

	if got := cached[0].Attributes["memory"]; got != "40960" {
		t.Fatalf("output aliased the cached attributes: %q", got)
	}
	if got := cached[0].Instances[0].ID; got != "gpu-0" {
		t.Fatalf("output aliased the cached instance: %q", got)
	}
	if got := merged[0].Instances[0].HealthDesc; got != "ECC error" {
		t.Fatalf("output aliased the reported instance: %q", got)
	}
}

func TestOverlayHealthLeavesEmptyCacheToCaller(t *testing.T) {
	reported := []wontonsched.NodeDeviceGroup{
		group("nvidia", "A100", map[string]string{"memory": "40960"}, instance("gpu-0", false, "ECC error")),
	}
	if got := devicehealth.OverlayHealth(nil, reported); len(got) != 0 {
		t.Fatalf("OverlayHealth(nil, reported) = %#v, want no inventory: seeding is a caller policy", got)
	}
}
