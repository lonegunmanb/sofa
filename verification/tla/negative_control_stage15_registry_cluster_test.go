//go:build formal

package tla

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
)

const (
	stage15TaskRegistryCompose    = "nib/contracts/taskregistry/task_registry_compose.go"
	stage15TaskRegistryMaxStates  = 800000
	stage15TaskRegistryStaleGuard = `    /\ c \notin queued
    /\ ~HasNewerActiveOrQueued(c)
    /\ (FreeWorkers = {}`
	stage15TaskRegistryStaleNoGuard = `    /\ c \notin queued
    /\ (FreeWorkers = {}`
	stage15TaskRegistryRejectGuard = `RegistryRejectSuperseded(c) ==
    /\ ClaimRequest(c) \in rpc_inflight
    /\ c \notin closed
    /\ ~Leased(c)
    /\ ~HasReservation(c)
    /\ HasNewerActiveOrQueued(c)`
	stage15TaskRegistryRejectDisabled = `RegistryRejectSuperseded(c) ==
    /\ ClaimRequest(c) \in rpc_inflight
    /\ c \notin closed
    /\ ~Leased(c)
    /\ ~HasReservation(c)
    /\ FALSE`
	stage15TaskRegistryC3GhostDrainStarvation = `
Stage15C3GhostDrainStarvation ==
    ("c3" \in queued /\ "c3" \notin canceled /\ "c3" \notin paused
        /\ "c1" \in queued /\ "c1" \notin canceled /\ "c1" \notin closed
        /\ "c2" \in closed
        /\ drain_holder = "c1"
        /\ FreeWorkers /= {})
        ~> (HasReservation("c3") \/ Leased("c3") \/ "c3" \in canceled
            \/ "c3" \in paused \/ "c3" \in closed)
`
	stage15TaskRegistryC3StarveCfg = `SPECIFICATION Spec
INVARIANTS
  TypeOK
PROPERTIES
  Stage15C3GhostDrainStarvation
`
	stage15TaskRegistryPausePromotionTarget = `
Stage15PausePromotionClosedReservation ==
    \E c \in Claims, w \in Workers :
        c \in closed
        /\ close_reason[c] = "Reservation"
        /\ ClaimReply(c, w, "Granted") \in rpc_inflight
        /\ ~HasReservation(c)
        /\ ~Leased(c)
        /\ c \notin canceled

Stage15PausePromotionUnreachable == ~Stage15PausePromotionClosedReservation
`
	stage15TaskRegistryPausePromotionCfg = `SPECIFICATION Spec
INVARIANTS
  TypeOK
  Stage15PausePromotionUnreachable
`
)

func stageProofMatchesLock(root, name string, tla, cfg []byte) (int64, bool) {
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

// TestFormal_Stage15TaskRegistryPositiveAndStateBudget proves the hardened
// TaskRegistryCluster still verifies and stays below the 800,000-state budget
// while the committed lock records the exact same artifact fingerprint.
func TestFormal_Stage15TaskRegistryPositiveAndStateBudget(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	name, tla, cfg := loadStage13Compose(t, root, stage15TaskRegistryCompose)
	if name != "TaskRegistryCluster" {
		t.Fatalf("compose module name = %q, want TaskRegistryCluster", name)
	}
	if states, ok := stageProofMatchesLock(root, name, tla, cfg); ok {
		if states <= 0 || states > stage15TaskRegistryMaxStates {
			t.Fatalf("distinct states = %d, want 0 < states <= %d", states, stage15TaskRegistryMaxStates)
		}
		t.Logf("%s: SKIP redundant TLC (matched %s, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)", name, tlcrunner.LockRelPath, states)
		return
	}
	result := runStage13TLC(t, root, name, tla, cfg)
	if result.ExitCode != 0 {
		t.Fatalf("positive model failed with exit %d:\n%s%s", result.ExitCode, result.Stdout, result.Stderr)
	}
	if result.DistinctStates <= 0 || result.DistinctStates > stage15TaskRegistryMaxStates {
		t.Fatalf("distinct states = %d, want 0 < states <= %d", result.DistinctStates, stage15TaskRegistryMaxStates)
	}
	lockPath := filepath.Join(root, filepath.FromSlash(tlcrunner.LockRelPath))
	lock, err := tlcrunner.LoadLock(lockPath)
	if err != nil {
		t.Fatalf("LoadLock(%s): %v", lockPath, err)
	}
	recorded, ok := lock.Models[name]
	if !ok {
		t.Fatalf("%s is missing from %s", name, lockPath)
	}
	if recorded.DistinctStates != result.DistinctStates {
		t.Fatalf("lock distinct_states = %d, want %d", recorded.DistinctStates, result.DistinctStates)
	}
	if want := tlcrunner.ComputeModelArtifactSHA256(tla, cfg); recorded.ArtifactSHA256 != want {
		t.Fatalf("lock artifact_sha256 = %s, want %s", recorded.ArtifactSHA256, want)
	}
}

// TestFormal_Stage15GhostDrainSafetyNegativeControl models the real #137 bug:
// a stale generation replay enters PendingQueue as ActiveDrain while a newer
// same-owner generation already holds an active lease or reservation. The
// safety invariant must be refuted on a trace traversing both
// NetworkReplayStaleGenClaim and RegistryQueueClaim.
func TestFormal_Stage15GhostDrainSafetyNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	name, tla, cfg := loadStage13Compose(t, root, stage15TaskRegistryCompose)
	mutant := replaceStage13Once(t, tla, stage15TaskRegistryStaleGuard, stage15TaskRegistryStaleNoGuard)
	mutant = replaceStage13Once(t, mutant, stage15TaskRegistryRejectGuard, stage15TaskRegistryRejectDisabled)
	result := runStage13TLC(t, root, name, mutant, cfg)
	combined := assertStage13Violated(t, result, "Invariant ClusterInv_NoSupersededPendingOrDrain is violated")
	assertStage13TraceContains(t, combined, "RegistryQueueClaim")

	// The unmutated wire path can also violate the invariant through a claim
	// whose ClaimRequest was already in flight before the newer generation
	// became active. Restrict normal requests to non-superseded claims so the
	// only way an older generation reaches the registry is the stale Dapr
	// reminder edge, then assert that trace traverses both edges.
	isolated := replaceStage13Once(t, mutant,
		`TaskRequestClaim(c) ==
    /\ c \in pending`,
		`TaskRequestClaim(c) ==
    /\ c \in pending
    /\ ~(\E newer \in Claims : Supersedes(newer, c))`,
	)
	isolatedResult := runStage13TLC(t, root, name, isolated, cfg)
	isolatedCombined := assertStage13Violated(t, isolatedResult, "Invariant ClusterInv_NoSupersededPendingOrDrain is violated")
	assertStage13TraceContains(t, isolatedCombined, "NetworkReplayStaleGenClaim", "RegistryQueueClaim")
}

// TestFormal_Stage15GhostDrainStarvationNegativeControl models the #138 ghost
// drain: a superseded queued claim can no longer promote, so even after the
// newer generation finishes and workers are free, the ghost ActiveDrain blocks
// unrelated queued work forever. The safety invariant is disabled so TLC must
// enter the liveness check, and the absence of WF_vars(TaskCancel/TaskPause)
// prevents a vacuous pass.
func TestFormal_Stage15GhostDrainStarvationNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	name, tla, _ := loadStage13Compose(t, root, stage15TaskRegistryCompose)
	mutant := replaceStage13Once(t, tla, stage15TaskRegistryStaleGuard, stage15TaskRegistryStaleNoGuard)
	mutant = replaceStage13Once(t, mutant, stage15TaskRegistryRejectGuard, stage15TaskRegistryRejectDisabled)
	mutant = replaceStage13Once(t, mutant,
		`    /\ c \notin closed
    /\ ~HasNewerActiveOrQueued(c)
    /\ [claim |-> c, worker |-> w] \notin reserved
    /\ LeaseOf(c) = {}
    /\ LET nextQueued == queued \ {c}`,
		`    /\ c \notin closed
    /\ ~(\E newer \in Claims : Supersedes(newer, c) /\ newer \in issued)
    /\ [claim |-> c, worker |-> w] \notin reserved
    /\ LeaseOf(c) = {}
    /\ LET nextQueued == queued \ {c}`,
	)
	mutant = replaceStage13Once(t, mutant, "\n====\n",
		stage15TaskRegistryC3GhostDrainStarvation+"\n====\n")
	result := runStage13TLC(t, root, name, mutant, []byte(stage15TaskRegistryC3StarveCfg))
	combined := assertStage13Violated(t, result, "Temporal properties were violated")
	assertStage13TraceContains(t, combined, "RegistryQueueClaim")
	if !strings.Contains(combined, `drain_holder = "c1"`) {
		t.Fatalf("starvation lasso must keep the stale c1 drain held:\n%s", combined)
	}
	if !strings.Contains(combined, `queued = {"c1", "c3"}`) || !strings.Contains(combined, `closed = {"c2"}`) {
		t.Fatalf("starvation lasso must show unrelated c3 queued while c2 finished:\n%s", combined)
	}
}

// TestFormal_Stage15DropNextDrainHolderNegativeControl proves the drain-holder
// migration is load bearing: hard-coding NONE when a queued claim is promoted
// breaks ClusterInv_DrainOwnership.
func TestFormal_Stage15DropNextDrainHolderNegativeControl(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	name, tla, cfg := loadStage13Compose(t, root, stage15TaskRegistryCompose)
	mutant := replaceStage13Once(t, tla,
		`       /\ queued' = nextQueued
       /\ drain_holder' = NextDrainHolder(nextQueued)`,
		`       /\ queued' = nextQueued
       /\ drain_holder' = NONE`,
	)
	result := runStage13TLC(t, root, name, mutant, cfg)
	assertStage13Violated(t, result, "Invariant ClusterInv_DrainOwnership is violated")
}

// TestFormal_Stage15PausePromotionReleaseReachable proves the pause/release
// obligation accepted while a claim is queued survives queued-to-reserved
// promotion: RegistryPromoteQueued emits ClaimReply and reserves a worker while
// keeping paused, then TaskRequestRelease + RegistryCloseReservation can close
// the reservation before TaskAcceptGrant ever consumes that ClaimReply. The
// probe strengthens only the release guard to require paused ∧ HasReservation
// (a subset of production's paused guard), forcing the reachable witness to
// send ReleaseRequest after promotion; any trace valid here is valid in the
// unmodified model.
func TestFormal_Stage15PausePromotionReleaseReachable(t *testing.T) {
	t.Parallel()
	root := requireStage13Prereqs(t)
	name, tla, _ := loadStage13Compose(t, root, stage15TaskRegistryCompose)
	probe := replaceStage13Once(t, tla,
		`TaskRequestRelease(c) ==
    /\ ((c \in canceled \/ Leased(c)) \/ c \in paused)`,
		`TaskRequestRelease(c) ==
    /\ ((c \in canceled \/ Leased(c)) \/ (c \in paused /\ HasReservation(c)))`,
	)
	probe = replaceStage13Once(t, probe, "\n====\n",
		stage15TaskRegistryPausePromotionTarget+"\n====\n")
	result := runStage13TLC(t, root, name, probe, []byte(stage15TaskRegistryPausePromotionCfg))
	combined := assertStage13Violated(t, result, "Invariant Stage15PausePromotionUnreachable is violated")
	assertStage13TraceContains(t, combined, "TaskPause", "RegistryPromoteQueued")
	promoteIdx := strings.Index(combined, "RegistryPromoteQueued")
	afterPromote := combined[promoteIdx:]
	if !strings.Contains(afterPromote, "TaskRequestRelease") {
		t.Fatalf("promotion must be followed by pause-driven TaskRequestRelease:\n%s", combined)
	}
	releaseIdx := strings.Index(afterPromote, "TaskRequestRelease")
	if !strings.Contains(afterPromote[releaseIdx:], "RegistryCloseReservation") {
		t.Fatalf("pause-driven release must close the pending reservation before grant acceptance:\n%s", combined)
	}
}
