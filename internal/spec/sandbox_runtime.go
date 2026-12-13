package spec

import (
	"strings"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/zclconf/go-cty/cty"
)

// SandboxRuntimeIsHost reports whether a planned sandbox value declares runtime "host".
// It tolerates non-object, map-shaped, absent, null, and unknown runtime inputs, returning false
// rather than panicking for any value that cannot be interpreted.
func SandboxRuntimeIsHost(sandbox cty.Value) bool {
	if sandbox == cty.NilVal {
		return false
	}
	unmarked, _ := sandbox.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() {
		return false
	}
	var runtime cty.Value
	switch {
	case unmarked.Type().IsObjectType():
		if !unmarked.Type().HasAttribute("runtime") {
			return false
		}
		runtime = unmarked.GetAttr("runtime")
	case unmarked.Type().IsMapType():
		runtime = unmarked.Index(cty.StringVal("runtime"))
	default:
		return false
	}
	if runtime == cty.NilVal || runtime.IsNull() || !runtime.IsKnown() || !runtime.Type().Equals(cty.String) {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(runtime.AsString()), sandboxspec.HostRuntime)
}
