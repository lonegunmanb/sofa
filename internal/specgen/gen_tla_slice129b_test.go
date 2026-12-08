package specgen_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/specgen"
)

// setActorModule renders the slice-129b TLA+ fixture.
func setActorModule(t *testing.T) string {
	t.Helper()
	ir, issues, err := specgen.Check(filepath.Join("testdata", "tlasetactor"))
	if err != nil {
		t.Fatalf("specgen.Check: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("the tlasetactor fixture must be finding-free, got %v", issues)
	}
	module, _, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("GenerateTLA: %v", err)
	}
	return string(module)
}

// actionBody returns the rendered text of one operator definition.
func actionBody(t *testing.T, module, name string) string {
	t.Helper()
	start := strings.Index(module, name+" ==\n")
	if start < 0 {
		t.Fatalf("operator %s is missing:\n%s", name, module)
	}
	end := strings.Index(module[start+len(name)+4:], " ==\n")
	if end < 0 {
		return module[start:]
	}
	return module[start : start+len(name)+4+end]
}

// TestGenTLA_SetKindCtrlField proves an unordered kind=Set control field becomes
// a TLA+ set with no length bound and set-typed container operations.
func TestGenTLA_SetKindCtrlField(t *testing.T) {
	module := setActorModule(t)
	if !strings.Contains(module, "pending_releases : SUBSET Tickets") {
		t.Fatalf("kind=Set must type the field as a set:\n%s", module)
	}
	if !strings.Contains(module, "pending_releases |-> {}") {
		t.Fatalf("a set control field must start empty:\n%s", module)
	}
	if strings.Contains(module, "MaxPendingReleases") {
		t.Fatalf("an unordered set must not need a sequence length bound:\n%s", module)
	}
	enqueue := actionBody(t, module, "Enqueue")
	if !strings.Contains(enqueue, "\\cup {") {
		t.Fatalf("SetAdd must union the element in:\n%s", enqueue)
	}
	if !strings.Contains(module, "\\cup {") {
		t.Fatalf("SetAdd must union the element in:\n%s", module)
	}
	if !strings.Contains(module, " \\ {") {
		t.Fatalf("SetDel must subtract the element:\n%s", module)
	}
	if !strings.Contains(module, "Cardinality(state.pending_releases)") {
		t.Fatalf("SetLen and len(set) must become Cardinality:\n%s", module)
	}
	if !strings.Contains(module, ") \\in state.pending_releases") && !strings.Contains(module, "\\in state.pending_releases") {
		t.Fatalf("SetHas must become membership:\n%s", module)
	}
}

// TestGenTLA_SetPeekExistentialPin proves SetPeek pins a nondeterministic member
// of the set through an existential binder.
func TestGenTLA_SetPeekExistentialPin(t *testing.T) {
	module := setActorModule(t)
	stage0 := actionBody(t, module, "Stage0_SweepReleases")
	if !strings.Contains(stage0, "\\E peek1 \\in state.pending_releases") {
		t.Fatalf("SetPeek must bind an arbitrary set member:\n%s", stage0)
	}
	if !strings.Contains(stage0, "sf_sweep_releases_arg1' = peek1") {
		t.Fatalf("the pinned slot must be assigned from the binder:\n%s", stage0)
	}
	if !strings.Contains(stage0, "Cardinality(state.pending_releases) > 0") {
		t.Fatalf("the existential must be guarded by a non-empty set:\n%s", stage0)
	}
}

// TestGenTLA_MultiplePinIDSlots proves one single-flight action keeps one slot
// per PinID, numbered from one.
func TestGenTLA_MultiplePinIDSlots(t *testing.T) {
	module := setActorModule(t)
	for _, want := range []string{
		"sf_sweep_releases_arg1 \\in",
		"sf_sweep_releases_arg2 \\in",
		"sf_sweep_releases_arg1 = \"none\"",
		"sf_sweep_releases_arg2 = \"none\"",
	} {
		if !strings.Contains(module, want) {
			t.Fatalf("multiple PinID slots are not declared consistently (%q):\n%s", want, module)
		}
	}
	if strings.Contains(module, "sf_sweep_releases_arg \\in") {
		t.Fatalf("a multi-PinID action must not keep the single slot name:\n%s", module)
	}
	stage0 := actionBody(t, module, "Stage0_SweepReleases")
	if !strings.Contains(stage0, "sf_sweep_releases_arg2' = Head(state.queue)") {
		t.Fatalf("the second slot must pin SeqHead:\n%s", stage0)
	}
}

// TestGenTLA_LivenessUsesOwnGuards proves the liveness antecedent is the
// action's own business precondition and never the wake bit.
func TestGenTLA_LivenessUsesOwnGuards(t *testing.T) {
	module := setActorModule(t)
	live := actionBody(t, module, "Live_SweepReleasesProgress")
	if !strings.Contains(live, "Cardinality(state.pending_releases) > 0") {
		t.Fatalf("liveness must use the action's own guard:\n%s", live)
	}
	if strings.Contains(live, "Len(state.queue)") {
		t.Fatalf("liveness must not bind the first sequence field:\n%s", live)
	}
	if strings.Contains(live, "sf_sweep_releases_wake") || strings.Contains(live, "reminders") {
		t.Fatalf("liveness must never assume the wake precondition:\n%s", live)
	}
}
