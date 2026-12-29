package run

import (
	"encoding/json"
	"errors"
	"fmt"
	trapspec "github.com/lonegunmanb/sofa/internal/trap/spec"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/sofa/internal/plan"
	nibspec "github.com/lonegunmanb/sofa/internal/spec"
	nibartifact "github.com/lonegunmanb/sofa/nib/artifact"
	nibbrand "github.com/lonegunmanb/sofa/nib/brand"
	"github.com/zclconf/go-cty/cty"
)

// After-chain vocabulary shared by the orchestrator and every host adapter.
const (
	AfterKindAction = "action"
	AfterKindTrap   = "trap"

	TrapTypeProbe    = "probe"
	TrapTypeGitHubPR = "github_pr"

	DefaultMaxReworks       = 5
	DefaultTrapPollInterval = time.Minute
)

// EvalScope is the immutable HCL evaluation scope of one plan module.
type EvalScope struct {
	Plan        *plan.Plan
	ParentPlans []*plan.Plan
	BaseDir     string
}

// WorkerImport is one import_artifact declaration consumed at dispatch time.
type WorkerImport struct {
	Path    string
	Sources cty.Value
}

// WorkerConfig is the host materialization of one worker declaration. It carries only the fields
// the generic orchestrator consumes; the host keeps the full configuration behind its own type.
type WorkerConfig struct {
	// Raw is the host's complete worker-configuration JSON, forwarded verbatim to the node boundary.
	Raw               json.RawMessage
	SourceURL         string
	Upstream          cty.Value
	UpstreamRef       string
	UpstreamSHA       string
	UpstreamURL       string
	SystemPrompt      cty.Value
	Prompt            cty.Value
	Imports           map[string]WorkerImport
	ResourceAddresses []string
}

// ResolvedUpstream is the host-resolved upstream triple of a merge declaration.
type ResolvedUpstream struct {
	URL        string
	Ref        string
	CommitSHA  string
	SourceAddr string
}

// MergePolicy is the host materialization of one merge declaration.
type MergePolicy struct {
	Name             string
	Upstream         ResolvedUpstream
	SourceURL        string
	Sources          []string
	SourcesKnown     bool
	BranchCount      int
	BranchCountKnown bool
	Strategy         string
	MaxReworks       int
	MaxReworksSet    bool
	Sandbox          cty.Value
	Gatekeepers      []nibspec.GatekeeperConfig
	Tolerations      []string
}

// DynamicWorkerItem is one expanded dynamic worker instance.
type DynamicWorkerItem struct {
	Name   string
	Config WorkerConfig
	Value  cty.Value
}

// SerializedWorkerEval is the host materialization of a serialized_worker declaration.
type SerializedWorkerEval struct {
	Address   string
	Name      string
	URL       string
	Ref       string
	CommitSHA string
	Unknown   bool
	Workers   []DynamicWorkerItem
}

// BoundModule is one evaluated child module with its runtime inputs materialized.
type BoundModule struct {
	Plan   *plan.Plan
	Inputs map[string]cty.Value
}

// SourceRuntimeState captures the runtime resolution of a source block.
type SourceRuntimeState struct {
	Address   string
	Name      string
	URL       string
	Branch    string
	CommitSHA string
}

// ArtifactRuntimeState captures a published runtime artifact produced by a worker.
type ArtifactRuntimeState struct {
	ID            string
	Name          string
	Type          string
	RelPath       string
	ContainerPath string
	Description   string
	Required      bool
	NonEmpty      bool
}

// WorkerRuntimeResult captures the completed runtime outputs of a worker node.
type WorkerRuntimeResult struct {
	Address    string
	Name       string
	WorkBranch string
	CommitSHA  string
	Result     *string
	Artifacts  map[string]ArtifactRuntimeState
}

// DynamicWorkerRuntimeResult captures the runtime outputs of a dynamic_worker node.
type DynamicWorkerRuntimeResult struct {
	Address   string
	Name      string
	Keys      []string
	Instances map[string]WorkerRuntimeResult
	Partial   bool
}

// SerializedWorkerRuntimeResult captures the rolling chain state of a serialized_worker node.
type SerializedWorkerRuntimeResult struct {
	Address         string
	Name            string
	URL             string
	InitialURL      string
	WorkBranch      string
	CommitSHA       string
	WorkBranches    []string
	WorkBranchKnown []bool
	Workers         map[string]WorkerRuntimeResult
	Completed       bool
}

// MergeRuntimeResult captures the completed runtime outputs of a merge node.
type MergeRuntimeResult struct {
	Address    string
	Name       string
	WorkBranch string
	CommitSHA  string
}

// ModuleRuntimeResult captures the evaluated outputs of a completed child module node.
type ModuleRuntimeResult struct {
	Address string
	Outputs map[string]cty.Value
}

// RuntimeState holds all completed node results injected into an Apply-time EvalContext.
type RuntimeState struct {
	Sources           map[string]SourceRuntimeState
	Workers           map[string]WorkerRuntimeResult
	DynamicWorkers    map[string]DynamicWorkerRuntimeResult
	SerializedWorkers map[string]SerializedWorkerRuntimeResult
	Merges            map[string]MergeRuntimeResult
	Modules           map[string]ModuleRuntimeResult
}

// AfterStepSpec is one resolved step of a host node's after chain.
type AfterStepSpec struct {
	Index   int
	Kind    string
	Address string
}

// AfterHost identifies the host whose after chain must be resolved.
type AfterHost struct {
	Node      plan.NodeSpec
	Instance  string
	AfterExpr string
}

// CallerState is the runtime host state injected into an after step as `caller`.
type CallerState struct {
	Kind       string
	Name       string
	URL        string
	WorkBranch string
	CommitSHA  string
	Result     *string
	Artifacts  map[string]ArtifactRuntimeState
}

// AfterStepOutput pairs a completed chain step with its typed action output.
type AfterStepOutput struct {
	Step   AfterStepSpec
	Output cty.Value
}

// TrapConfig is the evaluated plan/runtime snapshot of one polling trap.
type TrapConfig struct {
	Type           string
	Name           string
	Timeout        *time.Duration
	PollInterval   *time.Duration
	EnvRefs        map[string]string
	PassOn         []string
	Reworks        []trapspec.TrapRework
	ChecksFailFast bool
	Input          cty.Value
	Tool           string
	Sandbox        cty.Value
	Source         cty.Value
	PRNumber       cty.Value
}

// EvalWorkerRequest materializes one worker declaration.
type EvalWorkerRequest struct {
	EvalCtx *hcl.EvalContext
	Scope   *EvalScope
	Node    plan.NodeSpec
}

// EvalDynamicWorkerRequest expands one dynamic_worker declaration.
type EvalDynamicWorkerRequest struct {
	EvalCtx *hcl.EvalContext
	Scope   *EvalScope
	Node    plan.NodeSpec
}

// EvalSerializedWorkerRequest materializes one serialized_worker declaration.
type EvalSerializedWorkerRequest struct {
	EvalCtx *hcl.EvalContext
	Scope   *EvalScope
	Node    plan.NodeSpec
}

// EvalSerializedWorkerSliceRequest materializes one ready serialized slice.
type EvalSerializedWorkerSliceRequest struct {
	EvalCtx *hcl.EvalContext
	Scope   *EvalScope
	Node    plan.NodeSpec
	Name    string
}

// EvalMergeRequest materializes one merge declaration.
type EvalMergeRequest struct {
	EvalCtx *hcl.EvalContext
	Scope   *EvalScope
	Node    plan.NodeSpec
}

// EvalModuleRequest evaluates one child module's runtime inputs.
type EvalModuleRequest struct {
	EvalCtx *hcl.EvalContext
	Scope   *EvalScope
	Node    plan.NodeSpec
}

// EvalPlanOutputsRequest evaluates the outputs of a plan in one scope.
type EvalPlanOutputsRequest struct {
	Plan    *plan.Plan
	EvalCtx *hcl.EvalContext
}

// BuildEvalContextRequest builds the Apply-time HCL context of one plan.
type BuildEvalContextRequest struct {
	Plan    *plan.Plan
	Parents []*plan.Plan
	State   RuntimeState
}

// EvalAfterChainRequest resolves one host's ordered after chain.
type EvalAfterChainRequest struct {
	EvalCtx *hcl.EvalContext
	Host    AfterHost
}

// EvalAfterStepRequest evaluates one after step's configuration or tolerations.
type EvalAfterStepRequest struct {
	EvalCtx      *hcl.EvalContext
	Scope        *EvalScope
	Step         AfterStepSpec
	Caller       CallerState
	Predecessors []AfterStepOutput
}

// EvalPollTrapRequest evaluates one polling trap's configuration or tolerations.
type EvalPollTrapRequest struct {
	EvalCtx      *hcl.EvalContext
	Scope        *EvalScope
	TrapNode     plan.NodeSpec
	Step         AfterStepSpec
	Caller       CallerState
	Predecessors []AfterStepOutput
}

// EffectiveEnvKeysRequest recomputes the credential set of an overridden worker.
type EffectiveEnvKeysRequest struct {
	Plan             *plan.Plan
	CanonicalAddress string
	Original         WorkerConfig
	Effective        WorkerConfig
}

// CallerValue renders CallerState as the `caller` cty object.
func CallerValue(c CallerState) cty.Value {
	result := cty.NullVal(cty.String)
	if c.Result != nil {
		result = cty.StringVal(*c.Result)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"kind":        cty.StringVal(c.Kind),
		"name":        cty.StringVal(c.Name),
		"url":         cty.StringVal(c.URL),
		"work_branch": cty.StringVal(c.WorkBranch),
		"commit_sha":  cty.StringVal(c.CommitSHA),
		"result":      result,
		"artifact":    callerArtifactsObject(c.Artifacts),
	})
}

func callerArtifactsObject(runtimeArtifacts map[string]ArtifactRuntimeState) cty.Value {
	if len(runtimeArtifacts) == 0 {
		return cty.EmptyObjectVal
	}
	out := make(map[string]cty.Value, len(runtimeArtifacts))
	for name, rt := range runtimeArtifacts {
		containerPath := rt.ContainerPath
		if containerPath == "" {
			containerPath = nibartifact.ArtifactSpec{Name: name, Path: rt.RelPath}.ContainerPathFor(nibbrand.DefaultSofa())
		}
		out[name] = cty.ObjectVal(map[string]cty.Value{
			"id":          cty.StringVal(rt.ID),
			"name":        cty.StringVal(name),
			"kind":        cty.StringVal("artifact"),
			"type":        cty.StringVal(rt.Type),
			"path":        cty.StringVal(containerPath),
			"rel_path":    cty.StringVal(rt.RelPath),
			"description": cty.StringVal(rt.Description),
			"required":    cty.BoolVal(rt.Required),
			"non_empty":   cty.BoolVal(rt.NonEmpty),
		})
	}
	return cty.ObjectVal(out)
}

// WorkerCaller builds the host state of a completed worker node.
func WorkerCaller(node plan.NodeSpec, res WorkerRuntimeResult) CallerState {
	return CallerState{
		Kind:       "worker",
		Name:       nonEmptyString(res.Name, nodeSimpleName(node)),
		URL:        readCtyStringAttr(node.Config, "source_url"),
		WorkBranch: res.WorkBranch,
		CommitSHA:  res.CommitSHA,
		Result:     res.Result,
		Artifacts:  res.Artifacts,
	}
}

// DynamicWorkerCaller builds the host state of one completed dynamic_worker instance.
func DynamicWorkerCaller(node plan.NodeSpec, instance string, res WorkerRuntimeResult) CallerState {
	url := readCtyStringAttr(dynamicWorkerElementByName(node, instance), "source_url")
	if url == "" {
		url = readCtyStringAttr(node.Config, "source_url")
	}
	return CallerState{
		Kind:       "dynamic_worker",
		Name:       instance,
		URL:        url,
		WorkBranch: res.WorkBranch,
		CommitSHA:  res.CommitSHA,
		Result:     res.Result,
		Artifacts:  res.Artifacts,
	}
}

// SerializedWorkerCaller builds the host state of one completed serialized_worker slice.
func SerializedWorkerCaller(node plan.NodeSpec, instance string, res WorkerRuntimeResult, runtimeURL string) CallerState {
	url := strings.TrimSpace(runtimeURL)
	if url == "" {
		url = readCtyStringAttr(dynamicWorkerElementByName(node, instance), "source_url")
	}
	if url == "" {
		url = readCtyStringAttr(node.Config, "source_url")
	}
	if url == "" {
		url = readCtyStringAttr(node.Config, "url")
	}
	if url == "" && node.Config != cty.NilVal && node.Config.Type().IsObjectType() && node.Config.Type().HasAttribute("upstream") {
		url = readCtyStringAttr(node.Config.GetAttr("upstream"), "url")
	}
	return CallerState{
		Kind:       "serialized_worker",
		Name:       instance,
		URL:        url,
		WorkBranch: res.WorkBranch,
		CommitSHA:  res.CommitSHA,
		Result:     res.Result,
		Artifacts:  res.Artifacts,
	}
}

// MergeCaller builds the host state of a completed merge node.
func MergeCaller(node plan.NodeSpec, res MergeRuntimeResult) CallerState {
	return CallerState{
		Kind:       "merge",
		Name:       nonEmptyString(res.Name, nodeSimpleName(node)),
		URL:        readCtyStringAttr(node.Config, "source_url"),
		WorkBranch: res.WorkBranch,
		CommitSHA:  res.CommitSHA,
	}
}

func dynamicWorkerElementByName(node plan.NodeSpec, name string) cty.Value {
	if node.Config == cty.NilVal || !node.Config.Type().IsObjectType() || !node.Config.Type().HasAttribute("workers") {
		return cty.NilVal
	}
	unmarked, _ := node.Config.GetAttr("workers").UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return cty.NilVal
	}
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		if readCtyStringAttr(elem, "name") == name {
			return elem
		}
	}
	return cty.NilVal
}

var errTrapPollTimeout = errors.New("trap poll timed out")

// trapPollState mirrors the deterministic outcome of one poll tick.
type trapPollState string

const (
	trapPollWaiting  trapPollState = "WAITING"
	trapPollPass     trapPollState = "PASS"
	trapPollRework   trapPollState = "REWORK"
	trapPollPRClosed trapPollState = "PR_CLOSED"
)

// pollDeadlineAt returns the outer timeout deadline. ok is false when no timeout is set.
func pollDeadlineAt(armedAt time.Time, timeout *time.Duration) (time.Time, bool) {
	if timeout == nil {
		return time.Time{}, false
	}
	return armedAt.Add(*timeout), true
}

// pollExpired reports whether now has reached the outer timeout of a step armed at armedAt.
func pollExpired(armedAt, now time.Time, timeout *time.Duration) bool {
	if timeout == nil {
		return false
	}
	return !now.Before(armedAt.Add(*timeout))
}

// effectivePollInterval normalizes a nil or non-positive configured interval.
func effectivePollInterval(cfg TrapConfig) time.Duration {
	if cfg.PollInterval == nil || *cfg.PollInterval <= 0 {
		return DefaultTrapPollInterval
	}
	return *cfg.PollInterval
}

// trapPollTimeoutError builds the outer timeout error with the historical message.
func trapPollTimeoutError(address string, timeout time.Duration, lastObserved string) error {
	last := strings.TrimSpace(lastObserved)
	if last == "" {
		last = "unknown"
	}
	return fmt.Errorf("trap %s poll timed out after %s (last observed status %q): %w",
		address, timeout, last, errTrapPollTimeout)
}
