package runner

// sandboxRPCEngineOptions maps local paths to mount names. The host capability
// allowlist remains authoritative.
type sandboxRPCEngineOptions struct {
	NamedMountPaths map[string]string
}
