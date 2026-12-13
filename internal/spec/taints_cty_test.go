package spec

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestEvalTolerationsValue(t *testing.T) {
	tests := []struct {
		name         string
		val          cty.Value
		allowUnknown bool
		wantTokens   []string
		wantKnown    bool
		wantErr      string
	}{
		{
			name:       "nil value",
			val:        cty.NilVal,
			wantKnown:  true,
			wantTokens: nil,
		},
		{
			name:       "null value",
			val:        cty.NullVal(cty.List(cty.String)),
			wantKnown:  true,
			wantTokens: nil,
		},
		{
			name:       "list normalizes",
			val:        cty.ListVal([]cty.Value{cty.StringVal("gpu"), cty.StringVal("canary"), cty.StringVal("gpu")}),
			wantKnown:  true,
			wantTokens: []string{"canary", "gpu"},
		},
		{
			name:       "set normalizes",
			val:        cty.SetVal([]cty.Value{cty.StringVal("gpu"), cty.StringVal("canary")}),
			wantKnown:  true,
			wantTokens: []string{"canary", "gpu"},
		},
		{
			name:       "tuple normalizes",
			val:        cty.TupleVal([]cty.Value{cty.StringVal("gpu")}),
			wantKnown:  true,
			wantTokens: []string{"gpu"},
		},
		{
			name:         "wholly unknown allowed",
			val:          cty.UnknownVal(cty.List(cty.String)),
			allowUnknown: true,
			wantKnown:    false,
		},
		{
			name:    "wholly unknown rejected",
			val:     cty.UnknownVal(cty.List(cty.String)),
			wantErr: "must be wholly known",
		},
		{
			name:         "typed unknown element allowed",
			val:          cty.ListVal([]cty.Value{cty.UnknownVal(cty.String)}),
			allowUnknown: true,
			wantKnown:    false,
		},
		{
			name:         "dynamic unknown element allowed",
			val:          cty.TupleVal([]cty.Value{cty.UnknownVal(cty.DynamicPseudoType)}),
			allowUnknown: true,
			wantKnown:    false,
		},
		{
			name:    "typed unknown element rejected",
			val:     cty.ListVal([]cty.Value{cty.UnknownVal(cty.String)}),
			wantErr: "must be wholly known",
		},
		{
			name:    "null element rejected",
			val:     cty.ListVal([]cty.Value{cty.NullVal(cty.String)}),
			wantErr: "elements must not be null",
		},
		{
			name:    "non-string element rejected",
			val:     cty.TupleVal([]cty.Value{cty.NumberIntVal(3)}),
			wantErr: "elements must be strings",
		},
		{
			name:    "non-collection rejected",
			val:     cty.StringVal("gpu"),
			wantErr: "must be a list of strings",
		},
		{
			name:    "illegal known token rejected",
			val:     cty.ListVal([]cty.Value{cty.StringVal("bad,taint")}),
			wantErr: "invalid taint/toleration token",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tokens, known, err := EvalTolerationsValue(tc.val, "worker \"w\"", tc.allowUnknown)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantKnown, known)
			require.Equal(t, tc.wantTokens, tokens)
		})
	}
}
