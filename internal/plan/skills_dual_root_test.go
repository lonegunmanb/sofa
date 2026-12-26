package plan

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClassifyContainerSkillPathAllowsDualRootImports(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		"/.sofa/ro/imports",
		"/.sofa/ro/imports/skills",
		"/.sofa/ro/imports/skills/example/SKILL.md",
		"/.sofa/imports",
		"/.sofa/imports/skills/example/SKILL.md",
		"/workspace",
		"/workspace/skills/example/SKILL.md",
	} {
		got, matched, err := classifyContainerSkillPath(raw, "worker.w", raw)
		require.NoError(t, err, raw)
		assert.True(t, matched, raw)
		assert.Equal(t, raw, got, raw)
	}
}

func TestClassifyContainerSkillPathRejectsNonImportContainerRoots(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		"/.sofa/ro/bundle",
		"/.sofa/ro/bundle/skills/example",
		"/.sofa/ro/imports-evil",
		"/.sofa/ro/imports-evil/skills/example",
		"/.sofa/rw/artifacts",
		"/.sofa/rw/artifacts/skills/example",
		"/.sofa/artifacts/skills/example",
	} {
		got, matched, err := classifyContainerSkillPath(raw, "worker.w", raw)
		require.NoError(t, err, raw)
		assert.False(t, matched, raw)
		assert.Empty(t, got, raw)
	}
}

func TestClassifyContainerSkillPathRejectsCleanEscape(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		"/.sofa/ro/imports/../bundle",
		"/.sofa/ro/imports/sub/../../bundle",
		"/.sofa/imports/../bundle",
	} {
		_, matched, err := classifyContainerSkillPath(raw, "worker.w", raw)
		require.Error(t, err, raw)
		assert.True(t, matched, raw)
		assert.Contains(t, err.Error(), "escapes container path", raw)
	}
}
