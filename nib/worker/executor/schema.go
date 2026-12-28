package executor

import "encoding/json"

// StageDefinition describes a stage reported by a task kind.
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

// TaskKindSchema describes one task kind supported by an executor.
type TaskKindSchema struct {
	Kind          string            `json:"kind"`
	DisplayName   string            `json:"display_name"`
	Description   string            `json:"description,omitempty"`
	Icon          string            `json:"icon,omitempty"`
	PayloadSchema json.RawMessage   `json:"payload_schema,omitempty"`
	Stages        []StageDefinition `json:"stages,omitempty"`
	Capabilities  TaskCapabilities  `json:"capabilities"`
}

// ExecutorSchema describes the task kinds advertised by an executor.
type ExecutorSchema struct {
	Service     string           `json:"service"`
	Executor    string           `json:"executor"`
	DisplayName string           `json:"display_name"`
	Version     string           `json:"version,omitempty"`
	TaskKinds   []TaskKindSchema `json:"task_kinds"`
}

// CloneExecutorSchemas returns a recursively independent copy of schemas.
func CloneExecutorSchemas(_ []ExecutorSchema) []ExecutorSchema {
	return nil // Pending schema clone implementation.
}

// SchemaProvider is an optional extension for executors and registries.
type SchemaProvider interface {
	ExecutorSchemas() []ExecutorSchema
}
