//go:build formal

package specgen_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/specgen"
	"github.com/lonegunmanb/sofa/nib/tlcrunner"
)

const (
	processRegistryFormalTimeout     = 20 * time.Minute
	processRegistryMaxDistinctStates = 500000
	processRegistryInvariantMessage  = "Invariant Inv_NoSupersededPendingOrDrain is violated"
)

func renderProcessRegistryFormalModel(t *testing.T, root string) ([]byte, []byte) {
	t.Helper()
	specPath := filepath.Join(root, "nib", "contracts", "registry", "registry_spec.go")
	ir, issues, err := specgen.Check(specPath)
	if err != nil {
		t.Fatalf("specgen.Check(%q): %v", specPath, err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected ProcessRegistry spec issue: %s", issue.String())
	}
	tla, cfg, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA(ProcessRegistry): %v", err)
	}
	if len(ir.Invariants) == 0 {
		t.Fatal("ProcessRegistry spec emitted no formal invariants")
	}
	return tla, cfg
}

func runProcessRegistryFormalModel(t *testing.T, root string, tla, cfg []byte) tlcrunner.Result {
	t.Helper()
	dir := t.TempDir()
	tlaPath := filepath.Join(dir, "ProcessRegistry.tla")
	cfgPath := filepath.Join(dir, "ProcessRegistry.cfg")
	if err := os.WriteFile(tlaPath, tla, 0o644); err != nil {
		t.Fatalf("write ProcessRegistry.tla: %v", err)
	}
	if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
		t.Fatalf("write ProcessRegistry.cfg: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), processRegistryFormalTimeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	result, err := runner.Verify(ctx, tlcrunner.ModelArtifact{
		Name:    "ProcessRegistry",
		Dir:     dir,
		TLAFile: tlaPath,
		CFGFile: cfgPath,
		TLA:     tla,
		CFG:     cfg,
	})
	if err != nil {
		t.Fatalf("TLC runner for ProcessRegistry: %v", err)
	}
	t.Logf("ProcessRegistry: exit=%d distinct_states=%d in %s",
		result.ExitCode, result.DistinctStates, result.Duration)
	return result
}

func replaceProcessRegistryText(t *testing.T, text, old, new string, want int) string {
	t.Helper()
	if got := strings.Count(text, old); got != want {
		t.Fatalf("expected %d occurrence(s) of %q, found %d", want, old, got)
	}
	return strings.ReplaceAll(text, old, new)
}

func replaceInClaimGrantedRegion(t *testing.T, text, old, new string, want int) string {
	t.Helper()
	const actionHeader = "ClaimSlot ==\n"
	start := strings.Index(text, actionHeader)
	if start < 0 {
		t.Fatal("ProcessRegistry.tla is missing the ClaimSlot action")
	}
	regionStart := start + len(actionHeader)
	guardRel := strings.Index(text[regionStart:], "state.claim_held[req_lease_key]")
	if guardRel < 0 {
		t.Fatal("ProcessRegistry.tla is missing the ClaimGrantedDraining guard after ClaimSlot")
	}
	regionEnd := regionStart + guardRel
	region := text[regionStart:regionEnd]
	if got := strings.Count(region, old); got != want {
		t.Fatalf("expected %d occurrence(s) in the ClaimGranted region of %q, found %d",
			want, old, got)
	}
	mutated := strings.ReplaceAll(region, old, new)
	return text[:regionStart] + mutated + text[regionEnd:]
}

func TestFormalProcessRegistry_GeneratedArtifactsMatchSpec(t *testing.T) {
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	generatedTLA, generatedCFG := renderProcessRegistryFormalModel(t, root)
	generatedDir := filepath.Join(root, filepath.FromSlash(tlcrunner.GeneratedRelDir))
	for _, item := range []struct {
		name      string
		generated []byte
	}{
		{name: "ProcessRegistry.tla", generated: generatedTLA},
		{name: "ProcessRegistry.cfg", generated: generatedCFG},
	} {
		committedPath := filepath.Join(generatedDir, item.name)
		committed, readErr := os.ReadFile(committedPath)
		if readErr != nil {
			t.Fatalf("read committed generated artifact %s: %v", item.name, readErr)
		}
		if !bytes.Equal(committed, item.generated) {
			t.Fatalf("committed %s drifted from generator output; run scripts/verify-tla.sh --update-lock", item.name)
		}
	}
}

func TestFormalProcessRegistry_PositiveAndStateBudget(t *testing.T) {
	root := requireSpecgenFormalPrereqs(t)
	tla, cfg := renderProcessRegistryFormalModel(t, root)
	if states, ok := specgenProofMatchesLock(root, "ProcessRegistry", tla, cfg); ok {
		if states > processRegistryMaxDistinctStates {
			t.Fatalf("ProcessRegistry state budget exceeded: locked %d distinct states, budget %d",
				states, processRegistryMaxDistinctStates)
		}
		t.Logf("ProcessRegistry: SKIP redundant TLC (matched %s, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)",
			tlcrunner.LockRelPath, states)
		return
	}
	result := runProcessRegistryFormalModel(t, root, tla, cfg)
	if result.ExitCode != 0 {
		t.Fatalf("TLC rejected the positive ProcessRegistry model with exit code %d:\n%s%s",
			result.ExitCode, result.Stdout, result.Stderr)
	}
	if result.DistinctStates == 0 {
		t.Fatalf("TLC reported success without exploring any state:\n%s", result.Stdout)
	}
	if result.DistinctStates > processRegistryMaxDistinctStates {
		t.Fatalf("ProcessRegistry state budget exceeded: got %d distinct states, budget %d",
			result.DistinctStates, processRegistryMaxDistinctStates)
	}
}

func requireProcessRegistryNegativeControl(t *testing.T, mutated []byte, cfg []byte, root string) {
	t.Helper()
	result := runProcessRegistryFormalModel(t, root, mutated, cfg)
	if result.ExitCode == 0 {
		t.Fatalf("TLC accepted the mutated ProcessRegistry model without a counterexample:\n%s",
			result.Stdout)
	}
	combined := result.Stdout + result.Stderr
	if !strings.Contains(combined, processRegistryInvariantMessage) {
		t.Fatalf("TLC did not report %q:\n%s", processRegistryInvariantMessage, combined)
	}
}

func TestFormalProcessRegistry_NegControl_StaleGenEntersDrainAfterActiveLease(t *testing.T) {
	root := requireSpecgenFormalPrereqs(t)
	tla, cfg := renderProcessRegistryFormalModel(t, root)
	mutated := replaceProcessRegistryText(t,
		string(tla),
		`((~(state.claim_held[req_lease_key]) /\ (proj_lease_gen > state.owner_active_gen[proj_owner_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))`,
		`((~(state.claim_held[req_lease_key])) /\ (proj_lease_gen >= state.owner_pending_gen[proj_owner_key]))`,
		20,
	)
	requireProcessRegistryNegativeControl(t, []byte(mutated), cfg, root)
}

func TestFormalProcessRegistry_NegControl_GrantForgetsToEvictPendingGen(t *testing.T) {
	root := requireSpecgenFormalPrereqs(t)
	tla, cfg := renderProcessRegistryFormalModel(t, root)
	mutated := replaceInClaimGrantedRegion(t,
		string(tla),
		`[state.owner_pending_gen EXCEPT ![proj_owner_key] = ClampMaxOwnerPendingGen(0)]`,
		`state.owner_pending_gen`,
		8,
	)
	requireProcessRegistryNegativeControl(t, []byte(mutated), cfg, root)
}

func TestFormalProcessRegistry_NegControl_LegacyZeroGenWritesDrainOwner(t *testing.T) {
	root := requireSpecgenFormalPrereqs(t)
	tla, cfg := renderProcessRegistryFormalModel(t, root)
	mutated := replaceProcessRegistryText(t,
		string(tla),
		`!.drain_holder = req_lease_key, !.drain_owner = "none", !.drain_phase = "RESERVED"`,
		`!.drain_holder = req_lease_key, !.drain_owner = "o1", !.drain_phase = "RESERVED"`,
		4,
	)
	requireProcessRegistryNegativeControl(t, []byte(mutated), cfg, root)
}
