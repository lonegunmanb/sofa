package model_test

import (
	"testing"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

func TestSecretRefHarnessEnvScopeValidation(t *testing.T) {
	t.Parallel()

	ref := model.SecretRef{
		Name:   "SOFA_PROXY_URL",
		Source: "SOFA_PROXY_URL",
		Scope:  model.SecretScopeHarnessEnv,
	}
	require.NoError(t, ref.Validate())

	unknown := ref
	unknown.Scope = "future_scope"
	require.Error(t, unknown.Validate())
}
