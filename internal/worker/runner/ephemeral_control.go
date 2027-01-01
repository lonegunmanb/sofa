package runner

import (
	"github.com/lonegunmanb/sofa/nib/brand"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
)

func validateSofaEphemeralRoots(workspace string, paths []string) error {
	return sandboxruntime.ValidateEphemeralRootsForBrand(workspace, paths, brand.DefaultSofa())
}

func filterSofaEphemeralChangedPaths(changed []corespec.ChangedPath, globs []string) []corespec.ChangedPath {
	return sandboxruntime.FilterChangedPathsExcludingEphemeralForBrand(changed, globs, brand.DefaultSofa())
}
