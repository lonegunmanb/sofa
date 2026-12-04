// SPDX-License-Identifier: MPL-2.0
// Copyright (c) openwonton/openwonton contributors
// Portions ported and trimmed from github.com/openwonton/openwonton.
// See the LICENSE file in this directory for the full license text.

package wontonsched

import "testing"

func testAttrs() map[string]string {
	return map[string]string{
		"os":             "linux",
		"arch":           "arm64",
		"memory.total":   "25769803776",
		"runtime":        "podman, host",
		"meta.pool":      "gpu-ci",
		"driver.version": "1.4.0",
		"kernel":         "6.9.1-sofa",
		"letter":         "zz",
		"count":          "9",
		"ratio":          "1.0",
		"weird":          "12x",
		"empty":          "",
	}
}

func TestConstraintEvaluateOperators(t *testing.T) {
	attrs := testAttrs()
	tests := []struct {
		name string
		c    Constraint
		want bool
	}{
		{"equals", Constraint{LTarget: "os", Operand: "=", RTarget: "linux"}, true},
		{"equals mismatch", Constraint{LTarget: "os", Operand: "=", RTarget: "windows"}, false},
		{"equals is case sensitive", Constraint{LTarget: "os", Operand: "=", RTarget: "Linux"}, false},
		{"not equals", Constraint{LTarget: "os", Operand: "!=", RTarget: "windows"}, true},
		{"not equals mismatch", Constraint{LTarget: "os", Operand: "!=", RTarget: "linux"}, false},
		{"greater than bytes", Constraint{LTarget: "memory.total", Operand: ">", RTarget: "16g"}, true},
		{"greater equal exact boundary", Constraint{LTarget: "memory.total", Operand: ">=", RTarget: "24g"}, true},
		{"greater equal over boundary", Constraint{LTarget: "memory.total", Operand: ">=", RTarget: "25g"}, false},
		{"greater than over boundary", Constraint{LTarget: "memory.total", Operand: ">", RTarget: "24g"}, false},
		{"less than bytes", Constraint{LTarget: "memory.total", Operand: "<", RTarget: "25g"}, true},
		{"less equal bytes", Constraint{LTarget: "memory.total", Operand: "<=", RTarget: "24g"}, true},
		{"lexicographic greater", Constraint{LTarget: "letter", Operand: ">", RTarget: "aa"}, true},
		{"lexicographic less", Constraint{LTarget: "letter", Operand: "<", RTarget: "aa"}, false},
		{"regexp anchored match", Constraint{LTarget: "kernel", Operand: "regexp", RTarget: `^6\.`}, true},
		{"regexp is unanchored", Constraint{LTarget: "os", Operand: "regexp", RTarget: "inu"}, true},
		{"regexp mismatch", Constraint{LTarget: "os", Operand: "regexp", RTarget: "^windows$"}, false},
		{"set_contains present", Constraint{LTarget: "runtime", Operand: "set_contains", RTarget: "host"}, true},
		{"set_contains absent", Constraint{LTarget: "runtime", Operand: "set_contains", RTarget: "nvidia"}, false},
		{"set_contains trims elements", Constraint{LTarget: "runtime", Operand: "set_contains", RTarget: "podman"}, true},
		{"version greater equal", Constraint{LTarget: "driver.version", Operand: "version", RTarget: ">= 1.2.0"}, true},
		{"version pessimistic", Constraint{LTarget: "driver.version", Operand: "version", RTarget: "~> 1.4"}, true},
		{"version not equal", Constraint{LTarget: "driver.version", Operand: "version", RTarget: "!= 1.3.0"}, true},
		{"version too new", Constraint{LTarget: "driver.version", Operand: "version", RTarget: ">= 2.0.0"}, false},
		{"version unparsable attribute", Constraint{LTarget: "os", Operand: "version", RTarget: ">= 1.0.0"}, false},
		{"is_set present", Constraint{LTarget: "os", Operand: "is_set", RTarget: ""}, true},
		{"is_set absent", Constraint{LTarget: "missing", Operand: "is_set", RTarget: ""}, false},
		{"is_not_set absent", Constraint{LTarget: "missing", Operand: "is_not_set", RTarget: ""}, true},
		{"is_not_set present", Constraint{LTarget: "os", Operand: "is_not_set", RTarget: ""}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.c.Validate(); err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
			if got := tc.c.Evaluate(attrs); got != tc.want {
				t.Fatalf("Evaluate() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestConstraintMissingAttribute(t *testing.T) {
	attrs := map[string]string{"empty": ""}
	tests := []struct {
		name string
		c    Constraint
		want bool
	}{
		{"not equals on missing key is false", Constraint{LTarget: "missing", Operand: "!=", RTarget: "x"}, false},
		{"equals empty on missing key is false", Constraint{LTarget: "missing", Operand: "=", RTarget: ""}, false},
		{"equals on empty value is false", Constraint{LTarget: "empty", Operand: "=", RTarget: ""}, false},
		{"not equals on empty value is false", Constraint{LTarget: "empty", Operand: "!=", RTarget: "x"}, false},
		{"greater than on empty value is false", Constraint{LTarget: "empty", Operand: ">", RTarget: "0"}, false},
		{"is_set on empty value is false", Constraint{LTarget: "empty", Operand: "is_set", RTarget: ""}, false},
		{"is_not_set on empty value is true", Constraint{LTarget: "empty", Operand: "is_not_set", RTarget: ""}, true},
		{"is_not_set on missing key is true", Constraint{LTarget: "missing", Operand: "is_not_set", RTarget: ""}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.c.Evaluate(attrs); got != tc.want {
				t.Fatalf("Evaluate() = %v, want %v", got, tc.want)
			}
		})
	}

	nilAttrs := map[string]string(nil)
	if (Constraint{LTarget: "os", Operand: "=", RTarget: "linux"}).Evaluate(nilAttrs) {
		t.Fatal("missing attribute on nil map must be false")
	}
	if !(Constraint{LTarget: "os", Operand: "is_not_set"}).Evaluate(nilAttrs) {
		t.Fatal("is_not_set on nil map must be true")
	}
}

func TestConstraintNumericComparison(t *testing.T) {
	attrs := testAttrs()
	tests := []struct {
		name string
		c    Constraint
		want bool
	}{
		{"bytes boundary 24g", Constraint{LTarget: "memory.total", Operand: ">=", RTarget: "24g"}, true},
		{"bytes boundary 25g", Constraint{LTarget: "memory.total", Operand: ">=", RTarget: "25g"}, false},
		{"numeric beats lexicographic", Constraint{LTarget: "count", Operand: "<", RTarget: "10"}, true},
		{"numeric equality across decimals", Constraint{LTarget: "ratio", Operand: ">=", RTarget: "1.00"}, true},
		{"lexicographic fallback", Constraint{LTarget: "letter", Operand: ">", RTarget: "aa"}, true},
		{"lexicographic fallback on junk", Constraint{LTarget: "weird", Operand: ">", RTarget: "9"}, false},
		{"mix bytes and plain bytes", Constraint{LTarget: "memory.total", Operand: "<", RTarget: "25769803777"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.c.Evaluate(attrs); got != tc.want {
				t.Fatalf("Evaluate() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestConstraintValidate(t *testing.T) {
	invalid := []struct {
		name string
		c    Constraint
	}{
		{"unknown operator", Constraint{LTarget: "os", Operand: "~", RTarget: "linux"}},
		{"empty operator", Constraint{LTarget: "os"}},
		{"empty left target", Constraint{LTarget: "", Operand: "=", RTarget: "linux"}},
		{"interpolation in left target", Constraint{LTarget: "${node.attr.memory}", Operand: ">", RTarget: "10g"}},
		{"interpolation in right target", Constraint{LTarget: "os", Operand: "=", RTarget: "${var.os}"}},
		{"closing brace in right target", Constraint{LTarget: "os", Operand: "=", RTarget: "linux}"}},
		{"whitespace in left target", Constraint{LTarget: "memory total", Operand: ">", RTarget: "1g"}},
		{"is_set with right target", Constraint{LTarget: "os", Operand: "is_set", RTarget: "linux"}},
		{"is_not_set with right target", Constraint{LTarget: "os", Operand: "is_not_set", RTarget: "linux"}},
		{"set_contains without right target", Constraint{LTarget: "runtime", Operand: "set_contains", RTarget: " "}},
		{"regexp does not compile", Constraint{LTarget: "os", Operand: "regexp", RTarget: "["}},
		{"version constraint is invalid", Constraint{LTarget: "v", Operand: "version", RTarget: "not-a-constraint"}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.c.Validate(); err == nil {
				t.Fatalf("Validate() = nil, want error for %+v", tc.c)
			}
		})
	}

	valid := []Constraint{
		{LTarget: "os", Operand: "=", RTarget: "linux"},
		{LTarget: "os", Operand: "!=", RTarget: "linux"},
		{LTarget: "memory.total", Operand: ">", RTarget: "1g"},
		{LTarget: "memory.total", Operand: ">=", RTarget: "1g"},
		{LTarget: "memory.total", Operand: "<", RTarget: "1g"},
		{LTarget: "memory.total", Operand: "<=", RTarget: "1g"},
		{LTarget: "os", Operand: "regexp", RTarget: "^linux$"},
		{LTarget: "runtime", Operand: "set_contains", RTarget: "host"},
		{LTarget: "v", Operand: "version", RTarget: ">= 1.2.0"},
		{LTarget: "os", Operand: "is_set"},
		{LTarget: "os", Operand: "is_not_set"},
	}
	for _, c := range valid {
		if err := c.Validate(); err != nil {
			t.Fatalf("Validate(%+v) = %v, want nil", c, err)
		}
	}

	if (Constraint{LTarget: "os", Operand: "bogus"}).Evaluate(map[string]string{"os": "linux"}) {
		t.Fatal("unvalidated constraint must evaluate to false, not panic")
	}
}

func TestAffinityValidate(t *testing.T) {
	base := Constraint{LTarget: "meta.pool", Operand: "=", RTarget: "gpu-ci"}
	for _, weight := range []int{0, 101, -101} {
		a := Affinity{Constraint: base, Weight: weight}
		if err := a.Validate(); err == nil {
			t.Fatalf("Validate(weight=%d) = nil, want error", weight)
		}
	}
	for _, weight := range []int{100, -100, 50, -50, 1, -1} {
		a := Affinity{Constraint: base, Weight: weight}
		if err := a.Validate(); err != nil {
			t.Fatalf("Validate(weight=%d) = %v, want nil", weight, err)
		}
	}
	bad := Affinity{Constraint: Constraint{LTarget: "os", Operand: "~"}, Weight: 10}
	if err := bad.Validate(); err == nil {
		t.Fatal("affinity inherits constraint validation")
	}
}

func TestAffinityScore(t *testing.T) {
	attrs := map[string]string{"meta.pool": "gpu-ci", "os": "linux"}
	tests := []struct {
		name string
		a    Affinity
		want float64
	}{
		{"positive weight match", Affinity{Constraint{LTarget: "meta.pool", Operand: "=", RTarget: "gpu-ci"}, 50}, 0.5},
		{"positive weight miss", Affinity{Constraint{LTarget: "meta.pool", Operand: "=", RTarget: "cpu-ci"}, 50}, -0.5},
		{"negative weight match", Affinity{Constraint{LTarget: "meta.pool", Operand: "=", RTarget: "gpu-ci"}, -50}, -0.5},
		{"negative weight miss", Affinity{Constraint{LTarget: "meta.pool", Operand: "=", RTarget: "cpu-ci"}, -50}, 0.5},
		{"full positive weight", Affinity{Constraint{LTarget: "os", Operand: "=", RTarget: "linux"}, 100}, 1},
		{"full negative weight", Affinity{Constraint{LTarget: "os", Operand: "=", RTarget: "linux"}, -100}, -1},
		{"zero weight is invalid", Affinity{Constraint{LTarget: "os", Operand: "=", RTarget: "linux"}, 0}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.a.Score(attrs)
			if got != tc.want {
				t.Fatalf("Score() = %v, want %v", got, tc.want)
			}
			if got < -1 || got > 1 {
				t.Fatalf("Score() = %v outside [-1,1]", got)
			}
			if tc.a.Validate() == nil {
				if gotMatches := tc.a.Matches(attrs); gotMatches != tc.a.Constraint.Evaluate(attrs) {
					t.Fatalf("Matches() = %v, Evaluate() = %v", gotMatches, tc.a.Constraint.Evaluate(attrs))
				}
			}
		})
	}
}
