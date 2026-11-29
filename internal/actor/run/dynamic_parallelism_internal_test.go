package run

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestPlannedDynamicParallelismGuardsAbsentAndNonPositive(t *testing.T) {
	ptr := func(v int) *int { return &v }

	cases := []struct {
		name string
		cfg  cty.Value
		want *int
	}{
		{name: "nil config", cfg: cty.NilVal, want: nil},
		{name: "absent attribute", cfg: cty.EmptyObjectVal, want: nil},
		{name: "null attribute", cfg: cty.ObjectVal(map[string]cty.Value{"parallelism": cty.NullVal(cty.Number)}), want: nil},
		{name: "unknown attribute", cfg: cty.ObjectVal(map[string]cty.Value{"parallelism": cty.UnknownVal(cty.Number)}), want: nil},
		{name: "zero rejected", cfg: cty.ObjectVal(map[string]cty.Value{"parallelism": cty.NumberIntVal(0)}), want: nil},
		{name: "negative rejected", cfg: cty.ObjectVal(map[string]cty.Value{"parallelism": cty.NumberIntVal(-4)}), want: nil},
		{name: "positive accepted", cfg: cty.ObjectVal(map[string]cty.Value{"parallelism": cty.NumberIntVal(3)}), want: ptr(3)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := plannedDynamicParallelism(tc.cfg)
			if tc.want == nil {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, *tc.want, *got)
		})
	}
}

func TestDynamicWorkerDispatchLimitPrecedenceAndGuards(t *testing.T) {
	ptr := func(v int) *int { return &v }
	obj := func(vals map[string]cty.Value) cty.Value { return cty.ObjectVal(vals) }

	assert.Equal(t, 1, dynamicWorkerDispatchLimit(
		obj(map[string]cty.Value{"serial": cty.BoolVal(true), "parallelism": cty.NumberIntVal(5)}), ptr(4)),
		"serial = true must win over both planned and persisted parallelism")
	assert.Equal(t, 1, dynamicWorkerDispatchLimit(
		obj(map[string]cty.Value{"serial": cty.BoolVal(true)}), nil))
	assert.Equal(t, 4, dynamicWorkerDispatchLimit(
		obj(map[string]cty.Value{"serial": cty.BoolVal(false), "parallelism": cty.NumberIntVal(2)}), ptr(4)),
		"positive persisted value takes precedence over the plan fallback")
	assert.Equal(t, 2, dynamicWorkerDispatchLimit(
		obj(map[string]cty.Value{"parallelism": cty.NumberIntVal(2)}), nil))
	assert.Equal(t, 0, dynamicWorkerDispatchLimit(cty.EmptyObjectVal, nil))
	assert.Equal(t, 0, dynamicWorkerDispatchLimit(cty.NilVal, nil))
	assert.Equal(t, 0, dynamicWorkerDispatchLimit(cty.EmptyObjectVal, ptr(0)), "non-positive persisted limits are ignored")
	assert.Equal(t, 0, dynamicWorkerDispatchLimit(cty.EmptyObjectVal, ptr(-3)), "non-positive persisted limits are ignored")
}
