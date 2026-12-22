// Package turnrt provides a pure in-memory controlled state-machine runtime
// with a single turn lock, Effects cut points, an asynchronous WakeSelf queue,
// and optional with_tla transition tracing.
package turnrt

import (
	"context"
	"errors"
	"fmt"
	"reflect"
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
	// ErrReadOnlyMutation rejects mutating operations on a read-only turn.
	ErrReadOnlyMutation = errors.New("turnrt: read-only turn cannot mutate state")
	// ErrReadOnlyAction rejects invoking a read-only action via Run.
	ErrReadOnlyAction = errors.New("turnrt: action is read-only; use RunReadOnly")
	// ErrNotReadOnlyAction rejects invoking a write action via RunReadOnly.
	ErrNotReadOnlyAction = errors.New("turnrt: action is not read-only")
	// ErrNilReadOnlyView rejects a nil read-only view callback.
	ErrNilReadOnlyView = errors.New("turnrt: nil read-only view callback")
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
	// CloneCtrlChecked and CloneDomainChecked are fail-closed clone variants.
	// When set, a clone error aborts the turn before user logic can observe
	// committed state.
	CloneCtrlChecked   func(TCtrl) (TCtrl, error)
	CloneDomainChecked func(TDom) (TDom, error)
	// InvariantHook runs on every dirty transition before state is committed.
	// Returning an error rolls the transition back and fails the action turn.
	InvariantHook func(ctrl TCtrl, dom TDom) error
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
	ctrlPointer bool
	dom         TDom

	actionsMu       sync.RWMutex
	actions         map[string]ActionFunc[TCtrl, TDom]
	readOnlyActions map[string]ActionFunc[TCtrl, TDom]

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
		cfg:             cfg,
		actions:         make(map[string]ActionFunc[TCtrl, TDom]),
		readOnlyActions: make(map[string]ActionFunc[TCtrl, TDom]),
		wakeNotify:      make(chan struct{}, 1),
		wakeStop:        make(chan struct{}),
		workerDone:      make(chan struct{}),
	}
	m.ctrlPointer = reflect.TypeOf((*TCtrl)(nil)).Elem().Kind() == reflect.Pointer
	m.ctrl = m.cloneCtrl(initialCtrl)
	m.dom = m.cloneDomain(initialDomain)
	go m.wakeLoop()
	return m
}

// RegisterAction registers a handler under name before or during operation.
func (m *Machine[TCtrl, TDom]) RegisterAction(name string, handler ActionFunc[TCtrl, TDom]) error {
	return m.registerAction(name, handler, false)
}

// RegisterReadOnlyAction registers a handler that runs against live state with
// no cloning and no commit; any attempted mutation fails the turn.
func (m *Machine[TCtrl, TDom]) RegisterReadOnlyAction(name string, handler ActionFunc[TCtrl, TDom]) error {
	return m.registerAction(name, handler, true)
}

func (m *Machine[TCtrl, TDom]) registerAction(name string, handler ActionFunc[TCtrl, TDom], readOnly bool) error {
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
	if _, exists := m.readOnlyActions[name]; exists {
		return fmt.Errorf("%w: %s", ErrDuplicateAction, name)
	}
	if readOnly {
		m.readOnlyActions[name] = handler
	} else {
		m.actions[name] = handler
	}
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

// RunReadOnly executes one read-only action against live state under turnMu
// with zero cloning and no commit point.
func (m *Machine[TCtrl, TDom]) RunReadOnly(ctx context.Context, action string, args ...any) error {
	m.lifecycleMu.Lock()
	if m.closed {
		m.lifecycleMu.Unlock()
		return ErrClosed
	}
	m.inFlight.Add(1)
	m.lifecycleMu.Unlock()
	defer m.inFlight.Done()
	handler, err := m.lookupReadOnlyAction(action)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return m.executeReadOnly(ctx, action, handler, args...)
}

func (m *Machine[TCtrl, TDom]) execute(ctx context.Context, action string, handler ActionFunc[TCtrl, TDom], args ...any) error {
	m.turnMu.Lock()
	turn := &Turn[TCtrl, TDom]{m: m, locked: true, active: true}
	defer func() {
		if r := recover(); r != nil {
			turn.rollbackLocked()
			turn.active = false
			if turn.locked {
				turn.locked = false
				m.turnMu.Unlock()
			}
			panic(r)
		}
		turn.active = false
		if turn.locked {
			turn.locked = false
			m.turnMu.Unlock()
		}
	}()
	if err := m.resetWorkingLocked(turn); err != nil {
		turn.rollbackLocked()
		return err
	}
	if err := handler(ctx, turn, args...); err != nil {
		turn.rollbackLocked()
		return err
	}
	if turn.violation != nil {
		turn.rollbackLocked()
		return turn.violation
	}
	if err := m.commitLocked(turn); err != nil {
		turn.rollbackLocked()
		return err
	}
	m.traceSuccessLocked(action)
	return nil
}

// ReadOnlyView runs fn under the turn lock against live committed state with
// no cloning and no commit point. It is intended for narrow read-only queries
// that return a derived projection instead of a full snapshot.
func (m *Machine[TCtrl, TDom]) ReadOnlyView(fn func(turn *Turn[TCtrl, TDom]) error) error {
	if fn == nil {
		return ErrNilReadOnlyView
	}
	m.lifecycleMu.Lock()
	if m.closed {
		// Closed machines reject new mutating turns, so the committed state is
		// immutable; a read-only projection remains safe (and mirrors Snapshot).
		m.lifecycleMu.Unlock()
	} else {
		m.inFlight.Add(1)
		m.lifecycleMu.Unlock()
		defer m.inFlight.Done()
	}
	m.turnMu.Lock()
	turn := &Turn[TCtrl, TDom]{
		m:        m,
		ctrl:     m.ctrl,
		dom:      m.dom,
		locked:   true,
		active:   true,
		readOnly: true,
	}
	defer func() {
		turn.active = false
		if turn.locked {
			turn.locked = false
			m.turnMu.Unlock()
		}
	}()
	if err := fn(turn); err != nil {
		return err
	}
	if turn.violation != nil {
		return turn.violation
	}
	return nil
}

func (m *Machine[TCtrl, TDom]) executeReadOnly(ctx context.Context, action string, handler ActionFunc[TCtrl, TDom], args ...any) error {
	m.turnMu.Lock()
	turn := &Turn[TCtrl, TDom]{
		m:        m,
		ctrl:     m.ctrl,
		dom:      m.dom,
		locked:   true,
		active:   true,
		readOnly: true,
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
	if turn.violation != nil {
		return turn.violation
	}
	m.traceSuccessLocked(action)
	return nil
}

func (m *Machine[TCtrl, TDom]) resetWorkingLocked(turn *Turn[TCtrl, TDom]) error {
	turn.tx = &txLog{}
	turn.dirty = false
	turn.violation = nil
	turn.readOnly = false
	turn.domTx = nil
	ctrl := m.ctrl
	if m.ctrlPointer {
		cloned, err := m.cloneCtrlChecked(m.ctrl)
		if err != nil {
			return err
		}
		ctrl = cloned
	}
	turn.ctrl = ctrl
	turn.dom = m.dom
	if tx, ok := any(&turn.dom).(DomainTx); ok {
		tx.BeginTx()
		participant := turn.dom
		turn.domTx, _ = any(&participant).(DomainTx)
		return nil
	}
	dom, err := m.cloneDomainChecked(m.dom)
	if err != nil {
		return err
	}
	turn.dom = dom
	return nil
}

func (m *Machine[TCtrl, TDom]) lookupAction(action string) (ActionFunc[TCtrl, TDom], error) {
	if action == "" {
		return nil, ErrInvalidAction
	}
	m.actionsMu.RLock()
	handler, ok := m.actions[action]
	_, readOnly := m.readOnlyActions[action]
	m.actionsMu.RUnlock()
	if ok {
		return handler, nil
	}
	if readOnly {
		return nil, fmt.Errorf("%w: %s", ErrReadOnlyAction, action)
	}
	return nil, fmt.Errorf("%w: %s", ErrUnknownAction, action)
}

func (m *Machine[TCtrl, TDom]) lookupReadOnlyAction(action string) (ActionFunc[TCtrl, TDom], error) {
	if action == "" {
		return nil, ErrInvalidAction
	}
	m.actionsMu.RLock()
	handler, ok := m.readOnlyActions[action]
	_, writeExists := m.actions[action]
	m.actionsMu.RUnlock()
	if ok {
		return handler, nil
	}
	if writeExists {
		return nil, fmt.Errorf("%w: %s", ErrNotReadOnlyAction, action)
	}
	return nil, fmt.Errorf("%w: %s", ErrUnknownAction, action)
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

func (m *Machine[TCtrl, TDom]) commitLocked(turn *Turn[TCtrl, TDom]) error {
	if turn.dirty && m.cfg.InvariantHook != nil {
		if err := m.cfg.InvariantHook(turn.ctrl, turn.dom); err != nil {
			return err
		}
	}
	turn.commitTxLocked()
	if !turn.dirty {
		return nil
	}
	m.ctrl = turn.ctrl
	m.dom = turn.dom
	turn.dirty = false
	return nil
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

func (m *Machine[TCtrl, TDom]) cloneCtrlChecked(ctrl TCtrl) (TCtrl, error) {
	if m.cfg.CloneCtrlChecked != nil {
		return m.cfg.CloneCtrlChecked(ctrl)
	}
	return m.cloneCtrl(ctrl), nil
}

func (m *Machine[TCtrl, TDom]) cloneDomain(dom TDom) TDom {
	if m.cfg.CloneDomain == nil {
		return dom
	}
	return m.cfg.CloneDomain(dom)
}

func (m *Machine[TCtrl, TDom]) cloneDomainChecked(dom TDom) (TDom, error) {
	if m.cfg.CloneDomainChecked != nil {
		return m.cfg.CloneDomainChecked(dom)
	}
	return m.cloneDomain(dom), nil
}

// DomainTx is implemented by domain states that support transactional undo.
type DomainTx interface {
	BeginTx()
	CommitTx()
	RollbackTx()
}

// Turn is the working snapshot for one action. It is valid only while the
// handler executes; the machine refreshes it after every Effects cut point.
type Turn[TCtrl any, TDom any] struct {
	m         *Machine[TCtrl, TDom]
	ctrl      TCtrl
	dom       TDom
	tx        *txLog
	dirty     bool
	locked    bool
	active    bool
	readOnly  bool
	domTx     DomainTx
	violation error
}

// DomainTransactional reports whether the domain participates in the turn undo
// journal and therefore shares live state with the committed domain.
func (t *Turn[TCtrl, TDom]) DomainTransactional() bool {
	return t.domTx != nil
}

func (t *Turn[TCtrl, TDom]) commitTxLocked() {
	if t.domTx != nil {
		t.domTx.CommitTx()
	}
	if t.tx != nil {
		t.tx.commit()
	}
}

func (t *Turn[TCtrl, TDom]) rollbackLocked() {
	if t.domTx != nil {
		t.domTx.RollbackTx()
	}
	if t.tx != nil {
		t.tx.rollback()
	}
	t.dirty = false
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

// ReadControl returns the live control state for a read-only turn.
func (t *Turn[TCtrl, TDom]) ReadControl() TCtrl {
	var zero TCtrl
	if t == nil || !t.active || !t.readOnly {
		return zero
	}
	return t.ctrl
}

// ReadDomain returns the live domain state for a read-only turn.
func (t *Turn[TCtrl, TDom]) ReadDomain() TDom {
	var zero TDom
	if t == nil || !t.active || !t.readOnly {
		return zero
	}
	return t.dom
}

// WorkControl returns the live working control state for a write turn.
func (t *Turn[TCtrl, TDom]) WorkControl() TCtrl {
	var zero TCtrl
	if t == nil || !t.active || t.readOnly {
		return zero
	}
	return t.ctrl
}

// WorkDomain returns the live working domain state for a write turn.
func (t *Turn[TCtrl, TDom]) WorkDomain() TDom {
	var zero TDom
	if t == nil || !t.active || t.readOnly {
		return zero
	}
	return t.dom
}

// SetControl stages a working control snapshot for the next commit point.
func (t *Turn[TCtrl, TDom]) SetControl(ctrl TCtrl) {
	if t == nil || t.m == nil || !t.active {
		return
	}
	if t.readOnly {
		t.violation = ErrReadOnlyMutation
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
	if t.readOnly {
		t.violation = ErrReadOnlyMutation
		return
	}
	t.dom = t.m.cloneDomain(dom)
	t.dirty = true
}

// SetWorkControl stages a live working control snapshot without cloning.
func (t *Turn[TCtrl, TDom]) SetWorkControl(ctrl TCtrl) {
	if t == nil || t.m == nil || !t.active {
		return
	}
	if t.readOnly {
		t.violation = ErrReadOnlyMutation
		return
	}
	t.ctrl = ctrl
	t.dirty = true
}

// SetWorkDomain stages a live working domain snapshot without cloning.
func (t *Turn[TCtrl, TDom]) SetWorkDomain(dom TDom) {
	if t == nil || t.m == nil || !t.active {
		return
	}
	if t.readOnly {
		t.violation = ErrReadOnlyMutation
		return
	}
	t.dom = dom
	t.dirty = true
}

// PublishWake stages an asynchronous WakeSelf delivery for this machine.
func (t *Turn[TCtrl, TDom]) PublishWake(action string, args ...any) bool {
	if t == nil || t.m == nil {
		return false
	}
	if t.readOnly {
		t.violation = ErrReadOnlyMutation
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
func CutValue[T any, TCtrl any, TDom any](t *Turn[TCtrl, TDom], effect func() (T, error)) (out T, err error) {
	var zero T
	if t == nil || t.m == nil || !t.active || !t.locked {
		return zero, ErrInactiveTurn
	}
	if t.readOnly {
		return zero, ErrReadOnlyMutation
	}
	if effect == nil {
		return zero, ErrNilEffect
	}
	if err := t.m.commitLocked(t); err != nil {
		t.violation = err
		return zero, err
	}
	t.m.turnMu.Unlock()
	t.locked = false

	defer func() {
		t.m.turnMu.Lock()
		t.locked = true
		if resetErr := t.m.resetWorkingLocked(t); resetErr != nil {
			t.violation = resetErr
			if err == nil {
				out = zero
				err = resetErr
			}
		}
	}()
	return effect()
}
