package runtime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// issue204MountPlan is the pre-feature launch seam: persistent and ephemeral grants are
// presented together to the existing workspace mount planner. The assertions after the skip
// describe the narrowed dual-root plan the implementation must provide.
func issue204MountPlan(workspace string, readOnly bool, persistent, ephemeral []string) ([]BindMount, error) {
	return ComputeWorkspaceMountsWithEphemeral(workspace, readOnly, persistent, ephemeral)
}

func TestIssue204EphemeralWorkspaceMountsAreWritableButNotPersistent(t *testing.T) {
	workspace := t.TempDir()
	for _, rel := range []string{"src", "web/node_modules/pkg", "web/assets"} {
		require.NoError(t, os.MkdirAll(filepath.Join(workspace, filepath.FromSlash(rel)), 0o755))
	}

	mounts, err := issue204MountPlan(workspace, false, []string{"src/**"}, []string{"web/node_modules/**"})
	require.NoError(t, err)
	require.NotEmpty(t, mounts, "the real launch mount planner must return a workspace plan")

	assertMountWritable := func(rel string) {
		for _, mount := range mounts {
			if mount.Target == filepath.ToSlash(filepath.Join(DefaultContainerWorkingDir, rel)) {
				assert.False(t, mount.ReadOnly, "ephemeral target %s must be writable", rel)
				return
			}
		}
		t.Fatalf("no writable mount for %s: %#v", rel, mounts)
	}
	assertMountWritable("src")
	assertMountWritable("web/node_modules")
	for _, mount := range mounts {
		if mount.Target == DefaultContainerWorkingDir || mount.Target == DefaultContainerWorkingDir+"/web" || mount.Target == DefaultContainerWorkingDir+"/web/assets" {
			assert.True(t, mount.ReadOnly, "persistent workspace sibling must stay read-only: %#v", mount)
		}
	}
}

func TestIssue204EphemeralSymlinkEscapeRejectedBySandboxMountPlanner(t *testing.T) {
	workspace, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(workspace, "web"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(workspace, "web", "node_modules")))

	mounts, err := issue204MountPlan(workspace, false, []string{"src/**"}, []string{"web/node_modules/**"})
	// The current planner may reject the symlink or widen the top-level web mount; retain the
	// observed result so the post-feature oracle can prove both fail-closed behavior and no leak.
	if err == nil {
		require.NotEmpty(t, mounts)
	}

	require.Error(t, err)
	for _, mount := range mounts {
		assert.NotEqual(t, outside, filepath.Clean(mount.Source), "outside symlink target must never be mounted")
		assert.NotContains(t, filepath.Clean(mount.Source), filepath.Clean(outside)+string(filepath.Separator))
	}
}
