package cli_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/lonegunmanb/sofa/nib/harness/verify"
)

func TestPluginVerifyCommandRegisteredWithFlags(t *testing.T) {
	root := cli.NewCommand(cli.Options{})
	command, _, err := root.Find([]string{"plugin", "verify"})
	require.NoError(t, err)
	assert.Equal(t, "verify", command.Name())
	assert.NotNil(t, command.Flags().Lookup("skip-llm-chaos"))
	assert.NotNil(t, command.Flags().Lookup("provider-type"))
	assert.NotNil(t, command.Flags().Lookup("json"))
	assert.NotNil(t, command.Flags().Lookup("wire-api"))
	assert.Equal(t, "openai", command.Flags().Lookup("provider-type").DefValue)
}

func TestPluginVerifyCommandFailurePrintsReportAndReturnsError(t *testing.T) {
	plugin := t.TempDir() + "/missing-plugin"
	command := cli.NewCommand(cli.Options{})
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"plugin", "verify", plugin, "--skip-llm-chaos"})
	err := command.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "plugin verification failed")
	assert.Contains(t, out.String(), "FAIL")
	assert.Contains(t, out.String(), plugin)
}

func TestPluginVerifyCommandJSONOutput(t *testing.T) {
	plugin := t.TempDir() + "/missing-plugin"
	command := cli.NewCommand(cli.Options{})
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"plugin", "verify", plugin, "--skip-llm-chaos", "--json"})
	err := command.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "plugin verification failed")

	var result verify.VerifyResult
	require.NoError(t, json.Unmarshal(out.Bytes(), &result))
	assert.False(t, result.Passed)
	assert.Equal(t, plugin, result.PluginPath)
	assert.NotNil(t, result.Static)
	assert.Nil(t, result.Chaos)
}

func TestPluginVerifyCommandRejectsUnsupportedWireAPI(t *testing.T) {
	plugin := t.TempDir() + "/missing-plugin"
	command := cli.NewCommand(cli.Options{})
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"plugin", "verify", plugin, "--wire-api", "bogus", "--skip-llm-chaos"})
	err := command.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported wire API")
}
