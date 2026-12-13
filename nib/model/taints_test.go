package model_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

func TestValidateTaintToken(t *testing.T) {
	for _, token := range []string{"gpu", "node.sofa.io/upgrading:v2", "canary_01", "0abc", strings.Repeat("a", 128)} {
		require.NoError(t, model.ValidateTaintToken(token), token)
	}
	for _, token := range []string{"", " leading", "has space", "a,b", "-dash", ".dot", "_under", strings.Repeat("a", 129)} {
		require.Error(t, model.ValidateTaintToken(token), token)
	}
}

func TestNormalizeTaints(t *testing.T) {
	normalized, err := model.NormalizeTaints([]string{"gpu", "canary", "gpu"})
	require.NoError(t, err)
	require.Equal(t, []string{"canary", "gpu"}, normalized)

	normalized, err = model.NormalizeTaints(nil)
	require.NoError(t, err)
	require.Nil(t, normalized)

	_, err = model.NormalizeTaints([]string{"gpu", "bad token"})
	require.ErrorContains(t, err, "invalid taint/toleration token")

	unique := make([]string, 0, model.MaxTaintsPerEntity)
	for i := 0; i < model.MaxTaintsPerEntity; i++ {
		unique = append(unique, fmt.Sprintf("tok-%02d", i))
	}
	normalized, err = model.NormalizeTaints(append(append([]string{}, unique...), unique[0]))
	require.NoError(t, err)
	require.Len(t, normalized, model.MaxTaintsPerEntity)

	_, err = model.NormalizeTaints(append(append([]string{}, unique...), "zzz-over"))
	require.ErrorContains(t, err, "exceeds maximum")
}

func TestToleratesAll(t *testing.T) {
	require.True(t, model.ToleratesAll(nil, nil))
	require.True(t, model.ToleratesAll(nil, []string{}))
	require.True(t, model.ToleratesAll([]string{"gpu", "canary"}, []string{"gpu"}))
	require.False(t, model.ToleratesAll([]string{"gpu"}, []string{"gpu", "canary"}))
	require.False(t, model.ToleratesAll(nil, []string{"gpu"}))
}

func TestIssueValidationAndJSON(t *testing.T) {
	issue := model.Issue{ID: "i1", Code: "invalid", Message: "bad input", RepairHint: strPtr("fix it")}
	require.NoError(t, issue.Validate())

	raw, err := json.Marshal(issue)
	require.NoError(t, err)
	var encoded map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &encoded))
	for _, key := range []string{"id", "code", "message", "repair_hint"} {
		require.Contains(t, encoded, key)
	}

	require.Error(t, model.Issue{Message: "bad"}.Validate())
	require.Error(t, model.Issue{Code: "invalid"}.Validate())
	require.Error(t, model.Issue{Code: " ", Message: "bad"}.Validate())
}

func strPtr(value string) *string { return &value }
