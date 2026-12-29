package worker

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

// HostHelper prepares non-secret helper configuration for one authorized
// in-memory secret value. Cleanup releases resources owned by the preparation.
type HostHelper interface {
	Prepare(
		ctx context.Context,
		req executor.HostHelperRequest,
		secret string,
	) (executor.HostHelperResult, func(), error)
}

// HostHelperRegistration binds an opaque helper name to its implementation and
// the secret scopes that helper is authorized to consume.
type HostHelperRegistration struct {
	Scopes []string
	Helper HostHelper
	// ExternalBinary optionally names an operator-trusted helper executable.
	// When Helper is nil, PrepareHostHelper adapts the binary with
	// ExternalHostHelper.
	ExternalBinary string
}

// HostHelperResolver resolves a helper registration for an assigned task.
type HostHelperResolver interface {
	Resolve(context.Context, executor.AssignedTask, string) (HostHelperRegistration, bool, error)
}

// StaticHostHelperResolver represents the legacy map of helper registrations.
type StaticHostHelperResolver map[string]HostHelperRegistration

// Resolve looks up a helper by name.
func (r StaticHostHelperResolver) Resolve(_ context.Context, _ executor.AssignedTask, name string) (HostHelperRegistration, bool, error) {
	registration, ok := r[name]
	if !ok {
		return HostHelperRegistration{}, false, nil
	}
	return registration, true, nil
}

type hostHelperState struct {
	mu       sync.Mutex
	cached   map[string]executor.HostHelperResult
	cleanups []func()
}

func newHostHelperState() *hostHelperState {
	return &hostHelperState{cached: make(map[string]executor.HostHelperResult)}
}

func (s *hostHelperState) lookup(key string) (executor.HostHelperResult, bool) {
	if s == nil {
		return executor.HostHelperResult{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	result, ok := s.cached[key]
	if !ok {
		return executor.HostHelperResult{}, false
	}
	return cloneHostHelperResult(result), true
}

func (s *hostHelperState) store(key string, result executor.HostHelperResult, cleanup func()) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cached[key] = cloneHostHelperResult(result)
	if cleanup != nil {
		s.cleanups = append(s.cleanups, cleanup)
	}
}

func (s *hostHelperState) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cleanups := append([]func(){}, s.cleanups...)
	s.cleanups = nil
	s.cached = make(map[string]executor.HostHelperResult)
	s.mu.Unlock()
	for index := len(cleanups) - 1; index >= 0; index-- {
		cleanups[index]()
	}
}

func (r *taskRuntime) closeHostHelper() {
	if r != nil && r.hostHelper != nil {
		r.hostHelper.Close()
	}
}

// PrepareHostHelper implements executor.HostHelperRuntime for the trusted host
// task runtime. It resolves only an authorized in-memory secret and delegates
// scheme-specific handling to an operator-configured helper.
func (r *taskRuntime) PrepareHostHelper(
	ctx context.Context,
	req executor.HostHelperRequest,
) (executor.HostHelperResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return executor.HostHelperResult{}, err
	}
	if r == nil || r.worker == nil || r.hostHelper == nil {
		return executor.HostHelperResult{}, errors.New("nib worker: host helper runtime is unavailable")
	}
	normalized, err := normalizeHostHelperRequest(req)
	if err != nil {
		return executor.HostHelperResult{}, err
	}
	registration, ok, err := r.resolveHostHelperRegistration(ctx, normalized.Helper)
	if err != nil {
		return executor.HostHelperResult{}, err
	}
	if !ok {
		return executor.HostHelperResult{}, fmt.Errorf("nib worker: host helper %q is unavailable", normalized.Helper)
	}
	if registration.Helper == nil {
		binary := strings.TrimSpace(registration.ExternalBinary)
		if binary == "" {
			return executor.HostHelperResult{}, fmt.Errorf("nib worker: host helper %q is unavailable", normalized.Helper)
		}
		registration.Helper = &ExternalHostHelper{Binary: binary}
	}
	if !hostHelperScopeAllowed(registration, normalized.SecretScope) {
		return executor.HostHelperResult{}, fmt.Errorf(
			"nib worker: host helper %q is not authorized for secret scope %q",
			normalized.Helper, normalized.SecretScope,
		)
	}
	secret, err := r.resolveHostHelperSecret(normalized)
	if err != nil {
		return executor.HostHelperResult{}, err
	}
	key := hostHelperCacheKey(normalized)
	if cached, cachedOK := r.hostHelper.lookup(key); cachedOK {
		return cached, nil
	}
	result, cleanup, err := registration.Helper.Prepare(ctx, normalized, secret)
	if err != nil {
		return executor.HostHelperResult{}, err
	}
	r.hostHelper.store(key, result, cleanup)
	return cloneHostHelperResult(result), nil
}

func (r *taskRuntime) resolveHostHelperRegistration(
	ctx context.Context,
	name string,
) (HostHelperRegistration, bool, error) {
	if r.worker.opts.HostHelperResolver != nil {
		return r.worker.opts.HostHelperResolver.Resolve(ctx, r.assign, name)
	}
	return StaticHostHelperResolver(r.worker.opts.HostHelpers).Resolve(ctx, r.assign, name)
}

func (r *taskRuntime) resolveHostHelperSecret(req executor.HostHelperRequest) (string, error) {
	if r.secrets == nil {
		return "", errors.New("nib worker: task secrets are unavailable")
	}
	values := r.secrets.ValuesForScope(req.SecretScope)
	secret, ok := values[req.SecretName]
	if !ok || strings.TrimSpace(secret) == "" {
		return "", fmt.Errorf("nib worker: referenced secret %q is unavailable", req.SecretName)
	}
	return secret, nil
}

func normalizeHostHelperRequest(req executor.HostHelperRequest) (executor.HostHelperRequest, error) {
	req.Helper = strings.TrimSpace(req.Helper)
	req.SecretName = strings.TrimSpace(req.SecretName)
	req.SecretScope = strings.TrimSpace(req.SecretScope)
	if req.Helper == "" {
		return executor.HostHelperRequest{}, errors.New("nib worker: host helper name is required")
	}
	if req.SecretName == "" || req.SecretScope == "" {
		return executor.HostHelperRequest{}, errors.New("nib worker: host helper secret name and scope are required")
	}
	if len(req.Parameters) == 0 {
		req.Parameters = nil
		return req, nil
	}
	params := make(map[string]string, len(req.Parameters))
	for key, value := range req.Parameters {
		params[key] = value
	}
	req.Parameters = params
	return req, nil
}

func hostHelperScopeAllowed(registration HostHelperRegistration, scope string) bool {
	for _, allowed := range registration.Scopes {
		if strings.TrimSpace(allowed) == scope {
			return true
		}
	}
	return false
}

func hostHelperCacheKey(req executor.HostHelperRequest) string {
	keys := make([]string, 0, len(req.Parameters))
	for key := range req.Parameters {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var builder strings.Builder
	builder.WriteString(req.Helper)
	builder.WriteByte(0)
	builder.WriteString(req.SecretName)
	builder.WriteByte(0)
	builder.WriteString(req.SecretScope)
	for _, key := range keys {
		builder.WriteByte(0)
		builder.WriteString(key)
		builder.WriteByte('=')
		builder.WriteString(req.Parameters[key])
	}
	return builder.String()
}

func cloneHostHelperResult(result executor.HostHelperResult) executor.HostHelperResult {
	return executor.HostHelperResult{Env: append([]string(nil), result.Env...)}
}

func cloneHostHelperRegistrations(
	in map[string]HostHelperRegistration,
) map[string]HostHelperRegistration {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]HostHelperRegistration, len(in))
	for name, registration := range in {
		registration.Scopes = append([]string(nil), registration.Scopes...)
		out[name] = registration
	}
	return out
}
