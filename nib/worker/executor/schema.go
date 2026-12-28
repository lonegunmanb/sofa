package executor

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
)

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
func CloneExecutorSchemas(in []ExecutorSchema) []ExecutorSchema {
	if in == nil {
		return nil
	}
	out := make([]ExecutorSchema, len(in))
	for i, schema := range in {
		out[i] = cloneExecutorSchema(schema)
	}
	return out
}

func cloneExecutorSchema(in ExecutorSchema) ExecutorSchema {
	if in.TaskKinds != nil {
		kinds := make([]TaskKindSchema, len(in.TaskKinds))
		for i, kind := range in.TaskKinds {
			kinds[i] = cloneTaskKindSchema(kind)
		}
		in.TaskKinds = kinds
	}
	return in
}

func cloneTaskKindSchema(in TaskKindSchema) TaskKindSchema {
	in.PayloadSchema = bytes.Clone(in.PayloadSchema)
	if in.Stages != nil {
		stages := make([]StageDefinition, len(in.Stages))
		copy(stages, in.Stages)
		in.Stages = stages
	}
	return in
}

type schemaKey struct {
	service  string
	executor string
}

func normalizeSchemaIdentity(in ExecutorSchema) (ExecutorSchema, schemaKey, bool) {
	cloned := cloneExecutorSchema(in)
	service := strings.TrimSpace(cloned.Service)
	executorName := strings.TrimSpace(cloned.Executor)
	if service == "" || executorName == "" {
		return ExecutorSchema{}, schemaKey{}, false
	}
	cloned.Service = service
	cloned.Executor = executorName
	return cloned, schemaKey{service: service, executor: executorName}, true
}

func sortExecutorSchemas(schemas []ExecutorSchema) {
	sort.Slice(schemas, func(i, j int) bool {
		if schemas[i].Service != schemas[j].Service {
			return schemas[i].Service < schemas[j].Service
		}
		return schemas[i].Executor < schemas[j].Executor
	})
}

// SchemaProvider is an optional extension for executors and registries.
type SchemaProvider interface {
	ExecutorSchemas() []ExecutorSchema
}
