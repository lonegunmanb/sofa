package runner

import (
	"context"
	"encoding/json"
	"time"

	gitpkg "github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/harness"
	"github.com/lonegunmanb/sofa/nib/harness/installer"
	mcppkg "github.com/lonegunmanb/sofa/nib/mcp"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
)

// PluginResolveConfig carries the harness-plugin resolution limits for one execution.
type PluginResolveConfig struct {
	LockFile           harness.PluginLockFile `json:"lock_file,omitempty"`
	MaxSingleFileBytes int64                  `json:"max_single_file_bytes,omitempty"`
	MaxTotalBytes      int64                  `json:"max_total_bytes,omitempty"`
	MaxEntries         int                    `json:"max_entries,omitempty"`
}

// ExternalToolEnvConfig holds optional runtime env/env_refs/timeout overrides for an external_tool.
type ExternalToolEnvConfig struct {
	Env     map[string]string
	EnvRefs map[string]string
	Timeout time.Duration
}

// ExecuteNodeRequest is the wire payload of the `start_node` Dapr route: every planned input and
// resolved dependency needed to run one node. The substrate validates and fences it; the injected
// NodeExecutor interprets the domain payload.
type ExecuteNodeRequest struct {
	ProcessID string `json:"process_id,omitempty"`
	LeaseID   string `json:"lease_id"`
	LeaseKey  string `json:"lease_key,omitempty"`
	RunID     string `json:"run_id"`
	NodeAddr  string `json:"node_addr"`
	Epoch     uint64 `json:"epoch"`
	RepoURL   string `json:"repo_url"`
	// BasedSource carries the resolved upstream ref; the legacy HCL attribute was removed in 045.
	BasedSource string            `json:"based_source,omitempty"`
	BaseSHA     string            `json:"base_sha,omitempty"`
	Auth        gitpkg.AuthConfig `json:"auth,omitempty"`
	// Worker is the host's decoded worker plan as opaque JSON. The substrate never interprets it:
	// it is handed back to the injected NodeExecutor verbatim so a host keeps its own rich plan
	// type, complete with HCL/cty decoding, on its own side of the boundary.
	Worker         json.RawMessage                      `json:"worker"`
	SystemPrompt   string                               `json:"system_prompt,omitempty"`
	Prompt         string                               `json:"prompt,omitempty"`
	QCPrompt       string                               `json:"qc_prompt,omitempty"`
	Sandboxes      map[string]sandboxspec.SandboxConfig `json:"sandboxes,omitempty"`
	Harnesses      map[string]harnessspec.HarnessConfig `json:"harnesses,omitempty"`
	ModelProviders map[string]provider.Config           `json:"model_providers,omitempty"`
	MCPServers     []mcppkg.Config                      `json:"mcp_servers,omitempty"`
	MCPResources   []toolruntime.MCPResourceSpec        `json:"mcp_resources,omitempty"`
	Tools          map[string]plan.ToolSpec             `json:"tools,omitempty"`
	ToolEnvs       map[string]ExternalToolEnvConfig     `json:"tool_envs,omitempty"`
	Imports        []artifact.ImportRequest             `json:"imports,omitempty"`
	ResolvedEnv    map[string]string                    `json:"resolved_env,omitempty"`
	// SecretKeys names the ResolvedEnv entries that are credentials, so the executor can scrub
	// them from streaming logs, archived JSONL and failure reports (slice 068).
	SecretKeys []string `json:"secret_keys,omitempty"`
	// SecretValues carries raw sensitive plan-input-variable values. They are scrubbed from logs
	// and archived metadata but never injected into ResolvedEnv, so they cannot reach the container.
	SecretValues          []string            `json:"secret_values,omitempty"`
	PlanBlobKey           string              `json:"plan_blob_key,omitempty"`
	PlanSHA256            string              `json:"plan_sha256,omitempty"`
	BundlePath            string              `json:"bundle_path,omitempty"`
	TargetPlatform        *installer.Platform `json:"target_platform,omitempty"`
	PluginResolve         PluginResolveConfig `json:"plugin_resolve,omitempty"`
	MaxGatekeeperReworks  int                 `json:"max_gatekeeper_reworks,omitempty"`
	MaxArtifactReworks    int                 `json:"max_artifact_reworks,omitempty"`
	StallTimeout          time.Duration       `json:"stall_timeout,omitempty"`
	WatchdogCheckInterval time.Duration       `json:"watchdog_check_interval,omitempty"`
	// PresignedGetURLs maps blob keys to short-lived read URLs minted by the node actor so a
	// zero-credential worker can read artifact bodies (slice 070).
	PresignedGetURLs map[string]string `json:"presigned_get_urls,omitempty"`
	// AllocatedDevices carries the accelerator devices leased to this execution. It only drives
	// per-device CDI flags and host-level CUDA_VISIBLE_DEVICES isolation (slice 065).
	AllocatedDevices []sandboxspec.AllocatedDevice `json:"allocated_devices,omitempty"`
	// ArbitrationDirective carries the human ruling that unblocks a duo_review arbitration pause
	// (slice 157); the runner consumes it in slice 158.
	ArbitrationDirective *ArbitrationResumeDirective `json:"arbitration_directive,omitempty"`
	// ArbitrationCompleted marks that the single duo_review arbitration already ran for this node.
	ArbitrationCompleted bool `json:"arbitration_completed,omitempty"`
	// PreviousBaselineCheckpoints carries the read-only baseline a rework replaced, so the worker
	// can expose its workspace, diff and staged artifacts without resuming them.
	PreviousBaselineCheckpoints []nibcheckpoint.CheckpointRecord `json:"previous_baseline_checkpoints,omitempty"`
}

// ExecuteNodeResult is the outcome of one node execution.
// StartNodeRequest is the daemon start_node payload; identical to ExecuteNodeRequest.
type StartNodeRequest = ExecuteNodeRequest

type ExecuteNodeResult = NodeOutcome

// NodeExecutor runs exactly one node execution. It is the mandatory domain seam of the Worker
// daemon: a host either registers one or the node route is disabled.
type NodeExecutor interface {
	ExecuteNode(ctx context.Context, req ExecuteNodeRequest, env ExecutionEnv) (ExecuteNodeResult, error)
}
