package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeSkillManifest(t *testing.T, root, rel, name string) {
	t.Helper()
	dir := filepath.Join(root, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "SKILL.md"),
		[]byte("---\nname: "+name+"\n---\nCheck.\n"),
		0o600,
	))
}

func TestPrepareSessionSkillsContainerModeNormalizesLegacySystemPaths(t *testing.T) {
	t.Parallel()
	imports := t.TempDir()
	bundle := t.TempDir()
	workspace := t.TempDir()
	stageRoot := t.TempDir()
	writeSkillManifest(t, imports, "shared/review", "review")
	writeSkillManifest(t, bundle, "config/skills/bundle_review", "bundle_review")

	t.Run("legacy import spelling maps to canonical harness dir", func(t *testing.T) {
		out, err := prepareSessionSkills(sessionSkillsInput{
			ImportsDir:       imports,
			WorkspaceDir:     workspace,
			StageRootDir:     stageRoot,
			Skills:           []string{"review"},
			SkillDirectories: []string{"/.sofa/imports/shared"},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"review"}, out.Skills)
		assert.Equal(t, []string{"/.sofa/ro/imports/shared"}, out.SkillDirectories)
	})

	t.Run("canonical import spelling maps to canonical harness dir", func(t *testing.T) {
		out, err := prepareSessionSkills(sessionSkillsInput{
			ImportsDir:       imports,
			WorkspaceDir:     workspace,
			StageRootDir:     stageRoot,
			Skills:           []string{"review"},
			SkillDirectories: []string{"/.sofa/ro/imports/shared"},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"review"}, out.Skills)
		assert.Equal(t, []string{"/.sofa/ro/imports/shared"}, out.SkillDirectories)
	})

	t.Run("direct legacy bundle input maps to canonical bundle dir", func(t *testing.T) {
		out, err := prepareSessionSkills(sessionSkillsInput{
			BundleDir:        bundle,
			WorkspaceDir:     workspace,
			ImportsDir:       imports,
			StageRootDir:     stageRoot,
			Skills:           []string{"bundle_review"},
			SkillDirectories: []string{"/.sofa/bundle/config/skills"},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"bundle_review"}, out.Skills)
		assert.Equal(t, []string{"/.sofa/ro/bundle/config/skills"}, out.SkillDirectories)
	})

	t.Run("lookalike prefix stays unchanged", func(t *testing.T) {
		out, err := prepareSessionSkills(sessionSkillsInput{
			ImportsDir:       imports,
			WorkspaceDir:     workspace,
			StageRootDir:     stageRoot,
			SkillDirectories: []string{"/.sofa/imports-evil/shared"},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"/.sofa/imports-evil/shared"}, out.SkillDirectories)
	})

	t.Run("disabled skill stages under canonical skills root", func(t *testing.T) {
		writeSkillManifest(t, imports, "shared/other", "other")
		out, err := prepareSessionSkills(sessionSkillsInput{
			ImportsDir:       imports,
			WorkspaceDir:     workspace,
			StageRootDir:     stageRoot,
			Skills:           []string{"review", "other"},
			DisabledSkills:   []string{"other"},
			SkillDirectories: []string{"/.sofa/imports/shared"},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"review"}, out.Skills)
		require.Len(t, out.SkillDirectories, 1)
		assert.Equal(t, "/.sofa/ro/skills/dir-00", out.SkillDirectories[0])
		assert.NotEmpty(t, out.HostSkillsDir)
	})
}
