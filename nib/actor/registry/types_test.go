package registry

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

type slotProjection281b interface {
	EffectiveGroupID() string
	EffectiveSlotLabel() string
}

func TestRegistrySlotProjection281bAdversarial(t *testing.T) {
	// Probe 1: N/A (stateless DTO codec and projection helpers).
	// Probe 2: both_present and independent_fallbacks use conflicting legacy and generic values.
	// Probe 3: use literal wire keys and compare the decoded DTO after reloading.
	// Probe 4: N/A (no writes to shared state, async work, or cache).
	// Probe 5: decode actual JSON, including omitted keys, Unicode whitespace, and nil.
	t.Parallel()
	for _, dto := range []struct {
		name   string
		newDTO func() any
	}{
		{"SlotLease", func() any { return new(SlotLease) }},
		{"PendingClaim", func() any { return new(PendingClaim) }},
		{"DrainReservation", func() any { return new(DrainReservation) }},
	} {
		t.Run(dto.name, func(t *testing.T) { testSlotProjectionWire281b(t, dto.newDTO) })
	}
	t.Run("nil_drain", func(t *testing.T) {
		var reservation *DrainReservation
		raw, err := json.Marshal(reservation)
		require.NoError(t, err)
		require.Equal(t, "null", string(raw))
		projection, ok := any(reservation).(slotProjection281b)
		if !ok {
			t.Skip("PENDING_IMPL: EffectiveGroupID and EffectiveSlotLabel return empty strings on a nil *DrainReservation")
		}
		require.Empty(t, projection.EffectiveGroupID())
		require.Empty(t, projection.EffectiveSlotLabel())
	})
}

func testSlotProjectionWire281b(t *testing.T, newDTO func() any) {
	t.Helper()
	for _, tc := range []struct {
		name                 string
		wire                 string
		wantGroup, wantLabel string
	}{
		{"omitted", `{"lease_key":"fence-1"}`, "", ""},
		{"legacy_only", `{"lease_key":"fence-1","run_id":" run-1 ","node_addr":"\tnode-a "}`, "run-1", "node-a"},
		{"generic_only", `{"lease_key":"fence-1","group_id":" batch-1 ","slot_label":" shard-a "}`, "batch-1", "shard-a"},
		{"both_present", `{"lease_key":"fence-1","run_id":"run-1","node_addr":"node-a","group_id":"\u00a0batch-1 ","slot_label":"\tshard-a\n"}`, "batch-1", "shard-a"},
		{"independent_fallbacks", `{"lease_key":"fence-1","run_id":"run-1","node_addr":" node-a ","group_id":" batch-1 ","slot_label":"\t "}`, "batch-1", "node-a"},
		{"empty_fields", `{"lease_key":"fence-1","run_id":" run-1 ","group_id":"","slot_label":" slot-b "}`, "run-1", "slot-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoded := newDTO()
			require.NoError(t, json.Unmarshal([]byte(tc.wire), decoded))
			raw, err := json.Marshal(decoded)
			require.NoError(t, err)
			reloaded := newDTO()
			require.NoError(t, json.Unmarshal(raw, reloaded))
			require.Equal(t, decoded, reloaded)

			var got, input map[string]any
			require.NoError(t, json.Unmarshal(raw, &got))
			require.NoError(t, json.Unmarshal([]byte(tc.wire), &input))
			require.Equal(t, "fence-1", got["lease_key"])
			for _, key := range []string{"run_id", "node_addr"} {
				assertOptionalProjectionKey281b(t, input, got, key)
			}
			projection, ok := slotProjectionReceiver281b(reloaded).(slotProjection281b)
			if !ok {
				require.NotContains(t, got, "group_id")
				require.NotContains(t, got, "slot_label")
				t.Skip("PENDING_IMPL: group_id and slot_label round-trip with omitempty; EffectiveGroupID and EffectiveSlotLabel prefer trimmed generic fields and fall back independently to the legacy tags")
			}
			for _, key := range []string{"group_id", "slot_label"} {
				assertOptionalProjectionKey281b(t, input, got, key)
			}
			require.Equal(t, tc.wantGroup, projection.EffectiveGroupID())
			require.Equal(t, tc.wantLabel, projection.EffectiveSlotLabel())
		})
	}
}

func assertOptionalProjectionKey281b(t *testing.T, input, got map[string]any, key string) {
	t.Helper()
	if value := input[key]; value == nil || value == "" {
		require.NotContains(t, got, key)
	} else {
		require.Equal(t, value, got[key], key)
	}
}

func slotProjectionReceiver281b(decoded any) any {
	switch v := decoded.(type) {
	case *SlotLease:
		return *v // Projection methods must have value receivers.
	case *PendingClaim:
		return *v
	default:
		return decoded // *DrainReservation must handle a nil receiver.
	}
}
