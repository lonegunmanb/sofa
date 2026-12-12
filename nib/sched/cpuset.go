// SPDX-License-Identifier: MPL-2.0
// Copyright (c) openwonton/openwonton contributors
// Portions ported and trimmed from github.com/openwonton/openwonton.
// See the LICENSE file in this directory for the full license text.

package sched

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// maxCPURangeSpan bounds a single "a-b" range so a typo cannot allocate an unbounded set.
const maxCPURangeSpan = 1 << 20

// CPUSet is a set of CPU ids. It is a map type: use Clone for an independent copy.
type CPUSet map[int]struct{}

// NewCPUSet returns a non-nil set holding ids.
func NewCPUSet(ids ...int) CPUSet {
	set := make(CPUSet, len(ids))
	set.Add(ids...)
	return set
}

// ParseCPUSet parses a comma separated list of ids and inclusive ranges such as
// "0-3,8,10-11". An empty string yields an empty set.
func ParseCPUSet(raw string) (CPUSet, error) {
	s := strings.TrimSpace(raw)
	set := CPUSet{}
	if s == "" {
		return set, nil
	}
	for _, part := range strings.Split(s, ",") {
		if err := addCPUSetToken(set, raw, part); err != nil {
			return nil, err
		}
	}
	return set, nil
}

func addCPUSetToken(set CPUSet, raw, part string) error {
	token := strings.TrimSpace(part)
	if token == "" {
		return fmt.Errorf("wontonsched: invalid CPU set %q: empty element", raw)
	}
	if !validCPUToken(token) {
		return fmt.Errorf("wontonsched: invalid CPU set %q: unexpected characters in %q", raw, token)
	}
	lo, hi, isRange := strings.Cut(token, "-")
	if !isRange {
		return addSingleCPU(set, raw, token)
	}
	return addCPURange(set, raw, token, lo, hi)
}

func addSingleCPU(set CPUSet, raw, token string) error {
	id, err := strconv.Atoi(token)
	if err != nil {
		return fmt.Errorf("wontonsched: invalid CPU set %q: %q is not a CPU id", raw, token)
	}
	if id < 0 {
		return fmt.Errorf("wontonsched: invalid CPU set %q: negative CPU id %d", raw, id)
	}
	set[id] = struct{}{}
	return nil
}

func addCPURange(set CPUSet, raw, token, lo, hi string) error {
	if lo == "" || hi == "" || strings.Contains(hi, "-") {
		return fmt.Errorf("wontonsched: invalid CPU set %q: malformed range %q", raw, token)
	}
	start, err := strconv.Atoi(lo)
	if err != nil {
		return fmt.Errorf("wontonsched: invalid CPU set %q: %q is not a CPU id", raw, lo)
	}
	end, err := strconv.Atoi(hi)
	if err != nil {
		return fmt.Errorf("wontonsched: invalid CPU set %q: %q is not a CPU id", raw, hi)
	}
	if start < 0 || end < 0 {
		return fmt.Errorf("wontonsched: invalid CPU set %q: negative CPU id in %q", raw, token)
	}
	if start > end {
		return fmt.Errorf("wontonsched: invalid CPU set %q: reversed range %q", raw, token)
	}
	// Both endpoints are validated non-negative with start <= end, so the
	// subtraction cannot wrap; >= enforces the inclusive cardinality bound
	// (end-start+1 <= maxCPURangeSpan).
	if end-start >= maxCPURangeSpan {
		return fmt.Errorf("wontonsched: invalid CPU set %q: range %q is too large", raw, token)
	}
	for id := start; ; id++ {
		set[id] = struct{}{}
		if id == end {
			break
		}
	}
	return nil
}

func validCPUToken(token string) bool {
	for i := 0; i < len(token); i++ {
		c := token[i]
		if c <= ' ' || c == 0x7f {
			return false
		}
	}
	return true
}

// String renders the set in canonical ascending order, merging consecutive ids.
func (c CPUSet) String() string {
	ids := c.Slice()
	if len(ids) == 0 {
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(ids); {
		j := i
		for j+1 < len(ids) && ids[j+1] == ids[j]+1 {
			j++
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(ids[i]))
		if j > i {
			b.WriteByte('-')
			b.WriteString(strconv.Itoa(ids[j]))
		}
		i = j + 1
	}
	return b.String()
}

// Add inserts ids into the set, ignoring negative ids and no-op'ing on a nil set.
func (c CPUSet) Add(ids ...int) {
	if c == nil {
		return
	}
	for _, id := range ids {
		if id < 0 {
			continue
		}
		c[id] = struct{}{}
	}
}

// Remove deletes ids from the set.
func (c CPUSet) Remove(ids ...int) {
	for _, id := range ids {
		delete(c, id)
	}
}

// Contains reports whether id is a member.
func (c CPUSet) Contains(id int) bool {
	_, ok := c[id]
	return ok
}

// Len returns the number of ids.
func (c CPUSet) Len() int { return len(c) }

// Clone returns an independent copy of the set.
func (c CPUSet) Clone() CPUSet {
	clone := make(CPUSet, len(c))
	for id := range c {
		clone[id] = struct{}{}
	}
	return clone
}

// Slice returns the ids in ascending order.
func (c CPUSet) Slice() []int {
	ids := make([]int, 0, len(c))
	for id := range c {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return ids
}

// Equals reports set equality.
func (c CPUSet) Equals(other CPUSet) bool {
	if len(c) != len(other) {
		return false
	}
	for id := range c {
		if !other.Contains(id) {
			return false
		}
	}
	return true
}

// Union returns a new set with every id of both sets. Inputs are not mutated.
func (c CPUSet) Union(other CPUSet) CPUSet {
	result := make(CPUSet, len(c)+len(other))
	for id := range c {
		result[id] = struct{}{}
	}
	for id := range other {
		result[id] = struct{}{}
	}
	return result
}

// Intersection returns a new set with the ids present in both sets.
func (c CPUSet) Intersection(other CPUSet) CPUSet {
	result := make(CPUSet)
	for id := range c {
		if other.Contains(id) {
			result[id] = struct{}{}
		}
	}
	return result
}

// Difference returns a new set with the ids of c that are absent from other.
func (c CPUSet) Difference(other CPUSet) CPUSet {
	result := make(CPUSet, len(c))
	for id := range c {
		if !other.Contains(id) {
			result[id] = struct{}{}
		}
	}
	return result
}
