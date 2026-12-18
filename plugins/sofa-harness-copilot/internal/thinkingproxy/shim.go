package thinkingproxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"sync"
)

// ProviderEndpointShim wraps a custom BYOK provider endpoint with protocol repair.
// Implementations must be safe to remove without changing public configuration.
type ProviderEndpointShim interface {
	Wrap(ctx context.Context, providerType, wireAPI, baseURL string) (wrappedURL string, cleanup func(), err error)
}

// SessionShim is the session-aware extension implemented by the production shim.
type SessionShim interface {
	WrapSession(ctx context.Context, opts WrapOptions) (*WrappedEndpoint, error)
}

// WrapOptions carries all per-session inputs for endpoint wrapping.
type WrapOptions struct {
	ProviderType          string
	WireAPI               string
	Transport             string
	BaseURL               string
	SessionID             string
	SessionStoreDirectory string
	HarnessEnv            map[string]string
	BaseEnv               []string
	ChildEnv              []string
}

// SessionContextOptions carries session metadata into the server wiring seam.
type SessionContextOptions struct {
	SessionID             string
	ResumeSessionID       string
	SessionStoreDirectory string
	HarnessEnv            map[string]string
	BaseEnv               []string
}

// WrappedEndpoint is the result of an active or no-op shim wrap.
type WrappedEndpoint struct {
	BaseURL  string
	ChildEnv []string

	closeOnce sync.Once
	closeFn   func() error
	closeErr  error
}

// Close releases all proxy resources. It is safe to call multiple times.
func (w *WrappedEndpoint) Close() error {
	if w == nil {
		return nil
	}
	w.closeOnce.Do(func() {
		if w.closeFn != nil {
			w.closeErr = w.closeFn()
		}
	})
	return w.closeErr
}

// NoopShim returns provider endpoints unchanged without creating sockets or goroutines.
type NoopShim struct{}

// Wrap returns baseURL unchanged.
func (NoopShim) Wrap(_ context.Context, _, _, baseURL string) (string, func(), error) {
	return baseURL, func() {}, nil
}

// Noop returns a no-op provider endpoint shim.
func Noop() ProviderEndpointShim {
	return NoopShim{}
}

type sharedSession struct {
	cache *sessionCache
	refs  int
}

// Shim is the production localhost thinking-proxy shim.
type Shim struct {
	mu       sync.Mutex
	sessions map[string]*sharedSession
	seq      uint64
}

// NewShim constructs an active provider endpoint shim.
func NewShim() *Shim {
	return &Shim{sessions: make(map[string]*sharedSession)}
}

// New returns the production shim as a ProviderEndpointShim.
func New() ProviderEndpointShim {
	return NewShim()
}

// Wrap implements ProviderEndpointShim.
func (s *Shim) Wrap(ctx context.Context, providerType, wireAPI, baseURL string) (string, func(), error) {
	wrapped, err := s.WrapSession(ctx, WrapOptions{
		ProviderType: providerType,
		WireAPI:      wireAPI,
		BaseURL:      baseURL,
	})
	if err != nil {
		return "", nil, err
	}
	return wrapped.BaseURL, func() { _ = wrapped.Close() }, nil
}

// WrapSession implements SessionShim.
func (s *Shim) WrapSession(ctx context.Context, opts WrapOptions) (*WrappedEndpoint, error) {
	active, upstream := activation(opts.ProviderType, opts.WireAPI, opts.Transport, opts.BaseURL)
	if !active {
		return inactiveEndpoint(opts), nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	cache, release := s.acquireCache(opts)
	proxy, err := newSessionProxy(ctx, upstream, opts, cache)
	if err != nil {
		release()
		return nil, err
	}
	proxy.release = release
	return &WrappedEndpoint{
		BaseURL:  proxy.wrappedBaseURL(),
		ChildEnv: protectNoProxy(opts.ChildEnv),
		closeFn:  proxy.Close,
	}, nil
}

func inactiveEndpoint(opts WrapOptions) *WrappedEndpoint {
	return &WrappedEndpoint{
		BaseURL:  opts.BaseURL,
		ChildEnv: opts.ChildEnv,
		closeFn:  func() error { return nil },
	}
}

func activation(providerType, wireAPI, transport, baseURL string) (bool, *url.URL) {
	trimmedBase := strings.TrimSpace(baseURL)
	if trimmedBase == "" {
		return false, nil
	}
	parsed, err := url.Parse(trimmedBase)
	if err != nil || parsed.Host == "" {
		return false, nil
	}
	if !strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https") {
		return false, nil
	}
	if strings.EqualFold(strings.TrimSpace(transport), "websockets") {
		return false, nil
	}
	typ := strings.ToLower(strings.TrimSpace(providerType))
	api := strings.ToLower(strings.TrimSpace(wireAPI))
	switch typ {
	case "openai":
		if api != "responses" {
			return false, nil
		}
		return true, parsed
	case "anthropic":
		return true, parsed
	default:
		return false, nil
	}
}

// WrapForSession wraps an endpoint using the session-aware extension when available.
func WrapForSession(ctx context.Context, shim ProviderEndpointShim, opts WrapOptions) (*WrappedEndpoint, error) {
	if shim == nil {
		shim = NoopShim{}
	}
	if active, _ := activation(opts.ProviderType, opts.WireAPI, opts.Transport, opts.BaseURL); !active {
		return inactiveEndpoint(opts), nil
	}
	if sessionShim, ok := shim.(SessionShim); ok {
		return sessionShim.WrapSession(ctx, opts)
	}
	wrappedURL, cleanup, err := shim.Wrap(ctx, opts.ProviderType, opts.WireAPI, opts.BaseURL)
	if err != nil {
		return nil, err
	}
	childEnv := opts.ChildEnv
	if wrappedURL != opts.BaseURL {
		childEnv = protectNoProxy(childEnv)
	}
	return &WrappedEndpoint{
		BaseURL:  wrappedURL,
		ChildEnv: childEnv,
		closeFn: func() error {
			if cleanup != nil {
				cleanup()
			}
			return nil
		},
	}, nil
}

type sessionContextKey struct{}

type sessionContextState struct {
	mu       sync.Mutex
	opts     SessionContextOptions
	active   bool
	endpoint *WrappedEndpoint
	taken    bool
}

// WithSession stores session metadata in ctx for the single server wiring seam.
func WithSession(ctx context.Context, opts SessionContextOptions) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sessionContextKey{}, &sessionContextState{opts: opts})
}

// BeginSession attaches session metadata to *ctx and returns a cleanup function for defer.
func BeginSession(ctx *context.Context, opts SessionContextOptions) func() {
	if ctx == nil {
		return func() {}
	}
	derived := WithSession(*ctx, opts)
	*ctx = derived
	return func() { CleanupUnlessTaken(derived) }
}

func sessionState(ctx context.Context) *sessionContextState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(sessionContextKey{}).(*sessionContextState)
	return state
}

// WrapProviderForSession wraps a provider endpoint using session metadata from ctx.
func WrapProviderForSession(ctx context.Context, shim ProviderEndpointShim, providerType, wireAPI, transport, baseURL string) (*WrappedEndpoint, error) {
	opts := WrapOptions{
		ProviderType: providerType,
		WireAPI:      wireAPI,
		Transport:    transport,
		BaseURL:      baseURL,
	}
	state := sessionState(ctx)
	if state != nil {
		opts.SessionID = state.opts.ResumeSessionID
		if opts.SessionID == "" {
			opts.SessionID = state.opts.SessionID
		}
		opts.SessionStoreDirectory = state.opts.SessionStoreDirectory
		opts.HarnessEnv = state.opts.HarnessEnv
		opts.BaseEnv = state.opts.BaseEnv
	}
	wrapped, err := WrapForSession(ctx, shim, opts)
	if err != nil {
		return nil, err
	}
	if state != nil {
		state.mu.Lock()
		state.active = wrapped.BaseURL != baseURL
		state.endpoint = wrapped
		state.mu.Unlock()
	}
	return wrapped, nil
}

// WrapProviderURL wraps a provider endpoint and returns only the effective base URL.
func WrapProviderURL(ctx context.Context, shim ProviderEndpointShim, providerType, wireAPI, transport, baseURL string) (string, error) {
	wrapped, err := WrapProviderForSession(ctx, shim, providerType, wireAPI, transport, baseURL)
	if err != nil {
		return "", err
	}
	return wrapped.BaseURL, nil
}

// WrapProviderURLTo wraps a provider endpoint and writes the effective base URL to dst.
func WrapProviderURLTo(ctx context.Context, shim ProviderEndpointShim, providerType, wireAPI, transport, baseURL string, dst *string) error {
	wrapped, err := WrapProviderURL(ctx, shim, providerType, wireAPI, transport, baseURL)
	if err != nil {
		return err
	}
	if dst != nil {
		*dst = wrapped
	}
	return nil
}

// ProtectChildEnv adds loopback NO_PROXY entries when the shim is active for this session.
func ProtectChildEnv(ctx context.Context, childEnv []string) []string {
	state := sessionState(ctx)
	if state == nil {
		return childEnv
	}
	state.mu.Lock()
	active := state.active
	state.mu.Unlock()
	if !active {
		return childEnv
	}
	return protectNoProxy(childEnv)
}

// TakeEndpoint transfers ownership of the session's endpoint shim to the caller.
func TakeEndpoint(ctx context.Context) *WrappedEndpoint {
	state := sessionState(ctx)
	if state == nil {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.taken {
		return nil
	}
	state.taken = true
	return state.endpoint
}

// TakeCleanup transfers the session's proxy cleanup ownership to the caller.
func TakeCleanup(ctx context.Context) func() {
	endpoint := TakeEndpoint(ctx)
	if endpoint == nil {
		return func() {}
	}
	return func() { _ = endpoint.Close() }
}

// CleanupUnlessTaken closes the session proxy on an OpenSession failure path.
func CleanupUnlessTaken(ctx context.Context) {
	if endpoint := TakeEndpoint(ctx); endpoint != nil {
		_ = endpoint.Close()
	}
}

func (s *Shim) acquireCache(opts WrapOptions) (*sessionCache, func()) {
	sessionID := strings.TrimSpace(opts.SessionID)
	storeDir := strings.TrimSpace(opts.SessionStoreDirectory)
	if sessionID == "" {
		storeDir = ""
	}
	key := s.cacheKey(sessionID, storeDir)
	s.mu.Lock()
	if shared, ok := s.sessions[key]; ok {
		shared.refs++
		s.mu.Unlock()
		return shared.cache, func() { s.releaseCache(key, shared) }
	}
	cache := newSessionCache(storeDir, sessionID)
	shared := &sharedSession{cache: cache, refs: 1}
	s.sessions[key] = shared
	s.mu.Unlock()
	return cache, func() { s.releaseCache(key, shared) }
}

func (s *Shim) cacheKey(sessionID, storeDir string) string {
	if sessionID != "" {
		sum := sha256.Sum256([]byte(sessionID + "\x00" + storeDir))
		return hex.EncodeToString(sum[:])
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	return fmt.Sprintf("anon-%d", s.seq)
}

func (s *Shim) releaseCache(key string, shared *sharedSession) {
	shared.cache.persist()
	s.mu.Lock()
	defer s.mu.Unlock()
	shared.refs--
	if shared.refs > 0 {
		return
	}
	delete(s.sessions, key)
}

func randomToken() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate shim token: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}
