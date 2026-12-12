package spec

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeHostDirTree is an in-memory host filesystem. It keeps the Kata Windows mount check
// deterministic on every host OS: no real directories, no platform-specific path handling.
type fakeHostDirTree map[string][]HostDirEntry

func (tree fakeHostDirTree) read(dir string) ([]HostDirEntry, error) {
	entries, ok := tree[dir]
	if !ok {
		return nil, fmt.Errorf("fake host directory %q does not exist", dir)
	}
	return entries, nil
}

// countingHostDirReader records how often a source is inspected so duplicate mounts cannot
// silently walk the same tree twice.
type countingHostDirReader struct {
	tree  fakeHostDirTree
	calls map[string]int
}

func (r *countingHostDirReader) read(dir string) ([]HostDirEntry, error) {
	if r.calls == nil {
		r.calls = map[string]int{}
	}
	r.calls[dir]++
	return r.tree.read(dir)
}

func fakeFileEntries(count int) []HostDirEntry {
	entries := make([]HostDirEntry, 0, count)
	for index := 0; index < count; index++ {
		entries = append(entries, HostDirEntry{Name: fmt.Sprintf("entry-%03d", index)})
	}
	return entries
}

func fakeDirEntries(count int) []HostDirEntry {
	entries := make([]HostDirEntry, 0, count)
	for index := 0; index < count; index++ {
		entries = append(entries, HostDirEntry{Name: fmt.Sprintf("sub-%03d", index), IsDir: true})
	}
	return entries
}

func kataMountSpec(source, target string) MountSpec {
	return MountSpec{Source: source, Target: target, ReadOnly: true}
}

func TestValidateKataWindowsHostMountsAllowsUnderLimitTree(t *testing.T) {
	t.Parallel()

	root := filepath.Join("/host", "go", "pkg", "mod")
	sub := filepath.Join(root, "example.com")
	tree := fakeHostDirTree{
		root: append([]HostDirEntry{{Name: "example.com", IsDir: true}}, fakeFileEntries(498)...),
		sub:  fakeFileEntries(499),
	}

	err := ValidateKataWindowsHostMounts(KataRuntime, []MountSpec{
		kataMountSpec(root, "/go/pkg/mod"),
	}, KataWindowsHostMountCheck{HostOS: "windows", ReadDir: tree.read})
	require.NoError(t, err)
}

func TestValidateKataWindowsHostMountsRejectsEntryLimitAtMountRoot(t *testing.T) {
	t.Parallel()

	root := filepath.Join("/host", "go", "pkg", "mod")
	tree := fakeHostDirTree{root: fakeFileEntries(KataWindowsHostMountEntryLimit)}

	err := ValidateKataWindowsHostMounts(KataRuntime, []MountSpec{
		kataMountSpec(root, "/go/pkg/mod"),
	}, KataWindowsHostMountCheck{HostOS: "windows", ReadDir: tree.read})
	require.Error(t, err)

	var mountErr *KataWindowsHostMountError
	require.ErrorAs(t, err, &mountErr)
	assert.Equal(t, KataRuntime, mountErr.Runtime)
	assert.Equal(t, root, mountErr.Source)
	assert.Equal(t, "/go/pkg/mod", mountErr.MountTarget)
	assert.Equal(t, root, mountErr.Directory)
	assert.Equal(t, KataWindowsHostMountEntryLimit, mountErr.EntryCount)
	assert.Equal(t, KataWindowsHostMountEntryLimit, mountErr.Limit)

	message := err.Error()
	assert.Contains(t, message, `"katacontainer"`)
	assert.Contains(t, message, root)
	assert.Contains(t, message, "/go/pkg/mod")
	assert.Contains(t, message, "500 direct entries")
	assert.Contains(t, message, "readdir truncation")
	assert.Contains(t, message, "go_mod_cache_dir")
	assert.Contains(t, message, "WSL2-native ext4")
}

func TestValidateKataWindowsHostMountsRejectsOverLimitSubdirectory(t *testing.T) {
	t.Parallel()

	root := filepath.Join("/host", "go", "pkg", "mod")
	offender := filepath.Join(root, "cache", "download")
	tree := fakeHostDirTree{
		root:                         {{Name: "cache", IsDir: true}, {Name: "go.sum"}},
		filepath.Join(root, "cache"): {{Name: "download", IsDir: true}},
		offender:                     fakeFileEntries(KataWindowsHostMountEntryLimit + 33),
	}

	err := ValidateKataWindowsHostMounts(KataRuntime, []MountSpec{
		kataMountSpec(root, "/go/pkg/mod"),
	}, KataWindowsHostMountCheck{HostOS: "windows", ReadDir: tree.read})
	require.Error(t, err)

	var mountErr *KataWindowsHostMountError
	require.ErrorAs(t, err, &mountErr)
	assert.Equal(t, offender, mountErr.Directory)
	assert.Equal(t, KataWindowsHostMountEntryLimit+33, mountErr.EntryCount)
	assert.Contains(t, err.Error(), offender)
	assert.Contains(t, err.Error(), "533 direct entries")
}

func TestValidateKataWindowsHostMountsUsesDefaultEntryLimit(t *testing.T) {
	t.Parallel()

	root := filepath.Join("/host", "cache")
	for _, tc := range []struct {
		name    string
		entries int
		wantErr bool
	}{
		{name: "below default limit", entries: KataWindowsHostMountEntryLimit - 1},
		{name: "at default limit", entries: KataWindowsHostMountEntryLimit, wantErr: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tree := fakeHostDirTree{root: fakeFileEntries(tc.entries)}
			err := ValidateKataWindowsHostMounts(KataRuntime, []MountSpec{
				kataMountSpec(root, "/cache"),
			}, KataWindowsHostMountCheck{HostOS: "windows", ReadDir: tree.read})
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateKataWindowsHostMountsHonorsInjectedLimit(t *testing.T) {
	t.Parallel()

	root := filepath.Join("/host", "cache")
	tree := fakeHostDirTree{root: fakeFileEntries(3)}

	err := ValidateKataWindowsHostMounts(KataRuntime, []MountSpec{
		kataMountSpec(root, "/cache"),
	}, KataWindowsHostMountCheck{HostOS: "windows", DirectoryLimit: 3, ReadDir: tree.read})
	require.Error(t, err)

	var mountErr *KataWindowsHostMountError
	require.ErrorAs(t, err, &mountErr)
	assert.Equal(t, 3, mountErr.Limit)
	assert.Equal(t, 3, mountErr.EntryCount)
}

func TestValidateKataWindowsHostMountsDoesNotFollowDirectorySymlinks(t *testing.T) {
	t.Parallel()

	root := filepath.Join("/host", "cache")
	// A symlinked directory is reported as a non-directory entry, so it is never walked.
	tree := fakeHostDirTree{
		root:                        {{Name: "linked", IsDir: false}, {Name: "real", IsDir: true}},
		filepath.Join(root, "real"): fakeFileEntries(2),
	}

	err := ValidateKataWindowsHostMounts(KataRuntime, []MountSpec{
		kataMountSpec(root, "/cache"),
	}, KataWindowsHostMountCheck{HostOS: "windows", ReadDir: tree.read})
	require.NoError(t, err)
	require.NotContains(t, tree, filepath.Join(root, "linked"))
}

func TestValidateKataWindowsHostMountsUnaffectedOutsideWindowsKata(t *testing.T) {
	t.Parallel()

	root := filepath.Join("/host", "cache")
	tree := fakeHostDirTree{root: fakeFileEntries(KataWindowsHostMountEntryLimit * 2)}

	for _, tc := range []struct {
		name    string
		hostOS  string
		runtime string
	}{
		{name: "linux host", hostOS: "linux", runtime: KataRuntime},
		{name: "darwin host", hostOS: "darwin", runtime: KataRuntime},
		{name: "empty host os", hostOS: "", runtime: KataRuntime},
		{name: "windows nerdctl", hostOS: "windows", runtime: NerdctlRuntime},
		{name: "windows docker", hostOS: "windows", runtime: DockerRuntime},
		{name: "windows podman", hostOS: "windows", runtime: PodmanRuntime},
		{name: "windows kirk", hostOS: "windows", runtime: "kirk"},
		{name: "windows host", hostOS: "windows", runtime: HostRuntime},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := ValidateKataWindowsHostMounts(tc.runtime, []MountSpec{
				kataMountSpec(root, "/cache"),
			}, KataWindowsHostMountCheck{HostOS: tc.hostOS, ReadDir: tree.read})
			require.NoError(t, err)
		})
	}
}

func TestValidateKataWindowsHostMountsSkipsMissingAndDuplicateSources(t *testing.T) {
	t.Parallel()

	root := filepath.Join("/host", "cache")
	reader := &countingHostDirReader{
		tree: fakeHostDirTree{root: fakeFileEntries(KataWindowsHostMountEntryLimit)},
	}

	err := ValidateKataWindowsHostMounts(KataRuntime, []MountSpec{
		kataMountSpec(filepath.Join("/host", "absent"), "/absent"),
		kataMountSpec(root, "/cache"),
		kataMountSpec(root, "/cache-again"),
	}, KataWindowsHostMountCheck{HostOS: "windows", ReadDir: reader.read})
	require.Error(t, err)
	assert.Equal(t, 1, reader.calls[root], "duplicate mount sources must be inspected once")

	// A missing source alone is skipped: it may only exist at apply time.
	err = ValidateKataWindowsHostMounts(KataRuntime, []MountSpec{
		kataMountSpec(filepath.Join("/host", "absent"), "/absent"),
	}, KataWindowsHostMountCheck{HostOS: "windows", ReadDir: reader.read})
	require.NoError(t, err)
}

func TestValidateKataWindowsHostMountsNoMounts(t *testing.T) {
	t.Parallel()

	err := ValidateKataWindowsHostMounts(KataRuntime, nil, KataWindowsHostMountCheck{HostOS: "windows"})
	require.NoError(t, err)
}

func TestValidateKataWindowsHostMountsIsCaseInsensitiveForHostOS(t *testing.T) {
	t.Parallel()

	root := filepath.Join("C:", "Users", "dev", "go", "pkg", "mod")
	tree := fakeHostDirTree{root: fakeFileEntries(KataWindowsHostMountEntryLimit)}

	err := ValidateKataWindowsHostMounts(KataRuntime, []MountSpec{
		kataMountSpec(root, "/go/pkg/mod"),
	}, KataWindowsHostMountCheck{HostOS: " Windows ", ReadDir: tree.read})
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), root))
}

func TestReadHostDirectoryReportsDirectories(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.sum"), []byte("x"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "cache"), 0o755))

	entries, err := ReadHostDirectory(dir)
	require.NoError(t, err)

	byName := make(map[string]HostDirEntry, len(entries))
	for _, entry := range entries {
		byName[entry.Name] = entry
	}
	require.Len(t, entries, 2)
	assert.False(t, byName["go.sum"].IsDir)
	assert.True(t, byName["cache"].IsDir)

	_, err = ReadHostDirectory(filepath.Join(dir, "absent"))
	require.Error(t, err, "the production reader must surface unreadable paths so callers can skip them")
}
