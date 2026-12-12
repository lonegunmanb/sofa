package executor

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// ActionNodeAddress identifies one configured action instance.
type ActionNodeAddress struct {
	Type string `json:"type"`
	Name string `json:"name"`
	Key  string `json:"key,omitempty"`
}

// ActionWireValue transports a cty.Value and its type over JSON so a typed HCL value can cross a
// process boundary without the receiver re-evaluating any expression.
type ActionWireValue struct {
	TypeJSON  json.RawMessage `json:"type_json,omitempty"`
	ValueJSON json.RawMessage `json:"value_json,omitempty"`
	Unknown   bool            `json:"unknown,omitempty"`
}

// IsEmpty reports whether the value carries no payload at all.
func (w ActionWireValue) IsEmpty() bool {
	return len(w.TypeJSON) == 0 && len(w.ValueJSON) == 0 && !w.Unknown
}

// Decode decodes the wire value into a cty.Value. An empty type plus Unknown is the absence
// sentinel (cty.DynamicVal); an empty type without Unknown is cty.NilVal; a known type carrying
// the unknown marker or no value payload is cty.UnknownVal of that type.
func (w ActionWireValue) Decode() (cty.Value, error) {
	if len(w.TypeJSON) == 0 {
		if w.Unknown {
			return cty.DynamicVal, nil
		}
		return cty.NilVal, nil
	}
	ty, err := ctyjson.UnmarshalType(w.TypeJSON)
	if err != nil {
		return cty.NilVal, fmt.Errorf("decode cty type: %w", err)
	}
	if w.Unknown || len(w.ValueJSON) == 0 {
		return cty.UnknownVal(ty), nil
	}
	return ctyjson.Unmarshal(w.ValueJSON, ty)
}

// EncodeActionWireValue encodes a cty.Value into its wire form. cty.NilVal encodes to the absence
// sentinel ({Unknown: true}); marks are stripped first so a marked value still crosses the wire.
func EncodeActionWireValue(val cty.Value) (ActionWireValue, error) {
	if val == cty.NilVal {
		return ActionWireValue{Unknown: true}, nil
	}
	unmarked, _ := val.UnmarkDeep()
	typeJSON, err := ctyjson.MarshalType(unmarked.Type())
	if err != nil {
		return ActionWireValue{}, fmt.Errorf("marshal cty type: %w", err)
	}
	valueJSON, err := ctyjson.Marshal(unmarked, unmarked.Type())
	if err != nil {
		return ActionWireValue{}, fmt.Errorf("marshal cty value: %w", err)
	}
	return ActionWireValue{TypeJSON: typeJSON, ValueJSON: valueJSON}, nil
}

// ActionRetry mirrors the retry override of one action step.
type ActionRetry struct {
	LifecycleRetries  *int           `json:"lifecycle_retries,omitempty"`
	ModelCallRetries  *int           `json:"model_call_retries,omitempty"`
	Interval          *time.Duration `json:"interval,omitempty"`
	MaxInterval       *time.Duration `json:"max_interval,omitempty"`
	ErrorMessageRegex []string       `json:"error_message_regex,omitempty"`
}

// SourceCredential carries credential references for a `github_pr` source. Secret values never
// cross the wire; only the reference names do.
type SourceCredential struct {
	TokenRef  *string `json:"token_ref,omitempty"`
	SSHKeyRef *string `json:"ssh_key_ref,omitempty"`
}

// TrapRework describes one rework target a trap may request when its probe fails.
type TrapRework struct {
	Name          string   `json:"name"`
	On            []string `json:"on,omitempty"`
	Target        string   `json:"target,omitempty"`
	TargetRaw     string   `json:"target_raw,omitempty"`
	MaxReworks    int      `json:"max_reworks,omitempty"`
	MaxReworksSet bool     `json:"max_reworks_set,omitempty"`
}
