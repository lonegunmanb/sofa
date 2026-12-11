package specgen_test

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/specgen"
)

// TestPublicationSpec_GeneratesVerifiedModelAndMutationsChangeIt is the Tier 1
// control for the formal Publication checks. It proves the shipped contract is
// finding-free, the generator emits every obligation the formal config asks TLC
// to check, and the exact text fragments the negative controls mutate are still
// present. The formal tests then only have to prove TLC accepts the positive
// model and refutes the two mutants.
func TestPublicationSpec_GeneratesVerifiedModelAndMutationsChangeIt(t *testing.T) {
	ir, issues, err := specgen.Check(publicationSpecPath)
	if err != nil {
		t.Fatalf("specgen.Check(%q): %v", publicationSpecPath, err)
	}
	if len(issues) != 0 {
		t.Fatalf("%s must be finding-free, got %v", publicationSpecPath, issues)
	}
	if ir.Name != "Publication" || ir.ActorType != "PublicationActor" {
		t.Fatalf("unexpected publication actor identity: name=%q type=%q", ir.Name, ir.ActorType)
	}

	wantInvariants := []string{
		"Inv_OpPersistedBeforeWrite",
		"Inv_StaleWriteIsolated",
		"Inv_ConfirmedMatchesTip",
		"Inv_NoReleaseBeforeConfirmation",
		"Inv_NoDuplicateRelease",
		"Inv_UnknownRequiresReconcile",
		"Inv_WorkerEpochBinding",
	}
	var gotInvariants []string
	for _, invariant := range ir.Invariants {
		gotInvariants = append(gotInvariants, invariant.Name)
	}
	if !slices.Equal(gotInvariants, wantInvariants) {
		t.Fatalf("publication invariants drifted:\n got %v\nwant %v", gotInvariants, wantInvariants)
	}

	wantLiveness := []string{
		"Live_ReconcileProgress",
		"Live_ConfirmAfterRemoteUpdate",
		"Live_ReleasesFollowConfirmation",
	}
	var gotLiveness []string
	for _, property := range ir.Liveness {
		gotLiveness = append(gotLiveness, property.Name)
	}
	if !slices.Equal(gotLiveness, wantLiveness) {
		t.Fatalf("publication liveness properties drifted:\n got %v\nwant %v", gotLiveness, wantLiveness)
	}

	tla, cfg, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA: %v", err)
	}
	if !bytes.Contains(tla, []byte("---- MODULE Publication ----")) {
		t.Fatalf("generated module has the wrong header:\n%s", tla)
	}

	for _, want := range append([]string{"TypeOK"}, wantInvariants...) {
		if !strings.Contains(string(tla), want+" ==") {
			t.Errorf("generated module is missing invariant %q", want)
		}
		if !strings.Contains(string(cfg), "  "+want) {
			t.Errorf("generated config does not check invariant %q:\n%s", want, cfg)
		}
	}
	for _, want := range append([]string{"Live_IssuePushProgress"}, wantLiveness...) {
		if !strings.Contains(string(tla), want+" ==") {
			t.Errorf("generated module is missing property %q", want)
		}
		if !strings.Contains(string(cfg), "  "+want) {
			t.Errorf("generated config does not check property %q:\n%s", want, cfg)
		}
	}
	if !strings.Contains(string(cfg), "SPECIFICATION Spec") {
		t.Fatalf("generated config has no SPECIFICATION:\n%s", cfg)
	}
	if bytes.Contains(tla, []byte("\r")) || bytes.Contains(cfg, []byte("\r")) {
		t.Fatal("generated publication artifacts contain CR; they must be LF only")
	}

	againTLA, againCFG, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA (second run): %v", err)
	}
	if !bytes.Equal(tla, againTLA) || !bytes.Equal(cfg, againCFG) {
		t.Fatal("GenerateTLA is not deterministic for the publication contract")
	}

	for _, mutation := range []publicationMutation{
		publicationStaleWriteGuardMutation,
		publicationPrematureMergeReleaseMutation,
	} {
		mutant := mutation.apply(t, tla)
		if bytes.Equal(mutant, tla) {
			t.Fatalf("publication mutation %q did not change the generated module", mutation.name)
		}
	}

	stale := string(publicationStaleWriteGuardMutation.apply(t, tla))
	for _, guard := range []string{publicationStaleTipGuard, publicationStaleGenerationGuard} {
		if strings.Contains(stale, guard) {
			t.Fatalf("stale-write mutation left guard %q in the module", guard)
		}
	}
	if got := strings.Count(stale, "(TRUE)"); got != 2 {
		t.Fatalf("stale-write mutation must replace exactly two CAS guards with (TRUE), found %d", got)
	}

	if !strings.Contains(string(tla), publicationPrematureReleaseOld) {
		t.Fatalf("unmutated module no longer contains the premature-release target fragment:\n%s", publicationPrematureReleaseOld)
	}
	premature := string(publicationPrematureMergeReleaseMutation.apply(t, tla))
	if strings.Contains(premature, publicationPrematureReleaseOld) {
		t.Fatal("premature-release mutation left the confirmation-gated Merge release in the module")
	}
	if !strings.Contains(premature, publicationPrematureReleaseNew) {
		t.Fatalf("premature-release mutation did not install the early-release branch:\n%s", publicationPrematureReleaseNew)
	}
}
