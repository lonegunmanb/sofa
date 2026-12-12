package spec

import (
	"fmt"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

// GitHubPRTrap plans `trap "github_pr" "<name>"`: a gate that watches a pull request
// until an outcome is reached. Polling and GitHub API access belong to later slices.
type GitHubPRTrap struct {
	*golden.BaseBlock
	planned      TrapConfig
	plannedValue cty.Value
	plannedSet   bool
}

func (t *GitHubPRTrap) Type() string            { return TypeGitHubPR }
func (t *GitHubPRTrap) BlockType() string       { return BlockName }
func (t *GitHubPRTrap) AddressLength() int      { return 3 }
func (t *GitHubPRTrap) CanExecutePrePlan() bool { return false }

// TrapConfig returns the plan-time snapshot of the decoded block.
func (t *GitHubPRTrap) TrapConfig() TrapConfig { return t.planned.Clone() }

func (t *GitHubPRTrap) Decode(block *golden.HclBlock, baseCtx *hcl.EvalContext) error {
	t.planned = TrapConfig{}
	t.plannedValue = cty.NilVal
	t.plannedSet = false
	planned, expanded, err := decodeTrapBase(block, TypeGitHubPR, baseCtx)
	if err != nil {
		return err
	}
	if err := decodeGitHubPRTrap(expanded, baseCtx, &planned); err != nil {
		return err
	}
	planned.Address = t.Address()
	t.planned = planned
	return nil
}

func (t *GitHubPRTrap) ExecuteDuringPlan() error {
	t.plannedValue = t.planned.Value()
	t.plannedSet = true
	return nil
}

// Values publishes `{ address, kind, type, name, pr_number, outcome, state,
// merge_commit_sha, url, branch, commit_sha }` for golden's `trap.github_pr.<name>`
// evaluation tree. It must never implement golden.SingleValueBlock.
func (t *GitHubPRTrap) Values() map[string]cty.Value {
	if !t.plannedSet {
		return nil
	}
	return t.plannedValue.AsValueMap()
}

func decodeGitHubPRTrap(block *golden.HclBlock, baseCtx *hcl.EvalContext, cfg *TrapConfig) error {
	scope := trapFlatScope(TypeGitHubPR, cfg.Name)
	quoted := trapQuotedScope(TypeGitHubPR, cfg.Name)
	ctx := evalContextWithCaller(baseCtx)

	if err := decodeGitHubPRSource(block, ctx, quoted, cfg); err != nil {
		return err
	}
	if err := decodeGitHubPRNumber(block, ctx, quoted, cfg); err != nil {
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
	if err := decodeGitHubPRFailFast(block, ctx, scope, cfg); err != nil {
		return err
	}

	passOn, err := decodeTrapPassOn(block, ctx, quoted, scope)
	if err != nil {
		return err
	}
	for _, entry := range passOn {
		if _, ok := githubPRPassOnOutcomes[entry]; !ok {
			return fmt.Errorf("%s pass_on entry %q is not a valid github_pr outcome", scope, entry)
		}
	}
	cfg.PassOn = passOn

	reworks, err := decodeTrapReworks(block, ctx, TypeGitHubPR, scope, passOn, nil)
	if err != nil {
		return err
	}
	cfg.Reworks = reworks
	return nil
}

func decodeGitHubPRSource(block *golden.HclBlock, ctx *hcl.EvalContext, quoted string, cfg *TrapConfig) error {
	if _, ok := block.Attributes()["source"]; !ok {
		return fmt.Errorf("%s requires the source argument", quoted)
	}
	source, sourceAttr, sourceSet, err := trapAttributeValue(block, ctx, "source")
	if err != nil {
		return err
	}
	if !sourceSet {
		return fmt.Errorf("%s requires the source argument", quoted)
	}
	if err := workerspec.ValidateBlockReference(source, "source", quoted+" source"); err != nil {
		return err
	}
	cfg.Source = source
	cfg.SourceExpr = sourceAttr.ExprString()
	return nil
}

func decodeGitHubPRNumber(block *golden.HclBlock, ctx *hcl.EvalContext, quoted string, cfg *TrapConfig) error {
	if _, ok := block.Attributes()["pr_number"]; !ok {
		return fmt.Errorf("%s requires the pr_number argument", quoted)
	}
	prNumber, prNumberAttr, prNumberSet, err := trapAttributeValue(block, ctx, "pr_number")
	if err != nil {
		return err
	}
	if !prNumberSet || !prNumber.Type().Equals(cty.Number) {
		return fmt.Errorf("%s pr_number must be a positive integer", quoted)
	}
	if prNumber.IsKnown() {
		number := prNumber.AsBigFloat()
		if !number.IsInt() || number.Sign() <= 0 {
			return fmt.Errorf("%s pr_number must be a positive integer", quoted)
		}
	}
	cfg.PRNumber = prNumber
	cfg.PRNumberExpr = prNumberAttr.ExprString()
	return nil
}

func decodeGitHubPRFailFast(block *golden.HclBlock, ctx *hcl.EvalContext, scope string, cfg *TrapConfig) error {
	cfg.ChecksFailFast = false
	failFast, _, failFastSet, err := trapAttributeValue(block, ctx, "checks_fail_fast")
	if err != nil {
		return err
	}
	if failFastSet {
		if !failFast.IsKnown() || !failFast.Type().Equals(cty.Bool) {
			return fmt.Errorf("%s checks_fail_fast must be a bool", scope)
		}
		cfg.ChecksFailFast = failFast.True()
	}
	return nil
}
