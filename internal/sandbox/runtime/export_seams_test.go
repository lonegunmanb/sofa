package runtime

import nibruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"

// The three seams below live on the extracted nib package now; these forwards
// keep the existing external tests in this directory unchanged.

// NodeReapScriptForTest exposes the POSIX reaper body so Tier-1 tests can execute it against a
// fixture /proc tree with a recording kill command instead of touching real host processes.
func NodeReapScriptForTest(procRoot, killCmd string) string {
	return nibruntime.NodeReapScript(procRoot, killCmd)
}

// NodeContainerBlockingScriptForTest exposes the long-lived PID 1 script of a node container.
func NodeContainerBlockingScriptForTest() string {
	return nibruntime.NodeContainerBlockingScriptBody()
}

// IsolatedNestingBackingImageForTest exposes the sidecar-visible path of the Kata 64G sparse ext4
// image so the Tier 2 test can assert the loop mount without duplicating the constant.
func IsolatedNestingBackingImageForTest() string {
	return nibruntime.IsolatedNestingBackingImagePath()
}
