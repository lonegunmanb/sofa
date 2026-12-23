//go:build formal

package specgen_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/specgen"
	"github.com/lonegunmanb/sofa/nib/tlcrunner"
)

const specgenFormalTimeout = 10 * time.Minute

type turnGateReplacement struct {
	old   string
	new   string
	count int
}

type turnGateMutation struct {
	name         string
	invariant    string
	property     string
	replacements []turnGateReplacement
}

var turnGateMutations = []turnGateMutation{
	{
		name:      "skip_flush_acknowledgement",
		invariant: "Inv_HostToolCausalBarrier",
		replacements: []turnGateReplacement{
			{
				old:   `!.flushed = TRUE, !.host_phase = "NEED_FLUSH"`,
				new:   `!.host_phase = "NEED_FLUSH"`,
				count: 1,
			},
			{
				old:   `!.flushed = TRUE, !.host_phase = "READY_TO_EXEC"`,
				new:   `!.host_phase = "READY_TO_EXEC"`,
				count: 3,
			},
			{
				old:   `!.flushed = TRUE, !.host_phase = "IDLE"`,
				new:   `!.host_phase = "IDLE"`,
				count: 1,
			},
		},
	},
	{
		name:      "cross_argument_reservation_steal",
		invariant: "Inv_NoReservationStealing",
		replacements: []turnGateReplacement{
			{
				old:   `/\ (state.active_reservations = 0)`,
				new:   `/\ TRUE`,
				count: 8,
			},
		},
	},
	{
		name:      "duplicate_quota_charge",
		invariant: "Inv_AtMostOnceQuotaCharge",
		replacements: []turnGateReplacement{
			{
				old:   `/\ (state.quota_charges = 0)`,
				new:   `/\ TRUE`,
				count: 8,
			},
		},
	},
	{
		name:     "suppress_handoff_preemption",
		property: "Temporal properties were violated",
		replacements: []turnGateReplacement{
			{
				old:   `!.handoff_preempted = TRUE, `,
				new:   ``,
				count: 3,
			},
		},
	},
	{
		name:     "suppress_orphan_slot_reclamation",
		property: "Temporal properties were violated",
		replacements: []turnGateReplacement{
			{
				old:   `THEN ClampMaxSlots(0) ELSE state.slots[call]`,
				new:   `THEN state.slots[call] ELSE state.slots[call]`,
				count: 4,
			},
		},
	},
}

func requireSpecgenFormalPrereqs(t *testing.T) string {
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

func renderTurnGateFormalModel(t *testing.T, root string) ([]byte, []byte) {
	t.Helper()
	specDir := filepath.Join(root, "nib", "contracts", "turngate")
	ir, issues, err := specgen.Check(specDir)
	if err != nil {
		t.Fatalf("specgen.Check(%q): %v", specDir, err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected TurnGate spec issue: %s", issue.String())
	}
	tla, cfg, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA(TurnGate): %v", err)
	}
	if len(ir.Invariants) == 0 {
		t.Fatal("TurnGate spec emitted no formal invariants")
	}
	return tla, cfg
}

func mutateTurnGateFormalModel(t *testing.T, tla []byte, mutation turnGateMutation) []byte {
	t.Helper()
	text := string(tla)
	for _, rule := range mutation.replacements {
		if n := strings.Count(text, rule.old); n != rule.count {
			t.Fatalf("%s: expected %d occurrence(s) of %q, found %d",
				mutation.name, rule.count, rule.old, n)
		}
		text = strings.ReplaceAll(text, rule.old, rule.new)
	}
	return []byte(text)
}

func runSpecgenFormalModel(t *testing.T, root, modelName string, tla, cfg []byte) tlcrunner.Result {
	t.Helper()
	dir := t.TempDir()
	tlaPath := filepath.Join(dir, modelName+".tla")
	cfgPath := filepath.Join(dir, modelName+".cfg")
	if err := os.WriteFile(tlaPath, tla, 0o644); err != nil {
		t.Fatalf("write %s.tla: %v", modelName, err)
	}
	if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
		t.Fatalf("write %s.cfg: %v", modelName, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), specgenFormalTimeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	result, err := runner.Verify(ctx, tlcrunner.ModelArtifact{
		Name:    modelName,
		Dir:     dir,
		TLAFile: tlaPath,
		CFGFile: cfgPath,
		TLA:     tla,
		CFG:     cfg,
	})
	if err != nil {
		t.Fatalf("TLC runner for %q: %v", modelName, err)
	}
	t.Logf("%s: exit=%d distinct_states=%d in %s",
		modelName, result.ExitCode, result.DistinctStates, result.Duration)
	return result
}

func TestFormalTurnGate_GeneratedArtifactsMatchSpec(t *testing.T) {
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	generatedTLA, generatedCFG := renderTurnGateFormalModel(t, root)
	generatedDir := filepath.Join(root, filepath.FromSlash(tlcrunner.GeneratedRelDir))
	for _, item := range []struct {
		name      string
		generated []byte
	}{
		{name: "TurnGate.tla", generated: generatedTLA},
		{name: "TurnGate.cfg", generated: generatedCFG},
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

func specgenProofMatchesLock(root, name string, tla, cfg []byte) (int64, bool) {
	if os.Getenv("SOFA_TLA_FORCE") == "1" {
		return 0, false
	}
	lock, err := tlcrunner.LoadLock(filepath.Join(root, filepath.FromSlash(tlcrunner.LockRelPath)))
	if err != nil || lock == nil {
		return 0, false
	}
	jarSHA, err := tlcrunner.FileSHA256(filepath.Join(root, filepath.FromSlash(tlcrunner.JarRelPath)))
	if err != nil || jarSHA == "" || jarSHA != lock.TLA2ToolsSHA256 {
		return 0, false
	}
	rec, ok := lock.Models[name]
	if !ok || rec.DistinctStates <= 0 {
		return 0, false
	}
	if rec.ArtifactSHA256 != tlcrunner.ComputeModelArtifactSHA256(tla, cfg) {
		return 0, false
	}
	return rec.DistinctStates, true
}

func TestFormalTurnGate_Positive(t *testing.T) {
	root := requireSpecgenFormalPrereqs(t)
	tla, cfg := renderTurnGateFormalModel(t, root)
	if states, ok := specgenProofMatchesLock(root, "TurnGate", tla, cfg); ok {
		t.Logf("TurnGate: SKIP redundant TLC (matched %s, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)", tlcrunner.LockRelPath, states)
		return
	}
	result := runSpecgenFormalModel(t, root, "TurnGate", tla, cfg)
	if result.ExitCode != 0 {
		t.Fatalf("TLC rejected the positive TurnGate model with exit code %d:\n%s%s",
			result.ExitCode, result.Stdout, result.Stderr)
	}
	if result.DistinctStates == 0 {
		t.Fatalf("TLC reported success without exploring any state:\n%s", result.Stdout)
	}
}

func TestFormalTurnGate_NegativeControls(t *testing.T) {
	root := requireSpecgenFormalPrereqs(t)
	tla, cfg := renderTurnGateFormalModel(t, root)
	for _, mutation := range turnGateMutations {
		t.Run(mutation.name, func(t *testing.T) {
			mutated := mutateTurnGateFormalModel(t, tla, mutation)
			result := runSpecgenFormalModel(t, root, "TurnGate", mutated, cfg)
			if result.ExitCode == 0 {
				t.Fatalf("TLC accepted mutation %q without a counterexample:\n%s",
					mutation.name, result.Stdout)
			}
			combined := result.Stdout + result.Stderr
			want := mutation.property
			if mutation.invariant != "" {
				want = fmt.Sprintf("Invariant %s is violated", mutation.invariant)
			}
			if !strings.Contains(combined, want) {
				t.Fatalf("TLC did not report %q for mutation %q:\n%s",
					want, mutation.name, combined)
			}
		})
	}
}
