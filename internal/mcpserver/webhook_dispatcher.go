package mcpserver

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
)

// SEP-3415 Appendix A soft-state bounds. A webhook subscription is process memory only; the client
// keeps its cursor and renews within the granted TTL, so a crashed client leaves no residue and no
// credential is ever persisted into ConfigActor.
const (
	MinWebhookTTL                = 60 * time.Second
	MaxWebhookTTL                = 30 * time.Minute
	DefaultWebhookTTL            = 15 * time.Minute
	webhookRotationGrace         = 5 * time.Minute
	webhookVerificationCacheTTL  = 30 * time.Minute
	webhookVerificationTimeout   = 5 * time.Second
	webhookBatchSize             = 100
	webhookMaxInFlight           = 8
	webhookMaxResponseBytes      = 4 << 10
	webhookMaxRetryDelay         = 30 * time.Second
	defaultWebhookPollInterval   = 250 * time.Millisecond
	defaultWebhookRetryBase      = 250 * time.Millisecond
	defaultWebhookRequestTimeout = 10 * time.Second
	defaultWebhookMaxRetries     = 4
)

// MCPWebhookDispatcherOptions wires the dispatcher to the ledger and to the secure dialer.
type MCPWebhookDispatcherOptions struct {
	Ingestor *EventIngestor
	// Dialer is optional; a dispatcher built without one gets a policy dialer matching DevMode.
	Dialer                *WebhookDialer
	DevMode               bool
	AllowInsecureWebhooks bool
	BlockedLocalPorts     func() []int
	Now                   func() time.Time
	PollInterval          time.Duration
	RetryBase             time.Duration
	RequestTimeout        time.Duration
	MaxRetries            int
}

// WebhookSubscribeRequest is one normalized events/subscribe call.
type WebhookSubscribeRequest struct {
	Principal string
	Name      string
	Arguments map[string]any
	URL       string
	Secret    string
	Cursor    *string
	MaxAgeMs  int64
	// TTLMs is nil when the client omitted ttlMs; TTLNull records an explicit ttlMs: null, which
	// SEP-3415 grants the maximum 30m instead of the 15m default.
	TTLMs   *int64
	TTLNull bool
}

// WebhookDeliveryStatus is the optional deliveryStatus object on a subscribe result.
type WebhookDeliveryStatus struct {
	LastError     string `json:"lastError,omitempty"`
	LastSuccessAt string `json:"lastSuccessAt,omitempty"`
	PendingCount  int    `json:"pendingCount"`
}

// WebhookSubscribeResult is the SEP-3415 subscribe result.
type WebhookSubscribeResult struct {
	ID             string                 `json:"id"`
	RefreshBefore  string                 `json:"refreshBefore"`
	Cursor         string                 `json:"cursor"`
	Truncated      bool                   `json:"truncated"`
	DeliveryStatus *WebhookDeliveryStatus `json:"deliveryStatus,omitempty"`
}

// WebhookUnsubscribeRequest is one normalized events/unsubscribe call. The subscription key uses the
// same tuple as subscribe; an id is deliberately not accepted as a shortcut.
type WebhookUnsubscribeRequest struct {
	Principal string
	Name      string
	Arguments map[string]any
	URL       string
}

// WebhookRPCError carries a JSON-RPC code plus the optional SEP-3415 reason enumeration.
type WebhookRPCError struct {
	Code    int
	Message string
	Reason  string
}

func (e *WebhookRPCError) Error() string { return e.Message }

// Data is the JSON-RPC error data member. Only -32027 carries one.
func (e *WebhookRPCError) Data() map[string]any {
	if e.Reason == "" {
		return nil
	}
	return map[string]any{"reason": e.Reason}
}

// webhookSubscription is one entry of the process-memory soft-state table.
type webhookSubscription struct {
	id        string
	key       string
	principal string
	name      string
	url       string
	arguments map[string]any
	maxAgeMs  int64

	// secret is the decoded Standard Webhooks key. previousSecret stays usable for the rotation
	// grace window so a client that rotated its key mid-flight still verifies old deliveries.
	secret         []byte
	previousSecret []byte
	previousUntil  time.Time

	ttl           time.Duration
	refreshBefore time.Time

	// epoch/scanSeq is the read position; watermark is the contiguous safe-to-persist cursor. The
	// two must be tracked separately: the reader may run ahead while an earlier event is still
	// retrying, and only the watermark may appear in a delivery payload or a renewal response.
	epoch string
	// epochGen fences in-flight settlements across a journal epoch change. A delivery captures the
	// generation it belongs to, so a completion from the previous epoch can never settle a sequence
	// number that now belongs to the new one.
	epochGen uint64
	// initialCursor preserves the cursor the client supplied when it could not be represented in
	// the current journal epoch (truncated or foreign). The first poll must reuse it verbatim so the
	// truncation is observable; an empty epoch cannot be encoded into a valid cursor.
	initialCursor string
	scanSeq       uint64
	watermark     uint64
	pending       map[uint64]bool
	handled       map[uint64]bool

	truncated     bool
	lastError     string
	lastSuccessAt time.Time

	slots  chan struct{}
	cancel context.CancelFunc
}

// MCPWebhookDispatcher owns the soft-state table and the delivery goroutines.
type MCPWebhookDispatcher struct {
	ingestor *EventIngestor
	client   *http.Client
	now      func() time.Time

	pollInterval   time.Duration
	retryBase      time.Duration
	requestTimeout time.Duration
	maxRetries     int
	allowInsecure  bool
	devMode        bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// shutdownDone closes once every delivery goroutine has exited. It is created with the
	// dispatcher so a repeated Shutdown call can wait on the same completion signal instead of
	// short-circuiting while the first drain is still running.
	shutdownDone chan struct{}

	mu              sync.Mutex
	subs            map[string]*webhookSubscription
	verified        map[string]time.Time
	closed          bool
	shutdownStarted bool
}

// NewMCPWebhookDispatcher builds a dispatcher. The returned value is always usable: a nil ingestor
// only means every subscribe fails with an internal error, which keeps wiring mistakes loud but not
// fatal at construction time.
func NewMCPWebhookDispatcher(opts MCPWebhookDispatcherOptions) *MCPWebhookDispatcher {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	dialer := opts.Dialer
	if dialer == nil {
		dialer = NewWebhookDialer(WebhookDialerOptions{
			DevMode:           opts.DevMode,
			BlockedLocalPorts: opts.BlockedLocalPorts,
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	dispatcher := &MCPWebhookDispatcher{
		ingestor:       opts.Ingestor,
		client:         dialer.HTTPClient(),
		now:            now,
		pollInterval:   opts.PollInterval,
		retryBase:      opts.RetryBase,
		requestTimeout: opts.RequestTimeout,
		maxRetries:     opts.MaxRetries,
		allowInsecure:  opts.DevMode || opts.AllowInsecureWebhooks,
		devMode:        opts.DevMode,
		ctx:            ctx,
		cancel:         cancel,
		shutdownDone:   make(chan struct{}),
		subs:           map[string]*webhookSubscription{},
		verified:       map[string]time.Time{},
	}
	if dispatcher.pollInterval <= 0 {
		dispatcher.pollInterval = defaultWebhookPollInterval
	}
	if dispatcher.retryBase <= 0 {
		dispatcher.retryBase = defaultWebhookRetryBase
	}
	if dispatcher.requestTimeout <= 0 {
		dispatcher.requestTimeout = defaultWebhookRequestTimeout
	}
	switch {
	case opts.MaxRetries < 0:
		dispatcher.maxRetries = 0
	case opts.MaxRetries == 0:
		dispatcher.maxRetries = defaultWebhookMaxRetries
	}
	return dispatcher
}

// ActiveSubscriptions reports the live soft-state table size (observability and tests).
func (d *MCPWebhookDispatcher) ActiveSubscriptions() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.subs)
}

// AllowInsecure reports whether plaintext callbacks are permitted in this process.
func (d *MCPWebhookDispatcher) AllowInsecure() bool { return d != nil && d.allowInsecure }

// Subscribe validates, verifies and registers a subscription. Verification happens outside the table
// lock and before any state changes, so a failing endpoint can never leave a half-registered entry.
func (d *MCPWebhookDispatcher) Subscribe(ctx context.Context, req WebhookSubscribeRequest) (*WebhookSubscribeResult, error) {
	if d == nil {
		return nil, &WebhookRPCError{Code: -32000, Message: "webhook delivery is not configured"}
	}
	spec, err := d.validateSubscribeRequest(req)
	if err != nil {
		return nil, err
	}

	d.mu.Lock()
	closed := d.closed
	d.mu.Unlock()
	if closed {
		return nil, &WebhookRPCError{Code: -32000, Message: "server is shutting down"}
	}

	if err := d.verifyCallback(ctx, spec.req.Principal, spec.parsed, spec.secret, spec.id); err != nil {
		return nil, err
	}
	if err := d.resolveSubscribeCursor(ctx, &spec); err != nil {
		return nil, err
	}
	return d.registerSubscription(spec)
}

// webhookSubscribeSpec carries the validated, pre-verified subscription inputs into the table turn.
type webhookSubscribeSpec struct {
	req         WebhookSubscribeRequest
	parsed      *url.URL
	secret      []byte
	ttl         time.Duration
	key         string
	id          string
	startCursor string
	truncated   bool
	epoch       string
	seq         uint64
}

func (d *MCPWebhookDispatcher) validateSubscribeRequest(req WebhookSubscribeRequest) (webhookSubscribeSpec, error) {
	if strings.TrimSpace(req.Principal) == "" {
		return webhookSubscribeSpec{}, &WebhookRPCError{Code: forbiddenCode, Message: "webhook subscriptions require an authenticated principal"}
	}
	if d.ingestor == nil {
		return webhookSubscribeSpec{}, &WebhookRPCError{Code: -32603, Message: "event ledger is not configured"}
	}
	parsed, err := ValidateWebhookURL(req.URL, d.allowInsecure)
	if err != nil {
		return webhookSubscribeSpec{}, &WebhookRPCError{Code: invalidParamsCode, Message: "Invalid params: " + err.Error()}
	}
	if !knownEventName(req.Name) {
		return webhookSubscribeSpec{}, &WebhookRPCError{Code: invalidParamsCode, Message: fmt.Sprintf("Invalid params: unknown event name %q", req.Name)}
	}
	secret, err := decodeWebhookSecret(req.Secret)
	if err != nil {
		return webhookSubscribeSpec{}, &WebhookRPCError{Code: invalidParamsCode, Message: "Invalid params: " + err.Error()}
	}
	canonical := canonicalWebhookArguments(req.Arguments)
	key := webhookSubscriptionKey(req.Principal, parsed.String(), req.Name, canonical)
	return webhookSubscribeSpec{
		req:    req,
		parsed: parsed,
		secret: secret,
		ttl:    clampWebhookTTL(req.TTLMs, req.TTLNull),
		key:    key,
		id:     "sub_" + shortHash(key),
	}, nil
}

func (d *MCPWebhookDispatcher) resolveSubscribeCursor(ctx context.Context, spec *webhookSubscribeSpec) error {
	startCursor := ""
	truncated := false
	if spec.req.Cursor == nil || strings.TrimSpace(*spec.req.Cursor) == "" {
		page, pollErr := d.ingestor.Poll(ctx, PollRequest{Name: EventControlAggregate, MaxEvents: 1})
		if pollErr != nil {
			return &WebhookRPCError{Code: -32603, Message: "cannot anchor the subscription cursor: " + pollErr.Error()}
		}
		startCursor = page.Cursor
		truncated = page.Truncated
	} else {
		resolved, trunc, resolveErr := d.ingestor.ResolveCursor(ctx, *spec.req.Cursor)
		if resolveErr != nil {
			return &WebhookRPCError{Code: invalidParamsCode, Message: "Invalid params: " + resolveErr.Error()}
		}
		startCursor = resolved
		truncated = trunc
	}
	epoch, seq := decodeCursorParts(startCursor)
	if truncated {
		// A truncated or foreign cursor carries no usable position in this journal epoch, so the
		// watermark starts empty and the first flush delivers a signed gap envelope.
		epoch, seq = "", 0
	}
	spec.startCursor = startCursor
	spec.truncated = truncated
	spec.epoch = epoch
	spec.seq = seq
	return nil
}

func (d *MCPWebhookDispatcher) registerSubscription(spec webhookSubscribeSpec) (*WebhookSubscribeResult, error) {
	now := d.now().UTC()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, &WebhookRPCError{Code: -32000, Message: "server is shutting down"}
	}
	sub := d.subs[spec.id]
	if sub == nil {
		subCtx, cancel := context.WithCancel(d.ctx)
		sub = &webhookSubscription{
			id:            spec.id,
			key:           spec.key,
			principal:     spec.req.Principal,
			name:          spec.req.Name,
			url:           spec.parsed.String(),
			arguments:     cloneWebhookArguments(spec.req.Arguments),
			maxAgeMs:      spec.req.MaxAgeMs,
			secret:        spec.secret,
			ttl:           spec.ttl,
			refreshBefore: now.Add(spec.ttl),
			epoch:         spec.epoch,
			initialCursor: spec.startCursor,
			scanSeq:       spec.seq,
			watermark:     spec.seq,
			pending:       map[uint64]bool{},
			handled:       map[uint64]bool{},
			truncated:     spec.truncated,
			slots:         make(chan struct{}, webhookMaxInFlight),
			cancel:        cancel,
		}
		d.subs[spec.id] = sub
		d.wg.Add(1)
		go d.runSubscription(subCtx, sub)
		return sub.result(), nil
	}
	if !bytes.Equal(sub.secret, spec.secret) {
		sub.previousSecret = sub.secret
		sub.previousUntil = now.Add(webhookRotationGrace)
		sub.secret = spec.secret
	}
	sub.ttl = spec.ttl
	sub.refreshBefore = now.Add(spec.ttl)
	if spec.req.MaxAgeMs > 0 {
		sub.maxAgeMs = spec.req.MaxAgeMs
	}
	return sub.result(), nil
}

// Unsubscribe removes the subscription identified by the same tuple as subscribe. Removing an absent
// subscription is idempotent: the client's only goal is that no further deliveries arrive.
func (d *MCPWebhookDispatcher) Unsubscribe(req WebhookUnsubscribeRequest) {
	if d == nil || strings.TrimSpace(req.Principal) == "" {
		return
	}
	canonical := canonicalWebhookArguments(req.Arguments)
	key := webhookSubscriptionKey(req.Principal, normalizeWebhookKeyURL(req.URL), req.Name, canonical)
	id := "sub_" + shortHash(key)
	d.removeSubscription(id)
}

// Shutdown stops delivery, cancels in-flight requests and waits for every goroutine to exit or for
// ctx to expire. It is stage 3 of the CLI shutdown sequence: after the public API stops accepting
// work and before the Dapr sidecar goes away.
//
// The drain is started exactly once. A repeated or concurrent call waits on the same completion
// signal, so a stage-3 drain still reports its own timeout even when an earlier caller already began
// the teardown, and reports success once the goroutines are actually gone.
func (d *MCPWebhookDispatcher) Shutdown(ctx context.Context) error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	if !d.shutdownStarted {
		d.shutdownStarted = true
		d.closed = true
		d.cancel()
		subs := make([]*webhookSubscription, 0, len(d.subs))
		for _, sub := range d.subs {
			subs = append(subs, sub)
		}
		d.subs = map[string]*webhookSubscription{}
		d.mu.Unlock()
		for _, sub := range subs {
			sub.cancel()
		}
		go func() {
			d.wg.Wait()
			close(d.shutdownDone)
		}()
	} else {
		d.mu.Unlock()
	}
	select {
	case <-d.shutdownDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *MCPWebhookDispatcher) removeSubscription(id string) {
	d.mu.Lock()
	sub := d.subs[id]
	delete(d.subs, id)
	d.mu.Unlock()
	if sub != nil {
		sub.cancel()
	}
}

// remainingLocked reports how much of the granted lifetime is left. The bool is false when the
// subscription carries no deadline.
// d.mu must be held.
func (d *MCPWebhookDispatcher) remainingLocked(sub *webhookSubscription) (time.Duration, bool) {
	if sub.refreshBefore.IsZero() {
		return 0, false
	}
	return sub.refreshBefore.Sub(d.now()), true
}

// lifetimeRemaining is the lock-taking form of remainingLocked.
func (d *MCPWebhookDispatcher) lifetimeRemaining(sub *webhookSubscription) (time.Duration, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.remainingLocked(sub)
}

// live reports whether the subscription may still perform network work.
func (d *MCPWebhookDispatcher) live(sub *webhookSubscription) bool {
	remaining, bounded := d.lifetimeRemaining(sub)
	return !bounded || remaining > 0
}

// expireSubscription removes a subscription whose granted lifetime elapsed and reports whether the
// reader must stop. The deadline check and the removal share one critical section, and the removal is
// keyed on the table entry, so a renewal (which rewrites refreshBefore) or a replacement registered
// after the deadline was sampled is never torn down by an older worker.
func (d *MCPWebhookDispatcher) expireSubscription(sub *webhookSubscription) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.subs[sub.id] != sub {
		return true
	}
	remaining, bounded := d.remainingLocked(sub)
	if !bounded || remaining > 0 {
		return false
	}
	delete(d.subs, sub.id)
	sub.cancel()
	return true
}

func (sub *webhookSubscription) result() *WebhookSubscribeResult {
	result := &WebhookSubscribeResult{
		ID:            sub.id,
		RefreshBefore: sub.refreshBefore.UTC().Format(time.RFC3339),
		Cursor:        mcpjournal.EncodeCursor(sub.epoch, sub.watermark),
		Truncated:     sub.truncated,
	}
	if sub.epoch == "" {
		result.Cursor = sub.initialCursor
	}
	if sub.lastError != "" || !sub.lastSuccessAt.IsZero() || len(sub.pending) > 0 {
		status := &WebhookDeliveryStatus{LastError: sub.lastError, PendingCount: len(sub.pending)}
		if !sub.lastSuccessAt.IsZero() {
			status.LastSuccessAt = sub.lastSuccessAt.UTC().Format(time.RFC3339)
		}
		result.DeliveryStatus = status
	}
	return result
}

// runSubscription is the per-subscription reader. It never performs network I/O, so a slow endpoint
// cannot delay discovery of newer events.
func (d *MCPWebhookDispatcher) runSubscription(ctx context.Context, sub *webhookSubscription) {
	defer d.wg.Done()
	ticker := time.NewTicker(d.pollInterval)
	defer ticker.Stop()
	d.pollOnce(ctx, sub)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if d.expireSubscription(sub) {
			return
		}
		d.pollOnce(ctx, sub)
	}
}

func (d *MCPWebhookDispatcher) pollOnce(ctx context.Context, sub *webhookSubscription) {
	if ctx.Err() != nil {
		return
	}
	d.mu.Lock()
	cursor := mcpjournal.EncodeCursor(sub.epoch, sub.scanSeq)
	if sub.epoch == "" && sub.initialCursor != "" {
		cursor = sub.initialCursor
	}
	name := sub.name
	args := cloneWebhookArguments(sub.arguments)
	maxAgeMs := sub.maxAgeMs
	d.mu.Unlock()

	page, err := d.ingestor.Poll(ctx, PollRequest{
		Name:      name,
		Arguments: args,
		Cursor:    &cursor,
		MaxAgeMs:  maxAgeMs,
		MaxEvents: webhookBatchSize,
	})
	if err != nil {
		d.mu.Lock()
		sub.lastError = WebhookErrorReason(err)
		d.mu.Unlock()
		return
	}
	if ctx.Err() != nil {
		return
	}
	if page.Truncated {
		// The gap announcement and the retained occurrences must reach the endpoint in that order:
		// the client can only reconcile a lost range before it applies the replay.
		gapCursor := d.applyTruncation(sub, page)
		body, marshalErr := json.Marshal(map[string]any{"type": "gap", "cursor": gapCursor})
		if marshalErr == nil {
			d.deliverMessage(ctx, sub, body)
		}
	}

	d.mu.Lock()
	if ctx.Err() != nil || d.closed {
		d.mu.Unlock()
		return
	}
	gen := sub.epochGen
	for _, event := range page.Events {
		seq := seqOf(event.Cursor)
		if seq == 0 || seq <= sub.watermark || sub.pending[seq] || sub.handled[seq] {
			continue
		}
		sub.pending[seq] = true
		d.wg.Add(1)
		go d.runDelivery(ctx, sub, event, seq, gen)
	}
	if pageSeq := seqOf(page.Cursor); pageSeq > sub.scanSeq {
		sub.scanSeq = pageSeq
	}
	if pageEpoch, _ := decodeCursorParts(page.Cursor); pageEpoch != "" {
		sub.epoch = pageEpoch
	}
	// A poll that matched nothing still proves the scanned range is resolved: the filter excluded
	// those entries, so no delivery will ever own them. Advancing here keeps a filtered-only stream
	// from parking its safe cursor at the subscribe anchor forever (FR-009 only waits on matching
	// events, and a pending one still blocks the walk).
	d.advanceWatermarkLocked(sub)
	d.mu.Unlock()
}

// applyTruncation rebases a subscription onto the retained journal window and returns the cursor the
// signed gap envelope must announce.
//
// The announced position is strictly before the first retained match and never past an unresolved
// pending delivery, so a client that persists it as its new cursor cannot skip an occurrence it has
// not received (FR-009). On a journal epoch change the previous epoch's read position and in-flight
// settlements are meaningless, so all sequence state is dropped and the in-flight deliveries are
// fenced by bumping the epoch generation.
func (d *MCPWebhookDispatcher) applyTruncation(sub *webhookSubscription, page *PollResult) string {
	pageEpoch, pageSeq := decodeCursorParts(page.Cursor)
	safeSeq := pageSeq
	if len(page.Events) > 0 {
		firstEpoch, firstSeq := decodeCursorParts(page.Events[0].Cursor)
		if firstEpoch != "" {
			pageEpoch = firstEpoch
		}
		if firstSeq > 0 {
			safeSeq = firstSeq - 1
		} else {
			safeSeq = 0
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if pageEpoch != "" && sub.epoch != "" && sub.epoch != pageEpoch {
		sub.epochGen++
		sub.pending = map[uint64]bool{}
		sub.handled = map[uint64]bool{}
		sub.scanSeq = 0
		sub.watermark = 0
	}
	if pageEpoch != "" {
		sub.epoch = pageEpoch
		sub.initialCursor = ""
	}
	if sub.watermark > safeSeq {
		safeSeq = sub.watermark
	}
	// An unresolved delivery below the announced position would be skipped by a client persisting it.
	for seq := range sub.pending {
		if seq > 0 && seq-1 < safeSeq {
			safeSeq = seq - 1
		}
	}
	sub.truncated = true
	if pageEpoch == "" {
		return sub.initialCursor
	}
	return mcpjournal.EncodeCursor(pageEpoch, safeSeq)
}

// runDelivery sends one occurrence and settles its sequence. Deliveries run concurrently so a 503 on
// an early event cannot stall later ones; only the contiguous watermark is ordered.
func (d *MCPWebhookDispatcher) runDelivery(ctx context.Context, sub *webhookSubscription, event EventOccurrence, seq, gen uint64) {
	defer d.wg.Done()
	select {
	case <-ctx.Done():
		d.settle(sub, seq, gen)
		return
	case sub.slots <- struct{}{}:
	}
	defer func() { <-sub.slots }()

	d.mu.Lock()
	if gen != sub.epochGen || d.closed {
		d.mu.Unlock()
		d.settle(sub, seq, gen)
		return
	}
	epoch := sub.epoch
	watermark := sub.watermark
	d.mu.Unlock()

	body, err := json.Marshal(webhookOccurrence{
		EventID:   event.EventID,
		Name:      event.Name,
		Timestamp: event.Timestamp,
		Data:      event.Data,
		Cursor:    mcpjournal.EncodeCursor(epoch, watermark),
	})
	if err == nil {
		d.deliverMessage(ctx, sub, body)
	} else {
		d.mu.Lock()
		sub.lastError = WebhookReasonConnectionRefused
		d.mu.Unlock()
	}
	d.settle(sub, seq, gen)
}

// settle records the terminal outcome of one sequence and advances the watermark over every
// consecutive settled sequence. Sequences the event filter dropped are skipped, never waited on. A
// settlement from a previous journal epoch is ignored: its sequence number belongs to a window that
// no longer exists.
func (d *MCPWebhookDispatcher) settle(sub *webhookSubscription, seq, gen uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if gen != sub.epochGen {
		return
	}
	delete(sub.pending, seq)
	if seq > sub.watermark && seq <= sub.scanSeq {
		sub.handled[seq] = true
	}
	d.advanceWatermarkLocked(sub)
}

// advanceWatermarkLocked walks the contiguous prefix of scanned sequences that no delivery owns. A
// sequence is resolved when its delivery settled (it left pending) or when the event filter excluded
// it (it never entered pending at all), so filtered journal entries never stall the cursor.
// d.mu must be held.
func (d *MCPWebhookDispatcher) advanceWatermarkLocked(sub *webhookSubscription) {
	for {
		next := sub.watermark + 1
		if next > sub.scanSeq {
			return
		}
		if sub.pending[next] {
			return
		}
		delete(sub.handled, next)
		sub.watermark = next
	}
}

// deliverMessage signs and POSTs one envelope with up to MaxRetries exponential backoff retries. The
// webhook-id is fixed for the whole attempt chain; the timestamp and signature are regenerated per
// attempt because the timestamp is part of the signed content.
//
// Every attempt, backoff wait and request deadline observes the subscription's granted lifetime, so a
// stream that is expiring mid-delivery stops instead of continuing past refreshBefore (FR-018).
func (d *MCPWebhookDispatcher) deliverMessage(ctx context.Context, sub *webhookSubscription, body []byte) bool {
	msgID := "msg_" + randomHex(16)
	delay := d.retryBase
	for attempt := 0; ; attempt++ {
		if !d.live(sub) {
			return false
		}
		status, err := d.post(ctx, sub, msgID, body)
		reason, retryable, success := classifyWebhookOutcome(status, err)
		if success {
			d.mu.Lock()
			sub.lastError = ""
			sub.lastSuccessAt = d.now().UTC()
			d.mu.Unlock()
			return true
		}
		d.mu.Lock()
		sub.lastError = reason
		remaining, bounded := d.remainingLocked(sub)
		d.mu.Unlock()
		if !retryable || attempt >= d.maxRetries || ctx.Err() != nil {
			return false
		}
		if bounded && remaining <= 0 {
			return false
		}
		wait := delay
		if bounded && remaining < wait {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		delay *= 2
		if delay > webhookMaxRetryDelay {
			delay = webhookMaxRetryDelay
		}
	}
}

func (d *MCPWebhookDispatcher) post(ctx context.Context, sub *webhookSubscription, msgID string, body []byte) (int, error) {
	d.mu.Lock()
	target := sub.url
	secret := append([]byte(nil), sub.secret...)
	previous := append([]byte(nil), sub.previousSecret...)
	previousUntil := sub.previousUntil
	subID := sub.id
	timeout := d.requestTimeout
	if remaining, bounded := d.remainingLocked(sub); bounded && remaining < timeout {
		timeout = remaining
	}
	d.mu.Unlock()
	if timeout <= 0 {
		return 0, errWebhookSubscriptionExpired
	}

	timestamp := strconv.FormatInt(d.now().Unix(), 10)
	signature := webhookSignature(secret, msgID, timestamp, body)
	if len(previous) > 0 && d.now().Before(previousUntil) {
		signature = webhookSignature(previous, msgID, timestamp, body) + " " + signature
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("webhook-id", msgID)
	request.Header.Set("webhook-timestamp", timestamp)
	request.Header.Set("webhook-signature", signature)
	if subID != "" {
		request.Header.Set("X-MCP-Subscription-Id", subID)
	}
	response, err := d.client.Do(request)
	if err != nil {
		return 0, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, webhookMaxResponseBytes))
		_ = response.Body.Close()
	}()
	return response.StatusCode, nil
}

// classifyWebhookOutcome maps one HTTP exchange onto the retry matrix. A 2xx is the only success; 410
// and 413 are terminal drops; 429 and 5xx retry; every other status is terminal, including 408: an
// HTTP-level request timeout is a final answer from the endpoint, unlike a transport timeout.
func classifyWebhookOutcome(status int, err error) (reason string, retryable bool, success bool) {
	if err != nil {
		reason = WebhookErrorReason(err)
		switch reason {
		case WebhookReasonTimeout, WebhookReasonConnectionRefused:
			return reason, true, false
		default:
			return reason, false, false
		}
	}
	switch {
	case status >= 200 && status < 300:
		return "", false, true
	case status == http.StatusGone, status == http.StatusRequestEntityTooLarge:
		return WebhookReasonHTTP4xx, false, false
	case status >= 500:
		return WebhookReasonHTTP5xx, true, false
	case status == http.StatusTooManyRequests:
		return WebhookReasonHTTP4xx, true, false
	default:
		return WebhookReasonHTTP4xx, false, false
	}
}

// verifyCallback performs the synchronous SEP-3415 challenge handshake. The nonce is compared in
// constant time and the response body is never echoed back to the JSON-RPC caller.
func (d *MCPWebhookDispatcher) verifyCallback(ctx context.Context, principal string, target *url.URL, secret []byte, subID string) error {
	cacheKey := principal + "\x00" + target.String()
	now := d.now().UTC()
	d.mu.Lock()
	expires, cached := d.verified[cacheKey]
	d.mu.Unlock()
	if cached && now.Before(expires) {
		return nil
	}

	nonce := randomHex(32)
	msgID := "msg_verification_" + randomHex(8)
	body, err := json.Marshal(map[string]any{"type": "verification", "challenge": nonce})
	if err != nil {
		return &WebhookRPCError{Code: -32603, Message: "cannot build the verification challenge"}
	}

	verifyCtx, cancel := context.WithTimeout(ctx, webhookVerificationTimeout)
	defer cancel()
	timestamp := strconv.FormatInt(d.now().Unix(), 10)
	request, err := http.NewRequestWithContext(verifyCtx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return &WebhookRPCError{Code: invalidParamsCode, Message: "Invalid params: " + err.Error()}
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("webhook-id", msgID)
	request.Header.Set("webhook-timestamp", timestamp)
	request.Header.Set("webhook-signature", webhookSignature(secret, msgID, timestamp, body))
	request.Header.Set("X-MCP-Subscription-Id", subID)

	response, err := d.client.Do(request)
	if err != nil {
		return &WebhookRPCError{
			Code:    callbackEndpointErrorCode,
			Message: "CallbackEndpointError: the callback endpoint could not be reached",
			Reason:  WebhookErrorReason(err),
		}
	}
	defer func() { _ = response.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, webhookMaxResponseBytes))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		reason := WebhookReasonHTTP4xx
		if response.StatusCode >= 500 {
			reason = WebhookReasonHTTP5xx
		}
		return &WebhookRPCError{
			Code:    callbackEndpointErrorCode,
			Message: fmt.Sprintf("CallbackEndpointError: the callback endpoint rejected the challenge with HTTP %d", response.StatusCode),
			Reason:  reason,
		}
	}
	var echoed struct {
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(raw, &echoed); err != nil {
		return &WebhookRPCError{
			Code:    callbackEndpointErrorCode,
			Message: "CallbackEndpointError: the callback endpoint did not return a JSON challenge echo",
			Reason:  WebhookReasonChallengeFailed,
		}
	}
	if subtle.ConstantTimeCompare([]byte(echoed.Challenge), []byte(nonce)) != 1 {
		return &WebhookRPCError{
			Code:    callbackEndpointErrorCode,
			Message: "CallbackEndpointError: the callback endpoint did not echo the verification challenge",
			Reason:  WebhookReasonChallengeFailed,
		}
	}

	d.mu.Lock()
	d.verified[cacheKey] = now.Add(webhookVerificationCacheTTL)
	d.mu.Unlock()
	return nil
}

// webhookOccurrence is the per-request delivery body: a single SEP-3415 EventOccurrence plus the
// safe-to-persist watermark.
type webhookOccurrence struct {
	EventID   string          `json:"eventId"`
	Name      string          `json:"name"`
	Timestamp time.Time       `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
	Cursor    string          `json:"cursor"`
}

// webhookSignature computes the Standard Webhooks v1 signature. The HMAC key is the decoded secret
// bytes, never the `whsec_` ASCII string, so any standard verification library interoperates.
func webhookSignature(secret []byte, msgID, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(msgID + "." + timestamp + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func decodeWebhookSecret(secret string) ([]byte, error) {
	if !strings.HasPrefix(secret, "whsec_") {
		return nil, errors.New(`delivery.secret must start with "whsec_"`)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		return nil, errors.New("delivery.secret is not valid standard Base64")
	}
	if len(raw) < 24 || len(raw) > 64 {
		return nil, fmt.Errorf("delivery.secret must decode to 24..64 bytes, got %d", len(raw))
	}
	return raw, nil
}

// clampWebhookTTL bounds ttlMs in the integer-millisecond domain before converting it, so a huge
// int64 (for example MaxInt64) can never overflow time.Duration into a negative value and clamp to the
// minimum instead of the maximum.
func clampWebhookTTL(ttlMs *int64, isNull bool) time.Duration {
	if isNull {
		return MaxWebhookTTL
	}
	if ttlMs == nil {
		return DefaultWebhookTTL
	}
	minMs := int64(MinWebhookTTL / time.Millisecond)
	maxMs := int64(MaxWebhookTTL / time.Millisecond)
	switch {
	case *ttlMs < minMs:
		return MinWebhookTTL
	case *ttlMs > maxMs:
		return MaxWebhookTTL
	default:
		return time.Duration(*ttlMs) * time.Millisecond
	}
}

func webhookSubscriptionKey(principal, target, name, canonicalArgs string) string {
	return principal + "\x00" + target + "\x00" + name + "\x00" + canonicalArgs
}

func normalizeWebhookKeyURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	return parsed.String()
}

func canonicalWebhookArguments(args map[string]any) string {
	if len(args) == 0 {
		return "{}"
	}
	// encoding/json sorts map keys, so the encoding is stable across requests. A map that cannot be
	// encoded is keyed by its sorted key names rather than silently colliding with "{}".
	raw, err := json.Marshal(args)
	if err != nil {
		keys := make([]string, 0, len(args))
		for key := range args {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		return "keys:" + strings.Join(keys, ",")
	}
	return string(raw)
}

func cloneWebhookArguments(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	clone := make(map[string]any, len(args))
	for key, value := range args {
		clone[key] = value
	}
	return clone
}

func decodeCursorParts(cursor string) (string, uint64) {
	parts, err := mcpjournal.DecodeCursor(cursor)
	if err != nil {
		return "", 0
	}
	return parts.Epoch, parts.Seq
}

func seqOf(cursor string) uint64 {
	_, seq := decodeCursorParts(cursor)
	return seq
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:16]
}

func randomHex(size int) string {
	size = min(max(size, 0), 256)
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand failing is unrecoverable; a monotonic fallback keeps ids unique enough for
		// dedup purposes rather than panicking inside a request handler.
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
