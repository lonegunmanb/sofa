// Package devicehealth holds the pure GPU device-group clone and health-overlay rules shared by
// the worker daemon (its 30s probe overlay) and the process registry (its heartbeat merge). It
// carries no transport, Actor or CLI coupling so both packages can depend on it without depending
// on each other.
package devicehealth

import (
	"strings"

	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
)

// Clone returns an independent copy of groups: the slice, every group struct, each Attributes map
// and each Instances slice. An empty Attributes map normalises to nil so both call sites agree on
// the serialised shape.
func Clone(groups []wontonsched.NodeDeviceGroup) []wontonsched.NodeDeviceGroup {
	if len(groups) == 0 {
		return nil
	}
	cloned := make([]wontonsched.NodeDeviceGroup, len(groups))
	for i, group := range groups {
		group.Attributes = cloneAttributes(group.Attributes)
		if len(group.Instances) > 0 {
			instances := make([]wontonsched.DeviceInstance, len(group.Instances))
			copy(instances, group.Instances)
			group.Instances = instances
		}
		cloned[i] = group
	}
	return cloned
}

// OverlayHealth copies the observed Healthy/HealthDesc of every reported instance onto a deep
// clone of cached, keeping cached group metadata and any inventory the report does not cover.
//
// Identity is resolved in two steps: the full group tuple (vendor, type, model, memory, is_mig)
// first, then only a *same-vendor* group that owns the instance ID, because the slice-063 probe
// can rename model/memory when it reports an unhealthy card while the instance UUID stays
// authoritative. Reports from another vendor never match, and an empty cache stays empty — seeding
// inventory from a report is the caller's policy.
func OverlayHealth(cached, reported []wontonsched.NodeDeviceGroup) []wontonsched.NodeDeviceGroup {
	merged := Clone(cached)
	if len(merged) == 0 || len(reported) == 0 {
		return merged
	}
	for _, reportedGroup := range reported {
		groupIndex := -1
		reportedKey := groupKeyOf(reportedGroup)
		for i := range merged {
			if groupKeyOf(merged[i]) == reportedKey {
				groupIndex = i
				break
			}
		}
		for _, reportedInstance := range reportedGroup.Instances {
			target := -1
			if groupIndex >= 0 && groupHasInstance(merged[groupIndex], reportedInstance.ID) {
				target = groupIndex
			}
			if target < 0 {
				target = matchSameVendorInstance(merged, reportedGroup.Vendor, reportedInstance.ID)
			}
			if target < 0 {
				continue
			}
			for j := range merged[target].Instances {
				if merged[target].Instances[j].ID != reportedInstance.ID {
					continue
				}
				merged[target].Instances[j].Healthy = reportedInstance.Healthy
				merged[target].Instances[j].HealthDesc = reportedInstance.HealthDesc
				break
			}
		}
	}
	return merged
}

// matchSameVendorInstance finds a cached group from the same vendor that owns id. It is the only
// fallback the wire contract allows: identity is (vendor, instance id), never a bare id.
func matchSameVendorInstance(groups []wontonsched.NodeDeviceGroup, vendor, id string) int {
	for i := range groups {
		if !strings.EqualFold(strings.TrimSpace(groups[i].Vendor), strings.TrimSpace(vendor)) {
			continue
		}
		if groupHasInstance(groups[i], id) {
			return i
		}
	}
	return -1
}

func groupHasInstance(group wontonsched.NodeDeviceGroup, id string) bool {
	for _, instance := range group.Instances {
		if instance.ID == id {
			return true
		}
	}
	return false
}

// groupKey is the comparable tuple identity of a device group. The fields are compared
// individually rather than joined into one string, so metadata containing a separator character
// (for example a model named "A|B") can never collide with a different tuple.
type groupKey struct {
	vendor string
	typ    string
	model  string
	memory string
	isMIG  string
}

func groupKeyOf(group wontonsched.NodeDeviceGroup) groupKey {
	return groupKey{
		vendor: group.Vendor,
		typ:    group.Type,
		model:  group.Model,
		memory: group.Attributes["memory"],
		isMIG:  group.Attributes["is_mig"],
	}
}

func cloneAttributes(attributes map[string]string) map[string]string {
	if len(attributes) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(attributes))
	for key, value := range attributes {
		cloned[key] = value
	}
	return cloned
}
