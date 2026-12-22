package specgen_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

// dispatchHarnessSource drives the slice-129b fixture: it declares the payload
// types and the persisted domain of the spec, then exercises the generated actor
// against actorrt.MemHarness for real.
const dispatchHarnessSource = `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

type ClaimRequest struct {
	TicketID string
}

type ClaimResponse struct {
	Claimed  bool
	TicketID string
	Reason   string
}

type EnqueueRequest struct {
	TicketID string
}

type EnqueueResponse struct {
	Queued bool
}

type NotifyRequest struct {
	Reason string
}

type NotifyResponse struct {
	Accepted bool
}

type DrainRequest struct {
	Reason string
}

type DrainResponse struct {
	Released bool
}

type RetryReminder struct {
	Name  string
	Epoch uint64
}

type ReminderAck struct {
	Accepted bool
}

// DispatchDomain is the persisted domain state of the actor.
type DispatchDomain struct {
	Hits map[string]int
}

func (d DispatchDomain) Clone() DispatchDomain {
	out := DispatchDomain{Hits: make(map[string]int, len(d.Hits))}
	for k, v := range d.Hits {
		out.Hits[k] = v
	}
	return out
}

type fakeDomain struct {
	outcome ClaimOutcome
}

func (d *fakeDomain) IsActorDomainLogic() {}

func (d *fakeDomain) Assign(ctrl DispatchCtrl, dom DispatchDomain, req *ClaimRequest) (DispatchDomain, ClaimOutcome, *ClaimResponse, error) {
	if dom.Hits == nil {
		dom.Hits = map[string]int{}
	}
	dom.Hits[req.TicketID]++
	outcome := d.outcome
	if outcome == "" {
		outcome = ClaimGranted
	}
	return dom, outcome, &ClaimResponse{Claimed: outcome == ClaimGranted, TicketID: req.TicketID, Reason: "domain-decision"}, nil
}

type fakeEffects struct {
	attempts []string
	outcome  ClaimOutcome
}

func (e *fakeEffects) IsActorEffects() {}

func (e *fakeEffects) Attempt(ticketID string) (ClaimOutcome, error) {
	e.attempts = append(e.attempts, ticketID)
	if e.outcome == "" {
		return ClaimGranted, nil
	}
	return e.outcome, nil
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

func newActor(id string, h *actorrt.MemHarness, dom DispatchDomainLogic, fx DispatchEffects) *DispatchActor {
	return newActorWithRelay(id, h, dom, fx, true)
}

// newActorWithRelay toggles the relay publisher, so the standalone loopback path
// of a cross-method WakeSelf is testable on its own.
func newActorWithRelay(id string, h *actorrt.MemHarness, dom DispatchDomainLogic, fx DispatchEffects, relay bool) *DispatchActor {
	cfg := actorrt.Config[DispatchCtrl, DispatchDomain]{
		ActorType:         "DispatchActor",
		Boundary:          protocol.BoundaryMergeToRun,
		ReminderScheduler: h.ReminderScheduler(),
	}
	if relay {
		cfg.RelayPublisher = h.Publisher()
	}
	a := NewDispatchActor(id, cfg, dom, fx)
	a.SetStateManager(h.StateManager())
	return a
}

func envelope(h *actorrt.MemHarness) actorrt.PersistedEnvelope[DispatchCtrl, DispatchDomain] {
	env, err := actorrt.LoadEnvelope[DispatchCtrl, DispatchDomain](context.Background(), h.StateManager())
	if err != nil {
		failf("load envelope: %v", err)
	}
	return env
}

// scenarioNilRequest proves a pointer request the spec dereferences without an
// explicit nil check is rejected before the turn touches any state.
func scenarioNilRequest() {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	a := newActor("nil", h, &fakeDomain{}, &fakeEffects{})
	if _, err := a.Notify(ctx, nil); err == nil {
		failf("a nil Notify request must be rejected")
	} else if !strings.Contains(err.Error(), "request is nil") {
		failf("nil request error: %v", err)
	}
	chk(len(h.StateManager().Keys()) == 0, "a rejected nil request must not persist anything: %v", h.StateManager().Keys())
	if _, err := a.Notify(ctx, &NotifyRequest{Reason: "ok"}); err != nil {
		failf("notify: %v", err)
	}
	chk(envelope(h).Control.Epoch == 1, "epoch after notify: %d", envelope(h).Control.Epoch)
	resp, err := a.Claim(ctx, &ClaimRequest{TicketID: "t1"})
	if err != nil {
		failf("claim: %v", err)
	}
	chk(resp != nil && resp.Claimed, "claim resp: %+v", resp)
	fmt.Println("ok nil_req")
}

// scenarioOutboxSequence proves the durable message id derives from the
// persisted monotonic sequence instead of the outbox slice length.
func scenarioOutboxSequence() {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	a := newActor("a1", h, &fakeDomain{}, &fakeEffects{})
	if _, err := a.Notify(ctx, &NotifyRequest{Reason: "r1"}); err != nil {
		failf("notify 1: %v", err)
	}
	env := envelope(h)
	head := env.Outbox[0]
	if _, err := a.AckOutbox(ctx, &protocol.AckOutboxReq{MessageID: head.MessageID, Verdict: protocol.AckAccepted}); err != nil {
		failf("ack head: %v", err)
	}
	chk(len(envelope(h).Outbox) == 0, "ack must settle the only row: %+v", envelope(h).Outbox)
	if _, err := a.Notify(ctx, &NotifyRequest{Reason: "r2"}); err != nil {
		failf("notify 2: %v", err)
	}
	env = envelope(h)
	chk(len(env.Outbox) == 1, "outbox rows: %+v", env.Outbox)
	chk(env.Outbox[0].MessageID == "DispatchActor|a1|2", "a settled row must not be re-issued: %q", env.Outbox[0].MessageID)
	chk(env.NextOutboxSeq == 2, "persisted sequence: %d", env.NextOutboxSeq)
	if _, err := a.Enqueue(ctx, &EnqueueRequest{TicketID: "t1"}); err != nil {
		failf("enqueue: %v", err)
	}
	env = envelope(h)
	chk(env.NextOutboxSeq == 3, "persisted sequence after two emits: %d", env.NextOutboxSeq)
	last := env.Outbox[len(env.Outbox)-1]
	chk(last.CorrelationID == "t1", "the fifth Emit argument must become the correlation id: %+v", last)
	chk(last.MessageID == "DispatchActor|a1|3", "message ids must keep advancing: %q", last.MessageID)
	fmt.Println("ok outbox_seq")
}

// scenarioDomainResp proves actorspec.DomainResp forwards the rich response the
// Domain mutation produced instead of the zero response.
func scenarioDomainResp() {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	a := newActor("dom", h, &fakeDomain{}, &fakeEffects{})
	resp, err := a.Claim(ctx, &ClaimRequest{TicketID: "t9"})
	if err != nil {
		failf("claim: %v", err)
	}
	chk(resp != nil, "DomainResp must forward the domain response, got nil")
	chk(resp.TicketID == "t9", "domain response ticket: %q", resp.TicketID)
	chk(resp.Reason == "domain-decision", "domain response reason: %q", resp.Reason)
	chk(resp.Claimed, "domain response claimed: %+v", resp)
	env := envelope(h)
	chk(env.Control.InFlight == "t9", "granted claim must commit ctrl: %+v", env.Control)
	chk(env.Domain.Hits["t9"] == 1, "the next domain must be persisted: %+v", env.Domain)
	fmt.Println("ok domain_resp")
}

// scenarioEvalEffects proves actorspec.Eval lowers an Effects call at its own cut
// point and still drives the exhaustive switch.
func scenarioEvalEffects() {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	fx := &fakeEffects{}
	a := newActor("eval", h, &fakeDomain{}, fx)
	if _, err := a.Enqueue(ctx, &EnqueueRequest{TicketID: "t1"}); err != nil {
		failf("enqueue: %v", err)
	}
	resp, err := a.Drain(ctx, &DrainRequest{})
	if err != nil {
		failf("drain: %v", err)
	}
	chk(resp != nil && resp.Released, "drain resp: %+v", resp)
	chk(len(fx.attempts) == 1 && fx.attempts[0] == "t1", "eval must call the Effects once with the peeked id: %v", fx.attempts)
	env := envelope(h)
	chk(env.Control.InFlight == "t1", "granted drain must commit control state: %+v", env.Control)
	chk(len(env.Control.Pending) == 0, "the peeked key must be removed from the set: %v", env.Control.Pending)

	h2 := actorrt.NewMemHarness()
	fx2 := &fakeEffects{outcome: ClaimDeferred}
	a2 := newActor("eval2", h2, &fakeDomain{}, fx2)
	if _, err := a2.Enqueue(ctx, &EnqueueRequest{TicketID: "t2"}); err != nil {
		failf("enqueue 2: %v", err)
	}
	if _, err := a2.Drain(ctx, &DrainRequest{}); err != nil {
		failf("drain deferred: %v", err)
	}
	regs := h2.ReminderScheduler().RegisteredFor("DispatchActor", "eval2")
	chk(len(regs) == 1 && regs[0] == "drain-retry", "deferred drain must arm the reminder: %v", regs)
	chk(envelope(h2).Control.InFlight == "", "a deferred drain must not commit a claim: %+v", envelope(h2).Control)
	fmt.Println("ok eval_effects")
}

// scenarioDispatchReminder proves the generated router decodes the payload and
// hands it to the action the spec bound to that reminder name.
func scenarioDispatchReminder() {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	a := newActor("rem", h, &fakeDomain{}, &fakeEffects{})
	if _, err := a.Notify(ctx, &NotifyRequest{Reason: "arm"}); err != nil {
		failf("notify: %v", err)
	}
	epoch := envelope(h).Control.Epoch
	raw, err := json.Marshal(RetryReminder{Name: "drain-retry", Epoch: epoch})
	if err != nil {
		failf("marshal: %v", err)
	}
	handled, err := a.DispatchReminder(ctx, "drain-retry", raw)
	chk(err == nil, "dispatch reminder: %v", err)
	chk(handled, "a bound reminder name must be handled")
	chk(envelope(h).Control.Epoch == epoch, "the routed reminder must run its action: %+v", envelope(h).Control)
	handled, err = a.DispatchReminder(ctx, "unknown", raw)
	chk(err == nil, "unknown reminder: %v", err)
	chk(!handled, "an unbound reminder name must not be handled")
	fmt.Println("ok dispatch_reminder")
}

// scenarioWakeLoop proves a cross-method WakeSelf is replayed in-process when no
// relay publisher is wired, so a standalone runtime never loses the wake.
func scenarioWakeLoop() {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	fx := &fakeEffects{}
	a := newActorWithRelay("loop", h, &fakeDomain{}, fx, false)
	if _, err := a.Enqueue(ctx, &EnqueueRequest{TicketID: "t3"}); err != nil {
		failf("enqueue: %v", err)
	}
	chk(len(fx.attempts) == 1 && fx.attempts[0] == "t3", "the cross-method wake must run the target action: %v", fx.attempts)
	env := envelope(h)
	chk(env.Control.InFlight == "t3", "the looped wake must commit its claim: %+v", env.Control)
	chk(len(env.Control.Pending) == 0, "the looped drain must empty the set: %v", env.Control.Pending)
	fmt.Println("ok wake_loop")
}

// scenarioLazyActorID proves the constructor installs the lazy id resolver, so an
// actor whose Dapr id is assigned after construction still writes usable message
// ids.
func scenarioLazyActorID() {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	a := NewDispatchActor("", actorrt.Config[DispatchCtrl, DispatchDomain]{
		ActorType:         "DispatchActor",
		Boundary:          protocol.BoundaryMergeToRun,
		ReminderScheduler: h.ReminderScheduler(),
		RelayPublisher:    h.Publisher(),
	}, &fakeDomain{}, &fakeEffects{})
	a.SetStateManager(h.StateManager())
	a.SetID("late-id")
	if _, err := a.Notify(ctx, &NotifyRequest{Reason: "late"}); err != nil {
		failf("notify: %v", err)
	}
	env := envelope(h)
	chk(len(env.Outbox) == 1, "outbox: %+v", env.Outbox)
	chk(env.Outbox[0].MessageID == "DispatchActor|late-id|1", "the id must be resolved lazily: %q", env.Outbox[0].MessageID)
	chk(env.Outbox[0].SenderActorID == "late-id", "sender id: %q", env.Outbox[0].SenderActorID)
	fmt.Println("ok lazy_id")
}

func main() {
	if len(os.Args) < 2 {
		failf("usage: harness <scenario>")
	}
	switch os.Args[1] {
	case "nil_req":
		scenarioNilRequest()
	case "outbox_seq":
		scenarioOutboxSequence()
	case "domain_resp":
		scenarioDomainResp()
	case "eval_effects":
		scenarioEvalEffects()
	case "dispatch_reminder":
		scenarioDispatchReminder()
	case "wake_loop":
		scenarioWakeLoop()
	case "lazy_id":
		scenarioLazyActorID()
	default:
		failf("unknown scenario %q", os.Args[1])
	}
}
`

var (
	dispatchIROnce    sync.Once
	dispatchIRCached  *specgen.ActorSpecIR
	dispatchIRErr     error
	dispatchGenOnce   sync.Once
	dispatchGenCached map[string][]byte
	dispatchGenErr    error

	dispatchHarnessOnce sync.Once
	dispatchHarnessDir  string
	dispatchHarnessBin  string
	dispatchHarnessErr  error
)

func cleanupDispatchHarness() {
	if dispatchHarnessDir != "" {
		_ = os.RemoveAll(dispatchHarnessDir)
	}
}

func loadDispatchActorIR() (*specgen.ActorSpecIR, error) {
	dispatchIROnce.Do(func() {
		ir, issues, err := specgen.Check(filepath.Join("testdata", "dispatchactor"))
		if err != nil {
			dispatchIRErr = fmt.Errorf("specgen.Check: %w", err)
			return
		}
		if len(issues) != 0 {
			dispatchIRErr = fmt.Errorf("the dispatchactor fixture must be finding-free, got %v", issues)
			return
		}
		dispatchIRCached = ir
	})
	return dispatchIRCached, dispatchIRErr
}

// dispatchGenerated renders the fixture once for the source assertions below.
func dispatchGenerated(t testing.TB) map[string][]byte {
	t.Helper()
	dispatchGenOnce.Do(func() {
		ir, err := loadDispatchActorIR()
		if err != nil {
			dispatchGenErr = err
			return
		}
		files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: "dispatchactor"})
		if err != nil {
			dispatchGenErr = fmt.Errorf("GenerateGo: %w", err)
			return
		}
		dispatchGenCached = files
	})
	if dispatchGenErr != nil {
		t.Fatal(dispatchGenErr)
	}
	return dispatchGenCached
}

// buildDispatchHarness compiles the generated files plus the scenario driver
// once per test binary invocation, so every runtime assertion runs against
// compiling Go source without rebuilding the same binary per scenario.
func buildDispatchHarness(t *testing.T) string {
	t.Helper()
	dispatchHarnessOnce.Do(func() {
		ir, err := loadDispatchActorIR()
		if err != nil {
			dispatchHarnessErr = err
			return
		}
		dir, err := os.MkdirTemp("", "_gen129b")
		if err != nil {
			dispatchHarnessErr = fmt.Errorf("temp dir: %w", err)
			return
		}
		if err := initTempGoModule(dir); err != nil {
			_ = os.RemoveAll(dir)
			dispatchHarnessErr = fmt.Errorf("temp module: %w", err)
			return
		}
		dispatchHarnessDir = dir
		files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: "main"})
		if err != nil {
			dispatchHarnessErr = fmt.Errorf("specgen.GenerateGo: %w", err)
			return
		}
		for name, src := range files {
			if err := os.WriteFile(filepath.Join(dir, name), src, 0o644); err != nil {
				dispatchHarnessErr = fmt.Errorf("write %s: %w", name, err)
				return
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "harness.go"), []byte(dispatchHarnessSource), 0o644); err != nil {
			dispatchHarnessErr = fmt.Errorf("write harness: %w", err)
			return
		}
		binName := "harness"
		if runtime.GOOS == "windows" {
			binName += ".exe"
		}
		args := []string{"build"}
		if raceInstrumented {
			args = append(args, "-race")
		}
		args = append(args, "-o", binName, ".")
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			dispatchHarnessErr = fmt.Errorf("generated dispatch harness does not compile: %w\n%s", err, out)
			return
		}
		dispatchHarnessBin = filepath.Join(dir, binName)
	})
	if dispatchHarnessErr != nil {
		t.Fatal(dispatchHarnessErr)
	}
	return dispatchHarnessBin
}

// runDispatchScenario builds the harness and runs one scenario in it.
func runDispatchScenario(t *testing.T, scenario string) string {
	t.Helper()
	bin := buildDispatchHarness(t)
	out, err := exec.Command(bin, scenario).CombinedOutput()
	if err != nil {
		t.Fatalf("harness %s failed: %v\n%s", scenario, err, out)
	}
	return string(out)
}

// TestGenGo_Slice129bNilRequestGuard proves a pointer request the spec
// dereferences without its own nil check is rejected by the generated turn.
func TestGenGo_Slice129bNilRequestGuard(t *testing.T) {
	t.Parallel()
	actor := string(dispatchGenerated(t)["dispatch_actor.gen.go"])
	if !strings.Contains(actor, `errors.New("DispatchActor: Notify request is nil")`) {
		t.Fatalf("Notify dereferences req without a nil guard:\n%s", actor)
	}
	if strings.Contains(actor, `errors.New("DispatchActor: Claim request is nil")`) {
		t.Fatalf("a spec that asserts req != nil must keep its own guard:\n%s", actor)
	}
	out := runDispatchScenario(t, "nil_req")
	if !strings.Contains(out, "ok nil_req") {
		t.Fatalf("harness output: %s", out)
	}
}

// TestGenGo_Slice129bMonotonicOutboxSequence proves the message id comes from the
// persisted sequence rather than the outbox slice length.
func TestGenGo_Slice129bMonotonicOutboxSequence(t *testing.T) {
	t.Parallel()
	actor := string(dispatchGenerated(t)["dispatch_actor.gen.go"])
	if !strings.Contains(actor, "nextOutboxSeq := env0.NextOutboxSeq") {
		t.Fatalf("the turn must seed the outbox sequence from the envelope:\n%s", actor)
	}
	if strings.Contains(actor, "strconv.Itoa(len(nextOutbox))") {
		t.Fatalf("a slice-length message id collides after a settled row:\n%s", actor)
	}
	if !strings.Contains(actor, "NextOutboxSeq: nextSeq") {
		t.Fatalf("saveEnvelope must persist the allocated sequence:\n%s", actor)
	}
	out := runDispatchScenario(t, "outbox_seq")
	if !strings.Contains(out, "ok outbox_seq") {
		t.Fatalf("harness output: %s", out)
	}
}

// TestGenGo_Slice129bDomainRespForward proves actorspec.DomainResp forwards the
// rich response of the preceding Domain mutation.
func TestGenGo_Slice129bDomainRespForward(t *testing.T) {
	t.Parallel()
	actor := string(dispatchGenerated(t)["dispatch_actor.gen.go"])
	if !strings.Contains(actor, "return sfResp1, nil") {
		t.Fatalf("the turn must return the Domain response sink:\n%s", actor)
	}
	out := runDispatchScenario(t, "domain_resp")
	if !strings.Contains(out, "ok domain_resp") {
		t.Fatalf("harness output: %s", out)
	}
}

// TestGenGo_Slice129bEvalEffectsCutPoint proves actorspec.Eval lowers an Effects
// call at its own cut point and keeps the exhaustive switch.
func TestGenGo_Slice129bEvalEffectsCutPoint(t *testing.T) {
	t.Parallel()
	actor := string(dispatchGenerated(t)["dispatch_actor.gen.go"])
	if !strings.Contains(actor, "sfEval1, sfEvalErr1 := a.fx.Attempt(") {
		t.Fatalf("the Eval-wrapped Effects call must bind one temp per result:\n%s", actor)
	}
	if !strings.Contains(actor, "outcome := sfEval1") {
		t.Fatalf("the switch must read the lowered temp:\n%s", actor)
	}
	out := runDispatchScenario(t, "eval_effects")
	if !strings.Contains(out, "ok eval_effects") {
		t.Fatalf("harness output: %s", out)
	}
}

// TestGenGo_Slice129bDispatchReminderRouter proves the generated router decodes
// the payload and fails closed on an unbound reminder name.
func TestGenGo_Slice129bDispatchReminderRouter(t *testing.T) {
	t.Parallel()
	actor := string(dispatchGenerated(t)["dispatch_actor.gen.go"])
	if !strings.Contains(actor, "func (a *DispatchActor) DispatchReminder(ctx context.Context, reminderName string, raw []byte) (bool, error)") {
		t.Fatalf("the reminder router is missing:\n%s", actor)
	}
	if strings.Count(actor, `case "drain-retry":`) != 1 {
		t.Fatalf("the reminder switch must not repeat a case:\n%s", actor)
	}
	if !strings.Contains(actor, "if err := json.Unmarshal(raw, &req); err != nil {") {
		t.Fatalf("the router must decode the reminder payload:\n%s", actor)
	}
	out := runDispatchScenario(t, "dispatch_reminder")
	if !strings.Contains(out, "ok dispatch_reminder") {
		t.Fatalf("harness output: %s", out)
	}
}

// TestGenGo_Slice129bCrossMethodWakeSelfLoopback proves a cross-method WakeSelf
// survives a runtime with no relay publisher.
func TestGenGo_Slice129bCrossMethodWakeSelfLoopback(t *testing.T) {
	t.Parallel()
	actor := string(dispatchGenerated(t)["dispatch_actor.gen.go"])
	if !strings.Contains(actor, "sfLoop_Drain bool") {
		t.Fatalf("the loopback flag must be declared:\n%s", actor)
	}
	if !strings.Contains(actor, "defer a.drainWakeLoop(ctx)") {
		t.Fatalf("the exported turn must drain the queued loopback wake:\n%s", actor)
	}
	if !strings.Contains(actor, "if a.rt.Config().RelayPublisher != nil {") {
		t.Fatalf("the wake must prefer the relay publisher and fall back to the loop:\n%s", actor)
	}
	out := runDispatchScenario(t, "wake_loop")
	if !strings.Contains(out, "ok wake_loop") {
		t.Fatalf("harness output: %s", out)
	}
}

// TestGenGo_Slice129bExportedAckOutboxAndLazyActorID proves the actor exposes the
// runtime ack adapter and resolves its Dapr id lazily.
func TestGenGo_Slice129bExportedAckOutboxAndLazyActorID(t *testing.T) {
	t.Parallel()
	actor := string(dispatchGenerated(t)["dispatch_actor.gen.go"])
	if !strings.Contains(actor, "func (a *DispatchActor) AckOutbox(ctx context.Context, req *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error)") {
		t.Fatalf("the exported AckOutbox adapter is missing:\n%s", actor)
	}
	if !strings.Contains(actor, "cfg.ActorIDFunc = a.ID") {
		t.Fatalf("the constructor must install the lazy id resolver:\n%s", actor)
	}
	if !strings.Contains(actor, "a.rt = actorrt.NewRuntime(actorID, cfg)") {
		t.Fatalf("the runtime must be built after the resolver is installed:\n%s", actor)
	}
	out := runDispatchScenario(t, "lazy_id")
	if !strings.Contains(out, "ok lazy_id") {
		t.Fatalf("harness output: %s", out)
	}
}
