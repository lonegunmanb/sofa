// SPDX-License-Identifier: MPL-2.0
// Copyright (c) openwonton/openwonton contributors
// Portions ported and trimmed from github.com/openwonton/openwonton.
// See the LICENSE file in this directory for the full license text.

package wontonsched

import "sort"

// DeviceAssignment is one fulfilled device request.
type DeviceAssignment struct {
	Name      string   `json:"name"`
	DeviceIDs []string `json:"device_ids"`
}

// DeviceAccounter tracks which device instance IDs are leased on one node and hands out
// healthy, unleased instances that satisfy a request.
type DeviceAccounter struct {
	groups    []NodeDeviceGroup
	allocated map[string]struct{}
}

// NewDeviceAccounter builds an accounter over a private copy of groups, with every
// allocatedDeviceIDs entry already occupied by an in-flight lease.
func NewDeviceAccounter(groups []NodeDeviceGroup, allocatedDeviceIDs []string) *DeviceAccounter {
	copied := make([]NodeDeviceGroup, len(groups))
	for i, group := range groups {
		copied[i] = copyDeviceGroup(group)
	}
	allocated := make(map[string]struct{}, len(allocatedDeviceIDs))
	for _, id := range allocatedDeviceIDs {
		allocated[id] = struct{}{}
	}
	return &DeviceAccounter{groups: copied, allocated: allocated}
}

func copyDeviceGroup(group NodeDeviceGroup) NodeDeviceGroup {
	copied := NodeDeviceGroup{
		Vendor: group.Vendor,
		Type:   group.Type,
		Model:  group.Model,
	}
	if group.Attributes != nil {
		copied.Attributes = make(map[string]string, len(group.Attributes))
		for key, value := range group.Attributes {
			copied.Attributes[key] = value
		}
	}
	if group.Instances != nil {
		copied.Instances = make([]DeviceInstance, len(group.Instances))
		copy(copied.Instances, group.Instances)
	}
	return copied
}

// Assign leases devices for every request, in order, against the set of already
// occupied IDs plus the IDs chosen by earlier requests in the same call. It is atomic:
// if any request is unsatisfiable it returns (nil, false) and reserves nothing.
func (a *DeviceAccounter) Assign(requests []RequestedDevice) ([]DeviceAssignment, bool) {
	pending := make(map[string]struct{}, len(a.allocated))
	for id := range a.allocated {
		pending[id] = struct{}{}
	}

	assignments := make([]DeviceAssignment, 0, len(requests))
	for _, req := range requests {
		if req.Count <= 0 {
			return nil, false
		}
		if _, _, _, ok := parseDeviceName(req.Name); !ok {
			return nil, false
		}

		candidates := a.candidates(req, pending)
		if len(candidates) < req.Count {
			return nil, false
		}

		chosen := make([]string, 0, req.Count)
		for _, candidate := range candidates[:req.Count] {
			chosen = append(chosen, candidate.id)
			pending[candidate.id] = struct{}{}
		}
		sort.Strings(chosen)
		assignments = append(assignments, DeviceAssignment{Name: req.Name, DeviceIDs: chosen})
	}

	a.allocated = pending
	return assignments, true
}

// Allocated returns every occupied device ID, sorted ascending.
func (a *DeviceAccounter) Allocated() []string {
	ids := make([]string, 0, len(a.allocated))
	for id := range a.allocated {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

type deviceCandidate struct {
	groupIndex int
	score      float64
	id         string
}

// candidates returns every healthy, unoccupied instance that satisfies req, ranked by
// group affinity score descending, then group index ascending, then instance ID ascending.
func (a *DeviceAccounter) candidates(req RequestedDevice, occupied map[string]struct{}) []deviceCandidate {
	var candidates []deviceCandidate
	seen := make(map[string]struct{})
	for groupIndex := range a.groups {
		group := a.groups[groupIndex]
		if !group.Satisfies(req) {
			continue
		}
		attrs := group.DeviceAttributes()
		var score float64
		for _, affinity := range req.Affinities {
			score += affinity.Score(attrs)
		}
		for _, instance := range group.Instances {
			if !instance.Healthy {
				continue
			}
			if _, taken := occupied[instance.ID]; taken {
				continue
			}
			if _, duplicate := seen[instance.ID]; duplicate {
				continue
			}
			seen[instance.ID] = struct{}{}
			candidates = append(candidates, deviceCandidate{
				groupIndex: groupIndex,
				score:      score,
				id:         instance.ID,
			})
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		if candidates[i].groupIndex != candidates[j].groupIndex {
			return candidates[i].groupIndex < candidates[j].groupIndex
		}
		return candidates[i].id < candidates[j].id
	})
	return candidates
}
