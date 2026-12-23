package run

import (
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
)

// WorkerConfigSummary is the sanitized, read-only configuration projection of a worker node.
// Source is "dispatch" when derived from NodeActor's authoritative DispatchSpec, or "plan"
// when statically projected from the compiled .sofaplan for an undispatched (PENDING) node.
type WorkerConfigSummary struct {
	Source               string                   `json:"source"` // "dispatch" | "plan"
	Model                string                   `json:"model,omitempty"`
	Profile              string                   `json:"profile,omitempty"`
	ReasoningEffort      string                   `json:"reasoning_effort,omitempty"`
	Harness              *ResolvedHarnessSummary  `json:"harness,omitempty"`
	Sandbox              *ResolvedSandboxSummary  `json:"sandbox,omitempty"`
	ModelProvider        *ResolvedProviderSummary `json:"model_provider,omitempty"`
	UpstreamRef          string                   `json:"upstream_ref,omitempty"`
	UpstreamExpr         string                   `json:"upstream_expr,omitempty"`
	BaseSHA              string                   `json:"base_sha,omitempty"`
	RequiredArch         string                   `json:"required_arch,omitempty"`
	Permission           string                   `json:"permission,omitempty"`
	WritablePaths        []string                 `json:"writable_paths,omitempty"` //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	InitialWritablePaths []string                 `json:"initial_writable_paths"`   // nil encodes null (unrestricted), [] encodes an explicitly empty restricted allowlist (Issue #167)
	GrantedWritablePaths []string                 `json:"granted_writable_paths"`
	Timeout              string                   `json:"timeout,omitempty"`
	CheckpointRounds     int                      `json:"checkpoint_rounds,omitempty"`
	CheckpointToolCalls  int                      `json:"checkpoint_tool_calls,omitempty"`
	CheckpointInterval   string                   `json:"checkpoint_interval,omitempty"`
	MaxProtocolAttempts  int                      `json:"max_protocol_attempts,omitempty"`
	Retry                *RetrySummary            `json:"retry,omitempty"`
	ToolIDs              []string                 `json:"tool_ids,omitempty"`         //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	MCPToolIDs           []string                 `json:"mcp_tool_ids,omitempty"`     //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	MCPResourceIDs       []string                 `json:"mcp_resource_ids,omitempty"` //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	TerminateToolID      string                   `json:"terminate_tool_id,omitempty"`
	AllowedTools         []string                 `json:"allowed_tools,omitempty"`     //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	DisallowedTools      []string                 `json:"disallowed_tools,omitempty"`  //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	ToolCallQuota        map[string]int           `json:"tool_call_quota,omitempty"`   //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	SkillDirectories     []string                 `json:"skill_directories,omitempty"` //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	Skills               []string                 `json:"skills,omitempty"`            //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	DisabledSkills       []string                 `json:"disabled_skills,omitempty"`   //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	Artifacts            []ArtifactDeclSummary    `json:"artifacts,omitempty"`         //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	Imports              []ImportArtifactSummary  `json:"imports,omitempty"`           //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	SystemPrompt         string                   `json:"system_prompt,omitempty"`
	SystemPromptMasked   bool                     `json:"system_prompt_masked,omitempty"`
	SystemPromptDeferred bool                     `json:"system_prompt_deferred,omitempty"`
	Prompt               string                   `json:"prompt,omitempty"`
	PromptMasked         bool                     `json:"prompt_masked,omitempty"`
	PromptDeferred       bool                     `json:"prompt_deferred,omitempty"`
	QC                   *WorkerQCSummary         `json:"qc,omitempty"`
	Fallbacks            []FallbackSummary        `json:"fallbacks,omitempty"` //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
}

// ResolvedSandboxSummary is the read-only sandbox projection. Resource, constraint, affinity and
// nesting detail is reused verbatim from the sandbox spec so no second schema drifts.
type ResolvedSandboxSummary struct {
	Address          string                            `json:"address,omitempty"`
	Runtime          string                            `json:"runtime,omitempty"`
	Image            string                            `json:"image,omitempty"`
	Network          string                            `json:"network,omitempty"`
	Resources        *sandboxspec.ResourcesSpec        `json:"resources,omitempty"`
	Constraints      []sandboxspec.ConstraintSpec      `json:"constraints,omitempty"` //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	Affinities       []sandboxspec.AffinitySpec        `json:"affinities,omitempty"`  //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	Mounts           []SandboxMountSummary             `json:"mounts,omitempty"`      //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	ContainerNesting *sandboxspec.ContainerNestingSpec `json:"container_nesting,omitempty"`
}

type SandboxMountSummary struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

type ResolvedHarnessSummary struct {
	Address   string            `json:"address,omitempty"`
	Name      string            `json:"name,omitempty"`
	Source    string            `json:"source,omitempty"`
	Version   string            `json:"version,omitempty"`
	Signature string            `json:"signature,omitempty"`
	EnvRefs   map[string]string `json:"env_refs,omitempty"` //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	Options   map[string]any    `json:"options,omitempty"`  //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
}

// ResolvedProviderSummary never carries credential material: only refs, existence booleans and
// sorted header names.
type ResolvedProviderSummary struct {
	Address              string        `json:"address,omitempty"`
	Type                 string        `json:"type,omitempty"`
	Endpoint             string        `json:"endpoint,omitempty"`
	WireAPI              string        `json:"wire_api,omitempty"`
	Transport            string        `json:"transport,omitempty"`
	APIKeyRef            string        `json:"api_key_ref,omitempty"`
	BearerTokenRef       string        `json:"bearer_token_ref,omitempty"`
	HasInlineAPIKey      bool          `json:"has_inline_api_key,omitempty"`
	HasInlineBearerToken bool          `json:"has_inline_bearer_token,omitempty"`
	HeaderKeys           []string      `json:"header_keys,omitempty"` //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	Retry                *RetrySummary `json:"retry,omitempty"`
}

type RetrySummary struct {
	LifecycleRetries  *int     `json:"lifecycle_retries,omitempty"`
	ModelCallRetries  *int     `json:"model_call_retries,omitempty"`
	Interval          string   `json:"interval,omitempty"`
	MaxInterval       string   `json:"max_interval,omitempty"`
	ErrorMessageRegex []string `json:"error_message_regex,omitempty"` //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
}

type ArtifactDeclSummary struct {
	Name string `json:"name"`
	Type string `json:"type,omitempty"`
}

type ImportArtifactSummary struct {
	Name string `json:"name"`
	Desc string `json:"desc,omitempty"`
}

type GatekeeperSummary struct {
	Name             string   `json:"name"`
	Command          []string `json:"command,omitempty"` //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	WorkingDir       string   `json:"working_dir,omitempty"`
	Timeout          string   `json:"timeout,omitempty"`
	ExpectExitCode   int      `json:"expect_exit_code,omitempty"`
	RequireCleanTree bool     `json:"require_clean_worktree"`
}

type WorkerQCSummary struct {
	Model                  string              `json:"model,omitempty"`
	Profile                string              `json:"profile,omitempty"`
	ReasoningEffort        string              `json:"reasoning_effort,omitempty"`
	ModelProvider          string              `json:"model_provider,omitempty"`
	Harness                string              `json:"harness,omitempty"`
	Sandbox                string              `json:"sandbox,omitempty"`
	Permission             string              `json:"permission,omitempty"`
	MaxQCRounds            int                 `json:"max_qc_rounds,omitempty"`
	MaxQCNegotiationRounds int                 `json:"max_qc_negotiation_rounds,omitempty"`
	MaxGatekeeperReworks   int                 `json:"max_gatekeeper_reworks,omitempty"`
	Criteria               map[string]string   `json:"criteria,omitempty"` //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	CriteriaMasked         bool                `json:"criteria_masked,omitempty"`
	CriteriaDeferred       bool                `json:"criteria_deferred,omitempty"`
	Gatekeepers            []GatekeeperSummary `json:"gatekeepers,omitempty"`       //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	ToolIDs                []string            `json:"tool_ids,omitempty"`          //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	AllowedTools           []string            `json:"allowed_tools,omitempty"`     //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	DisallowedTools        []string            `json:"disallowed_tools,omitempty"`  //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	ToolCallQuota          map[string]int      `json:"tool_call_quota,omitempty"`   //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	SkillDirectories       []string            `json:"skill_directories,omitempty"` //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	Skills                 []string            `json:"skills,omitempty"`            //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	DisabledSkills         []string            `json:"disabled_skills,omitempty"`   //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	Retry                  *RetrySummary       `json:"retry,omitempty"`
}

type FallbackSummary struct {
	Name       string   `json:"name"`
	On         []string `json:"on,omitempty"` //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
	Target     string   `json:"target,omitempty"`
	MaxReworks int      `json:"max_reworks,omitempty"`
	Artifacts  []string `json:"artifacts,omitempty"` //nolint:tmgocheck // optional node-config projection field omitted when empty by frozen wire contract
}
