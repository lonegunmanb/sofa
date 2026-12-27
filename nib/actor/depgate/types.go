// Package depgate defines the dependency gate actor wire protocol.
package depgate

import (
	"github.com/lonegunmanb/sofa/nib/model"
	"time"
)

const (
	ActorType                = "DependencyGateActor"
	MaxBatchTasks            = 256
	MaxRetainedTerminalNodes = 4096
	TerminalRetentionTTL     = 24 * time.Hour
	ErrorCodeCycle           = "DEPENDENCY_CYCLE"
	ErrorCodeUnknownDep      = "UNKNOWN_DEPENDENCY"
	ErrorCodeInvalidInput    = "INVALID_ARGUMENT"
	ActionKindRelease        = "release"
	ActionKindFail           = "fail"
)

type BatchTaskNode struct {
	TaskID     string                 `json:"task_id"`
	Generation uint64                 `json:"generation"`
	DependsOn  []model.TaskDependency `json:"depends_on,omitempty"`
}

type UpstreamSnapshot struct {
	TaskID     string           `json:"task_id"`
	Generation uint64           `json:"generation"`
	Status     model.TaskStatus `json:"status"`
	Ready      bool             `json:"ready"`
	Reason     string           `json:"reason,omitempty"`
}

type RegisterBatchReq struct {
	Namespace      string             `json:"namespace"`
	Tasks          []BatchTaskNode    `json:"tasks"`
	KnownUpstreams []UpstreamSnapshot `json:"known_upstreams,omitempty"`
	RegisteredAt   time.Time          `json:"registered_at"`
}

type RegisterBatchResp struct {
	Accepted  bool     `json:"accepted"`
	ErrorCode string   `json:"error_code,omitempty"`
	CyclePath []string `json:"cycle_path,omitempty"` //nolint:tmgocheck // optional frozen wire DTO field omitted when empty by contract

	UnknownTaskID   string   `json:"unknown_task_id,omitempty"`
	Reason          string   `json:"reason,omitempty"`
	EdgesRegistered int      `json:"edges_registered,omitempty"`
	UpstreamToProbe []string `json:"upstream_to_probe,omitempty"` //nolint:tmgocheck // optional frozen wire DTO field omitted when empty by contract

}

type EvaluateUpstreamReq struct {
	Namespace  string             `json:"namespace"`
	Snapshots  []UpstreamSnapshot `json:"snapshots"`
	ObservedAt time.Time          `json:"observed_at"`
}

type GateAction struct {
	Kind             string                      `json:"kind"`
	DownstreamTaskID string                      `json:"downstream_task_id"`
	Generation       uint64                      `json:"generation"`
	Policy           model.UpstreamFailurePolicy `json:"policy,omitempty"`
	Reason           string                      `json:"reason,omitempty"`
}

type EvaluateUpstreamResp struct {
	Accepted bool         `json:"accepted"`
	Actions  []GateAction `json:"actions,omitempty"` //nolint:tmgocheck // optional frozen wire DTO field omitted when empty by contract

}
