// Package harness keeps the cty/HCL adapters for harness configuration that must
// not leak into the standalone nib substrate. Pure lockfile validation and
// OpenPGP verification remain in nib/harness.
package harness

import (
	"errors"
	"fmt"

	"github.com/lonegunmanb/sofa/internal/provider"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// MarshalHarnessOptions serializes a planned cty.Value options object/map to JSON bytes.
func MarshalHarnessOptions(options cty.Value) ([]byte, error) {
	if options == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := options.UnmarkDeep()
	if unmarked.IsNull() {
		return nil, nil
	}
	if !unmarked.IsWhollyKnown() {
		return nil, errors.New("harness options must be wholly known")
	}
	return ctyjson.Marshal(unmarked, unmarked.Type())
}

// StringMapFromCty converts a planned cty map/object value to map[string]string.
func StringMapFromCty(val cty.Value, field string) (map[string]string, error) {
	if val == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return nil, nil
	}
	if !unmarked.IsWhollyKnown() {
		return nil, fmt.Errorf("%s must be wholly known", field)
	}
	converted, err := convert.Convert(unmarked, cty.Map(cty.String))
	if err != nil {
		return nil, fmt.Errorf("%s must be map(string): %w", field, err)
	}
	out := make(map[string]string, converted.LengthInt())
	for it := converted.ElementIterator(); it.Next(); {
		k, v := it.Element()
		if v.IsNull() {
			return nil, fmt.Errorf("%s[%q] must not be null", field, k.AsString())
		}
		out[k.AsString()] = v.AsString()
	}
	return out, nil
}

// ProviderInputFromConfig converts a planned provider.Config into the pure Go
// ProviderInput accepted by nib/harness/runtime.
func ProviderInputFromConfig(cfg provider.Config) (harnessruntime.ProviderInput, error) {
	headers, err := StringMapFromCty(cfg.Headers, "provider headers")
	if err != nil {
		return harnessruntime.ProviderInput{}, err
	}
	in := harnessruntime.ProviderInput{
		Type:           string(cfg.Type),
		Endpoint:       cfg.Endpoint,
		Headers:        headers,
		APIKey:         cfg.APIKey,
		APIKeyRef:      cfg.APIKeyRef,
		BearerToken:    cfg.BearerToken,
		BearerTokenRef: cfg.BearerTokenRef,
	}
	if cfg.WireAPI != nil {
		wireAPI := string(*cfg.WireAPI)
		in.WireAPI = &wireAPI
	}
	if cfg.Transport != nil {
		transport := string(*cfg.Transport)
		in.Transport = &transport
	}
	return in, nil
}
