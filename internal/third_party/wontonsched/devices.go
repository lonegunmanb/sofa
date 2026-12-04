// SPDX-License-Identifier: MPL-2.0
// Copyright (c) openwonton/openwonton contributors
// Portions ported and trimmed from github.com/openwonton/openwonton.
// See the LICENSE file in this directory for the full license text.

package wontonsched

import "strings"

// NodeDeviceGroup is one physical card model (or one MIG profile) exposed by a node.
type NodeDeviceGroup struct {
	Vendor     string            `json:"vendor"`
	Type       string            `json:"type"`
	Model      string            `json:"model"`
	Attributes map[string]string `json:"attributes"`
	Instances  []DeviceInstance  `json:"instances"`
}

// DeviceInstance is one allocatable device UUID.
type DeviceInstance struct {
	ID         string `json:"id"`
	Healthy    bool   `json:"healthy"`
	HealthDesc string `json:"health_desc,omitempty"`
}

// RequestedDevice is one device demand: a hierarchical name, a count and optional
// device-level hard constraints and soft affinities.
type RequestedDevice struct {
	Name        string       `json:"name"`
	Count       int          `json:"count"`
	Constraints []Constraint `json:"constraints,omitempty"`
	Affinities  []Affinity   `json:"affinities,omitempty"`
}

// parseDeviceName splits a hierarchical device name into its 1-3 segments:
// "<type>", "<vendor>/<type>" or "<vendor>/<type>/<model>". Malformed names (empty,
// 4+ segments, any empty segment) report ok == false.
func parseDeviceName(name string) (vendor, typ, model string, ok bool) {
	parts := strings.Split(name, "/")
	if len(parts) < 1 || len(parts) > 3 {
		return "", "", "", false
	}
	for _, part := range parts {
		if part == "" {
			return "", "", "", false
		}
	}
	switch len(parts) {
	case 1:
		return "", parts[0], "", true
	case 2:
		return parts[0], parts[1], "", true
	default:
		return parts[0], parts[1], parts[2], true
	}
}

// MatchesName reports whether the hierarchical device name resolves to this group.
// A single segment is a type; a two-segment name adds the vendor; a three-segment name
// adds the exact model. Malformed names never match.
func (g NodeDeviceGroup) MatchesName(name string) bool {
	vendor, typ, model, ok := parseDeviceName(name)
	if !ok {
		return false
	}
	if g.Type != typ {
		return false
	}
	if vendor != "" && g.Vendor != vendor {
		return false
	}
	if model != "" && g.Model != model {
		return false
	}
	return true
}

// DeviceAttributes returns a fresh attribute table for this group: a copy of
// g.Attributes with the authoritative built-ins "vendor", "type" and "model" written
// last, so a group can never spoof them. Callers may mutate the result freely.
func (g NodeDeviceGroup) DeviceAttributes() map[string]string {
	attrs := make(map[string]string, len(g.Attributes)+3)
	for key, value := range g.Attributes {
		attrs[key] = value
	}
	attrs["vendor"] = g.Vendor
	attrs["type"] = g.Type
	attrs["model"] = g.Model
	return attrs
}

// Satisfies reports whether req names this group and every hard constraint holds.
func (g NodeDeviceGroup) Satisfies(req RequestedDevice) bool {
	if !g.MatchesName(req.Name) {
		return false
	}
	attrs := g.DeviceAttributes()
	for _, constraint := range req.Constraints {
		if !constraint.Evaluate(attrs) {
			return false
		}
	}
	return true
}
