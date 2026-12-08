package specgen_test

import (
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/specgen"
)

// generateTLA compiles one spec fixture and returns the generated module and
// config as text.
func generateTLA(t *testing.T, dir string) (string, string) {
	t.Helper()
	ir, issues, err := specgen.Check(dir)
	if err != nil {
		t.Fatalf("specgen.Check(%q): %v", dir, err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected spec issue: %s", issue.String())
	}
	tlaBytes, cfgBytes, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA(%q): %v", dir, err)
	}
	return string(tlaBytes), string(cfgBytes)
}

// TestGenTLA_ExplicitWakeSelfAndConsumingNetwork proves the wake bit is an
// explicit precondition of Stage 0 and that the outbox/network channels consume
// the head instead of growing forever (a monotonically growing set would make
// every safety invariant vacuously true).
func TestGenTLA_ExplicitWakeSelfAndConsumingNetwork(t *testing.T) {
	tla, _ := generateTLA(t, "./testdata/tlaactor")

	wantStage0 := []string{
		`sf_try_dispatch_pc = "IDLE"`,
		`(sf_try_dispatch_wake = TRUE \/ (\E r \in reminders : r.name = "dispatch-retry"))`,
		`sf_try_dispatch_wake' = FALSE`,
		`sf_try_dispatch_pc' = "WAIT_1"`,
		`sf_try_dispatch_arg' = Head(state.queue)`,
	}
	for _, want := range wantStage0 {
		if !strings.Contains(tla, want) {
			t.Errorf("Stage 0 precondition is missing %q\n--- generated ---\n%s", want, tla)
		}
	}

	wantChannel := []string{
		`PublishHeadOutbox ==`,
		`network' = network \cup {Head(outbox)}`,
		`SettleNetworkMsg(m) ==`,
		`network' = network \ {m}`,
		`outbox' = Tail(outbox)`,
		`RetryHeadOutbox ==`,
	}
	for _, want := range wantChannel {
		if !strings.Contains(tla, want) {
			t.Errorf("consuming outbox/network channel is missing %q\n--- generated ---\n%s", want, tla)
		}
	}

	// The wake bit must be set by every s.WakeSelf of that action.
	if !strings.Contains(tla, `sf_try_dispatch_wake' = TRUE`) {
		t.Errorf("s.WakeSelf did not set sf_try_dispatch_wake' = TRUE\n--- generated ---\n%s", tla)
	}
	// Actions that never call s.WakeSelf must leave the bit untouched rather
	// than dropping it out of the next-state relation.
	if !strings.Contains(tla, "UNCHANGED sf_try_dispatch_wake") {
		t.Errorf("non-waking actions do not keep sf_try_dispatch_wake UNCHANGED\n--- generated ---\n%s", tla)
	}
}

// TestGenTLA_BoundedRangeUsesFunctionComprehensionNeverQuantifiedExcept proves
// a bounded range over a ctrl map lowers to a single EXCEPT whose value is a
// function comprehension. The forbidden form
// `\A k \in Tickets : state' = [state EXCEPT ...]` requires one state' to equal
// two different records and is therefore always FALSE, which would silently
// turn the whole branch into dead code.
func TestGenTLA_BoundedRangeUsesFunctionComprehensionNeverQuantifiedExcept(t *testing.T) {
	tla, _ := generateTLA(t, "./testdata/tlaactor")

	want := `[ticketID \in Tickets |-> IF (state.tickets[ticketID].worker_id = req_worker_id) THEN`
	if !strings.Contains(tla, want) {
		t.Errorf("map range is not lowered to a function comprehension %q\n--- generated ---\n%s", want, tla)
	}
	if got := strings.Count(tla, "[state EXCEPT"); got == 0 {
		t.Errorf("no next-state EXCEPT assignment was generated\n--- generated ---\n%s", tla)
	}
	forbidden := []string{
		`\A k \in Tickets : state' =`,
		`\A ticketID \in Tickets : state' =`,
		`\A ticket_id \in Tickets : state' =`,
	}
	for _, bad := range forbidden {
		if strings.Contains(tla, bad) {
			t.Errorf("generated TLA+ contains the always-false quantified EXCEPT form %q", bad)
		}
	}

	// Batch emits inside a range over a ctrl sequence fold into one recursive
	// operator instead of a quantified conjunction.
	if !strings.Contains(tla, "RECURSIVE EmittedFor_OnWorkerDead(") {
		t.Errorf("seq range emit is not folded into a recursive operator\n--- generated ---\n%s", tla)
	}
	if !strings.Contains(tla, "outbox' = outbox \\o EmittedFor_OnWorkerDead(state, 1, ") {
		t.Errorf("seq range emit is not appended to outbox\n--- generated ---\n%s", tla)
	}
}

// TestGenTLA_CanonicalizeStateGuardsOnEmptyProbesAndReminders proves the
// zero-ABA reduction only resets a monotonic generation counter when no
// environment message can still reference the old value.
func TestGenTLA_CanonicalizeStateGuardsOnEmptyProbesAndReminders(t *testing.T) {
	tla, _ := generateTLA(t, "./testdata/tlaactor")

	for _, want := range []string{
		"CanonicalizeState(raw, nextProbes, nextReminders) ==",
		`~(\E p \in nextProbes : p.worker = w)`,
		`~(\E r \in nextReminders : r.name = "drain-ttl")`,
		`raw.worker_status[w] \in {"NONE", "HEALTHY"}`,
		`raw.drain_phase = "IDLE"`,
	} {
		if !strings.Contains(tla, want) {
			t.Errorf("CanonicalizeState is missing %q\n--- generated ---\n%s", want, tla)
		}
	}

	// Every action must route its raw successor state through the canonicaliser
	// so no reachable state can smuggle a stale generation counter.
	if !strings.Contains(tla, "state' = CanonicalizeState(") {
		t.Errorf("actions do not canonicalise their successor state\n--- generated ---\n%s", tla)
	}
	// Probe dispatch must keep the in-flight bound and consume on report.
	if !strings.Contains(tla, `Cardinality({p \in probes : p.worker = `) {
		t.Errorf("probe dispatch does not bound in-flight probes\n--- generated ---\n%s", tla)
	}
}

// TestGenTLA_EmitsSpecificationTypeOKInvariantsAndFairness proves the config
// drives TLC with the generated safety invariants and the per-SingleFlight
// liveness property under weak fairness.
func TestGenTLA_EmitsSpecificationTypeOKInvariantsAndFairness(t *testing.T) {
	tla, cfg := generateTLA(t, "./testdata/tlaactor")

	for _, want := range []string{
		"---- MODULE RegistryActor ----",
		"TypeOK ==",
		"Spec == Init /\\ [][Next]_vars",
		"WF_vars(",
		"Live_TryDispatchProgress ==",
	} {
		if !strings.Contains(tla, want) {
			t.Errorf("module is missing %q\n--- generated ---\n%s", want, tla)
		}
	}
	for _, want := range []string{
		"SPECIFICATION Spec",
		"INVARIANTS",
		"TypeOK",
		"Inv_QueueBounded",
		"Inv_SubscriptionCurrent",
		"PROPERTIES",
		"Live_TryDispatchProgress",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("config is missing %q\n--- generated ---\n%s", want, cfg)
		}
	}
	if strings.Contains(tla, "\\r") {
		t.Error("generated module contains CR; TLA+ artifacts must be LF only")
	}
}

// TestGenTLA_IsDeterministic proves regenerating the same IR twice yields byte
// identical artifacts so proofs.lock.json stays diff-noise free.
func TestGenTLA_IsDeterministic(t *testing.T) {
	firstTLA, firstCFG := generateTLA(t, "./testdata/tlaactor")
	secondTLA, secondCFG := generateTLA(t, "./testdata/tlaactor")
	if firstTLA != secondTLA {
		t.Error("GenerateTLA produced different .tla bytes on identical input")
	}
	if firstCFG != secondCFG {
		t.Error("GenerateTLA produced different .cfg bytes on identical input")
	}
}

// TestGenTLA_MinimalFixtureStaysSmall guards the fixture the formal negative
// controls run through TLC: it must not model the probe or drain channels.
func TestGenTLA_MinimalFixtureStaysSmall(t *testing.T) {
	tla, cfg := generateTLA(t, "./testdata/tlamin")
	if !strings.Contains(tla, "---- MODULE SlotActor ----") {
		t.Errorf("minimal fixture module header mismatch\n--- generated ---\n%s", tla)
	}
	if !strings.Contains(cfg, "Live_TryDispatchProgress") {
		t.Errorf("minimal fixture has no liveness property\n--- generated ---\n%s", cfg)
	}
	if strings.Contains(tla, "CascadeProbeNonce") {
		t.Error("minimal fixture must not model the probe cascade")
	}
}

// TestGenTLA_SettleBranchesAreMutuallyExclusive proves a successful settlement
// either consumes the in-flight head or keeps it, never both. An unguarded keep
// branch would let a settled head stay queued and be re-published, starving the
// message behind it, so the keep branch must be conditioned on the head not
// being the settled message. Retry is a separate action that re-delivers the
// head and drops any stale in-flight duplicates, so `network` only ever holds
// the message that is genuinely in flight.
func TestGenTLA_SettleBranchesAreMutuallyExclusive(t *testing.T) {
	tla, _ := generateTLA(t, "./testdata/tlaactor")

	for _, want := range []string{
		`\/ (Len(outbox) > 0 /\ Head(outbox) = m) /\ outbox' = Tail(outbox)`,
		`\/ (Len(outbox) = 0 \/ Head(outbox) # m) /\ outbox' = outbox`,
		`RetryHeadOutbox ==`,
		`network' = {Head(outbox)}`,
	} {
		if !strings.Contains(tla, want) {
			t.Errorf("channel settlement is missing %q\n--- generated ---\n%s", want, tla)
		}
	}
	// The unconditional keep disjunct is exactly the defect this pins.
	if strings.Contains(tla, "\\/ outbox' = outbox\n") {
		t.Errorf("SettleNetworkMsg keeps its unconditional no-pop branch\n--- generated ---\n%s", tla)
	}
}

// TestGenTLA_ProbeReportConsumesInFlightPacket proves a probe report removes the
// exact packet it answered. Without the removal the in-flight bound saturates
// after the first dispatch for a worker, so the worker can never be probed again
// and the empty-probe canonicalisation branch stays permanently disabled.
func TestGenTLA_ProbeReportConsumesInFlightPacket(t *testing.T) {
	tla, _ := generateTLA(t, "./testdata/tlaactor")

	report := tlaSection(t, tla, "OnReportProbeResults ==")
	packet := `[worker |-> req_worker_id, nonce |-> state.nonce[req_worker_id]]`
	for _, want := range []string{
		`probes' = (probes \ {` + packet + `})`,
		`CanonicalizeState([state EXCEPT !.worker_status = [state.worker_status EXCEPT ![req_worker_id] = "DEAD"]], (probes \ {` + packet + `}), reminders)`,
	} {
		if !strings.Contains(report, want) {
			t.Errorf("probe report does not consume its in-flight packet, missing %q\n--- generated ---\n%s", want, report)
		}
	}
	if strings.Contains(report, "probes' = probes") {
		t.Errorf("probe report leaves the probe channel unchanged\n--- generated ---\n%s", report)
	}

	// Dispatching a probe only adds its packet; the removal belongs to the
	// consumer, otherwise the dispatch would delete what it just added.
	dispatch := tlaSection(t, tla, "OnHeartbeat ==")
	if !strings.Contains(dispatch, `(probes \cup {[worker |-> req_worker_id, nonce |-> ClampMaxNonce((state.nonce[req_worker_id] + 1))]})`) {
		t.Errorf("probe dispatch does not add its packet\n--- generated ---\n%s", dispatch)
	}
	if strings.Contains(dispatch, `probes \ {`) {
		t.Errorf("probe dispatch removes packets it should only add\n--- generated ---\n%s", dispatch)
	}
}

// tlaSection returns one top-level action block of a generated module.
func tlaSection(t *testing.T, tla, header string) string {
	t.Helper()
	idx := strings.Index(tla, header+"\n")
	if idx < 0 {
		t.Fatalf("generated module has no %q block\n--- generated ---\n%s", header, tla)
	}
	rest := tla[idx+len(header)+1:]
	if end := strings.Index(rest, "\n\n"); end >= 0 {
		return rest[:end]
	}
	return rest
}

// TestGenTLA_MapRangeComposesEveryWriteIntoOneComprehension proves a map loop
// that writes the ranged map more than once collapses into a single function
// comprehension in which the later write wins, instead of keeping only the
// first write it happens to find (which silently drops legal effects).
func TestGenTLA_MapRangeComposesEveryWriteIntoOneComprehension(t *testing.T) {
	tla, _ := generateTLA(t, "./testdata/tlarange")

	sweep := tlaSection(t, tla, "OnSweep ==")
	if got := strings.Count(sweep, "EXCEPT !.leases = "); got != 1 {
		t.Fatalf("map range must produce exactly one EXCEPT assignment, got %d\n--- generated ---\n%s", got, sweep)
	}
	start := strings.Index(sweep, "[leaseID \\in Tickets |-> ")
	if start < 0 {
		t.Fatalf("map range is not a function comprehension\n--- generated ---\n%s", sweep)
	}
	comprehension := sweep[start:]
	firstCond := "(state.leases[leaseID].worker_id = req_worker_id)"
	secondCond := "(state.leases[leaseID].attempts > 0)"
	for _, want := range []string{firstCond, secondCond, "ELSE state.leases[leaseID]]"} {
		if !strings.Contains(comprehension, want) {
			t.Errorf("map comprehension is missing %q\n--- generated ---\n%s", want, comprehension)
		}
	}
	// The write that appears last in the loop body must be tested first so it
	// wins for a key both writes match.
	if strings.Index(comprehension, secondCond) > strings.Index(comprehension, firstCond) {
		t.Errorf("later map write does not take precedence\n--- generated ---\n%s", comprehension)
	}
	// A write outside the loop still lands in its own EXCEPT assignment.
	if !strings.Contains(sweep, ", !.status = [state.status EXCEPT ") {
		t.Errorf("write outside the loop was dropped\n--- generated ---\n%s", sweep)
	}
}

// TestGenTLA_SequenceRangeSupportsFiltering proves a sequence loop may guard its
// emit, which FR-008 requires. The generated recursive fold must append only
// the records whose condition holds and keep folding otherwise, rather than
// rejecting the loop or emitting unconditionally.
func TestGenTLA_SequenceRangeSupportsFiltering(t *testing.T) {
	tla, _ := generateTLA(t, "./testdata/tlarange")

	if !strings.Contains(tla, "RECURSIVE EmittedFor_OnRequeue(") {
		t.Fatalf("filtered sequence loop is not folded into a recursive operator\n--- generated ---\n%s", tla)
	}
	fold := tlaSection(t, tla, "EmittedFor_OnRequeue(s, i, req_worker_id) ==")
	for _, want := range []string{
		"IF i > Len(s.queue)",
		"ELSE IF (s.queue[i] # req_worker_id) THEN <<",
		`ELSE <<>> \o EmittedFor_OnRequeue(s, i + 1, req_worker_id)`,
		`event |-> "LeaseRequeued"`,
	} {
		if !strings.Contains(fold, want) {
			t.Errorf("filtered sequence fold is missing %q\n--- generated ---\n%s", want, fold)
		}
	}
	if strings.Contains(fold, `ELSE <<[kind |-> "requeue"`) {
		t.Errorf("filtered sequence loop emits unconditionally\n--- generated ---\n%s", fold)
	}
}

// TestGenTLA_MapRangeRejectsWritesToAnotherMap proves the bounded-range backend
// fails closed instead of misdirecting a write. A loop over one map cannot
// express a write to a differently-keyed map in a single comprehension, so it
// must be an explicit generation error rather than a silently wrong model.
func TestGenTLA_MapRangeRejectsWritesToAnotherMap(t *testing.T) {
	_, err := generateTLAErr(t, "./testdata/tlabadrange")
	if err == nil {
		t.Fatal("map range writing another map was accepted")
	}
	for _, want := range []string{"OnSweep", "Leases", "Status"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

// generateTLAErr compiles one spec fixture and returns the generation error.
func generateTLAErr(t *testing.T, dir string) (string, error) {
	t.Helper()
	ir, issues, err := specgen.Check(dir)
	if err != nil {
		t.Fatalf("specgen.Check(%q): %v", dir, err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected spec issue: %s", issue.String())
	}
	tlaBytes, _, err := specgen.GenerateTLA(ir)
	if err != nil {
		return "", err
	}
	return string(tlaBytes), nil
}

// TestGenTLA_SequenceRangeThreadsActionBinders proves a sequence fold declared as
// a module-level operator carries every name the enclosing action bound
// existentially. Without that the fold body references an unknown operator and
// TLC rejects the whole module with a semantic error, so a passing shape
// assertion on the emitted text is not enough: the declared formals and the call
// site must both name every free variable of the fold body.
func TestGenTLA_SequenceRangeThreadsActionBinders(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		fold    string
		binder  string
	}{
		{fixture: "./testdata/tlarange", fold: "EmittedFor_OnRequeue", binder: "req_worker_id"},
		{fixture: "./testdata/tlaactor", fold: "EmittedFor_OnWorkerDead", binder: "req_worker_id"},
	} {
		t.Run(tc.fold, func(t *testing.T) {
			tla, _ := generateTLA(t, tc.fixture)

			header := tlaSection(t, tla, "RECURSIVE "+tc.fold+"("+strings.Repeat("_, ", 2)+"_)")
			if !strings.Contains(header, tc.fold+"(s, i, "+tc.binder+")") {
				t.Fatalf("the fold does not declare the action binder %q as a formal argument\n--- generated ---\n%s", tc.binder, tla)
			}
			if !strings.Contains(header, tc.fold+"(s, i + 1, "+tc.binder+")") {
				t.Fatalf("the recursive call drops the action binder %q\n--- generated ---\n%s", tc.binder, tla)
			}
			call := tc.fold + "(state, 1, " + tc.binder + ")"
			if !strings.Contains(tla, call) {
				t.Fatalf("the action does not pass %q into the fold\n--- generated ---\n%s", tc.binder, tla)
			}
			// The binder is existentially quantified by the action, so a fold that
			// referenced it without the formal argument would be a semantic error.
			if !strings.Contains(tla, "\\E "+tc.binder+" \\in ") {
				t.Fatalf("the fixture no longer binds %q existentially, so this regression no longer proves anything", tc.binder)
			}
		})
	}
}
