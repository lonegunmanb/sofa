// SPDX-License-Identifier: MPL-2.0
// Copyright (c) openwonton/openwonton contributors
// Portions ported and trimmed from github.com/openwonton/openwonton.
// See the LICENSE file in this directory for the full license text.

package wontonsched

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	goversion "github.com/hashicorp/go-version"
)

// Constraint is a hard feasibility predicate over a flat attribute table.
type Constraint struct {
	LTarget string
	Operand string
	RTarget string
}

// Affinity is a weighted soft preference built on top of a Constraint.
type Affinity struct {
	Constraint
	Weight int
}

// SupportedOperators is the frozen operator set.
var SupportedOperators = []string{
	"=", "!=", ">", ">=", "<", "<=",
	"regexp", "set_contains", "version", "is_set", "is_not_set",
}

func supportedOperator(operand string) bool {
	for _, op := range SupportedOperators {
		if operand == op {
			return true
		}
	}
	return false
}

func noInterpolation(s string) bool {
	return !strings.Contains(s, "${") && !strings.Contains(s, "}")
}

// Validate reports whether the constraint is well formed.
func (c Constraint) Validate() error {
	if !supportedOperator(c.Operand) {
		return fmt.Errorf("wontonsched: unsupported constraint operator %q", c.Operand)
	}
	if c.LTarget == "" {
		return fmt.Errorf("wontonsched: constraint %q requires a non-empty attribute name", c.Operand)
	}
	if !noInterpolation(c.LTarget) || !noInterpolation(c.RTarget) {
		return fmt.Errorf("wontonsched: constraint %q must not use ${...} interpolation in %q or %q",
			c.Operand, c.LTarget, c.RTarget)
	}
	if strings.IndexFunc(c.LTarget, unicode.IsSpace) >= 0 {
		return fmt.Errorf("wontonsched: constraint attribute %q must not contain whitespace", c.LTarget)
	}
	switch c.Operand {
	case "is_set", "is_not_set":
		if strings.TrimSpace(c.RTarget) != "" {
			return fmt.Errorf("wontonsched: constraint operator %q does not take a value", c.Operand)
		}
	case "set_contains":
		if strings.TrimSpace(c.RTarget) == "" {
			return fmt.Errorf("wontonsched: constraint operator %q requires a value", c.Operand)
		}
	case "regexp":
		if _, err := regexp.Compile(c.RTarget); err != nil {
			return fmt.Errorf("wontonsched: constraint regexp %q does not compile: %w", c.RTarget, err)
		}
	case "version":
		if _, err := goversion.NewConstraint(c.RTarget); err != nil {
			return fmt.Errorf("wontonsched: constraint version %q is invalid: %w", c.RTarget, err)
		}
	}
	return nil
}

// Evaluate is a total function: malformed constraints and missing attributes yield false.
func (c Constraint) Evaluate(attrs map[string]string) bool {
	if c.Validate() != nil {
		return false
	}
	val, ok := attrs[c.LTarget]
	present := ok && val != ""
	switch c.Operand {
	case "is_set":
		return present
	case "is_not_set":
		return !present
	}
	if !present {
		return false
	}
	switch c.Operand {
	case "=":
		return val == c.RTarget
	case "!=":
		return val != c.RTarget
	case ">":
		return compareValues(val, c.RTarget) > 0
	case ">=":
		return compareValues(val, c.RTarget) >= 0
	case "<":
		return compareValues(val, c.RTarget) < 0
	case "<=":
		return compareValues(val, c.RTarget) <= 0
	case "regexp":
		re, err := regexp.Compile(c.RTarget)
		if err != nil {
			return false
		}
		return re.MatchString(val)
	case "set_contains":
		return setContains(val, strings.TrimSpace(c.RTarget))
	case "version":
		return versionSatisfies(val, c.RTarget)
	}
	return false
}

func setContains(attrValue, want string) bool {
	for _, elem := range strings.Split(attrValue, ",") {
		if strings.TrimSpace(elem) == want {
			return true
		}
	}
	return false
}

func versionSatisfies(attrValue, constraint string) bool {
	cons, err := goversion.NewConstraint(constraint)
	if err != nil {
		return false
	}
	v, err := goversion.NewVersion(attrValue)
	if err != nil {
		return false
	}
	return cons.Check(v)
}

// compareValues orders two attribute values: numeric when both parse, unit-aware when
// either side carries a memory suffix, lexicographic otherwise.
func compareValues(left, right string) int {
	lf, lOK := parseFiniteFloat(left)
	rf, rOK := parseFiniteFloat(right)
	if lOK && rOK {
		switch {
		case lf < rf:
			return -1
		case lf > rf:
			return 1
		default:
			return 0
		}
	}
	if hasMemorySuffix(left) || hasMemorySuffix(right) {
		lb, lErr := ParseMemoryBytes(left)
		rb, rErr := ParseMemoryBytes(right)
		if lErr == nil && rErr == nil {
			switch {
			case lb < rb:
				return -1
			case lb > rb:
				return 1
			default:
				return 0
			}
		}
	}
	return strings.Compare(left, right)
}

func parseFiniteFloat(s string) (float64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// Validate reports whether the affinity is well formed.
func (a Affinity) Validate() error {
	if err := a.Constraint.Validate(); err != nil {
		return err
	}
	if a.Weight == 0 {
		return fmt.Errorf("wontonsched: affinity weight must not be zero")
	}
	if a.Weight < -100 || a.Weight > 100 {
		return fmt.Errorf("wontonsched: affinity weight %d is outside [-100, 100]", a.Weight)
	}
	return nil
}

// Matches reports whether the affinity's constraint holds.
func (a Affinity) Matches(attrs map[string]string) bool {
	return a.Constraint.Evaluate(attrs)
}

// Score returns +Weight/100 on a match and -Weight/100 otherwise, within [-1, 1].
func (a Affinity) Score(attrs map[string]string) float64 {
	if a.Validate() != nil {
		return 0
	}
	score := float64(a.Weight) / 100
	if !a.Matches(attrs) {
		score = -score
	}
	return clampFloat(score, -1, 1)
}
