package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/harness/verify"
)

func TestHarnessVerifyCommandRegisteredWithFlags(t *testing.T) {
	root := newRootCommand()
	command, _, err := root.Find([]string{"harness", "verify"})
	require.NoError(t, err)
	assert.Equal(t, "verify", command.Name())
	assert.NotNil(t, command.Flags().Lookup("skip-llm-chaos"))
	assert.NotNil(t, command.Flags().Lookup("provider-type"))
	assert.NotNil(t, command.Flags().Lookup("json"))
	assert.NotNil(t, command.Flags().Lookup("wire-api"))
	assert.Equal(t, "openai", command.Flags().Lookup("provider-type").DefValue)
}

func TestHarnessVerifyCommandFailurePrintsReportAndExitsOne(t *testing.T) {
	plugin := t.TempDir() + "/missing-plugin"
	var stdout, stderr bytes.Buffer
	code := runMain([]string{"harness", "verify", plugin, "--skip-llm-chaos"}, &stdout, &stderr)
	assert.Equal(t, 1, code)
	assert.Contains(t, stdout.String(), "FAIL")
	assert.Contains(t, stdout.String(), "launch_failed")
	assert.Contains(t, stderr.String(), "harness verification failed")
}

func TestHarnessVerifyCommandJSONAndProviderFlag(t *testing.T) {
	plugin := t.TempDir() + "/missing-plugin"
	command := newRootCommand()
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"harness", "verify", plugin, "--skip-llm-chaos", "--json"})
	err := command.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "harness verification failed")

	var result verify.VerifyResult
	require.NoError(t, json.Unmarshal(out.Bytes(), &result))
	assert.False(t, result.Passed)
	assert.Equal(t, plugin, result.PluginPath)
	assert.NotNil(t, result.Static)
	assert.Nil(t, result.Chaos)

	command = newRootCommand()
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"harness", "verify", plugin, "--provider-type", "bogus", "--skip-llm-chaos"})
	err = command.Execute()
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "unsupported provider type"))

	command = newRootCommand()
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"harness", "verify", plugin, "--wire-api", "bogus", "--skip-llm-chaos"})
	err = command.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported wire API")
}
