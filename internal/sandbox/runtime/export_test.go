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
