package executor

import (
	"context"

	"github.com/lonegunmanb/sofa/internal/plan"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/zclconf/go-cty/cty"
)

// PollTrapRequest is one `poll_trap` attempt. Exactly one probe tool run or one GitHub REST read
// happens per call; every value is already evaluated by the caller, so no HCL/cty expression,
// `sandbox` block or `source` block is resolved here.
type PollTrapRequest struct {
	ProcessID    string `json:"process_id,omitempty"`
	RunID        string `json:"run_id"`
	HostNodeAddr string `json:"host_node_addr,omitempty"`
	Epoch        uint64 `json:"epoch,omitempty"`
	StepIndex    int    `json:"step_index"`

	Address  string `json:"address"`
	TrapType string `json:"trap_type"`
	TrapName string `json:"trap_name"`

	// `trap "probe"` binding.
	ToolID         string                    `json:"tool_id,omitempty"`
	Tool           plan.ToolSpec             `json:"tool,omitempty"`
	SandboxAddress string                    `json:"sandbox_address,omitempty"`
	Sandbox        sandboxspec.SandboxConfig `json:"sandbox,omitempty"`
	// AllocatedDevices carries the accelerator devices leased for this trap's node; when empty the
	// substrate falls back to the allocation recorded at start_node for the same run/node.
	AllocatedDevices []sandboxspec.AllocatedDevice `json:"allocated_devices,omitempty"`
	SandboxRef       ActionWireValue               `json:"sandbox_ref"`
	Input            ActionWireValue               `json:"input"`
	EnvRefs          map[string]string             `json:"env_refs,omitempty"`

	// `trap "github_pr"` binding.
	Source         ActionWireValue `json:"source"`
	PRNumber       ActionWireValue `json:"pr_number"`
	ChecksFailFast bool            `json:"checks_fail_fast,omitempty"`

	// Shared trap surface.
	PassOn            []string         `json:"pass_on,omitempty"`
	Reworks           []TrapRework     `json:"reworks,omitempty"`
	TimeoutNanos      *int64           `json:"timeout_nanos,omitempty"`
	PollIntervalNanos *int64           `json:"poll_interval_nanos,omitempty"`
	ExpectedHeadSHA   string           `json:"expected_head_sha,omitempty"`
	ArmedAtUnixNano   int64            `json:"armed_at_unix_nano,omitempty"`
	Caller            *ActionWireValue `json:"caller,omitempty"`

	SourceCredentials map[string]SourceCredential `json:"source_credentials,omitempty"`

	BundleDir    string   `json:"bundle_dir,omitempty"`
	ImportsDir   string   `json:"imports_dir,omitempty"`
	WorkspaceDir string   `json:"workspace_dir,omitempty"`
	SkillDirs    []string `json:"skill_dirs,omitempty"`

	NowNanos *int64 `json:"now_nanos,omitempty"`
}

// PollTrapResult is the domain outcome of one poll. The substrate echoes the fencing tokens and
// scrubs every free-text field before it answers the caller.
type PollTrapResult struct {
	State            string
	Output           cty.Value
	Summary          string
	ReworkName       string
	ReworkOn         string
	LastObserved     string
	Details          map[string]string
	UpdatedURL       string
	UpdatedBranch    string
	UpdatedSHA       string
	PolledAtUnixNano int64
}

// TrapPoller runs exactly one poll attempt of a polling trap.
type TrapPoller interface {
	PollTrap(ctx context.Context, req PollTrapRequest, env ExecutionEnv) (PollTrapResult, error)
}

// TrapRework describes one rework target a trap may request when its probe fails. It carries no
// JSON tags on purpose: the wire keys stay the Go field names, exactly as the frozen trap wire
// already spells them.
type TrapRework struct {
	Name          string
	On            []string
	Target        string
	TargetRaw     string
	MaxReworks    int
	MaxReworksSet bool
}

// Clone returns a copy that does not share the On slice with the receiver.
func (r TrapRework) Clone() TrapRework {
	cloned := r
	cloned.On = append([]string(nil), r.On...)
	return cloned
}
