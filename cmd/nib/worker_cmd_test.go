package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/sysinfo"
)

func TestWorkerMaxConcurrencyFlagDefaultsToResourceDriven(t *testing.T) {
	cmd := newWorkerCommand()
	flag := cmd.Flags().Lookup("max-concurrency")
	require.NotNil(t, flag)
	assert.Equal(t, "0", flag.DefValue)

	value, err := cmd.Flags().GetInt("max-concurrency")
	require.NoError(t, err)
	assert.Zero(t, value)
}

func TestBuildWorkerCapacityAppliesSafetyGuard(t *testing.T) {
	info := sysinfo.HostInfo{TotalMilliCPU: 4000, TotalMemoryBytes: 8 << 30}
	for _, tc := range []struct {
		name  string
		input int
		want  int
	}{
		{"zero uses safety guard", 0, registry.DefaultSafetyMaxLeases},
		{"negative uses safety guard", -3, registry.DefaultSafetyMaxLeases},
		{"explicit limit is preserved", 4, 4},
		{"guard boundary is preserved", registry.DefaultSafetyMaxLeases, registry.DefaultSafetyMaxLeases},
		{"oversized limit is clamped", 1000, registry.DefaultSafetyMaxLeases},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capacity, err := buildWorkerCapacity(
				workerConfig{maxConcurrency: tc.input, arch: "amd64"},
				info,
				sysinfo.ReserveOptions{},
				nil,
			)
			require.NoError(t, err)
			assert.Equal(t, tc.want, capacity.MaxConcurrency)
		})
	}
}
