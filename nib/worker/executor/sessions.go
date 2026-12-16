package executor

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
)

// ErrSessionNotFound reports that no live harness session is registered for the requested role.
var ErrSessionNotFound = errors.New("nib worker: live session not found")

// SessionRegistration is the transport-safe description of one live Work or QC harness session.
// RecordJSON optionally carries the owner-specific session snapshot so an in-process or remote
// host can reconstruct the full record without teaching nib about sofa's session types.
type SessionRegistration struct {
	Role                string          `json:"role"`
	SessionID           string          `json:"session_id"`
	SupportsSessionFork bool            `json:"supports_session_fork"`
	HarnessName         string          `json:"harness_name"`
	RecordJSON          json.RawMessage `json:"record_json,omitempty"`
}

// SessionRegistrar is implemented by runtime session managers that accept live session
// registrations from an executing TaskExecutor.
type SessionRegistrar interface {
	RegisterSession(ctx context.Context, registration SessionRegistration) error
}

// SessionRegistry is a concurrency-safe, runtime-accessible store of live Work/QC sessions.
// The host owns one registry per task execution so a Sidecar Ask handler can resolve a live
// native session from outside the executing executor.
type SessionRegistry struct {
	mu       sync.RWMutex
	sessions map[string]SessionRegistration
	active   string
}

// NewSessionRegistry returns an empty session registry.
func NewSessionRegistry() *SessionRegistry {
	return &SessionRegistry{sessions: make(map[string]SessionRegistration, 2)}
}

// NormalizeSessionRole canonicalizes a session role name.
func NormalizeSessionRole(role string) string {
	return strings.ToLower(strings.TrimSpace(role))
}

// RegisterSession stores a live session registration under its normalized role.
func (r *SessionRegistry) RegisterSession(ctx context.Context, registration SessionRegistration) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if r == nil {
		return errors.New("nib worker: session registry is nil")
	}
	role := NormalizeSessionRole(registration.Role)
	if role == "" {
		return errors.New("nib worker: session role is required")
	}
	registration.Role = role
	registration.RecordJSON = append(json.RawMessage(nil), registration.RecordJSON...)

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions == nil {
		r.sessions = make(map[string]SessionRegistration, 2)
	}
	r.sessions[role] = registration
	r.active = role
	return nil
}

// ActiveRole returns the most recently registered role, or "" when nothing is registered.
func (r *SessionRegistry) ActiveRole() string {
	if r == nil {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.active
}

// Resolve returns the session registered for role, or the active session when role is empty.
func (r *SessionRegistry) Resolve(role string) (SessionRegistration, error) {
	if r == nil {
		return SessionRegistration{}, ErrSessionNotFound
	}
	wanted := NormalizeSessionRole(role)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if wanted == "" {
		wanted = r.active
	}
	if wanted == "" {
		return SessionRegistration{}, ErrSessionNotFound
	}
	registration, ok := r.sessions[wanted]
	if !ok {
		return SessionRegistration{}, ErrSessionNotFound
	}
	registration.RecordJSON = append(json.RawMessage(nil), registration.RecordJSON...)
	return registration, nil
}

// Snapshot returns copies of every registered session in deterministic role order.
func (r *SessionRegistry) Snapshot() []SessionRegistration {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]SessionRegistration, 0, len(r.sessions))
	for _, role := range []string{"work", "qc"} {
		registration, ok := r.sessions[role]
		if !ok {
			continue
		}
		registration.RecordJSON = append(json.RawMessage(nil), registration.RecordJSON...)
		out = append(out, registration)
	}
	return out
}
