package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNibUsageDispatchReturnsExitTwo(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		wantStderr string
	}{
		{
			name:       "wait extra positional",
			args:       []string{"wait", "task-id", "accidental-extra"},
			wantStderr: "accepts 1 arg(s)",
		},
		{
			name:       "harness verify extra positional",
			args:       []string{"harness", "verify", "plugin-path", "accidental-extra"},
			wantStderr: "accepts 1 arg(s)",
		},
		{
			name:       "unknown root command",
			args:       []string{"nonexistent-command"},
			wantStderr: "unknown command",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runNibMain(t, tc.args...)
			assert.Equal(t, 2, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, tc.wantStderr)
		})
	}
}

func TestNibHelpExitZeroAndRuntimeFailureExitOne(t *testing.T) {
	t.Run("explicit help", func(t *testing.T) {
		code, stdout, stderr := runNibMain(t, "--help")
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		assert.Contains(t, stdout, "Usage:")
	})
	t.Run("runtime failure", func(t *testing.T) {
		plugin := t.TempDir() + "/missing-plugin"
		code, _, stderr := runNibMain(t, "harness", "verify", plugin, "--skip-llm-chaos")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "harness verification failed")
	})
}
