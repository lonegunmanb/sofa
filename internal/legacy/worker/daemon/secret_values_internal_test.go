package daemon

import (
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"

	"github.com/stretchr/testify/assert"
	"testing"
)

// TestBuildRequestRedactorIncludesSensitiveVarValues is the slice-075 redaction seam: sensitive
// *input variable* values travel as plain strings (not env names), so they must be registered with
// the redactor independently of SecretKeys/ResolvedEnv.
func TestBuildRequestRedactorIncludesSensitiveVarValues(t *testing.T) {
	const sensitiveVarValue = "sk-live-plan-var-0123456789"

	r := buildRequestRedactor(nil, nil, nibexecutor.AuthConfig{}, nil, []string{sensitiveVarValue})

	out := r.Scrub("the harness echoed " + sensitiveVarValue + " back")
	assert.NotContains(t, out, sensitiveVarValue)
	assert.Contains(t, out, "[redacted]")
}

// TestBuildRequestRedactorKeepsEnvAndVarSecrets ensures the new seam is additive: env-derived
// secrets keep being scrubbed alongside plan variable values.
func TestBuildRequestRedactorKeepsEnvAndVarSecrets(t *testing.T) {
	const (
		envValue = "env-secret-value-abc"
		varValue = "var-secret-value-xyz"
	)

	r := buildRequestRedactor(
		[]string{"SOME_TOKEN"},
		map[string]string{"SOME_TOKEN": envValue},
		nibexecutor.AuthConfig{},
		nil,
		[]string{varValue},
	)

	for _, value := range []string{envValue, varValue} {
		out := r.Scrub("echo " + value)
		assert.NotContains(t, out, value)
	}
}

// TestBuildRequestRedactorEmptySecretValuesIsNoop keeps the existing redactor behaviour when no
// sensitive plan variables were declared.
func TestBuildRequestRedactorEmptySecretValuesIsNoop(t *testing.T) {
	const envValue = "env-only-secret-value"

	r := buildRequestRedactor([]string{"K"}, map[string]string{"K": envValue}, nibexecutor.AuthConfig{}, nil, nil)
	assert.Equal(t, "hello world", r.Scrub("hello world"))
	assert.NotContains(t, r.Scrub("token "+envValue), envValue)
}
