package spec

import (
	"fmt"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	"github.com/zclconf/go-cty/cty"
)

// TimerTrap plans `trap "timer" "<name>"`: a gate that opens after a fixed duration.
type TimerTrap struct {
	*golden.BaseBlock
	planned      TrapConfig
	plannedValue cty.Value
	plannedSet   bool
}

func (t *TimerTrap) Type() string            { return TypeTimer }
func (t *TimerTrap) BlockType() string       { return BlockName }
func (t *TimerTrap) AddressLength() int      { return 3 }
func (t *TimerTrap) CanExecutePrePlan() bool { return false }

// TrapConfig returns the plan-time snapshot of the decoded block.
func (t *TimerTrap) TrapConfig() TrapConfig { return t.planned.Clone() }

func (t *TimerTrap) Decode(block *golden.HclBlock, baseCtx *hcl.EvalContext) error {
	t.planned = TrapConfig{}
	t.plannedValue = cty.NilVal
	t.plannedSet = false
	planned, expanded, err := decodeTrapBase(block, TypeTimer, baseCtx)
	if err != nil {
		return err
	}
	if err := decodeTimerTrap(expanded, baseCtx, &planned); err != nil {
		return err
	}
	planned.Address = t.Address()
	t.planned = planned
	return nil
}

func (t *TimerTrap) ExecuteDuringPlan() error {
	t.plannedValue = t.planned.Value()
	t.plannedSet = true
	return nil
}

// Values publishes `{ address, kind, type, name, completed_at }` for golden's
// `trap.timer.<name>` evaluation tree. It must never implement golden.SingleValueBlock.
func (t *TimerTrap) Values() map[string]cty.Value {
	if !t.plannedSet {
		return nil
	}
	return t.plannedValue.AsValueMap()
}

func decodeTimerTrap(block *golden.HclBlock, baseCtx *hcl.EvalContext, cfg *TrapConfig) error {
	scope := trapFlatScope(TypeTimer, cfg.Name)
	quoted := trapQuotedScope(TypeTimer, cfg.Name)
	if _, ok := block.Attributes()["duration"]; !ok {
		return fmt.Errorf("%s requires the duration argument", quoted)
	}
	duration, durationRaw, _, err := optionalPositiveDuration(block, baseCtx, "duration", scope)
	if err != nil {
		return err
	}
	cfg.Duration = duration
	cfg.DurationRaw = durationRaw
	return nil
}
