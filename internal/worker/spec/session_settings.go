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
	// ContextWindow and AutoCompactTokenLimit mirror the effective session window settings.
	ContextWindow         int64
	AutoCompactTokenLimit int64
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
	// Sandbox is the effective sandbox block address. QC and Gatekeeper always run with the
	// owning worker's sandbox, so this is never overridden by the qc block.
	Sandbox string
}

// EffectiveQCSettings resolves the QC session settings for worker. When worker.QC is nil the
// worker settings are returned unchanged.
func EffectiveQCSettings(worker Config) EffectiveSessionSettings {
	effective := EffectiveSessionSettings{
		Model:                 worker.Model,
		Profile:               worker.Profile,
		ReasoningEffort:       worker.ReasoningEffort,
		ModelProvider:         BlockAddress(worker.ModelProvider),
		Harness:               BlockAddress(worker.Harness),
		Sandbox:               BlockAddress(worker.Sandbox),
		ContextWindow:         worker.ContextWindow,
		AutoCompactTokenLimit: worker.AutoCompactTokenLimit,
	}
	qc := worker.QC
	if qc == nil {
		return effective
	}

	applyQCContextWindow(&effective, worker, qc)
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
	return effective
}

func applyQCContextWindow(effective *EffectiveSessionSettings, worker Config, qc *QCConfig) {
	sameModel := strings.TrimSpace(qc.Model) == "" || strings.TrimSpace(qc.Model) == strings.TrimSpace(worker.Model)
	if !sameModel {
		effective.ContextWindow = 0
		effective.AutoCompactTokenLimit = 0
	}
	if qc.ContextWindowSet {
		effective.ContextWindow = qc.ContextWindow
		if qc.ContextWindow > 0 && effective.AutoCompactTokenLimit > qc.ContextWindow && !qc.AutoCompactTokenLimitSet {
			effective.AutoCompactTokenLimit = 0
		}
	}
	if qc.AutoCompactTokenLimitSet {
		effective.AutoCompactTokenLimit = qc.AutoCompactTokenLimit
	}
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
