package specgen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

func checkFixture(t *testing.T, dir string) *specgen.ActorSpecIR {
	t.Helper()
	ir, issues, err := specgen.Check(dir)
	if err != nil {
		t.Fatalf("specgen.Check(%s): %v", dir, err)
	}
	if len(issues) != 0 {
		t.Fatalf("fixture %s must be finding-free, got %v", dir, issues)
	}
	return ir
}

// TestGenerateTLA_ProbeDiscoveryRequiresNonceField proves a numeric map ctrl
// field without a *Nonce name is never mistaken for the probe-nonce channel:
// the old fallback silently injected probes into an unrelated counter map.
func TestGenerateTLA_ProbeDiscoveryRequiresNonceField(t *testing.T) {
	t.Parallel()

	ir := checkFixture(t, filepath.Join("testdata", "memoryvalid"))
	module, _, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("GenerateTLA: %v", err)
	}
	text := string(module)
	if strings.Contains(text, "ProbeSet ==") {
		t.Fatalf("numeric map without a *Nonce name must not become the probe channel:\n%s", text)
	}
	if strings.Contains(text, "probes \\subseteq ProbeSet") {
		t.Fatalf("probe channel bounds must not be emitted without an explicit *Nonce field:\n%s", text)
	}
	if !strings.Contains(text, "CanonicalizeState(raw, nextProbes, nextReminders) ==\n  raw") {
		t.Fatalf("without a probe channel the canonicalizer must be a no-op:\n%s", text)
	}
}

func TestParser_RuntimeDirective(t *testing.T) {
	t.Parallel()

	base, err := os.ReadFile(filepath.Join("testdata", "memoryvalid", "spec.go"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	cases := []struct {
		name    string
		old     string
		repl    string
		want    string
		wantErr string
	}{
		{name: "default actor when omitted", old: " runtime=memory", repl: "", want: specgen.RuntimeActor},
		{name: "explicit actor", old: "runtime=memory", repl: "runtime=actor", want: specgen.RuntimeActor},
		{name: "explicit memory", old: "runtime=memory", repl: "runtime=memory", want: specgen.RuntimeMemory},
		{name: "unsupported fails closed", old: "runtime=memory", repl: "runtime=fast", wantErr: "runtime=fast is unsupported"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, err := os.MkdirTemp("testdata", "runtime-")
			if err != nil {
				t.Fatalf("temp fixture dir: %v", err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			body := strings.Replace(string(base), tc.old, tc.repl, 1)
			if body == string(base) && tc.old != tc.repl {
				t.Fatalf("fixture did not contain %q", tc.old)
			}
			if err := os.WriteFile(filepath.Join(dir, "spec.go"), []byte(body), 0o600); err != nil {
				t.Fatalf("write spec: %v", err)
			}
			ir, _, err := specgen.Check(dir)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Check error = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("specgen.Check: %v", err)
			}
			if ir.Runtime != tc.want {
				t.Fatalf("Runtime = %q, want %q", ir.Runtime, tc.want)
			}
		})
	}
}

// TestGenerateGo_MemoryBackend proves runtime=memory emits a pure turnrt-backed
// state machine with no Dapr imports and no synchronous wake drain loop, while
// keeping the actor runtime as the default byte-compatible path.
func TestGenerateGo_MemoryBackend(t *testing.T) {
	t.Parallel()

	ir := checkFixture(t, filepath.Join("testdata", "memoryvalid"))
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: ir.Package})
	if err != nil {
		t.Fatalf("GenerateGo memory: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("memory backend must emit exactly 2 files, got %d: %v", len(files), fileNames(files))
	}
	if _, ok := files[specgen.GoIfaceFileName]; !ok {
		t.Fatalf("missing %s in %v", specgen.GoIfaceFileName, fileNames(files))
	}
	const machineFile = "turn_gate_machine.gen.go"
	machine, ok := files[machineFile]
	if !ok {
		t.Fatalf("missing %s in %v", machineFile, fileNames(files))
	}
	body := string(machine)
	for _, want := range []string{
		`"github.com/lonegunmanb/sofa/nib/turnrt"`,
		`"github.com/lonegunmanb/sofa/nib/actorrt"`,
		"turnrt.NewMachine",
		"RegisterAction",
		"PublishWake",
		"turn.Cut(",
		"actorrt.ErrGuardRejected",
		"actorrt.ErrBranchContractViolation",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("memory machine must contain %q:\n%s", want, body)
		}
	}
	for _, forbidden := range []string{
		"github.com/dapr/",
		"drainWakeLoop",
		"session.WakeSelf",
		"turn.PublishWake(",
	} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("memory machine must not contain %q:\n%s", forbidden, body)
		}
	}
	if got := strings.Count(body, "PublishWake("); got != 1 {
		t.Fatalf("same-action wake and coalesced arrivals must share one pending publish, got %d PublishWake calls:\n%s", got, body)
	}
	if !strings.Contains(body, "a.sfWake_Advance = true") {
		t.Fatalf("same-action WakeSelf must set the SingleFlight pending flag:\n%s", body)
	}

	actorIR := checkFixture(t, filepath.Join("testdata", "nibvalid"))
	actorFiles, err := specgen.GenerateGo(actorIR, specgen.GoGenOptions{Package: actorIR.Package})
	if err != nil {
		t.Fatalf("GenerateGo actor: %v", err)
	}
	actorBody := ""
	for name, data := range actorFiles {
		if name != specgen.GoIfaceFileName {
			actorBody = string(data)
		}
	}
	if strings.Contains(actorBody, "nib/turnrt") {
		t.Fatalf("default actor backend must not import nib/turnrt:\n%s", actorBody)
	}
}

func fileNames(files map[string][]byte) []string {
	out := make([]string, 0, len(files))
	for name := range files {
		out = append(out, name)
	}
	return out
}

const memoryCompanionTypes = `package memoryvalid

import "github.com/lonegunmanb/sofa/nib/actorspec"

type AdvanceRequest struct {
	WorkerID string
}

type AdvanceResponse struct {
	Advanced bool
}

type GateStateRequest struct {
	WorkerID string
}

type GateStateResponse struct {
	Step   int
	Closed bool
}

type DrainRequest struct{}

type DrainResponse struct {
	Drained bool
}

type TurnGateDomain interface {
	actorspec.Domain
	Clone() TurnGateDomain
}
`

const memoryBehaviorHarness = `package memoryvalid

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/turnrt"
)

type harnessDomain struct{}

func (harnessDomain) IsActorDomain() {}

func (harnessDomain) Clone() TurnGateDomain { return harnessDomain{} }

type harnessLogic struct{}

func (harnessLogic) IsActorDomainLogic() {}

func (harnessLogic) Classify(ctrl TurnGateCtrl, dom TurnGateDomain, req AdvanceRequest) (TurnGateDomain, TurnGateOutcome, AdvanceResponse, error) {
	if dom == nil {
		dom = harnessDomain{}
	}
	return dom, TurnGateAdvanced, AdvanceResponse{}, nil
}

func (harnessLogic) RecordAdvance(ctrl TurnGateCtrl, dom TurnGateDomain, req AdvanceRequest) (TurnGateDomain, AdvanceResponse, error) {
	if dom == nil {
		dom = harnessDomain{}
	}
	return dom, AdvanceResponse{}, nil
}

type harnessEffects struct {
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	ids     []string
	current int32
	peak    int32
}

func (f *harnessEffects) IsActorEffects() {}

func (f *harnessEffects) Acquire(workerID string) bool {
	cur := atomic.AddInt32(&f.current, 1)
	for {
		old := atomic.LoadInt32(&f.peak)
		if cur <= old || atomic.CompareAndSwapInt32(&f.peak, old, cur) {
			break
		}
	}
	f.mu.Lock()
	f.ids = append(f.ids, workerID)
	idx := len(f.ids)
	f.mu.Unlock()
	if idx == 1 {
		select {
		case f.entered <- struct{}{}:
		default:
		}
		<-f.release
	}
	atomic.AddInt32(&f.current, -1)
	return idx == 1
}

func waitWakeBarrier(t *testing.T, actor *TurnGateActor) {
	t.Helper()
	done := make(chan struct{})
	if err := actor.rt.RegisterAction("TestFIFOBarrier", func(_ context.Context, _ *turnrt.Turn[TurnGateCtrl, TurnGateDomain], _ ...any) error {
		close(done)
		return nil
	}); err != nil {
		t.Fatalf("register FIFO barrier action: %v", err)
	}
	if !actor.rt.PublishWake("TestFIFOBarrier") {
		t.Fatal("queue FIFO barrier wake")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("wake queue barrier did not complete")
	}
}

func TestMemorySingleFlightCoalescesAndCarriesWakeRequest(t *testing.T) {
	fx := &harnessEffects{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	actor, err := NewTurnGateActor(turnrt.Config[TurnGateCtrl, TurnGateDomain]{}, harnessLogic{}, fx)
	if err != nil {
		t.Fatalf("NewTurnGateActor: %v", err)
	}
	defer actor.Close()

	type result struct {
		resp AdvanceResponse
		err  error
	}
	first := make(chan result, 1)
	go func() {
		resp, err := actor.Advance(context.Background(), AdvanceRequest{WorkerID: "w1"})
		first <- result{resp: resp, err: err}
	}()
	select {
	case <-fx.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first Acquire did not start")
	}
	second := make(chan result, 1)
	go func() {
		resp, err := actor.Advance(context.Background(), AdvanceRequest{WorkerID: "w1"})
		second <- result{resp: resp, err: err}
	}()
	select {
	case got := <-second:
		if got.err != nil {
			t.Fatalf("coalesced Advance: %v", got.err)
		}
		if got.resp.Advanced {
			t.Fatalf("coalesced caller must observe zero response, got %+v", got.resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("coalesced caller blocked on in-flight SingleFlight turn")
	}
	if peak := atomic.LoadInt32(&fx.peak); peak != 1 {
		t.Fatalf("overlapping Effects execution: peak concurrent Acquire = %d", peak)
	}
	close(fx.release)
	select {
	case got := <-first:
		if got.err != nil {
			t.Fatalf("first Advance: %v", got.err)
		}
		if !got.resp.Advanced {
			t.Fatalf("first Advance response = %+v, want Advanced", got.resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first Advance did not finish")
	}
	waitWakeBarrier(t, actor)
	fx.mu.Lock()
	ids := append([]string(nil), fx.ids...)
	fx.mu.Unlock()
	if len(ids) != 2 {
		t.Fatalf("expected exactly initial and follow-up Acquire calls, got %v", ids)
	}
	for _, id := range ids {
		if id != "w1" {
			t.Fatalf("wake dropped active request: Acquire ids = %v", ids)
		}
	}
}

type panicEffects struct {
	calls int32
}

func (f *panicEffects) IsActorEffects() {}

func (f *panicEffects) Acquire(workerID string) bool {
	n := atomic.AddInt32(&f.calls, 1)
	if n == 1 {
		return true
	}
	if n == 2 {
		panic("acquire failed in background wake")
	}
	return false
}

func TestMemorySingleFlightRecoversAfterWakePanic(t *testing.T) {
	fx := &panicEffects{}
	actor, err := NewTurnGateActor(turnrt.Config[TurnGateCtrl, TurnGateDomain]{}, harnessLogic{}, fx)
	if err != nil {
		t.Fatalf("NewTurnGateActor: %v", err)
	}
	defer actor.Close()
	resp, err := actor.Advance(context.Background(), AdvanceRequest{WorkerID: "w1"})
	if err != nil || !resp.Advanced {
		t.Fatalf("initial Advance = (%+v, %v), want Advanced", resp, err)
	}
	waitWakeBarrier(t, actor)
	if calls := atomic.LoadInt32(&fx.calls); calls != 2 {
		t.Fatalf("background wake must run and panic once before retry: Acquire calls = %d", calls)
	}
	resp, err = actor.Advance(context.Background(), AdvanceRequest{WorkerID: "w1"})
	if err != nil {
		t.Fatalf("retry Advance after recovered panic: %v", err)
	}
	if !resp.Advanced {
		t.Fatalf("stale SingleFlight admission coalesced retry after recovered panic: %+v", resp)
	}
	if calls := atomic.LoadInt32(&fx.calls); calls != 3 {
		t.Fatalf("retry after recovered panic skipped Effects execution: Acquire calls = %d", calls)
	}
}
`

const memoryCompileHarness = `package memoryvalid

import "testing"

func TestGeneratedCompiles(t *testing.T) {}
`

func writeMemoryFixturePackage(t *testing.T, specBody, harness string) (string, map[string][]byte) {
	t.Helper()
	dir, err := os.MkdirTemp("testdata", "memrun-")
	if err != nil {
		t.Fatalf("temp fixture dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	specDir := filepath.Join(dir, "specsrc")
	if err := os.MkdirAll(specDir, 0o755); err != nil {
		t.Fatalf("mkdir specsrc: %v", err)
	}
	if err := os.WriteFile(filepath.Join(specDir, "spec.go"), []byte(specBody), 0o600); err != nil {
		t.Fatalf("write spec: %v", err)
	}
	ir, issues, err := specgen.Check(specDir)
	if err != nil {
		t.Fatalf("specgen.Check: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("fixture findings: %v", issues)
	}
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: ir.Package})
	if err != nil {
		t.Fatalf("GenerateGo: %v", err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatalf("write generated %s: %v", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "types.go"), []byte(memoryCompanionTypes), 0o600); err != nil {
		t.Fatalf("write companion types: %v", err)
	}
	if harness != "" {
		if err := os.WriteFile(filepath.Join(dir, "harness_test.go"), []byte(harness), 0o600); err != nil {
			t.Fatalf("write harness: %v", err)
		}
	}
	return dir, files
}

func runGeneratedGoTest(t *testing.T, dir string) {
	t.Helper()
	args := []string{"test", "-count=1"}
	if os.Getenv("CGO_ENABLED") != "0" {
		args = append(args, "-race")
	}
	args = append(args, ".")
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("generated package go test failed: %v\n%s", err, out)
	}
}

// TestGenerateGo_MemorySingleFlightWakeBehavior compiles and runs the generated
// memory machine, proving concurrent callers coalesce while Effects is in
// flight and the same-action wake carries the active request.
func TestGenerateGo_MemorySingleFlightWakeBehavior(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "memoryvalid", "spec.go"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	dir, _ := writeMemoryFixturePackage(t, string(base), memoryBehaviorHarness)
	runGeneratedGoTest(t, dir)
}

// TestGenerateGo_MemoryWakeAliasAndInvalidTarget proves On-prefix wake aliases
// resolve to the canonical registered method and unmapped targets fail closed.
func TestGenerateGo_MemoryWakeAliasAndInvalidTarget(t *testing.T) {
	t.Parallel()

	base, err := os.ReadFile(filepath.Join("testdata", "memoryvalid", "spec.go"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	aliased := strings.Replace(string(base), "method=Advance ", "method=OnAdvance ", 1)
	if aliased == string(base) {
		t.Fatal("fixture did not contain method=Advance")
	}
	dir, _ := writeMemoryFixturePackage(t, aliased, memoryCompileHarness)
	cmd := exec.Command("go", "test", "-count=1", ".")
	cmd.Dir = dir
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("aliased wake fixture failed to compile: %v\n%s", runErr, out)
	}
	ir, issues, err := specgen.Check(filepath.Join(dir, "specsrc"))
	if err != nil || len(issues) != 0 {
		t.Fatalf("Check aliased fixture: ir=%v issues=%v err=%v", ir, issues, err)
	}
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: ir.Package})
	if err != nil {
		t.Fatalf("GenerateGo aliased: %v", err)
	}
	machine := string(files["turn_gate_machine.gen.go"])
	if !strings.Contains(machine, `RegisterAction("OnAdvance"`) {
		t.Fatalf("alias target must register canonical method OnAdvance:\n%s", machine)
	}
	if !strings.Contains(machine, `PublishWake("OnAdvance", req)`) {
		t.Fatalf("alias wake must publish canonical method with current request:\n%s", machine)
	}

	bad := strings.Replace(string(base), `s.WakeSelf("Advance", "acquired")`, `s.WakeSelf("Missing", "acquired")`, 1)
	if bad == string(base) {
		t.Fatal("fixture did not contain WakeSelf call")
	}
	badDir, err := os.MkdirTemp("testdata", "membad-")
	if err != nil {
		t.Fatalf("temp bad fixture: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(badDir) })
	if err := os.WriteFile(filepath.Join(badDir, "spec.go"), []byte(bad), 0o600); err != nil {
		t.Fatalf("write bad spec: %v", err)
	}
	badIR, _, err := specgen.Check(badDir)
	if err != nil {
		t.Fatalf("Check bad fixture: %v", err)
	}
	if _, err := specgen.GenerateGo(badIR, specgen.GoGenOptions{Package: badIR.Package}); err == nil || !strings.Contains(err.Error(), "targets no single-flight action") {
		t.Fatalf("invalid WakeSelf target error = %v, want fail-closed diagnostic", err)
	}
}

// TestGenerateGo_MemoryWakeReasonLocalCompiles proves a spec-local wake reason
// variable is consumed by generated code rather than failing the Go compiler.
func TestGenerateGo_MemoryWakeReasonLocalCompiles(t *testing.T) {
	t.Parallel()

	base, err := os.ReadFile(filepath.Join("testdata", "memoryvalid", "spec.go"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	body := strings.Replace(
		string(base),
		`s.WakeSelf("Advance", "acquired")`,
		"reason := \"acquired\"\n\t\t\ts.WakeSelf(\"Advance\", reason)",
		1,
	)
	if body == string(base) {
		t.Fatal("fixture did not contain WakeSelf call")
	}
	dir, _ := writeMemoryFixturePackage(t, body, memoryCompileHarness)
	runGeneratedGoTest(t, dir)
}

const memoryCrossWakeHarness = `package memoryvalid

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/turnrt"
)

type crossDomain struct{}

func (crossDomain) IsActorDomain() {}

func (crossDomain) Clone() TurnGateDomain { return crossDomain{} }

type crossLogic struct{}

func (crossLogic) IsActorDomainLogic() {}

func (crossLogic) Classify(ctrl TurnGateCtrl, dom TurnGateDomain, req AdvanceRequest) (TurnGateDomain, TurnGateOutcome, AdvanceResponse, error) {
	if dom == nil {
		dom = crossDomain{}
	}
	return dom, TurnGateAdvanced, AdvanceResponse{}, nil
}

func (crossLogic) RecordAdvance(ctrl TurnGateCtrl, dom TurnGateDomain, req AdvanceRequest) (TurnGateDomain, AdvanceResponse, error) {
	if dom == nil {
		dom = crossDomain{}
	}
	return dom, AdvanceResponse{}, nil
}

type crossEffects struct {
	mu     sync.Mutex
	ids    []string
	second chan struct{}
}

func (f *crossEffects) IsActorEffects() {}

func (f *crossEffects) Acquire(workerID string) bool {
	f.mu.Lock()
	f.ids = append(f.ids, workerID)
	n := len(f.ids)
	f.mu.Unlock()
	if n >= 2 {
		select {
		case f.second <- struct{}{}:
		default:
		}
	}
	return true
}

func TestCrossActionEmptyRequestWake(t *testing.T) {
	fx := &crossEffects{second: make(chan struct{}, 1)}
	actor, err := NewTurnGateActor(turnrt.Config[TurnGateCtrl, TurnGateDomain]{}, crossLogic{}, fx)
	if err != nil {
		t.Fatalf("NewTurnGateActor: %v", err)
	}
	defer actor.Close()
	resp, err := actor.Advance(context.Background(), AdvanceRequest{WorkerID: "w1"})
	if err != nil || !resp.Advanced {
		t.Fatalf("Advance = (%+v, %v), want Advanced", resp, err)
	}
	select {
	case <-fx.second:
	case <-time.After(2 * time.Second):
		t.Fatal("cross-action Drain wake did not execute")
	}
	fx.mu.Lock()
	ids := append([]string(nil), fx.ids...)
	fx.mu.Unlock()
	if len(ids) != 2 || ids[0] != "w1" || ids[1] != "w2" {
		t.Fatalf("Acquire ids = %v, want [w1 w2]", ids)
	}
}
`

// TestGenerateGo_MemoryCrossActionEmptyRequestWake proves verified payload-free
// request DTOs are accepted for cross-action wakes while request DTOs with
// fields still fail closed.
func TestGenerateGo_MemoryCrossActionEmptyRequestWake(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "memoryvalid", "spec.go"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	body := string(base)
	const drainTypes = `type DrainRequest struct{}

type DrainResponse struct {
	Drained bool
}

`
	body = strings.Replace(body, "// TurnGateOutcome is the total domain verdict enum.", drainTypes+"// TurnGateOutcome is the total domain verdict enum.", 1)
	const drainAction = `//sofa:rpc method=Drain req=DrainRequest resp=DrainResponse
func OnDrain(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, fx TurnGateEffects, req DrainRequest) DrainResponse {
	s.SingleFlight()
	fx.Acquire("w2")
	return DrainResponse{Drained: true}
}

`
	body = strings.Replace(body, "//sofa:rpc method=GetGateState", drainAction+"//sofa:rpc method=GetGateState", 1)
	body = strings.Replace(body, `s.WakeSelf("Advance", "acquired")`, `s.WakeSelf("Drain", "drained")`, 1)
	if body == string(base) || strings.Count(body, "OnDrain") != 1 {
		t.Fatal("failed to construct cross-action fixture")
	}
	dir, files := writeMemoryFixturePackage(t, body, memoryCrossWakeHarness)
	machine := string(files["turn_gate_machine.gen.go"])
	if !strings.Contains(machine, `PublishWake("Drain", *new(DrainRequest))`) {
		t.Fatalf("cross-action payload-free wake must construct the zero DTO:\n%s", machine)
	}
	runGeneratedGoTest(t, dir)

	nonEmpty := strings.Replace(body, "type DrainRequest struct{}", "type DrainRequest struct{ WorkerID string }", 1)
	if nonEmpty == body {
		t.Fatal("fixture did not contain empty DrainRequest")
	}
	badDir, err := os.MkdirTemp("testdata", "memcrossbad-")
	if err != nil {
		t.Fatalf("temp bad fixture: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(badDir) })
	if err := os.WriteFile(filepath.Join(badDir, "spec.go"), []byte(nonEmpty), 0o600); err != nil {
		t.Fatalf("write bad spec: %v", err)
	}
	badIR, _, err := specgen.Check(badDir)
	if err != nil {
		t.Fatalf("Check non-empty cross wake fixture: %v", err)
	}
	if _, err := specgen.GenerateGo(badIR, specgen.GoGenOptions{Package: badIR.Package}); err == nil || !strings.Contains(err.Error(), "cannot derive request DrainRequest") {
		t.Fatalf("non-empty cross-action request error = %v, want fail-closed diagnostic", err)
	}

	embedded := strings.Replace(body, "type DrainRequest struct{}", "type WorkerKey string\n\ntype DrainRequest struct{ WorkerKey }", 1)
	if embedded == body {
		t.Fatal("fixture did not contain empty DrainRequest")
	}
	embeddedDir, err := os.MkdirTemp("testdata", "memcrossembedded-")
	if err != nil {
		t.Fatalf("temp embedded fixture: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(embeddedDir) })
	if err := os.WriteFile(filepath.Join(embeddedDir, "spec.go"), []byte(embedded), 0o600); err != nil {
		t.Fatalf("write embedded spec: %v", err)
	}
	embeddedIR, _, err := specgen.Check(embeddedDir)
	if err != nil {
		t.Fatalf("Check embedded cross wake fixture: %v", err)
	}
	if _, err := specgen.GenerateGo(embeddedIR, specgen.GoGenOptions{Package: embeddedIR.Package}); err == nil || !strings.Contains(err.Error(), "cannot derive request DrainRequest") {
		t.Fatalf("embedded-field cross-action request error = %v, want fail-closed diagnostic", err)
	}
}

// TestGenerateGo_MemoryCrossActionEmptyPointerRequestWake proves a payload-free
// pointer request DTO is constructed non-nil so a destination nil guard passes.
func TestGenerateGo_MemoryCrossActionEmptyPointerRequestWake(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "memoryvalid", "spec.go"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	body := string(base)
	const drainTypes = `type DrainRequest struct{}

type DrainResponse struct {
	Drained bool
}

`
	body = strings.Replace(body, "// TurnGateOutcome is the total domain verdict enum.", drainTypes+"// TurnGateOutcome is the total domain verdict enum.", 1)
	const drainAction = `//sofa:rpc method=Drain req=*DrainRequest resp=DrainResponse
func OnDrain(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, fx TurnGateEffects, req *DrainRequest) DrainResponse {
	s.SingleFlight()
	s.Require(req != nil)
	fx.Acquire("w2")
	return DrainResponse{Drained: true}
}

`
	body = strings.Replace(body, "//sofa:rpc method=GetGateState", drainAction+"//sofa:rpc method=GetGateState", 1)
	body = strings.Replace(body, `s.WakeSelf("Advance", "acquired")`, `s.WakeSelf("Drain", "drained")`, 1)
	if body == string(base) || strings.Count(body, "OnDrain") != 1 {
		t.Fatal("failed to construct pointer cross-action fixture")
	}
	dir, files := writeMemoryFixturePackage(t, body, memoryCrossWakeHarness)
	machine := string(files["turn_gate_machine.gen.go"])
	if !strings.Contains(machine, `PublishWake("Drain", new(DrainRequest))`) {
		t.Fatalf("pointer empty DTO wake must allocate a non-nil request:\n%s", machine)
	}
	runGeneratedGoTest(t, dir)
}

func TestGenerateGo_MemoryMapDeleteInRange(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "memoryvalid", "spec.go"))
	if err != nil {
		t.Fatalf("read memoryvalid fixture: %v", err)
	}
	injection := `type ResetStepsRequest struct {
	WorkerID string
}

type ResetStepsResponse struct {
	Cleared bool
}

//sofa:rpc method=ResetSteps req=ResetStepsRequest resp=ResetStepsResponse
func OnResetSteps(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, fx TurnGateEffects, req ResetStepsRequest) ResetStepsResponse {
	for k := range ctrl.SlotStep {
		actorspec.MapDelete(&ctrl.SlotStep, k, 0)
	}
	return ResetStepsResponse{Cleared: true}
}

`
	body := strings.Replace(string(base), "//sofa:rpc method=GetGateState", injection+"//sofa:rpc method=GetGateState", 1)
	if body == string(base) || strings.Count(body, "OnResetSteps") != 1 {
		t.Fatal("failed to construct MapDelete-in-range fixture")
	}
	dir, err := os.MkdirTemp("testdata", "memdel-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.WriteFile(filepath.Join(dir, "spec.go"), []byte(body), 0o600); err != nil {
		t.Fatalf("write fixture spec: %v", err)
	}
	ir, issues, err := specgen.Check(dir)
	if err != nil {
		t.Fatalf("specgen.Check: %v", err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected spec issue: %s", issue.String())
	}
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: ir.Package})
	if err != nil {
		t.Fatalf("specgen.GenerateGo: %v", err)
	}
	machine := string(files["turn_gate_machine.gen.go"])
	if !strings.Contains(machine, "for _, k := range actorrt.SortedKeys(prevCtrl.SlotStep) {") {
		t.Fatalf("Go generator must iterate sorted map keys for range delete:\n%s", machine)
	}
	if !strings.Contains(machine, "nextCtrl.SlotStep = actorrt.MapDelete(nextCtrl.SlotStep, k, 0)") {
		t.Fatalf("Go generator must lower actorspec.MapDelete:\n%s", machine)
	}
	tla, _, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA: %v", err)
	}
	tlaText := string(tla)
	if !strings.Contains(tlaText, `[k \in Workers |-> IF TRUE THEN `) {
		t.Fatalf("TLA+ generator must emit map comprehension for range delete:\n%s", tlaText)
	}
	if !strings.Contains(tlaText, `ClampMaxSlotStep(0) ELSE state.slot_step[k]`) {
		t.Fatalf("TLA+ generator must reset deleted map entries to the bounded absent value:\n%s", tlaText)
	}
}

func TestGenerateGo_MemoryMapReset(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "memoryvalid", "spec.go"))
	if err != nil {
		t.Fatalf("read memoryvalid fixture: %v", err)
	}
	injection := `type ResetMapRequest struct {
	WorkerID string
}

type ResetMapResponse struct {
	Cleared bool
}

//sofa:rpc method=ResetMap req=ResetMapRequest resp=ResetMapResponse
func OnResetMap(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, fx TurnGateEffects, req ResetMapRequest) ResetMapResponse {
	actorspec.MapReset(&ctrl.SlotStep)
	return ResetMapResponse{Cleared: true}
}

`
	body := strings.Replace(string(base), "//sofa:rpc method=GetGateState", injection+"//sofa:rpc method=GetGateState", 1)
	if body == string(base) || strings.Count(body, "OnResetMap") != 1 {
		t.Fatal("failed to construct MapReset fixture")
	}
	dir, err := os.MkdirTemp("testdata", "memreset-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.WriteFile(filepath.Join(dir, "spec.go"), []byte(body), 0o600); err != nil {
		t.Fatalf("write fixture spec: %v", err)
	}
	ir, issues, err := specgen.Check(dir)
	if err != nil {
		t.Fatalf("specgen.Check: %v", err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected spec issue: %s", issue.String())
	}
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: ir.Package})
	if err != nil {
		t.Fatalf("specgen.GenerateGo: %v", err)
	}
	machine := string(files["turn_gate_machine.gen.go"])
	if !strings.Contains(machine, "nextCtrl.SlotStep = actorrt.MapReset(nextCtrl.SlotStep)") {
		t.Fatalf("Go generator must lower actorspec.MapReset to one map reset:\n%s", machine)
	}
	if strings.Contains(machine, "for _, k := range actorrt.SortedKeys(prevCtrl.SlotStep)") {
		t.Fatalf("MapReset must not lower to a ranged MapDelete loop:\n%s", machine)
	}
	tla, _, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA: %v", err)
	}
	tlaText := string(tla)
	if !strings.Contains(tlaText, `!.slot_step = [k \in Workers |-> 0]`) {
		t.Fatalf("TLA+ generator must lower MapReset to the empty total map:\n%s", tlaText)
	}
}
