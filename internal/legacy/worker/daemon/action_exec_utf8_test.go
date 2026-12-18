package daemon_test

import (
	"context"
	"os"
	"testing"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultActionContainerExecSanitizesInvalidUTF8Stdio(t *testing.T) {
	if os.Getenv("SOFA_TEST_ACTION_EXEC_INVALID_UTF8") == "1" {
		_, _ = os.Stdout.Write([]byte{'o', 'u', 't', ' ', 0xff, '\n'})
		_, _ = os.Stderr.Write([]byte{'e', 'r', 'r', ' ', 0xfe, '\n'})
		os.Exit(0)
	}
	t.Setenv("SOFA_TEST_ACTION_EXEC_INVALID_UTF8", "1")

	stdout, stderr, exitCode, err := daemon.DefaultActionContainerExec(
		context.Background(),
		os.Args[0],
		[]string{"-test.run=^TestDefaultActionContainerExecSanitizesInvalidUTF8Stdio$"},
		os.Environ(),
		nil,
	)

	require.NoError(t, err)
	assert.Equal(t, 0, exitCode)
	assert.True(t, utf8.ValidString(stdout))
	assert.True(t, utf8.ValidString(stderr))
	assert.Equal(t, "out \uFFFD\n", stdout)
	assert.Equal(t, "err \uFFFD\n", stderr)
}
