package daemon

// DefaultActionContainerExec is the production exec used when a runner has no injected
// Exec. Tests exercise its spawn-failure and exit-code classification directly.
var DefaultActionContainerExec = defaultActionContainerExec
