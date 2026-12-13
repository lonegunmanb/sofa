package runtime_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

func decodeJSONValue(t *testing.T, raw json.RawMessage) cty.Value {
	t.Helper()
	ty, err := ctyjson.ImpliedType(raw)
	require.NoError(t, err)
	val, err := ctyjson.Unmarshal(raw, ty)
	require.NoError(t, err)
	return val
}

func presetJSON(t *testing.T, val cty.Value) json.RawMessage {
	t.Helper()
	raw, err := ctyjson.Marshal(val, val.Type())
	require.NoError(t, err)
	return raw
}
