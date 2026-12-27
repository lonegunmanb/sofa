package spec

import "slices"

// GatekeeperConfig is the fully resolved form of one `gatekeeper` block.
type GatekeeperConfig struct {
	Name             string
	Command          []string
	WorkingDir       string
	Timeout          string
	ExpectExitCode   int
	RequireCleanTree bool
}

// Clone returns a deep copy that shares no backing array with the receiver.
func (g GatekeeperConfig) Clone() GatekeeperConfig {
	cloned := g
	cloned.Command = slices.Clone(g.Command)
	return cloned
}
