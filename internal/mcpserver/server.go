package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/session"
)

const (
	// Version is the MCP server version announced during initialize.
	Version = "1.0.0"
	// defaultSessionIdleTimeout bounds how long an idle Streamable HTTP session is retained.
	defaultSessionIdleTimeout = 30 * time.Minute
	// MCPEndpointPath is the public Streamable HTTP mount point.
	MCPEndpointPath = "/mcp"
	// sessionIDHeader carries the SDK session identifier. The SDK keeps the constant
	// unexported, so the wire name is mirrored here to track session lifetime at the HTTP
	// boundary, where initialize responses and DELETE requests are observable.
	sessionIDHeader = "Mcp-Session-Id"
)

// Config configures the MCP Streamable HTTP surface.
type Config struct {
	// Service is the read-only control-plane port. It is required.
	Service Service
	// BlobStore serves artifact payloads. A nil store makes the artifact resource report the
	// content as unavailable instead of failing the whole surface.
	BlobStore blob.Store
	// SessionTimeout bounds how long an idle session is retained, defaulting to 30 minutes. The
	// same value is handed to the SDK transport and used to reap registry entries the SDK closed
	// on idle timeout, so the registry cannot retain dead sessions forever.
	SessionTimeout time.Duration
	// Events supplies the SEP-3415 ingestor. A nil value builds an isolated in-process ingestor so
	// the MCP surface is always functional, even in single-node and unit-test wiring.
	Events *EventIngestor
	// Webhooks supplies a pre-built SEP-3415 webhook dispatcher. A nil value builds one over Events
	// using the policy fields below.
	Webhooks *MCPWebhookDispatcher
	// DevMode allows plaintext callback URLs and loopback callback targets.
	DevMode bool
	// AllowInsecureWebhooks opts a non-dev server into plaintext callback URLs. Loopback stays
	// blocked outside DevMode regardless of this flag.
	AllowInsecureWebhooks bool
	// BlockedLocalPorts is evaluated at dial time and reports control-plane ports that a loopback
	// callback must never reach (Dapr sidecar gRPC/HTTP). It may be nil.
	BlockedLocalPorts func() []int
	// StreamHeartbeatTickOverride overrides the internal SSE heartbeat ticker cadence while
	// preserving the negotiated SEP-3415 heartbeatMs wire contract. Zero uses heartbeatMs.
	StreamHeartbeatTickOverride time.Duration
}

// Handler serves the MCP Streamable HTTP endpoint mounted at /mcp.
//
// The handler tracks sessions and their in-flight HTTP requests for two reasons:
//   - the SDK exposes no handler-level Close, and a live standalone SSE stream must not outlive
//     the listener that created it, so shutdown cancels the request context that drives the stream;
//   - the SDK creates a stateful session at initialize but only the initialized notification
//     reaches the server callbacks, so a handshake in flight would otherwise be invisible to
//     shutdown and a DELETE- or timeout-closed session would be retained forever.
type Handler struct {
	svc   Service
	blobs blob.Store

	httpHandler           *mcp.StreamableHTTPHandler
	sessionTimeout        time.Duration
	heartbeatTickOverride time.Duration

	events   *EventIngestor
	webhooks *MCPWebhookDispatcher

	mu       sync.Mutex
	closed   bool
	requests uint64
	sessions map[string]*sessionRecord
	// streams tracks open SEP-3415 SSE subscriptions so shutdown can write their final result and
	// close them deterministically instead of relying on the HTTP client to disconnect.
	streams map[eventStreamKey]*eventStream

	stopReaper chan struct{}
	reaperDone chan struct{}
}

// sessionRecord is the shutdown bookkeeping for one MCP session.
type sessionRecord struct {
	session   *mcp.ServerSession
	principal string
	client    string
	lastSeen  time.Time
	// cancels holds one context.CancelFunc per in-flight Streamable HTTP request bound to this
	// session. Cancelling them is what actually terminates an open SSE stream.
	cancels map[uint64]context.CancelFunc
}

// SessionInfo describes the authenticated identity recorded for an MCP session.
type SessionInfo struct {
	Principal string
	Client    string
}

// New builds the MCP handler and registers the read-only resource and tool surface.
func New(cfg Config) (*Handler, error) {
	if cfg.Service == nil {
		return nil, errors.New("mcpserver: service is required")
	}
	timeout := cfg.SessionTimeout
	if timeout <= 0 {
		timeout = defaultSessionIdleTimeout
	}
	events := cfg.Events
	if events == nil {
		events = NewEventIngestor(EventIngestorOptions{})
	}
	webhooks := cfg.Webhooks
	if webhooks == nil {
		webhooks = NewMCPWebhookDispatcher(MCPWebhookDispatcherOptions{
			Ingestor:              events,
			DevMode:               cfg.DevMode,
			AllowInsecureWebhooks: cfg.AllowInsecureWebhooks,
			BlockedLocalPorts:     cfg.BlockedLocalPorts,
		})
	}
	h := &Handler{
		svc:                   cfg.Service,
		blobs:                 cfg.BlobStore,
		events:                events,
		webhooks:              webhooks,
		sessionTimeout:        timeout,
		heartbeatTickOverride: cfg.StreamHeartbeatTickOverride,
		sessions:              make(map[string]*sessionRecord),
		streams:               make(map[eventStreamKey]*eventStream),
		stopReaper:            make(chan struct{}),
		reaperDone:            make(chan struct{}),
	}

	server := mcp.NewServer(&mcp.Implementation{
		Name:    ServerName,
		Title:   "sofa control plane",
		Version: Version,
	}, &mcp.ServerOptions{
		Instructions: "Control plane for sofaware factory runs. Sensitive values are always masked, " +
			"artifact HTML is never returned, and sensitive variables are never writable. Write tools " +
			"return JSON-RPC -32024 when a capability ceiling is crossed and -32025 when an opt-in fuse trips.",
		InitializedHandler: h.onInitialized,
		Capabilities: &mcp.ServerCapabilities{
			// SEP-3415 is negotiated as an extension; Experimental mirrors the same settings for
			// older clients that only understand the legacy field.
			Extensions:   map[string]any{EventsExtension: eventsExtensionSettings()},
			Experimental: map[string]any{EventsExtension: eventsExtensionSettings()},
		},
	})

	registerResources(server, h)
	registerReadTools(server, h)
	registerWriteTools(server, h)
	registerSidecarTools(server, h)
	server.AddReceivingMiddleware(protocolErrorMiddleware)

	h.httpHandler = mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{SessionTimeout: timeout},
	)
	go h.reapIdleSessions()
	return h, nil
}

// Webhooks exposes the SEP-3415 webhook dispatcher so the CLI can drain it in the Stage 3 shutdown
// step. Handler.Close intentionally leaves it running for that step (FR-017).
func (h *Handler) Webhooks() *MCPWebhookDispatcher {
	if h == nil {
		return nil
	}
	return h.webhooks
}

// reapIdleSessions drops registry entries for sessions the transport closed on idle timeout. The
// SDK offers no session enumeration, so the registry mirrors the transport's own timeout: a session
// that has seen no request for a full timeout window is dead server-side too. Sessions with an
// in-flight request (for instance an open SSE stream) are always kept.
func (h *Handler) reapIdleSessions() {
	defer close(h.reaperDone)
	interval := h.sessionTimeout / 4
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-h.stopReaper:
			return
		case <-ticker.C:
			h.reapIdleSessionsOnce(time.Now())
		}
	}
}

// reapIdleSessionsOnce evicts every idle registry entry relative to now. It is split from the
// ticker loop so a test can drive exactly one pass at an explicit instant instead of racing the
// wall clock: the eviction predicate is what matters, not how the ticker woke it up.
func (h *Handler) reapIdleSessionsOnce(now time.Time) {
	cutoff := now.Add(-h.sessionTimeout)
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, record := range h.sessions {
		if record == nil || len(record.cancels) > 0 {
			continue
		}
		if record.lastSeen.Before(cutoff) {
			delete(h.sessions, id)
		}
	}
}

// onInitialized enriches the session registered at the HTTP boundary with the SDK session handle
// and the client identity.
func (h *Handler) onInitialized(ctx context.Context, req *mcp.InitializedRequest) {
	if req == nil || req.Session == nil {
		return
	}
	id := req.Session.ID()
	if id == "" {
		return
	}
	client := ""
	if params := req.Session.InitializeParams(); params != nil && params.ClientInfo != nil {
		client = session.SanitizeClientName(params.ClientInfo.Name)
	}
	principal := PrincipalFromContext(ctx)
	closed := h.enrichInitializedSession(id, req.Session, principal, client)
	if closed {
		_ = req.Session.Close()
	}
}

// enrichInitializedSession updates the session that registerSession created at the HTTP boundary.
// The SDK dispatches notifications/initialized asynchronously, so the notification can arrive after
// the client already terminated the session with DELETE or the idle reaper evicted it; a missing
// record must stay missing rather than resurrecting the dead session. It reports whether the handler
// is shutting down so the caller can close the SDK session.
func (h *Handler) enrichInitializedSession(id string, sdkSession *mcp.ServerSession, principal, client string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	record, ok := h.sessions[id]
	if !ok {
		return h.closed
	}
	closed := h.closed
	if closed {
		delete(h.sessions, id)
	}
	record.session = sdkSession
	record.lastSeen = time.Now()
	if principal != "" {
		record.principal = principal
	}
	if client != "" {
		record.client = client
	}
	return closed
}

// ServeHTTP serves the Streamable HTTP transport, tracking session lifetime and refusing traffic
// once shutdown started.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.isClosed() {
		writeJSONError(w, http.StatusServiceUnavailable, "mcp server is shutting down")
		return
	}
	if h.handleEventsRequest(w, r) {
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// A request that already carries a session id participates in that session's lifetime: this
	// covers the standalone SSE GET stream, follow-up POSTs and DELETE. Requests without one
	// (the initialize POST) are registered once the response reveals the new session id.
	reqSessionID := r.Header.Get(sessionIDHeader)
	if reqSessionID != "" {
		if reqID, ok := h.trackRequest(reqSessionID, cancel); ok {
			defer h.releaseRequest(reqSessionID, reqID)
		}
	}

	capture := &sessionCapture{ResponseWriter: w}
	if reqSessionID == "" {
		// Publish the session as soon as the transport stamps its id on the response. The transport
		// sets Mcp-Session-Id before writing the header, so this happens-before the client can read
		// the id: no client ever observes a session it cannot address, and a follow-up request can
		// never slip in before the session is tracked. Registration must not be repeated after the
		// transport returns: a fast client can DELETE the session as soon as it reads the response,
		// and a post-response write would resurrect the deleted record.
		capture.onSession = func(id string) { h.registerSession(id, PrincipalFromContext(ctx)) }
	}
	h.httpHandler.ServeHTTP(capture, r.WithContext(ctx))

	_, status := capture.result()
	// The transport answers DELETE with 204 and no session header, so the terminated id only exists
	// on the request.
	if r.Method == http.MethodDelete {
		if reqSessionID != "" && status >= 200 && status < 300 {
			h.dropSession(reqSessionID)
		}
	}
}

// trackRequest registers an in-flight request against a session. It reports false when the
// session is unknown or the handler is already shutting down.
func (h *Handler) trackRequest(sessionID string, cancel context.CancelFunc) (uint64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	record, ok := h.sessions[sessionID]
	if !ok || h.closed {
		return 0, false
	}
	h.requests++
	reqID := h.requests
	record.cancels[reqID] = cancel
	record.lastSeen = time.Now()
	return reqID, true
}

// releaseRequest forgets an in-flight request once it completed.
func (h *Handler) releaseRequest(sessionID string, reqID uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if record, ok := h.sessions[sessionID]; ok {
		delete(record.cancels, reqID)
		record.lastSeen = time.Now()
	}
}

// registerSession records a session observed at the HTTP boundary. It runs before the initialized
// notification, so a handshake in flight is already visible to shutdown.
func (h *Handler) registerSession(sessionID, principal string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	record, ok := h.sessions[sessionID]
	if !ok {
		record = &sessionRecord{cancels: make(map[uint64]context.CancelFunc)}
		h.sessions[sessionID] = record
	}
	record.lastSeen = time.Now()
	if principal != "" {
		record.principal = principal
	}
}

// dropSession forgets a session the client deleted and cancels its remaining requests.
func (h *Handler) dropSession(sessionID string) {
	h.mu.Lock()
	record, ok := h.sessions[sessionID]
	delete(h.sessions, sessionID)
	h.mu.Unlock()
	if !ok {
		return
	}
	for _, cancel := range record.cancels {
		cancel()
	}
}

// sessionCapture records the status code and the session id the SDK wrote on the response.
type sessionCapture struct {
	http.ResponseWriter
	sessionID string
	status    int
	// onSession publishes a freshly minted session id to the registry before the response header
	// reaches the client. published guards against firing it twice.
	onSession func(string)
	published bool
}

func (c *sessionCapture) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
	c.publish()
	c.ResponseWriter.WriteHeader(status)
}

func (c *sessionCapture) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	c.publish()
	return c.ResponseWriter.Write(p)
}

// publish fires onSession the first time a session id is visible on the response. It must run
// before the header is handed to the underlying writer so the registry entry precedes the client's
// first opportunity to read the id.
func (c *sessionCapture) publish() {
	c.logSessionID()
	if c.published || c.sessionID == "" || c.onSession == nil {
		return
	}
	c.published = true
	c.onSession(c.sessionID)
}

func (c *sessionCapture) logSessionID() {
	if c.sessionID == "" {
		if id := c.Header().Get(sessionIDHeader); id != "" {
			c.sessionID = id
		}
	}
}

// Unwrap exposes the underlying writer to http.ResponseController so SSE flushing keeps working.
func (c *sessionCapture) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *sessionCapture) result() (string, int) {
	c.logSessionID()
	return c.sessionID, c.status
}

func (h *Handler) isClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

// Close terminates every live MCP session. It is safe to call repeatedly.
//
// In-flight requests are cancelled first: cancelling the ServeHTTP context is what ends an open
// standalone SSE stream, since the SDK only unblocks the stream when the request context is done.
func (h *Handler) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	// Public admission, live MCP sessions and event streams end here, but SEP-3415 webhook delivery
	// deliberately survives: the ordered CLI shutdown drains it in stage 3, after the public API and
	// before the Dapr sidecar goes away (FR-017). Draining it here would move the real drain into
	// stage 1 and leave stage 3 reporting a short-circuit instead of the actual result.
	sessions := h.sessions
	h.sessions = nil
	streams := h.streams
	h.streams = nil
	h.mu.Unlock()

	// Event streams first: each one writes its final StreamEventsResult before exiting, and the
	// bounded wait keeps Server.StopPublic well under its 100ms drain budget.
	streamCancels := make([]context.CancelFunc, 0, len(streams))
	streamDones := make([]chan struct{}, 0, len(streams))
	for _, stream := range streams {
		if stream == nil {
			continue
		}
		stream.endReason("server_shutdown")
		streamCancels = append(streamCancels, stream.cancel)
		streamDones = append(streamDones, stream.done)
	}
	for _, cancel := range streamCancels {
		cancel()
	}
	deadline := time.Now().Add(streamDrainTimeout)
	for _, done := range streamDones {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		select {
		case <-done:
		case <-time.After(remaining):
		}
	}

	close(h.stopReaper)
	<-h.reaperDone

	var (
		errs    []error
		cancels []context.CancelFunc
		handles []*mcp.ServerSession
		orphans []string
	)
	for id, record := range sessions {
		if record == nil {
			continue
		}
		if record.session != nil {
			handles = append(handles, record.session)
		} else {
			// A session that finished initialize but never sent the initialized notification has no
			// SDK handle here, only the transport-side session the SDK created. Clearing the registry
			// would leave that session alive inside the SDK, so it is torn down through the transport.
			orphans = append(orphans, id)
		}
		for _, cancel := range record.cancels {
			cancels = append(cancels, cancel)
		}
	}
	for _, cancel := range cancels {
		cancel()
	}
	for _, handle := range handles {
		if err := handle.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, err)
		}
	}
	for _, id := range orphans {
		if err := h.terminateSession(id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// terminateSession releases a transport-side session that never reached the initialized
// notification. It drives the transport's own DELETE path — the exact request a client uses to
// close a session — because the SDK neither exposes its session table nor accepts a close by id.
// The wrapped handler is addressed directly so the shutting-down shim in ServeHTTP does not
// turn the teardown into a 503.
func (h *Handler) terminateSession(sessionID string) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodDelete, MCPEndpointPath, nil)
	if err != nil {
		return err
	}
	req.Header.Set(sessionIDHeader, sessionID)
	h.httpHandler.ServeHTTP(&discardResponseWriter{header: make(http.Header)}, req)
	return nil
}

// discardResponseWriter absorbs the transport's reply to a synthetic session teardown.
type discardResponseWriter struct {
	header http.Header
	status int
}

func (w *discardResponseWriter) Header() http.Header { return w.header }

func (w *discardResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return len(p), nil
}

func (w *discardResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

// SessionCount reports how many MCP sessions are currently tracked. It exists for tests and
// observability; callers must not depend on the exact value.
func (h *Handler) SessionCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.sessions)
}

// ActiveEventStreams reports how many SEP-3415 SSE subscriptions are currently admitted. It exists
// for tests and observability: a cancelled, disconnected or drained stream must leave this set.
func (h *Handler) ActiveEventStreams() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.streams)
}

// SessionInfo reports the identity recorded for a session. It exists for observability and
// regression tests that assert no raw credential ever reaches the session registry.
func (h *Handler) SessionInfo(sessionID string) (SessionInfo, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	record, ok := h.sessions[sessionID]
	if !ok {
		return SessionInfo{}, false
	}
	return SessionInfo{Principal: record.principal, Client: record.client}, true
}

// ---------------------------------------------------------------- principal propagation

type principalContextKey struct{}

// WithPrincipal annotates ctx with the authenticated MCP principal.
func WithPrincipal(ctx context.Context, principal string) context.Context {
	if principal == "" {
		return ctx
	}
	return context.WithValue(ctx, principalContextKey{}, principal)
}

// PrincipalFromContext returns the principal recorded for ctx, or "" when unauthenticated.
func PrincipalFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(principalContextKey{}).(string); ok {
		return v
	}
	return ""
}

// TokenPrincipal derives the stable, non-secret principal recorded for a bearer token.
//
// The raw credential never leaves this function: the principal is the first 16 hex characters of
// the token's SHA-256 digest, so a leaked principal or session record cannot be replayed as an
// API token and shorter-than-16-byte tokens are not disclosed in full.
func TokenPrincipal(token string) string {
	sum := sha256.Sum256([]byte(token))
	return TokenPrincipalPrefix + hex.EncodeToString(sum[:])[:16]
}

// ---------------------------------------------------------------- shared helpers

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": msg})
}

// jsonText renders a projection as compact JSON for a resource payload.
func jsonText(payload any) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("mcpserver: encode payload: %w", err)
	}
	return string(raw), nil
}

// requireService guards a read against a handler that was built without a control-plane port.
func (h *Handler) requireService() error {
	if h.svc == nil {
		return errors.New("mcpserver: control plane service is unavailable")
	}
	return nil
}
