package thinkingproxy

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	proxyDialTimeout      = 10 * time.Second
	proxyReadHeaderLimit  = 15 * time.Second
	shimPathPrefix        = "/_shim/"
	shimTokenByteCount    = 16
	shimLoopbackListenNet = "tcp"
	shimLoopbackAddress   = "127.0.0.1:0"
)

// WrapOptions carries the session-scoped inputs used to decide whether and how to wrap a
// provider endpoint with the removable thinking-proxy shim.
type WrapOptions struct {
	ProviderType          string
	WireAPI               string
	BaseURL               string
	Transport             string
	HarnessEnv            map[string]string
	ChildEnv              []string
	SessionID             string
	SessionStoreDirectory string
	OnUpstreamError       func(msg string)
	// ScrubWarning redacts registered credentials from a complete upstream
	// diagnostic before it is truncated and handed to OnUpstreamError.
	ScrubWarning func(text string) string
}

// ProviderEndpointShim is the minimal pluggable seam for wrapping a BYOK provider endpoint.
type ProviderEndpointShim interface {
	Wrap(ctx context.Context, providerType, wireAPI, baseURL string) (wrappedURL string, cleanup func(), err error)
}

// SessionEndpointShim is the session-aware extension used by the Copilot server seam.
type SessionEndpointShim interface {
	WrapSession(ctx context.Context, opts WrapOptions) (*WrappedEndpoint, error)
}

// AsSessionShim adapts a minimal ProviderEndpointShim into a SessionEndpointShim.
func AsSessionShim(shim ProviderEndpointShim) SessionEndpointShim {
	if shim == nil {
		return NoopShim{}
	}
	if sessionShim, ok := shim.(SessionEndpointShim); ok {
		return sessionShim
	}
	return providerShimAdapter{shim: shim}
}

type providerShimAdapter struct {
	shim ProviderEndpointShim
}

func (a providerShimAdapter) Wrap(ctx context.Context, providerType, wireAPI, baseURL string) (string, func(), error) {
	return a.shim.Wrap(ctx, providerType, wireAPI, baseURL)
}

func (a providerShimAdapter) WrapSession(ctx context.Context, opts WrapOptions) (*WrappedEndpoint, error) {
	wrapped, cleanup, err := a.shim.Wrap(ctx, opts.ProviderType, opts.WireAPI, opts.BaseURL)
	if err != nil {
		return nil, err
	}
	return &WrappedEndpoint{BaseURL: wrapped, ChildEnv: opts.ChildEnv, release: cleanup}, nil
}

// WrappedEndpoint is the result of wrapping a provider endpoint.
type WrappedEndpoint struct {
	BaseURL  string
	ChildEnv []string

	closeOnce sync.Once
	cancel    context.CancelFunc
	server    *http.Server
	tracker   *trackedHandler
	transport *http.Transport
	done      chan struct{}
	release   func()
}

// Close shuts the loopback proxy down. It is safe to call multiple times.
func (e *WrappedEndpoint) Close() error {
	if e == nil {
		return nil
	}
	e.closeOnce.Do(func() {
		if e.tracker != nil {
			e.tracker.markClosing()
		}
		if e.cancel != nil {
			e.cancel()
		}
		if e.server != nil {
			_ = e.server.Close()
		}
		if e.done != nil {
			<-e.done
		}
		if e.tracker != nil {
			e.tracker.wait()
		}
		if e.transport != nil {
			e.transport.CloseIdleConnections()
		}
		if e.release != nil {
			e.release()
		}
	})
	return nil
}

// NoopShim leaves every endpoint untouched.
type NoopShim struct{}

// Wrap returns the original endpoint and a no-op cleanup.
func (NoopShim) Wrap(_ context.Context, _, _, baseURL string) (string, func(), error) {
	return baseURL, func() {}, nil
}

// WrapSession returns an untouched endpoint with the caller's child environment preserved.
func (NoopShim) WrapSession(_ context.Context, opts WrapOptions) (*WrappedEndpoint, error) {
	return &WrappedEndpoint{BaseURL: opts.BaseURL, ChildEnv: opts.ChildEnv}, nil
}

// Shim is the default loopback BYOK thinking-proxy implementation.
type Shim struct {
	mu     sync.Mutex
	caches map[string]*sharedSessionCache
}

type sharedSessionCache struct {
	cache *sessionCache
	refs  int
}

// NewShim constructs a Shim with an empty ref-counted cache registry.
func NewShim() *Shim {
	return &Shim{caches: make(map[string]*sharedSessionCache)}
}

// New is an alias for NewShim.
func New() *Shim { return NewShim() }

// Noop returns a ProviderEndpointShim that never activates.
func Noop() ProviderEndpointShim { return NoopShim{} }

// Wrap implements the minimal ProviderEndpointShim interface.
func (s *Shim) Wrap(ctx context.Context, providerType, wireAPI, baseURL string) (string, func(), error) {
	ep, err := s.WrapSession(ctx, WrapOptions{
		ProviderType: providerType,
		WireAPI:      wireAPI,
		BaseURL:      baseURL,
	})
	if err != nil {
		return "", nil, err
	}
	return ep.BaseURL, func() { _ = ep.Close() }, nil
}

// WrapSession binds a loopback reverse proxy for eligible BYOK endpoints.
func (s *Shim) WrapSession(ctx context.Context, opts WrapOptions) (*WrappedEndpoint, error) {
	providerType := strings.ToLower(strings.TrimSpace(opts.ProviderType))
	wireAPI := strings.ToLower(strings.TrimSpace(opts.WireAPI))
	transportName := strings.ToLower(strings.TrimSpace(opts.Transport))
	baseURLRaw := strings.TrimSpace(opts.BaseURL)
	upstream, ok := parseActiveUpstream(providerType, wireAPI, transportName, baseURLRaw)
	if !ok {
		return &WrappedEndpoint{BaseURL: opts.BaseURL, ChildEnv: opts.ChildEnv}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	proxyEnv := resolveProxyEnv(os.Environ(), opts.HarnessEnv)
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, shimLoopbackListenNet, shimLoopbackAddress)
	if err != nil {
		return nil, fmt.Errorf("thinkingproxy: listen loopback: %w", err)
	}
	if err := ctx.Err(); err != nil {
		_ = listener.Close()
		return nil, err
	}

	token := randomHex(shimTokenByteCount)
	basePath := normalizeUpstreamPath(upstream.EscapedPath())
	cache, releaseCache := s.acquireCache(opts)
	transport := newUpstreamTransport(proxyEnv)
	proxyHandler := &proxyServer{
		token:               token,
		upstreamPath:        normalizeUpstreamPath(upstream.Path),
		upstreamEscapedPath: basePath,
		upstreamURL:         upstream,
		proxyEnv:            proxyEnv,
		cache:               cache,
		transport:           transport,
		onUpstreamError:     opts.OnUpstreamError,
		scrubWarning:        opts.ScrubWarning,
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}

	tracker := &trackedHandler{next: proxyHandler}
	// The proxy outlives the unary OpenSession RPC. Setup above still observes the
	// caller context; once installed, only WrappedEndpoint.Close shuts the endpoint down.
	baseCtx, cancel := context.WithCancel(context.Background())
	server := &http.Server{
		Handler:           tracker,
		ReadHeaderTimeout: proxyReadHeaderLimit,
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
	}
	done := make(chan struct{})
	ep := &WrappedEndpoint{
		BaseURL:   wrappedBaseURL(listener, token, basePath),
		ChildEnv:  adjustChildEnvNoProxy(opts.ChildEnv),
		cancel:    cancel,
		server:    server,
		tracker:   tracker,
		transport: transport,
		done:      done,
		release:   releaseCache,
	}
	go serveLoopback(server, listener, done)
	go watchContext(baseCtx, done, ep)
	return ep, nil
}

type trackedHandler struct {
	next    http.Handler
	mu      sync.Mutex
	closing bool
	wg      sync.WaitGroup
}

func (h *trackedHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	if h.closing {
		h.mu.Unlock()
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	h.wg.Add(1)
	h.mu.Unlock()
	defer h.wg.Done()
	h.next.ServeHTTP(w, r)
}

func (h *trackedHandler) markClosing() {
	h.mu.Lock()
	h.closing = true
	h.mu.Unlock()
}

func (h *trackedHandler) wait() {
	h.wg.Wait()
}

func serveLoopback(server *http.Server, listener net.Listener, done chan struct{}) {
	defer close(done)
	err := server.Serve(listener)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		_ = listener.Close()
	}
}

func watchContext(ctx context.Context, done <-chan struct{}, ep *WrappedEndpoint) {
	select {
	case <-ctx.Done():
		_ = ep.Close()
	case <-done:
	}
}

func parseActiveUpstream(providerType, wireAPI, transportName, baseURL string) (*url.URL, bool) {
	if transportName == "websockets" || baseURL == "" {
		return nil, false
	}
	switch providerType {
	case "openai":
		if wireAPI != "responses" {
			return nil, false
		}
	case "anthropic":
		if wireAPI != "" && wireAPI != "messages" {
			return nil, false
		}
	default:
		return nil, false
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" {
		return nil, false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, false
	}
	return parsed, true
}

func normalizeUpstreamPath(path string) string {
	trimmed := strings.TrimRight(path, "/")
	if trimmed == "." {
		return ""
	}
	return trimmed
}

func wrappedBaseURL(listener net.Listener, token, basePath string) string {
	port := 0
	if tcpAddr, ok := listener.Addr().(*net.TCPAddr); ok {
		port = tcpAddr.Port
	}
	return "http://127.0.0.1:" + strconv.Itoa(port) + shimPathPrefix + token + basePath
}

func newUpstreamTransport(env proxyEnv) *http.Transport {
	dialer := &net.Dialer{Timeout: proxyDialTimeout, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		TLSHandshakeTimeout: proxyDialTimeout,
		DisableCompression:  true,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        16,
		IdleConnTimeout:     30 * time.Second,
	}
	if env.socketPath != "" {
		transport.Proxy = nil
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", env.socketPath)
		}
		return transport
	}
	transport.Proxy = env.proxyFor
	transport.DialContext = dialer.DialContext
	return transport
}

func (s *Shim) acquireCache(opts WrapOptions) (*sessionCache, func()) {
	sessionID := strings.TrimSpace(opts.SessionID)
	storeDir := strings.TrimSpace(opts.SessionStoreDirectory)
	if sessionID == "" {
		return newSessionCache(storeDir, ""), func() {}
	}
	if s == nil {
		return newSessionCache(storeDir, sessionID), func() {}
	}
	key := storeDir + "\x00" + sessionID
	s.mu.Lock()
	shared := s.caches[key]
	if shared == nil {
		shared = &sharedSessionCache{cache: newSessionCache(storeDir, sessionID)}
		s.caches[key] = shared
	}
	shared.refs++
	s.mu.Unlock()

	var once sync.Once
	return shared.cache, func() {
		once.Do(func() {
			s.mu.Lock()
			shared.refs--
			if shared.refs <= 0 {
				delete(s.caches, key)
			}
			s.mu.Unlock()
		})
	}
}

func constantTimeTokenEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
