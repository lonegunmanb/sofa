package spec

import (
	"fmt"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	"github.com/zclconf/go-cty/cty"
)

// HumanTrap plans `trap "human" "<name>"`: a decision gate answered by a human.
type HumanTrap struct {
	*golden.BaseBlock
	planned      TrapConfig
	plannedValue cty.Value
	plannedSet   bool
}

func (t *HumanTrap) Type() string            { return TypeHuman }
func (t *HumanTrap) BlockType() string       { return BlockName }
func (t *HumanTrap) AddressLength() int      { return 3 }
func (t *HumanTrap) CanExecutePrePlan() bool { return false }

// TrapConfig returns the plan-time snapshot of the decoded block.
func (t *HumanTrap) TrapConfig() TrapConfig { return t.planned.Clone() }

func (t *HumanTrap) Decode(block *golden.HclBlock, baseCtx *hcl.EvalContext) error {
	t.planned = TrapConfig{}
	t.plannedValue = cty.NilVal
	t.plannedSet = false
	planned, expanded, err := decodeTrapBase(block, TypeHuman, baseCtx)
	if err != nil {
		return err
	}
	if err := decodeHumanTrap(expanded, baseCtx, &planned); err != nil {
		return err
	}
	planned.Address = t.Address()
	t.planned = planned
	return nil
}

func (t *HumanTrap) ExecuteDuringPlan() error {
	t.plannedValue = t.planned.Value()
	t.plannedSet = true
	return nil
}

// Values publishes `{ address, kind, type, name, outcome, feedback }` for golden's
// `trap.human.<name>` evaluation tree. It must never implement golden.SingleValueBlock.
func (t *HumanTrap) Values() map[string]cty.Value {
	if !t.plannedSet {
		return nil
	}
	return t.plannedValue.AsValueMap()
}

func decodeHumanTrap(block *golden.HclBlock, baseCtx *hcl.EvalContext, cfg *TrapConfig) error {
	scope := trapFlatScope(TypeHuman, cfg.Name)
	quoted := trapQuotedScope(TypeHuman, cfg.Name)
	ctx := evalContextWithCaller(baseCtx)

	promptAttr, ok := block.Attributes()["prompt"]
	if !ok {
		return fmt.Errorf("%s requires the prompt argument", quoted)
	}
	prompt, err := promptAttr.Value(ctx)
	if err != nil {
		return err
	}
	unmarkedPrompt, _ := prompt.UnmarkDeep()
	if !unmarkedPrompt.Type().Equals(cty.String) {
		return fmt.Errorf("%s prompt must be a string", scope)
	}
	if unmarkedPrompt.IsKnown() && strings.TrimSpace(unmarkedPrompt.AsString()) == "" {
		return fmt.Errorf("%s prompt must not be empty", scope)
	}
	cfg.Prompt = unmarkedPrompt
	cfg.PromptExpr = promptAttr.ExprString()

	cfg.BindSHA = cty.NullVal(cty.String)
	bindSHA, bindSHAAttr, bindSHASet, err := trapAttributeValue(block, ctx, "bind_sha")
	if err != nil {
		return err
	}
	if bindSHASet {
		if !bindSHA.Type().Equals(cty.String) {
			return fmt.Errorf("%s bind_sha must be a string", scope)
		}
		if bindSHA.IsKnown() && strings.TrimSpace(bindSHA.AsString()) == "" {
			return fmt.Errorf("%s bind_sha must not be empty", scope)
		}
		cfg.BindSHA = bindSHA
		cfg.BindSHAExpr = bindSHAAttr.ExprString()
	}

	artifacts, artifactsExpr, err := decodeArtifacts(block, ctx, scope)
	if err != nil {
		return err
	}
	cfg.Artifacts = artifacts
	cfg.ArtifactsExpr = artifactsExpr

	if _, ok := block.Attributes()["pass_on"]; !ok {
		return fmt.Errorf("%s requires the pass_on argument", quoted)
	}
	passOn, _, err := decodeStringListAttribute(block, ctx, "pass_on", scope+" pass_on")
	if err != nil {
		return err
	}
	cfg.PassOn = passOn

	options, err := decodeTrapOptions(block, baseCtx, scope)
	if err != nil {
		return err
	}
	if len(options) == 0 {
		return fmt.Errorf("%s requires at least one option block", quoted)
	}
	cfg.Options = options

	optionIDs := make(map[string]struct{}, len(options))
	for _, option := range options {
		optionIDs[option.ID] = struct{}{}
	}
	for _, entry := range passOn {
		if _, ok := optionIDs[entry]; !ok {
			return fmt.Errorf("%s pass_on entry %q is not a declared option id", scope, entry)
		}
	}

	reworks, err := decodeTrapReworks(block, baseCtx, TypeHuman, scope, passOn, optionIDs)
	if err != nil {
		return err
	}
	cfg.Reworks = reworks
	return nil
}
