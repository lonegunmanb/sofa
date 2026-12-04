// SPDX-License-Identifier: MPL-2.0
// Copyright (c) openwonton/openwonton contributors
// Portions ported and trimmed from github.com/openwonton/openwonton.
// See the LICENSE file in this directory for the full license text.

package wontonsched

import (
	"reflect"
	"testing"
)

func mustParseCPUSet(t *testing.T, raw string) CPUSet {
	t.Helper()
	set, err := ParseCPUSet(raw)
	if err != nil {
		t.Fatalf("ParseCPUSet(%q) error = %v", raw, err)
	}
	return set
}

func TestParseCPUSet(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []int
	}{
		{"mixed ranges and singles", "0-3,8,10-11", []int{0, 1, 2, 3, 8, 10, 11}},
		{"spaces tolerated", " 1 , 3-4 ", []int{1, 3, 4}},
		{"duplicates and overlaps collapse", "1,1,0-2", []int{0, 1, 2}},
		{"overlapping ranges", "5-7,6-8", []int{5, 6, 7, 8}},
		{"single id", "0", []int{0}},
		{"empty", "", []int{}},
		{"whitespace only", "   ", []int{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			set := mustParseCPUSet(t, tc.in)
			if got := set.Slice(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ParseCPUSet(%q).Slice() = %v, want %v", tc.in, got, tc.want)
			}
			if set.Len() != len(tc.want) {
				t.Fatalf("ParseCPUSet(%q).Len() = %d, want %d", tc.in, set.Len(), len(tc.want))
			}
			for _, id := range tc.want {
				if !set.Contains(id) {
					t.Fatalf("ParseCPUSet(%q) missing id %d", tc.in, id)
				}
			}
		})
	}
}

func TestParseCPUSetErrors(t *testing.T) {
	for _, in := range []string{
		"-1",
		"3-1",
		"1,,2",
		"a-b",
		"1-",
		"-",
		"1-\x01",
		"1 - 2",
		"0-3,,",
		"1.5",
		"0-1048576",
	} {
		t.Run(in, func(t *testing.T) {
			if set, err := ParseCPUSet(in); err == nil {
				t.Fatalf("ParseCPUSet(%q) = %v, want error", in, set)
			}
		})
	}
}

func TestCPUSetString(t *testing.T) {
	tests := []struct {
		name string
		set  CPUSet
		want string
	}{
		{"empty", NewCPUSet(), ""},
		{"nil", nil, ""},
		{"single", NewCPUSet(5), "5"},
		{"consecutive merge", NewCPUSet(1, 2, 4, 5, 6), "1-2,4-6"},
		{"unsorted input", NewCPUSet(11, 3, 0, 2, 1, 10, 8), "0-3,8,10-11"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.set.String(); got != tc.want {
				t.Fatalf("CPUSet.String() = %q, want %q", got, tc.want)
			}
		})
	}

	const raw = "0-3,8,10-11"
	if got := mustParseCPUSet(t, raw).String(); got != raw {
		t.Fatalf("round-trip = %q, want %q", got, raw)
	}
}

func TestCPUSetAddRemove(t *testing.T) {
	set := NewCPUSet(1)
	set.Add(2, 3)
	if !reflect.DeepEqual(set.Slice(), []int{1, 2, 3}) {
		t.Fatalf("Add = %v, want [1 2 3]", set.Slice())
	}
	set.Remove(2)
	if !reflect.DeepEqual(set.Slice(), []int{1, 3}) {
		t.Fatalf("Remove = %v, want [1 3]", set.Slice())
	}
	set.Remove(99)
	if set.Len() != 2 {
		t.Fatalf("removing absent id changed len to %d", set.Len())
	}
}

func TestCPUSetSetOperations(t *testing.T) {
	a := NewCPUSet(0, 1, 2, 3)
	b := NewCPUSet(2, 3, 4)

	if got, want := a.Union(b).String(), "0-4"; got != want {
		t.Fatalf("Union = %q, want %q", got, want)
	}
	if got, want := a.Intersection(b).String(), "2-3"; got != want {
		t.Fatalf("Intersection = %q, want %q", got, want)
	}
	if got, want := a.Difference(b).String(), "0-1"; got != want {
		t.Fatalf("Difference = %q, want %q", got, want)
	}
	if got := a.Difference(a); got == nil || got.Len() != 0 {
		t.Fatalf("Difference(self) = %v, want non-nil empty set", got)
	}
	if got := a.Intersection(NewCPUSet(9)); got == nil || got.Len() != 0 {
		t.Fatalf("Intersection(disjoint) = %v, want non-nil empty set", got)
	}
	if got := a.Union(NewCPUSet()); got == nil || got.Len() != 4 {
		t.Fatalf("Union(empty) = %v, want 4 ids", got)
	}
	if got := a.Difference(NewCPUSet()); got == nil || got.Len() != 4 {
		t.Fatalf("Difference(empty) = %v, want 4 ids", got)
	}
}

func TestCPUSetPurity(t *testing.T) {
	a := NewCPUSet(0, 1, 2, 3)
	b := NewCPUSet(2, 3, 4)
	aSnapshot := a.Clone()
	bSnapshot := b.Clone()

	union := a.Union(b)
	intersection := a.Intersection(b)
	difference := a.Difference(b)

	if !a.Equals(aSnapshot) {
		t.Fatalf("receiver mutated: %v, want %v", a, aSnapshot)
	}
	if !b.Equals(bSnapshot) {
		t.Fatalf("argument mutated: %v, want %v", b, bSnapshot)
	}

	union.Add(100)
	if a.Contains(100) || b.Contains(100) {
		t.Fatal("mutating the union result changed an input set")
	}
	intersection.Add(101)
	if a.Contains(101) || b.Contains(101) {
		t.Fatal("mutating the intersection result changed an input set")
	}
	difference.Add(102)
	if a.Contains(102) || b.Contains(102) {
		t.Fatal("mutating the difference result changed an input set")
	}

	clone := a.Clone()
	clone.Add(7)
	if a.Contains(7) {
		t.Fatal("mutating the clone changed the receiver")
	}
}

func TestCPUSetNilSafety(t *testing.T) {
	var nilSet CPUSet

	if got := nilSet.String(); got != "" {
		t.Fatalf("nil.String() = %q", got)
	}
	if nilSet.Len() != 0 {
		t.Fatalf("nil.Len() = %d", nilSet.Len())
	}
	if nilSet.Contains(1) {
		t.Fatal("nil.Contains(1) = true")
	}
	if got := nilSet.Slice(); len(got) != 0 {
		t.Fatalf("nil.Slice() = %v", got)
	}
	if clone := nilSet.Clone(); clone == nil || clone.Len() != 0 {
		t.Fatalf("nil.Clone() = %v, want non-nil empty set", clone)
	}
	if !nilSet.Equals(nil) || !nilSet.Equals(NewCPUSet()) {
		t.Fatal("nil set must equal nil and empty")
	}
	if nilSet.Equals(NewCPUSet(1)) {
		t.Fatal("nil set equals {1}")
	}
	nilSet.Add(1)
	nilSet.Remove(1)

	if got := nilSet.Union(NewCPUSet(1)); !got.Equals(NewCPUSet(1)) {
		t.Fatalf("nil.Union({1}) = %v", got)
	}
	if got := NewCPUSet(1).Union(nil); !got.Equals(NewCPUSet(1)) {
		t.Fatalf("{1}.Union(nil) = %v", got)
	}
	if got := nilSet.Intersection(NewCPUSet(1)); got == nil || got.Len() != 0 {
		t.Fatalf("nil.Intersection({1}) = %v", got)
	}
	if got := nilSet.Difference(NewCPUSet(1)); got == nil || got.Len() != 0 {
		t.Fatalf("nil.Difference({1}) = %v", got)
	}
	if got := NewCPUSet(1).Intersection(nil); got == nil || got.Len() != 0 {
		t.Fatalf("{1}.Intersection(nil) = %v", got)
	}
	if got := NewCPUSet(1).Difference(nil); !got.Equals(NewCPUSet(1)) {
		t.Fatalf("{1}.Difference(nil) = %v", got)
	}
}

func TestCPUSetEquals(t *testing.T) {
	if !NewCPUSet(1, 2).Equals(NewCPUSet(2, 1)) {
		t.Fatal("order must not affect equality")
	}
	if NewCPUSet(1, 2).Equals(NewCPUSet(1)) {
		t.Fatal("different sizes must not be equal")
	}
	if NewCPUSet().Equals(NewCPUSet(0)) {
		t.Fatal("empty must not equal {0}")
	}
}

// TestCPUSetRangeSpanBoundary pins the inclusive cardinality bound: a single range may
// contain at most maxCPURangeSpan ids, so 0-1048575 is the widest accepted range.
func TestCPUSetRangeSpanBoundary(t *testing.T) {
	set, err := ParseCPUSet("0-1048575")
	if err != nil {
		t.Fatalf("ParseCPUSet(0-1048575) error = %v, want nil", err)
	}
	if set.Len() != maxCPURangeSpan {
		t.Fatalf("ParseCPUSet(0-1048575) Len() = %d, want %d", set.Len(), maxCPURangeSpan)
	}
	if !set.Contains(0) || !set.Contains(maxCPURangeSpan-1) {
		t.Fatalf("ParseCPUSet(0-1048575) missing boundary ids")
	}

	for _, in := range []string{"0-1048576", "1-1048577"} {
		if got, err := ParseCPUSet(in); err == nil {
			t.Fatalf("ParseCPUSet(%q) = %d ids, want range-span error", in, got.Len())
		}
	}
}
