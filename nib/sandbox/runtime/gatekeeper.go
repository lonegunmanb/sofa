package runtime

import "slices"

// GatekeeperConfig is the pure, transport-free description of one gatekeeper command the engine
// executes on the host or inside a short-lived container.
//
// It is owned by the sandbox runtime so the engine never imports a workflow-spec package. The
// HCL decoding, validation and defaults stay in the product layer, which aliases this struct.
type GatekeeperConfig struct {
	Name             string
	Command          []string
	WorkingDir       string
	Timeout          string
	ExpectExitCode   int
	RequireCleanTree bool
}

// Clone returns a deep copy whose Command slice never aliases the receiver's backing array.
func (g GatekeeperConfig) Clone() GatekeeperConfig {
	cloned := g
	cloned.Command = slices.Clone(g.Command)
	return cloned
}
