package cli_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/lonegunmanb/sofa/internal/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRootVersionIsWired(t *testing.T) {
	root := cli.NewCommand(cli.Options{})
	assert.Equal(t, version.Version, root.Version)
}

func TestCLIReportsVersion(t *testing.T) {
	oldVersion, oldCommit, oldDate := version.Version, version.Commit, version.Date
	t.Cleanup(func() { version.Version, version.Commit, version.Date = oldVersion, oldCommit, oldDate })
	version.Version = "v9.8.7"
	version.Commit = "deadbee"
	version.Date = "2026-12-10T12:00:00Z"

	t.Run("--version flag", func(t *testing.T) {
		var out, errOut bytes.Buffer
		code := cli.Run(t.Context(), []string{"--version"}, nil, &out, &errOut, cli.Options{})
		require.Equal(t, cli.ExitSuccess, code, errOut.String())
		assert.Equal(t, "sofa version v9.8.7\n", out.String())
	})

	t.Run("text subcommand", func(t *testing.T) {
		var out, errOut bytes.Buffer
		code := cli.Run(t.Context(), []string{"version"}, nil, &out, &errOut, cli.Options{})
		require.Equal(t, cli.ExitSuccess, code, errOut.String())
		assert.Equal(t, "sofa v9.8.7 (commit=deadbee, date=2026-12-10T12:00:00Z)\n", out.String())
	})

	t.Run("json subcommand", func(t *testing.T) {
		var out, errOut bytes.Buffer
		code := cli.Run(t.Context(), []string{"version", "--json"}, nil, &out, &errOut, cli.Options{})
		require.Equal(t, cli.ExitSuccess, code, errOut.String())
		var got map[string]string
		require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(out.String())), &got))
		assert.Equal(t, map[string]string{
			"version": "v9.8.7",
			"commit":  "deadbee",
			"date":    "2026-12-10T12:00:00Z",
		}, got)
	})
}
