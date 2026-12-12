package spec

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestValidateTaintToken(t *testing.T) {
	valid := []string{
		"gpu",
		"maintenance",
		"node.sofa.io/upgrading:v2",
		"canary_01",
		"gpu-0",
		"A",
		"0abc",
		strings.Repeat("a", 128),
	}
	for _, token := range valid {
		t.Run("valid/"+token, func(t *testing.T) {
			require.NoError(t, ValidateTaintToken(token))
		})
	}

	invalid := []string{
		"",
		" leading",
		"has space",
		"a,b",
		"-starts-with-dash",
		".dot",
		"_underscore",
		"",
		strings.Repeat("a", 129),
	}
	for _, token := range invalid {
		if token == "" || token == strings.Repeat("a", 129) {
			continue
		}
		t.Run("invalid/"+token, func(t *testing.T) {
			require.Error(t, ValidateTaintToken(token))
		})
	}

	require.Error(t, ValidateTaintToken(""), "empty token must be rejected")
	require.ErrorContains(t, ValidateTaintToken(strings.Repeat("a", 129)), "128 characters")
}

func TestNormalizeTaintSet(t *testing.T) {
	normalized, err := NormalizeTaintSet([]string{"gpu", "canary", "gpu"})
	require.NoError(t, err)
	require.Equal(t, []string{"canary", "gpu"}, normalized)

	normalized, err = NormalizeTaintSet(nil)
	require.NoError(t, err)
	require.Nil(t, normalized)

	normalized, err = NormalizeTaintSet([]string{})
	require.NoError(t, err)
	require.Nil(t, normalized)

	_, err = NormalizeTaintSet([]string{"gpu", "bad taint!"})
	require.ErrorContains(t, err, "invalid taint/toleration token")

	unique := make([]string, 0, MaxTaintsPerEntity)
	for i := 0; i < MaxTaintsPerEntity; i++ {
		unique = append(unique, fmt.Sprintf("tok-%02d", i))
	}

	duplicated := append(append([]string{}, unique...), unique[0], unique[1])
	normalized, err = NormalizeTaintSet(duplicated)
	require.NoError(t, err, "duplicates must not count toward the cap")
	require.Len(t, normalized, MaxTaintsPerEntity)

	over := append(append([]string{}, unique...), "zzz-over-limit")
	_, err = NormalizeTaintSet(over)
	require.ErrorContains(t, err, "exceeds maximum of 64 entries")
}

func TestToleratesAll(t *testing.T) {
	tests := []struct {
		name        string
		tolerations []string
		taints      []string
		want        bool
	}{
		{name: "untainted worker accepts nil tolerations", tolerations: nil, taints: nil, want: true},
		{name: "untainted worker accepts empty tolerations", tolerations: []string{}, taints: []string{}, want: true},
		{name: "untainted worker accepts any tolerations", tolerations: []string{"gpu"}, taints: nil, want: true},
		{name: "empty tolerations rejects taint", tolerations: []string{}, taints: []string{"a"}, want: false},
		{name: "nil tolerations rejects taint", tolerations: nil, taints: []string{"a"}, want: false},
		{name: "disjoint toleration rejected", tolerations: []string{"b"}, taints: []string{"a"}, want: false},
		{name: "equal toleration accepted", tolerations: []string{"a"}, taints: []string{"a"}, want: true},
		{name: "superset toleration accepted", tolerations: []string{"a", "b"}, taints: []string{"a"}, want: true},
		{name: "subset toleration rejected", tolerations: []string{"a"}, taints: []string{"a", "b"}, want: false},
		{name: "both taints required", tolerations: []string{"a", "b", "c"}, taints: []string{"b", "a"}, want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, ToleratesAll(tc.tolerations, tc.taints))
		})
	}
}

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
