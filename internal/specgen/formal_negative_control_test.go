//go:build formal

package specgen_test

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/specgen"
	"github.com/lonegunmanb/sofa/internal/tlcrunner"
)

// formalTimeout bounds one containerised TLC run.
const formalTimeout = 10 * time.Minute

// requireFormalPrereqs reports the repository root and skips the test when the
// pinned jar or a container runtime is unavailable, so the formal tag stays
// usable on a host that cannot run TLC.
func requireFormalPrereqs(t *testing.T) string {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(tlcrunner.JarRelPath))); err != nil {
		t.Skipf("pinned TLC jar is missing; run scripts/fetch-tla2tools first: %v", err)
	}
	if _, err := tlcrunner.DetectRuntime(nil); err != nil {
		t.Skipf("no container runtime available for the formal TLC check: %v", err)
	}
	return root
}

// loadFormalModel renders the generated module and config for a fixture.
func loadFormalModel(t *testing.T, fixture string) (string, []byte, []byte) {
	t.Helper()
	ir, issues, err := specgen.Check(fixture)
	if err != nil {
		t.Fatalf("specgen.Check(%q): %v", fixture, err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected spec issue in %q: %s", fixture, issue.String())
	}
	tlaBytes, cfgBytes, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA(%q): %v", fixture, err)
	}
	name := ir.Name
	if name == "" {
		name = ir.ActorType
	}
	return name, tlaBytes, cfgBytes
}

// verifyFormalModel writes one module/config pair into a scratch directory and
// runs it through the real containerised tlc2.TLC.
func verifyFormalModel(t *testing.T, root, name string, tla, cfg []byte) tlcrunner.Result {
	t.Helper()
	dir := t.TempDir()
	tlaPath := filepath.Join(dir, name+".tla")
	cfgPath := filepath.Join(dir, name+".cfg")
	if err := os.WriteFile(tlaPath, tla, 0o644); err != nil {
		t.Fatalf("write .tla: %v", err)
	}
	if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
		t.Fatalf("write .cfg: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), formalTimeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	result, err := runner.Verify(ctx, tlcrunner.ModelArtifact{
		Name:    name,
		Dir:     dir,
		TLAFile: tlaPath,
		CFGFile: cfgPath,
		TLA:     tla,
		CFG:     cfg,
	})
	if err != nil {
		t.Fatalf("TLC runner for %q: %v", name, err)
	}
	t.Logf("%s: exit=%d distinct_states=%d in %s", name, result.ExitCode, result.DistinctStates, result.Duration)
	return result
}

// runFormal generates the model for a fixture and executes it through the real
// containerised tlc2.TLC. Any missing prerequisite skips instead of failing so
// the formal tag stays usable on a host without a container runtime.
func runFormal(t *testing.T, fixture string) tlcrunner.Result {
	t.Helper()
	root := requireFormalPrereqs(t)
	name, tlaBytes, cfgBytes := loadFormalModel(t, fixture)
	result := verifyFormalModel(t, root, name, tlaBytes, cfgBytes)
	if result.ExitCode == 0 && result.DistinctStates == 0 {
		t.Fatalf("TLC reported success without exploring any state:\n%s", result.Stdout)
	}
	return result
}

// TestFormal_PositiveSpecPassesSafetyAndLiveness proves the generated module for
// a sound spec is accepted by TLC with every invariant and temporal property
// holding.
func TestFormal_PositiveSpecPassesSafetyAndLiveness(t *testing.T) {
	result := runFormal(t, "./testdata/tlamin")
	if result.ExitCode != 0 {
		t.Fatalf("TLC rejected the positive spec with exit code %d:\n%s%s", result.ExitCode, result.Stdout, result.Stderr)
	}
}

// TestFormal_BoundedRangeModelPassesSafetyAndLiveness proves the bounded map and
// sequence loops emit a module TLC can actually parse and check. A map loop
// becomes one function comprehension and a filtered sequence loop becomes a
// recursive fold, both of which are easy to emit as text that only looks valid:
// a fold that forgets the action's existential binder is a semantic error, which
// no shape assertion can see.
func TestFormal_BoundedRangeModelPassesSafetyAndLiveness(t *testing.T) {
	result := runFormal(t, "./testdata/tlarange")
	if result.ExitCode != 0 {
		t.Fatalf("TLC rejected the bounded-range spec with exit code %d:\n%s%s", result.ExitCode, result.Stdout, result.Stderr)
	}
}

// TestFormal_SetKindAndPinnedEvalModelPassesSafetyAndLiveness proves the
// slice-129b primitives emit a module TLC can actually check: a `kind=Set` field
// typed as SUBSET, initialised to `{}` and mutated with `\cup {v}` / `\ {v}`, a
// `SetPeek` pin bound existentially over a non-empty set, two `PinID` slots in
// one single-flight action, and the `Eval(eff)` disjunction over the outcome
// enum. A `CHOOSE` without its cardinality guard or a SUBSET field initialised to
// a scalar is text that only looks valid, which no shape assertion can see.
func TestFormal_SetKindAndPinnedEvalModelPassesSafetyAndLiveness(t *testing.T) {
	result := runFormal(t, "./testdata/tlasetactor")
	if result.ExitCode != 0 {
		t.Fatalf("TLC rejected the set-kind spec with exit code %d:\n%s%s", result.ExitCode, result.Stdout, result.Stderr)
	}
}

// TestFormal_NegativeControlMissingEpochGuardCaughtByTLC proves that dropping
// the `rem.Epoch == ctrl.Epoch` guard is caught as an invariant violation rather
// than silently accepted.
func TestFormal_NegativeControlMissingEpochGuardCaughtByTLC(t *testing.T) {
	result := runFormal(t, "./testdata/tlamin_noguard")
	if result.ExitCode == 0 {
		t.Fatalf("TLC accepted a spec that lost its epoch guard:\n%s", result.Stdout)
	}
	combined := result.Stdout + result.Stderr
	// The guard is what keeps the subscription current, so the *specific*
	// invariant must be the one TLC refutes. Accepting any "violated" would let
	// a TypeOK or unrelated safety failure stand in for the intended defect.
	if !strings.Contains(combined, "Invariant Inv_SubscriptionCurrent is violated") {
		t.Fatalf("TLC did not report Inv_SubscriptionCurrent as the violated invariant:\n%s", combined)
	}
}

// TestFormal_NegativeControlMissingWakeSelfCaughtByTLC proves that a fallback
// branch which forgets `s.WakeSelf` starves the queue and is caught by TLC's
// temporal property check.
func TestFormal_NegativeControlMissingWakeSelfCaughtByTLC(t *testing.T) {
	result := runFormal(t, "./testdata/tlamin_nowake")
	if result.ExitCode == 0 {
		t.Fatalf("TLC accepted a spec that lost its s.WakeSelf re-arm:\n%s", result.Stdout)
	}
	combined := result.Stdout + result.Stderr
	// A missing s.WakeSelf starves the turn, so the failure must be reported as
	// the temporal-property class and no invariant may be refuted at the same
	// time; otherwise an unrelated safety failure would satisfy this control.
	if !strings.Contains(combined, "Temporal properties were violated") {
		t.Fatalf("TLC did not report a temporal property violation:\n%s", combined)
	}
	if regexp.MustCompile(`Invariant \w+ is violated`).MatchString(combined) {
		t.Fatalf("a safety invariant was refuted, so this control did not isolate the liveness defect:\n%s", combined)
	}
}

// probeModelShrink collapses the RegistryActor state space so the mutant in
// TestFormal_ProbeReportEnablesRedispatch is exhaustively checkable in seconds.
// Every replacement must match exactly once, so a generator change that renames
// a constant fails here instead of silently leaving an enormous model behind.
var probeModelShrink = [][2]string{
	{`Tickets == {"t1", "t2"}`, `Tickets == {"t1"}`},
	{`Workers == {"w1", "w2"}`, `Workers == {"w1"}`},
	{"MaxOutbox == 3", "MaxOutbox == 1"},
	{"MaxEpoch == 2", "MaxEpoch == 1"},
	{"MaxDrainEpoch == 2", "MaxDrainEpoch == 1"},
	{"MaxSubscribedEpoch == 2", "MaxSubscribedEpoch == 1"},
	{"MaxNonce == 3", "MaxNonce == 2"},
	{"MaxQueue == 2", "MaxQueue == 1"},
}

// appendModuleOperator adds one operator definition to the module body. TLC
// only sees definitions placed before the closing ===== terminator.
func appendModuleOperator(t *testing.T, tla []byte, operator string) []byte {
	t.Helper()
	text := strings.TrimRight(string(tla), "\n")
	const terminator = "===="
	if !strings.HasSuffix(text, terminator) {
		t.Fatalf("generated module does not end with %q:\n%s", terminator, text)
	}
	body := strings.TrimRight(strings.TrimSuffix(text, terminator), "\n")
	return []byte(body + "\n\n" + operator + "\n\n" + terminator + "\n")
}

// shrinkProbeModel applies probeModelShrink, asserting each substitution really
// happened so the fixture cannot drift silently.
func shrinkProbeModel(t *testing.T, tla []byte) []byte {
	t.Helper()
	text := string(tla)
	for _, rule := range probeModelShrink {
		if n := strings.Count(text, rule[0]); n != 1 {
			t.Fatalf("expected exactly one occurrence of %q in the generated module, found %d", rule[0], n)
		}
		text = strings.Replace(text, rule[0], rule[1], 1)
	}
	return []byte(text)
}

// withoutProbeConsumption restores the pre-repair shape of the probe report: the
// in-flight packet stays queued after its result arrives, so the worker's
// in-flight bound can never drop again.
func withoutProbeConsumption(t *testing.T, tla []byte) []byte {
	t.Helper()
	text := string(tla)
	replacements := [][2]string{
		{
			`(probes \ {[worker |-> req_worker_id, nonce |-> state.nonce[req_worker_id]]}), reminders)`,
			"probes, reminders)",
		},
		{
			`probes' = (probes \ {[worker |-> req_worker_id, nonce |-> state.nonce[req_worker_id]]})`,
			"probes' = probes",
		},
	}
	for _, rule := range replacements {
		if n := strings.Count(text, rule[0]); n != 1 {
			t.Fatalf("expected exactly one occurrence of %q in the generated module, found %d", rule[0], n)
		}
		text = strings.Replace(text, rule[0], rule[1], 1)
	}
	if strings.Contains(text, "probes \\ {") {
		t.Fatalf("probe consumption survived the mutation:\n%s", text)
	}
	return []byte(text)
}

// TestFormal_ProbeReportEnablesRedispatch proves the probe channel really is
// consumed when a result arrives. A dispatch adds an in-flight packet and the
// worker's dispatch guard counts the packets for that worker, so a report that
// forgets to drop its packet pins the worker at the in-flight bound forever and
// the worker can never be probed a second time. The pair of runs below is a
// reachability argument, not a shape assertion: NoRedispatch denies that any
// worker ever reaches a second nonce, so the as-generated module must refute it
// while the module with the packet left queued must not.
func TestFormal_ProbeReportEnablesRedispatch(t *testing.T) {
	root := requireFormalPrereqs(t)
	name, tla, _ := loadFormalModel(t, "./testdata/tlaactor")

	const noRedispatch = `NoRedispatch == \A w \in Workers : state.nonce[w] < 2`
	cfg := []byte("SPECIFICATION Spec\nINVARIANTS\n  TypeOK\n  NoRedispatch\n")

	fixed := verifyFormalModel(t, root, name, appendModuleOperator(t, shrinkProbeModel(t, tla), noRedispatch), cfg)
	combined := fixed.Stdout + fixed.Stderr
	if fixed.ExitCode == 0 {
		t.Fatalf("TLC found no worker reaching a second probe, so the report never drained the channel:\n%s", combined)
	}
	if !strings.Contains(combined, "Invariant NoRedispatch is violated") {
		t.Fatalf("TLC did not refute NoRedispatch for the as-generated module:\n%s", combined)
	}
	// The refutation has to come from dispatch -> report -> dispatch; a second
	// dispatch without an intervening report would mean the guard leaked.
	if !strings.Contains(combined, "OnReportProbeResults") {
		t.Fatalf("the counter-example does not contain a probe report:\n%s", combined)
	}
	if got := strings.Count(combined, "OnHeartbeat"); got != 2 {
		t.Fatalf("expected the counter-example to dispatch exactly twice, found %d dispatches:\n%s", got, combined)
	}

	mutant := verifyFormalModel(t, root, name, appendModuleOperator(t, shrinkProbeModel(t, withoutProbeConsumption(t, tla)), noRedispatch), cfg)
	mutantCombined := mutant.Stdout + mutant.Stderr
	if mutant.ExitCode != 0 {
		t.Fatalf("the mutant that leaves the packet queued still redispatched (exit %d), so this control does not isolate probe consumption:\n%s", mutant.ExitCode, mutantCombined)
	}
	if strings.Contains(mutantCombined, "violated") {
		t.Fatalf("the mutant that leaves the packet queued still violated a property:\n%s", mutantCombined)
	}
}
