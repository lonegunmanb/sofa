package runtime

// Test seams for values this package derives from unexported constants. They are
// plain accessors with no side effects, exported so that test suites living in
// other packages can assert the exact production strings instead of duplicating
// them.

// NodeReapScript renders the POSIX reaper body used to SIGKILL every process
// under procRoot except the reaper itself.
func NodeReapScript(procRoot, killCmd string) string {
	return nodeReapScript(procRoot, killCmd)
}

// NodeContainerBlockingScriptBody returns the long-lived PID 1 script of a node
// container.
func NodeContainerBlockingScriptBody() string {
	return NodeContainerBlockingScript
}

// IsolatedNestingBackingImagePath returns the sidecar-visible path of the Kata
// sparse ext4 backing image.
func IsolatedNestingBackingImagePath() string {
	return nestingBackingDir("/.sofa") + "/docker.ext4"
}
