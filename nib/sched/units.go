// SPDX-License-Identifier: MPL-2.0
// Copyright (c) openwonton/openwonton contributors
// Portions ported and trimmed from github.com/openwonton/openwonton.
// See the LICENSE file in this directory for the full license text.

package sched

import (
	"fmt"
	"math"
	"math/big"
	"strings"
)

// Default bookkeeping floors applied to every lease by the registry scheduler.
const (
	// DefaultFloorMilliCPU is the minimum CPU (50 millicores) deducted per lease.
	DefaultFloorMilliCPU int64 = 50
	// DefaultFloorMemoryBytes is the minimum memory (64 MiB) deducted per lease.
	DefaultFloorMemoryBytes int64 = 64 * 1024 * 1024
)

// ApplyBillingFloor raises each resource dimension to its minimum explicit
// billing floor. Explicit values at or above the floor are preserved.
func ApplyBillingFloor(milliCPU int64, memoryBytes uint64) (int64, uint64) {
	if milliCPU < DefaultFloorMilliCPU {
		milliCPU = DefaultFloorMilliCPU
	}
	if memoryBytes < uint64(DefaultFloorMemoryBytes) {
		memoryBytes = uint64(DefaultFloorMemoryBytes)
	}
	return milliCPU, memoryBytes
}

// decimal is a sign-less decomposition of a strict decimal literal.
type decimal struct {
	negative bool
	intPart  string
	fracPart string
}

func (d decimal) isZero() bool {
	if strings.Trim(d.intPart, "0") != "" {
		return false
	}
	return strings.Trim(d.fracPart, "0") == ""
}

// scanDecimal parses `[+-]?digits(.digits)?` strictly. Anything else (empty input,
// NaN/Inf, exponents, hex floats, trailing junk, multiple dots) is rejected.
func scanDecimal(raw string) (decimal, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return decimal{}, false
	}
	neg := false
	if s[0] == '+' || s[0] == '-' {
		neg = s[0] == '-'
		s = s[1:]
	}
	intPart, fracPart := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, fracPart = s[:i], s[i+1:]
		if strings.IndexByte(fracPart, '.') >= 0 {
			return decimal{}, false
		}
	}
	if intPart == "" || !allDigits(intPart) || !allDigits(fracPart) {
		return decimal{}, false
	}
	return decimal{negative: neg, intPart: intPart, fracPart: fracPart}, true
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

// splitNumericSuffix separates the leading decimal literal from the trailing unit
// suffix. The suffix is lower-cased and space-trimmed.
func splitNumericSuffix(s string) (num, suffix string, ok bool) {
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	start := i
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	digits := i - start
	if i < len(s) && s[i] == '.' {
		j := i + 1
		for j < len(s) && isDigit(s[j]) {
			j++
		}
		if j > i+1 {
			i = j
		}
	}
	if digits == 0 {
		return "", "", false
	}
	return s[:i], strings.TrimSpace(strings.ToLower(s[i:])), true
}

// memorySuffixMultiplier returns the binary (1024-based) multiplier for a memory unit
// suffix. Multipliers are exact int64 powers of two.
func memorySuffixMultiplier(suffix string) (int64, bool) {
	switch suffix {
	case "", "b":
		return 1, true
	case "k", "kb", "kib":
		return 1024, true
	case "m", "mb", "mib":
		return 1024 * 1024, true
	case "g", "gb", "gib":
		return 1024 * 1024 * 1024, true
	default:
		return 0, false
	}
}

// hasMemorySuffix reports whether s is a numeric literal carrying a memory unit suffix.
func hasMemorySuffix(s string) bool {
	_, suffix, ok := splitNumericSuffix(strings.TrimSpace(s))
	if !ok || suffix == "" {
		return false
	}
	_, known := memorySuffixMultiplier(suffix)
	return known
}

// ParseMilliCPU converts a decimal core count into integer milli-CPU, rounding up and
// never returning less than one milli-CPU.
func ParseMilliCPU(raw string) (int64, error) {
	d, ok := scanDecimal(raw)
	if !ok {
		return 0, fmt.Errorf("wontonsched: invalid CPU value %q: want a decimal number of cores", raw)
	}
	if d.negative {
		return 0, fmt.Errorf("wontonsched: invalid CPU value %q: must be positive", raw)
	}
	milli, ok := ceilScaledDecimal(d, 1000)
	if !ok {
		return 0, fmt.Errorf("wontonsched: invalid CPU value %q: overflows int64 milli-CPU", raw)
	}
	if milli < 1 {
		return 0, fmt.Errorf("wontonsched: invalid CPU value %q: must be greater than zero", raw)
	}
	return milli, nil
}

// ParseMemoryBytes converts a memory literal with an optional binary unit suffix into
// bytes, rounding up to whole bytes.
func ParseMemoryBytes(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("wontonsched: invalid memory value %q: empty", raw)
	}
	num, suffix, ok := splitNumericSuffix(s)
	if !ok {
		return 0, fmt.Errorf("wontonsched: invalid memory value %q: want a decimal number with an optional b/k/m/g suffix", raw)
	}
	mult, known := memorySuffixMultiplier(suffix)
	if !known {
		return 0, fmt.Errorf("wontonsched: invalid memory value %q: unknown unit suffix %q", raw, suffix)
	}
	d, ok := scanDecimal(num)
	if !ok {
		return 0, fmt.Errorf("wontonsched: invalid memory value %q: want a decimal number", raw)
	}
	if d.negative {
		return 0, fmt.Errorf("wontonsched: invalid memory value %q: must be positive", raw)
	}
	if d.isZero() {
		return 0, fmt.Errorf("wontonsched: invalid memory value %q: must be greater than zero", raw)
	}
	bytes, ok := ceilScaledDecimal(d, mult)
	if !ok {
		return 0, fmt.Errorf("wontonsched: invalid memory value %q: overflows int64 bytes", raw)
	}
	return bytes, nil
}

// ceilScaledDecimal returns ceil((intPart + 0.fracPart) * mult) using exact integer
// arithmetic, so int64 boundaries are decided on the exact result rather than on a
// lossy float64 round-trip. It reports false when the exact result exceeds int64.
func ceilScaledDecimal(d decimal, mult int64) (int64, bool) {
	intPart, ok := new(big.Int).SetString(d.intPart, 10)
	if !ok {
		return 0, false
	}
	fracPart := new(big.Int)
	den := big.NewInt(1)
	if d.fracPart != "" {
		if _, ok := fracPart.SetString(d.fracPart, 10); !ok {
			return 0, false
		}
		den.Exp(big.NewInt(10), big.NewInt(int64(len(d.fracPart))), nil)
	}
	// numerator/den == intPart + 0.fracPart, then scaled by mult.
	num := new(big.Int).Mul(intPart, den)
	num.Add(num, fracPart)
	num.Mul(num, big.NewInt(mult))

	ceil, remainder := new(big.Int).QuoRem(num, den, new(big.Int))
	if remainder.Sign() != 0 {
		ceil.Add(ceil, big.NewInt(1))
	}
	if ceil.Cmp(big.NewInt(math.MaxInt64)) > 0 {
		return 0, false
	}
	return ceil.Int64(), true
}

// clampFloat constrains v to the inclusive range [lo, hi].
func clampFloat(v, lo, hi float64) float64 {
	switch {
	case v < lo:
		return lo
	case v > hi:
		return hi
	default:
		return v
	}
}
