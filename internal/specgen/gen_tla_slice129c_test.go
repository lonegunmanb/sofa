package specgen_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/specgen"
)

// seqOpsModule renders the slice-129c TLA+ fixture.
func seqOpsModule(t *testing.T) string {
	t.Helper()
	ir, issues, err := specgen.Check(filepath.Join("testdata", "tlaseqops"))
	if err != nil {
		t.Fatalf("specgen.Check: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("the tlaseqops fixture must be finding-free, got %v", issues)
	}
	module, _, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("GenerateTLA: %v", err)
	}
	return string(module)
}

// TestGenTLA_SeqLenAndSeqHas proves the ordered-sequence reader markers become
// Len() and element membership instead of failing the backend.
func TestGenTLA_SeqLenAndSeqHas(t *testing.T) {
	module := seqOpsModule(t)
	if !strings.Contains(module, "Len(state.queue)") {
		t.Fatalf("actorspec.SeqLen must become Len():\n%s", module)
	}
	admit := actionBody(t, module, "Admit")
	if !strings.Contains(admit, "state.queue[i] =") && !strings.Contains(admit, "\\E i \\in DOMAIN state.queue") {
		t.Fatalf("actorspec.SeqHas must become an existential membership test:\n%s", admit)
	}
}

// TestGenTLA_SeqTailContainerOp proves the SeqTail container operation drops the
// head element of an ordered control sequence.
func TestGenTLA_SeqTailContainerOp(t *testing.T) {
	module := seqOpsModule(t)
	if !strings.Contains(module, "!.queue = Tail(state.queue)") {
		t.Fatalf("actorspec.SeqTail must become Tail():\n%s", module)
	}
}

// TestGenTLA_EmitSubjectFromMapGet proves a message subject drawn from a
// control map inherits that map's declared value domain.
func TestGenTLA_EmitSubjectFromMapGet(t *testing.T) {
	module := seqOpsModule(t)
	admit := actionBody(t, module, "Admit")
	if !strings.Contains(admit, "subject |-> ") || !strings.Contains(admit, "ticket_runs") {
		t.Fatalf("the emitted subject must read the control map:\n%s", admit)
	}
	if !strings.Contains(module, `subject : {"none", "r1"}`) {
		t.Fatalf("the message subject domain must come from the map values:\n%s", module)
	}
}

// TestGenTLA_SeqPrependContainerOp proves actorspec.SeqPrepend keeps its
// item-first Go signature while the lowering still treats the second argument as
// the mutated control sequence.
func TestGenTLA_SeqPrependContainerOp(t *testing.T) {
	module := seqOpsModule(t)
	push := actionBody(t, module, "Push")
	if !strings.Contains(push, "<<req_ticket_id>> \\o state.queue") {
		t.Fatalf("actorspec.SeqPrepend must prepend onto the control sequence:\n%s", push)
	}
}

// TestGenGo_SeqPrependContainerOp proves the Go backend emits the same prepend.
func TestGenGo_SeqPrependContainerOp(t *testing.T) {
	ir, issues, err := specgen.Check(filepath.Join("testdata", "tlaseqops"))
	if err != nil || len(issues) != 0 {
		t.Fatalf("specgen.Check: %v %v", err, issues)
	}
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{})
	if err != nil {
		t.Fatalf("GenerateGo: %v", err)
	}
	var actor string
	for name, body := range files {
		if strings.HasSuffix(name, "_actor.gen.go") {
			actor = string(body)
		}
	}
	if !strings.Contains(actor, "actorrt.SeqPrepend(req.TicketID, nextCtrl.Queue)") {
		t.Fatalf("the generated actor must prepend onto the control sequence:\n%s", actor)
	}
}

// TestGenTLA_DependentPinReadsPrimedSlot proves a second PinID derived from the
// first one reads the value pinned in the *same* Stage0 conjunct. Emitting the
// unprimed variable makes TLC index a control map with the stale "none" marker
// and abort the whole model with an out-of-domain function application.
func TestGenTLA_DependentPinReadsPrimedSlot(t *testing.T) {
	module := seqOpsModule(t)
	stage0 := actionBody(t, module, "Stage0_Claim")
	if !strings.Contains(stage0, "sf_claim_arg2' = state.ticket_claims[sf_claim_arg1']") {
		t.Fatalf("the dependent pin must read the primed first slot:\n%s", stage0)
	}
	if strings.Contains(stage0, "state.ticket_claims[sf_claim_arg1]") {
		t.Fatalf("the dependent pin must not read the pre-state first slot:\n%s", stage0)
	}
}

// TestGenTLA_LivenessToleratesExternalDrain proves the generated progress
// property accepts the one outcome that truly settles the action's obligation:
// the action starts, or its own business precondition stops holding because
// another RPC settled the work first. Without that disjunct a MergeActor trace
// where CancelByRun removes the queued ticket before the dispatch loop runs is
// reported as a false liveness violation.
func TestGenTLA_LivenessToleratesExternalDrain(t *testing.T) {
	module := seqOpsModule(t)
	live := actionBody(t, module, "Live_ClaimProgress")
	if !strings.Contains(live, `<>(sf_claim_pc # "IDLE" \/ ~(`) {
		t.Fatalf("the progress property must accept a settled precondition:\n%s", live)
	}
	if !strings.Contains(live, `Len(state.queue) > 0)))`) {
		t.Fatalf("the settled disjunct must negate the action's own guard:\n%s", live)
	}
}

// TestGenTLA_EmitAcceptsCorrelationID proves the TLA+ backend tolerates the
// optional fifth s.Emit argument: the correlation id is a transport concern only
// and must not appear in the abstract message record.
func TestGenTLA_EmitAcceptsCorrelationID(t *testing.T) {
	module := seqOpsModule(t)
	body := actionBody(t, module, "Correlate")
	if !strings.Contains(body, "kind |-> ") || !strings.Contains(body, "event |-> ") {
		t.Fatalf("a correlated emit must still produce a message record:\n%s", body)
	}
	if strings.Contains(body, "correlation") {
		t.Fatalf("the correlation id must not leak into the abstract model:\n%s", body)
	}
}

// TestGenGo_EmitCorrelationID proves the Go backend records the fifth s.Emit
// argument as the outbox correlation id so receivers can map the row back to its
// originating ticket.
func TestGenGo_EmitCorrelationID(t *testing.T) {
	ir, issues, err := specgen.Check(filepath.Join("testdata", "tlaseqops"))
	if err != nil || len(issues) != 0 {
		t.Fatalf("specgen.Check: %v %v", err, issues)
	}
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{})
	if err != nil {
		t.Fatalf("GenerateGo: %v", err)
	}
	var actor string
	for name, body := range files {
		if strings.HasSuffix(name, "_actor.gen.go") {
			actor = string(body)
		}
	}
	if !strings.Contains(actor, "CorrelationID:   req.TicketID,") {
		t.Fatalf("the fifth s.Emit argument must become the outbox correlation id:\n%s", actor)
	}
}
