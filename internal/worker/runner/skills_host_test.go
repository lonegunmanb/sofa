package runner

import (
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hostSkillFixture lays out a bundle with config/ modules/ external_skills/ skills plus a
// workspace, imports dir, and stage root.
type hostSkillFixture struct {
	bundleDir    string
	workspaceDir string
	importsDir   string
	stageRoot    string
}

func newHostSkillFixture(t *testing.T) *hostSkillFixture {
	t.Helper()
	f := &hostSkillFixture{
		bundleDir:    t.TempDir(),
		workspaceDir: t.TempDir(),
		importsDir:   t.TempDir(),
		stageRoot:    t.TempDir(),
	}
	writeSkill := func(root, name string, exec bool) {
		dir := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		mode := os.FileMode(0o644)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+name+"\n---\n# "+name+"\n"), mode))
	}
	writeSkill(filepath.Join(f.bundleDir, "config", "skills"), "enabled_skill", false)
	writeSkill(filepath.Join(f.bundleDir, "config", "skills"), "disabled_skill", false)
	require.NoError(t, os.MkdirAll(filepath.Join(f.bundleDir, "config", "skills", "enabled_skill", "scripts"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(f.bundleDir, "config", "skills", "enabled_skill", "scripts", "helper.sh"),
		[]byte("#!/bin/sh\necho ok\n"), 0o755))

	writeSkill(filepath.Join(f.bundleDir, "modules"), "module_skill", false)
	writeSkill(filepath.Join(f.bundleDir, "external_skills", "ext_helper"), "ext_helper", false)
	writeSkill(f.importsDir, "import_skill", false)
	writeSkill(f.workspaceDir, "local_skill", false)
	return f
}

func (f *hostSkillFixture) prepare(t *testing.T, in sessionSkillsInput) preparedSessionSkills {
	t.Helper()
	in.HostMode = true
	in.BundleDir = f.bundleDir
	in.WorkspaceDir = f.workspaceDir
	in.ImportsDir = f.importsDir
	in.StageRootDir = f.stageRoot
	out, err := prepareSessionSkills(in)
	require.NoError(t, err)
	return out
}

func TestPrepareSessionSkillsHostModeRelocatesToAbsoluteHostPaths(t *testing.T) {
	f := newHostSkillFixture(t)

	out := f.prepare(t, sessionSkillsInput{SkillDirectories: []string{
		"config/skills",
		"modules",
		"external_skills",
		".sofa/imports",
		"/.sofa/imports",
		"./local",
	}})

	assert.True(t, filepath.IsAbs(out.SkillDirectories[0]), "config/skills must be absolute, got %q", out.SkillDirectories[0])
	assert.Equal(t, filepath.Join(f.bundleDir, "config", "skills"), out.SkillDirectories[0])
	assert.Equal(t, filepath.Join(f.bundleDir, "modules"), out.SkillDirectories[1])
	assert.Equal(t, filepath.Join(f.bundleDir, "external_skills"), out.SkillDirectories[2])
	assert.Equal(t, f.importsDir, out.SkillDirectories[3])
	assert.Equal(t, f.importsDir, out.SkillDirectories[4])
	assert.Equal(t, filepath.Join(f.workspaceDir, "local"), out.SkillDirectories[5])

	for _, dir := range out.SkillDirectories {
		assert.False(t, strings.HasPrefix(dir, "/.sofa/"), "host skill dirs must not carry the container prefix: %q", dir)
	}
}

func TestPrepareSessionSkillsHostModeDisabledStagingUsesAbsoluteStageDir(t *testing.T) {
	f := newHostSkillFixture(t)

	out := f.prepare(t, sessionSkillsInput{
		SkillDirectories: []string{"config/skills"},
		Skills:           []string{"enabled_skill", "disabled_skill"},
		DisabledSkills:   []string{"disabled_skill"},
	})

	require.Len(t, out.SkillDirectories, 1)
	staged := out.SkillDirectories[0]
	assert.True(t, filepath.IsAbs(staged), "staged host dir must be absolute, got %q", staged)
	assert.False(t, strings.HasPrefix(staged, "/.sofa/"), "staged host dir must not use the container prefix")
	assert.True(t, strings.HasPrefix(staged, f.stageRoot), "staged dir %q must live under StageRootDir", staged)

	// The disabled skill must not be staged.
	entries, err := os.ReadDir(staged)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Equal(t, []string{"enabled_skill"}, names)
	assert.NotContains(t, out.Skills, "disabled_skill")
	assert.Contains(t, out.Skills, "enabled_skill")

	// +x must be preserved by copyCleanSkillTree.
	if goruntime.GOOS != "windows" {
		info, statErr := os.Stat(filepath.Join(staged, "enabled_skill", "scripts", "helper.sh"))
		require.NoError(t, statErr)
		assert.NotZero(t, info.Mode().Perm()&0o111, "helper.sh must keep its exec bit")
	}
}

func TestPrepareSessionSkillsHostModeLenientMissingSkill(t *testing.T) {
	f := newHostSkillFixture(t)

	out := f.prepare(t, sessionSkillsInput{
		SkillDirectories: []string{"config/skills"},
		Skills:           []string{"enabled_skill", "missing_skill"},
	})
	assert.Equal(t, []string{"enabled_skill"}, out.Skills)
}

func TestPrepareSessionSkillsContainerModeUnchanged(t *testing.T) {
	f := newHostSkillFixture(t)

	// HostMode false => the historical container relocation is byte-identical.
	out, err := prepareSessionSkills(sessionSkillsInput{
		SkillDirectories: []string{"config/skills", "modules"},
		BundleDir:        f.bundleDir,
		WorkspaceDir:     f.workspaceDir,
		ImportsDir:       f.importsDir,
		StageRootDir:     f.stageRoot,
	})
	require.NoError(t, err)
	require.Len(t, out.SkillDirectories, 2)
	assert.Equal(t, "/.sofa/ro/bundle/config/skills", out.SkillDirectories[0])
	assert.Equal(t, "/.sofa/ro/bundle/modules", out.SkillDirectories[1])
	assert.Empty(t, out.HostSkillsDir)
}

func TestPrepareSessionSkillsHostModeRejectsTraversal(t *testing.T) {
	f := newHostSkillFixture(t)
	_, err := prepareSessionSkills(sessionSkillsInput{
		HostMode:         true,
		SkillDirectories: []string{"../escape"},
		BundleDir:        f.bundleDir,
		WorkspaceDir:     f.workspaceDir,
		ImportsDir:       f.importsDir,
		StageRootDir:     f.stageRoot,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain '..'")
}

// TestPrepareSessionSkillsHostModeRejectsOutsideAbsolutePaths asserts that an absolute host skill
// directory escaping every permitted root is rejected before staging, while the documented
// container mappings (/workspace and both legacy/canonical bundle and imports roots) and
// in-root host paths stay accepted.
func TestPrepareSessionSkillsHostModeRejectsOutsideAbsolutePaths(t *testing.T) {
	f := newHostSkillFixture(t)

	t.Run("outside absolute path is rejected", func(t *testing.T) {
		outside := t.TempDir()
		in := sessionSkillsInput{SkillDirectories: []string{outside}}
		in.HostMode = true
		in.BundleDir = f.bundleDir
		in.WorkspaceDir = f.workspaceDir
		in.ImportsDir = f.importsDir
		in.StageRootDir = f.stageRoot
		_, err := prepareSessionSkills(in)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is outside the permitted host roots")
		assert.Contains(t, err.Error(), strconv.Quote(outside))
	})

	t.Run("container working dir and imports mappings stay accepted", func(t *testing.T) {
		out := f.prepare(t, sessionSkillsInput{SkillDirectories: []string{
			"/workspace",
			"/.sofa/imports",
			"/.sofa/ro/imports",
			"/.sofa/bundle/config/skills",
			"/.sofa/ro/bundle/config/skills",
		}})
		assert.Equal(t, f.workspaceDir, out.SkillDirectories[0])
		assert.Equal(t, f.importsDir, out.SkillDirectories[1])
		assert.Equal(t, f.importsDir, out.SkillDirectories[2])
		assert.Equal(t, filepath.Join(f.bundleDir, "config", "skills"), out.SkillDirectories[3])
		assert.Equal(t, filepath.Join(f.bundleDir, "config", "skills"), out.SkillDirectories[4])
	})

	t.Run("explicit host root paths stay accepted", func(t *testing.T) {
		out := f.prepare(t, sessionSkillsInput{SkillDirectories: []string{
			filepath.Join(f.bundleDir, "modules"),
			filepath.Join(f.importsDir, "import_skill"),
		}})
		assert.Equal(t, filepath.Join(f.bundleDir, "modules"), out.SkillDirectories[0])
		assert.Equal(t, filepath.Join(f.importsDir, "import_skill"), out.SkillDirectories[1])
	})
}

// TestPrepareSessionSkillsHostModeResolvesSymlinkedAncestors asserts that a host skill directory is
// contained by a permitted root *after* resolving symlinks. The earlier repair compared lexical
// paths only, so <bundle>/config/skills/escape/ext_skills passed when escape was a symlink to a
// directory outside every permitted root, and the escaping directory was read and forwarded.
func TestPrepareSessionSkillsHostModeResolvesSymlinkedAncestors(t *testing.T) {
	f := newHostSkillFixture(t)
	outsideRoot := t.TempDir()
	outsideSkills := filepath.Join(outsideRoot, "ext_skills")
	require.NoError(t, os.MkdirAll(filepath.Join(outsideSkills, "outside_skill"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(outsideSkills, "outside_skill", "SKILL.md"),
		[]byte("---\nname: outside_skill\n---\n# outside_skill\n"), 0o644))

	t.Run("symlinked ancestor escaping every root is rejected", func(t *testing.T) {
		escape := filepath.Join(f.bundleDir, "config", "skills", "escape")
		if err := os.Symlink(outsideRoot, escape); err != nil {
			t.Skipf("symlinks are unavailable: %v", err)
		}
		entry := filepath.Join(f.bundleDir, "config", "skills", "escape", "ext_skills")
		in := sessionSkillsInput{SkillDirectories: []string{entry}}
		in.HostMode = true
		in.BundleDir = f.bundleDir
		in.WorkspaceDir = f.workspaceDir
		in.ImportsDir = f.importsDir
		in.StageRootDir = f.stageRoot
		_, err := prepareSessionSkills(in)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is outside the permitted host roots")
		assert.NotContains(t, err.Error(), outsideSkills, "the resolved path must not be echoed")
	})

	t.Run("symlinked ancestor resolving into an approved root stays accepted", func(t *testing.T) {
		// The entry is a real directory, but its parent is a symlink. Lexically it lives under the
		// workspace while resolving to the bundle, so only the resolved containment check can
		// accept it - proving the ancestor resolution does not reject permitted mappings.
		anchor := filepath.Join(f.workspaceDir, "anchor")
		if err := os.Symlink(filepath.Join(f.bundleDir, "config", "skills"), anchor); err != nil {
			t.Skipf("symlinks are unavailable: %v", err)
		}
		entry := filepath.Join(anchor, "enabled_skill")
		require.True(t, filepath.IsAbs(entry))
		dirOut := filepath.Join(f.bundleDir, "config", "skills", "extra")
		require.NoError(t, os.MkdirAll(filepath.Join(dirOut, "extra_skill"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(dirOut, "extra_skill", "SKILL.md"),
			[]byte("---\nname: extra_skill\n---\n# extra_skill\n"), 0o644))
		entry = filepath.Join(anchor, "extra")
		out := f.prepare(t, sessionSkillsInput{
			SkillDirectories: []string{entry},
			Skills:           []string{"extra_skill"},
		})
		require.Len(t, out.SkillDirectories, 1)
		assert.Equal(t, entry, out.SkillDirectories[0])
		assert.Contains(t, out.Skills, "extra_skill", "the manifest must be readable through the symlinked ancestor")
	})

	t.Run("workspace symlink into imports is still loadable through a real child", func(t *testing.T) {
		link := filepath.Join(f.workspaceDir, "imported_anchor")
		if err := os.Symlink(f.importsDir, link); err != nil {
			t.Skipf("symlinks are unavailable: %v", err)
		}
		entry := filepath.Join(link, "import_skill")
		out := f.prepare(t, sessionSkillsInput{SkillDirectories: []string{entry}})
		require.Len(t, out.SkillDirectories, 1)
		assert.Equal(t, entry, out.SkillDirectories[0])
	})

	t.Run("missing directory stays lenient", func(t *testing.T) {
		entry := filepath.Join(f.bundleDir, "config", "skills", "does-not-exist")
		out, err := prepareSessionSkills(sessionSkillsInput{
			SkillDirectories: []string{entry},
			HostMode:         true,
			BundleDir:        f.bundleDir,
			WorkspaceDir:     f.workspaceDir,
			ImportsDir:       f.importsDir,
			StageRootDir:     f.stageRoot,
		})
		require.NoError(t, err)
		assert.Empty(t, out.Skills)
	})
}
