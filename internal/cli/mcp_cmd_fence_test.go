package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const mcpFenceTestPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}

model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
  api_key  = "literal-token"
}

harness "scripted" {}

worker "build" {
  upstream      = source.project
  model         = "gpt-5-mini"
  system_prompt = "ship it"
}
`

func setupLocalAuthoringWorkspace(t *testing.T) (string, *localAuthoringTools) {
	t.Helper()
	root := t.TempDir()
	cfgDir := filepath.Join(root, "cfg")
	require.NoError(t, os.MkdirAll(cfgDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "main.sofa.hcl"), []byte(mcpFenceTestPlan), 0o600))
	tools, err := newLocalAuthoringTools(root, "http://127.0.0.1:1", Options{WorkingDir: root}, io.Discard)
	require.NoError(t, err)
	return root, tools
}

func TestLocalAuthoringPlanRefusesDanglingOutputLinksAndPublishesOwnerOnly(t *testing.T) {
	t.Run("explicit out_path dangling symlink is refused without creating its target", func(t *testing.T) {
		root, tools := setupLocalAuthoringWorkspace(t)
		outside := t.TempDir()
		buildDir := filepath.Join(root, "build")
		require.NoError(t, os.MkdirAll(buildDir, 0o750))
		target := filepath.Join(outside, "explicit.sofaplan")
		require.NoError(t, os.Symlink(target, filepath.Join(buildDir, "plan.sofaplan")))

		_, err := tools.plan(context.Background(), localAuthoringArgs{
			Dir:     "cfg",
			OutPath: "build/plan.sofaplan",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot be resolved")
		_, statErr := os.Lstat(target)
		assert.ErrorIs(t, statErr, os.ErrNotExist, "a dangling out_path link must not be followed")
	})

	t.Run("default out_path dangling symlink is refused without creating its target", func(t *testing.T) {
		root, tools := setupLocalAuthoringWorkspace(t)
		outside := t.TempDir()
		target := filepath.Join(outside, "default.sofaplan")
		require.NoError(t, os.Symlink(target, filepath.Join(root, "cfg", defaultLocalPlanFile)))

		_, err := tools.plan(context.Background(), localAuthoringArgs{Dir: "cfg"})
		require.Error(t, err)
		_, statErr := os.Lstat(target)
		assert.ErrorIs(t, statErr, os.ErrNotExist, "a dangling default plan link must not be followed")
	})

	t.Run("replacing a preexisting permissive explicit archive yields owner-only mode", func(t *testing.T) {
		root, tools := setupLocalAuthoringWorkspace(t)
		outDir := filepath.Join(root, "out")
		require.NoError(t, os.MkdirAll(outDir, 0o750))
		dst := filepath.Join(outDir, "plan.sofaplan")
		require.NoError(t, os.WriteFile(dst, []byte("old-permissive-archive"), 0o600))
		require.NoError(t, os.Chmod(dst, 0o644))

		result, err := tools.plan(context.Background(), localAuthoringArgs{
			Dir:     "cfg",
			OutPath: "out/plan.sofaplan",
		})
		require.NoError(t, err)
		payload, ok := result.Payload.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, filepath.Join(root, "out", "plan.sofaplan"), payload["plan_path"])
		info, statErr := os.Stat(dst)
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	})

	t.Run("replacing a preexisting permissive default archive yields owner-only mode", func(t *testing.T) {
		root, tools := setupLocalAuthoringWorkspace(t)
		dst := filepath.Join(root, "cfg", defaultLocalPlanFile)
		require.NoError(t, os.WriteFile(dst, []byte("old-permissive-archive"), 0o600))
		require.NoError(t, os.Chmod(dst, 0o644))

		result, err := tools.plan(context.Background(), localAuthoringArgs{Dir: "cfg"})
		require.NoError(t, err)
		payload, ok := result.Payload.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, dst, payload["plan_path"])
		info, statErr := os.Stat(dst)
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	})
}
