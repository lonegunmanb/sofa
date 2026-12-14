//go:build formal

package specgen_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
)

// publicationFormalTimeout bounds one containerised TLC run of the publication
// model. It is wider than the shared formal fixture timeout because the model
// carries four temporal properties checked after the reachable graph is built,
// and because the adversarial environment actions (remote observations,
// re-points and restarts) make it a large finite graph.
const publicationFormalTimeout = 60 * time.Minute

// verifyPublicationModel writes one module/config pair into a scratch directory
// and runs it through the real containerised tlc2.TLC.
func verifyPublicationModel(t *testing.T, root, name string, tla, cfg []byte) tlcrunner.Result {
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
	ctx, cancel := context.WithTimeout(context.Background(), publicationFormalTimeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	result, err := runner.Verify(ctx, tlcrunner.ModelArtifact{
		Name:    name,
		Kind:    "single",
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

// publicationProofMatchesLock reports whether the committed proofs.lock.json
// already proves the exact in-memory Publication model under the pinned
// tla2tools.jar, allowing TestFormal_PublicationModelPassesSafetyAndLiveness to
// skip a redundant ~22-minute TLC run unless SOFA_TLA_FORCE=1 is set.
func publicationProofMatchesLock(root, name string, tla, cfg []byte) (int64, bool) {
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

// TestFormal_PublicationModelPassesSafetyAndLiveness proves the generated
// publication module is accepted by the real containerised TLC with every
// configured invariant and temporal property holding.
func TestFormal_PublicationModelPassesSafetyAndLiveness(t *testing.T) {
	root := requireFormalPrereqs(t)
	name, tla, cfg := loadFormalModel(t, publicationSpecPath)

	for _, obligation := range []string{
		"TypeOK",
		"Inv_OpPersistedBeforeWrite",
		"Inv_StaleWriteIsolated",
		"Inv_ConfirmedMatchesTip",
		"Inv_NoReleaseBeforeConfirmation",
		"Inv_NoDuplicateRelease",
		"Inv_UnknownRequiresReconcile",
		"Inv_WorkerEpochBinding",
		"Live_IssuePushProgress",
		"Live_ReconcileProgress",
		"Live_ConfirmAfterRemoteUpdate",
		"Live_ReleasesFollowConfirmation",
	} {
		if !strings.Contains(string(cfg), "  "+obligation) {
			t.Fatalf("publication config no longer checks %s:\n%s", obligation, cfg)
		}
	}

	if states, ok := publicationProofMatchesLock(root, name, tla, cfg); ok {
		t.Logf("%s: SKIP redundant TLC (matched %s, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)", name, tlcrunner.LockRelPath, states)
		return
	}

	result := verifyPublicationModel(t, root, name, tla, cfg)
	combined := result.Stdout + result.Stderr
	if result.ExitCode != 0 {
		t.Fatalf("TLC rejected the publication model with exit code %d:\n%s", result.ExitCode, combined)
	}
	if result.DistinctStates == 0 {
		t.Fatalf("TLC reported success without exploring any state:\n%s", combined)
	}
	if strings.Contains(combined, "violated") {
		t.Fatalf("TLC reported a violation for the publication model:\n%s", combined)
	}
}

// TestFormal_PublicationNegativeControlMissingStaleWriteGuardCaughtByTLC proves
// the stale-write CAS guards are load bearing. A RemoteRepoint during AUTHORIZED
// moves the remote past the persisted coordinates; without the guards the stale
// RemoteUpdate reaches REMOTE with the wrong generation, so TLC must refute
// Inv_StaleWriteIsolated and exit 12.
func TestFormal_PublicationNegativeControlMissingStaleWriteGuardCaughtByTLC(t *testing.T) {
	root := requireFormalPrereqs(t)
	name, tla, cfg := loadFormalModel(t, publicationSpecPath)
	mutant := publicationStaleWriteGuardMutation.apply(t, tla)

	result := verifyPublicationModel(t, root, name, mutant, cfg)
	combined := result.Stdout + result.Stderr
	if result.ExitCode != 12 {
		t.Fatalf("expected TLC exit 12 for the removed stale-write guards, got %d:\n%s", result.ExitCode, combined)
	}
	if !strings.Contains(combined, "Invariant Inv_StaleWriteIsolated is violated") {
		t.Fatalf("TLC did not refute Inv_StaleWriteIsolated for the stale-write mutant:\n%s", combined)
	}
}

// TestFormal_PublicationNegativeControlPrematureMergeReleaseCaughtByTLC proves
// the confirmation gate is load bearing. The mutant lets ReleaseMerge fire on
// the pre-confirmation ack-watchdog reminder, so Merge is released while
// ConfirmedVersion is still "none"; TLC must refute
// Inv_NoReleaseBeforeConfirmation and exit 12.
func TestFormal_PublicationNegativeControlPrematureMergeReleaseCaughtByTLC(t *testing.T) {
	root := requireFormalPrereqs(t)
	name, tla, cfg := loadFormalModel(t, publicationSpecPath)
	mutant := publicationPrematureMergeReleaseMutation.apply(t, tla)

	result := verifyPublicationModel(t, root, name, mutant, cfg)
	combined := result.Stdout + result.Stderr
	if result.ExitCode != 12 {
		t.Fatalf("expected TLC exit 12 for the premature Merge release, got %d:\n%s", result.ExitCode, combined)
	}
	if !strings.Contains(combined, "Invariant Inv_NoReleaseBeforeConfirmation is violated") {
		t.Fatalf("TLC did not refute Inv_NoReleaseBeforeConfirmation for the premature-release mutant:\n%s", combined)
	}
}
