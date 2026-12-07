package main

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRun(t *testing.T) {
	validSpec := filepath.Join("..", "..", "internal", "specgen", "testdata", "valid")
	invalidSpec := filepath.Join("..", "..", "internal", "specgen", "testdata", "invalid_self_callback")

	t.Run("missing spec is a usage error", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		assert.Equal(t, exitUsage, run(nil, &stdout, &stderr))
		assert.Contains(t, stderr.String(), "--spec is required")
	})

	t.Run("check accepts a valid spec", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		assert.Equal(t, exitOK, run([]string{"--spec", validSpec, "--check"}, &stdout, &stderr))
		assert.Empty(t, stderr.String())
		assert.Contains(t, stdout.String(), "MergeActor: ")
		assert.Contains(t, stdout.String(), "4 action(s)")
	})

	t.Run("check rejects an invalid spec with positioned findings", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		assert.Equal(t, exitFinding, run([]string{"--spec", invalidSpec, "--check"}, &stdout, &stderr))
		assert.Contains(t, stderr.String(), "[SPEC006]")
		assert.Contains(t, stderr.String(), "violation(s)")
		assert.Empty(t, stdout.String())
	})

	t.Run("unknown spec path is a finding", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		assert.Equal(t, exitFinding, run([]string{"--spec", filepath.Join(validSpec, "nope.go"), "--check"}, &stdout, &stderr))
		assert.Contains(t, stderr.String(), "sofa-spec-gen: ")
	})

	t.Run("reserved backends fail closed on presence, not value", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{"go-out non-empty", []string{"--go-out", t.TempDir()}, "slice 125"},
			{"go-out empty", []string{"--go-out="}, "slice 125"},
			{"tla-out non-empty", []string{"--tla-out", "verification/tla"}, "slice 126"},
			{"tla-out empty", []string{"--tla-out="}, "slice 126"},
			{"compose true", []string{"--compose"}, "slice 129"},
			{"compose false", []string{"--compose=false"}, "slice 129"},
			{"compose explicit true", []string{"--compose=true"}, "slice 129"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var stdout, stderr bytes.Buffer
				args := append([]string{"--spec", validSpec, "--check"}, tc.args...)
				assert.Equal(t, exitUsage, run(args, &stdout, &stderr), "explicitly supplied reserved flag must fail closed")
				assert.Contains(t, stderr.String(), tc.want)
				assert.Empty(t, stdout.String())
			})
		}
	})

	t.Run("absent reserved backends stay accepted", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		assert.Equal(t, exitOK, run([]string{"--spec", validSpec, "--check"}, &stdout, &stderr))
		assert.Empty(t, stderr.String())
	})
}
