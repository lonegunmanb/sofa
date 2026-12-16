package specgen_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

// harnessSource is the hand-written driver compiled next to the two generated
// files. It is a `main` package so the generated actor can be exercised for real
// against actorrt.MemHarness instead of being asserted via string matching only.
const harnessSource = `package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// The spec-declared payload types and the hand-written persisted domain state
// live next to the spec in production (slice 127). Here they are spelled out so
// the two generated files compile inside this throwaway package.
type Ticket struct {
	ID       string
	Worker   string
	Attempts int
}

type EnqueueRequest struct {
	TicketID string
	WorkerID string
}

type EnqueueResponse struct {
	Queued bool
}

type DispatchRequest struct {
	Reason string
}

type DispatchResponse struct {
	Dispatched bool
	TicketID   string
}

type CancelRequest struct {
	TicketID string
}

type CancelResponse struct {
	Cancelled bool
}

type WorkerDeadEvent struct {
	WorkerID string
}

type WorkerDeadAck struct {
	Requeued bool
}

type SweepRequest struct {
	Reason string
}

type SweepResponse struct {
	Swept int
}

type GateRequest struct {
	TicketID  string
	BlockPing bool
}

type GateResponse struct {
	Claimed bool
}

type PeekQuery struct {
	Index int
}

type PeekSnapshot struct {
	Top   string
	Depth int
}

type TickRequest struct {
	Skip bool
}

type TickResponse struct {
	Epoch uint64
}

type StateQuery struct {
	Deep bool
}

type StateSnapshot struct {
	QueueDepth int
	InFlight   string
	Epoch      uint64
}

// TicketDomain is the hand-written persisted domain state of the actor. It holds
// real state and a deep Clone, so the generated boundary can be verified to
// persist domain transitions and to isolate a rejected branch.
type TicketDomain struct {
	Scratch map[string]int
}

// domainClones counts the deep copies the generated boundary performs, so a test
// can prove a decision method never sees the live persisted domain. It is a
// process global because the domain itself is JSON persisted.
var domainClones atomic.Int64

// Clone deep-copies the domain the way slice 127's MergeDomain does.
func (d TicketDomain) Clone() TicketDomain {
	domainClones.Add(1)
	out := TicketDomain{Scratch: make(map[string]int, len(d.Scratch))}
	for k, v := range d.Scratch {
		out.Scratch[k] = v
	}
	return out
}

func (d TicketDomain) get(key string) int {
	if d.Scratch == nil {
		return 0
	}
	return d.Scratch[key]
}

type fakeDomain struct {
	mu      sync.Mutex
	outcome TicketOutcome
	calls   int
	fail    error
	scratch map[string]int
}

func (d *fakeDomain) IsActorDomainLogic() {}

func (d *fakeDomain) Classify(ctrl TicketCtrl, dom TicketDomain, req *DispatchRequest) (TicketDomain, TicketOutcome, *DispatchResponse, error) {
	d.mu.Lock()
	d.calls++
	outcome, fail := d.outcome, d.fail
	d.scratch = dom.Scratch
	d.mu.Unlock()
	if fail != nil {
		return TicketDomain{}, "", nil, fail
	}
	if dom.Scratch == nil {
		dom.Scratch = map[string]int{}
	}
	dom.Scratch["classify"]++
	if outcome == "" {
		outcome = TicketClaimed
	}
	return dom, outcome, &DispatchResponse{Dispatched: true}, nil
}

func (d *fakeDomain) QueryPeek(ctrl TicketCtrl, dom TicketDomain, req *PeekQuery) (*PeekSnapshot, error) {
	d.mu.Lock()
	d.calls++
	d.scratch = dom.Scratch
	d.mu.Unlock()
	snap := &PeekSnapshot{Depth: len(ctrl.Queue) + dom.get("classify")}
	if req != nil && req.Index >= 0 && req.Index < len(ctrl.Queue) {
		snap.Top = ctrl.Queue[req.Index]
	}
	// A query must never leak a mutation back into the actor.
	if dom.Scratch == nil {
		dom.Scratch = map[string]int{}
	}
	dom.Scratch["peek"]++
	return snap, nil
}

// sawDomainState reports whether the decision method received domain state.
func (d *fakeDomain) sawDomainState() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.scratch != nil
}

func (d *fakeDomain) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

func (d *fakeDomain) setOutcome(outcome TicketOutcome) {
	d.mu.Lock()
	d.outcome = outcome
	d.mu.Unlock()
}

func (d *fakeDomain) setFail(err error) {
	d.mu.Lock()
	d.fail = err
	d.mu.Unlock()
}

type fakeEffects struct {
	mu        sync.Mutex
	claimed   []string
	released  []string
	pingCount int
	touched   int
	seenLease map[string]string
	claimErrs map[string]error
	blockOn   string
	entered   chan struct{}
	gate      chan struct{}
	once      sync.Once
	sm        *actorrt.MemStateManager
}

func (e *fakeEffects) IsActorEffects() {}

func (e *fakeEffects) ClaimSlot(ticketID string) bool {
	if e.blockOn != "" && e.blockOn == ticketID && e.entered != nil {
		e.once.Do(func() { close(e.entered) })
		<-e.gate
	}
	e.mu.Lock()
	e.claimed = append(e.claimed, ticketID)
	e.mu.Unlock()
	return true
}

func (e *fakeEffects) ReleaseSlot(ticketID string) error {
	e.mu.Lock()
	e.released = append(e.released, ticketID)
	e.mu.Unlock()
	return nil
}

func (e *fakeEffects) TryClaim(ticketID string) (bool, error) {
	e.mu.Lock()
	err := e.claimErrs[ticketID]
	e.mu.Unlock()
	if err != nil {
		return false, err
	}
	return true, nil
}

func (e *fakeEffects) Ping() bool {
	e.mu.Lock()
	e.pingCount++
	e.mu.Unlock()
	return true
}

// Touch records what the committed state looked like when the slow call ran: the
// dirty control write staged before the cut point must already be persisted.
func (e *fakeEffects) Touch() {
	e.mu.Lock()
	e.touched++
	sm := e.sm
	e.mu.Unlock()
	if sm == nil {
		return
	}
	env, err := actorrt.LoadEnvelope[TicketCtrl, TicketDomain](context.Background(), sm)
	if err != nil {
		failf("touch load envelope: %v", err)
	}
	leases := make(map[string]string, len(env.Control.Leases))
	for k, v := range env.Control.Leases {
		leases[k] = v
	}
	e.mu.Lock()
	e.seenLease = leases
	e.mu.Unlock()
}

func (e *fakeEffects) snapshot() (claimed, released []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.claimed...), append([]string(nil), e.released...)
}

func (e *fakeEffects) counts() (ping, touch int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.pingCount, e.touched
}

func (e *fakeEffects) seen() map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]string, len(e.seenLease))
	for k, v := range e.seenLease {
		out[k] = v
	}
	return out
}

func failf(format string, args ...any) {
	fmt.Printf("FAIL: "+format+"\n", args...)
	os.Exit(2)
}

func chk(cond bool, format string, args ...any) {
	if !cond {
		failf(format, args...)
	}
}

func newActor(id string, h *actorrt.MemHarness, dom TicketDomainLogic, fx TicketEffects) *TicketActor {
	a := NewTicketActor(id, actorrt.Config[TicketCtrl, TicketDomain]{
		ActorType:         "TicketActor",
		Boundary:          protocol.HandoffBoundary("intake"),
		ReminderScheduler: h.ReminderScheduler(),
		RelayPublisher:    h.Publisher(),
	}, dom, fx)
	a.SetStateManager(h.StateManager())
	return a
}

func envelope(h *actorrt.MemHarness) actorrt.PersistedEnvelope[TicketCtrl, TicketDomain] {
	env, err := actorrt.LoadEnvelope[TicketCtrl, TicketDomain](context.Background(), h.StateManager())
	if err != nil {
		failf("load envelope: %v", err)
	}
	return env
}

func scenarioMultipleMapSet() {
	var want []string
	for run := 0; run < 100; run++ {
		h := actorrt.NewMemHarness()
		dom := &fakeDomain{}
		fx := &fakeEffects{}
		a := newActor("actor-1", h, dom, fx)
		ctx := context.Background()
		for _, tc := range [][2]string{{"t1", "w1"}, {"t2", "w1"}, {"t3", "w2"}} {
			if _, err := a.OnEnqueue(ctx, &EnqueueRequest{TicketID: tc[0], WorkerID: tc[1]}); err != nil {
				failf("enqueue %s: %v", tc[0], err)
			}
		}
		if _, err := a.OnWorkerDead(ctx, &WorkerDeadEvent{WorkerID: "w1"}); err != nil {
			failf("worker dead: %v", err)
		}
		env := envelope(h)
		// ctrl.Epoch++ must be rooted, dirty-tracked and persisted exactly once.
		chk(env.Control.Epoch == 1, "epoch: got %d want 1", env.Control.Epoch)
		chk(env.Control.Tickets["t1"].Worker == "none", "t1 worker: %+v", env.Control.Tickets["t1"])
		chk(env.Control.Tickets["t1"].Attempts == 1, "t1 attempts: %d", env.Control.Tickets["t1"].Attempts)
		chk(env.Control.Tickets["t1-audit"].Worker == "w1", "t1-audit: %+v", env.Control.Tickets["t1-audit"])
		chk(env.Control.Tickets["t2-audit"].Worker == "w1", "t2-audit: %+v", env.Control.Tickets["t2-audit"])
		chk(env.Control.Tickets["t3"].Worker == "w2", "t3 must stay untouched: %+v", env.Control.Tickets["t3"])
		chk(env.Control.Leases["t1"] == "none" && env.Control.Leases["t2"] == "none", "leases: %v", env.Control.Leases)
		var order []string
		for _, e := range env.Outbox {
			if e.TargetMethod == "TicketRequeued" {
				order = append(order, e.TargetActorID)
			}
		}
		chk(reflect.DeepEqual(order, []string{"t1", "t2"}), "requeue order: %v", order)
		if run == 0 {
			want = order
		}
		chk(reflect.DeepEqual(order, want), "outbox order drift on run %d: %v want %v", run, order, want)
		regs := h.ReminderScheduler().RegisteredFor("TicketActor", "actor-1")
		chk(len(regs) == 1 && regs[0] == "reap", "registered reminders: %v", regs)
	}
	fmt.Println("ok multiple_mapset runs=100")
}

func scenarioSweep() {
	h := actorrt.NewMemHarness()
	dom := &fakeDomain{}
	fx := &fakeEffects{}
	a := newActor("actor-sweep", h, dom, fx)
	ctx := context.Background()
	for _, id := range []string{"t1", "t2"} {
		if _, err := a.OnEnqueue(ctx, &EnqueueRequest{TicketID: id, WorkerID: "w1"}); err != nil {
			failf("enqueue %s: %v", id, err)
		}
	}
	resp, err := a.Sweep(ctx, &SweepRequest{Reason: "sweep"})
	if err != nil {
		failf("sweep: %v", err)
	}
	chk(resp != nil && resp.Swept == 1, "sweep resp: %+v", resp)
	env := envelope(h)
	// idx 0 + idx 1
	chk(env.Control.Epoch == 1, "sweep epoch: %d want 1", env.Control.Epoch)
	chk(env.Control.Leases["t1"] == "swept" && env.Control.Leases["t2"] == "swept", "swept leases: %v", env.Control.Leases)
	chk(env.Control.Tickets["t1-sweep"].Worker == "sweep", "t1-sweep: %+v", env.Control.Tickets["t1-sweep"])
	chk(env.Control.Tickets["t2-sweep"].Worker == "sweep", "t2-sweep: %+v", env.Control.Tickets["t2-sweep"])
	// The map range binds the sorted LAST key into ctrl.InFlight.
	chk(env.Control.InFlight == "t2", "inflight after sorted map range: %q", env.Control.InFlight)
	fmt.Println("ok sweep")
}

func scenarioGate() {
	ctx := context.Background()

	// (1) A false left operand must short-circuit the && right operand.
	h := actorrt.NewMemHarness()
	dom := &fakeDomain{}
	fx := &fakeEffects{sm: h.StateManager()}
	a := newActor("actor-gate-1", h, dom, fx)
	if _, err := a.OnEnqueue(ctx, &EnqueueRequest{TicketID: "t1", WorkerID: "w1"}); err != nil {
		failf("enqueue: %v", err)
	}
	resp, err := a.Gate(ctx, &GateRequest{TicketID: "t1", BlockPing: true})
	if err != nil {
		failf("gate blocked: %v", err)
	}
	chk(resp != nil && resp.Claimed, "gate blocked resp: %+v", resp)
	ping, touch := fx.counts()
	chk(ping == 0, "short-circuited && must not run the Effects call, ping count=%d", ping)
	chk(touch == 0, "touch count=%d", touch)
	env := envelope(h)
	chk(env.Control.Leases["t1"] == "gate", "leases after blocked gate: %v", env.Control.Leases)
	chk(env.Control.Epoch == 0, "epoch after blocked gate: %d", env.Control.Epoch)

	// (2) A true condition runs the effect, and the dirty write staged before the
	// cut point is visible to the very next slow call.
	resp, err = a.Gate(ctx, &GateRequest{TicketID: "t2"})
	if err != nil {
		failf("gate open: %v", err)
	}
	ping, touch = fx.counts()
	chk(ping == 1, "ping count after open gate=%d", ping)
	chk(touch == 1, "touch count after open gate=%d", touch)
	seen := fx.seen()
	chk(seen["t2"] == "gate", "the effect must observe the dirty write saved before its cut point: %v", seen)
	env = envelope(h)
	chk(env.Control.Epoch == 1, "epoch after open gate: %d want 1", env.Control.Epoch)
	chk(env.Control.Leases["t2"] == "gate", "leases after open gate: %v", env.Control.Leases)

	// (3) A multi-result Effects call keeps its arity and its error is honoured.
	fx.claimErrs = map[string]error{"t3": errors.New("claim exploded")}
	resp, err = a.Gate(ctx, &GateRequest{TicketID: "t3"})
	if err != nil {
		failf("gate claim error must be handled inside the turn: %v", err)
	}
	chk(resp != nil && !resp.Claimed, "gate claim error resp: %+v", resp)
	env = envelope(h)
	chk(env.Control.Leases["t3"] == "", "a failed claim must not write state: %v", env.Control.Leases)

	// (4) A failed save on a cut point propagates and commits nothing.
	before := envelope(h)
	h.StateManager().FailNextSave = true
	if _, err := a.Gate(ctx, &GateRequest{TicketID: "t4"}); err == nil {
		failf("a failing Save must fail the turn")
	} else if !strings.Contains(err.Error(), "injected save failure") {
		failf("unexpected save failure error: %v", err)
	}
	after := envelope(h)
	chk(reflect.DeepEqual(before.Control, after.Control), "a failed save must not commit state: before=%+v after=%+v", before.Control, after.Control)
	fmt.Println("ok gate")
}

func scenarioBranchFirewall() {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	dom := &fakeDomain{outcome: TicketPending}
	fx := &fakeEffects{}
	a := newActor("actor-2", h, dom, fx)
	sm := h.StateManager()
	if _, err := a.OnEnqueue(ctx, &EnqueueRequest{TicketID: "t1", WorkerID: "w1"}); err != nil {
		failf("enqueue: %v", err)
	}
	// Stage a write that no Save will ever commit: only sm.Flush can discard it.
	if err := sm.Set(ctx, "residue", []byte("staged")); err != nil {
		failf("stage residue: %v", err)
	}
	if !reflect.DeepEqual(sm.Keys(), []string{"residue", actorrt.KeyActorEnvelope}) {
		failf("residue must be staged before the rejected branch: %v", sm.Keys())
	}
	before := envelope(h)
	if _, err := a.Guard(ctx, &GateRequest{TicketID: "reject"}); !errors.Is(err, actorrt.ErrBranchContractViolation) {
		failf("guard: want ErrBranchContractViolation, got %v", err)
	}
	keys := sm.Keys()
	chk(!reflect.DeepEqual(keys, []string{"residue", actorrt.KeyActorEnvelope}), "staged residue survived the BranchRequire firewall: %v", keys)
	chk(reflect.DeepEqual(keys, []string{actorrt.KeyActorEnvelope}), "keys after flush: %v", keys)
	after := envelope(h)
	chk(reflect.DeepEqual(before.Control, after.Control), "a rejected branch must not commit its staged control write: before=%+v after=%+v", before.Control, after.Control)
	chk(after.Control.Leases["reject"] == "", "rejected branch leaked a lease: %v", after.Control.Leases)

	// A plain Require is not a firewall: it must never flush staged state.
	if err := sm.Set(ctx, "residue2", []byte("staged")); err != nil {
		failf("stage residue2: %v", err)
	}
	if _, err := a.Cancel(ctx, nil); !errors.Is(err, actorrt.ErrGuardRejected) {
		failf("cancel: want ErrGuardRejected, got %v", err)
	}
	keys = sm.Keys()
	chk(reflect.DeepEqual(keys, []string{"residue2", actorrt.KeyActorEnvelope}), "a plain Require must not flush staged state: %v", keys)

	snap, err := a.GetState(ctx, &StateQuery{})
	if err != nil {
		failf("get state: %v", err)
	}
	chk(snap.QueueDepth == 1, "queue depth after rejected branch: %d", snap.QueueDepth)
	if _, err := a.Cancel(ctx, &CancelRequest{TicketID: "t1"}); err != nil {
		failf("cancel: %v", err)
	}
	snap, err = a.GetState(ctx, &StateQuery{})
	if err != nil {
		failf("get state 2: %v", err)
	}
	chk(snap.QueueDepth == 0, "queue depth after cancel: %d", snap.QueueDepth)
	env := envelope(h)
	chk(env.Control.Leases["t1"] == "cancelled", "leases: %v", env.Control.Leases)
	fmt.Println("ok branch_firewall")
}

func scenarioSingleFlight() {
	h := actorrt.NewMemHarness()
	dom := &fakeDomain{}
	fx := &fakeEffects{blockOn: "t1", entered: make(chan struct{}), gate: make(chan struct{})}
	a := newActor("actor-3", h, dom, fx)
	ctx := context.Background()
	if _, err := a.OnEnqueue(ctx, &EnqueueRequest{TicketID: "t1", WorkerID: "w1"}); err != nil {
		failf("enqueue t1: %v", err)
	}
	if _, err := a.OnEnqueue(ctx, &EnqueueRequest{TicketID: "t2", WorkerID: "w1"}); err != nil {
		failf("enqueue t2: %v", err)
	}

	type outcome struct {
		resp *DispatchResponse
		err  error
	}
	outerCh := make(chan outcome, 1)
	go func() {
		resp, err := a.TryDispatch(ctx, &DispatchRequest{})
		outerCh <- outcome{resp, err}
	}()

	select {
	case <-fx.entered:
	case <-time.After(20 * time.Second):
		failf("ClaimSlot(t1) was never entered")
	}

	reResp, reErr := a.TryDispatch(ctx, &DispatchRequest{})
	chk(reErr == nil, "re-entrant err: %v", reErr)
	chk(reResp != nil && reResp.Dispatched, "re-entrant coalesced response: %+v", reResp)

	if _, err := a.Cancel(ctx, &CancelRequest{TicketID: "t1"}); err != nil {
		failf("cancel head: %v", err)
	}

	close(fx.gate)
	var got outcome
	select {
	case got = <-outerCh:
	case <-time.After(20 * time.Second):
		failf("TryDispatch never returned")
	}
	chk(got.err == nil, "dispatch err: %v", got.err)
	chk(got.resp != nil && got.resp.Dispatched, "dispatch resp: %+v", got.resp)

	env := envelope(h)
	chk(env.Control.InFlight == "t2", "in-flight: %q", env.Control.InFlight)
	chk(len(env.Control.Queue) == 0, "queue: %v", env.Control.Queue)
	claimed, released := fx.snapshot()
	chk(reflect.DeepEqual(released, []string{"t1"}), "released: %v", released)
	chk(reflect.DeepEqual(claimed, []string{"t1", "t2"}), "claimed: %v", claimed)
	chk(env.Control.Leases["t2"] == "claimed", "leases: %v", env.Control.Leases)
	chk(dom.count() == 2, "domain decisions: %d (the coalesced call must not start a turn)", dom.count())
	fmt.Println("ok single_flight")
}

// scenarioWakeSelfOnly proves the second iteration can only come from WakeSelf:
// this scenario never re-enters TryDispatch, so the sfWake flag is armed solely
// by the released-head branch.
func scenarioWakeSelfOnly() {
	h := actorrt.NewMemHarness()
	dom := &fakeDomain{}
	fx := &fakeEffects{blockOn: "t1", entered: make(chan struct{}), gate: make(chan struct{})}
	a := newActor("actor-wake", h, dom, fx)
	ctx := context.Background()
	if _, err := a.OnEnqueue(ctx, &EnqueueRequest{TicketID: "t1", WorkerID: "w1"}); err != nil {
		failf("enqueue t1: %v", err)
	}
	if _, err := a.OnEnqueue(ctx, &EnqueueRequest{TicketID: "t2", WorkerID: "w1"}); err != nil {
		failf("enqueue t2: %v", err)
	}

	type outcome struct {
		resp *DispatchResponse
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		resp, err := a.TryDispatch(ctx, &DispatchRequest{})
		done <- outcome{resp, err}
	}()
	select {
	case <-fx.entered:
	case <-time.After(20 * time.Second):
		failf("ClaimSlot(t1) was never entered")
	}
	// Cancel the head while the Effects call is in flight: the released path is
	// the only WakeSelf site this turn will reach.
	if _, err := a.Cancel(ctx, &CancelRequest{TicketID: "t1"}); err != nil {
		failf("cancel head: %v", err)
	}
	close(fx.gate)
	var got outcome
	select {
	case got = <-done:
	case <-time.After(20 * time.Second):
		failf("TryDispatch never returned")
	}
	chk(got.err == nil, "dispatch err: %v", got.err)
	env := envelope(h)
	claimed, released := fx.snapshot()
	chk(reflect.DeepEqual(released, []string{"t1"}), "released: %v", released)
	chk(reflect.DeepEqual(claimed, []string{"t1", "t2"}), "only a WakeSelf driven second iteration can dispatch t2: %v", claimed)
	chk(env.Control.InFlight == "t2", "in-flight: %q", env.Control.InFlight)
	chk(dom.count() == 2, "WakeSelf must re-enter the same stack frame exactly once: %d", dom.count())
	fmt.Println("ok wake_self_only")
}

// scenarioNoWakeNoRedispatch is the negative control: a turn that reaches no
// WakeSelf must never run a second iteration.
func scenarioNoWakeNoRedispatch() {
	h := actorrt.NewMemHarness()
	dom := &fakeDomain{}
	fx := &fakeEffects{}
	a := newActor("actor-nowake", h, dom, fx)
	ctx := context.Background()
	if _, err := a.OnEnqueue(ctx, &EnqueueRequest{TicketID: "t1", WorkerID: "w1"}); err != nil {
		failf("enqueue t1: %v", err)
	}
	if _, err := a.TryDispatch(ctx, &DispatchRequest{}); err != nil {
		failf("dispatch: %v", err)
	}
	claimed, released := fx.snapshot()
	chk(reflect.DeepEqual(claimed, []string{"t1"}), "claimed: %v", claimed)
	chk(len(released) == 0, "released: %v", released)
	chk(dom.count() == 1, "a turn without WakeSelf must not re-enter: %d", dom.count())
	env := envelope(h)
	chk(env.Control.InFlight == "t1", "in-flight: %q", env.Control.InFlight)
	fmt.Println("ok no_wake_no_redispatch")
}

// scenarioDomainBoundary verifies the production Domain boundary: the next domain
// returned by a decision method is committed, a rejected branch cannot leak it,
// a Domain error aborts the turn and a query never mutates the persisted domain.
func scenarioDomainBoundary() {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	dom := &fakeDomain{}
	fx := &fakeEffects{}
	a := newActor("actor-dom", h, dom, fx)
	if _, err := a.OnEnqueue(ctx, &EnqueueRequest{TicketID: "t1", WorkerID: "w1"}); err != nil {
		failf("enqueue t1: %v", err)
	}
	if _, err := a.TryDispatch(ctx, &DispatchRequest{}); err != nil {
		failf("dispatch: %v", err)
	}
	env := envelope(h)
	chk(env.Domain.get("classify") == 1, "the next domain returned by Classify must be persisted: %+v", env.Domain)
	chk(domainClones.Load() >= 1,
		"the decision method must receive a deep copy of the persisted domain (clones: %d)", domainClones.Load())

	// A query receives a deep copy: its own mutation must never be persisted.
	before := env.Domain.get("classify")
	beforeClones := domainClones.Load()
	snap, err := a.Peek(ctx, &PeekQuery{Index: 0})
	if err != nil {
		failf("peek: %v", err)
	}
	chk(snap != nil && snap.Depth == 1, "peek snapshot: %+v", snap)
	chk(dom.sawDomainState(), "the domain query must receive the persisted domain state")
	chk(domainClones.Load() > beforeClones, "the domain query must also receive a cloned domain")
	env = envelope(h)
	chk(env.Domain.get("classify") == before, "a query must not persist its domain copy: %d want %d", env.Domain.get("classify"), before)
	chk(env.Domain.get("peek") == 0, "a query mutation leaked into the persisted domain: %+v", env.Domain)

	// A rejected branch must not commit the domain transition either.
	if _, err := a.OnEnqueue(ctx, &EnqueueRequest{TicketID: "t2", WorkerID: "w1"}); err != nil {
		failf("enqueue t2: %v", err)
	}
	dom.setOutcome(TicketPending)
	before = envelope(h).Domain.get("classify")
	if _, err := a.Probe(ctx, &DispatchRequest{}); !errors.Is(err, actorrt.ErrBranchContractViolation) {
		failf("probe: want ErrBranchContractViolation, got %v", err)
	}
	env = envelope(h)
	chk(env.Domain.get("classify") == before, "the rejected branch committed its domain copy: %d want %d", env.Domain.get("classify"), before)

	// A Domain error must abort the turn and persist nothing.
	dom.setOutcome("")
	dom.setFail(errors.New("domain exploded"))
	beforeCtrl := envelope(h).Control
	beforeDom := envelope(h).Domain.get("classify")
	if _, err := a.TryDispatch(ctx, &DispatchRequest{}); err == nil {
		failf("a Domain error must fail the turn")
	} else if !strings.Contains(err.Error(), "domain exploded") {
		failf("unexpected domain error: %v", err)
	}
	env = envelope(h)
	chk(env.Domain.get("classify") == beforeDom, "a failed Domain call committed a domain: %d want %d", env.Domain.get("classify"), beforeDom)
	chk(reflect.DeepEqual(env.Control, beforeCtrl), "a failed Domain call committed control state: %+v want %+v", env.Control, beforeCtrl)
	fmt.Println("ok domain_boundary")
}

// scenarioTick proves a rooted counter update with no other state change is
// still marked dirty and persisted on every turn.
func scenarioTick() {
	h := actorrt.NewMemHarness()
	dom := &fakeDomain{}
	fx := &fakeEffects{}
	a := newActor("actor-tick", h, dom, fx)
	ctx := context.Background()
	for want := uint64(1); want <= 3; want++ {
		resp, err := a.Tick(ctx, &TickRequest{})
		if err != nil {
			failf("tick: %v", err)
		}
		chk(resp != nil && resp.Epoch == want, "tick resp epoch: %+v want %d", resp, want)
		env := envelope(h)
		chk(env.Control.Epoch == want, "a bare ctrl.Epoch++ must be persisted: got %d want %d", env.Control.Epoch, want)
		chk(reflect.DeepEqual(h.StateManager().Keys(), []string{actorrt.KeyActorEnvelope}),
			"the increment must be committed through the actor envelope: %v", h.StateManager().Keys())
	}
	env := envelope(h)
	chk(len(env.Control.Queue) == 0 && len(env.Control.Tickets) == 0 && len(env.Control.Leases) == 0,
		"the counter action must not touch other containers: %+v", env.Control)
	fmt.Println("ok tick")
}

func scenarioSignatures() {
	typ := reflect.TypeOf(&TicketActor{})
	names := make([]string, 0, typ.NumMethod())
	for i := 0; i < typ.NumMethod(); i++ {
		m := typ.Method(i)
		sig := strings.ReplaceAll(m.Type.String(), "main.", "")
		names = append(names, "sig "+m.Name+" "+sig)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Println(n)
	}
	fmt.Println("ok signatures")
}

func main() {
	if len(os.Args) < 2 {
		failf("usage: harness <scenario>")
	}
	switch os.Args[1] {
	case "multiple_mapset":
		scenarioMultipleMapSet()
	case "sweep":
		scenarioSweep()
	case "tick":
		scenarioTick()
	case "gate":
		scenarioGate()
	case "branch_firewall":
		scenarioBranchFirewall()
	case "single_flight":
		scenarioSingleFlight()
	case "wake_self_only":
		scenarioWakeSelfOnly()
	case "no_wake_no_redispatch":
		scenarioNoWakeNoRedispatch()
	case "domain_boundary":
		scenarioDomainBoundary()
	case "signatures":
		scenarioSignatures()
	default:
		failf("unknown scenario %q", os.Args[1])
	}
}
`

var generatedBinary string

func TestMain(m *testing.M) {
	dir, err := buildGeneratedHarness()
	if err != nil {
		fmt.Fprintf(os.Stderr, "generated harness build failed: %v\n", err)
		os.Exit(1)
	}
	generatedBinary = filepath.Join(dir, "harness")
	code := m.Run()
	cleanupDispatchHarness()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

var (
	ticketIROnce   sync.Once
	ticketIRCached *specgen.ActorSpecIR
	ticketIRErr    error
)

func ticketActorIR(t testing.TB) *specgen.ActorSpecIR {
	t.Helper()
	ticketIROnce.Do(func() {
		ir, issues, err := specgen.Check(filepath.Join("testdata", "ticketactor"))
		if err != nil {
			ticketIRErr = fmt.Errorf("specgen.Check: %w", err)
			return
		}
		if len(issues) != 0 {
			ticketIRErr = fmt.Errorf("fixture must be finding-free, got %v", issues)
			return
		}
		ticketIRCached = ir
	})
	if ticketIRErr != nil {
		t.Fatal(ticketIRErr)
	}
	return ticketIRCached
}

// buildGeneratedHarness writes the two generated files plus the hand-written
// driver into a throwaway underscore-prefixed directory inside the module and
// compiles it, so every assertion below runs against compiling Go source.
func buildGeneratedHarness() (string, error) {
	dir, err := os.MkdirTemp("testdata", "_gentmp")
	if err != nil {
		return "", err
	}
	cleanup := func(err error) (string, error) {
		_ = os.RemoveAll(dir)
		return "", err
	}
	ir, issues, err := specgen.Check(filepath.Join("testdata", "ticketactor"))
	if err != nil {
		return cleanup(fmt.Errorf("specgen.Check: %w", err))
	}
	if len(issues) != 0 {
		return cleanup(fmt.Errorf("fixture findings: %v", issues))
	}
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: "main"})
	if err != nil {
		return cleanup(fmt.Errorf("specgen.GenerateGo: %w", err))
	}
	if len(files) != 2 {
		return cleanup(fmt.Errorf("expected 2 generated files, got %d: %v", len(files), keysOf(files)))
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), src, 0o644); err != nil {
			return cleanup(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "harness.go"), []byte(harnessSource), 0o644); err != nil {
		return cleanup(err)
	}
	args := []string{"build"}
	if raceInstrumented {
		// Keep the generated actor and the scenario driver under the same race
		// instrumentation as the parent test binary.
		args = append(args, "-race")
	}
	args = append(args, "-o", "harness", ".")
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return cleanup(fmt.Errorf("go build: %w\n%s", err, out))
	}
	return dir, nil
}

// TestGenGo_GeneratedHarnessMatchesRaceInstrumentation proves the generated
// harness really is race-instrumented when the parent test run is, so a race in
// the generated actor can never hide behind an uninstrumented subprocess.
func TestGenGo_GeneratedHarnessMatchesRaceInstrumentation(t *testing.T) {
	out, err := exec.Command("go", "version", "-m", generatedBinary).CombinedOutput()
	if err != nil {
		t.Fatalf("go version -m: %v\n%s", err, out)
	}
	if got := strings.Contains(string(out), "-race=true"); got != raceInstrumented {
		t.Fatalf("generated harness race instrumentation: got %v want %v\n%s", got, raceInstrumented, out)
	}
}

func keysOf(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func runScenario(t *testing.T, scenario string) string {
	t.Helper()
	if generatedBinary == "" {
		t.Fatalf("generated harness was not built")
	}
	cmd := exec.Command(generatedBinary, scenario)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("harness %s failed: %v\n%s", scenario, err, out)
	}
	return string(out)
}

func generatedFiles(t *testing.T) map[string][]byte {
	t.Helper()
	files, err := specgen.GenerateGo(ticketActorIR(t), specgen.GoGenOptions{Package: "ticketactor"})
	if err != nil {
		t.Fatalf("GenerateGo: %v", err)
	}
	return files
}

func TestGenGo_MultipleMapSetAndBoundedRangeSortedOrder(t *testing.T) {
	out := runScenario(t, "multiple_mapset")
	if !strings.Contains(out, "ok multiple_mapset runs=100") {
		t.Fatalf("harness output: %s", out)
	}
}

func TestGenGo_BranchRequireFirewallBlocksBuggyDomain(t *testing.T) {
	out := runScenario(t, "branch_firewall")
	if !strings.Contains(out, "ok branch_firewall") {
		t.Fatalf("harness output: %s", out)
	}
}

func TestGenGo_SingleFlightCoalescedRespAndCancelHeadAdvancesNextTicket(t *testing.T) {
	out := runScenario(t, "single_flight")
	if !strings.Contains(out, "ok single_flight") {
		t.Fatalf("harness output: %s", out)
	}
}

func TestGenGo_RootedCounterUpdateIsPersisted(t *testing.T) {
	out := runScenario(t, "tick")
	if !strings.Contains(out, "ok tick") {
		t.Fatalf("harness output: %s", out)
	}
}

func TestGenGo_IncDecAndBoundedMultiBindingRange(t *testing.T) {
	out := runScenario(t, "sweep")
	if !strings.Contains(out, "ok sweep") {
		t.Fatalf("harness output: %s", out)
	}
}

func TestGenGo_EffectsLoweringPreservesArityShortCircuitAndCutOrder(t *testing.T) {
	out := runScenario(t, "gate")
	if !strings.Contains(out, "ok gate") {
		t.Fatalf("harness output: %s", out)
	}
}

func TestGenGo_DomainProductionBoundaryPersistsIsolatesAndPropagates(t *testing.T) {
	out := runScenario(t, "domain_boundary")
	if !strings.Contains(out, "ok domain_boundary") {
		t.Fatalf("harness output: %s", out)
	}
}

func TestGenGo_WakeSelfAloneDrivesTheSecondIteration(t *testing.T) {
	out := runScenario(t, "wake_self_only")
	if !strings.Contains(out, "ok wake_self_only") {
		t.Fatalf("harness output: %s", out)
	}
}

func TestGenGo_TurnWithoutWakeSelfNeverRedispatches(t *testing.T) {
	out := runScenario(t, "no_wake_no_redispatch")
	if !strings.Contains(out, "ok no_wake_no_redispatch") {
		t.Fatalf("harness output: %s", out)
	}
}

func TestGenGo_PreservesOnWorkerDeadMethodNameAndPointerSignatures(t *testing.T) {
	out := runScenario(t, "signatures")
	for _, want := range []string{
		"sig OnWorkerDead func(*TicketActor, context.Context, *WorkerDeadEvent) (*WorkerDeadAck, error)",
		"sig OnEnqueue func(*TicketActor, context.Context, *EnqueueRequest) (*EnqueueResponse, error)",
		"sig Cancel func(*TicketActor, context.Context, *CancelRequest) (*CancelResponse, error)",
		"sig TryDispatch func(*TicketActor, context.Context, *DispatchRequest) (*DispatchResponse, error)",
		"sig GetState func(*TicketActor, context.Context, *StateQuery) (*StateSnapshot, error)",
		"sig Type func(*TicketActor) string",
		"sig ID func(*TicketActor) string",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
}

func TestGenGo_GeneratedSourceIsReflectionFreeAndIdiomatic(t *testing.T) {
	files := generatedFiles(t)
	iface, ok := files["domain_iface.gen.go"]
	if !ok {
		t.Fatalf("missing domain_iface.gen.go, got %v", keysOf(files))
	}
	actorSrc, ok := files["ticket_actor.gen.go"]
	if !ok {
		t.Fatalf("missing ticket_actor.gen.go, got %v", keysOf(files))
	}
	body := string(actorSrc)
	for _, want := range []string{
		"// Code generated by sofa-spec-gen. DO NOT EDIT.",
		"nextCtrl.Tickets = actorrt.MapSet(nextCtrl.Tickets,",
		"for _, ticketID := range actorrt.SortedKeys(prevCtrl.Tickets) {",
		"nextCtrl.Epoch = prevCtrl.Epoch + 1",
		"actorrt.ErrBranchContractViolation",
		"actorrt.ErrGuardRejected",
		"a.turnMu.Unlock()",
		"func (a *TicketActor) runTryDispatchOnce(",
		"sfWake_TryDispatch",
		"coalescedTryDispatchResp()",
		// The production Domain boundary: a deep copy in, the next domain out.
		"actorrt.CloneDomain(nextDom)",
		"nextDom = sfDom1",
		"domIn, cloneErr := actorrt.CloneDomain(env0.Domain)",
		"a.logic.QueryPeek(env0.Control, domIn, req)",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("generated actor source missing %q", want)
		}
	}
	ifaceSrc := string(iface)
	for _, want := range []string{
		"// Code generated by sofa-spec-gen. DO NOT EDIT.",
		"type TicketDomainLogic interface",
		"type TicketEffects interface",
		"type TicketOutcome string",
	} {
		if !strings.Contains(ifaceSrc, want) {
			t.Fatalf("generated interface source missing %q", want)
		}
	}
	combined := ifaceSrc + body
	for _, banned := range []string{"reflect.", "actorspec.", "contracts/actors"} {
		if strings.Contains(combined, banned) {
			t.Fatalf("generated source must not contain %q", banned)
		}
	}
}

// qualifiedSupportSource declares everything the qualified fixture's generated
// files reference but do not generate: the spec payload types and the concrete
// Domain/Effects implementations.
const qualifiedSupportSource = `package qualifiedactor

import (
	"time"

	"github.com/lonegunmanb/sofa/nib/actorspec"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

type LeaseRequest struct {
	Worker string
}

type PeekQuery struct {
	Worker string
}

// QualifiedDomain is the hand-written persisted domain state of the actor.
type QualifiedDomain struct{}

func (QualifiedDomain) IsActorDomain() {}

type logic struct{}

func (logic) IsActorDomainLogic() {}

func (logic) Verdict(ctrl QualifiedCtrl, dom QualifiedDomain, req *LeaseRequest) (QualifiedDomain, QualifiedOutcome, *protocol.OutboxEnvelope, error) {
	return dom, QualifiedGranted, nil, nil
}

func (logic) QueryProject(ctrl QualifiedCtrl, dom QualifiedDomain, req *PeekQuery) (*protocol.OutboxEnvelope, error) {
	return nil, nil
}

type effects struct{}

func (effects) IsActorEffects() {}

func (effects) ClaimSlot(worker string) bool { return true }

func (effects) Cooldown(d time.Duration) error { return nil }

var (
	_ QualifiedDomainLogic = logic{}
	_ QualifiedEffects     = effects{}
	_ actorspec.Domain     = QualifiedDomain{}
)
`

// TestGenGo_QualifiedTypesResolveSpecImports proves FR-005: a spec-declared
// qualifier reaches both generated files, and the generated package compiles with
// a qualified pointer RPC, a qualified interface signature and a qualified
// control field.
func TestGenGo_QualifiedTypesResolveSpecImports(t *testing.T) {
	ir, issues, err := specgen.Check(filepath.Join("testdata", "qualifiedactor"))
	if err != nil {
		t.Fatalf("specgen.Check: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("qualified fixture must be finding-free, got %v", issues)
	}
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{})
	if err != nil {
		t.Fatalf("GenerateGo: %v", err)
	}
	iface := string(files["domain_iface.gen.go"])
	for _, want := range []string{
		"import (",
		"\"time\"",
		"Cooldown(p0 time.Duration) error",
		"RenewedAt time.Time",
		"QueryProject(ctrl QualifiedCtrl, dom QualifiedDomain, req *PeekQuery) (*protocol.OutboxEnvelope, error)",
		"\"github.com/lonegunmanb/sofa/nib/protocol\"",
	} {
		if !strings.Contains(iface, want) {
			t.Fatalf("domain_iface.gen.go missing %q:\n%s", want, iface)
		}
	}
	actorSrc := string(files["qualified_actor.gen.go"])
	for _, want := range []string{
		"\"github.com/lonegunmanb/sofa/nib/protocol\"",
		"(ctx context.Context, req *LeaseRequest) (*protocol.OutboxEnvelope, error)",
	} {
		if !strings.Contains(actorSrc, want) {
			t.Fatalf("qualified_actor.gen.go missing %q:\n%s", want, actorSrc)
		}
	}
	compileGeneratedPackage(t, files, qualifiedSupportSource)
}

// compileGeneratedPackage compiles the generated files together with the
// hand-written support code, so every signature assertion above is backed by a
// real build instead of a substring match.
func compileGeneratedPackage(t *testing.T, files map[string][]byte, support string) {
	t.Helper()
	dir, err := os.MkdirTemp("testdata", "_genpkg")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), src, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "support.go"), []byte(support), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cmd := exec.Command("go", "build", ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated package does not compile: %v\n%s", err, out)
	}
}

// TestGenGo_ManualConstructorSkipsNewAndKeepsType proves the constructor=manual
// directive suppresses only the generated New<Actor> factory: the production
// package keeps its own option-based constructor while every generated turn and
// the actor type accessor still exist.
func TestGenGo_ManualConstructorSkipsNewAndKeepsType(t *testing.T) {
	ir, issues, err := specgen.Check(filepath.Join("testdata", "manualctor"))
	if err != nil {
		t.Fatalf("specgen.Check: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("fixture must be finding-free, got %v", issues)
	}
	if !ir.ManualConstructor {
		t.Fatalf("constructor=manual must set ManualConstructor on the IR")
	}
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: "manualctor"})
	if err != nil {
		t.Fatalf("GenerateGo: %v", err)
	}
	actorSrc := string(files["manual_actor.gen.go"])
	if strings.Contains(actorSrc, "func NewManualActor(") {
		t.Fatalf("constructor=manual must not emit NewManualActor:\n%s", actorSrc)
	}
	if !strings.Contains(actorSrc, "func (a *ManualActor) Type() string") {
		t.Fatalf("Type() must still be generated:\n%s", actorSrc)
	}
	if !strings.Contains(actorSrc, "func (a *ManualActor) Ping(ctx context.Context, req *PingRequest) (*PingResponse, error)") {
		t.Fatalf("manual constructor must not change turn signatures:\n%s", actorSrc)
	}
}

// TestGenGo_RejectsUnknownConstructorMode proves the directive fails closed on a
// typo instead of silently falling back to the generated constructor.
func TestGenGo_RejectsUnknownConstructorMode(t *testing.T) {
	_, err := specgen.ParseFile(filepath.Join("testdata", "invalid_constructor", "spec.go"))
	if err == nil {
		t.Fatalf("constructor=automatic must be rejected")
	}
	if !strings.Contains(err.Error(), "constructor") {
		t.Fatalf("error must mention the constructor directive, got %v", err)
	}
}
