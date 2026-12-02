package cli_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerHelpExposesTempDirFlag(t *testing.T) {
	t.Parallel()

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, cli.Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "--temp-dir")
}

func TestDevWorkerTempDir(t *testing.T) {
	t.Parallel()

	absStateDir := filepath.Join(string(filepath.Separator), "var", "lib", "sofa")

	cases := []struct {
		name     string
		explicit string
		want     string
	}{
		{
			name:     "defaults under state dir",
			explicit: "",
			want:     filepath.Join(absStateDir, "worker-tmp"),
		},
		{
			name:     "blank explicit falls back to default",
			explicit: "   ",
			want:     filepath.Join(absStateDir, "worker-tmp"),
		},
		{
			name:     "explicit overrides default",
			explicit: filepath.Join(string(filepath.Separator), "scratch", "sofa-worker"),
			want:     filepath.Join(string(filepath.Separator), "scratch", "sofa-worker"),
		},
		{
			name:     "explicit value is trimmed",
			explicit: "  /scratch/padded  ",
			want:     filepath.Join(string(filepath.Separator), "scratch", "padded"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, cli.DevWorkerTempDir(absStateDir, tc.explicit))
		})
	}
}

func TestResolveStallTimeoutDefaultsToTenMinutes(t *testing.T) {
	t.Parallel()

	got, err := cli.ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{}))
	require.NoError(t, err)
	assert.Equal(t, 10*time.Minute, got)
}

func TestResolveStallTimeoutFromEnv(t *testing.T) {
	t.Parallel()

	got, err := cli.ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "3m"}))
	require.NoError(t, err)
	assert.Equal(t, 3*time.Minute, got)
}

func TestResolveStallTimeoutEnvValueIsTrimmed(t *testing.T) {
	t.Parallel()

	got, err := cli.ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "  90s  "}))
	require.NoError(t, err)
	assert.Equal(t, 90*time.Second, got)
}

func TestResolveStallTimeoutExplicitZeroDisables(t *testing.T) {
	t.Parallel()

	got, err := cli.ResolveStallTimeout(0, true, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "3m"}))
	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), got, "an explicit --stall-timeout=0 must disable the watchdog")
}

func TestResolveStallTimeoutEnvZeroDisables(t *testing.T) {
	t.Parallel()

	got, err := cli.ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "0"}))
	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), got, "SOFA_STALL_TIMEOUT=0 must disable the watchdog")
}

func TestResolveStallTimeoutFlagOverridesEnv(t *testing.T) {
	t.Parallel()

	got, err := cli.ResolveStallTimeout(45*time.Second, true, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "3m"}))
	require.NoError(t, err)
	assert.Equal(t, 45*time.Second, got)
}

func TestResolveStallTimeoutRejectsNegativeFlag(t *testing.T) {
	t.Parallel()

	_, err := cli.ResolveStallTimeout(-time.Second, true, mapLookupEnv(map[string]string{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--stall-timeout")
}

func TestResolveStallTimeoutRejectsNegativeEnv(t *testing.T) {
	t.Parallel()

	_, err := cli.ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "-5m"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SOFA_STALL_TIMEOUT")
}

func TestResolveStallTimeoutRejectsMalformedEnv(t *testing.T) {
	t.Parallel()

	_, err := cli.ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "garbage"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SOFA_STALL_TIMEOUT")
}

func TestServerHelpExposesStallTimeoutFlag(t *testing.T) {
	t.Parallel()

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, cli.Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "--stall-timeout")
}

func TestServerRejectsNegativeStallTimeoutBeforeStart(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{"server", "--dev", "--stall-timeout=-1s"}, strings.NewReader(""), &outBuf, &errBuf, cli.Options{
		WorkingDir: workDir,
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	assert.NotEqual(t, cli.ExitSuccess, code, "negative --stall-timeout must fail")
	assert.Equal(t, cli.ExitFailure, code)
	assert.Contains(t, errBuf.String(), "--stall-timeout")
	assert.Contains(t, errBuf.String(), ">= 0")

	entries, err := os.ReadDir(workDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "validation must fail before any daemon/state directory work")
}
