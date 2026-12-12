package cli

// The extracted nib sandbox engines fall back to the git CLI adapter that
// internal/sandbox/runtime installs from its init function, so every sofa
// binary that constructs an engine must link that package in.
import (
	_ "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
)
