package server

import (
	"encoding/json"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
)

// TaskStageAggregator is the read-only stage projection for task events.
type TaskStageAggregator struct{}

// NewTaskStageAggregator constructs a stage aggregator.
func NewTaskStageAggregator(maxTasks, maxStagesPerTask int) *TaskStageAggregator {
	return &TaskStageAggregator{}
}

// Observe accepts an event from the task event buffer.
func (*TaskStageAggregator) Observe(task.TaskEvent) {}

// Snapshot returns the stage timeline for the requested task generation.
func (*TaskStageAggregator) Snapshot(string, uint64) (client.TaskStageSnapshot, bool) {
	return client.TaskStageSnapshot{}, false
}

// SnapshotJSON returns the stage timeline as a topology payload.
func (*TaskStageAggregator) SnapshotJSON(string, uint64) json.RawMessage { return nil }

func sanitizeStageMetrics(map[string]float64) map[string]float64 { return nil }
