package spec

import (
	"strings"

	"github.com/zclconf/go-cty/cty"
)

// EffectiveSessionSettings is the resolved session configuration of a QC round. Blank QC
// values inherit the worker settings, exactly like the runner resolves them at launch time.
type EffectiveSessionSettings struct {
	Model           string
	Profile         string
	ReasoningEffort string
	// ModelProvider is the effective model_provider block address, empty when the QC round
	// runs without any provider.
	ModelProvider string
	// ModelProviderScoped reports whether the qc block explicitly declared model_provider.
	// An explicit `model_provider = null` clears worker inheritance without providing a
	// replacement, so ModelProvider is empty while ModelProviderScoped stays true.
	ModelProviderScoped bool
	// Harness is the effective harness block address.
	Harness string
	// HarnessOverridden reports whether the qc block supplied its own harness reference.
	HarnessOverridden bool
	// Sandbox is the effective sandbox block address.
	Sandbox string
	// SandboxOverridden reports whether the qc block supplied its own sandbox reference.
	SandboxOverridden bool
}

// EffectiveQCSettings resolves the QC session settings for worker. When worker.QC is nil the
// worker settings are returned unchanged.
func EffectiveQCSettings(worker Config) EffectiveSessionSettings {
	effective := EffectiveSessionSettings{
		Model:           worker.Model,
		Profile:         worker.Profile,
		ReasoningEffort: worker.ReasoningEffort,
		ModelProvider:   BlockAddress(worker.ModelProvider),
		Harness:         BlockAddress(worker.Harness),
		Sandbox:         BlockAddress(worker.Sandbox),
	}
	qc := worker.QC
	if qc == nil {
		return effective
	}

	if strings.TrimSpace(qc.Model) != "" {
		effective.Model = qc.Model
	}
	if strings.TrimSpace(qc.Profile) != "" {
		effective.Profile = qc.Profile
	}
	if strings.TrimSpace(qc.ReasoningEffort) != "" {
		effective.ReasoningEffort = qc.ReasoningEffort
	}
	if qc.ModelProviderSet {
		effective.ModelProviderScoped = true
		effective.ModelProvider = BlockAddress(qc.ModelProvider)
	}
	if addr := BlockAddress(qc.Harness); addr != "" {
		effective.Harness = addr
		effective.HarnessOverridden = true
	}
	if addr := BlockAddress(qc.Sandbox); addr != "" {
		effective.Sandbox = addr
		effective.SandboxOverridden = true
	}
	return effective
}

// BlockAddress extracts the address attribute of a lowered block reference. It returns an
// empty string for nil, null, unknown, non-object, or address-less values.
func BlockAddress(val cty.Value) string {
	if val == cty.NilVal {
		return ""
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsWhollyKnown() || !unmarked.Type().IsObjectType() {
		return ""
	}
	if !unmarked.Type().HasAttribute("address") {
		return ""
	}
	addr := unmarked.GetAttr("address")
	if addr.IsNull() || !addr.IsKnown() || !addr.Type().Equals(cty.String) {
		return ""
	}
	return strings.TrimSpace(addr.AsString())
}
