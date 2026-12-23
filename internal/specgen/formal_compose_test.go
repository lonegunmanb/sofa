//go:build formal

package specgen_test

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

// composeDeclaration is the cluster declaration exercised by every formal check
// below, always resolved through the repository so the committed artefacts and
// these runs cannot describe two different clusters.
const composeDeclaration = "merge_registry_compose.go"

// loadComposeModel renders the joint module and config for a compose
// declaration, so a formal run always checks exactly the bytes the generator
// ships to verification/tla/generated.
func loadComposeModel(t *testing.T, root, declaration string) (string, []byte, []byte) {
	t.Helper()
	unit, err := specgen.ParseComposeFile(filepath.Join(root, "contracts", "actors", declaration))
	if err != nil {
		t.Fatalf("specgen.ParseComposeFile(%q): %v", declaration, err)
	}
	tlaBytes, cfgBytes, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("specgen.GenerateCompose(%q): %v", declaration, err)
	}
	if unit.Name == "" {
		t.Fatalf("compose declaration %q rendered without a module name", declaration)
	}
	return unit.Name, tlaBytes, cfgBytes
}

// mutateComposeModule replaces exactly one fragment of the rendered module. A
// generator change that moves or renames the fragment fails here instead of
// silently running an unmutated (and therefore passing) model.
func mutateComposeModule(t *testing.T, tla []byte, old, new string) []byte {
	t.Helper()
	text := string(tla)
	if n := strings.Count(text, old); n != 1 {
		t.Fatalf("expected exactly one occurrence of %q in the cluster module, found %d", old, n)
	}
	return []byte(strings.Replace(text, old, new, 1))
}

// TestFormal_ComposeClusterPassesSafetyAndLiveness proves the two-step in-flight
// RPC channels plus the consuming OnWorkerDead outbox really compose into a
// module TLC accepts: the cluster invariant holds on every reachable state and
// the no-leaked-claim obligation holds on every fair behaviour.
func TestFormal_ComposeClusterPassesSafetyAndLiveness(t *testing.T) {
	root := requireFormalPrereqs(t)
	name, tlaBytes, cfgBytes := loadComposeModel(t, root, composeDeclaration)
	if states, ok := publicationProofMatchesLock(root, name, tlaBytes, cfgBytes); ok {
		t.Logf("%s: SKIP redundant TLC (matched proofs.lock.json, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)", name, states)
		return
	}
	result := verifyFormalModel(t, root, name, tlaBytes, cfgBytes)
	combined := result.Stdout + result.Stderr
	if result.ExitCode != 0 {
		t.Fatalf("TLC rejected the composed cluster with exit code %d:\n%s", result.ExitCode, combined)
	}
	if result.DistinctStates == 0 {
		t.Fatalf("TLC reported success without exploring any cluster state:\n%s", combined)
	}
	if strings.Contains(combined, "violated") {
		t.Fatalf("TLC reported a violation for the composed cluster:\n%s", combined)
	}
}

// TestFormal_ComposeNegativeControlMissingLeaseCaughtByTLC proves the cluster
// invariant is load bearing: a grant that answers "Granted" without actually
// leasing the claim lets the owner dispatch a ticket on a claim nobody holds, and
// that specific invariant must be the one TLC refutes. Holding every other
// assignment fixed keeps TypeOK satisfied, so the refutation cannot be explained
// by a mis-typed state.
func TestFormal_ComposeNegativeControlMissingLeaseCaughtByTLC(t *testing.T) {
	root := requireFormalPrereqs(t)
	name, tlaBytes, cfgBytes := loadComposeModel(t, root, composeDeclaration)

	mutant := mutateComposeModule(t, tlaBytes,
		`/\ claim_held' = [claim_held EXCEPT ![c] = TRUE]`,
		`/\ claim_held' = [claim_held EXCEPT ![c] = FALSE]`,
	)
	result := verifyFormalModel(t, root, name, mutant, cfgBytes)
	combined := result.Stdout + result.Stderr
	if result.ExitCode == 0 {
		t.Fatalf("TLC accepted a cluster whose grant never leased the claim:\n%s", combined)
	}
	if !strings.Contains(combined, "Invariant ClusterInv_InFlightClaimConsistent is violated") {
		t.Fatalf("TLC did not report ClusterInv_InFlightClaimConsistent as the violated invariant:\n%s", combined)
	}
}

// TestFormal_ComposeNegativeControlLeakedClaimCaughtByTLC proves the liveness
// obligation is load bearing: when the registry answers a release without
// clearing the lease, the cluster still drains its queue and channels, so every
// safety invariant keeps holding while one claim stays leased forever. The
// failure must therefore be the temporal-property class and no invariant may be
// refuted at the same time, otherwise an unrelated safety defect could satisfy
// this control.
func TestFormal_ComposeNegativeControlLeakedClaimCaughtByTLC(t *testing.T) {
	root := requireFormalPrereqs(t)
	name, tlaBytes, cfgBytes := loadComposeModel(t, root, composeDeclaration)

	mutant := mutateComposeModule(t, tlaBytes,
		`/\ claim_held' = [claim_held EXCEPT ![c] = FALSE]`,
		`/\ claim_held' = [claim_held EXCEPT ![c] = TRUE]`,
	)
	result := verifyFormalModel(t, root, name, mutant, cfgBytes)
	combined := result.Stdout + result.Stderr
	if result.ExitCode == 0 {
		t.Fatalf("TLC accepted a cluster that leaks a claim on every release:\n%s", combined)
	}
	if !strings.Contains(combined, "Temporal properties were violated") {
		t.Fatalf("TLC did not report a temporal property violation:\n%s", combined)
	}
	if regexp.MustCompile(`Invariant \w+ is violated`).MatchString(combined) {
		t.Fatalf("a safety invariant was refuted, so this control did not isolate the liveness defect:\n%s", combined)
	}
}

// TestFormal_ComposeNegativeControlPipelinedClaimCaughtByTLC proves the
// single-flight claim handshake is load bearing. Restoring the older gate that
// counted only ClaimSlot *requests* lets the owner dispatch a second request once
// the registry has answered the first one, while that answer is still waiting to
// be consumed, so two claim handshakes occupy the wire at once. Nothing else
// changes, so `Cardinality(ClaimHandshakes) <= 1` must be the clause TLC refutes.
func TestFormal_ComposeNegativeControlPipelinedClaimCaughtByTLC(t *testing.T) {
	root := requireFormalPrereqs(t)
	name, tlaBytes, cfgBytes := loadComposeModel(t, root, composeDeclaration)

	mutant := mutateComposeModule(t, tlaBytes,
		`/\ ClaimHandshakes = {}`,
		`/\ { q \in rpc_inflight : q.op = "ClaimSlot" /\ q.phase = "REQ" } = {}`,
	)
	result := verifyFormalModel(t, root, name, mutant, cfgBytes)
	combined := result.Stdout + result.Stderr
	if result.ExitCode == 0 {
		t.Fatalf("TLC accepted a cluster that pipelines a second claim request past an unconsumed reply:\n%s", combined)
	}
	if !strings.Contains(combined, "Invariant ClusterInv_InFlightClaimConsistent is violated") {
		t.Fatalf("TLC did not report ClusterInv_InFlightClaimConsistent as the violated invariant:\n%s", combined)
	}
}
