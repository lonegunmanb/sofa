package runner

// Worker runners construct nib sandbox engines without an explicit git
// adapter, so they rely on the CLI adapter that internal/sandbox/runtime
// installs from its init function.
import (
	_ "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
)
