// Package turnrt provides a pure in-memory controlled state-machine runtime
// with a single turn lock, Effects cut points, an asynchronous WakeSelf queue,
// and optional with_tla transition tracing.
package turnrt

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

var (
	// ErrClosed rejects Run, RegisterAction, and wake calls after Close.
	ErrClosed = errors.New("turnrt: machine is closed")
	// ErrUnknownAction rejects actions with no registered handler.
	ErrUnknownAction = errors.New("turnrt: unknown action")
	// ErrDuplicateAction rejects registering the same action name twice.
	ErrDuplicateAction = errors.New("turnrt: duplicate action")
	// ErrInvalidAction rejects an empty action name or empty wake target.
	ErrInvalidAction = errors.New("turnrt: invalid action name")
	// ErrNilActionHandler rejects a nil action handler.
	ErrNilActionHandler = errors.New("turnrt: nil action handler")
	// ErrInactiveTurn rejects a cut point invoked outside an active action turn.
	ErrInactiveTurn = errors.New("turnrt: turn is not active")
	// ErrNilEffect rejects a nil Effects callback.
	ErrNilEffect = errors.New("turnrt: nil effect callback")
)

// Config configures one in-memory Machine instance.
type Config[TCtrl any, TDom any] struct {
	// MachineType and MachineID label with_tla transition trace records.
	MachineType string
	MachineID   string
	// CloneCtrl and CloneDomain optionally provide defensive deep copies for
	// reference-bearing states; nil means values are copied as-is.
	CloneCtrl   func(TCtrl) TCtrl
	CloneDomain func(TDom) TDom
}

// ActionFunc is one action handler executed under the machine turn lock.
type ActionFunc[TCtrl any, TDom any] func(ctx context.Context, turn *Turn[TCtrl, TDom], args ...any) error

type wakeRequest struct {
	action string
	args   []any
}

// Machine serializes state transitions through turnMu and services WakeSelf
// deliveries asynchronously on one dedicated worker goroutine.
type Machine[TCtrl any, TDom any] struct {
	cfg Config[TCtrl, TDom]

	// lifecycleMu guards admission and closed state only; Close releases it
	// before waiting so effect callbacks can observe ErrClosed instead of
	// blocking behind a pending writer.
	lifecycleMu sync.Mutex
	closed      bool
	inFlight    sync.WaitGroup
	turnMu      sync.Mutex
	ctrl        TCtrl
	dom         TDom

	actionsMu sync.RWMutex
	actions   map[string]ActionFunc[TCtrl, TDom]

	wakeMu     sync.Mutex
	wakeClosed bool
	wakeQueue  []wakeRequest
	wakeNotify chan struct{}
	wakeStop   chan struct{}

	closeOnce  sync.Once
	workerDone chan struct{}
}

// NewMachine creates a Machine seeded with initialCtrl and initialDomain and
// starts its single background wake worker.
func NewMachine[TCtrl any, TDom any](cfg Config[TCtrl, TDom], initialCtrl TCtrl, initialDomain TDom) *Machine[TCtrl, TDom] {
	m := &Machine[TCtrl, TDom]{
		cfg:        cfg,
		actions:    make(map[string]ActionFunc[TCtrl, TDom]),
		wakeNotify: make(chan struct{}, 1),
		wakeStop:   make(chan struct{}),
		workerDone: make(chan struct{}),
	}
	m.ctrl = m.cloneCtrl(initialCtrl)
	m.dom = m.cloneDomain(initialDomain)
	go m.wakeLoop()
	return m
}

// RegisterAction registers a handler under name before or during operation.
func (m *Machine[TCtrl, TDom]) RegisterAction(name string, handler ActionFunc[TCtrl, TDom]) error {
	if name == "" {
		return ErrInvalidAction
	}
	if handler == nil {
		return ErrNilActionHandler
	}
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	if m.closed {
		return ErrClosed
	}
	m.actionsMu.Lock()
	defer m.actionsMu.Unlock()
	if _, exists := m.actions[name]; exists {
		return fmt.Errorf("%w: %s", ErrDuplicateAction, name)
	}
	m.actions[name] = handler
	return nil
}

// Run executes one action under turnMu. Uncommitted working changes are
// discarded if the handler returns an error or panics; prior cut points remain
// committed.
func (m *Machine[TCtrl, TDom]) Run(ctx context.Context, action string, args ...any) error {
	m.lifecycleMu.Lock()
	if m.closed {
		m.lifecycleMu.Unlock()
		return ErrClosed
	}
	m.inFlight.Add(1)
	m.lifecycleMu.Unlock()
	defer m.inFlight.Done()
	handler, err := m.lookupAction(action)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return m.execute(ctx, action, handler, args...)
}

func (m *Machine[TCtrl, TDom]) execute(ctx context.Context, action string, handler ActionFunc[TCtrl, TDom], args ...any) error {
	m.turnMu.Lock()
	turn := &Turn[TCtrl, TDom]{
		m:      m,
		ctrl:   m.cloneCtrl(m.ctrl),
		dom:    m.cloneDomain(m.dom),
		locked: true,
		active: true,
	}
	defer func() {
		turn.active = false
		if turn.locked {
			turn.locked = false
			m.turnMu.Unlock()
		}
	}()
	if err := handler(ctx, turn, args...); err != nil {
		return err
	}
	m.commitLocked(turn)
	m.traceSuccessLocked(action)
	return nil
}

func (m *Machine[TCtrl, TDom]) lookupAction(action string) (ActionFunc[TCtrl, TDom], error) {
	if action == "" {
		return nil, ErrInvalidAction
	}
	m.actionsMu.RLock()
	handler, ok := m.actions[action]
	m.actionsMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownAction, action)
	}
	return handler, nil
}

// PublishWake enqueues an asynchronous WakeSelf delivery for action and returns
// immediately without running action on the caller's stack frame.
func (m *Machine[TCtrl, TDom]) PublishWake(action string, args ...any) bool {
	if action == "" {
		return false
	}
	m.wakeMu.Lock()
	if m.wakeClosed {
		m.wakeMu.Unlock()
		return false
	}
	m.wakeQueue = append(m.wakeQueue, wakeRequest{
		action: action,
		args:   append([]any(nil), args...),
	})
	m.wakeMu.Unlock()
	select {
	case m.wakeNotify <- struct{}{}:
	default:
	}
	return true
}

// WakeSelf is an alias for PublishWake.
func (m *Machine[TCtrl, TDom]) WakeSelf(action string, args ...any) bool {
	return m.PublishWake(action, args...)
}

// Close stops accepting new runs and wakes, discards queued wakes, waits for
// an in-flight action, and reaps the background wake worker. It is idempotent.
func (m *Machine[TCtrl, TDom]) Close() {
	m.closeOnce.Do(func() {
		m.lifecycleMu.Lock()
		m.closed = true
		m.wakeMu.Lock()
		m.wakeClosed = true
		m.wakeQueue = nil
		m.wakeMu.Unlock()
		close(m.wakeStop)
		m.lifecycleMu.Unlock()
		m.inFlight.Wait()
		<-m.workerDone
	})
}

// Done closes when the background wake worker has exited after Close.
func (m *Machine[TCtrl, TDom]) Done() <-chan struct{} {
	return m.workerDone
}

// Snapshot returns defensive copies of the latest committed control and domain.
func (m *Machine[TCtrl, TDom]) Snapshot() (TCtrl, TDom) {
	m.turnMu.Lock()
	defer m.turnMu.Unlock()
	return m.cloneCtrl(m.ctrl), m.cloneDomain(m.dom)
}

func (m *Machine[TCtrl, TDom]) wakeLoop() {
	defer close(m.workerDone)
	for {
		req, ok := m.popWake()
		if !ok {
			return
		}
		m.runWake(req)
	}
}

func (m *Machine[TCtrl, TDom]) popWake() (wakeRequest, bool) {
	for {
		m.wakeMu.Lock()
		if m.wakeClosed {
			m.wakeMu.Unlock()
			return wakeRequest{}, false
		}
		if len(m.wakeQueue) > 0 {
			req := m.wakeQueue[0]
			m.wakeQueue = m.wakeQueue[1:]
			m.wakeMu.Unlock()
			return req, true
		}
		m.wakeMu.Unlock()
		select {
		case <-m.wakeStop:
			return wakeRequest{}, false
		case <-m.wakeNotify:
		}
	}
}

func (m *Machine[TCtrl, TDom]) runWake(req wakeRequest) {
	defer func() { _ = recover() }()
	_ = m.Run(context.Background(), req.action, req.args...)
}

func (m *Machine[TCtrl, TDom]) commitLocked(turn *Turn[TCtrl, TDom]) {
	if !turn.dirty {
		return
	}
	m.ctrl = m.cloneCtrl(turn.ctrl)
	m.dom = m.cloneDomain(turn.dom)
	turn.dirty = false
}

func (m *Machine[TCtrl, TDom]) traceSuccessLocked(action string) {
	if !traceEnabled {
		return
	}
	EmitTransitionTrace(m.cfg.MachineType, m.cfg.MachineID, action,
		"ctrl", m.ctrl, "domain", m.dom)
}

func (m *Machine[TCtrl, TDom]) cloneCtrl(ctrl TCtrl) TCtrl {
	if m.cfg.CloneCtrl == nil {
		return ctrl
	}
	return m.cfg.CloneCtrl(ctrl)
}

func (m *Machine[TCtrl, TDom]) cloneDomain(dom TDom) TDom {
	if m.cfg.CloneDomain == nil {
		return dom
	}
	return m.cfg.CloneDomain(dom)
}

// Turn is the working snapshot for one action. It is valid only while the
// handler executes; the machine refreshes it after every Effects cut point.
type Turn[TCtrl any, TDom any] struct {
	m      *Machine[TCtrl, TDom]
	ctrl   TCtrl
	dom    TDom
	dirty  bool
	locked bool
	active bool
}

// Control returns a defensive copy of the current working control snapshot.
func (t *Turn[TCtrl, TDom]) Control() TCtrl {
	var zero TCtrl
	if t == nil || t.m == nil || !t.active {
		return zero
	}
	return t.m.cloneCtrl(t.ctrl)
}

// Domain returns a defensive copy of the current working domain snapshot.
func (t *Turn[TCtrl, TDom]) Domain() TDom {
	var zero TDom
	if t == nil || t.m == nil || !t.active {
		return zero
	}
	return t.m.cloneDomain(t.dom)
}

// SetControl stages a working control snapshot for the next commit point.
func (t *Turn[TCtrl, TDom]) SetControl(ctrl TCtrl) {
	if t == nil || t.m == nil || !t.active {
		return
	}
	t.ctrl = t.m.cloneCtrl(ctrl)
	t.dirty = true
}

// SetDomain stages a working domain snapshot for the next commit point.
func (t *Turn[TCtrl, TDom]) SetDomain(dom TDom) {
	if t == nil || t.m == nil || !t.active {
		return
	}
	t.dom = t.m.cloneDomain(dom)
	t.dirty = true
}

// PublishWake stages an asynchronous WakeSelf delivery for this machine.
func (t *Turn[TCtrl, TDom]) PublishWake(action string, args ...any) bool {
	if t == nil || t.m == nil {
		return false
	}
	return t.m.PublishWake(action, args...)
}

// WakeSelf is an alias for Turn.PublishWake.
func (t *Turn[TCtrl, TDom]) WakeSelf(action string, args ...any) bool {
	return t.PublishWake(action, args...)
}

// Cut commits the working snapshot, releases turnMu around effect, then
// re-locks and refreshes the working snapshot from the latest committed state.
func (t *Turn[TCtrl, TDom]) Cut(effect func() error) error {
	if t == nil || t.m == nil {
		return ErrInactiveTurn
	}
	if effect == nil {
		return ErrNilEffect
	}
	_, err := CutValue(t, func() (struct{}, error) {
		return struct{}{}, effect()
	})
	return err
}

// CutValue is the typed generic form of Turn.Cut.
func CutValue[T any, TCtrl any, TDom any](t *Turn[TCtrl, TDom], effect func() (T, error)) (T, error) {
	var zero T
	if t == nil || t.m == nil || !t.active || !t.locked {
		return zero, ErrInactiveTurn
	}
	if effect == nil {
		return zero, ErrNilEffect
	}
	t.m.commitLocked(t)
	t.m.turnMu.Unlock()
	t.locked = false

	defer func() {
		t.m.turnMu.Lock()
		t.locked = true
		t.ctrl = t.m.cloneCtrl(t.m.ctrl)
		t.dom = t.m.cloneDomain(t.m.dom)
		t.dirty = false
	}()
	return effect()
}
