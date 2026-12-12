// Package runtime wires the sandbox runtime engines to their host adapters.
package runtime

import (
	"github.com/lonegunmanb/sofa/internal/git"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// init installs the git CLI adapter as the fallback that the extracted nib
// engines use whenever they are constructed without an explicit GitAdapter, so
// the historical default behaviour is preserved for every caller that keeps
// relying on it.
func init() {
	sandboxruntime.SetDefaultGitAdapterFactory(func() sandboxruntime.GitAdapter {
		return git.NewCLIAdapter(git.CLIAdapterOptions{})
	})
}
