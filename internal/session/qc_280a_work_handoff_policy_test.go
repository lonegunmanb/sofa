package session

import (
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

func TestQC280aWorkHandoffPolicyAssembly(t *testing.T) {
	t.Run("default guidance names native checkpoint tool", func(t *testing.T) {
		got := buildWorkGenericPhaseConfig(WorkSessionConfig{SessionRole: "worker", Policy: SofaSessionPolicy()}).HandoffPolicy
		for field, text := range map[string]string{
			"advisory":        got.DrainingAdvisory,
			"turn guidance":   got.TurnPromptGuidance,
			"read denial":     got.ReadOnlyDenyReason,
			"grace exhausted": got.GraceExhaustedDenyReason,
		} {
			if !strings.Contains(text, ToolSofaCheckpoint) {
				t.Errorf("%s does not name %s: %q", field, ToolSofaCheckpoint, text)
			}
		}
	})
	t.Run("honors caller cap", func(t *testing.T) {
		cfg := buildWorkGenericPhaseConfig(WorkSessionConfig{
			SessionRole: "worker",
			Policy:      nibsession.SessionPolicy{Handoff: &nibsession.HandoffPolicy{MaxRotations: 1}},
		})
		gates := nibsession.NewGateController(nibsession.GateControllerConfig{
			SessionRole: cfg.SessionRole, Policy: cfg.Policy, HandoffPolicy: cfg.HandoffPolicy,
		})
		for range 2 {
			gates.ObserveSessionEvent(gates.SessionGeneration(), runtime.Event{
				Kind: runtime.EventContextPressure,
				ContextPressure: &runtime.ContextPressure{
					Known: true, CurrentContextTokens: 82000, EffectiveAutoCompactLimit: 100000, FillRatio: .82,
				},
			})
			gates.OnCheckpointPersisted()
			gates.AdvanceGeneration()
		}
		if got := gates.HandoffRotations(); got != 1 {
			t.Errorf("Work handoff rotations after two watermark events = %d; want 1", got)
		}
	})
}
