//go:build windows

package runtime

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	corespec "github.com/lonegunmanb/sofa/nib/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHostEngineRunGatekeepersCmdWrapperGoTestRunZeroMatch(t *testing.T) {
	ws := t.TempDir()
	binDir := t.TempDir()
	fakeGo := filepath.Join(binDir, "go.cmd")
	script := "@echo off\r\necho PASS\r\necho testing: warning: no tests to run 1>&2\r\nexit /b 0\r\n"
	require.NoError(t, os.WriteFile(fakeGo, []byte(script), 0o755))
	eng := newGuardTestHostEngine(t, binDir)
	failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(ws), []corespec.GatekeeperConfig{{
		Name:           "cmd-unit",
		Command:        []string{"cmd", "/c", "go test -run TestFoo ."},
		WorkingDir:     ".",
		Timeout:        "20s",
		ExpectExitCode: 0,
	}})
	require.NoError(t, err)
	require.NotNil(t, failure)
	assert.Contains(t, failure.Stdout+failure.Stderr, goTestNoTestsWarning)
	assert.Contains(t, failure.Message, "go test -run")
}
