// Package domain defines the dependency gate graph and its pure operations.
package domain

import (
	"github.com/lonegunmanb/sofa/nib/model"
	"time"
)

type State struct {
	Namespace    string
	Nodes        map[string]*NodeRecord
	ReverseEdges map[string][]string
}

type NodeRecord struct {
	TaskID     string
	Generation uint64
	Status     model.TaskStatus
	Ready      bool
	EverReady  bool
	GateState  string
	Deps       []DepEdge
	UpdatedAt  time.Time
}

type DepEdge struct {
	UpstreamTaskID string
	Condition      model.TaskDependencyCondition
	OnUpstreamFail model.UpstreamFailurePolicy
	Satisfied      bool
}

// Clone is a compile-only stub.
func (s State) Clone() State { return State{} }

// CheckInvariants is a compile-only stub.
func CheckInvariants(State) error { return nil }
