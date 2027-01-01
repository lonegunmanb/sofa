package sdk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

var (
	// ErrNilStream is returned when a forwarder was constructed without a stream.
	ErrNilStream = errors.New("sdk: nil turn stream")
	// ErrForwarderClosed is returned after Close or a terminal stream failure.
	ErrForwarderClosed = errors.New("sdk: turn forwarder closed")
	// ErrNilHostFrame is returned for a nil or payload-less host frame.
	ErrNilHostFrame = errors.New("sdk: nil host frame")
	// ErrUnsupportedHostFrame is returned for host frames plugins must handle
	// themselves (for example StartTurn).
	ErrUnsupportedHostFrame = errors.New("sdk: unsupported host frame")
	// ErrNilPreToolRequest is returned for a nil PreToolUseRequest.
	ErrNilPreToolRequest = errors.New("sdk: nil pre_tool_use request")
	// ErrNilPostToolRequest is returned for a nil PostToolUseRequest.
	ErrNilPostToolRequest = errors.New("sdk: nil post_tool_use request")
	// ErrNilInvokeHostToolRequest is returned for a nil InvokeHostToolRequest.
	ErrNilInvokeHostToolRequest = errors.New("sdk: nil invoke_host_tool request")
	// ErrNilSessionEvent is returned for a nil SessionEvent.
	ErrNilSessionEvent = errors.New("sdk: nil session event")
	// ErrNilTurnResult is returned for a nil TurnResult.
	ErrNilTurnResult = errors.New("sdk: nil turn result")
	// ErrNilFlushRequest is returned for a nil FlushRequest.
	ErrNilFlushRequest = errors.New("sdk: nil flush_request")
	// ErrNilPluginFrame is returned for a nil outgoing frame.
	ErrNilPluginFrame = errors.New("sdk: nil plugin turn frame")
	// ErrDuplicateHookCallID is returned when an explicit hook_call_id is
	// already awaiting a host response.
	ErrDuplicateHookCallID = errors.New("sdk: duplicate hook_call_id")
)

// TurnStream is the subset of harnessv2.AgentHarness_RunTurnServer the
// forwarder needs. gRPC bidirectional streams satisfy it directly.
type TurnStream interface {
	Send(frame *harnessv2.PluginTurnFrame) error
	Context() context.Context
}

// TurnForwarder serializes plugin -> host stream writes and routes host
// request/response frames. It only generates RPC frame hook_call_id values; it
// never fabricates an underlying tool_call_id (empty stays empty) and holds no
// in-flight tool ledger or local read-only cache.
type TurnForwarder struct {
	stream TurnStream
	ctx    context.Context
	cancel context.CancelFunc

	sendMu sync.Mutex

	stateMu     sync.Mutex
	done        chan struct{}
	closed      bool
	terminalErr error

	waitersMu   sync.Mutex
	preWaiters  map[string]chan *harnessv2.PreToolUseDecision
	postWaiters map[string]chan *harnessv2.PostToolUseAck
	toolWaiters map[string][]*hostToolWaiter

	hookSeq  atomic.Uint64
	eventSeq atomic.Uint64

	barrier *DrainBarrier

	hooksMu       sync.Mutex
	preFlushHooks []PreFlushHook

	scrubberMu         sync.RWMutex
	scrubber           Scrubber
	maxEventFieldBytes int

	flushMu    sync.Mutex
	flushQueue chan string
	workerDone chan struct{}
}

// TurnForwarderOption configures a TurnForwarder at construction time.
type TurnForwarderOption func(*TurnForwarder)

// WithEventScrubber installs a Scrubber applied to every outgoing SessionEvent
// frame, including events emitted through TurnForwarder.EmitEvent and events
// sent from registered pipes. maxFieldBytes bounds plain-text fields; a
// non-positive value disables truncation. A nil scrubber disables scrubbing.
func WithEventScrubber(scrubber Scrubber, maxFieldBytes int) TurnForwarderOption {
	return func(f *TurnForwarder) {
		f.scrubber = scrubber
		f.maxEventFieldBytes = maxFieldBytes
	}
}

// NewTurnForwarder wraps stream. The forwarder derives its lifetime context
// from stream.Context() (Background for a nil stream); callers should Close it
// when the turn ends.
func NewTurnForwarder(stream TurnStream, opts ...TurnForwarderOption) *TurnForwarder {
	parent := context.Background()
	if stream != nil && stream.Context() != nil {
		parent = stream.Context()
	}
	ctx, cancel := context.WithCancel(parent)
	f := &TurnForwarder{
		stream:      stream,
		ctx:         ctx,
		cancel:      cancel,
		done:        make(chan struct{}),
		preWaiters:  make(map[string]chan *harnessv2.PreToolUseDecision),
		postWaiters: make(map[string]chan *harnessv2.PostToolUseAck),
		toolWaiters: make(map[string][]*hostToolWaiter),
		barrier:     NewDrainBarrier(),
		flushQueue:  make(chan string, 16),
		workerDone:  make(chan struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(f)
		}
	}
	go f.flushLoop()
	return f
}

// SetEventScrubber updates the scrubber and truncation bound used for
// subsequent outgoing SessionEvent frames. Passing a nil scrubber disables
// scrubbing.
func (f *TurnForwarder) SetEventScrubber(scrubber Scrubber, maxFieldBytes int) {
	f.scrubberMu.Lock()
	f.scrubber = scrubber
	f.maxEventFieldBytes = maxFieldBytes
	f.scrubberMu.Unlock()
}

func (f *TurnForwarder) currentEventScrubber() (Scrubber, int) {
	f.scrubberMu.RLock()
	defer f.scrubberMu.RUnlock()
	return f.scrubber, f.maxEventFieldBytes
}

// Close cancels the forwarder, stops pipe pumps and the flush worker, and
// unblocks pending waiters. Close is idempotent.
func (f *TurnForwarder) Close() {
	f.cancel()
	f.fail(nil)
}

// ObservePreTool sends a PreToolUse RPC frame and waits for the host decision.
// When req.HookCallId is empty the forwarder assigns a unique value for the
// RPC frame. req.ToolCallId is forwarded verbatim, including "".
func (f *TurnForwarder) ObservePreTool(ctx context.Context, req *harnessv2.PreToolUseRequest) (*harnessv2.PreToolUseDecision, error) {
	if req == nil {
		return nil, ErrNilPreToolRequest
	}
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.HookCallId == "" {
		req.HookCallId = f.nextHookCallID("pre")
	}
	response := make(chan *harnessv2.PreToolUseDecision, 1)
	if err := f.addPreWaiter(req.HookCallId, response); err != nil {
		return nil, err
	}
	defer f.removePreWaiter(req.HookCallId)
	frame := &harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_PreToolUse{PreToolUse: req}}
	if err := f.sendFrame(frame); err != nil {
		return nil, err
	}
	select {
	case decision := <-response:
		return decision, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.done:
		return nil, f.closedError()
	}
}

// ObservePostTool sends a PostToolUse RPC frame and waits for the host ack.
// When req.HookCallId is empty the forwarder assigns a unique value for the
// RPC frame. req.ToolCallId is forwarded verbatim, including "".
func (f *TurnForwarder) ObservePostTool(ctx context.Context, req *harnessv2.PostToolUseRequest) (*harnessv2.PostToolUseAck, error) {
	if req == nil {
		return nil, ErrNilPostToolRequest
	}
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.HookCallId == "" {
		req.HookCallId = f.nextHookCallID("post")
	}
	response := make(chan *harnessv2.PostToolUseAck, 1)
	if err := f.addPostWaiter(req.HookCallId, response); err != nil {
		return nil, err
	}
	defer f.removePostWaiter(req.HookCallId)
	frame := &harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_PostToolUse{PostToolUse: req}}
	if err := f.sendFrame(frame); err != nil {
		return nil, err
	}
	select {
	case ack := <-response:
		return ack, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.done:
		return nil, f.closedError()
	}
}

// InvokeHostTool sends an InvokeHostTool request and routes the host response
// by tool_call_id. The request's tool_call_id is never rewritten or invented;
// responses for duplicate/empty IDs are matched in FIFO order.
func (f *TurnForwarder) InvokeHostTool(ctx context.Context, req *harnessv2.InvokeHostToolRequest) (*harnessv2.InvokeHostToolResponse, error) {
	if req == nil {
		return nil, ErrNilInvokeHostToolRequest
	}
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	toolCallID := req.GetToolCallId()
	waiter, err := f.sendHostToolRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	select {
	case resp := <-waiter.ch:
		return resp, nil
	case <-ctx.Done():
		f.markToolWaiterDiscard(toolCallID, waiter)
		return nil, ctx.Err()
	case <-f.done:
		f.removeToolWaiter(toolCallID, waiter)
		return nil, f.closedError()
	}
}

// sendHostToolRequest registers the response waiter and performs the wire send
// under sendMu so FIFO waiter order always matches actual request wire order.
func (f *TurnForwarder) sendHostToolRequest(ctx context.Context, req *harnessv2.InvokeHostToolRequest) (*hostToolWaiter, error) {
	frame := &harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_InvokeHostTool{InvokeHostTool: req}}
	f.sendMu.Lock()
	defer f.sendMu.Unlock()
	if err := f.closedError(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.stream == nil {
		f.fail(ErrNilStream)
		return nil, ErrNilStream
	}
	toolCallID := req.GetToolCallId()
	waiter := &hostToolWaiter{ch: make(chan *harnessv2.InvokeHostToolResponse, 1)}
	f.addToolWaiter(toolCallID, waiter)
	if err := f.stream.Send(frame); err != nil {
		f.removeToolWaiter(toolCallID, waiter)
		f.fail(err)
		return nil, err
	}
	return waiter, nil
}

// EmitEvent forwards a SessionEvent frame, preserving an empty tool_call_id.
// sendFrame applies any configured event scrubber before the frame reaches the
// stream; when no scrubber is configured the event is forwarded unchanged.
func (f *TurnForwarder) EmitEvent(event *harnessv2.SessionEvent) error {
	if event == nil {
		return ErrNilSessionEvent
	}
	frame := &harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_Event{Event: event}}
	return f.sendFrame(frame)
}

// EmitModelStepStarted emits a main-session MODEL_STEP_STARTED event with a
// generated event id, timestamp, and empty tool_call_id.
func (f *TurnForwarder) EmitModelStepStarted() error {
	event := &harnessv2.SessionEvent{
		EventId:           fmt.Sprintf("model-step-%d", f.eventSeq.Add(1)),
		Kind:              harnessv2.SessionEventKind_SESSION_EVENT_KIND_MODEL_STEP_STARTED,
		TimestampUnixNano: time.Now().UnixNano(),
	}
	return f.EmitEvent(event)
}

// FinishTurn sends the final TurnResult frame.
func (f *TurnForwarder) FinishTurn(result *harnessv2.TurnResult) error {
	if result == nil {
		return ErrNilTurnResult
	}
	frame := &harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_TurnResult{TurnResult: result}}
	return f.sendFrame(frame)
}

// AddPreFlushHook registers a hook executed in registration order before any
// FlushRequest drains PipeChannel backlogs.
func (f *TurnForwarder) AddPreFlushHook(hook PreFlushHook) {
	if hook == nil {
		return
	}
	f.hooksMu.Lock()
	f.preFlushHooks = append(f.preFlushHooks, hook)
	f.hooksMu.Unlock()
}

// HandleHostFrame dispatches host response frames to waiting callers. A
// FlushRequest is queued to the serialized flush worker so the receive loop is
// never blocked by a slow PreFlushHook. Late or unknown response IDs are
// ignored. StartTurn frames must be handled by the plugin's receive loop.
func (f *TurnForwarder) HandleHostFrame(ctx context.Context, frame *harnessv2.HostTurnFrame) error {
	if frame == nil || frame.Payload == nil {
		return ErrNilHostFrame
	}
	switch payload := frame.Payload.(type) {
	case *harnessv2.HostTurnFrame_PreToolUseDecision:
		f.deliverPreDecision(payload.PreToolUseDecision)
	case *harnessv2.HostTurnFrame_PostToolUseAck:
		f.deliverPostAck(payload.PostToolUseAck)
	case *harnessv2.HostTurnFrame_InvokeHostToolResponse:
		f.deliverToolResponse(payload.InvokeHostToolResponse)
	case *harnessv2.HostTurnFrame_FlushRequest:
		return f.enqueueFlush(ctx, payload.FlushRequest.GetFlushId())
	default:
		return fmt.Errorf("%w: %T", ErrUnsupportedHostFrame, frame.Payload)
	}
	return nil
}

// HandleFlushRequest synchronously enforces the causal flush contract:
// PreFlushHook(s) -> DrainBarrier drains every registered PipeChannel ->
// FlushAck is sent last. Flushes are serialized.
func (f *TurnForwarder) HandleFlushRequest(ctx context.Context, req *harnessv2.FlushRequest) error {
	if req == nil {
		return ErrNilFlushRequest
	}
	ctx = normalizeContext(ctx)
	f.flushMu.Lock()
	defer f.flushMu.Unlock()
	if err := f.runPreFlushHooks(ctx); err != nil {
		f.fail(err)
		return err
	}
	if err := f.barrier.Drain(ctx); err != nil {
		f.fail(err)
		return err
	}
	ack := &harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_FlushAck{
		FlushAck: &harnessv2.FlushAck{FlushId: req.GetFlushId()},
	}}
	return f.sendFrame(ack)
}

// RegisterPipe registers a generic single-source PipeChannel with the
// forwarder. A dedicated pump goroutine drains the pipe in FIFO order, encodes
// each item into a PluginTurnFrame, and sends it under the stream write lock.
// The pipe becomes part of the flush drain barrier.
func RegisterPipe[T any](f *TurnForwarder, pipe *PipeChannel[T], encode func(T) (*harnessv2.PluginTurnFrame, error)) error {
	if f == nil || pipe == nil || encode == nil {
		return ErrNilPipeRegistration
	}
	if err := f.closedError(); err != nil {
		return err
	}
	if err := f.barrier.Register(pipe); err != nil {
		return err
	}
	go func() {
		for {
			item, err := pipe.Next(f.ctx)
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return
				}
				f.fail(err)
				return
			}
			frame, err := encode(item)
			if err != nil {
				f.fail(fmt.Errorf("sdk: encode pipe frame: %w", err))
				return
			}
			if frame == nil {
				continue
			}
			if err := f.sendFrame(frame); err != nil {
				return
			}
		}
	}()
	return nil
}

// RegisterFramePipe registers a PipeChannel that already carries
// PluginTurnFrame values.
func (f *TurnForwarder) RegisterFramePipe(pipe *PipeChannel[*harnessv2.PluginTurnFrame]) error {
	return RegisterPipe(f, pipe, func(frame *harnessv2.PluginTurnFrame) (*harnessv2.PluginTurnFrame, error) {
		return frame, nil
	})
}

func (f *TurnForwarder) flushLoop() {
	defer close(f.workerDone)
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-f.done:
			return
		case flushID := <-f.flushQueue:
			req := &harnessv2.FlushRequest{FlushId: flushID}
			if err := f.HandleFlushRequest(f.ctx, req); err != nil {
				f.fail(err)
				return
			}
		}
	}
}

func (f *TurnForwarder) enqueueFlush(ctx context.Context, flushID string) error {
	ctx = normalizeContext(ctx)
	select {
	case <-f.done:
		return f.closedError()
	case <-ctx.Done():
		return ctx.Err()
	case f.flushQueue <- flushID:
		return nil
	}
}

func (f *TurnForwarder) runPreFlushHooks(ctx context.Context) error {
	f.hooksMu.Lock()
	hooks := append([]PreFlushHook(nil), f.preFlushHooks...)
	f.hooksMu.Unlock()
	for _, hook := range hooks {
		if err := hook(ctx); err != nil {
			return fmt.Errorf("sdk: pre-flush hook: %w", err)
		}
	}
	return nil
}

func (f *TurnForwarder) sendFrame(frame *harnessv2.PluginTurnFrame) error {
	if frame == nil {
		return ErrNilPluginFrame
	}
	if event := frame.GetEvent(); event != nil {
		if scrubber, maxFieldBytes := f.currentEventScrubber(); scrubber != nil {
			ScrubSessionEvent(scrubber, event, maxFieldBytes)
		}
	}
	f.sendMu.Lock()
	defer f.sendMu.Unlock()
	if err := f.closedError(); err != nil {
		return err
	}
	if f.stream == nil {
		f.fail(ErrNilStream)
		return ErrNilStream
	}
	if err := f.stream.Send(frame); err != nil {
		f.fail(err)
		return err
	}
	return nil
}

func (f *TurnForwarder) fail(err error) {
	f.stateMu.Lock()
	newlyClosed := !f.closed
	if newlyClosed {
		f.closed = true
		f.terminalErr = err
		close(f.done)
	}
	f.stateMu.Unlock()
	if newlyClosed {
		f.clearWaiters()
	}
}

func (f *TurnForwarder) clearWaiters() {
	f.waitersMu.Lock()
	f.preWaiters = make(map[string]chan *harnessv2.PreToolUseDecision)
	f.postWaiters = make(map[string]chan *harnessv2.PostToolUseAck)
	f.toolWaiters = make(map[string][]*hostToolWaiter)
	f.waitersMu.Unlock()
}

func (f *TurnForwarder) closedError() error {
	f.stateMu.Lock()
	defer f.stateMu.Unlock()
	if !f.closed {
		return nil
	}
	if f.terminalErr != nil {
		return f.terminalErr
	}
	return ErrForwarderClosed
}

func (f *TurnForwarder) nextHookCallID(prefix string) string {
	return fmt.Sprintf("%s-hook-%d", prefix, f.hookSeq.Add(1))
}

func (f *TurnForwarder) addPreWaiter(id string, ch chan *harnessv2.PreToolUseDecision) error {
	f.waitersMu.Lock()
	defer f.waitersMu.Unlock()
	if _, exists := f.preWaiters[id]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateHookCallID, id)
	}
	f.preWaiters[id] = ch
	return nil
}

func (f *TurnForwarder) removePreWaiter(id string) {
	f.waitersMu.Lock()
	delete(f.preWaiters, id)
	f.waitersMu.Unlock()
}

func (f *TurnForwarder) deliverPreDecision(decision *harnessv2.PreToolUseDecision) {
	if decision == nil {
		return
	}
	f.waitersMu.Lock()
	ch := f.preWaiters[decision.GetHookCallId()]
	f.waitersMu.Unlock()
	deliverNonBlocking(ch, decision)
}

func (f *TurnForwarder) addPostWaiter(id string, ch chan *harnessv2.PostToolUseAck) error {
	f.waitersMu.Lock()
	defer f.waitersMu.Unlock()
	if _, exists := f.postWaiters[id]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateHookCallID, id)
	}
	f.postWaiters[id] = ch
	return nil
}

func (f *TurnForwarder) removePostWaiter(id string) {
	f.waitersMu.Lock()
	delete(f.postWaiters, id)
	f.waitersMu.Unlock()
}

func (f *TurnForwarder) deliverPostAck(ack *harnessv2.PostToolUseAck) {
	if ack == nil {
		return
	}
	f.waitersMu.Lock()
	ch := f.postWaiters[ack.GetHookCallId()]
	f.waitersMu.Unlock()
	deliverNonBlocking(ch, ack)
}

type hostToolWaiter struct {
	ch      chan *harnessv2.InvokeHostToolResponse
	discard bool
}

func (f *TurnForwarder) addToolWaiter(id string, waiter *hostToolWaiter) {
	f.waitersMu.Lock()
	f.toolWaiters[id] = append(f.toolWaiters[id], waiter)
	f.waitersMu.Unlock()
}

func (f *TurnForwarder) removeToolWaiter(id string, target *hostToolWaiter) {
	f.waitersMu.Lock()
	defer f.waitersMu.Unlock()
	waiters := f.toolWaiters[id]
	for i, waiter := range waiters {
		if waiter != target {
			continue
		}
		waiters = append(waiters[:i], waiters[i+1:]...)
		if len(waiters) == 0 {
			delete(f.toolWaiters, id)
		} else {
			f.toolWaiters[id] = waiters
		}
		return
	}
}

// markToolWaiterDiscard retains an already-sent canceled invocation's FIFO
// position until its host response arrives, then discards that response.
func (f *TurnForwarder) markToolWaiterDiscard(id string, target *hostToolWaiter) {
	f.waitersMu.Lock()
	for _, waiter := range f.toolWaiters[id] {
		if waiter == target {
			waiter.discard = true
			break
		}
	}
	f.waitersMu.Unlock()
}

func (f *TurnForwarder) deliverToolResponse(resp *harnessv2.InvokeHostToolResponse) {
	if resp == nil {
		return
	}
	id := resp.GetToolCallId()
	f.waitersMu.Lock()
	waiters := f.toolWaiters[id]
	var ch chan *harnessv2.InvokeHostToolResponse
	if len(waiters) > 0 {
		waiter := waiters[0]
		waiters = waiters[1:]
		if len(waiters) == 0 {
			delete(f.toolWaiters, id)
		} else {
			f.toolWaiters[id] = waiters
		}
		if !waiter.discard {
			ch = waiter.ch
		}
	}
	f.waitersMu.Unlock()
	deliverNonBlocking(ch, resp)
}

func deliverNonBlocking[T any](ch chan T, value T) {
	if ch == nil {
		return
	}
	select {
	case ch <- value:
	default:
	}
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
