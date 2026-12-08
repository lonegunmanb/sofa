//go:build !with_tla

package actorrt

// EmitTransitionTrace compiles to a no-op unless the binary is built with
// -tags with_tla.
func EmitTransitionTrace(_, _, _ string, _ ...any) {}
