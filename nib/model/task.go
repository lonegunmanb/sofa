// Package model defines the zero-dependency pure-Go domain model shared by the
// standalone nib substrate. It must only import the Go standard library so that
// nib packages can be extracted into a standalone module without dragging in
// golden, HCL, cty, Git, or sofa-private code.
package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// OwnerRef identifies the upper control-plane object that owns a task.
type OwnerRef struct {
	Namespace     string `json:"namespace"`
	Kind          string `json:"kind"`
	ID            string `json:"id"`
	SubID         string `json:"sub_id,omitempty"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

// Validate checks the required identity fields of an owner reference.
func (o OwnerRef) Validate() error {
	if strings.TrimSpace(o.Namespace) == "" {
		return fmt.Errorf("owner namespace is required")
	}
	if strings.TrimSpace(o.Kind) == "" {
		return fmt.Errorf("owner kind is required")
	}
	if strings.TrimSpace(o.ID) == "" {
		return fmt.Errorf("owner id is required")
	}
	return nil
}

// SecretRef is a logical reference to a host-owned secret. It never carries a
// plaintext secret value.
type SecretRef struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Scope  string `json:"scope"`
}

// Validate checks that a secret reference can be resolved within a trusted host.
func (s SecretRef) Validate() error {
	if strings.TrimSpace(s.Name) == "" {
		return fmt.Errorf("secret ref name is required")
	}
	if strings.TrimSpace(s.Source) == "" {
		return fmt.Errorf("secret ref source is required")
	}
	if strings.TrimSpace(s.Scope) == "" {
		return fmt.Errorf("secret ref scope is required")
	}
	return nil
}

// Affinity is one weighted soft scheduling preference.
type Affinity struct {
	Attribute string `json:"attribute"`
	Value     string `json:"value,omitempty"`
	Weight    int    `json:"weight"`
}

// ResourceRequest is the resource demand, architecture gate, host gate, soft
// affinity set, and taint tolerations attached to a task.
type ResourceRequest struct {
	MilliCPU     int64      `json:"milli_cpu,omitempty"`
	MemoryBytes  int64      `json:"memory_bytes,omitempty"`
	GPUCount     int        `json:"gpu_count,omitempty"`
	Architecture string     `json:"architecture,omitempty"`
	HostOnly     bool       `json:"host_only,omitempty"`
	Affinities   []Affinity `json:"affinities,omitempty"`
	Tolerations  []string   `json:"tolerations,omitempty"`
}

// Validate checks that no resource dimension is negative and that affinity and
// toleration entries are well formed.
func (r ResourceRequest) Validate() error {
	if r.MilliCPU < 0 {
		return fmt.Errorf("resource milli_cpu must not be negative")
	}
	if r.MemoryBytes < 0 {
		return fmt.Errorf("resource memory_bytes must not be negative")
	}
	if r.GPUCount < 0 {
		return fmt.Errorf("resource gpu_count must not be negative")
	}
	for index, affinity := range r.Affinities {
		if strings.TrimSpace(affinity.Attribute) == "" {
			return fmt.Errorf("resource affinity %d attribute is required", index)
		}
		if affinity.Weight < -100 || affinity.Weight > 100 {
			return fmt.Errorf("resource affinity %d weight must be within [-100, 100]", index)
		}
	}
	if _, err := NormalizeTaints(r.Tolerations); err != nil {
		return fmt.Errorf("resource tolerations: %w", err)
	}
	return nil
}

// ArtifactRef is an authorized read-only input blob reference.
type ArtifactRef struct {
	Name      string `json:"name"`
	BlobKey   string `json:"blob_key"`
	Digest    string `json:"digest,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
}

// Validate checks that an artifact reference names a blob without a negative size.
func (a ArtifactRef) Validate() error {
	if strings.TrimSpace(a.Name) == "" {
		return fmt.Errorf("artifact name is required")
	}
	if strings.TrimSpace(a.BlobKey) == "" {
		return fmt.Errorf("artifact blob_key is required")
	}
	if a.SizeBytes < 0 {
		return fmt.Errorf("artifact size_bytes must not be negative")
	}
	return nil
}

// TaskSpec is the opaque, secret-reference-only task submitted to nib.
type TaskSpec struct {
	TaskID     string          `json:"task_id"`
	Owner      OwnerRef        `json:"owner"`
	Executor   string          `json:"executor"`
	Generation uint64          `json:"generation"`
	Priority   int32           `json:"priority"`
	Resources  ResourceRequest `json:"resources"`
	Payload    json.RawMessage `json:"payload"`
	Inputs     []ArtifactRef   `json:"inputs,omitempty"`
	SecretRefs []SecretRef     `json:"secret_refs,omitempty"`
}

// Validate checks the identity, executor, payload, resources, inputs, and secret
// references of a task before submission.
func (t TaskSpec) Validate() error {
	if strings.TrimSpace(t.TaskID) == "" {
		return fmt.Errorf("task_id is required")
	}
	if err := t.Owner.Validate(); err != nil {
		return fmt.Errorf("task owner: %w", err)
	}
	if strings.TrimSpace(t.Executor) == "" {
		return fmt.Errorf("executor is required")
	}
	if len(t.Payload) > 0 && !json.Valid(t.Payload) {
		return fmt.Errorf("task payload must be valid JSON")
	}
	if err := t.Resources.Validate(); err != nil {
		return fmt.Errorf("task resources: %w", err)
	}
	for index, input := range t.Inputs {
		if err := input.Validate(); err != nil {
			return fmt.Errorf("task input %d: %w", index, err)
		}
	}
	for index, secret := range t.SecretRefs {
		if err := secret.Validate(); err != nil {
			return fmt.Errorf("task secret_ref %d: %w", index, err)
		}
	}
	return nil
}

// TaskStatus is the closed task lifecycle state enumeration.
type TaskStatus string

// The closed set of task statuses. Waiting and paused states hold zero leases.
const (
	TaskStatusQueued           TaskStatus = "QUEUED"
	TaskStatusClaiming         TaskStatus = "CLAIMING"
	TaskStatusLaunching        TaskStatus = "LAUNCHING"
	TaskStatusRunning          TaskStatus = "RUNNING"
	TaskStatusWaitingHuman     TaskStatus = "WAITING_HUMAN"
	TaskStatusDecisionAnswered TaskStatus = "DECISION_ANSWERED"
	TaskStatusPausing          TaskStatus = "PAUSING"
	TaskStatusPaused           TaskStatus = "PAUSED"
	TaskStatusSucceeded        TaskStatus = "SUCCEEDED"
	TaskStatusFailed           TaskStatus = "FAILED"
	TaskStatusCanceled         TaskStatus = "CANCELED"
)

// Valid reports whether s belongs to the closed task status enumeration.
func (s TaskStatus) Valid() bool {
	switch s {
	case TaskStatusQueued, TaskStatusClaiming, TaskStatusLaunching, TaskStatusRunning,
		TaskStatusWaitingHuman, TaskStatusDecisionAnswered, TaskStatusPausing, TaskStatusPaused,
		TaskStatusSucceeded, TaskStatusFailed, TaskStatusCanceled:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s is a terminal task status.
func (s TaskStatus) IsTerminal() bool {
	switch s {
	case TaskStatusSucceeded, TaskStatusFailed, TaskStatusCanceled:
		return true
	default:
		return false
	}
}

// TaskID deterministically encodes (OwnerRef, Generation) into a stable task id.
// CorrelationID is tracing metadata and is intentionally excluded.
func TaskID(owner OwnerRef, generation uint64) string {
	digest := sha256.New()
	for _, field := range []string{owner.Namespace, owner.Kind, owner.ID, owner.SubID} {
		writeLengthPrefixed(digest, field)
	}
	writeLengthPrefixed(digest, strconv.FormatUint(generation, 10))
	return hex.EncodeToString(digest.Sum(nil))
}

func writeLengthPrefixed(writer io.Writer, value string) {
	_, _ = fmt.Fprintf(writer, "%d:%s;", len(value), value)
}
