package runtime

import (
	"path"
	"strings"

	"github.com/lonegunmanb/sofa/nib/brand"
)

// ReservedControlDirNames returns the workspace-relative control directory names that
// ephemeral_writable_paths must never target for the given brand. Git metadata and the neutral
// nib control root are always reserved; a non-default brand control root is derived from cfg
// instead of hard-coding product names in the substrate.
func ReservedControlDirNames(cfg brand.Config) []string {
	names := []string{".git"}
	seen := map[string]struct{}{".git": {}}
	add := func(base string) {
		base = strings.TrimSpace(base)
		if base == "" || base == "." || base == "/" {
			return
		}
		if _, ok := seen[base]; ok {
			return
		}
		seen[base] = struct{}{}
		names = append(names, base)
	}
	add(path.Base(strings.TrimSpace(cfg.WithDefaults().ContainerRootDir)))
	add(path.Base(strings.TrimSpace(brand.DefaultNib().ContainerRootDir)))
	return names
}

// ReservedControlDirNamesForRoot derives reserved control directory names from an
// in-container control root (for example a CommandBatchSpec.ContainerRoot). An empty root
// selects the neutral nib default.
func ReservedControlDirNamesForRoot(containerRoot string) []string {
	return ReservedControlDirNames(brand.Config{ContainerRootDir: containerRoot})
}

func pathTouchesControlDir(relPath string, controlDirs []string) bool {
	for _, segment := range strings.Split(relPath, "/") {
		for _, controlDir := range controlDirs {
			if strings.EqualFold(segment, controlDir) {
				return true
			}
		}
	}
	return false
}
