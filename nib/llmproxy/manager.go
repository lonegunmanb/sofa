package llmproxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const (
	virtualTokenBytes       = 32
	maxUnixSocketPathBytes  = 100
	defaultReadHeaderWindow = 10 * time.Second
)

var (
	errAttemptRevoked    = errors.New("llmproxy: attempt revoked")
	errSecretUnavailable = errors.New("llmproxy: secret unavailable")
)

// Manager owns the per-Attempt socket gateways and their virtual tokens.
type Manager struct {
	resolver   secrets.SecretResolver
	upstreams  []normalizedUpstream
	socketRoot string

	mu       sync.Mutex
	attempts map[*Attempt]struct{}
	byTask   map[string]*Attempt
	closed   bool
}

// Attempt is the isolated UDS listener and ephemeral token of one task Attempt.
type Attempt struct {
	id         string
	taskKey    string
	owner      model.OwnerRef
	refs       []model.SecretRef
	resolver   secrets.SecretResolver
	upstreams  []*resolvedUpstream
	byHost     map[string]*resolvedUpstream
	socketPath string
	socketDir  string
	listener   net.Listener
	server     *http.Server
	serveDone  chan struct{}
	closeOnce  sync.Once
	closeErr   error
	serveErr   error
	onClose    func(*Attempt)

	mu           sync.Mutex
	tokenBytes   []byte
	tokenDigest  [sha256.Size]byte
	virtualToken string
	revoked      atomic.Bool

	secretsMu     sync.Mutex
	resolved      *secrets.ResolvedSecrets
	values        map[string]string
	resolvedDone  bool
	activeSecrets int
	clearPending  bool
}

type resolvedUpstream struct {
	normalized normalizedUpstream
	client     *http.Client
	transport  *http.Transport
}

// NewManager validates the allowlist and constructs a Manager.
func NewManager(cfg Config) (*Manager, error) {
	if cfg.Resolver == nil {
		return nil, errors.New("llmproxy: secret resolver is required")
	}
	if len(cfg.Upstreams) == 0 {
		return nil, errors.New("llmproxy: at least one allowlisted upstream is required")
	}
	normalized := make([]normalizedUpstream, 0, len(cfg.Upstreams))
	seen := make(map[string]struct{}, len(cfg.Upstreams))
	for _, upstream := range cfg.Upstreams {
		item, err := normalizeUpstream(upstream)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seen[item.host]; duplicate {
			return nil, fmt.Errorf("llmproxy: duplicate upstream host %q", item.host)
		}
		seen[item.host] = struct{}{}
		normalized = append(normalized, item)
	}
	root, err := normalizeSocketRoot(cfg.SocketRoot)
	if err != nil {
		return nil, err
	}
	return &Manager{
		resolver:   cfg.Resolver,
		upstreams:  normalized,
		socketRoot: root,
		attempts:   make(map[*Attempt]struct{}),
		byTask:     make(map[string]*Attempt),
	}, nil
}

func normalizeSocketRoot(root string) (string, error) {
	if root == "" {
		return os.TempDir(), nil
	}
	if strings.TrimSpace(root) != root || containsControl(root) {
		return "", errors.New("llmproxy: socket root must not contain whitespace or control characters")
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("llmproxy: resolve socket root: %w", err)
	}
	return filepath.Clean(absolute), nil
}

// PrepareAttempt validates the request and starts an isolated UDS listener
// without publishing it into the manager's task-key ownership index. Callers
// publish only after confirming the owning reservation is still current.
func (m *Manager) PrepareAttempt(ctx context.Context, req AttemptRequest) (*Attempt, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := m.ensureOpen(); err != nil {
		return nil, err
	}
	if err := validateAttemptRequest(req); err != nil {
		return nil, err
	}
	upstreams, byHost, err := m.effectiveUpstreams(req.Upstreams)
	if err != nil {
		return nil, err
	}
	tokenBytes, virtualToken, digest, err := generateVirtualToken()
	if err != nil {
		return nil, err
	}
	dir, socketPath, listener, err := m.createListener(ctx)
	if err != nil {
		return nil, err
	}
	attempt := newAttempt(req, m.resolver, upstreams, byHost, dir, socketPath, listener, tokenBytes, virtualToken, digest)
	go attempt.serve()
	return attempt, nil
}

// PublishAttempt publishes a prepared attempt under its task key. It performs
// only in-memory bookkeeping and returns any replaced gateway so the caller can
// revoke it outside its own locks.
func (m *Manager) PublishAttempt(attempt *Attempt) (*Attempt, error) {
	if attempt == nil {
		return nil, errors.New("llmproxy: attempt is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("llmproxy: manager is closed")
	}
	var previous *Attempt
	if attempt.taskKey != "" {
		if existing := m.byTask[attempt.taskKey]; existing != nil && existing != attempt {
			previous = existing
		}
		m.byTask[attempt.taskKey] = attempt
	}
	m.attempts[attempt] = struct{}{}
	attempt.onClose = m.removeAttempt
	return previous, nil
}

// StartAttempt starts and immediately publishes one isolated UDS gateway for
// the supplied request.
func (m *Manager) StartAttempt(ctx context.Context, req AttemptRequest) (*Attempt, error) {
	attempt, err := m.PrepareAttempt(ctx, req)
	if err != nil {
		return nil, err
	}
	previous, err := m.PublishAttempt(attempt)
	if err != nil {
		_ = attempt.Close()
		return nil, err
	}
	if previous != nil {
		_ = previous.Revoke()
	}
	return attempt, nil
}

func validateAttemptRequest(req AttemptRequest) error {
	if err := req.Owner.Validate(); err != nil {
		return fmt.Errorf("llmproxy: invalid owner: %w", err)
	}
	seen := make(map[string]struct{}, len(req.SecretRefs))
	for _, ref := range req.SecretRefs {
		if ref.Scope != model.SecretScopeLLMProxy {
			return fmt.Errorf("llmproxy: secret ref %q scope %q is not authorized for llm_proxy", ref.Name, ref.Scope)
		}
		if err := ref.Validate(); err != nil {
			return fmt.Errorf("llmproxy: invalid secret ref %q: %w", ref.Name, err)
		}
		if _, duplicate := seen[ref.Name]; duplicate {
			return fmt.Errorf("llmproxy: duplicate secret ref name %q", ref.Name)
		}
		seen[ref.Name] = struct{}{}
	}
	return nil
}

func (m *Manager) ensureOpen() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("llmproxy: manager is closed")
	}
	return nil
}

func (m *Manager) effectiveUpstreams(extra []Upstream) ([]*resolvedUpstream, map[string]*resolvedUpstream, error) {
	order := make([]normalizedUpstream, len(m.upstreams))
	copy(order, m.upstreams)
	indexByHost := make(map[string]int, len(order))
	for index, item := range order {
		indexByHost[item.host] = index
	}
	extraSeen := make(map[string]struct{}, len(extra))
	for _, upstream := range extra {
		item, err := normalizeUpstream(upstream)
		if err != nil {
			return nil, nil, err
		}
		if _, duplicate := extraSeen[item.host]; duplicate {
			return nil, nil, fmt.Errorf("llmproxy: duplicate attempt upstream host %q", item.host)
		}
		extraSeen[item.host] = struct{}{}
		if index, exists := indexByHost[item.host]; exists {
			order[index] = item
			continue
		}
		indexByHost[item.host] = len(order)
		order = append(order, item)
	}
	resolved := make([]*resolvedUpstream, 0, len(order))
	byHost := make(map[string]*resolvedUpstream, len(order))
	for _, item := range order {
		client, transport := newUpstreamClient(item.upstream.AllowPrivate)
		entry := &resolvedUpstream{normalized: item, client: client, transport: transport}
		resolved = append(resolved, entry)
		byHost[item.host] = entry
	}
	return resolved, byHost, nil
}

func generateVirtualToken() ([]byte, string, [sha256.Size]byte, error) {
	raw := make([]byte, virtualTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", [sha256.Size]byte{}, fmt.Errorf("llmproxy: generate virtual token: %w", err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	digest := sha256.Sum256([]byte(encoded))
	return raw, encoded, digest, nil
}

func (m *Manager) createListener(ctx context.Context) (string, string, net.Listener, error) {
	dir, socketPath, err := m.makeSocketDir(m.socketRoot)
	if err != nil {
		return "", "", nil, err
	}
	if len(socketPath) > maxUnixSocketPathBytes {
		_ = os.RemoveAll(dir)
		dir, socketPath, err = m.makeSocketDir(os.TempDir())
		if err != nil {
			return "", "", nil, err
		}
	}
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "unix", socketPath)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", nil, fmt.Errorf("llmproxy: listen on unix socket: %w", err)
	}
	//nolint:gosec // G302: Unix socket needs group access for the container-side proxy bridge
	if err := os.Chmod(socketPath, 0o660); err != nil {
		_ = listener.Close()
		_ = os.RemoveAll(dir)
		return "", "", nil, fmt.Errorf("llmproxy: chmod unix socket: %w", err)
	}
	return dir, socketPath, listener, nil
}

func (m *Manager) makeSocketDir(root string) (string, string, error) {
	dir, err := os.MkdirTemp(root, "l-")
	if err != nil {
		return "", "", fmt.Errorf("llmproxy: create socket directory: %w", err)
	}
	//nolint:gosec // G302: directory requires owner execute bit for traversal
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", fmt.Errorf("llmproxy: chmod socket directory: %w", err)
	}
	return dir, filepath.Join(dir, "p.sock"), nil
}

func newAttempt(
	req AttemptRequest,
	resolver secrets.SecretResolver,
	upstreams []*resolvedUpstream,
	byHost map[string]*resolvedUpstream,
	dir, socketPath string,
	listener net.Listener,
	tokenBytes []byte,
	virtualToken string,
	digest [sha256.Size]byte,
) *Attempt {
	refs := append([]model.SecretRef(nil), req.SecretRefs...)
	attempt := &Attempt{
		id:           req.AttemptID,
		taskKey:      req.TaskKey,
		owner:        req.Owner,
		refs:         refs,
		resolver:     resolver,
		upstreams:    upstreams,
		byHost:       byHost,
		socketPath:   socketPath,
		socketDir:    dir,
		listener:     listener,
		serveDone:    make(chan struct{}),
		tokenBytes:   tokenBytes,
		tokenDigest:  digest,
		virtualToken: virtualToken,
	}
	attempt.server = &http.Server{
		Handler:           attempt,
		ReadHeaderTimeout: defaultReadHeaderWindow,
	}
	return attempt
}

func (m *Manager) removeAttempt(attempt *Attempt) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.attempts, attempt)
	if attempt.taskKey != "" && m.byTask[attempt.taskKey] == attempt {
		delete(m.byTask, attempt.taskKey)
	}
}

// Close revokes and tears down every Attempt owned by the Manager.
func (m *Manager) Close() error {
	m.mu.Lock()
	m.closed = true
	attempts := make([]*Attempt, 0, len(m.attempts))
	for attempt := range m.attempts {
		attempts = append(attempts, attempt)
	}
	m.mu.Unlock()
	var closeErr error
	for _, attempt := range attempts {
		closeErr = errors.Join(closeErr, attempt.Close())
	}
	return closeErr
}

// CloseAllAttempts immediately revokes and closes every active Attempt while keeping the Manager
// open for future work after resume. Emergency stop uses this to sever every LLM proxy connection.
func (m *Manager) CloseAllAttempts() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	attempts := make([]*Attempt, 0, len(m.attempts))
	for attempt := range m.attempts {
		attempts = append(attempts, attempt)
	}
	m.mu.Unlock()
	for _, attempt := range attempts {
		_ = attempt.Close()
	}
	return len(attempts)
}

func (a *Attempt) serve() {
	err := a.server.Serve(a.listener)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		a.mu.Lock()
		a.serveErr = err
		a.mu.Unlock()
	}
	close(a.serveDone)
}

// SocketPath returns the host path of the per-Attempt Unix socket.
func (a *Attempt) SocketPath() string { return a.socketPath }

// HostSocketDir returns the private host directory that contains the socket.
func (a *Attempt) HostSocketDir() string { return a.socketDir }

// ContainerSocketPath returns the fixed in-container mount target of the socket.
func (a *Attempt) ContainerSocketPath() string { return ContainerSocketPath }

// PrimaryUpstreamHost returns the logical Host of the first allowlisted upstream.
func (a *Attempt) PrimaryUpstreamHost() string {
	if a == nil || len(a.upstreams) == 0 {
		return ""
	}
	return a.upstreams[0].normalized.upstream.Host
}

// VirtualToken returns the current ephemeral token, or an empty string after Revoke.
func (a *Attempt) VirtualToken() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.virtualToken
}

// ContainerEnv returns only the UDS gateway configuration for the container.
func (a *Attempt) ContainerEnv() []string {
	token := a.VirtualToken()
	return []string{
		EnvSocket + "=" + ContainerSocketPath,
		EnvToken + "=" + token,
		EnvUpstream + "=" + a.PrimaryUpstreamHost(),
	}
}

// Revoke invalidates the virtual token and clears resolved secrets while keeping
// the UDS listener as a 401 tombstone until Close.
func (a *Attempt) Revoke() error {
	if a == nil {
		return nil
	}
	a.revoked.Store(true)
	a.mu.Lock()
	for index := range a.tokenBytes {
		a.tokenBytes[index] = 0
	}
	a.tokenBytes = nil
	a.tokenDigest = [sha256.Size]byte{}
	a.virtualToken = ""
	a.mu.Unlock()
	a.clearResolvedSecrets()
	return nil
}

func (a *Attempt) clearResolvedSecrets() {
	a.secretsMu.Lock()
	a.resolvedDone = false
	a.values = nil
	var toClear *secrets.ResolvedSecrets
	if a.activeSecrets == 0 {
		toClear = a.resolved
		a.resolved = nil
		a.clearPending = false
	} else {
		a.clearPending = true
	}
	a.secretsMu.Unlock()
	if toClear != nil {
		toClear.Clear()
	}
}

// Close revokes the token, closes the listener, removes the socket/directory,
// and releases idle upstream connections. It is idempotent.
func (a *Attempt) Close() error {
	if a == nil {
		return nil
	}
	a.closeOnce.Do(func() {
		_ = a.Revoke()
		if a.server != nil {
			if err := a.server.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				a.closeErr = errors.Join(a.closeErr, err)
			}
		}
		if a.serveDone != nil {
			<-a.serveDone
		}
		for _, upstream := range a.upstreams {
			upstream.transport.CloseIdleConnections()
		}
		if a.socketPath != "" {
			if err := os.Remove(a.socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				a.closeErr = errors.Join(a.closeErr, err)
			}
		}
		if a.socketDir != "" {
			if err := os.RemoveAll(a.socketDir); err != nil {
				a.closeErr = errors.Join(a.closeErr, err)
			}
		}
		a.mu.Lock()
		serveErr := a.serveErr
		a.mu.Unlock()
		if serveErr != nil {
			a.closeErr = errors.Join(a.closeErr, serveErr)
		}
		if a.onClose != nil {
			a.onClose(a)
		}
	})
	return a.closeErr
}

func (a *Attempt) verifyToken(candidate string) bool {
	if a == nil || candidate == "" || a.revoked.Load() {
		return false
	}
	a.mu.Lock()
	digest := a.tokenDigest
	token := a.virtualToken
	a.mu.Unlock()
	if token == "" {
		return false
	}
	candidateDigest := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(candidateDigest[:], digest[:]) == 1
}

type secretLease struct {
	attempt  *Attempt
	resolved *secrets.ResolvedSecrets
	values   map[string]string
}

func (l *secretLease) release() {
	if l != nil && l.attempt != nil {
		l.attempt.releaseSecrets()
	}
}

func (l *secretLease) streamScrubber() *secrets.StreamScrubber {
	if l == nil || l.resolved == nil || len(l.values) == 0 {
		return nil
	}
	return l.resolved.Stream()
}

func (a *Attempt) acquireSecrets(ctx context.Context) (*secretLease, error) {
	if a.revoked.Load() {
		return nil, errAttemptRevoked
	}
	if lease, ok := a.cachedSecretLease(); ok {
		return lease, nil
	}
	resolved, err := a.resolver.Resolve(ctx, a.owner, a.refs)
	if err != nil {
		return nil, errSecretUnavailable
	}
	values := resolved.ValuesForScope(model.SecretScopeLLMProxy)
	if len(a.refs) > 0 && len(values) == 0 {
		resolved.Clear()
		return nil, errSecretUnavailable
	}
	return a.storeResolvedLease(resolved, values)
}

func (a *Attempt) cachedSecretLease() (*secretLease, bool) {
	a.secretsMu.Lock()
	defer a.secretsMu.Unlock()
	if !a.resolvedDone || a.resolved == nil {
		return nil, false
	}
	a.activeSecrets++
	return &secretLease{attempt: a, resolved: a.resolved, values: cloneStringMap(a.values)}, true
}

func (a *Attempt) storeResolvedLease(resolved *secrets.ResolvedSecrets, values map[string]string) (*secretLease, error) {
	a.secretsMu.Lock()
	if a.revoked.Load() {
		a.secretsMu.Unlock()
		resolved.Clear()
		return nil, errAttemptRevoked
	}
	if a.resolvedDone && a.resolved != nil {
		a.activeSecrets++
		lease := &secretLease{attempt: a, resolved: a.resolved, values: cloneStringMap(a.values)}
		a.secretsMu.Unlock()
		resolved.Clear()
		return lease, nil
	}
	a.resolved = resolved
	a.values = values
	a.resolvedDone = true
	a.activeSecrets++
	lease := &secretLease{attempt: a, resolved: resolved, values: cloneStringMap(values)}
	a.secretsMu.Unlock()
	return lease, nil
}

func (a *Attempt) releaseSecrets() {
	a.secretsMu.Lock()
	if a.activeSecrets > 0 {
		a.activeSecrets--
	}
	var toClear *secrets.ResolvedSecrets
	if a.activeSecrets == 0 && a.clearPending {
		toClear = a.resolved
		a.resolved = nil
		a.clearPending = false
	}
	a.secretsMu.Unlock()
	if toClear != nil {
		toClear.Clear()
	}
}
