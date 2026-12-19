//go:build !with_tla

package turnrt

const traceEnabled = false

// EmitTransitionTrace compiles to a no-op unless built with -tags with_tla.
func EmitTransitionTrace(_, _, _ string, _ ...any) {}
