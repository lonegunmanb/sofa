package runner_test

import (
	"encoding/binary"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/assert"
)

func utf16LEStringForPromptTest(s string) string {
	units := utf16.Encode([]rune(s))
	raw := make([]byte, len(units)*2)
	for i, unit := range units {
		binary.LittleEndian.PutUint16(raw[i*2:], unit)
	}
	return string(raw)
}

func TestFormatGatekeeperFailurePromptSanitizesEvidence(t *testing.T) {
	t.Parallel()

	prompt := runner.FormatGatekeeperFailurePromptForTest(&runtime.GatekeeperFailure{
		Name:             "lint\xff",
		Command:          []string{"sh", "-c", "printf '\xff'"},
		ExitCode:         2,
		ExpectedExitCode: 0,
		DirtyFiles:       []string{"a\xffb.txt"},
		Stdout:           "out \xff\n",
		Stderr:           utf16LEStringForPromptTest("wsl: boom\n\x00"),
	})

	assert.True(t, utf8.ValidString(prompt), "the rework prompt must be marshable: %q", prompt)
	assert.Contains(t, prompt, "lint\uFFFD")
	assert.Contains(t, prompt, "a\uFFFDb.txt")
	assert.Contains(t, prompt, "out \uFFFD")
	assert.Contains(t, prompt, "wsl: boom", "UTF-16LE gatekeeper stderr must decode to readable text")
	assert.NotContains(t, prompt, "\x00")
}

func TestFormatGatekeeperFailurePromptPreservesValidText(t *testing.T) {
	t.Parallel()

	failure := &runtime.GatekeeperFailure{
		Name:             "unit",
		Command:          []string{"sh", "-c", "false"},
		ExitCode:         1,
		ExpectedExitCode: 0,
		Stdout:           "all good\n",
		Stderr:           "first failure line\n",
	}
	assert.Equal(t,
		"Gatekeeper \"unit\" failed:\n"+
			"- command: sh -c false\n"+
			"- exit_code: 1 (expected 0, timed_out=false)\n"+
			"- stdout:\nall good\n"+
			"- stderr:\nfirst failure line",
		runner.FormatGatekeeperFailurePromptForTest(failure),
	)
}
