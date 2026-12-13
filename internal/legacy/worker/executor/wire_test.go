package executor_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
)

func TestActionNodeAddressString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		addr executor.ActionNodeAddress
		want string
	}{
		{"plain", executor.ActionNodeAddress{Type: "tool", Name: "build"}, "action.tool.build"},
		{"for_each key", executor.ActionNodeAddress{Type: "tool", Name: "build", Key: "a"}, `action.tool.build["a"]`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, tc.addr.String())
		})
	}
}

func TestActionWireValueEmpty(t *testing.T) {
	t.Parallel()

	assert.True(t, executor.ActionWireValue{}.IsEmpty())
	assert.False(t, executor.ActionWireValue{Unknown: true}.IsEmpty())
	assert.False(t, executor.ActionWireValue{TypeJSON: json.RawMessage(`"string"`)}.IsEmpty())
	assert.False(t, executor.ActionWireValue{ValueJSON: json.RawMessage(`"x"`)}.IsEmpty())
}

func TestActionWireValueAbsenceSentinels(t *testing.T) {
	t.Parallel()

	// cty.NilVal encodes to the absence sentinel because there is no type to transmit.
	wire, err := executor.EncodeActionWireValue(cty.NilVal)
	require.NoError(t, err)
	assert.Equal(t, executor.ActionWireValue{Unknown: true}, wire)

	// The absence sentinel decodes back to cty.DynamicVal.
	got, err := wire.Decode()
	require.NoError(t, err)
	assert.Equal(t, cty.DynamicVal, got)

	// A zero wire value carries neither a type nor the unknown marker, so it is cty.NilVal.
	got, err = executor.ActionWireValue{}.Decode()
	require.NoError(t, err)
	assert.Equal(t, cty.NilVal, got)
}

func TestEncodeActionWireValueRejectsUnknownValues(t *testing.T) {
	t.Parallel()

	// cty cannot serialize an unknown value, so encoding stays fail-closed instead of silently
	// dropping the value. This is the historical behaviour of the frozen trap/action wire.
	for name, val := range map[string]cty.Value{
		"unknown string": cty.UnknownVal(cty.String),
		"dynamic":        cty.DynamicVal,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := executor.EncodeActionWireValue(val)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "marshal cty value")
		})
	}
}

func TestActionWireValueRoundTripsKnownValues(t *testing.T) {
	t.Parallel()

	values := map[string]cty.Value{
		"string": cty.StringVal("hello"),
		"number": cty.NumberIntVal(42),
		"bool":   cty.True,
		"list":   cty.ListVal([]cty.Value{cty.StringVal("a"), cty.StringVal("b")}),
		"object": cty.ObjectVal(map[string]cty.Value{"k": cty.StringVal("v")}),
		"null":   cty.NullVal(cty.String),
	}
	for name, val := range values {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire, err := executor.EncodeActionWireValue(val)
			require.NoError(t, err)
			assert.False(t, wire.IsEmpty())

			got, err := wire.Decode()
			require.NoError(t, err)
			assert.True(t, val.RawEquals(got), "want %#v got %#v", val, got)
		})
	}
}

func TestActionWireValueDecodeUnknownOfKnownType(t *testing.T) {
	t.Parallel()

	typeJSON, err := ctyjson.MarshalType(cty.String)
	require.NoError(t, err)

	// A transmitted type plus the unknown marker decodes to an unknown of that exact type.
	got, err := executor.ActionWireValue{TypeJSON: typeJSON, Unknown: true}.Decode()
	require.NoError(t, err)
	assert.False(t, got.IsKnown())
	assert.Equal(t, cty.String, got.Type())

	// A transmitted type with no value payload is the same unknown-of-type shape.
	got, err = executor.ActionWireValue{TypeJSON: typeJSON}.Decode()
	require.NoError(t, err)
	assert.False(t, got.IsKnown())
	assert.Equal(t, cty.String, got.Type())
}

func TestActionWireValueEncodeStripsMarks(t *testing.T) {
	t.Parallel()

	marked := cty.StringVal("secret").Mark("sensitive")
	wire, err := executor.EncodeActionWireValue(marked)
	require.NoError(t, err)

	got, err := wire.Decode()
	require.NoError(t, err)
	assert.Equal(t, cty.StringVal("secret"), got)
}

func TestActionWireValueDecodeRejectsMalformedType(t *testing.T) {
	t.Parallel()

	_, err := executor.ActionWireValue{TypeJSON: json.RawMessage(`{not a type}`)}.Decode()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode cty type")
}

func TestActionWireValueJSONTags(t *testing.T) {
	t.Parallel()

	raw, err := json.Marshal(executor.ActionWireValue{Unknown: true})
	require.NoError(t, err)
	assert.JSONEq(t, `{"unknown":true}`, string(raw))

	raw, err = json.Marshal(executor.ActionNodeAddress{Type: "tool", Name: "build"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"tool","name":"build"}`, string(raw))

	raw, err = json.Marshal(executor.ActionRetry{ErrorMessageRegex: []string{"boom"}})
	require.NoError(t, err)
	assert.JSONEq(t, `{"error_message_regex":["boom"]}`, string(raw))

	raw, err = json.Marshal(executor.SourceCredential{TokenRef: new(string)})
	require.NoError(t, err)
	assert.JSONEq(t, `{"token_ref":""}`, string(raw))
}
