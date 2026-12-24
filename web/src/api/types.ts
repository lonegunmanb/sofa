export type RunStatus =
  | 'PENDING'
  | 'RUNNING'
  | 'WAITING_HUMAN'
  | 'PAUSING'
  | 'PAUSED'
  | 'SUCCEEDED'
  | 'FAILED'
  /** Async (`?no_wait=true`) delete acknowledged; branch/blob cleanup is still running. */
  | 'DELETING'
  | 'DELETED'

export type NodeStatus =
  | 'PENDING'
  | 'QUEUED_SLOT'
  | 'RUNNING'
  | 'WAITING_HUMAN'
  /** Zero-slot suspension of a host `after` chain step waiting on a timer trap. */
  | 'ARMED'
  | 'SUCCEEDED'
  | 'FALLBACK_TRIGGERED'
  | 'FAILED'
  | 'PAUSED'

export type DecisionCardKind =
  | 'request_decision'
  | 'pause_for_human'
  | 'trap_human'
  | 'trap_pr_closed'
  | 'arbitration'

/** One `file:line` citation backing an arbitration expert's claim (`session.ArbitratorEvidence`). */
export interface ArbitratorEvidence {
  file: string
  line: number
  quote?: string
}

/** One read-only expert conclusion of the `duo_review` arbitrator (`session.ArbitratorOpinion`). */
export interface ArbitratorOpinion {
  expert_role: 'expert1' | 'expert2'
  verdict: 'overrule_qc' | 'uphold_qc'
  failed_criteria?: string[]
  evidence?: ArbitratorEvidence[]
  root_cause?: string
  remediation_plan?: string
  summary: string
}

/** Durable trio of QC + both experts attached to a `kind: "arbitration"` card. */
export interface ArbitrationDecisionContext {
  trigger_round: number
  route_reason: string
  split_reason?: 'verdict_conflict' | 'criteria_mismatch'
  is_override_confirm: boolean
  failed_criteria?: string[]
  qc_summary: string
  expert1: ArbitratorOpinion
  expert2: ArbitratorOpinion
}

/** One selectable answer of a `trap "human"` decision card (mirrors node.TrapOption). */
export interface TrapOption {
  id: string
  label: string
  require_feedback?: boolean
}
export type DecisionCardStatus = 'PENDING' | 'ANSWERED' | 'INVALIDATED'
export type ConfigScope = 'global' | 'namespace'

/** Machine-triageable card domain (`session.DecisionCategory`). `release-gate` is host-only. */
export type DecisionCategory =
  | 'security'
  | 'architecture'
  | 'schema-api'
  | 'env-compat'
  | 'product-ux'
  | 'release-gate'

/** One question of a structured multi-question decision card (`session.DecisionQuestion`). */
export interface DecisionQuestion {
  id: string
  question: string
  options?: string[]
  option_hints?: Record<string, string>
  multi_select?: boolean
}

/** Operator answer for one question (`node.DecisionAnswer`). */
export interface DecisionAnswer {
  selected_options?: string[]
  text?: string
}

/** Objective host-observed context attached to every card (`node.DecisionContextSnapshot`). */
export interface DecisionContextSnapshot {
  node_kind: string
  work_branch?: string
  commit_sha?: string
  last_checkpoint_seq: number
  completed?: string[]
  test_evidence?: string[]
  recent_human_context?: string
}

export interface RunSummary {
  run_id: string
  namespace: string
  status: RunStatus
  plan_blob_key?: string
  plan_sha256?: string
  error_message?: string
  created_at: string
  updated_at: string
}

export type PauseSource = 'manual' | 'global' | 'estop'

/** Per-worker E-Stop acknowledgement returned by `POST /api/v1/system/emergency-stop`. */
export interface EmergencyStopWorkerAck {
  worker_app_id: string
  process_id?: string
  killed_leases: number
  killed_task_ids?: string[]
  killed_harness?: number
  error?: string
}

/** Durable control-plane pause state (mirrors `run.SystemPauseResp`). */
export interface SystemPauseState {
  paused: boolean
  /** Durable global E-Stop lock is active until explicit human resume. */
  estop?: boolean
  pause_source?: PauseSource
  killed_leases?: number
  worker_acks?: EmergencyStopWorkerAck[]
  unreachable_workers?: string[]
  /** Confirmed zero vs unreachable / failed discovery / pending fan-out status. */
  worker_estop_status?: string
  /** Worker enumeration failure detail when worker_estop_status is discovery_failed. */
  worker_discovery_error?: string
  /** Durable registry reconnect latch write still pending reconciliation. */
  registry_latch_error?: string
  reason?: string
  grace_seconds?: number
  immediate?: boolean
  paused_at?: string
  updated_at?: string
  global_paused_count: number
  manual_paused_count: number
  affected_run_ids?: string[]
  resumed_run_ids?: string[]
  /** Per-run transition failures keyed by run id (`run.SystemPauseResp` wire shape). */
  failed_runs?: Record<string, string>
  /** Monotonic global intent generation; guards against stale status snapshots. */
  generation?: number
  /** Monotonic progress revision within the current generation. */
  revision?: number
  pending_run_ids?: string[]
  pending_count?: number
  applied_run_ids?: string[]
  error_code?: string
  error_message?: string
}

/** `DELETE /api/v1/runs/{run_id}` acknowledgement (mirrors `run.DeleteRunResp`). */
export interface DeleteRunResponse {
  /** `true` when cleanup already finished synchronously; `false` means the run is `DELETING`. */
  deleted: boolean
  status: RunStatus
  deleted_branches?: Array<{ repo_url?: string; branch?: string }>
  error_code?: string
  error_message?: string
  /** Degraded acknowledgement: the delete runs, but one supporting mechanism failed to arm. */
  warning?: string
}

export interface PublishedArtifact {
  id: string
  name: string
  type: string
  rel_path: string
  container_path: string
  blob_key: string
  sha256: string
  size_bytes: number
}

export interface NodeRunSummary {
  address: string
  canonical_address: string
  kind: string
  module_path?: string
  status: NodeStatus
  current_epoch: number
  work_branch?: string
  commit_sha?: string
  artifacts?: PublishedArtifact[]
  dynamic_keys?: string[]
  error_message?: string
  depends_on?: string[]
  parent_dynamic_addr?: string
  after_steps?: RunAfterStepRecord[]
  /** Node was copied from a sibling run instead of re-executed (`sofa diverge --reuse`). */
  reused_from?: ReusedNodeOrigin
  /** Node HCL was replaced/merged by a `sofa diverge` override. */
  overridden?: boolean
}

/** One `after` chain step. The REST projection is sanitized; `summary.after_steps` keeps the trap
 * identity and polling/wait bookkeeping, so both are modelled by this superset. */
export interface AfterStepView {
  index: number
  address?: string
  kind?: string
  status: NodeStatus
  output?: unknown
  output_masked?: boolean
  updated_url?: string
  updated_branch?: string
  updated_sha?: string
  error_message?: string
  trap_type?: string
  trap_name?: string
  trap_card_id?: string
  deadline_at?: string
  rework_name?: string
  outcome?: string
  /** Go `time.Duration` serialized as nanoseconds. */
  poll_interval?: number
  poll_in_flight?: boolean
  last_observed?: string
}

/** Authoritative run-summary record of one `after` chain step (`run.AfterStepRecord`). */
export interface RunAfterStepRecord extends AfterStepView {
  armed_at?: string
  poll_last_at?: string
  poll_started_at?: string
  poll_reminder_name?: string
  expected_head_sha?: string
  last_rework_sha?: string
}

export interface RunOutputView {
  name: string
  description?: string
  sensitive: boolean
  unknown?: boolean
  value?: unknown
}

export interface RunDetailResponse {
  run_id: string
  namespace: string
  status: RunStatus
  manual_paused: boolean
  plan_blob_key?: string
  plan_sha256?: string
  error_message?: string
  nodes?: NodeRunSummary[]
  outputs?: Record<string, RunOutputView>
  created_at: string
  updated_at: string
  /** Present when this run was produced by `sofa diverge` from another run. */
  lineage?: DivergeLineage
}

/** Provenance recorded when a SUCCEEDED node was cloned into a diverged run rather than re-run. */
export interface ReusedNodeOrigin {
  source_run_id: string
  source_epoch?: number
}

/** Parent-run lineage of a diverged run (`075b` §3.2 `DivergeLineage`). */
export interface DivergeLineage {
  parent_run_id: string
  diverged_from_node?: string
  base_mode?: DivergeBaseMode
}

export type DivergeBaseMode = 'base' | 'work_head'
export type DivergeOverrideMode = 'merge' | 'replace'

/** Symbol tables offered as HCL completion candidates. Every list is optional because the
 * server-side projection may omit tables it does not track yet. */
export interface AvailableSymbols {
  sandboxes?: string[]
  harnesses?: string[]
  model_providers?: string[]
  tools?: string[]
  mcp_tools?: string[]
  mcp_resources?: string[]
  self_attrs?: string[]
}

/** `GET /api/v1/runs/{run_id}/nodes/{node_addr}/hcl` */
export interface NodeHCLResponse {
  run_id: string
  node_addr: string
  kind: string
  hcl: string
  has_work_head: boolean
  work_head_sha?: string
  base_sha?: string
  available_symbols?: AvailableSymbols
}

/** One 422 validation diagnostic. `line`/`column` are 1-based when present. */
export interface HclDiagnostic {
  node_addr?: string
  summary: string
  detail?: string
  line?: number
  column?: number
}

/** `POST /api/v1/runs/{run_id}/nodes/{node_addr}/diverge` */
export interface DivergeRunRequest {
  namespace: string
  base_mode: DivergeBaseMode
  override_mode: DivergeOverrideMode
  inline_hcl?: string
  override_file?: string
  overrides?: Record<string, string>
  envs?: Record<string, string>
  secrets?: Record<string, string>
}

/** `201` response for `POST /api/v1/runs/{run_id}/nodes/{node_addr}/diverge`. */
export interface DivergeRunResponse {
  run_id: string
  parent_run_id?: string
  diverged_from_node?: string
  base_mode?: DivergeBaseMode
  namespace?: string
  status?: RunStatus
}

export interface DiaryInput {
  completed: string[]
  hypotheses?: string[]
  decisions?: string[]
  test_evidence?: string[]
  open_questions?: string[]
  next_steps: string[]
}

export interface ResumeNodeOptions {
  resetQcRounds?: boolean
  extraQcRounds?: number
  message?: string
}

export interface ResumeNodeResponse {
  resumed: boolean
  run_id: string
  node_addr: string
  status: NodeStatus
  generation: number
  qc_round_budget: number
  checkpoint_ref: string
  guidance_id?: string
}

export interface ForceSucceedNodeOptions {
  reason: string
  allowUnverifiedGatekeeper?: boolean
  expectedCheckpointSha?: string
}

export interface ForceSucceedNodeResponse {
  succeeded: boolean
  pending?: boolean
  force_accepted: boolean
  already_succeeded?: boolean
  run_id: string
  node_addr: string
  status: NodeStatus
  work_branch: string
  commit_sha: string
  awakened_downstream: string[]
  run_status?: RunStatus
  checkpoint_seq?: number
  checkpoint_sha?: string
  gatekeeper_verified?: boolean
}

export interface CheckpointRecord {
  seq: number
  epoch: number
  branch: string
  initial_sha: string
  final_sha: string
  status: 'PENDING' | 'COMPLETE' | string
  diary: DiaryInput
}

export interface HumanInterjection {
  id: string
  message: string
  wait_for_confirmation: boolean
}

export interface InterjectionRecord {
  id: string
  message: string
  wait_for_confirmation: boolean
  status: string
  created_at: string
  drained_at?: string
  confirmed_at?: string
}

export interface DecisionCard {
  card_id: string
  run_id: string
  node_addr: string
  epoch: number
  kind: DecisionCardKind
  status: DecisionCardStatus
  /** Stage 10: duo_review evidence for `kind: "arbitration"` cards. */
  arbitration?: ArbitrationDecisionContext
  question?: string
  context?: string
  options?: string[]
  trap_options?: TrapOption[]
  trap_type?: string
  trap_name?: string
  recommended?: string
  pause_reason?: string
  commit_sha?: string
  artifact_ids?: string[]
  artifacts?: PublishedArtifact[]
  selected_option?: string
  answer_text?: string
  /** Issue #167: writable_paths globs the agent requested for one-click operator approval. */
  requested_writable_paths?: string[]
  /** Issue #167: operator-granted writable_paths audit recorded when the card was answered. */
  granted_writable_paths?: string[]
  invalidated_reason?: string
  /** 080a: machine-triageable domain. */
  category?: DecisionCategory
  /** 080a: normalized kebab-case labels. */
  tags?: string[]
  /** 080a: agent-provided rationale for `recommended`. */
  recommended_reason?: string
  /** 080a: per-option risk/impact subtitles keyed by option id. */
  option_hints?: Record<string, string>
  /** 080a: structured multi-question form. */
  questions?: DecisionQuestion[]
  /** 080a: structured answers keyed by question id. */
  answers?: Record<string, DecisionAnswer>
  /** 080b: the agent-authored concept widget is available. */
  has_widget?: boolean
  widget_blob_key?: string
  widget_sha256?: string
  /** In-memory fallback only; never injected through `v-html`. */
  widget_html?: string
  snapshot?: DecisionContextSnapshot
  /** 080b server read model: run namespace / triage priority / downstream blast radius. */
  namespace?: string
  priority?: 'P0' | 'P1' | 'P2' | string
  blocking_count?: number
  blocking_nodes?: string[]
  created_at: string
  updated_at: string
  answered_at?: string
}

export interface NodeOutcome {
  status: string
  work_branch?: string
  commit_sha?: string
  artifacts?: PublishedArtifact[]
  fallback_name?: string
  fallback_target?: string
  fallback_reason?: string
  pause_reason?: string
  failure_reason?: string
}

/** One persisted entry of the node board conversation (`session.ConversationKind`). */
export type ConversationKind =
  | 'human_message'
  | 'agent_reply'
  | 'decision_request'
  | 'decision_response'
  | 'rerun_divider'

export interface ConversationEntry {
  id: string
  timeline_seq: number
  epoch: number
  checkpoint_seq?: number
  kind: ConversationKind | string
  text?: string
  target?: string
  wait_for_confirmation?: boolean
  card_id?: string
  decision_kind?: string
  question?: string
  context?: string
  options?: string[]
  recommended?: string
  selected_option?: string
  archived?: boolean
  created_at: string
}

/** `GET /api/v1/runs/{run_id}/nodes/{node_id}/messages` */
export interface BoardConversationResponse {
  conversation: ConversationEntry[]
  pending_unreplied_human_count: number
}

/** Delivery target role of a human interjection (`worker` is the default). */
export type InterjectTarget = 'worker' | 'qc' | 'both'

/** `POST /api/v1/runs/{run_id}/nodes/{node_id}/messages` request body. */
export interface BoardMessagePayload {
  message: string
  /** Delivery target role: `worker` (default), `qc`, or `both`. */
  target?: string
  wait_for_confirmation?: boolean
}

/** `POST /api/v1/runs/{run_id}/nodes/{node_id}/messages` response body (`node.EnqueueInterjectionResp`). */
export interface BoardMessageResponse {
  id: string
  target?: string
  wait_for_confirmation?: boolean
  status?: string
  queued_count?: number
  epoch?: number
}

/** Sanitized read-only sandbox resource projection (`sandboxspec.ResourcesSpec`). */
export interface SandboxResourcesSummary {
  cpus?: string
  memory?: string
  devices?: Array<{
    name: string
    count: number
    constraints?: Array<{ attribute: string; operator?: string; value?: string }>
    affinities?: Array<{ attribute: string; operator?: string; value?: string; weight: number }>
  }>
}

export interface SandboxMountSummary {
  source: string
  target: string
  read_only?: boolean
}

/** Mirrors `node.ResolvedSandboxSummary`; never carries credential material. */
export interface ResolvedSandboxSummary {
  address?: string
  runtime?: string
  image?: string
  network?: string
  resources?: SandboxResourcesSummary
  constraints?: Array<{ attribute: string; operator?: string; value?: string }>
  affinities?: Array<{ attribute: string; operator?: string; value?: string; weight: number }>
  mounts?: SandboxMountSummary[]
  container_nesting?: {
    runtime?: string
    image?: string
    privileged?: boolean
    startup_timeout?: string
    registry_mirror?: string
    resources?: SandboxResourcesSummary
  }
}

/** Mirrors `node.ResolvedHarnessSummary`; `options` is already redacted server-side. */
export interface ResolvedHarnessSummary {
  address?: string
  name?: string
  source?: string
  version?: string
  signature?: string
  env_refs?: Record<string, string>
  options?: Record<string, unknown>
}

/** Mirrors `node.RetrySummary`. */
export interface RetrySummary {
  lifecycle_retries?: number
  model_call_retries?: number
  interval?: string
  max_interval?: string
  error_message_regex?: string[]
}

/** Mirrors `node.ResolvedProviderSummary`: refs, existence booleans and header keys only. */
export interface ResolvedProviderSummary {
  address?: string
  type?: string
  endpoint?: string
  wire_api?: string
  transport?: string
  api_key_ref?: string
  bearer_token_ref?: string
  has_inline_api_key?: boolean
  has_inline_bearer_token?: boolean
  header_keys?: string[]
  retry?: RetrySummary
}

/** Mirrors `node.ArtifactDeclSummary`. */
export interface ArtifactDeclSummary {
  name: string
  type?: string
}

/** Mirrors `node.ImportArtifactSummary`. */
export interface ImportArtifactSummary {
  name: string
  desc?: string
}

/** Mirrors `node.GatekeeperSummary`. */
export interface GatekeeperSummary {
  name: string
  command?: string[]
  working_dir?: string
  timeout?: string
  expect_exit_code?: number
  require_clean_worktree?: boolean
}

/** Mirrors `node.WorkerQCSummary`. */
export interface WorkerQCSummary {
  model?: string
  profile?: string
  reasoning_effort?: string
  model_provider?: string
  harness?: string
  sandbox?: string
  permission?: string
  max_qc_rounds?: number
  max_qc_negotiation_rounds?: number
  max_gatekeeper_reworks?: number
  criteria?: Record<string, string>
  criteria_masked?: boolean
  criteria_deferred?: boolean
  gatekeepers?: GatekeeperSummary[]
  tool_ids?: string[]
  allowed_tools?: string[]
  disallowed_tools?: string[]
  tool_call_quota?: Record<string, number>
  skill_directories?: string[]
  skills?: string[]
  disabled_skills?: string[]
  retry?: RetrySummary
}

/** Mirrors `node.FallbackSummary`. */
export interface FallbackSummary {
  name: string
  on?: string[]
  target?: string
  max_reworks?: number
  artifacts?: string[]
}

/**
 * Mirrors `node.WorkerConfigSummary`. `source` is `plan` for a statically projected, not yet
 * dispatched node and `dispatch` for NodeActor's effective dispatch spec. Prompt fields are
 * either plain text, `[REDACTED]` with `*_masked`, or `(known after apply)` with `*_deferred`.
 */
export interface WorkerConfigSummary {
  source: 'plan' | 'dispatch'
  model?: string
  profile?: string
  reasoning_effort?: string
  harness?: ResolvedHarnessSummary
  sandbox?: ResolvedSandboxSummary
  model_provider?: ResolvedProviderSummary
  upstream_ref?: string
  upstream_expr?: string
  base_sha?: string
  required_arch?: string
  permission?: string
  writable_paths?: string[]
  timeout?: string
  checkpoint_rounds?: number
  checkpoint_tool_calls?: number
  checkpoint_interval?: string
  max_protocol_attempts?: number
  retry?: RetrySummary
  tool_ids?: string[]
  mcp_tool_ids?: string[]
  mcp_resource_ids?: string[]
  terminate_tool_id?: string
  allowed_tools?: string[]
  disallowed_tools?: string[]
  tool_call_quota?: Record<string, number>
  skill_directories?: string[]
  skills?: string[]
  disabled_skills?: string[]
  artifacts?: ArtifactDeclSummary[]
  imports?: ImportArtifactSummary[]
  system_prompt?: string
  system_prompt_masked?: boolean
  system_prompt_deferred?: boolean
  prompt?: string
  prompt_masked?: boolean
  prompt_deferred?: boolean
  qc?: WorkerQCSummary
  fallbacks?: FallbackSummary[]
}

export interface NodeDetailResponse {
  run_id: string
  node_addr: string
  summary?: NodeRunSummary
  current_epoch: number
  status: NodeStatus
  manual_paused: boolean
  worker_process_id?: string
  worker_app_id?: string
  last_error?: string
  resume_eligible?: boolean
  force_succeed_eligible?: boolean
  force_succeed_checkpoint_sha?: string
  gatekeeper_verified?: boolean
  checkpoints?: CheckpointRecord[]
  pending_interjections?: HumanInterjection[]
  interjection_log?: InterjectionRecord[]
  decision_cards?: DecisionCard[]
  conversation?: ConversationEntry[]
  pending_unreplied_human_count?: number
  artifacts?: PublishedArtifact[]
  after_steps?: AfterStepView[]
  outcome?: NodeOutcome
  worker_session?: NodeSessionDetail
  qc_session?: NodeSessionDetail
  worker_config?: WorkerConfigSummary
  /** Issue #167: initial static writable_paths scope. null/undefined = unrestricted, [] = read-only. */
  initial_writable_paths?: string[] | null
  /** Issue #167: cumulative temporary writable_paths grants. */
  granted_writable_paths?: string[]
  /** Issue #167: computed union of initial + granted paths (null/undefined = unrestricted). */
  effective_writable_paths?: string[] | null
  active_phase?: SessionPhase
  qc_verdicts?: QCRoundVerdictSummary[]
}

export interface QCRoundVerdictIssueSummary {
  id: string
  criterion: string
  code: string
  severity: string
  message: string
  path: string
}

export interface QCRoundVerdictSummary {
  round: number
  decision: string
  summary: string
  blocker_count: number
  nit_count: number
  issues: QCRoundVerdictIssueSummary[]
  timestamp: string
  original_decision?: string
  triaged_downgrades?: number
  triage_downgraded_ids?: string[]
  qc_circuit_broken?: boolean
  consecutive_pedantic_rounds?: number
}

export type SessionPhase = 'work' | 'gatekeeper' | 'qc'

export interface SessionRuntimeStatus {
  active_phase?: SessionPhase
  session_id?: string
  round?: number
  usage?: LogUsage
}

export interface NodeSessionDetail {
  configured?: boolean
  model?: string
  profile?: string
  reasoning_effort?: string
  model_provider?: string
  harness?: string
  sandbox?: string
  max_qc_rounds?: number
  runtime?: SessionRuntimeStatus
}

export interface LogUsage {
  model?: string
  api_call_id?: string
  input_tokens?: number
  output_tokens?: number
  reasoning_tokens?: number
  cache_read_tokens?: number
  cache_write_tokens?: number
}

export interface LogEvent {
  timestamp: string
  run_id: string
  node_addr: string
  epoch: number
  process_id: string
  event_id?: string
  kind: string
  tool_call_id?: string
  tool_name?: string
  text?: string
  error?: string
  session_role?: string
  round?: number
  session_id?: string
  model?: string
  usage?: LogUsage
}

export interface WSEvent<T = Record<string, unknown>> {
  topic: string
  type?: string
  run_id?: string
  node_addr?: string
  epoch?: number
  timestamp: string
  payload: T
}

export interface EnvEntry {
  name: string
  value: string
  scope: ConfigScope
  namespace?: string
  updated_at: string
}

export interface SecretMeta {
  name: string
  scope: ConfigScope
  namespace?: string
  updated_at: string
}

export interface RespondDecisionPayload {
  run_id?: string
  node_addr?: string
  selected_option?: string
  answer_text?: string
  /** 080a structured answers keyed by question id. */
  answers?: Record<string, DecisionAnswer>
  /** Issue #167: operator-approved writable_paths globs granted while answering the card. */
  grant_writable_paths?: string[]
}

/** Issue #167 ad-hoc writable_paths grant request body. */
export interface GrantNodeWritablePathsPayload {
  paths: string[]
  reason?: string
}

/** Issue #167 response of `POST /api/v1/runs/{run_id}/nodes/{node_addr}/writable-paths`. */
export interface GrantNodeWritablePathsResponse {
  initial_writable_paths?: string[] | null
  granted_writable_paths?: string[]
  effective_writable_paths?: string[] | null
  refresh_needed?: boolean
}

/**
 * Typed result of `POST /api/v1/decisions/{card_id}/respond`. Node cards return
 * `{accepted, epoch, status, auto_resumed}`; trap cards carry `run_status` instead.
 */
export interface RespondDecisionResponse {
  accepted?: boolean
  auto_resumed?: boolean
  status?: NodeStatus | string
  epoch?: number
  run_status?: RunStatus | string
  error_code?: string
  error_message?: string
}

/** UI-facing shape of a top-level HCL `variable` (`planner.VariableUIKind`). */
export type VariableUIKind = 'string' | 'number' | 'bool' | 'complex'

/** Storage tier of an Input Variable (`global -> namespace -> run -> request`). */
export type VarScope = 'global' | 'namespace' | 'run'

/** Tier a fork may persist into; the run tier is never persisted by a fork. */
export type PersistScope = 'none' | 'namespace' | 'global'

/** `GET /api/v1/runs/{run_id}/vars` row. `value` is never present for a sensitive variable. */
export interface RunVariableItemView {
  name: string
  kind: VariableUIKind
  type_expr: string
  description?: string
  sensitive: boolean
  nullable: boolean
  has_default: boolean
  is_custom?: boolean
  is_set: boolean
  source_scope: string
  value?: unknown
}

export interface RunVariablesResponse {
  run_id: string
  namespace: string
  vars: RunVariableItemView[]
}

/** `PUT /api/v1/vars` entry. `value` is raw JSON (`json.RawMessage` on the server). */
export interface VarUpsertEntry {
  name: string
  value: unknown
  sensitive: boolean
}

export interface ForkRunPayload {
  namespace?: string
  persist_scope?: PersistScope
  /** Raw JSON per variable name; only values the operator actually changed. */
  vars?: Record<string, unknown>
  new_custom?: VarUpsertEntry[]
}

export interface ForkRunResponse {
  run_id: string
  namespace: string
  status: RunStatus
  plan_sha256: string
}

/** Stored Input Variable row (`config.VarEntryView`); sensitive rows omit `value`. */
export interface VarEntryView {
  name: string
  value?: unknown
  sensitive: boolean
  is_set: boolean
  scope: VarScope
  namespace?: string
  run_id?: string
  updated_at: string
}

/** `GET /api/v1/workers` — read-only registry projection for the workers dashboard. */
export interface ResourceView {
  total_milli_cpu: number
  allocatable_milli_cpu: number
  used_milli_cpu: number
  total_memory_bytes: number
  allocatable_memory_bytes: number
  used_memory_bytes: number
  active_slots: number
  max_concurrency: number
}

export interface LeaseView {
  lease_key: string
  run_id?: string
  node_addr?: string
  milli_cpu: number
  memory_bytes: number
  device_ids?: string[]
}

export interface DeviceView {
  vendor?: string
  type?: string
  model?: string
  id: string
  memory_bytes?: number
  is_mig?: boolean
  healthy: boolean
  health_desc?: string
  leased_by_key?: string
  run_id?: string
  node_addr?: string
}

export interface ReservedForDrainView {
  lease_key: string
  run_id?: string
  node_addr?: string
  milli_cpu: number
  memory_bytes: number
  requested_gpu_count: number
}

export interface WorkerView {
  process_id: string
  app_id?: string
  status: WorkerStatus
  allow_host_sandbox: boolean
  supported_runtimes?: string[]
  nested_virt?: boolean
  attributes?: Record<string, string>
  resources: ResourceView
  active_leases: LeaseView[]
  devices: DeviceView[]
  reserved_for_drain?: ReservedForDrainView
  /** Normalized ascending taint set. Absent on older servers, so it degrades to `[]`. */
  taints?: string[]
}

export type WorkerStatus = 'HEALTHY' | 'SUSPECT' | 'DEAD'

export interface PlacementRejectionsView {
  unhealthy_or_dead: number
  host_disabled: number
  constraint: number
  cpu_memory: number
  device: number
  active_drain: number
  tainted?: number
}

export interface PendingClaimView {
  lease_key: string
  run_id?: string
  node_addr?: string
  milli_cpu: number
  memory_bytes: number
  requested_gpu_count: number
  required_arch?: string
  require_host_sandbox: boolean
  requested_at: string
  attempts: number
  last_rejections: PlacementRejectionsView
}

export interface ActiveDrainView {
  lease_key: string
  run_id?: string
  node_addr?: string
  target_process_id: string
  milli_cpu: number
  memory_bytes: number
  requested_gpu_count: number
  reserved_at: string
}

export interface WorkersResponse {
  workers: WorkerView[]
  pending_queue_depth: number
  pending_claims: PendingClaimView[]
  active_drain?: ActiveDrainView
}

/** Authoritative projection returned by `PUT` / `PATCH /api/v1/workers/{id}/taints`. */
export interface WorkerTaintsResponse {
  process_id: string
  status: WorkerStatus
  taints: string[]
  previous_taints: string[]
  active_slots: number
  max_concurrency: number
  drained: boolean
}
