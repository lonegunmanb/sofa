package artifact

import (
	"encoding/json"
	"fmt"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

type wireCtyValue struct {
	Type    json.RawMessage `json:"type,omitempty"`
	Value   json.RawMessage `json:"value,omitempty"`
	Unknown bool            `json:"unknown,omitempty"`
}

func encodeCtyValue(val cty.Value) (*wireCtyValue, error) {
	if val == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := val.UnmarkDeep()
	typeJSON, err := ctyjson.MarshalType(unmarked.Type())
	if err != nil {
		return nil, fmt.Errorf("encode cty type: %w", err)
	}
	if !unmarked.IsWhollyKnown() {
		return &wireCtyValue{
			Type:    typeJSON,
			Unknown: true,
		}, nil
	}
	valJSON, err := ctyjson.Marshal(unmarked, unmarked.Type())
	if err != nil {
		return nil, fmt.Errorf("encode cty value: %w", err)
	}
	return &wireCtyValue{
		Type:  typeJSON,
		Value: valJSON,
	}, nil
}

func decodeCtyValue(w *wireCtyValue) (cty.Value, error) {
	if w == nil || len(w.Type) == 0 {
		return cty.NilVal, nil
	}
	ty, err := ctyjson.UnmarshalType(w.Type)
	if err != nil {
		return cty.NilVal, fmt.Errorf("decode cty type: %w", err)
	}
	if w.Unknown {
		return cty.UnknownVal(ty), nil
	}
	val, err := ctyjson.Unmarshal(w.Value, ty)
	if err != nil {
		return cty.NilVal, fmt.Errorf("decode cty value: %w", err)
	}
	return val, nil
}

// MarshalJSON preserves Sources (cty.Value) on ImportSpec across JSON RPCs.
func (i ImportSpec) MarshalJSON() ([]byte, error) {
	type alias ImportSpec
	src, err := encodeCtyValue(i.Sources)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		alias
		Sources *wireCtyValue `json:"Sources,omitempty"`
	}{
		alias:   alias(i),
		Sources: src,
	})
}

// UnmarshalJSON restores Sources (cty.Value) on ImportSpec from JSON.
func (i *ImportSpec) UnmarshalJSON(data []byte) error {
	type alias ImportSpec
	var wire struct {
		alias
		Sources *wireCtyValue `json:"Sources,omitempty"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*i = ImportSpec(wire.alias)
	src, err := decodeCtyValue(wire.Sources)
	if err != nil {
		return err
	}
	i.Sources = src
	return nil
}
