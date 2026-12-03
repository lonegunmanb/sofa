package spec

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func testQCCodecBlockRef(kind, name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal(kind + "." + name),
		"kind":    cty.StringVal(kind),
		"name":    cty.StringVal(name),
	})
}

// TestQCConfigJSONWireOmitsSandbox pins the QCConfig JSON codec contract: the wire shape
// carries every supported QC dimension but never a sandbox field, and a legacy payload that
// still contains one cannot reintroduce it through a decode/encode round-trip.
func TestQCConfigJSONWireOmitsSandbox(t *testing.T) {
	original := QCConfig{
		Criteria:                cty.MapVal(map[string]cty.Value{"both_directions": cty.StringVal("ok")}),
		Harness:                 testQCCodecBlockRef("harness", "antigravity"),
		ModelProvider:           testQCCodecBlockRef("model_provider", "openai"),
		ModelProviderSet:        true,
		Model:                   "claude-opus-4-6",
		Profile:                 "audit",
		ReasoningEffort:         "high",
		Permission:              "read-only",
		MaxQCRounds:             5,
		MaxQCNegotiationRounds:  4,
		MaxGatekeeperReworks:    2,
		MaxGatekeeperReworksSet: true,
	}

	encoded, err := json.Marshal(original)
	require.NoError(t, err)

	var wire map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &wire))
	for key := range wire {
		require.NotEqual(t, "sandbox", strings.ToLower(key),
			"QCConfig JSON wire must not expose a sandbox field: %s", encoded)
	}
	for _, key := range []string{"Criteria", "Harness", "ModelProvider", "Model", "Profile", "ReasoningEffort", "Permission", "MaxQCRounds", "MaxQCNegotiationRounds", "MaxGatekeeperReworks"} {
		require.Contains(t, wire, key, "QCConfig JSON wire must keep %q: %s", key, encoded)
	}

	var decoded QCConfig
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.True(t, original.Criteria.RawEquals(decoded.Criteria))
	require.True(t, original.Harness.RawEquals(decoded.Harness))
	require.True(t, original.ModelProvider.RawEquals(decoded.ModelProvider))
	require.Equal(t, original.ModelProviderSet, decoded.ModelProviderSet)
	require.Equal(t, original.Model, decoded.Model)
	require.Equal(t, original.Profile, decoded.Profile)
	require.Equal(t, original.ReasoningEffort, decoded.ReasoningEffort)
	require.Equal(t, original.Permission, decoded.Permission)
	require.Equal(t, original.MaxQCRounds, decoded.MaxQCRounds)
	require.Equal(t, original.MaxQCNegotiationRounds, decoded.MaxQCNegotiationRounds)
	require.Equal(t, original.MaxGatekeeperReworks, decoded.MaxGatekeeperReworks)
	require.Equal(t, original.MaxGatekeeperReworksSet, decoded.MaxGatekeeperReworksSet)

	sandboxWire, err := encodeCtyValue(cty.EmptyObjectVal)
	require.NoError(t, err)
	rawSandbox, err := json.Marshal(sandboxWire)
	require.NoError(t, err)

	legacy := make(map[string]json.RawMessage, len(wire)+1)
	for key, raw := range wire {
		legacy[key] = raw
	}
	legacy["Sandbox"] = rawSandbox
	legacyPayload, err := json.Marshal(legacy)
	require.NoError(t, err)

	var legacyDecoded QCConfig
	require.NoError(t, json.Unmarshal(legacyPayload, &legacyDecoded))
	reEncoded, err := json.Marshal(legacyDecoded)
	require.NoError(t, err)

	var roundTripped map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(reEncoded, &roundTripped))
	for key := range roundTripped {
		require.NotEqual(t, "sandbox", strings.ToLower(key),
			"a legacy sandbox field must not survive the decode/encode round-trip: %s", reEncoded)
	}
	require.Equal(t, wire, roundTripped, "every supported QC field must survive the legacy round-trip unchanged")
}
