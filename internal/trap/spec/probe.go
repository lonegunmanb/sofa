package spec

import (
	"fmt"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

// ProbeTrap plans `trap "probe" "<name>"`: a gate that polls a tool until an outcome is
// reached. Tool registry resolution and polling belong to later slices; this block only
// freezes the declarative surface.
type ProbeTrap struct {
	*golden.BaseBlock
	planned      TrapConfig
	plannedValue cty.Value
	plannedSet   bool
}

func (t *ProbeTrap) Type() string            { return TypeProbe }
func (t *ProbeTrap) BlockType() string       { return BlockName }
func (t *ProbeTrap) AddressLength() int      { return 3 }
func (t *ProbeTrap) CanExecutePrePlan() bool { return false }

// TrapConfig returns the plan-time snapshot of the decoded block.
func (t *ProbeTrap) TrapConfig() TrapConfig { return t.planned.Clone() }

func (t *ProbeTrap) Decode(block *golden.HclBlock, baseCtx *hcl.EvalContext) error {
	t.planned = TrapConfig{}
	t.plannedValue = cty.NilVal
	t.plannedSet = false
	planned, expanded, err := decodeTrapBase(block, TypeProbe, baseCtx)
	if err != nil {
		return err
	}
	if err := decodeProbeTrap(expanded, baseCtx, &planned); err != nil {
		return err
	}
	planned.Address = t.Address()
	t.planned = planned
	return nil
}

func (t *ProbeTrap) ExecuteDuringPlan() error {
	t.plannedValue = t.planned.Value()
	t.plannedSet = true
	return nil
}

// Values publishes `{ address, kind, type, name, outcome, summary, payload }` for golden's
// `trap.probe.<name>` evaluation tree. It must never implement golden.SingleValueBlock.
func (t *ProbeTrap) Values() map[string]cty.Value {
	if !t.plannedSet {
		return nil
	}
	return t.plannedValue.AsValueMap()
}

func decodeProbeTrap(block *golden.HclBlock, baseCtx *hcl.EvalContext, cfg *TrapConfig) error {
	scope := trapFlatScope(TypeProbe, cfg.Name)
	quoted := trapQuotedScope(TypeProbe, cfg.Name)
	ctx := evalContextWithCaller(baseCtx)

	if err := decodeProbeTool(block, ctx, scope, quoted, cfg); err != nil {
		return err
	}
	if err := decodeProbeSandbox(block, ctx, quoted, cfg); err != nil {
		return err
	}
	if err := decodeProbeInput(block, ctx, scope, cfg); err != nil {
		return err
	}

	envRefs, err := decodeTrapEnvRefs(block, ctx, scope)
	if err != nil {
		return err
	}
	cfg.EnvRefs = envRefs

	if err := decodePollTrapTolerations(block, ctx, scope, cfg); err != nil {
		return err
	}
	if err := decodePollTrapInterval(block, baseCtx, scope, cfg); err != nil {
		return err
	}

	passOn, err := decodeTrapPassOn(block, ctx, quoted, scope)
	if err != nil {
		return err
	}
	cfg.PassOn = passOn

	reworks, err := decodeTrapReworks(block, ctx, TypeProbe, scope, passOn, nil)
	if err != nil {
		return err
	}
	cfg.Reworks = reworks
	return nil
}

func decodeProbeTool(block *golden.HclBlock, ctx *hcl.EvalContext, scope, quoted string, cfg *TrapConfig) error {
	if _, ok := block.Attributes()["tool"]; !ok {
		return fmt.Errorf("%s requires the tool argument", quoted)
	}
	tool, _, _, err := trapAttributeValue(block, ctx, "tool")
	if err != nil {
		return err
	}
	if !tool.Type().Equals(cty.String) {
		return fmt.Errorf("%s tool must be a string", scope)
	}
	if tool.IsKnown() {
		trimmed := strings.TrimSpace(tool.AsString())
		if trimmed == "" {
			return fmt.Errorf("%s tool must not be empty", scope)
		}
		cfg.Tool = trimmed
	}
	return nil
}

func decodeProbeSandbox(block *golden.HclBlock, ctx *hcl.EvalContext, quoted string, cfg *TrapConfig) error {
	cfg.Sandbox = cty.NullVal(cty.EmptyObject)
	sandbox, _, sandboxSet, err := trapAttributeValue(block, ctx, "sandbox")
	if err != nil {
		return err
	}
	if sandboxSet {
		if err := workerspec.ValidateBlockReference(sandbox, "sandbox", quoted+" sandbox"); err != nil {
			return err
		}
		cfg.Sandbox = sandbox
	}
	return nil
}

func decodeProbeInput(block *golden.HclBlock, ctx *hcl.EvalContext, scope string, cfg *TrapConfig) error {
	cfg.Input = cty.NullVal(cty.EmptyObject)
	input, inputAttr, inputSet, err := trapAttributeValue(block, ctx, "input")
	if err != nil {
		return err
	}
	if inputSet {
		if input.IsKnown() && !input.Type().IsObjectType() && !input.Type().IsMapType() {
			return fmt.Errorf("%s input must be an object", scope)
		}
		cfg.Input = input
		cfg.InputExpr = inputAttr.ExprString()
	}
	return nil
}
