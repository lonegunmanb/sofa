// Package secrets resolves logical nib SecretRefs into task-scoped in-memory
// values and constructs the task-level 8 KiB sliding-window redactor. Raw
// values never leave this package except through the in-memory capability
// returned to trusted host components.
package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
)

// Secret scopes authorize the only trusted host components that may consume a
// resolved value. redact_only values are registered for redaction and are
// never exposed through ValuesForScope.
const (
	ScopeLLMProxy      = model.SecretScopeLLMProxy
	ScopeGitCredHelper = model.SecretScopeGitCredHelper
	ScopeHostHelper    = model.SecretScopeHostHelper
	ScopeHarnessEnv    = model.SecretScopeHarnessEnv
	ScopeRedactOnly    = model.SecretScopeRedactOnly

	// StreamWindowBytes is the 8 KiB sliding-window holdback used when
	// scrubbing output split across writes.
	StreamWindowBytes = 8 << 10
)

// ErrorCode identifies a structured secret resolution failure.
type ErrorCode string

// Structured secret resolution error codes. They are safe to return to API
// callers because they never contain secret values.
const (
	CodeInvalidOwner      ErrorCode = "SECRET_OWNER_INVALID"
	CodeOwnerUnauthorized ErrorCode = "SECRET_OWNER_UNAUTHORIZED"
	CodeInvalidRef        ErrorCode = "SECRET_REF_INVALID"
	CodeScopeUnauthorized ErrorCode = "SECRET_SCOPE_UNAUTHORIZED"
	CodeSourceMissing     ErrorCode = "SECRET_SOURCE_MISSING"
	CodeSourceEmpty       ErrorCode = "SECRET_SOURCE_EMPTY"
	CodeResolutionFailed  ErrorCode = "SECRET_RESOLUTION_FAILED"
)

// Sentinel errors support errors.Is classification for structured failures.
var (
	ErrInvalidOwner      = errors.New("secrets: invalid owner reference")
	ErrOwnerUnauthorized = errors.New("secrets: owner is not authorized for secret resolution")
	ErrInvalidRef        = errors.New("secrets: invalid secret reference")
	ErrScopeUnauthorized = errors.New("secrets: secret scope is not authorized")
	ErrSourceMissing     = errors.New("secrets: host secret source not found")
	ErrSourceEmpty       = errors.New("secrets: host secret source is empty")
)

// ResolveError is a secret-free structured resolution failure.
type ResolveError struct {
	Code   ErrorCode
	Secret string
	Scope  string
	Reason string
}

// Error renders only the structured code and a fixed reason, never a raw
// secret value or an unvalidated caller-supplied field.
func (e *ResolveError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Reason == "" {
		return string(e.Code)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Reason)
}

// Unwrap returns the matching sentinel error.
func (e *ResolveError) Unwrap() error {
	if e == nil {
		return nil
	}
	switch e.Code {
	case CodeInvalidOwner:
		return ErrInvalidOwner
	case CodeOwnerUnauthorized:
		return ErrOwnerUnauthorized
	case CodeInvalidRef:
		return ErrInvalidRef
	case CodeScopeUnauthorized:
		return ErrScopeUnauthorized
	case CodeSourceMissing:
		return ErrSourceMissing
	case CodeSourceEmpty:
		return ErrSourceEmpty
	default:
		return nil
	}
}

// SecretResolver resolves logical SecretRefs into task-scoped memory.
type SecretResolver interface {
	Resolve(ctx context.Context, owner model.OwnerRef, refs []model.SecretRef) (*ResolvedSecrets, error)
}

// LookupFunc reads one host secret source by key.
type LookupFunc func(key string) (string, bool)

// Authorizer enforces OwnerRef and Scope least-privilege policy.
type Authorizer interface {
	Authorize(owner model.OwnerRef, ref model.SecretRef) error
}

// PolicyConfig configures namespace and shared-source isolation.
type PolicyConfig struct {
	AllowedNamespaces []string
	SharedSources     []string
}

// NamespacePolicy binds a task OwnerRef namespace to its source key prefix and
// enforces the closed scope set.
type NamespacePolicy struct {
	allowedNamespaces map[string]struct{}
	sharedSources     map[string]struct{}
}

// NewNamespacePolicy builds a namespace isolation policy.
func NewNamespacePolicy(cfg PolicyConfig) *NamespacePolicy {
	policy := &NamespacePolicy{
		allowedNamespaces: make(map[string]struct{}, len(cfg.AllowedNamespaces)),
		sharedSources:     make(map[string]struct{}, len(cfg.SharedSources)),
	}
	for _, namespace := range cfg.AllowedNamespaces {
		if trimmed := strings.TrimSpace(namespace); trimmed != "" {
			policy.allowedNamespaces[trimmed] = struct{}{}
		}
	}
	for _, source := range cfg.SharedSources {
		if trimmed := strings.TrimSpace(source); trimmed != "" {
			policy.sharedSources[trimmed] = struct{}{}
		}
	}
	return policy
}

// Authorize implements Authorizer.
func (p *NamespacePolicy) Authorize(owner model.OwnerRef, ref model.SecretRef) error {
	if err := owner.Validate(); err != nil {
		return &ResolveError{Code: CodeInvalidOwner, Reason: err.Error()}
	}
	if p != nil && len(p.allowedNamespaces) > 0 {
		if _, allowed := p.allowedNamespaces[owner.Namespace]; !allowed {
			return &ResolveError{Code: CodeOwnerUnauthorized, Reason: "owner namespace is not allowed"}
		}
	}
	if !IsKnownScope(ref.Scope) {
		return &ResolveError{Code: CodeScopeUnauthorized, Reason: "secret scope is not allowed"}
	}
	if !p.sourceAllowed(owner.Namespace, ref.Source) {
		return &ResolveError{Code: CodeOwnerUnauthorized, Reason: "secret source is outside the owner namespace"}
	}
	return nil
}

func (p *NamespacePolicy) sourceAllowed(namespace, source string) bool {
	if p != nil {
		if _, shared := p.sharedSources[source]; shared {
			return true
		}
	}
	prefix := NamespaceSourcePrefix(namespace)
	return prefix != "" && strings.HasPrefix(source, prefix)
}

// IsKnownScope reports whether scope is one of the closed authorized scopes.
func IsKnownScope(scope string) bool {
	switch scope {
	case ScopeLLMProxy, ScopeGitCredHelper, ScopeHostHelper, ScopeHarnessEnv, ScopeRedactOnly:
		return true
	default:
		return false
	}
}

// NamespaceSourcePrefix normalizes a namespace into its host source key prefix.
func NamespaceSourcePrefix(namespace string) string {
	trimmed := strings.TrimSpace(namespace)
	if trimmed == "" {
		return ""
	}
	var builder strings.Builder
	builder.Grow(len(trimmed) + 1)
	for index := 0; index < len(trimmed); index++ {
		value := trimmed[index]
		switch {
		case value >= 'a' && value <= 'z':
			builder.WriteByte(value - ('a' - 'A'))
		case (value >= 'A' && value <= 'Z') || (value >= '0' && value <= '9'):
			builder.WriteByte(value)
		default:
			builder.WriteByte('_')
		}
	}
	if !strings.HasSuffix(builder.String(), "_") {
		builder.WriteByte('_')
	}
	return builder.String()
}

// HostResolverOptions configures the host-backed in-memory resolver.
type HostResolverOptions struct {
	LookupEnv  LookupFunc
	Authorizer Authorizer
}

// HostResolver resolves SecretRefs from existing host secret facilities
// (environment variables by default) without introducing a new KMS.
type HostResolver struct {
	lookup     LookupFunc
	authorizer Authorizer
}

// NewHostResolver constructs a host resolver with environment lookup and a
// default namespace policy when no explicit dependencies are supplied.
func NewHostResolver(opts HostResolverOptions) *HostResolver {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	authorizer := opts.Authorizer
	if authorizer == nil {
		authorizer = NewNamespacePolicy(PolicyConfig{})
	}
	return &HostResolver{lookup: lookup, authorizer: authorizer}
}

// Resolve validates authorization for every ref and resolves all values into memory.
func (h *HostResolver) Resolve(ctx context.Context, owner model.OwnerRef, refs []model.SecretRef) (*ResolvedSecrets, error) {
	if len(refs) == 0 {
		return NewEmpty(), nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("secrets: resolve canceled: %w", err)
	}
	if err := h.authorize(owner, refs); err != nil {
		return nil, err
	}
	entries, values, err := h.lookupAll(ctx, refs)
	if err != nil {
		return nil, err
	}
	return newResolvedSecrets(entries, values), nil
}

func (h *HostResolver) authorize(owner model.OwnerRef, refs []model.SecretRef) error {
	if err := owner.Validate(); err != nil {
		return &ResolveError{Code: CodeInvalidOwner, Reason: err.Error()}
	}
	for _, ref := range refs {
		if err := validateResolvableRef(ref); err != nil {
			return err
		}
		if err := h.authorizer.Authorize(owner, ref); err != nil {
			return asResolveError(err)
		}
	}
	return nil
}

func validateResolvableRef(ref model.SecretRef) error {
	if strings.TrimSpace(ref.Scope) == "" {
		return &ResolveError{Code: CodeInvalidRef, Reason: "secret ref scope is required"}
	}
	if !IsKnownScope(ref.Scope) {
		return &ResolveError{Code: CodeScopeUnauthorized, Reason: "secret scope is not allowed"}
	}
	if err := ref.Validate(); err != nil {
		return &ResolveError{Code: CodeInvalidRef, Reason: err.Error()}
	}
	return nil
}

func asResolveError(err error) *ResolveError {
	var resolveErr *ResolveError
	if errors.As(err, &resolveErr) {
		return resolveErr
	}
	return &ResolveError{Code: CodeOwnerUnauthorized, Reason: "authorization denied"}
}

func (h *HostResolver) lookupAll(ctx context.Context, refs []model.SecretRef) ([]resolvedEntry, []string, error) {
	seen := make(map[string]struct{}, len(refs))
	entries := make([]resolvedEntry, 0, len(refs))
	values := make([]string, 0, len(refs))
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return nil, nil, fmt.Errorf("secrets: resolve canceled: %w", err)
		}
		if _, duplicate := seen[ref.Name]; duplicate {
			return nil, nil, &ResolveError{Code: CodeInvalidRef, Reason: "duplicate secret ref name"}
		}
		seen[ref.Name] = struct{}{}
		value, ok := h.lookup(ref.Source)
		if !ok {
			return nil, nil, &ResolveError{Code: CodeSourceMissing, Reason: "host secret source is not configured"}
		}
		if strings.TrimSpace(value) == "" {
			return nil, nil, &ResolveError{Code: CodeSourceEmpty, Reason: "host secret source is empty"}
		}
		entries = append(entries, resolvedEntry{name: ref.Name, scope: ref.Scope, value: value})
		values = append(values, value)
	}
	return entries, values, nil
}

type resolvedEntry struct {
	name  string
	scope string
	value string
}

// ResolvedSecrets is the task-scoped in-memory secret set and redactor.
type ResolvedSecrets struct {
	mu             sync.RWMutex
	entries        []resolvedEntry
	extraValues    []string
	redactor       *redact.Redactor
	strictRedactor *redact.Redactor
}

// NewEmpty returns an empty task secret set with a pass-through redactor.
func NewEmpty() *ResolvedSecrets {
	return &ResolvedSecrets{}
}

func newResolvedSecrets(entries []resolvedEntry, values []string) *ResolvedSecrets {
	return &ResolvedSecrets{
		entries:        entries,
		redactor:       redact.New(values),
		strictRedactor: redact.NewStrict(values),
	}
}

// ValuesForScope returns copies of secrets authorized for one consumer scope.
// redact_only and unknown scopes never expose values.
func (r *ResolvedSecrets) ValuesForScope(scope string) map[string]string {
	if r == nil || (scope != ScopeLLMProxy && scope != ScopeGitCredHelper && scope != ScopeHostHelper && scope != ScopeHarnessEnv) {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var values map[string]string
	for _, entry := range r.entries {
		if entry.scope != scope {
			continue
		}
		if values == nil {
			values = make(map[string]string)
		}
		values[entry.name] = entry.value
	}
	return values
}

// RedactionValues returns copies of every resolved secret value, including
// redact_only entries, solely for registration with host-side log redactors.
// Callers must never expose these values to sandboxes, events, or persisted
// state.
func (r *ResolvedSecrets) RedactionValues() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.redactionValuesLocked()
}

func (r *ResolvedSecrets) redactionValuesLocked() []string {
	values := make([]string, 0, len(r.entries)+len(r.extraValues))
	for _, entry := range r.entries {
		if strings.TrimSpace(entry.value) != "" {
			values = append(values, entry.value)
		}
	}
	values = append(values, r.extraValues...)
	return values
}

// AddRedactionValues registers additional raw values—for example inline
// provider credentials rehydrated from a verified plan bundle—with the task
// redactor. They are never added to ValuesForScope.
func (r *ResolvedSecrets) AddRedactionValues(values []string) {
	if r == nil || len(values) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	added := false
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			r.extraValues = append(r.extraValues, value)
			added = true
		}
	}
	if added {
		values := r.redactionValuesLocked()
		r.redactor = redact.New(values)
		r.strictRedactor = redact.NewStrict(values)
	}
}

// Scrub replaces every resolved secret pattern in value.
func (r *ResolvedSecrets) Scrub(value string) string {
	if r == nil {
		return value
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.redactor.Scrub(value)
}

// ScrubStrict replaces every accepted secret value, including one- to three-byte values that the
// normal stream redactor intentionally ignores. Failure diagnostics that reach logs and durable
// task state must use this method so no accepted secret survives in plaintext. Scrubbing is
// idempotent because existing placeholders are preserved.
func (r *ResolvedSecrets) ScrubStrict(value string) string {
	if r == nil {
		return value
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.strictRedactor.ScrubStrict(value)
}

// ScrubStreamChunk applies the 8 KiB sliding-window redaction contract.
func (r *ResolvedSecrets) ScrubStreamChunk(raw []byte) (string, []byte) {
	if r == nil {
		return string(raw), raw[len(raw):]
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.redactor.ScrubStreamChunk(raw, StreamWindowBytes)
}

// ScrubStreamPrefix applies the task redactor's prefix-aware streaming cut using
// the same 8 KiB bound, emitting non-secret text immediately and retaining only
// a trailing suffix that could complete a registered pattern.
func (r *ResolvedSecrets) ScrubStreamPrefix(raw []byte) (string, []byte) {
	if r == nil {
		return string(raw), raw[len(raw):]
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.redactor.ScrubStreamPrefix(raw, StreamWindowBytes)
}

// ScrubStreamChunkStrict applies strict streaming redaction for callers that
// forward event payloads, where accepted short values must never be emitted.
func (r *ResolvedSecrets) ScrubStreamChunkStrict(raw []byte) (string, []byte) {
	if r == nil {
		return string(raw), raw[len(raw):]
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.strictRedactor.ScrubStrictStreamChunk(raw, StreamWindowBytes)
}

// ScrubStreamPrefixStrict is the prefix-emitting strict streaming counterpart.
func (r *ResolvedSecrets) ScrubStreamPrefixStrict(raw []byte) (string, []byte) {
	if r == nil {
		return string(raw), raw[len(raw):]
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.strictRedactor.ScrubStrictStreamPrefix(raw, StreamWindowBytes)
}

// ScrubJSON scrubs string keys and values inside valid JSON, falling back to
// raw text scrubbing for non-JSON payloads.
func (r *ResolvedSecrets) ScrubJSON(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	if r == nil {
		return append([]byte(nil), raw...)
	}
	if !json.Valid(raw) {
		return []byte(r.ScrubStrict(string(raw)))
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return []byte(r.ScrubStrict(string(raw)))
	}
	scrubbed, changed := r.scrubJSONValue(value)
	if !changed {
		return append([]byte(nil), raw...)
	}
	encoded, err := json.Marshal(scrubbed)
	if err != nil {
		return []byte(r.ScrubStrict(string(raw)))
	}
	return encoded
}

func (r *ResolvedSecrets) scrubJSONValue(value any) (any, bool) {
	switch typed := value.(type) {
	case string:
		scrubbed := r.ScrubStrict(typed)
		return scrubbed, scrubbed != typed
	case []any:
		changed := false
		for index := range typed {
			next, changedItem := r.scrubJSONValue(typed[index])
			if changedItem {
				typed[index] = next
				changed = true
			}
		}
		return typed, changed
	case map[string]any:
		return r.scrubJSONMap(typed)
	default:
		return value, false
	}
}

func (r *ResolvedSecrets) scrubJSONMap(input map[string]any) (map[string]any, bool) {
	out := make(map[string]any, len(input))
	changed := false
	for key, value := range input {
		scrubbedKey := r.Scrub(key)
		next, changedValue := r.scrubJSONValue(value)
		if scrubbedKey != key || changedValue {
			changed = true
		}
		out[scrubbedKey] = next
	}
	return out, changed
}

// Stream returns a stateful stream scrubber for this task's redactor.
func (r *ResolvedSecrets) Stream() *StreamScrubber {
	return &StreamScrubber{secrets: r}
}

// StrictStream returns a stateful stream scrubber that redacts accepted short
// values too, intended for final event-sink persistence/forwarding.
func (r *ResolvedSecrets) StrictStream() *StreamScrubber {
	return &StreamScrubber{secrets: r, strict: true}
}

// Clear zeroes resolved entries and drops the redactor reference.
func (r *ResolvedSecrets) Clear() {
	if r == nil {
		return
	}
	r.mu.Lock()
	for index := range r.entries {
		r.entries[index].name = ""
		r.entries[index].scope = ""
		r.entries[index].value = ""
	}
	clear(r.entries)
	r.entries = nil
	for index := range r.extraValues {
		r.extraValues[index] = ""
	}
	clear(r.extraValues)
	r.extraValues = nil
	r.redactor = nil
	r.strictRedactor = nil
	r.mu.Unlock()
}

// StreamScrubber carries the raw partial-pattern tail across writes so a secret
// split across two chunks is never emitted in cleartext while unrelated text is
// forwarded immediately.
type StreamScrubber struct {
	mu      sync.Mutex
	secrets *ResolvedSecrets
	pending []byte
	strict  bool
}

// Write appends chunk to the pending tail and returns the scrubbed prefix.
func (s *StreamScrubber) Write(chunk []byte) string {
	if s == nil {
		return string(chunk)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(chunk) > 0 {
		s.pending = append(s.pending, chunk...)
	}
	if s.secrets == nil {
		out := string(s.pending)
		clear(s.pending)
		s.pending = nil
		return out
	}
	var emitted string
	var remaining []byte
	if s.strict {
		emitted, remaining = s.secrets.ScrubStreamPrefixStrict(s.pending)
	} else {
		emitted, remaining = s.secrets.ScrubStreamPrefix(s.pending)
	}
	old := s.pending
	s.pending = append([]byte(nil), remaining...)
	clear(old)
	return emitted
}

// Flush scrubs and emits any remaining buffered tail.
func (s *StreamScrubber) Flush() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		return ""
	}
	output := string(s.pending)
	if s.secrets != nil {
		if s.strict {
			output = s.secrets.ScrubStrict(output)
		} else {
			output = s.secrets.Scrub(output)
		}
	}
	clear(s.pending)
	s.pending = nil
	return output
}

// Clear zeroes any buffered raw tail.
func (s *StreamScrubber) Clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	clear(s.pending)
	s.pending = nil
	s.mu.Unlock()
}
