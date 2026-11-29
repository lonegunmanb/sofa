package cli_test

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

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
