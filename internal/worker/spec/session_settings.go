package spec

import (
	"strings"
	"time"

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

// ReviseTriageSettings is the resolved session configuration of the stateless QC
// revise-triage judge. Settings inherit revise_triage -> qc -> worker; they never inherit
// from qc.arbitrator.
type ReviseTriageSettings struct {
	Enabled                      bool
	ModelProvider                string
	ModelProviderScoped          bool
	Model                        string
	ReasoningEffort              string
	Timeout                      time.Duration
	MaxOutputTokens              int
	MaxConsecutivePedanticRounds int
	Guidance                     string
	Configured                   bool
}

// EffectiveReviseTriageSettings resolves and validates the effective revise-triage
// configuration for worker. When revise_triage is enabled it requires a resolvable
// model_provider; an explicit `qc { model_provider = null }` clears worker inheritance and
// fails validation unless revise_triage supplies its own provider or is disabled.
func EffectiveReviseTriageSettings(worker Config) (ReviseTriageSettings, error) {
	base := EffectiveQCSettings(worker)
	settings := ReviseTriageSettings{
		Enabled:                      worker.QC != nil && worker.QC.ReviseTriage != nil,
		ModelProvider:                base.ModelProvider,
		ModelProviderScoped:          base.ModelProviderScoped,
		Model:                        base.Model,
		ReasoningEffort:              base.ReasoningEffort,
		Timeout:                      DefaultReviseTriageTimeout,
		MaxOutputTokens:              DefaultReviseTriageMaxOutputTokens,
		MaxConsecutivePedanticRounds: DefaultMaxConsecutivePedanticRounds,
	}
	if worker.QC == nil || worker.QC.ReviseTriage == nil {
		return settings, nil
	}
	rt := worker.QC.ReviseTriage
	settings.Configured = true
	if err := ValidateQCReviseTriageSpec(rt); err != nil {
		return settings, err
	}
	settings.Timeout, _ = rt.TimeoutDuration()
	if rt.MaxOutputTokens > 0 {
		settings.MaxOutputTokens = rt.MaxOutputTokens
	}
	settings.MaxConsecutivePedanticRounds = rt.EffectiveMaxConsecutivePedanticRounds()
	if strings.TrimSpace(rt.Model) != "" {
		settings.Model = strings.TrimSpace(rt.Model)
	}
	if strings.TrimSpace(rt.ReasoningEffort) != "" {
		settings.ReasoningEffort = strings.TrimSpace(rt.ReasoningEffort)
	}
	settings.Guidance = strings.TrimSpace(rt.Guidance)
	deferredProvider := false
	if rt.ModelProviderSet {
		settings.ModelProviderScoped = true
		if blockRefUnknown(rt.ModelProvider) {
			deferredProvider = true
		} else {
			settings.ModelProvider = BlockAddress(rt.ModelProvider)
		}
	}
	if settings.Enabled && !deferredProvider && settings.ModelProvider == "" {
		return settings, fail("qc revise_triage requires a model_provider; set qc.model_provider or worker.model_provider")
	}
	return settings, nil
}

func blockRefUnknown(val cty.Value) bool {
	if val == cty.NilVal {
		return false
	}
	unmarked, _ := val.UnmarkDeep()
	return unmarked != cty.NilVal && !unmarked.IsNull() && !unmarked.IsWhollyKnown()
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
