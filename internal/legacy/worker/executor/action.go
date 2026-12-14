package executor

import (
	"context"

	"github.com/lonegunmanb/sofa/internal/plan"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/zclconf/go-cty/cty"
)

// ExecuteActionRequest is the wire payload of the `execute_action` Dapr route. Config and Caller
// arrive already evaluated; the substrate never evaluates HCL.
type ExecuteActionRequest struct {
	ProcessID    string `json:"process_id,omitempty"`
	RunID        string `json:"run_id"`
	HostNodeAddr string `json:"host_node_addr,omitempty"`
	Epoch        uint64 `json:"epoch,omitempty"`
	StepIndex    int    `json:"step_index,omitempty"`

	Action  ActionNodeAddress `json:"action"`
	Config  ActionWireValue   `json:"config"`
	Caller  *ActionWireValue  `json:"caller,omitempty"`
	EnvRefs map[string]string `json:"env_refs,omitempty"` // names only; values are resolved locally
	// SecretKeys names the env/credential refs the executor must scrub from action output and
	// errors (slice 068). Values themselves never cross the wire.
	SecretKeys []string `json:"secret_keys,omitempty"`

	TimeoutNanos *int64      `json:"timeout_nanoseconds,omitempty"`
	Retry        ActionRetry `json:"retry,omitempty"`
	HasRetry     bool        `json:"has_retry,omitempty"`

	// action "tool" binding (049c resolvers).
	ToolID         string                    `json:"tool_id,omitempty"`
	Tool           plan.ToolSpec             `json:"tool,omitempty"`
	SandboxAddress string                    `json:"sandbox_address,omitempty"`
	Sandbox        sandboxspec.SandboxConfig `json:"sandbox,omitempty"`
	// AllocatedDevices carries the accelerator devices leased for this action's node; when empty
	// the substrate falls back to the allocation recorded at start_node for the same run/node.
	AllocatedDevices []sandboxspec.AllocatedDevice `json:"allocated_devices,omitempty"`

	// github_pr `into` credentials, keyed by source address (e.g. "source.repo").
	SourceCredentials map[string]SourceCredential `json:"source_credentials,omitempty"`

	BundleDir    string   `json:"bundle_dir,omitempty"`
	ImportsDir   string   `json:"imports_dir,omitempty"`
	WorkspaceDir string   `json:"workspace_dir,omitempty"`
	SkillDirs    []string `json:"skill_dirs,omitempty"`

	// PresignedGetURLs maps blob keys to short-lived read URLs so a zero-credential executor can
	// read artifact bodies (for example github_pr) without global credentials.
	PresignedGetURLs map[string]string `json:"presigned_get_urls,omitempty"`
}

// ExecuteActionResult is the domain outcome of one action. The substrate echoes the fencing
// tokens and never inspects Output beyond scrubbing it.
type ExecuteActionResult struct {
	// Output is the typed action output, handed straight to `after.<host>.<step>.output`.
	Output        cty.Value
	Attempts      int
	DurationNanos int64
	// UpdatedURL/UpdatedBranch/UpdatedSHA expose the GitHub hand-off token of a
	// `github_push`/`github_pr` action; every other action leaves them empty.
	UpdatedURL    string
	UpdatedBranch string
	UpdatedSHA    string
}

// ActionExecutor runs exactly one configured action.
type ActionExecutor interface {
	ExecuteAction(ctx context.Context, req ExecuteActionRequest, env ExecutionEnv) (ExecuteActionResult, error)
}
