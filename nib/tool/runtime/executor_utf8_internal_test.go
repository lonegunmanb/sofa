package runtime

import (
	"encoding/json"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildInvocationResultSanitizesExternalToolOutput(t *testing.T) {
	t.Parallel()
	output := json.RawMessage("{\"text\":\"raw \xff output\"}")

	result, failure := buildInvocationResult(ToolBinding{
		Spec: ToolSpecDTO{ID: "external-echo", Kind: "external_tool"},
	}, json.RawMessage(`{}`), invocationOutput{json: output})

	require.Nil(t, failure)
	assert.True(t, utf8.ValidString(result.ToolOutput.TextResultForLLM))
	assert.Equal(t, "{\"text\":\"raw \uFFFD output\"}", result.ToolOutput.TextResultForLLM)
	assert.Equal(t, output, result.OutputJSON)
}
