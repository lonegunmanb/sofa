// SPDX-License-Identifier: MPL-2.0
// Copyright (c) openwonton/openwonton contributors
// Portions ported and trimmed from github.com/openwonton/openwonton.
// See the LICENSE file in this directory for the full license text.

package sched

import (
	"math"
	"testing"
)

func TestDefaultFloors(t *testing.T) {
	if DefaultFloorMilliCPU != 50 {
		t.Fatalf("DefaultFloorMilliCPU = %d, want 50", DefaultFloorMilliCPU)
	}
	if DefaultFloorMemoryBytes != 64*1024*1024 {
		t.Fatalf("DefaultFloorMemoryBytes = %d, want %d", DefaultFloorMemoryBytes, 64*1024*1024)
	}
	if DefaultFloorMemoryBytes != 64<<20 {
		t.Fatalf("DefaultFloorMemoryBytes = %d, want 64 MiB", DefaultFloorMemoryBytes)
	}
}

func TestApplyBillingFloor(t *testing.T) {
	tests := []struct {
		name       string
		milliCPU   int64
		memory     uint64
		wantCPU    int64
		wantMemory uint64
	}{
		{"undeclared demand takes both floors", 0, 0, DefaultFloorMilliCPU, uint64(DefaultFloorMemoryBytes)},
		{"negative cpu takes floor", -1, 0, DefaultFloorMilliCPU, uint64(DefaultFloorMemoryBytes)},
		{"negative cpu keeps explicit memory", -100, 128 << 20, DefaultFloorMilliCPU, 128 << 20},
		{"tiny demand is raised to both floors", 1, 1, DefaultFloorMilliCPU, uint64(DefaultFloorMemoryBytes)},
		{"just below floor is raised", DefaultFloorMilliCPU - 1, uint64(DefaultFloorMemoryBytes - 1), DefaultFloorMilliCPU, uint64(DefaultFloorMemoryBytes)},
		{"exact floor is preserved", DefaultFloorMilliCPU, uint64(DefaultFloorMemoryBytes), DefaultFloorMilliCPU, uint64(DefaultFloorMemoryBytes)},
		{"above floor is preserved", 250, 256 << 20, 250, 256 << 20},
		{"one dimension below floor only raises that dimension", 1000, 1, 1000, uint64(DefaultFloorMemoryBytes)},
		{"one dimension above floor keeps both explicit", 1, 128 << 20, DefaultFloorMilliCPU, 128 << 20},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotCPU, gotMemory := ApplyBillingFloor(tc.milliCPU, tc.memory)
			if gotCPU != tc.wantCPU || gotMemory != tc.wantMemory {
				t.Fatalf("ApplyBillingFloor(%d, %d) = (%d, %d), want (%d, %d)",
					tc.milliCPU, tc.memory, gotCPU, gotMemory, tc.wantCPU, tc.wantMemory)
			}
		})
	}
}

func TestParseMilliCPU(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want int64
	}{
		{"integer cores", "4", 4000},
		{"quarter core", "0.25", 250},
		{"half core", "0.5", 500},
		{"sub-milli rounds up to one", "0.0001", 1},
		{"three decimals keep exact value", "4.999", 4999},
		{"surrounding spaces", " 2 ", 2000},
		{"explicit plus sign", "+1.5", 1500},
		{"trailing zeros", "2.500", 2500},
		{"one milli core", "0.001", 1},
		{"just below one milli core", "0.0009", 1},

		// Exact int64 boundary: the guard must validate the exact ceiled milli-CPU
		// result, so the widest representable core count is reachable.
		// 9223372036854775 * 1000 = 9223372036854775000 (807 milli of headroom).
		{"max whole-core count", "9223372036854775", 9223372036854775000},
		{"max representable milli-CPU", "9223372036854775.807", math.MaxInt64},
		{"fraction below boundary headroom", "9223372036854774.999999", 9223372036854775000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseMilliCPU(tc.in)
			if err != nil {
				t.Fatalf("ParseMilliCPU(%q) error = %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("ParseMilliCPU(%q) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestParseMilliCPUErrors(t *testing.T) {
	for _, in := range []string{
		"",
		"   ",
		"0",
		"0.0",
		"0.0000",
		"-1",
		"-0.5",
		"abc",
		"NaN",
		"Inf",
		"-Inf",
		"1g",
		"1g extra",
		"1..2",
		"1e3",
		"0x10",
	} {
		t.Run(in, func(t *testing.T) {
			if got, err := ParseMilliCPU(in); err == nil {
				t.Fatalf("ParseMilliCPU(%q) = %d, want error", in, got)
			}
		})
	}
}

func TestParseMilliCPUOverflow(t *testing.T) {
	for _, in := range []string{
		"9223372036854775807",
		"9223372036854776",
		"9223372036854775.808",  // exactly math.MaxInt64 + 1 milli
		"9223372036854775.8071", // ceils to math.MaxInt64 + 1 milli
		"9223372036854776.0",
		"99999999999999999999",
	} {
		t.Run(in, func(t *testing.T) {
			if got, err := ParseMilliCPU(in); err == nil {
				t.Fatalf("ParseMilliCPU(%q) = %d, want overflow error", in, got)
			}
		})
	}
}

func TestParseMemoryBytes(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want int64
	}{
		{"gigabytes", "16g", 17179869184},
		{"mebibytes mixed case", "1024MiB", 1073741824},
		{"decimal gigabytes", "1.5g", 1610612736},
		{"megabytes lower case", "512mb", 536870912},
		{"kilobytes short", "1kb", 1024},
		{"no suffix is bytes", "1024", 1024},
		{"single byte suffix", "2048b", 2048},
		{"upper case suffix", "1K", 1024},
		{"decimal kilobytes", "0.5k", 512},
		{"fractional byte rounds up", "1.0001k", 1025},
		{"kibibytes", "4kib", 4096},
		{"gibibytes", "2GiB", 2147483648},
		{"surrounding spaces", "  16g  ", 17179869184},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseMemoryBytes(tc.in)
			if err != nil {
				t.Fatalf("ParseMemoryBytes(%q) error = %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("ParseMemoryBytes(%q) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestParseMemoryBytesErrors(t *testing.T) {
	for _, in := range []string{
		"",
		"   ",
		"0",
		"0g",
		"-1",
		"-1g",
		"abc",
		"16t",
		"16gi",
		"1g extra",
		"NaN",
		"Inf",
		"1.2.3g",
		"g",
		"99999999999999999999g",
	} {
		t.Run(in, func(t *testing.T) {
			if got, err := ParseMemoryBytes(in); err == nil {
				t.Fatalf("ParseMemoryBytes(%q) = %d, want error", in, got)
			}
		})
	}
}

func TestParseMemoryBytesOverflow(t *testing.T) {
	for _, in := range []string{
		"9223372036854775808",
		"9223372036854775808b",
		"9223372036854775807.5",
		"8589934592g",
		"9000000000000g",
	} {
		t.Run(in, func(t *testing.T) {
			if got, err := ParseMemoryBytes(in); err == nil {
				t.Fatalf("ParseMemoryBytes(%q) = %d, want overflow error", in, got)
			}
		})
	}
}

// TestParseMemoryBytesInt64Boundary pins exact decimal/integer boundary handling: the
// decision is made on the exact ceiled byte result, never on a float64 round-trip.
func TestParseMemoryBytesInt64Boundary(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want int64
	}{
		{"max int64 bytes", "9223372036854775807", math.MaxInt64},
		{"max int64 bytes with suffix", "9223372036854775807b", math.MaxInt64},
		{"fraction ceils to max int64", "9223372036854775806.5", math.MaxInt64},
		{"small fraction under max int64", "9223372036854775806.4", math.MaxInt64},
		{"near boundary gigabytes", "8589934591g", 9223372035781033984},
		{"fraction below one byte still ceils to one", "0.0000000000000000001k", 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseMemoryBytes(tc.in)
			if err != nil {
				t.Fatalf("ParseMemoryBytes(%q) error = %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("ParseMemoryBytes(%q) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}
