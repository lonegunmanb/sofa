//go:build formal

package tla

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
	"github.com/lonegunmanb/sofa/nib/specgen"
)

const (
	stage13FormalTimeout          = 10 * time.Minute
	stage13TaskRegistryCompose    = "nib/contracts/taskregistry/task_registry_compose.go"
	stage13ControllerTaskCompose  = "nib/contracts/controllertask/controller_task_compose.go"
	stage13ClosedNeverReopenedCfg = `SPECIFICATION Spec
INVARIANTS
  TypeOK
  ClusterInv_ClosedNeverReopened
`
	stage13ClosedClaimNeverLeased = `Stage13ClosedClaimNeverReacquiresLease ==
    \A c \in Claims : c \in release_acked => LeaseOf(c) = {}`
)

// requireStage13Prereqs reports the repository root and skips when the pinned
// TLC jar or any launcher (container runtime or host java) is unavailable.
func requireStage13Prereqs(t *testing.T) string {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	explicitRunner := strings.TrimSpace(os.Getenv(tlcrunner.RuntimeEnv)) != ""
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(tlcrunner.JarRelPath))); err != nil {
		if explicitRunner {
			t.Fatalf("pinned TLC jar is missing while %s is set; run scripts/fetch-tla2tools first: %v",
				tlcrunner.RuntimeEnv, err)
		}
		t.Skipf("pinned TLC jar is missing; run scripts/fetch-tla2tools first: %v", err)
	}
	if _, err := tlcrunner.DetectRuntime(nil); err != nil {
		if explicitRunner {
			t.Fatalf("no TLC runtime available while %s is set: %v", tlcrunner.RuntimeEnv, err)
		}
		t.Skipf("no TLC runtime available for the formal check: %v", err)
	}
	return root
}

// loadStage13Compose renders a cluster through the same generator and
// declaration that produced the committed verification artifacts.
func loadStage13Compose(t *testing.T, root, rel string) (string, []byte, []byte) {
	t.Helper()
	unit, err := specgen.ParseComposeFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("specgen.ParseComposeFile(%s): %v", rel, err)
	}
	tlaBytes, cfgBytes, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("specgen.GenerateCompose(%s): %v", rel, err)
	}
	if unit.Name == "" {
		t.Fatalf("compose declaration %s rendered without a module name", rel)
	}
	return unit.Name, tlaBytes, cfgBytes
}

// runStage13TLC writes one module/config pair into a scratch directory and
// executes it with the pinned tlc2.TLC launcher selected by tlcrunner.
func runStage13TLC(t *testing.T, root, name string, tla, cfg []byte) tlcrunner.Result {
	t.Helper()
	dir := t.TempDir()
	tlaPath := filepath.Join(dir, name+".tla")
	cfgPath := filepath.Join(dir, name+".cfg")
	if err := os.WriteFile(tlaPath, tla, 0o644); err != nil {
		t.Fatalf("write %s: %v", tlaPath, err)
	}
	if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
		t.Fatalf("write %s: %v", cfgPath, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), stage13FormalTimeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	result, err := runner.Verify(ctx, tlcrunner.ModelArtifact{
		Name: name, Dir: dir, TLAFile: tlaPath, CFGFile: cfgPath, TLA: tla, CFG: cfg,
	})
	if err != nil {
		t.Fatalf("TLC runner for %s: %v", name, err)
	}
	t.Logf("%s: exit=%d distinct_states=%d in %s", name, result.ExitCode, result.DistinctStates, result.Duration)
	return result
}

// replaceStage13Once replaces exactly one fragment of a rendered artifact so a
// generator change fails here instead of silently running an unmutated model.
func replaceStage13Once(t *testing.T, src []byte, old, replacement string) []byte {
	t.Helper()
	text := string(src)
	if n := strings.Count(text, old); n != 1 {
		t.Fatalf("expected exactly one occurrence of %q, found %d", old, n)
	}
	return []byte(strings.Replace(text, old, replacement, 1))
}

// appendStage13Operator adds one operator definition before the module's
// closing terminator so the committed positive model stays untouched.
func appendStage13Operator(t *testing.T, tla []byte, operator string) []byte {
	t.Helper()
	text := strings.TrimRight(string(tla), "\n")
	const terminator = "===="
	if !strings.HasSuffix(text, terminator) {
		t.Fatalf("generated module does not end with %q", terminator)
	}
	body := strings.TrimRight(strings.TrimSuffix(text, terminator), "\n")
	return []byte(body + "\n\n" + operator + "\n\n" + terminator + "\n")
}

// assertStage13Violated asserts that TLC rejected the model and named the exact
// expected obligation, so an unrelated failure cannot satisfy the control.
func assertStage13Violated(t *testing.T, result tlcrunner.Result, want string) string {
	t.Helper()
	combined := result.Stdout + result.Stderr
	if result.ExitCode == 0 {
		t.Fatalf("TLC accepted the defective model (expected %q):\n%s", want, combined)
	}
	if !strings.Contains(combined, want) {
		t.Fatalf("TLC output does not contain %q:\n%s", want, combined)
	}
	return combined
}

// assertStage13TraceContains proves the counterexample actually traversed the
// expected protocol actions instead of failing through an unrelated path.
func assertStage13TraceContains(t *testing.T, combined string, actions ...string) {
	t.Helper()
	for _, action := range actions {
		if !strings.Contains(combined, action) {
			t.Fatalf("counterexample trace does not contain %q:\n%s", action, combined)
		}
	}
}

// removeClosedClaimsReleaseWrite drops only the normal-release tombstone in
// RegistryCloseFreed. The other two close paths keep writing ClosedClaims.
func removeClosedClaimsReleaseWrite(t *testing.T, tla []byte) []byte {
	t.Helper()
	const before = `    /\ pending' = pending \ {c}
    /\ closed' = closed \cup {c}
    /\ close_reason' = [close_reason EXCEPT ![c] = "Freed"]`
	const after = `    /\ pending' = pending \ {c}
    /\ closed' = closed
    /\ close_reason' = [close_reason EXCEPT ![c] = "Freed"]`
	mutant := replaceStage13Once(t, tla, before, after)
	if strings.Contains(string(mutant), before) {
		t.Fatal("normal-release ClosedClaims write survived the mutation")
	}
	return mutant
}

// isolateLateClaimReplay pins the unrelated interleavings that would otherwise
// dominate the shortest trace: a release happens without a claim request in
// flight, duplicate claims only model an outstanding reservation, and an
// already-issued key is not re-enqueued. The committed positive model and its
// full action set remain untouched; only the in-memory negative-control copy
// is constrained so the missing tombstone must be witnessed by the late
// ClaimSlot replay.
func isolateLateClaimReplay(t *testing.T, tla []byte) []byte {
	t.Helper()
	isolated := replaceStage13Once(t, tla,
		"RegistryCloseFreed(c) ==\n    /\\ ReleaseRequest(c) \\in rpc_inflight\n    /\\ Leased(c)\n",
		"RegistryCloseFreed(c) ==\n    /\\ ReleaseRequest(c) \\in rpc_inflight\n    /\\ Leased(c)\n    /\\ ClaimRequest(c) \\notin rpc_inflight\n",
	)
	isolated = replaceStage13Once(t, isolated,
		"TaskEnqueue(c) ==\n    /\\ c \\notin closed\n",
		"TaskEnqueue(c) ==\n    /\\ c \\notin closed\n    /\\ c \\notin issued\n",
	)
	isolated = replaceStage13Once(t, isolated,
		"    /\\ ReservedWorkers(c) # Workers\n",
		"    /\\ ReservedWorkers(c) # Workers\n    /\\ ReservedWorkers(c) # {}\n",
	)
	return isolated
}

// TestFormal_Stage13ClosedClaimsReleaseNegativeControl proves the normal
// release tombstone is load bearing. Removing it lets a replayed ClaimSlot
// reserve and re-lease a closed key, refuting both the generated
// ClusterInv_ClosedNeverReopened obligation and the lease-only consequence.
func TestFormal_Stage13ClosedClaimsReleaseNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	name, tla, _ := loadStage13Compose(t, root, stage13TaskRegistryCompose)
	if name != "TaskRegistryCluster" {
		t.Fatalf("compose module name = %q, want TaskRegistryCluster", name)
	}
	mutant := removeClosedClaimsReleaseWrite(t, tla)
	isolated := isolateLateClaimReplay(t, mutant)
	reopened := runStage13TLC(t, root, name, isolated, []byte(stage13ClosedNeverReopenedCfg))
	combined := assertStage13Violated(t, reopened, "Invariant ClusterInv_ClosedNeverReopened is violated")
	assertStage13TraceContains(t, combined, "NetworkReplayClaim", "RegistryReserveClaim")

	leaseCfg := []byte("SPECIFICATION Spec\nINVARIANTS\n  TypeOK\n  Stage13ClosedClaimNeverReacquiresLease\n")
	withLeaseCheck := appendStage13Operator(t, isolated, stage13ClosedClaimNeverLeased)
	released := runStage13TLC(t, root, name, withLeaseCheck, leaseCfg)
	leaseTrace := assertStage13Violated(t, released, "Invariant Stage13ClosedClaimNeverReacquiresLease is violated")
	assertStage13TraceContains(t, leaseTrace, "NetworkReplayClaim", "RegistryReserveClaim", "TaskAcceptGrant")
}

// TestFormal_Stage13LostTerminalReceiptNegativeControl proves the retained
// TerminalReceipt is what blocks reauthorization. Running the generated
// ControllerFaultySpec lets TLC drop the receipt, reauthorize the completed
// task, and execute it a second time, refuting the duplicate-execution
// invariant while the verified Next stays receipt-preserving.
func TestFormal_Stage13LostTerminalReceiptNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	name, tla, cfg := loadStage13Compose(t, root, stage13ControllerTaskCompose)
	if name != "ControllerTask" {
		t.Fatalf("compose module name = %q, want ControllerTask", name)
	}
	faultyCfg := replaceStage13Once(t, cfg, "SPECIFICATION Spec", "SPECIFICATION ControllerFaultySpec")
	result := runStage13TLC(t, root, name, tla, faultyCfg)
	combined := assertStage13Violated(t, result, "Invariant ClusterInv_NoDuplicateExecutionOnReauthorization is violated")
	assertStage13TraceContains(t, combined,
		"ControllerLoseTerminalReceipt",
		"ControllerReauthorizeSubmit",
		"TaskStartExecution",
	)
	if got := strings.Count(combined, "TaskStartExecution"); got < 2 {
		t.Fatalf("counterexample trace shows %d execution(s), want at least 2:\n%s", got, combined)
	}
}
