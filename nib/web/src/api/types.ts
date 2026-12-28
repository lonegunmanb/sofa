// JSON field names and omission rules mirror the control plane wire DTOs.

export interface ApiErrorPayload { code: string; message: string }

export type TaskStatus =
  | 'WAITING_DEPS' | 'QUEUED' | 'CLAIMING' | 'LAUNCHING' | 'RUNNING' | 'WAITING_HUMAN'
  | 'DECISION_ANSWERED' | 'PAUSING' | 'PAUSED' | 'SUCCEEDED' | 'FAILED' | 'CANCELED'

type PauseSource = 'manual' | 'evacuation' | 'estop'
type TaskDependencyCondition = 'on_succeeded' | 'on_ready' | 'on_completed'
type UpstreamFailurePolicy = 'cancel' | 'fail'
type TaintUpdateMode = 'set' | 'add' | 'remove'

export interface OwnerRef {
  namespace: string; kind: string; id: string; sub_id?: string; correlation_id?: string
}

export interface RunRef {
  run_id: string; service?: string; run_kind?: string; display_name?: string
}

export interface Affinity {
  attribute: string; value?: string; weight: number
}

export interface ResourceRequest {
  milli_cpu?: number; memory_bytes?: number; gpu_count?: number; architecture?: string
  host_only?: boolean; affinities?: Affinity[]; tolerations?: string[]
}

export interface ArtifactRef {
  name: string; type?: string; rel_path?: string; grant_token?: string; blob_key: string
  digest?: string; size_bytes?: number
}

export interface SecretRef {
  name: string; source: string; scope: string
}

export interface TaskDependency {
  task_id: string; condition: TaskDependencyCondition; on_upstream_fail?: UpstreamFailurePolicy
}

export interface TaskSpec {
  task_id: string; owner: OwnerRef; executor: string; generation: number; priority: number
  resources: ResourceRequest; payload: unknown; inputs?: ArtifactRef[]; secret_refs?: SecretRef[]
  depends_on?: TaskDependency[]; requeue_on_worker_loss?: boolean; run?: RunRef; task_kind?: string
  display_name?: string; parent_task_ids?: string[]
}

export interface DeviceInstance {
  id: string; healthy: boolean; health_desc?: string
}

export interface NodeDeviceGroup {
  vendor: string; type: string; model: string; attributes: Record<string, string> | null
  instances: DeviceInstance[] | null
}

export interface PlannedNode {
  task_id: string; task_kind?: string; executor?: string; display_name?: string
  depends_on?: string[]; parent_task_ids?: string[]
}

export interface RunRecord {
  run_id: string; namespace: string; service?: string; run_kind?: string; display_name?: string
  labels?: Record<string, string>; planned_nodes?: PlannedNode[]; task_ids?: string[]
  created_at: string; updated_at: string
}

export interface RunSummary extends RunRecord {
  status: string; task_counts?: Record<string, number>
}

export interface ListRunsResponse {
  runs: RunSummary[]
}

export interface TopologyNode {
  task_id: string; generation?: number; attempt?: number; planned: boolean; executor?: string
  task_kind?: string; display_name?: string; status: string; ready?: boolean
  readiness_message?: string; termination_reason?: string; last_attempt_reason?: string
  status_annotations?: Record<string, string>; schema_ref?: string
  stage_snapshot?: TaskStageSnapshot; created_at?: string; updated_at?: string
}

export interface TopologyEdge {
  from: string; to: string; edge_kind: 'scheduling' | 'logical'; condition?: string
}

export interface RunTopologyResponse {
  run: RunSummary; nodes: TopologyNode[]; edges: TopologyEdge[]
}

export interface StageDefinition {
  id: string; label: string; color?: string
}

export interface TaskCapabilities {
  checkpoint: boolean; pause: boolean; decision: boolean; live_query: boolean; readiness: boolean
}

export interface TaskKindSchema {
  kind: string; display_name: string; description?: string; icon?: string; payload_schema?: unknown
  stages?: StageDefinition[]; capabilities: TaskCapabilities
}

export interface ExecutorSchema {
  service: string; executor: string; display_name: string; version?: string
  task_kinds: TaskKindSchema[]; updated_at?: string
}

export interface CatalogResponse {
  schemas: ExecutorSchema[]
}

export interface TaskStageEvent {
  stage_id: string; iteration?: number; status: string; summary?: string; started_at?: string
  finished_at?: string; metrics?: Record<string, number>
}

export interface TaskStageEntry {
  stage_id: string; iteration?: number; status: string; summary?: string; started_at?: string
  finished_at?: string; metrics?: Record<string, number>; updated_at: string
}

export interface TaskStageSnapshot {
  task_id: string; generation: number; attempt: number; current_stage?: string
  stages: TaskStageEntry[]; updated_at: string
}

export interface WorkerLeaseView {
  owner_namespace?: string; lease_key: string; run_id?: string; node_addr?: string
  milli_cpu: number; memory_bytes: number; device_ids?: string[]
}

export interface WorkerReservedForDrain {
  owner_namespace?: string; lease_key: string; run_id?: string; node_addr?: string
  milli_cpu: number; memory_bytes: number; requested_gpu_count: number
}

export interface WorkerPendingClaimView {
  owner_namespace?: string; lease_key: string; run_id?: string; node_addr?: string
  milli_cpu: number; memory_bytes: number; requested_gpu_count: number; required_arch?: string
  require_host_sandbox: boolean; requested_at?: string; attempts: number
  last_rejections: WorkerPlacementRejections
}

export interface WorkerActiveDrainView {
  owner_namespace?: string; lease_key: string; run_id?: string; node_addr?: string
  target_process_id: string; milli_cpu: number; memory_bytes: number; requested_gpu_count: number
  reserved_at?: string
}

export interface WorkerPlacementRejections {
  unhealthy_or_dead: number; host_disabled: number; constraint: number; cpu_memory: number
  device: number; active_drain: number; tainted: number
}

export interface WorkerView {
  process_id: string; app_id: string; status: string; active_slots: number; max_concurrency: number
  arch?: string; total_milli_cpu: number; allocatable_milli_cpu: number; total_memory_bytes: number
  allocatable_memory_bytes: number; attributes?: Record<string, string>; devices?: NodeDeviceGroup[]
  allow_host_sandbox: boolean; supported_executors: string[] | null; taints: string[] | null
  used_milli_cpu: number; used_memory_bytes: number; active_leases: WorkerLeaseView[]
  reserved_for_drain?: WorkerReservedForDrain; registered_at?: string; last_heartbeat_at?: string
}

export interface WorkersResponse {
  workers: WorkerView[]; pending_queue_depth: number; pending_claims: WorkerPendingClaimView[]
  active_drain?: WorkerActiveDrainView
}

export interface UpdateWorkerTaintsRequest {
  mode?: TaintUpdateMode; taints?: string[]; add?: string[]; remove?: string[]
}

export interface WorkerTaintsResponse {
  process_id: string; taints: string[] | null; tainted: boolean; updated: boolean
}

export interface CheckpointRef {
  seq: number; generation?: number; attempt?: number; blob_key?: string; outcome_digest?: string
  saved_at?: string
}

export interface TerminalReceipt {
  task_id: string; generation: number; status: TaskStatus; termination_reason?: string
  outcome_digest?: string; error_message?: string; artifact_refs?: ArtifactRef[]
  finished_at: string; acked_at?: string
}

export interface GetTaskResp {
  issued_at?: string; updated_at?: string; found: boolean; spec?: TaskSpec; status?: TaskStatus
  generation?: number; attempt?: number; lease_id?: string; lease_key?: string
  pending_claim_key?: string; process_id?: string; app_id?: string; manual_paused?: boolean
  estop_generation?: number; pause_source?: PauseSource; evacuation_process_id?: string
  checkpoint_seq?: number; checkpoint_digest?: string; checkpoint_blob_key?: string
  checkpoint_history?: CheckpointRef[]; control_version?: number; pending_decision_id?: string
  decision_answer?: unknown; last_attempt_reason?: string; ready?: boolean
  readiness_message?: string; status_annotations?: Record<string, string>
  terminal?: TerminalReceipt; reason?: string
}

export interface PauseTaskRequest {
  generation?: number; control_version?: number; reason?: string; estop_generation?: number
  source?: PauseSource; expected_process_id?: string
}

export interface PauseTaskResp {
  accepted: boolean; status: TaskStatus; reason?: string
}

export interface ResumeTaskRequest {
  generation?: number; control_version?: number; decision_id?: string; resumed_at?: string
  source?: PauseSource; evacuation_process_id?: string
}

export interface ResumeTaskResp {
  accepted: boolean; status: TaskStatus; reason?: string
}

export interface CancelTaskRequest {
  generation?: number; control_version?: number; reason?: string
}

export interface CancelTaskResp {
  accepted: boolean; status: TaskStatus; reason?: string; canceled_lease_id?: string
  canceled_generation?: number; canceled_attempt?: number; canceled_process_id?: string
  canceled_app_id?: string
}

export interface TaskEvent {
  namespace?: string; auth_namespace?: string; event_id?: string; task_id: string
  generation: number; attempt?: number; lease_id?: string; process_id?: string; app_id?: string
  run_id?: string; node_addr?: string; epoch?: number; type: string; payload?: unknown
  created_at: string
}

export interface ListTaskEventsResp {
  task_id: string; generation?: number; events: TaskEvent[]; truncated?: boolean
}

export interface Decision {
  id: string; owner_ref: OwnerRef; task_id?: string; generation?: number; status: string
  prompt?: string; metadata?: unknown; answer?: unknown; created_at?: string; answered_at?: string
}

export interface ListDecisionsResponse {
  decisions: Decision[]
}

export interface AnswerDecisionRequest {
  owner_ref?: OwnerRef; task_id?: string; generation?: number; answer: unknown; answered_at?: string
}

export interface AnswerDecisionResponse {
  accepted: boolean; decision: Decision
}

export interface JournalEvent {
  cursor: number; event_id: string; type: string; namespace?: string; service?: string
  owner_kind?: string; owner_id?: string; run_id?: string; task_id?: string; generation?: number
  admin_only?: boolean; timestamp: string; payload?: unknown
}

export interface EventPage {
  events: JournalEvent[]; next_cursor: number; earliest_cursor: number; gap: boolean
}

export interface EventGap {
  earliest_cursor: number; requested_after_cursor: number
}

export interface InteractTaskRequest {
  generation?: number; interaction_id?: string; channel?: string; method: string; payload?: unknown
}

export interface InteractEvent {
  interaction_id?: string; event_type: string; payload?: unknown; terminal?: boolean
  error_code?: string; error_message?: string
}

export interface InteractTaskResponse {
  interaction_id: string; events?: InteractEvent[]; terminal?: InteractEvent
}

export interface WSEvent {
  namespace?: string; topic: string; type?: string; run_id?: string; node_addr?: string
  epoch?: number; timestamp: string; payload: unknown
}
