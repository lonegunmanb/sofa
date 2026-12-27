// Package executor defines the unified task execution SPI shared by standalone
// nib workers and later external executor plugins.
package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"time"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
)

// TaskExecutor is the single execution entry point implemented by every
// built-in or externally hosted executor.
type TaskExecutor interface {
	Execute(ctx context.Context, task AssignedTask, rt Runtime) (Outcome, error)
}

// ErrUnsupportedCapability reports that an executor does not implement a
// requested optional capability such as Interact.
var ErrUnsupportedCapability = errors.New("nib worker: executor does not support capability")

// InteractRequest is one real-time side-channel interaction addressed to an
// active execution. PayloadJSON is carried verbatim; callers must not assume a
// particular schema.
type InteractRequest struct {
	TaskID        string `json:"task_id"`
	LeaseID       string `json:"lease_id,omitempty"`
	InteractionID string `json:"interaction_id,omitempty"`
	Channel       string `json:"channel,omitempty"`
	Method        string `json:"method"`
	PayloadJSON   []byte `json:"payload_json,omitempty"`
}

// InteractEvent is one event emitted by an executor while handling an
// InteractRequest. A terminal event closes the interaction stream.
type InteractEvent struct {
	InteractionID string `json:"interaction_id"`
	EventType     string `json:"event_type"`
	PayloadJSON   []byte `json:"payload_json,omitempty"`
	Terminal      bool   `json:"terminal,omitempty"`
	ErrorCode     string `json:"error_code,omitempty"`
	ErrorMessage  string `json:"error_message,omitempty"`
}

// MarshalJSON emits PayloadJSON as a raw JSON payload rather than base64 so
// NDJSON and synchronous HTTP envelopes preserve the executor's JSON payload.
func (e InteractEvent) MarshalJSON() ([]byte, error) {
	type wireEvent struct {
		InteractionID string          `json:"interaction_id"`
		EventType     string          `json:"event_type"`
		Payload       json.RawMessage `json:"payload,omitempty"`
		Terminal      bool            `json:"terminal"`
		ErrorCode     string          `json:"error_code,omitempty"`
		ErrorMessage  string          `json:"error_message,omitempty"`
	}
	wire := wireEvent{
		InteractionID: e.InteractionID,
		EventType:     e.EventType,
		Terminal:      e.Terminal,
		ErrorCode:     e.ErrorCode,
		ErrorMessage:  e.ErrorMessage,
	}
	if len(e.PayloadJSON) > 0 {
		if json.Valid(e.PayloadJSON) {
			wire.Payload = json.RawMessage(e.PayloadJSON)
		} else {
			encoded, err := json.Marshal(string(e.PayloadJSON))
			if err != nil {
				return nil, err
			}
			wire.Payload = encoded
		}
	}
	return json.Marshal(wire)
}

// UnmarshalJSON decodes the raw JSON payload field back into PayloadJSON.
func (e *InteractEvent) UnmarshalJSON(data []byte) error {
	type wireEvent struct {
		InteractionID string          `json:"interaction_id"`
		EventType     string          `json:"event_type"`
		Payload       json.RawMessage `json:"payload"`
		Terminal      bool            `json:"terminal"`
		ErrorCode     string          `json:"error_code"`
		ErrorMessage  string          `json:"error_message"`
	}
	var wire wireEvent
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	e.InteractionID = wire.InteractionID
	e.EventType = wire.EventType
	e.Terminal = wire.Terminal
	e.ErrorCode = wire.ErrorCode
	e.ErrorMessage = wire.ErrorMessage
	if len(wire.Payload) == 0 || bytes.Equal(bytes.TrimSpace(wire.Payload), []byte("null")) {
		e.PayloadJSON = nil
		return nil
	}
	e.PayloadJSON = append([]byte(nil), wire.Payload...)
	return nil
}

// InteractiveExecutor is the optional execution capability for real-time
// side-channel interactions. Executors that do not support interaction leave
// this interface unimplemented; callers must treat that as
// ErrUnsupportedCapability.
type InteractiveExecutor interface {
	Interact(ctx context.Context, req InteractRequest, emit func(InteractEvent) error) error
}

// Secret scopes authorize the trusted host components that may consume a
// resolved secret value. redact_only values are registered for redaction only
// and are never returned by ValuesForScope.
const (
	SecretScopeLLMProxy      = model.SecretScopeLLMProxy
	SecretScopeGitCredHelper = model.SecretScopeGitCredHelper
	SecretScopeHostHelper    = model.SecretScopeHostHelper
	SecretScopeHarnessEnv    = model.SecretScopeHarnessEnv
	SecretScopeRedactOnly    = model.SecretScopeRedactOnly
)

// SecretAccess is the task-scoped in-memory secret capability granted to
// trusted host components. Raw values never enter sandbox environments,
// events, checkpoints, or persisted state.
type SecretAccess interface {
	ValuesForScope(scope string) map[string]string
	Scrub(value string) string
	ScrubStreamChunk(raw []byte) (string, []byte)
}

// SecretStrictScrubber is optionally implemented by a SecretAccess that can
// replace every accepted secret value, including one- to three-byte values
// intentionally ignored by normal stream redaction. Failure diagnostics that
// reach logs or durable state must use it, or suppress the diagnostic when the
// capability is unavailable.
type SecretStrictScrubber interface {
	ScrubStrict(value string) string
}

// SecretRedactionSource is optionally implemented by a SecretAccess that can
// enumerate every resolved value, including redact_only entries, solely for
// registration with trusted host-side log redactors. Raw values returned here
// must never be exposed to sandboxes, events, or persisted state.
type SecretRedactionSource interface {
	RedactionValues() []string
}

// SecretRedactionRegistrar is optionally implemented by a SecretAccess that can
// register extra raw values (for example inline provider credentials rehydrated
// from a verified plan bundle) with its redactor without exposing them through
// ValuesForScope.
type SecretRedactionRegistrar interface {
	AddRedactionValues(values []string)
}

// SecretRuntime is optionally implemented by a trusted in-process Runtime.
// The plugin-facing Runtime interface deliberately omits Secrets so external
// executor processes never receive raw secret values.
type SecretRuntime interface {
	Secrets() SecretAccess
}

// SandboxManager exposes host-managed sandbox operations for the current task.
type SandboxManager interface {
	Capabilities() SandboxCapabilities
	CreateSandbox(ctx context.Context, req SandboxCreateRequest) (SandboxHandle, error)
	CreateContainer(ctx context.Context, req ContainerCreateRequest) (ContainerHandle, error)
	StartContainer(ctx context.Context, containerID string) (ContainerStartResult, error)
	// ExecStream may invoke onChunk concurrently for stdout and stderr.
	ExecStream(ctx context.Context, req ExecStreamRequest, onChunk func(ExecStreamChunk) error) (ExecStreamResult, error)
	ForwardEndpoint(ctx context.Context, req ForwardEndpointRequest) (ForwardEndpointResult, error)
	RemoveContainer(ctx context.Context, containerID string) (bool, error)
	DestroySandbox(ctx context.Context, sandboxID string) (bool, error)
}

// IsNilCapability reports whether capability is nil or holds a nil-able typed
// nil value. Optional capability handles must be checked with this helper
// before invoking methods so a typed-nil implementation is treated as
// unavailable instead of panicking.
func IsNilCapability(capability any) bool {
	if capability == nil {
		return true
	}
	value := reflect.ValueOf(capability)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	case reflect.UnsafePointer:
		return value.Pointer() == 0
	default:
		return false
	}
}

// LLMProxyManager is the opaque model-proxy capability handle exposed to
// executors.
type LLMProxyManager interface{}

// ArtifactStore is the blob capability exposed to executors.
type ArtifactStore interface {
	Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error)
	Get(ctx context.Context, key string, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error)
}

// Checkpoint is one two-phase progress marker produced by an executor.
type Checkpoint struct {
	Seq           uint64    `json:"seq"`
	OutcomeDigest string    `json:"outcome_digest,omitempty"`
	BlobKey       string    `json:"blob_key,omitempty"`
	Data          []byte    `json:"data,omitempty"`
	SavedAt       time.Time `json:"saved_at"`
}

// CheckpointStore persists a checkpoint through the runtime's fenced,
// blob-first path and returns the accepted sequence number.
type CheckpointStore interface {
	Save(ctx context.Context, checkpoint Checkpoint) (uint64, error)
}

// HostHelperRequest asks a trusted host runtime to invoke an operator-configured
// helper for one authorized logical SecretRef. The helper name and parameters
// are opaque to nib; raw secret values never cross the executor boundary.
type HostHelperRequest struct {
	Helper      string            `json:"helper"`
	SecretName  string            `json:"secret_name"`
	SecretScope string            `json:"secret_scope"`
	Parameters  map[string]string `json:"parameters,omitempty"`
}

// HostHelperResult carries only non-secret host-helper configuration (for
// example environment entries that point at a host-owned socket) to an
// executor. Raw secret values are never returned.
type HostHelperResult struct {
	Env []string `json:"env,omitempty"` //nolint:tmgocheck // optional plugin-boundary helper field omitted when the helper supplies no env entries
}

// HostHelperRuntime is optionally implemented by a Runtime that mediates
// operator-configured host helpers without exposing raw secret values to the
// executor or sandbox.
type HostHelperRuntime interface {
	PrepareHostHelper(ctx context.Context, req HostHelperRequest) (HostHelperResult, error)
}

// Event is one opaque executor event emitted to the work-plane event stream.
type Event struct {
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}

// EventSink accepts executor events.
type EventSink interface {
	Emit(ctx context.Context, event Event) error
}

// Decision describes one human decision request or response.
type Decision struct {
	ID                  string          `json:"id"`
	Prompt              string          `json:"prompt,omitempty"`
	Answer              json.RawMessage `json:"answer,omitempty"`
	Target              string          `json:"target,omitempty"`
	WaitForConfirmation bool            `json:"wait_for_confirmation,omitempty"`
	SourceKind          string          `json:"source_kind,omitempty"`
	SourceClientName    string          `json:"source_client_name,omitempty"`
	PreserveID          bool            `json:"preserve_id,omitempty"`
}

// DecisionClient is the executor-facing decision boundary.
type DecisionClient interface {
	Answer(ctx context.Context, decision Decision) error
}

// DecisionDrainer is the optional capability that returns pending runtime
// decisions or human interjections for injection into the next session turn.
type DecisionDrainer interface {
	DrainDecisions(ctx context.Context) ([]Decision, error)
}

// Runtime is the capability surface handed to a TaskExecutor for one assigned
// task. PauseRequested closes when a cooperative pause is requested.
type Runtime interface {
	Sandboxes() SandboxManager
	LLMProxy() LLMProxyManager
	Artifacts() ArtifactStore
	Checkpoints() CheckpointStore
	Events() EventSink
	Decisions() DecisionClient
	PauseRequested() <-chan struct{}
}

// ReadinessRuntime is the optional runtime capability for reporting task readiness.
type ReadinessRuntime interface {
	ReportReadiness(ctx context.Context, ready bool, message string, annotations map[string]string) error
}

// AssignedTask is the immutable task assignment delivered to an executor.
type AssignedTask struct {
	TaskID            string          `json:"task_id"`
	Spec              model.TaskSpec  `json:"spec"`
	Generation        uint64          `json:"generation"`
	Attempt           uint64          `json:"attempt"`
	LeaseID           string          `json:"lease_id"`
	LeaseKey          string          `json:"lease_key"`
	ProcessID         string          `json:"process_id,omitempty"`
	AppID             string          `json:"app_id,omitempty"`
	CheckpointSeq     uint64          `json:"checkpoint_seq,omitempty"`
	CheckpointDigest  string          `json:"checkpoint_digest,omitempty"`
	CheckpointBlobKey string          `json:"checkpoint_blob_key,omitempty"`
	DecisionAnswer    json.RawMessage `json:"decision_answer,omitempty"`
	LastAttemptReason string          `json:"last_attempt_reason,omitempty"`
}

// Outcome is the terminal settlement produced by an executor.
type Outcome struct {
	Status        model.TaskStatus    `json:"status"`
	OutcomeDigest string              `json:"outcome_digest,omitempty"`
	ErrorMessage  string              `json:"error_message,omitempty"`
	ArtifactRefs  []model.ArtifactRef `json:"artifact_refs,omitempty"`
	FinishedAt    time.Time           `json:"finished_at,omitzero"`
}
