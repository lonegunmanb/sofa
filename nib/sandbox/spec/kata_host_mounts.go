package spec

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// KataWindowsHostMountEntryLimit is the largest number of direct directory entries a Windows
// host path may expose to a katacontainer bind mount. WSL2's 9p server truncates readdir results
// at roughly 533 entries before Kata's virtiofsd forwards them into the guest, so a Go module
// cache mount silently loses packages. 500 keeps a safety margin below the observed cutoff.
const KataWindowsHostMountEntryLimit = 500

// HostDirEntry is one direct child of a host directory. It mirrors the subset of os.DirEntry
// that Plan-time mount inspection needs so the walker can be exercised without a real
// filesystem on any host OS. Symlinked directories are reported with IsDir false and are never
// followed.
type HostDirEntry struct {
	Name  string
	IsDir bool
}

// HostDirectoryReader lists the direct children of one host directory. It is injectable so the
// Kata Windows mount check stays deterministic in Tier 1 tests on Linux and Windows.
type HostDirectoryReader func(dir string) ([]HostDirEntry, error)

// ReadHostDirectory is the production HostDirectoryReader backed by os.ReadDir.
func ReadHostDirectory(dir string) ([]HostDirEntry, error) {
	rawEntries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	entries := make([]HostDirEntry, 0, len(rawEntries))
	for _, entry := range rawEntries {
		entries = append(entries, HostDirEntry{Name: entry.Name(), IsDir: entry.IsDir()})
	}
	return entries, nil
}

// KataWindowsHostMountCheck carries the injectable host OS and directory reader used by
// ValidateKataWindowsHostMounts. Empty fields select the current host OS, the safe entry limit,
// and os.ReadDir.
type KataWindowsHostMountCheck struct {
	HostOS         string
	DirectoryLimit int
	ReadDir        HostDirectoryReader
}

// KataWindowsHostMountError reports the first mount directory that reaches the safe entry
// limit. It names the mount, the offending directory, and its direct entry count.
type KataWindowsHostMountError struct {
	Runtime     string
	Source      string
	MountTarget string
	Directory   string
	EntryCount  int
	Limit       int
}

func (e *KataWindowsHostMountError) Error() string {
	return fmt.Sprintf(
		"sandbox runtime %q cannot use Windows host mount %q (target %q): directory %q has %d direct entries, at or above the %d-entry safe limit for Kata virtiofs mounts. "+
			"WSL2 9p readdir truncation for such a directory loses entries before Kata's virtiofsd forwards them into the microVM, so the guest silently sees a partial listing and builds fail with missing packages. "+
			"On runtime = %q, omit this Windows host mount (for example go_mod_cache_dir) or point its source at a WSL2-native ext4 path.",
		e.Runtime,
		e.Source,
		e.MountTarget,
		e.Directory,
		e.EntryCount,
		e.Limit,
		e.Runtime,
	)
}

// ValidateKataWindowsHostMounts rejects Windows host mounts whose directory listing Kata cannot
// forward reliably. It is a no-op unless the host OS is Windows and the sandbox runtime is
// katacontainer, so every other runtime and host keeps its current Plan behavior.
//
// Each distinct mount source is inspected once. Missing or unreadable sources are skipped: they
// may only be materialized at apply time, where the existing failure reporting applies.
func ValidateKataWindowsHostMounts(runtimeName string, mounts []MountSpec, check KataWindowsHostMountCheck) error {
	if !isWindowsHostOS(check.HostOS) || strings.TrimSpace(runtimeName) != KataRuntime {
		return nil
	}

	limit := check.DirectoryLimit
	if limit <= 0 {
		limit = KataWindowsHostMountEntryLimit
	}
	readDir := check.ReadDir
	if readDir == nil {
		readDir = ReadHostDirectory
	}

	seen := make(map[string]struct{}, len(mounts))
	for _, mount := range mounts {
		source := strings.TrimSpace(mount.Source)
		if source == "" {
			continue
		}
		if _, duplicate := seen[source]; duplicate {
			continue
		}
		seen[source] = struct{}{}

		if err := inspectKataWindowsHostMountTree(runtimeName, mount, source, limit, readDir); err != nil {
			return err
		}
	}
	return nil
}

// inspectKataWindowsHostMountTree walks the mount source breadth-first and stops at the first
// directory whose direct entry count reaches limit. Directory symlinks are not followed, so the
// walk terminates even if the tree contains cycles through links.
func inspectKataWindowsHostMountTree(runtimeName string, mount MountSpec, source string, limit int, readDir HostDirectoryReader) error {
	queue := []string{source}
	for index := 0; index < len(queue); index++ {
		dir := queue[index]
		entries, err := readDir(dir)
		if err != nil {
			// Missing, permission-denied, or non-directory sources are apply-time concerns.
			continue
		}
		if len(entries) >= limit {
			return &KataWindowsHostMountError{
				Runtime:     runtimeName,
				Source:      source,
				MountTarget: mount.Target,
				Directory:   dir,
				EntryCount:  len(entries),
				Limit:       limit,
			}
		}
		for _, entry := range entries {
			if entry.IsDir {
				queue = append(queue, filepath.Join(dir, entry.Name))
			}
		}
	}
	return nil
}

func isWindowsHostOS(hostOS string) bool {
	return strings.EqualFold(strings.TrimSpace(hostOS), "windows")
}
