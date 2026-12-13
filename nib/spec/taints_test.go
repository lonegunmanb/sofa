package spec

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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
