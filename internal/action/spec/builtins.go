package spec

import (
	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	"github.com/zclconf/go-cty/cty"
)

// ToolAction plans `action "tool" "<name>" { tool = ... }`.
type ToolAction struct {
	*golden.BaseBlock
	planned      ActionConfig
	plannedValue cty.Value
	plannedSet   bool
}

func (a *ToolAction) Type() string            { return TypeTool }
func (a *ToolAction) BlockType() string       { return BlockName }
func (a *ToolAction) AddressLength() int      { return 3 }
func (a *ToolAction) CanExecutePrePlan() bool { return false }

// ActionConfig returns the plan-time snapshot of the decoded block.
func (a *ToolAction) ActionConfig() ActionConfig { return a.planned.Clone() }

func (a *ToolAction) Decode(block *golden.HclBlock, baseCtx *hcl.EvalContext) error {
	a.planned = ActionConfig{}
	a.plannedValue = cty.NilVal
	a.plannedSet = false
	return decodeAction(block, baseCtx, TypeTool, &a.planned)
}

func (a *ToolAction) ExecuteDuringPlan() error {
	a.plannedValue = newActionValue(a.Address(), a.Name(), TypeTool, map[string]cty.Value{
		"result": cty.DynamicVal,
	})
	a.plannedSet = true
	return nil
}

// Values publishes `{ address, kind, type, name, result }` for golden's
// `action.tool.<name>` evaluation tree.
func (a *ToolAction) Values() map[string]cty.Value {
	if !a.plannedSet {
		return nil
	}
	return a.plannedValue.AsValueMap()
}

// GitPushAction plans `action "git_push" "<name>" {}`.
type GitPushAction struct {
	*golden.BaseBlock
	planned      ActionConfig
	plannedValue cty.Value
	plannedSet   bool
}

func (a *GitPushAction) Type() string            { return TypeGitPush }
func (a *GitPushAction) BlockType() string       { return BlockName }
func (a *GitPushAction) AddressLength() int      { return 3 }
func (a *GitPushAction) CanExecutePrePlan() bool { return false }

// ActionConfig returns the plan-time snapshot of the decoded block.
func (a *GitPushAction) ActionConfig() ActionConfig { return a.planned.Clone() }

func (a *GitPushAction) Decode(block *golden.HclBlock, baseCtx *hcl.EvalContext) error {
	a.planned = ActionConfig{}
	a.plannedValue = cty.NilVal
	a.plannedSet = false
	return decodeAction(block, baseCtx, TypeGitPush, &a.planned)
}

func (a *GitPushAction) ExecuteDuringPlan() error {
	a.plannedValue = newActionValue(a.Address(), a.Name(), TypeGitPush, map[string]cty.Value{
		"url":        cty.UnknownVal(cty.String),
		"ref":        cty.UnknownVal(cty.String),
		"commit_sha": cty.UnknownVal(cty.String),
	})
	a.plannedSet = true
	return nil
}

// Values publishes `{ address, kind, type, name, url, ref, commit_sha }` for golden's
// `action.git_push.<name>` evaluation tree.
func (a *GitPushAction) Values() map[string]cty.Value {
	if !a.plannedSet {
		return nil
	}
	return a.plannedValue.AsValueMap()
}

// GitHubPRAction plans `action "github_pr" "<name>" {}`.
type GitHubPRAction struct {
	*golden.BaseBlock
	planned      ActionConfig
	plannedValue cty.Value
	plannedSet   bool
}

func (a *GitHubPRAction) Type() string            { return TypeGitHubPR }
func (a *GitHubPRAction) BlockType() string       { return BlockName }
func (a *GitHubPRAction) AddressLength() int      { return 3 }
func (a *GitHubPRAction) CanExecutePrePlan() bool { return false }

// ActionConfig returns the plan-time snapshot of the decoded block.
func (a *GitHubPRAction) ActionConfig() ActionConfig { return a.planned.Clone() }

func (a *GitHubPRAction) Decode(block *golden.HclBlock, baseCtx *hcl.EvalContext) error {
	a.planned = ActionConfig{}
	a.plannedValue = cty.NilVal
	a.plannedSet = false
	return decodeAction(block, baseCtx, TypeGitHubPR, &a.planned)
}

func (a *GitHubPRAction) ExecuteDuringPlan() error {
	a.plannedValue = newActionValue(a.Address(), a.Name(), TypeGitHubPR, map[string]cty.Value{
		"pr_number":   cty.UnknownVal(cty.Number),
		"pr_url":      cty.UnknownVal(cty.String),
		"head_branch": cty.UnknownVal(cty.String),
		"base_branch": cty.UnknownVal(cty.String),
		"head_sha":    cty.UnknownVal(cty.String),
	})
	a.plannedSet = true
	return nil
}

// Values publishes `{ address, kind, type, name, pr_number, pr_url, head_branch,
// base_branch, head_sha }` for golden's `action.github_pr.<name>` evaluation tree.
func (a *GitHubPRAction) Values() map[string]cty.Value {
	if !a.plannedSet {
		return nil
	}
	return a.plannedValue.AsValueMap()
}

// PlannedBlock is implemented by every registered action block. The planner uses it to
// export `action` nodes without switching on each concrete type.
type PlannedBlock interface {
	golden.Block
	ActionConfig() ActionConfig
}

var (
	_ golden.Block    = (*ToolAction)(nil)
	_ golden.Block    = (*GitPushAction)(nil)
	_ golden.Block    = (*GitHubPRAction)(nil)
	_ golden.Valuable = (*ToolAction)(nil)
	_ golden.Valuable = (*GitPushAction)(nil)
	_ golden.Valuable = (*GitHubPRAction)(nil)
	_ PlannedBlock    = (*ToolAction)(nil)
	_ PlannedBlock    = (*GitPushAction)(nil)
	_ PlannedBlock    = (*GitHubPRAction)(nil)
)
