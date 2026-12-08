package runtime

// NodeReapScriptForTest exposes the POSIX reaper body so Tier-1 tests can execute it against a
// fixture /proc tree with a recording kill command instead of touching real host processes.
func NodeReapScriptForTest(procRoot, killCmd string) string {
	return nodeReapScript(procRoot, killCmd)
}

// NodeContainerBlockingScriptForTest exposes the long-lived PID 1 script of a node container.
func NodeContainerBlockingScriptForTest() string {
	return NodeContainerBlockingScript
}

// IsolatedNestingBackingImageForTest exposes the sidecar-visible path of the Kata 64G sparse ext4
// image so the Tier 2 test can assert the loop mount without duplicating the constant.
func IsolatedNestingBackingImageForTest() string {
	return isolatedNestingBackingDir + "/docker.ext4"
}
