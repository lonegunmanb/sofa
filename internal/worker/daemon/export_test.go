package daemon

import "github.com/zclconf/go-cty/cty"

// Test-only bridges to the unexported cty wire codec. The production API stays
// unexported; package daemon_test needs the codec to verify mark stripping and the
// NilVal/Unknown sentinel contract.
var (
	EncodeActionWireValue = encodeActionWireValue
	// DefaultActionContainerExec is the production exec used when a runner has no injected
	// Exec. Tests exercise its spawn-failure and exit-code classification directly.
	DefaultActionContainerExec = defaultActionContainerExec
)

func (w ActionWireValue) DecodeActionWireValue() (cty.Value, error) {
	return w.decodeActionWireValue()
}
