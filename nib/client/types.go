// Package client is the standard Go SDK for the standalone nib work plane.
// It contains only pure DTOs and an HTTP/WebSocket transport; it never imports
// server internals.
package client

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sched"
)

// APIError is the structured error returned by every non-2xx nib API response.
type APIError struct {
	StatusCode    int      `json:"status_code"`
	Code          string   `json:"code,omitempty"`
	Message       string   `json:"message,omitempty"`
	CyclePath     []string `json:"cycle_path,omitempty"`
	UnknownTaskID string   `json:"unknown_task_id,omitempty"`
}

// Error implements error.
func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" && e.Message != "" {
		return fmt.Sprintf("nib api error %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	if e.Message != "" {
		return fmt.Sprintf("nib api error %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("nib api error %d", e.StatusCode)
}

// SubmitTaskOptions carries optional submission timestamps.
type SubmitTaskOptions struct {
	IssuedAt       time.Time `json:"issued_at,omitzero"`
	SubmitDeadline time.Time `json:"submit_deadline,omitzero"`
}

// WorkerView is the public projection of one registered worker process.
type WorkerView struct {
	ProcessID              string                  `json:"process_id"`
	AppID                  string                  `json:"app_id"`
	Status                 string                  `json:"status"`
	ActiveSlots            int                     `json:"active_slots"`
	MaxConcurrency         int                     `json:"max_concurrency"`
	Arch                   string                  `json:"arch,omitempty"`
	TotalMilliCPU          int64                   `json:"total_milli_cpu"`
	AllocatableMilliCPU    int64                   `json:"allocatable_milli_cpu"`
	TotalMemoryBytes       uint64                  `json:"total_memory_bytes"`
	AllocatableMemoryBytes uint64                  `json:"allocatable_memory_bytes"`
	Attributes             map[string]string       `json:"attributes,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Devices                []sched.NodeDeviceGroup `json:"devices,omitempty"`    //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	AllowHostSandbox       bool                    `json:"allow_host_sandbox"`
	SupportedExecutors     []string                `json:"supported_executors"`
	Taints                 []string                `json:"taints"`
	UsedMilliCPU           int64                   `json:"used_milli_cpu"`
	UsedMemoryBytes        uint64                  `json:"used_memory_bytes"`
	ActiveLeases           []WorkerLeaseView       `json:"active_leases"`
	ReservedForDrain       *WorkerReservedForDrain `json:"reserved_for_drain,omitempty"`
	RegisteredAt           time.Time               `json:"registered_at,omitzero"`
	LastHeartbeatAt        time.Time               `json:"last_heartbeat_at,omitzero"`
}

// WorkerLeaseView is the read-only allocation projection attached to one worker.
type WorkerLeaseView struct {
	OwnerNamespace string   `json:"owner_namespace,omitempty"`
	LeaseKey       string   `json:"lease_key"`
	RunID          string   `json:"run_id,omitempty"`
	NodeAddr       string   `json:"node_addr,omitempty"`
	MilliCPU       int64    `json:"milli_cpu"`
	MemoryBytes    uint64   `json:"memory_bytes"`
	DeviceIDs      []string `json:"device_ids,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// WorkerReservedForDrain is the queue-#1 reservation shadowing a target worker.
type WorkerReservedForDrain struct {
	OwnerNamespace    string `json:"owner_namespace,omitempty"`
	LeaseKey          string `json:"lease_key"`
	RunID             string `json:"run_id,omitempty"`
	NodeAddr          string `json:"node_addr,omitempty"`
	MilliCPU          int64  `json:"milli_cpu"`
	MemoryBytes       uint64 `json:"memory_bytes"`
	RequestedGPUCount int    `json:"requested_gpu_count"`
}

// WorkerPlacementRejections is the six-dimensional placement rejection funnel.
type WorkerPlacementRejections struct {
	UnhealthyOrDead int `json:"unhealthy_or_dead"`
	HostDisabled    int `json:"host_disabled"`
	Constraint      int `json:"constraint"`
	CPUMemory       int `json:"cpu_memory"`
	Device          int `json:"device"`
	ActiveDrain     int `json:"active_drain"`
	Tainted         int `json:"tainted"`
}

// WorkerPendingClaimView is one queued claim projected by the registry snapshot.
type WorkerPendingClaimView struct {
	OwnerNamespace     string                    `json:"owner_namespace,omitempty"`
	LeaseKey           string                    `json:"lease_key"`
	RunID              string                    `json:"run_id,omitempty"`
	NodeAddr           string                    `json:"node_addr,omitempty"`
	MilliCPU           int64                     `json:"milli_cpu"`
	MemoryBytes        uint64                    `json:"memory_bytes"`
	RequestedGPUCount  int                       `json:"requested_gpu_count"`
	RequiredArch       string                    `json:"required_arch,omitempty"`
	RequireHostSandbox bool                      `json:"require_host_sandbox"`
	RequestedAt        time.Time                 `json:"requested_at,omitzero"`
	Attempts           int                       `json:"attempts"`
	LastRejections     WorkerPlacementRejections `json:"last_rejections"`
}

// WorkerActiveDrainView is the queue-#1 reservation currently shadowing capacity.
type WorkerActiveDrainView struct {
	OwnerNamespace    string    `json:"owner_namespace,omitempty"`
	LeaseKey          string    `json:"lease_key"`
	RunID             string    `json:"run_id,omitempty"`
	NodeAddr          string    `json:"node_addr,omitempty"`
	TargetProcessID   string    `json:"target_process_id"`
	MilliCPU          int64     `json:"milli_cpu"`
	MemoryBytes       uint64    `json:"memory_bytes"`
	RequestedGPUCount int       `json:"requested_gpu_count"`
	ReservedAt        time.Time `json:"reserved_at,omitzero"`
}

// WorkersResponse is the GET /api/v1/workers payload.
type WorkersResponse struct {
	Workers           []WorkerView             `json:"workers"`
	PendingQueueDepth int                      `json:"pending_queue_depth"`
	PendingClaims     []WorkerPendingClaimView `json:"pending_claims"`
	ActiveDrain       *WorkerActiveDrainView   `json:"active_drain,omitempty"`
}

// UpdateWorkerTaintsRequest is the PUT/PATCH /api/v1/workers/{id}/taints body.
type UpdateWorkerTaintsRequest struct {
	Mode   registry.TaintUpdateMode `json:"mode,omitempty"`
	Taints []string                 `json:"taints,omitempty"`
	Add    []string                 `json:"add,omitempty"`
	Remove []string                 `json:"remove,omitempty"`
}

// WorkerTaintsResponse is the authoritative post-update taint snapshot.
type WorkerTaintsResponse struct {
	ProcessID string   `json:"process_id"`
	Taints    []string `json:"taints"`
	Tainted   bool     `json:"tainted"`
	Updated   bool     `json:"updated"`
}

// Decision is one human decision exposed by the Decision Center.
type Decision struct {
	ID         string          `json:"id"`
	OwnerRef   model.OwnerRef  `json:"owner_ref"`
	TaskID     string          `json:"task_id,omitempty"`
	Generation uint64          `json:"generation,omitempty"`
	Status     string          `json:"status"`
	Prompt     string          `json:"prompt,omitempty"`
	Metadata   json.RawMessage `json:"metadata,omitempty"`
	Answer     json.RawMessage `json:"answer,omitempty"`
	CreatedAt  time.Time       `json:"created_at,omitzero"`
	AnsweredAt time.Time       `json:"answered_at,omitzero"`
}

// CreateDecisionRequest is the POST /api/v1/decisions body. When TaskID is
// empty the decision is a pure control-plane Human Trap and OwnerRef must be
// valid.
type CreateDecisionRequest struct {
	ID         string          `json:"id,omitempty"`
	OwnerRef   model.OwnerRef  `json:"owner_ref"`
	TaskID     string          `json:"task_id,omitempty"`
	Generation uint64          `json:"generation,omitempty"`
	Prompt     string          `json:"prompt,omitempty"`
	Metadata   json.RawMessage `json:"metadata,omitempty"`
}

// DecisionFilter narrows GET /api/v1/decisions. Empty fields are ignored.
type DecisionFilter struct {
	OwnerNamespace string
	OwnerKind      string
	OwnerID        string
	OwnerSubID     string
	TaskID         string
	Status         string
}

// ListDecisionsResponse is the GET /api/v1/decisions payload.
type ListDecisionsResponse struct {
	Decisions []Decision `json:"decisions"`
}

// AnswerDecisionRequest is the POST /api/v1/decisions/{id}/answer body.
type AnswerDecisionRequest struct {
	OwnerRef   *model.OwnerRef `json:"owner_ref,omitempty"`
	TaskID     string          `json:"task_id,omitempty"`
	Generation uint64          `json:"generation,omitempty"`
	Answer     json.RawMessage `json:"answer"`
	AnsweredAt time.Time       `json:"answered_at,omitzero"`
}

// AnswerDecisionResponse reports the persisted decision answer.
type AnswerDecisionResponse struct {
	Accepted bool     `json:"accepted"`
	Decision Decision `json:"decision"`
}

// PresignBlobRequest is the POST /api/v1/blobs/presign body.
type PresignBlobRequest struct {
	Key        string        `json:"key"`
	GrantToken string        `json:"grant_token,omitempty"`
	Method     string        `json:"method"`
	SHA256     string        `json:"sha256,omitempty"`
	SizeBytes  int64         `json:"size_bytes,omitempty"`
	TTL        time.Duration `json:"ttl,omitempty"`
}

// PresignBlobResponse is a short-lived capability URL.
type PresignBlobResponse struct {
	URL       string            `json:"url"`
	Method    string            `json:"method"`
	ExpiresAt time.Time         `json:"expires_at"`
	Headers   map[string]string `json:"headers,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// CreateBlobGrantRequest is the POST /api/v1/blobs/grant body.
type CreateBlobGrantRequest struct {
	Key             string        `json:"key"`
	TargetNamespace string        `json:"target_namespace"`
	SHA256          string        `json:"sha256,omitempty"`
	TTL             time.Duration `json:"ttl,omitempty"`
}

// CreateBlobGrantResponse describes a newly issued read-only grant.
type CreateBlobGrantResponse struct {
	GrantToken      string    `json:"grant_token"`
	Key             string    `json:"key"`
	OwnerNamespace  string    `json:"owner_namespace"`
	TargetNamespace string    `json:"target_namespace"`
	SHA256          string    `json:"sha256,omitempty"`
	Mode            string    `json:"mode"`
	ExpiresAt       time.Time `json:"expires_at"`
}

// JournalEvent is one durable cursor-ordered event in the event journal.
type JournalEvent struct {
	Cursor     uint64          `json:"cursor"`
	EventID    string          `json:"event_id"`
	Type       string          `json:"type"`
	Namespace  string          `json:"namespace,omitempty"`
	Service    string          `json:"service,omitempty"`
	OwnerKind  string          `json:"owner_kind,omitempty"`
	OwnerID    string          `json:"owner_id,omitempty"`
	RunID      string          `json:"run_id,omitempty"`
	TaskID     string          `json:"task_id,omitempty"`
	Generation uint64          `json:"generation,omitempty"`
	AdminOnly  bool            `json:"admin_only,omitempty"`
	Timestamp  time.Time       `json:"timestamp"`
	Payload    json.RawMessage `json:"payload,omitempty"`
}

// EventFilter selects a cursor range and optional event dimensions.
type EventFilter struct {
	AfterCursor uint64
	Limit       int
	Namespace   string
	Service     string
	OwnerKind   string
	OwnerID     string
	RunID       string
	TaskID      string
	Types       []string
}

// EventGap reports the earliest retained cursor and the caller's cursor.
type EventGap struct {
	EarliestCursor       uint64 `json:"earliest_cursor"`
	RequestedAfterCursor uint64 `json:"requested_after_cursor"`
}

// EventPage is a filtered journal page and its continuation watermark.
type EventPage struct {
	Events         []JournalEvent `json:"events"`
	NextCursor     uint64         `json:"next_cursor"`
	EarliestCursor uint64         `json:"earliest_cursor"`
	Gap            bool           `json:"gap"`
}

// WSEvent is the unified live event envelope streamed over /api/v1/ws.
type WSEvent struct {
	Namespace string          `json:"namespace,omitempty"`
	Topic     string          `json:"topic"`
	Type      string          `json:"type,omitempty"`
	RunID     string          `json:"run_id,omitempty"`
	NodeAddr  string          `json:"node_addr,omitempty"`
	Epoch     uint64          `json:"epoch,omitempty"`
	Timestamp time.Time       `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

const (
	TopologyEdgeScheduling = "scheduling"
	TopologyEdgeLogical    = "logical"
	RunNodeStatusPlanned   = "PLANNED"
)

// PlannedNode describes a node expected in a run before task submission.
type PlannedNode struct {
	TaskID        string   `json:"task_id"`
	TaskKind      string   `json:"task_kind,omitempty"`
	Executor      string   `json:"executor,omitempty"`
	DisplayName   string   `json:"display_name,omitempty"`
	DependsOn     []string `json:"depends_on,omitempty"`      //nolint:tmgocheck,nolintlint // keep the omission convention for nested response fields
	ParentTaskIDs []string `json:"parent_task_ids,omitempty"` //nolint:tmgocheck,nolintlint // keep the omission convention for nested response fields
}

// RunRecord contains the persisted metadata and task membership of a run.
type RunRecord struct {
	RunID        string            `json:"run_id"`
	Namespace    string            `json:"namespace"`
	Service      string            `json:"service,omitempty"`
	RunKind      string            `json:"run_kind,omitempty"`
	DisplayName  string            `json:"display_name,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`        //nolint:tmgocheck // optional frozen wire field omitted when empty by contract
	PlannedNodes []PlannedNode     `json:"planned_nodes,omitempty"` //nolint:tmgocheck // optional frozen wire field omitted when empty by contract
	TaskIDs      []string          `json:"task_ids,omitempty"`      //nolint:tmgocheck // optional frozen wire field omitted when empty by contract
	CreatedAt    time.Time         `json:"created_at"`
	UpdatedAt    time.Time         `json:"updated_at"`
}

// UpsertRunRequest carries run metadata without server managed fields.
type UpsertRunRequest struct {
	RunID        string            `json:"run_id"`
	Namespace    string            `json:"namespace"`
	Service      string            `json:"service,omitempty"`
	RunKind      string            `json:"run_kind,omitempty"`
	DisplayName  string            `json:"display_name,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	PlannedNodes []PlannedNode     `json:"planned_nodes,omitempty"`
}

// RunSummary adds derived status and task counts to a run record.
type RunSummary struct {
	RunRecord
	Status     string         `json:"status"`
	TaskCounts map[string]int `json:"task_counts,omitempty"` //nolint:tmgocheck // optional frozen wire field omitted when empty by contract
}

// RunFilter selects runs to list.
type RunFilter struct {
	Namespace string
	Service   string
	RunKind   string
	Status    string
	Limit     int
}

// ListRunsResponse carries the selected run summaries.
type ListRunsResponse struct {
	Runs []RunSummary `json:"runs"`
}

// TopologyNode represents a planned or submitted task in a run.
type TopologyNode struct {
	TaskID            string            `json:"task_id"`
	Generation        uint64            `json:"generation,omitempty"`
	Attempt           uint64            `json:"attempt,omitempty"`
	Planned           bool              `json:"planned"`
	Executor          string            `json:"executor,omitempty"`
	TaskKind          string            `json:"task_kind,omitempty"`
	DisplayName       string            `json:"display_name,omitempty"`
	Status            string            `json:"status"`
	Ready             bool              `json:"ready,omitempty"`
	ReadinessMessage  string            `json:"readiness_message,omitempty"`
	TerminationReason string            `json:"termination_reason,omitempty"`
	LastAttemptReason string            `json:"last_attempt_reason,omitempty"`
	StatusAnnotations map[string]string `json:"status_annotations,omitempty"` //nolint:tmgocheck,nolintlint // keep the omission convention for nested response fields
	SchemaRef         string            `json:"schema_ref,omitempty"`
	StageSnapshot     json.RawMessage   `json:"stage_snapshot,omitempty"`
	CreatedAt         time.Time         `json:"created_at,omitempty"` //nolint:tmgocheck // preserve the frozen timestamp wire tag
	UpdatedAt         time.Time         `json:"updated_at,omitempty"` //nolint:tmgocheck // preserve the frozen timestamp wire tag
}

// TopologyEdge describes a scheduling or logical relationship between tasks.
type TopologyEdge struct {
	From      string `json:"from"`
	To        string `json:"to"`
	EdgeKind  string `json:"edge_kind"`
	Condition string `json:"condition,omitempty"`
}

// RunTopologyResponse carries a run and its task graph.
type RunTopologyResponse struct {
	Run   RunSummary     `json:"run"`
	Nodes []TopologyNode `json:"nodes"`
	Edges []TopologyEdge `json:"edges"`
}

// BuiltinSchemaService identifies schemas for built-in executors.
const BuiltinSchemaService = "nib"

// StageDefinition describes a stage that a task kind can report.
type StageDefinition struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Color string `json:"color,omitempty"`
}

// TaskCapabilities describes the operations supported by a task kind.
type TaskCapabilities struct {
	Checkpoint bool `json:"checkpoint"`
	Pause      bool `json:"pause"`
	Decision   bool `json:"decision"`
	LiveQuery  bool `json:"live_query"`
	Readiness  bool `json:"readiness"`
}

// TaskKindSchema describes one task kind provided by an executor.
type TaskKindSchema struct {
	Kind          string            `json:"kind"`
	DisplayName   string            `json:"display_name"`
	Description   string            `json:"description,omitempty"`
	Icon          string            `json:"icon,omitempty"`
	PayloadSchema json.RawMessage   `json:"payload_schema,omitempty"` // Draft 2020-12 JSON Schema
	Stages        []StageDefinition `json:"stages,omitempty"`
	Capabilities  TaskCapabilities  `json:"capabilities"`
}

// ExecutorSchema describes the task kinds provided by an executor.
type ExecutorSchema struct {
	Service     string           `json:"service"`
	Executor    string           `json:"executor"`
	DisplayName string           `json:"display_name"`
	Version     string           `json:"version,omitempty"`
	TaskKinds   []TaskKindSchema `json:"task_kinds"`
	UpdatedAt   time.Time        `json:"updated_at,omitempty"` //nolint:tmgocheck // preserve the frozen timestamp wire tag
}

// CatalogResponse is the GET /api/v1/catalog payload.
type CatalogResponse struct {
	Schemas []ExecutorSchema `json:"schemas"`
}

const (
	// TaskEventStage identifies the standard task stage event.
	TaskEventStage       = "nib.task.stage"
	StageStatusRunning   = "RUNNING"
	StageStatusSucceeded = "SUCCEEDED"
	StageStatusFailed    = "FAILED"
	StageStatusSkipped   = "SKIPPED"
)

// TaskStageEvent is the payload of a task stage event.
type TaskStageEvent struct {
	StageID    string             `json:"stage_id"`
	Iteration  uint32             `json:"iteration,omitempty"`
	Status     string             `json:"status"`
	Summary    string             `json:"summary,omitempty"`
	StartedAt  time.Time          `json:"started_at,omitempty"`  //nolint:tmgocheck // preserve the frozen timestamp wire tag
	FinishedAt time.Time          `json:"finished_at,omitempty"` //nolint:tmgocheck // preserve the frozen timestamp wire tag
	Metrics    map[string]float64 `json:"metrics,omitempty"`     //nolint:tmgocheck // omit optional metrics when empty
}

// TaskStageEntry is the latest state of one stage iteration.
type TaskStageEntry struct {
	StageID    string             `json:"stage_id"`
	Iteration  uint32             `json:"iteration,omitempty"`
	Status     string             `json:"status"`
	Summary    string             `json:"summary,omitempty"`
	StartedAt  time.Time          `json:"started_at,omitempty"`  //nolint:tmgocheck // preserve the frozen timestamp wire tag
	FinishedAt time.Time          `json:"finished_at,omitempty"` //nolint:tmgocheck // preserve the frozen timestamp wire tag
	Metrics    map[string]float64 `json:"metrics,omitempty"`     //nolint:tmgocheck // omit optional metrics when empty
	UpdatedAt  time.Time          `json:"updated_at"`
}

// TaskStageSnapshot is the ordered stage timeline for one task attempt.
type TaskStageSnapshot struct {
	TaskID       string           `json:"task_id"`
	Generation   uint64           `json:"generation"`
	Attempt      uint64           `json:"attempt"`
	CurrentStage string           `json:"current_stage,omitempty"`
	Stages       []TaskStageEntry `json:"stages"`
	UpdatedAt    time.Time        `json:"updated_at"`
}
