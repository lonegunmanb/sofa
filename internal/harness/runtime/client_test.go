package runtime_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSanitizeHostBaseEnvTable(t *testing.T) {
	t.Parallel()

	t.Run("strips control tokens and preserves order", func(t *testing.T) {
		t.Parallel()
		in := []string{
			"PATH=/usr/local/bin:/usr/bin",
			"APP_API_TOKEN=app-secret",
			"SOFA_KEEP=1",
			"SOFA_API_TOKEN=sofa-secret",
			"SOFA_HARNESS_PLUGIN=copilot",
			"PLUGIN_X=plugin-secret",
			"PLUGIN_=empty-suffix",
			"GIT_DIR=/tmp/gitdir",
			"GIT_WORK_TREE=/tmp/worktree",
			"GIT_INDEX_FILE=/tmp/index",
			"GIT_TERMINAL_PROMPT=0",
			"SYSTEMROOT=C:\\Windows",
			"USERPROFILE=C:\\Users\\dev",
			"HOME=/home/dev",
		}
		got := runtime.SanitizeHostBaseEnv(in)
		assert.Equal(t, []string{
			"PATH=/usr/local/bin:/usr/bin",
			"SOFA_KEEP=1",
			"SYSTEMROOT=C:\\Windows",
			"USERPROFILE=C:\\Users\\dev",
			"HOME=/home/dev",
		}, got)
	})

	t.Run("key comparison is case-insensitive", func(t *testing.T) {
		t.Parallel()
		in := []string{
			"path=/bin",
			"App_Api_Token=x",
			"sofa_api_token=y",
			"plugin_lower=z",
			"git_dir=d",
			"Git_Terminal_Prompt=1",
		}
		assert.Equal(t, []string{"path=/bin"}, runtime.SanitizeHostBaseEnv(in))
	})

	t.Run("nil yields empty non-nil slice", func(t *testing.T) {
		t.Parallel()
		got := runtime.SanitizeHostBaseEnv(nil)
		require.NotNil(t, got)
		assert.Empty(t, got)
	})

	t.Run("malformed entries without equals are preserved", func(t *testing.T) {
		t.Parallel()
		got := runtime.SanitizeHostBaseEnv([]string{"PATH=/bin", "JUST_A_FLAG", "=emptykey"})
		assert.Equal(t, []string{"PATH=/bin", "JUST_A_FLAG", "=emptykey"}, got)
	})

	t.Run("values containing equals are preserved verbatim", func(t *testing.T) {
		t.Parallel()
		got := runtime.SanitizeHostBaseEnv([]string{"PATH=/bin", "SOME_KEY=a=b=c"})
		assert.Equal(t, []string{"PATH=/bin", "SOME_KEY=a=b=c"}, got)
	})
}

func TestNewHostSubprocessOpenerHandshakeAndCapabilities(t *testing.T) {
	pluginBin := buildLocalLoopbackPlugin(t)
	workDir := t.TempDir()

	baseEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"SOFA_KEEP=visible",
		"SOFA_API_TOKEN=must-be-stripped",
		"PLUGIN_COPILOT=must-be-stripped",
	}
	opener, err := runtime.NewHostSubprocessOpener(pluginBin, workDir, baseEnv, runtime.OpenerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	caps, err := opener.Capabilities(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "loopback", caps.HarnessName)
	assert.Equal(t, uint32(1), caps.ProtocolVersion)

	sess, err := opener.Open(t.Context(), runtime.SessionConfig{SessionID: "host-opener-session", Model: "loopback-model"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sess.Close(t.Context()) })

	envRes, err := sess.ReadMCPResource(t.Context(), "loopback", "loopback://env")
	require.NoError(t, err)
	require.Len(t, envRes, 1)
	var pluginEnv []string
	require.NoError(t, json.Unmarshal([]byte(envRes[0].Text), &pluginEnv))

	envKeys := make(map[string]string, len(pluginEnv))
	for _, entry := range pluginEnv {
		key, value, _ := strings.Cut(entry, "=")
		envKeys[key] = value
	}
	assert.Equal(t, "visible", envKeys["SOFA_KEEP"])
	assert.NotEmpty(t, envKeys["PATH"], "plugin must inherit PATH")
	for _, stripped := range []string{"SOFA_API_TOKEN", "PLUGIN_COPILOT"} {
		_, present := envKeys[stripped]
		assert.False(t, present, "%s must be stripped from the host plugin environment", stripped)
	}

	cwdRes, err := sess.ReadMCPResource(t.Context(), "loopback", "loopback://cwd")
	require.NoError(t, err)
	require.Len(t, cwdRes, 1)
	var gotCwd string
	require.NoError(t, json.Unmarshal([]byte(cwdRes[0].Text), &gotCwd))
	wantCwd, err := filepath.Abs(workDir)
	require.NoError(t, err)
	// macOS resolves tmp dirs through /private symlinks; compare resolved paths when possible.
	if resolved, evalErr := filepath.EvalSymlinks(gotCwd); evalErr == nil {
		if wantResolved, wantErr := filepath.EvalSymlinks(wantCwd); wantErr == nil {
			wantCwd = wantResolved
		}
		gotCwd = resolved
	}
	assert.Equal(t, wantCwd, gotCwd)
}

func TestNewHostSubprocessOpenerRejectsEmptyBinary(t *testing.T) {
	t.Parallel()
	_, err := runtime.NewHostSubprocessOpener("  ", t.TempDir(), nil, runtime.OpenerOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path")
}
