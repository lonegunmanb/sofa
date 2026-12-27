package specgen_test

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

const (
	mergeComposeFixture      = "merge_registry_compose.go"
	taskRegistryCompose      = "task_registry_compose.go"
	controllerTaskCompose    = "controller_task_compose.go"
	taskRegistryFixtureDir   = "task_registry"
	controllerTaskFixtureDir = "controller_task"
)

// parseFixtureCompose parses one self-contained testdata declaration.
func parseFixtureCompose(t *testing.T, dir, name string) *specgen.ComposeUnit {
	t.Helper()
	path := filepath.Join("testdata", dir, name)
	unit, err := specgen.ParseComposeFile(path)
	if err != nil {
		t.Fatalf("ParseComposeFile(%s): %v", path, err)
	}
	return unit
}

// mutateFixture copies the participant stubs and writes one textual mutation of
// the compose declaration into a temp directory, so a fail-closed case never
// edits the shipped fixture in place.
func mutateFixture(t *testing.T, dir, composeName, old, new string) string {
	t.Helper()
	srcRead := func(name string) []byte {
		t.Helper()
		body, err := os.ReadFile(filepath.Join("testdata", dir, name))
		if err != nil {
			t.Fatalf("read fixture %s/%s: %v", dir, name, err)
		}
		return body
	}
	src := srcRead(composeName)
	if !bytes.Contains(src, []byte(old)) {
		t.Fatalf("fixture %s no longer contains %q", composeName, old)
	}
	tmp := t.TempDir()
	entries, err := os.ReadDir(filepath.Join("testdata", dir))
	if err != nil {
		t.Fatalf("read fixture dir %s: %v", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() == composeName || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		if err := os.WriteFile(filepath.Join(tmp, entry.Name()), srcRead(entry.Name()), 0o644); err != nil {
			t.Fatalf("copy participant %s: %v", entry.Name(), err)
		}
	}
	path := filepath.Join(tmp, composeName)
	mutated := bytes.Replace(src, []byte(old), []byte(new), 1)
	if err := os.WriteFile(path, mutated, 0o644); err != nil {
		t.Fatalf("write mutated compose: %v", err)
	}
	return path
}

// TestGenerateCompose_MergeRegistryClusterGolden pins the existing cluster to
// its committed bytes. The template is now parameterised, so this is the guard
// that keeps the refactor from drifting the M2b model by a single byte.
func TestGenerateCompose_MergeRegistryClusterGolden(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, "merge_registry", mergeComposeFixture)
	tla, cfg, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	if bytes.ContainsRune(tla, '%') {
		t.Fatal("MergeRegistryCluster.tla contains an unresolved % placeholder")
	}
	for name, got := range map[string][]byte{
		"MergeRegistryCluster.tla": tla,
		"MergeRegistryCluster.cfg": cfg,
	} {
		want, err := os.ReadFile(filepath.Join("testdata", "merge_registry", name))
		if err != nil {
			t.Fatalf("read golden %s: %v", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s drifted from the committed golden bytes", name)
		}
	}
}

// TestGenerateCompose_TaskRegistryCluster proves the generic topology renders a
// deterministic, clock-free TaskActor x ProcessRegistryActor model carrying all
// four ClosedClaims obligations.
func TestGenerateCompose_TaskRegistryCluster(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, taskRegistryFixtureDir, taskRegistryCompose)
	if unit.Pattern != "task_registry" {
		t.Fatalf("Pattern = %q, want task_registry", unit.Pattern)
	}
	if unit.Clock != nil {
		t.Fatalf("Clock = %+v, want nil for the deterministic cluster", unit.Clock)
	}

	tla, cfg, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)
	for _, want := range []string{
		"---- MODULE TaskRegistryCluster ----",
		"VARIABLES pending, canceled, closed, close_reason, reserved,",
		"RegistryReserveClaim(c, w) ==",
		`reserved' = reserved \cup {[claim |-> c, worker |-> w]}`,
		"NetworkDuplicateClaim(c) ==",
		"FaultyTaskAcceptGrant(c, w) ==",
		"ClusterFaultySpec == Init /\\ [][ClusterFaultyNext]_vars",
		"RegistryCloseFreed(c) ==",
		"RegistryCloseReservation(c) ==",
		"RegistryCloseUnreached(c) ==",
		"ClusterInv_UniqueLease ==",
		"ClusterInv_ClosedNeverReopened ==",
		"ClusterInv_ReleaseConsistent ==",
		"ClusterInv_DrainOwnership ==",
		"ClusterInv_SupersededStaysClosed ==",
		"ClusterLive_NoLeaseAfterCancel ==",
		"ClusterLive_DrainEventuallyClears ==",
		"RegistryQueueClaim(c) ==",
		"RegistryPromoteQueued(c, w) ==",
		"RegistryCloseQueued(c) ==",
		"TaskPause(c) ==",
		"close_reason",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("task-registry module is missing %q", want)
		}
	}
	if strings.Contains(text, "Now") {
		t.Fatal("deterministic task-registry module must not declare a logical clock")
	}
	if strings.Contains(text, "%") {
		t.Fatal("task-registry module still contains an unsubstituted %PLACEHOLDER%")
	}
	config := string(cfg)
	for _, want := range []string{
		"  TypeOK",
		"  ClusterInv_UniqueLease",
		"  ClusterInv_ClosedNeverReopened",
		"  ClusterInv_ReleaseConsistent",
		"  ClusterInv_DrainOwnership",
		"  ClusterInv_SupersededStaysClosed",
		"  ClusterLive_NoLeaseAfterCancel",
		"  ClusterLive_DrainEventuallyClears",
	} {
		if !strings.Contains(config, want) {
			t.Fatalf("task-registry config is missing %q:\n%s", want, config)
		}
	}
	assertByteStable(t, unit, tla, cfg)
}

// TestGenerateCompose_TaskRegistrySupersedingOwners proves the model carries the
// same-owner generation relation when the compose declaration projects three
// claims: c1 (s025 g3), c2 (s025 g4) supersede each other, c3 is unrelated.
func TestGenerateCompose_TaskRegistrySupersedingOwners(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, taskRegistryFixtureDir, taskRegistryCompose)
	found := false
	for i := range unit.ModelSets {
		if unit.ModelSets[i].Name == "Claims" {
			unit.ModelSets[i].Values = []string{"c1", "c2", "c3"}
			found = true
		}
	}
	if !found {
		t.Fatal("fixture declares no Claims model set")
	}

	tla, cfg, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)
	for _, want := range []string{
		`Claims == {"c1", "c2", "c3"}`,
		`ClaimOwner(c) == CASE c = "c1" -> "s025" [] c = "c2" -> "s025" [] OTHER -> "s026"`,
		`ClaimGen(c) == CASE c = "c1" -> 3 [] c = "c2" -> 4 [] OTHER -> 1`,
		`SameOwner(a, b) == (ClaimOwner(a) = ClaimOwner(b))`,
		`Supersedes(newer, older) == SameOwner(newer, older) /\ (ClaimGen(newer) > ClaimGen(older))`,
		`ClusterInv_DrainOwnership ==`,
		`ClusterInv_SupersededStaysClosed ==`,
		`ClusterLive_DrainEventuallyClears ==`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("superseding task-registry module is missing %q", want)
		}
	}
	for _, want := range []string{
		"  ClusterInv_DrainOwnership",
		"  ClusterInv_SupersededStaysClosed",
		"  ClusterLive_DrainEventuallyClears",
	} {
		if !strings.Contains(string(cfg), want) {
			t.Fatalf("superseding task-registry config is missing %q:\n%s", want, string(cfg))
		}
	}
}

// TestGenerateCompose_TaskRegistrySupersededTombstone proves that same-owner
// superseding durably tombstones the evicted claim so a delayed ClaimSlot retry
// cannot re-enter queued, reserved, or leased state.
func TestGenerateCompose_TaskRegistrySupersededTombstone(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, taskRegistryFixtureDir, taskRegistryCompose)
	found := false
	for i := range unit.ModelSets {
		if unit.ModelSets[i].Name == "Claims" {
			unit.ModelSets[i].Values = []string{"c1", "c2", "c3"}
			found = true
		}
	}
	if !found {
		t.Fatal("fixture declares no Claims model set")
	}
	tla, cfg, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)

	queue := actionBody(t, text, "RegistryQueueClaim")
	for _, want := range []string{
		`evicted == SupersededQueuedBy(c)`,
		`nextQueued == (queued \ evicted) \cup {c}`,
		`queued' = nextQueued`,
		`closed' = closed \cup evicted`,
		`close_reason' = [x \in Claims |-> IF x \in evicted THEN "Superseded" ELSE close_reason[x]]`,
		`superseded' = superseded \cup evicted`,
	} {
		if !strings.Contains(queue, want) {
			t.Fatalf("RegistryQueueClaim is missing tombstone clause %q:\n%s", want, queue)
		}
	}
	for _, action := range []string{"RegistryQueueClaim", "RegistryReserveClaim", "NetworkDuplicateClaim"} {
		body := actionBody(t, text, action)
		if !strings.Contains(body, `c \notin closed`) {
			t.Fatalf("%s must reject closed/superseded claims:\n%s", action, body)
		}
	}
	reject := actionBody(t, text, "RegistryRejectClosed")
	if !strings.Contains(reject, `c \in closed`) {
		t.Fatalf("RegistryRejectClosed must fence a delayed retry once the claim is closed:\n%s", reject)
	}
	inv := actionBody(t, text, "ClusterInv_SupersededStaysClosed")
	for _, want := range []string{
		`c \in superseded`,
		`c \in closed`,
		`close_reason[c] = "Superseded"`,
		`c \notin pending`,
		`c \notin queued`,
		`~HasReservation(c)`,
		`~Leased(c)`,
		`drain_holder # c`,
	} {
		if !strings.Contains(inv, want) {
			t.Fatalf("ClusterInv_SupersededStaysClosed is missing %q:\n%s", want, inv)
		}
	}
	if !strings.Contains(string(cfg), "  ClusterInv_SupersededStaysClosed") {
		t.Fatalf("config must enable ClusterInv_SupersededStaysClosed:\n%s", string(cfg))
	}
}

// setModelSetValues overrides one declared model set on a parsed fixture.
func setModelSetValues(t *testing.T, unit *specgen.ComposeUnit, name string, values ...string) {
	t.Helper()
	for i := range unit.ModelSets {
		if unit.ModelSets[i].Name == name {
			unit.ModelSets[i].Values = values
			return
		}
	}
	t.Fatalf("fixture declares no %s model set", name)
}

// TestGenerateCompose_TaskRegistryStaleGenReplayAndAntiStarvation proves the
// cluster models the #137 stale-generation replay edge and the #138 ghost-drain
// anti-starvation obligations.
func TestGenerateCompose_TaskRegistryStaleGenReplayAndAntiStarvation(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, taskRegistryFixtureDir, taskRegistryCompose)
	setModelSetValues(t, unit, "Claims", "c1", "c2", "c3")
	tla, cfg, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)
	for _, want := range []string{
		"HasNewerActiveOrQueued(c) ==",
		"SupersededQueuedBy(c) ==",
		"NextDrainHolder(Q) ==",
		"NetworkReplayStaleGenClaim(c) ==",
		"RegistryRejectSuperseded(c) ==",
		"ClusterInv_NoSupersededPendingOrDrain ==",
		"ClusterLive_NoGhostDrainStarvation ==",
		`\E c \in Claims : NetworkReplayStaleGenClaim(c)`,
		`\E c \in Claims : RegistryRejectSuperseded(c)`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("task-registry module is missing %q", want)
		}
	}
	config := string(cfg)
	for _, want := range []string{
		"  ClusterInv_NoSupersededPendingOrDrain",
		"  ClusterLive_NoGhostDrainStarvation",
	} {
		if !strings.Contains(config, want) {
			t.Fatalf("task-registry config is missing %q:\n%s", want, config)
		}
	}
}

// TestGenerateCompose_TaskRegistryMultiQueueNextDrainHolder proves every edge
// that removes the drain holder migrates it to the next queued claim instead of
// hard-coding NONE, and that RegistryRejectSuperseded fences live claims.
func TestGenerateCompose_TaskRegistryMultiQueueNextDrainHolder(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, taskRegistryFixtureDir, taskRegistryCompose)
	setModelSetValues(t, unit, "Claims", "c1", "c2", "c3")
	tla, _, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)
	for _, action := range []string{
		"RegistryPromoteQueued",
		"RegistryCloseQueued",
		"RegistryReserveClaim",
		"RegistryRejectSuperseded",
	} {
		body := actionBody(t, text, action)
		if !strings.Contains(body, "NextDrainHolder(") {
			t.Fatalf("%s must migrate the drain holder to the next queued claim:\n%s", action, body)
		}
		if strings.Contains(body, "drain_holder' = NONE") {
			t.Fatalf("%s must not hard-code drain_holder' = NONE:\n%s", action, body)
		}
	}
	reject := actionBody(t, text, "RegistryRejectSuperseded")
	for _, want := range []string{
		`~Leased(c)`,
		`~HasReservation(c)`,
		`c \notin closed`,
		`HasNewerActiveOrQueued(c)`,
		`close_reason' = [close_reason EXCEPT ![c] = "Superseded"]`,
		`superseded' = superseded \cup {c}`,
	} {
		if !strings.Contains(reject, want) {
			t.Fatalf("RegistryRejectSuperseded is missing %q:\n%s", want, reject)
		}
	}
}

// TestGenerateCompose_TaskRegistryPausedObligationThroughPromotion keeps the
// paused release obligation alive across queued-to-reserved promotion so a
// pause accepted while queued can still drive TaskRequestRelease and close the
// pending grant before TaskAcceptGrant consumes its ClaimReply. paused is
// reclaimed only once it can no longer influence a future transition.
func TestGenerateCompose_TaskRegistryPausedObligationThroughPromotion(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, taskRegistryFixtureDir, taskRegistryCompose)
	setModelSetValues(t, unit, "Claims", "c1", "c2", "c3")
	tla, _, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)
	for _, tc := range []struct {
		action string
		want   string
	}{
		{action: "RegistryReserveClaim", want: `paused' = paused \ evicted`},
		{action: "RegistryQueueClaim", want: `paused' = paused \ evicted`},
		{action: "RegistryRejectSuperseded", want: `paused' = paused \ {c}`},
		{action: "RegistryCloseQueued", want: `paused' = paused \ {c}`},
		{action: "RegistryCloseFreed", want: `paused' = paused \ {c}`},
		{action: "RegistryCloseReservation", want: `paused' = paused \ {c}`},
		{action: "RegistryCloseUnreached", want: `paused' = paused \ {c}`},
		{action: "TaskAcceptGrant", want: `paused' = paused \ {c}`},
		{action: "TaskCancel", want: `paused' = paused \ {c}`},
	} {
		body := actionBody(t, text, tc.action)
		if !strings.Contains(body, tc.want) {
			t.Fatalf("%s must reclaim paused only with %q:\n%s", tc.action, tc.want, body)
		}
		if strings.Contains(body, "paused>>") {
			t.Fatalf("%s must not leave paused stale in UNCHANGED:\n%s", tc.action, body)
		}
	}
	promote := actionBody(t, text, "RegistryPromoteQueued")
	if strings.Contains(promote, `paused' =`) {
		t.Fatalf("RegistryPromoteQueued must preserve paused through promotion:\n%s", promote)
	}
	if !strings.Contains(promote, "paused>>") {
		t.Fatalf("RegistryPromoteQueued must leave paused unchanged:\n%s", promote)
	}
	if pause := actionBody(t, text, "TaskPause"); !strings.Contains(pause, `paused' = paused \cup {c}`) {
		t.Fatalf("TaskPause must still enqueue paused state:\n%s", pause)
	}
}

// TestGenerateCompose_TaskRegistryRejectsBadObligationsAndDirection proves the
// generator fails closed for unknown invariants, liveness labelled as an
// invariant, and a reversed ClaimSlot edge direction.
func TestGenerateCompose_TaskRegistryRejectsBadObligationsAndDirection(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		old  string
		new  string
		want string
	}{
		{
			name: "unknown custom invariant",
			old:  "//tla:wire_reply ClaimSlot = {Granted}",
			new:  "//tla:invariant MissingClusterInvariant\n//tla:wire_reply ClaimSlot = {Granted}",
			want: "not defined by the emitted module",
		},
		{
			name: "liveness labelled as invariant",
			old:  "//tla:wire_reply ClaimSlot = {Granted}",
			new:  "//tla:invariant ClusterLive_NoGhostDrainStarvation\n//tla:wire_reply ClaimSlot = {Granted}",
			want: "temporal formula",
		},
		{
			name: "reversed ClaimSlot direction",
			old:  "actorspec.WireRPC(c, task.ClaimSlot, reg.OnClaimSlot)",
			new:  "actorspec.WireRPC(c, reg.OnClaimSlot, task.ClaimSlot)",
			want: "must run TaskActor -> ProcessRegistryActor",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := mutateFixture(t, taskRegistryFixtureDir, taskRegistryCompose, tc.old, tc.new)
			_, err := specgen.ParseComposeFile(path)
			if err == nil {
				t.Fatal("ParseComposeFile accepted a drifted declaration")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestGenerateCompose_TaskRegistryNoVacuousExternalFairness proves the Spec
// never applies weak fairness to external environment or fault actions that
// would let liveness obligations pass vacuously on a defective model.
func TestGenerateCompose_TaskRegistryNoVacuousExternalFairness(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, taskRegistryFixtureDir, taskRegistryCompose)
	setModelSetValues(t, unit, "Claims", "c1", "c2", "c3")
	tla, _, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	spec := actionBody(t, string(tla), "Spec")
	var clauses []string
	for _, line := range strings.Split(spec, "\n") {
		if strings.Contains(line, "WF_vars(") {
			clauses = append(clauses, strings.TrimSpace(line))
		}
	}
	fairness := strings.Join(clauses, "\n")
	for _, forbidden := range []string{
		"TaskCancel",
		"TaskPause",
		"TaskEnqueue",
		"TaskRequestClaim",
		"Network",
		"RegistryReserveClaim",
		"RegistryQueueClaim",
		"RegistryRejectSuperseded",
		"FaultyTaskAcceptGrant",
	} {
		if strings.Contains(fairness, forbidden) {
			t.Fatalf("Spec must not apply weak fairness to external/fault action %q:\n%s", forbidden, fairness)
		}
	}
	if len(clauses) != 7 {
		t.Fatalf("Spec has %d fairness clauses, want exactly 7:\n%s", len(clauses), fairness)
	}
	for _, want := range []string{
		`\A c \in Claims : WF_vars(\E w \in Workers : RegistryPromoteQueued(c, w))`,
		`\A c \in Claims : WF_vars(\E w \in Workers : TaskAcceptGrant(c, w))`,
		`\A c \in Claims : WF_vars(TaskRequestRelease(c))`,
		`\A c \in Claims : WF_vars(RegistryCloseFreed(c))`,
		`\A c \in Claims : WF_vars(RegistryCloseReservation(c))`,
		`\A c \in Claims : WF_vars(RegistryCloseQueued(c))`,
		`\A c \in Claims : WF_vars(RegistryCloseUnreached(c))`,
	} {
		if strings.Count(fairness, want) != 1 {
			t.Fatalf("Spec must contain core fairness obligation %q exactly once:\n%s", want, fairness)
		}
	}
}

// TestGenerateCompose_TaskRegistryStage13AnchorsPreserved proves the Stage 13
// negative-control mutation anchors stay intact and the stale-generation replay
// edge does not require c \in issued.
func TestGenerateCompose_TaskRegistryStage13AnchorsPreserved(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, taskRegistryFixtureDir, taskRegistryCompose)
	setModelSetValues(t, unit, "Claims", "c1", "c2", "c3")
	tla, _, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)
	for _, want := range []string{
		`RegistryCloseFreed(c) ==`,
		`TaskEnqueue(c) ==`,
		`NetworkDuplicateClaim(c) ==`,
		`FaultyTaskAcceptGrant(c, w) ==`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("Stage 13 anchor %q is missing", want)
		}
	}
	freed := actionBody(t, text, "RegistryCloseFreed")
	for _, want := range []string{
		`Leased(c)`,
		`ReleaseRequest(c) \in rpc_inflight`,
		`[close_reason EXCEPT ![c] = "Freed"]`,
	} {
		if !strings.Contains(freed, want) {
			t.Fatalf("RegistryCloseFreed anchor is missing %q:\n%s", want, freed)
		}
	}
	enqueue := actionBody(t, text, "TaskEnqueue")
	if !strings.Contains(enqueue, `pending' = pending \cup {c}`) {
		t.Fatalf("TaskEnqueue anchor drifted:\n%s", enqueue)
	}
	duplicate := actionBody(t, text, "NetworkDuplicateClaim")
	for _, want := range []string{
		`ReservedWorkers(c) # Workers`,
		`rpc_inflight' = rpc_inflight \cup {ClaimRequest(c)}`,
	} {
		if !strings.Contains(duplicate, want) {
			t.Fatalf("NetworkDuplicateClaim anchor is missing %q:\n%s", want, duplicate)
		}
	}
	faulty := actionBody(t, text, "FaultyTaskAcceptGrant")
	if strings.Contains(faulty, "LeaseOf(c) = {}") {
		t.Fatalf("FaultyTaskAcceptGrant must bypass the single-lease guard:\n%s", faulty)
	}
	if !strings.Contains(faulty, `lease_pool' = lease_pool \cup {[claim |-> c, worker |-> w]}`) {
		t.Fatalf("FaultyTaskAcceptGrant anchor drifted:\n%s", faulty)
	}
	stale := actionBody(t, text, "NetworkReplayStaleGenClaim")
	if strings.Contains(stale, `c \in issued`) {
		t.Fatalf("NetworkReplayStaleGenClaim must not require c \\in issued or it is inductively unreachable:\n%s", stale)
	}
}

// TestGenerateCompose_TaskRegistryCrossOwnerDrainIsolation proves superseding
// is confined to same-owner generations so an unrelated tenant can never be
// evicted by, or steal, another owner's ActiveDrain.
func TestGenerateCompose_TaskRegistryCrossOwnerDrainIsolation(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, taskRegistryFixtureDir, taskRegistryCompose)
	setModelSetValues(t, unit, "Claims", "c1", "c2", "c3")
	tla, _, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)
	for _, want := range []string{
		`Claims == {"c1", "c2", "c3"}`,
		`ClaimOwner(c) == CASE c = "c1" -> "s025" [] c = "c2" -> "s025" [] OTHER -> "s026"`,
		`ClaimGen(c) == CASE c = "c1" -> 3 [] c = "c2" -> 4 [] OTHER -> 1`,
		`SameOwner(a, b) == (ClaimOwner(a) = ClaimOwner(b))`,
		`Supersedes(newer, older) == SameOwner(newer, older) /\ (ClaimGen(newer) > ClaimGen(older))`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("cross-owner isolation predicate %q is missing", want)
		}
	}
	queue := actionBody(t, text, "RegistryQueueClaim")
	for _, want := range []string{
		`FreeWorkers = {} \/ (drain_holder /= NONE /\ drain_holder # c /\ ~Supersedes(c, drain_holder))`,
		`ELSE drain_holder`,
	} {
		if !strings.Contains(queue, want) {
			t.Fatalf("RegistryQueueClaim must not steal a non-superseded drain holder: missing %q:\n%s", want, queue)
		}
	}
	drain := actionBody(t, text, "ClusterInv_DrainOwnership")
	if !strings.Contains(drain, `\A a, b \in queued : (a # b) => ~SameOwner(a, b)`) {
		t.Fatalf("ClusterInv_DrainOwnership must forbid two same-owner queued claims:\n%s", drain)
	}
}

// TestGenerateCompose_TaskRegistryCloseTraces pins the three distinct closure
// traces: ordinary lease release, early close of an admitted reservation, and
// cancellation while the claim is still only in the task's local queue.
func TestGenerateCompose_TaskRegistryCloseTraces(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, taskRegistryFixtureDir, taskRegistryCompose)
	tla, _, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)

	enqueue := actionBody(t, text, "TaskEnqueue")
	if !strings.Contains(enqueue, "pending' = pending") || strings.Contains(enqueue, "reserved' =") {
		t.Fatalf("TaskEnqueue must only touch the local queue, not a registry reservation:\n%s", enqueue)
	}
	reserve := actionBody(t, text, "RegistryReserveClaim")
	if !strings.Contains(reserve, `ClaimRequest(c) \in rpc_inflight`) ||
		!strings.Contains(reserve, `reserved' = reserved \cup {[claim |-> c, worker |-> w]}`) {
		t.Fatalf("registry reservation must be admitted only after ClaimSlot arrives:\n%s", reserve)
	}
	release := actionBody(t, text, "TaskRequestRelease")
	if !strings.Contains(release, `(c \in canceled \/ Leased(c))`) {
		t.Fatalf("release must model ordinary lease completion as well as cancellation:\n%s", release)
	}
	for _, trace := range []struct {
		action string
		wants  []string
	}{
		{"RegistryCloseFreed", []string{"Leased(c)", `"Freed"`}},
		{"RegistryCloseReservation", []string{`HasReservation(c)`, `~Leased(c)`, `"Reservation"`}},
		{"RegistryCloseUnreached", []string{`c \in pending`, `~HasReservation(c)`, `~Leased(c)`, `"Closed"`}},
	} {
		body := actionBody(t, text, trace.action)
		for _, want := range trace.wants {
			if !strings.Contains(body, want) {
				t.Fatalf("%s is missing %q:\n%s", trace.action, want, body)
			}
		}
	}
}

// TestGenerateCompose_TaskRegistryNormalReleaseReplay proves the normal-release
// path can be followed by a duplicate ClaimSlot and that the release tombstone
// is what stops the duplicate from re-reserving the closed claim.
func TestGenerateCompose_TaskRegistryNormalReleaseReplay(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, taskRegistryFixtureDir, taskRegistryCompose)
	tla, _, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)

	request := actionBody(t, text, "TaskRequestClaim")
	if !strings.Contains(request, `issued' = issued \cup {c}`) {
		t.Fatalf("the original ClaimSlot must be remembered across its release:\n%s", request)
	}
	accept := actionBody(t, text, "TaskAcceptFreed")
	if !strings.Contains(accept, `release_acked' = release_acked \cup {c}`) {
		t.Fatalf("an acknowledged release must leave state that demands a tombstone:\n%s", accept)
	}
	replay := actionBody(t, text, "NetworkReplayClaim")
	for _, want := range []string{
		`c \in issued`, `c \in release_acked`, `~Leased(c)`, `~HasReservation(c)`,
		`rpc_inflight' = rpc_inflight \cup {ClaimRequest(c)}`,
	} {
		if !strings.Contains(replay, want) {
			t.Fatalf("late ClaimSlot replay is missing %q:\n%s", want, replay)
		}
	}
	reopened := actionBody(t, text, "ClusterInv_ClosedNeverReopened")
	if !strings.Contains(reopened, `c \in release_acked`) ||
		!strings.Contains(reopened, `LeaseOf(c) = {}`) {
		t.Fatalf("no-reacquisition must cover a released claim even if the tombstone is missing:\n%s", reopened)
	}
	consistent := actionBody(t, text, "ClusterInv_ReleaseConsistent")
	if !strings.Contains(consistent, `c \in release_acked => c \in closed`) ||
		!strings.Contains(consistent, `close_reason[c] \in ClosedReasons`) {
		t.Fatalf("release closure must require the normal-release tombstone:\n%s", consistent)
	}
	if strings.Contains(actionBody(t, text, "RegistryReserveClaim"), `c \notin release_acked`) {
		t.Fatal("the registry reservation must not consult the task-side release marker, or replay could never witness a missing tombstone")
	}
}

// TestGenerateCompose_ControllerTask proves the clocked upper/lower model has a
// discrete logical clock, exactly 16 actions and the two terminal safety
// invariants.
func TestGenerateCompose_ControllerTask(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, controllerTaskFixtureDir, controllerTaskCompose)
	if unit.Pattern != "controller_task" {
		t.Fatalf("Pattern = %q, want controller_task", unit.Pattern)
	}
	if unit.Clock == nil || unit.Clock.Name != "Now" || unit.Clock.Max != "MaxTime" {
		t.Fatalf("Clock = %+v, want Now bounded by MaxTime", unit.Clock)
	}

	tla, cfg, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)
	for _, want := range []string{
		"---- MODULE ControllerTask ----",
		"Now \\in 0..MaxTime",
		"Now' = Now + 1",
		"VARIABLES Now, phase, status, task_state, task_record, canceled, receipt,",
		"TaskStates == {\"IDLE\", \"SUBMITTED\", \"RUNNING\", \"DONE\", \"CANCELED\"}",
		"ClusterInv_NoResurrectionAfterCancel ==",
		"ClusterInv_NoDuplicateExecutionOnReauthorization ==",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("controller-task module is missing %q", want)
		}
	}
	if strings.Contains(text, "%") {
		t.Fatal("controller-task module still contains an unsubstituted %PLACEHOLDER%")
	}
	actions := nextActionNames(t, text)
	if len(actions) != 16 {
		t.Fatalf("Next enumerates %d actions, want 16: %v", len(actions), actions)
	}
	for _, want := range []string{
		"TaskCompleteTask",
		"TaskLoseCompletionNotice",
		"ControllerAckTerminal",
		"ControllerCollectAckedTerminal",
	} {
		if !contains(actions, want) {
			t.Fatalf("Next is missing the required %s action: %v", want, actions)
		}
	}
	collect := actionBody(t, text, "ControllerCollectAckedTerminal")
	if !strings.Contains(collect, `status' = [status EXCEPT ![t] = "DONE"]`) ||
		!strings.Contains(collect, `receipt' = [receipt EXCEPT ![t] = "none"]`) {
		t.Fatalf("ack collection must archive the task as DONE and clear the receipt:\n%s", collect)
	}
	ack := actionBody(t, text, "ControllerAckTerminal")
	if !strings.Contains(ack, `t \in adopted`) {
		t.Fatalf("ACK must require durable upper-controller adoption:\n%s", ack)
	}
	deliver := actionBody(t, text, "ControllerDeliverCompletionNotice")
	if !strings.Contains(deliver, `adopted' = adopted \cup {t}`) ||
		!strings.Contains(deliver, `receipt[t] = "SUCCEEDED"`) ||
		!strings.Contains(deliver, `status' = [status EXCEPT ![t] = "DONE"]`) ||
		!strings.Contains(deliver, "Now < ResultHorizon") {
		t.Fatalf("completion delivery must only adopt a retained, unexpired receipt:\n%s", deliver)
	}
	recoverBody := actionBody(t, text, "ControllerRecover")
	if !strings.Contains(recoverBody, `notice[t] = "lost"`) || !strings.Contains(recoverBody, `"pending"`) {
		t.Fatalf("recovery must make a lost completion notice adoptable again:\n%s", recoverBody)
	}
	for _, want := range []string{
		`receipt[t] = "SUCCEEDED"`, "Now < ResultHorizon",
		`~task_record[t]`, `receipt[t] = "none"`, "Now >= SubmitDeadline", `"UNKNOWN"`,
	} {
		if !strings.Contains(recoverBody, want) {
			t.Fatalf("recovery receipt lookup is missing %q:\n%s", want, recoverBody)
		}
	}
	expire := actionBody(t, text, "ControllerExpireLiveRecord")
	for _, want := range []string{
		`status' = [status EXCEPT ![t] = IF t \in adopted THEN "DONE" ELSE "RESULT_UNKNOWN"]`,
		`receipt' = [receipt EXCEPT ![t] = "none"]`,
		`notice' = [notice EXCEPT ![t] = "none"]`,
		"Now >= ResultHorizon", `t \notin acked`,
	} {
		if !strings.Contains(expire, want) {
			t.Fatalf("live-record expiry is missing %q:\n%s", want, expire)
		}
	}
	if strings.Contains(expire, `adopted' = adopted \ {t}`) {
		t.Fatalf("receipt expiry must not erase the upper controller's durable adoption:\n%s", expire)
	}
	if strings.Contains(expire, "SubmitDeadline") {
		t.Fatalf("unacked receipts must survive SubmitDeadline until ResultHorizon:\n%s", expire)
	}
	create := actionBody(t, text, "TaskCreateRecord")
	if !strings.Contains(create, `task_state[t] = "SUBMITTED"`) || !strings.Contains(create, `receipt[t] = "none"`) {
		t.Fatalf("first admission must be a fresh, receipt-free submit:\n%s", create)
	}
	if !strings.Contains(create, `t \in reauthorized => Now < ResultHorizon`) ||
		!strings.Contains(create, `t \notin reauthorized => Now < SubmitDeadline`) {
		t.Fatalf("first admission must be guarded by the issued deadline, separately from reauthorization:\n%s", create)
	}
	if got, want := boundValue(t, unit, "MaxTime"), boundValue(t, unit, "ResultHorizon"); got < want {
		t.Fatalf("MaxTime = %d never reaches ResultHorizon = %d", got, want)
	}
	config := string(cfg)
	for _, want := range []string{
		"  TypeOK",
		"  ClusterInv_NoResurrectionAfterCancel",
		"  ClusterInv_NoDuplicateExecutionOnReauthorization",
	} {
		if !strings.Contains(config, want) {
			t.Fatalf("controller-task config is missing %q:\n%s", want, config)
		}
	}
	assertByteStable(t, unit, tla, cfg)
}

// TestGenerateCompose_ControllerRecoveryHorizonReachability pins the guards a
// TLC witness would follow: a delayed original submit cannot cross the issued
// deadline, a lost notice becomes adoptable after recovery, ACK waits for that
// adoption, and the fixture clock can actually reach ResultHorizon.
func TestGenerateCompose_ControllerRecoveryHorizonReachability(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, controllerTaskFixtureDir, controllerTaskCompose)
	tla, _, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)
	guards := []struct {
		action string
		want   []string
	}{
		{"ControllerSubmitTask", []string{"Now < SubmitDeadline"}},
		{"TaskCreateRecord", []string{`t \notin reauthorized => Now < SubmitDeadline`, `t \in reauthorized => Now < ResultHorizon`}},
		{"ControllerExpirePendingSubmit", []string{"Now >= SubmitDeadline", `t \notin reauthorized`, `receipt[t] = "none"`}},
		{"ControllerReauthorizeSubmit", []string{`status[t] = "UNKNOWN"`, "Now < ResultHorizon", `~task_record[t]`, `receipt[t] = "none"`, `task_state' = [task_state EXCEPT ![t] = "SUBMITTED"]`}},
		{"TaskLoseCompletionNotice", []string{`notice[t] = "pending"`, `"lost"`}},
		{"ControllerRecover", []string{`notice[t] = "lost"`, `"pending"`, `receipt[t] = "SUCCEEDED"`, `~task_record[t]`, `receipt[t] = "none"`}},
		{"ControllerDeliverCompletionNotice", []string{`notice[t] = "pending"`, `adopted' = adopted \cup {t}`, `receipt[t] = "SUCCEEDED"`, "Now < ResultHorizon"}},
		{"ControllerAckTerminal", []string{`t \in adopted`, "Now < ResultHorizon"}},
		{"ControllerExpireLiveRecord", []string{`"RESULT_UNKNOWN"`, `"DONE"`, `receipt' = [receipt EXCEPT ![t] = "none"]`}},
	}
	for _, guard := range guards {
		body := actionBody(t, text, guard.action)
		for _, want := range guard.want {
			if !strings.Contains(body, want) {
				t.Fatalf("%s is missing trace guard %q:\n%s", guard.action, want, body)
			}
		}
	}
	tick := actionBody(t, text, "Tick")
	if !strings.Contains(tick, "Now < MaxTime") {
		t.Fatalf("Tick cannot advance the clock to ResultHorizon:\n%s", tick)
	}
	if got, want := boundValue(t, unit, "MaxTime"), boundValue(t, unit, "ResultHorizon"); got < want {
		t.Fatalf("MaxTime = %d never reaches ResultHorizon = %d", got, want)
	}
}

// TestGenerateCompose_TaskRegistryDistinctWorkerGrants proves a claim can hold
// competing reservations on distinct workers, so the unique-lease check needs a
// real grant-time guard rather than collapsing every grant to one scalar worker.
func TestGenerateCompose_TaskRegistryDistinctWorkerGrants(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, taskRegistryFixtureDir, taskRegistryCompose)
	tla, cfg, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)
	grant := actionBody(t, text, "TaskAcceptGrant")
	if !strings.Contains(text, "TaskAcceptGrant(c, w) ==") ||
		!strings.Contains(grant, `[claim |-> c, worker |-> w] \in reserved`) ||
		!strings.Contains(grant, "LeaseOf(c) = {}") ||
		!strings.Contains(grant, "worker |-> w") {
		t.Fatalf("a grant must carry the selected worker:\n%s", grant)
	}
	if strings.Contains(grant, "CHOOSE") {
		t.Fatalf("a fixed CHOOSE cannot represent grants to distinct workers:\n%s", grant)
	}
	if !strings.Contains(text, `\E c \in Claims, w \in Workers : TaskAcceptGrant(c, w)`) {
		t.Fatal("Next must let a claim be granted on either declared worker")
	}
	reserve := actionBody(t, text, "RegistryReserveClaim")
	if !strings.Contains(text, "RegistryReserveClaim(c, w) ==") ||
		!strings.Contains(reserve, `[claim |-> c, worker |-> w] \notin reserved`) ||
		!strings.Contains(reserve, `ClaimReply(c, w, "Granted")`) {
		t.Fatalf("the registry must record a per-worker reservation and reply:\n%s", reserve)
	}
	duplicate := actionBody(t, text, "NetworkDuplicateClaim")
	for _, want := range []string{
		`c \in issued`, `LeaseOf(c) = {}`, `ReservedWorkers(c) # Workers`,
		`rpc_inflight' = rpc_inflight \cup {ClaimRequest(c)}`,
	} {
		if !strings.Contains(duplicate, want) {
			t.Fatalf("duplicate ClaimSlot delivery is missing %q:\n%s", want, duplicate)
		}
	}
	if !strings.Contains(text, `\E c \in Claims : NetworkDuplicateClaim(c)`) {
		t.Fatal("Next must make a competing reservation reachable")
	}
	fault := actionBody(t, text, "FaultyTaskAcceptGrant")
	if strings.Contains(fault, "LeaseOf(c) = {}") ||
		!strings.Contains(fault, `lease_pool' = lease_pool \cup {[claim |-> c, worker |-> w]}`) {
		t.Fatalf("the negative control must bypass the single-lease guard:\n%s", fault)
	}
	if !strings.Contains(text, `\/ \E c \in Claims, w \in Workers : FaultyTaskAcceptGrant(c, w)`) {
		t.Fatal("ClusterFaultyNext must expose the duplicate-grant negative control")
	}
	if strings.Contains(actionBody(t, text, "Next"), "FaultyTaskAcceptGrant") {
		t.Fatal("the verified Next must not include the fault action")
	}
	if !strings.Contains(actionBody(t, text, "ClusterInv_UniqueLease"), "Cardinality(LeaseOf(c)) <= 1") {
		t.Fatal("the unique-lease obligation must remain present")
	}
	if strings.Contains(string(cfg), "Faulty") {
		t.Fatalf("the negative-control spec must stay out of the verified cfg:\n%s", cfg)
	}
}

// TestGenerateCompose_ControllerReceiptRetentionIsFalsifiable pins the
// documented §4.3 mechanism: completion retires the live record but retains the
// TerminalReceipt, and only a missing receipt inside the 7-day window lets the
// controller reach UNKNOWN and reauthorize an already executed task.
func TestGenerateCompose_ControllerReceiptRetentionIsFalsifiable(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, controllerTaskFixtureDir, controllerTaskCompose)
	tla, _, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)
	complete := actionBody(t, text, "TaskCompleteTask")
	for _, want := range []string{
		`task_state' = [task_state EXCEPT ![t] = "DONE"]`,
		`task_record' = [task_record EXCEPT ![t] = FALSE]`,
		`receipt' = [receipt EXCEPT ![t] = "SUCCEEDED"]`,
	} {
		if !strings.Contains(complete, want) {
			t.Fatalf("lower completion must retire the live record and retain the receipt: missing %q\n%s", want, complete)
		}
	}
	if strings.Contains(complete, "status' =") {
		t.Fatalf("lower completion must not silently teach the controller that the task is DONE:\n%s", complete)
	}
	pending := actionBody(t, text, "ControllerExpirePendingSubmit")
	if !strings.Contains(pending, `receipt[t] = "none"`) || !strings.Contains(pending, `"UNKNOWN"`) {
		t.Fatalf("SubmitDeadline expiry may only produce UNKNOWN when no terminal receipt is retained:\n%s", pending)
	}
	recoverBody := actionBody(t, text, "ControllerRecover")
	for _, want := range []string{
		`~task_record[t]`, `receipt[t] = "none"`, `status[t] = "SUBMITTED"`, `"UNKNOWN"`,
	} {
		if !strings.Contains(recoverBody, want) {
			t.Fatalf("recovery GetTask NOT_FOUND branch is missing %q:\n%s", want, recoverBody)
		}
	}
	reauth := actionBody(t, text, "ControllerReauthorizeSubmit")
	if !strings.Contains(reauth, `receipt[t] = "none"`) ||
		!strings.Contains(reauth, `task_state' = [task_state EXCEPT ![t] = "SUBMITTED"]`) {
		t.Fatalf("reauthorization must be gated by the receipt and restart the lower task:\n%s", reauth)
	}
	if !strings.Contains(actionBody(t, text, "ClusterInv_NoDuplicateExecutionOnReauthorization"), "executions[t] <= 1") {
		t.Fatal("duplicate execution must remain observable through executions[t]")
	}
}

// TestGenerateCompose_ControllerReceiptExpiryPreservesAdopted proves lower
// receipt expiry cannot erase a result the upper controller already persisted,
// while an unadopted result still transitions to RESULT_UNKNOWN.
func TestGenerateCompose_ControllerReceiptExpiryPreservesAdopted(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, controllerTaskFixtureDir, controllerTaskCompose)
	tla, _, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)
	expire := actionBody(t, text, "ControllerExpireLiveRecord")
	for _, want := range []string{
		`status' = [status EXCEPT ![t] = IF t \in adopted THEN "DONE" ELSE "RESULT_UNKNOWN"]`,
		`receipt' = [receipt EXCEPT ![t] = "none"]`,
		`notice' = [notice EXCEPT ![t] = "none"]`,
	} {
		if !strings.Contains(expire, want) {
			t.Fatalf("receipt expiry is missing %q:\n%s", want, expire)
		}
	}
	if strings.Contains(expire, `adopted' = adopted \ {t}`) || !strings.Contains(expire, "adopted") {
		t.Fatalf("receipt expiry must preserve adopted:\n%s", expire)
	}
	recoverBody := actionBody(t, text, "ControllerRecover")
	if !strings.Contains(recoverBody, `IF t \in adopted THEN "DONE"`) {
		t.Fatalf("recovery must keep an adopted result known:\n%s", recoverBody)
	}
}

// TestGenerateCompose_ControllerLostReceiptNegativeControl proves the retained
// receipt is the only witness that blocks reauthorization. The positive Next
// never drops it, while ControllerFaultySpec's explicit loss action reopens the
// documented duplicate-execution trace and makes the safety invariant
// falsifiable instead of vacuously true.
func TestGenerateCompose_ControllerLostReceiptNegativeControl(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, controllerTaskFixtureDir, controllerTaskCompose)
	tla, cfg, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	text := string(tla)
	loss := actionBody(t, text, "ControllerLoseTerminalReceipt")
	for _, want := range []string{
		`phase = "UP"`,
		`receipt[t] = "SUCCEEDED"`,
		`task_state[t] = "DONE"`,
		`t \notin adopted`,
		`t \notin acked`,
		"Now < ResultHorizon",
		`receipt' = [receipt EXCEPT ![t] = "none"]`,
	} {
		if !strings.Contains(loss, want) {
			t.Fatalf("receipt-loss negative control is missing %q:\n%s", want, loss)
		}
	}
	if strings.Contains(actionBody(t, text, "Next"), "ControllerLoseTerminalReceipt") {
		t.Fatal("the verified Next must never drop a retained TerminalReceipt")
	}
	if !strings.Contains(text, `\/ \E t \in Tasks : ControllerLoseTerminalReceipt(t)`) {
		t.Fatal("ControllerFaultyNext must expose the receipt-loss transition")
	}
	if !strings.Contains(text, "ControllerFaultySpec == Init /\\ [][ControllerFaultyNext]_vars") {
		t.Fatal("ControllerFaultySpec must be declared as the negative-control spec")
	}
	complete := actionBody(t, text, "TaskCompleteTask")
	if strings.Contains(complete, "status' =") {
		t.Fatalf("the lower completion must not set the controller knowledge lane:\n%s", complete)
	}
	recoverBody := actionBody(t, text, "ControllerRecover")
	if !strings.Contains(recoverBody, `status[t] = "SUBMITTED"`) ||
		!strings.Contains(recoverBody, `receipt[t] = "none"`) ||
		!strings.Contains(recoverBody, `"UNKNOWN"`) {
		t.Fatalf("a lost receipt must make the controller recover as UNKNOWN:\n%s", recoverBody)
	}
	create := actionBody(t, text, "TaskCreateRecord")
	if !strings.Contains(create, `t \in reauthorized => Now < ResultHorizon`) {
		t.Fatalf("a reauthorized task must be admitted inside the horizon:\n%s", create)
	}
	if !strings.Contains(actionBody(t, text, "ClusterInv_NoDuplicateExecutionOnReauthorization"), "executions[t] <= 1") {
		t.Fatal("the duplicate-execution invariant must remain the negative-control target")
	}
	if strings.Contains(string(cfg), "Faulty") {
		t.Fatalf("the negative-control spec must stay out of the verified cfg:\n%s", cfg)
	}
}

// TestComposeTopology_ProjectsGenericIR proves the parser exposes the topology
// IR (participants, channels, clock, obligations) instead of a merge-only unit.
func TestComposeTopology_ProjectsGenericIR(t *testing.T) {
	t.Parallel()

	unit := parseFixtureCompose(t, controllerTaskFixtureDir, controllerTaskCompose)
	topology, err := unit.Topology()
	if err != nil {
		t.Fatalf("Topology: %v", err)
	}
	if topology.Pattern != specgen.ComposePatternControllerTask {
		t.Fatalf("Pattern = %q", topology.Pattern)
	}
	if len(topology.Participants) != 2 {
		t.Fatalf("Participants = %+v, want two", topology.Participants)
	}
	var rpcs, outboxes int
	seenSubmit, seenOutbox := false, false
	for _, channel := range topology.Channels {
		switch channel.Kind {
		case specgen.ComposeChannelRPC:
			rpcs++
			if channel.Op == "SubmitTask" {
				seenSubmit = channel.From == "Controller" && channel.To == "TaskActor"
			}
		case specgen.ComposeChannelOutbox:
			outboxes++
			seenOutbox = channel.From == "TaskActor" && channel.To == "Controller"
		}
	}
	if rpcs != 2 || outboxes != 1 {
		t.Fatalf("channels = %d rpc / %d outbox, want 2 / 1", rpcs, outboxes)
	}
	if !seenSubmit || !seenOutbox {
		t.Fatalf("topology did not resolve participant endpoints: submit=%t outbox=%t", seenSubmit, seenOutbox)
	}
	if topology.Clock == nil {
		t.Fatal("controller topology lost its clock")
	}
	for _, want := range []string{
		"TypeOK",
		"ClusterInv_NoResurrectionAfterCancel",
		"ClusterInv_NoDuplicateExecutionOnReauthorization",
	} {
		if !contains(topology.Invariants, want) {
			t.Fatalf("topology invariants = %v, want %s", topology.Invariants, want)
		}
	}
}

// TestGenerateCompose_FailsClosed covers the pattern, clock and wiring drift
// classes the generic generator must reject.
func TestGenerateCompose_FailsClosed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		path string
		want string
	}{
		{
			name: "unknown pattern",
			path: mutateFixture(t, taskRegistryFixtureDir, taskRegistryCompose,
				"pattern=task_registry", "pattern=bogus"),
			want: "is not supported",
		},
		{
			name: "task registry requires no clock",
			path: mutateFixture(t, taskRegistryFixtureDir, taskRegistryCompose,
				"//tla:wire_reply ClaimSlot = {Granted}",
				"//tla:logical_clock name=Now max=MaxTime\n//tla:bound MaxTime = 2\n//tla:wire_reply ClaimSlot = {Granted}"),
			want: "does not model a logical clock",
		},
		{
			name: "controller task requires a clock",
			path: mutateFixture(t, controllerTaskFixtureDir, controllerTaskCompose,
				"//tla:logical_clock name=Now max=MaxTime\n", ""),
			want: "requires //tla:logical_clock",
		},
		{
			name: "clock name collides with a generated lane",
			path: mutateFixture(t, controllerTaskFixtureDir, controllerTaskCompose,
				"//tla:logical_clock name=Now max=MaxTime",
				"//tla:logical_clock name=phase max=MaxTime"),
			want: "collides with a generated variable",
		},
		{
			name: "clock name collides with the module name",
			path: mutateFixture(t, controllerTaskFixtureDir, controllerTaskCompose,
				"//tla:logical_clock name=Now max=MaxTime",
				"//tla:logical_clock name=ControllerTask max=MaxTime"),
			want: "collides with the module name",
		},
		{
			name: "clock name collides with an extended module",
			path: mutateFixture(t, controllerTaskFixtureDir, controllerTaskCompose,
				"//tla:logical_clock name=Now max=MaxTime",
				"//tla:logical_clock name=Naturals max=MaxTime"),
			want: "collides with a generated variable",
		},
		{
			name: "clock bound cannot contain the initial value",
			path: mutateFixture(t, controllerTaskFixtureDir, controllerTaskCompose,
				"//tla:logical_clock name=Now max=MaxTime",
				"//tla:logical_clock name=Now max=-1"),
			want: "cannot contain the initial value 0",
		},
		{
			name: "clock name cannot be a reserved TLA+ keyword",
			path: mutateFixture(t, controllerTaskFixtureDir, controllerTaskCompose,
				"//tla:logical_clock name=Now max=MaxTime",
				"//tla:logical_clock name=IF max=MaxTime"),
			want: "reserved TLA+ keyword",
		},
		{
			name: "task registry rejects an unmodelled edge",
			path: mutateFixture(t, taskRegistryFixtureDir, taskRegistryCompose,
				"actorspec.WireRPC(c, task.ReleaseSlot, reg.OnReleaseSlot)",
				"actorspec.WireRPC(c, task.ReleaseSlot, reg.OnReleaseSlot)\n\tactorspec.WireRPC(c, task.ReportSuspect, reg.OnReportSuspect)"),
			want: "does not describe",
		},
		{
			name: "controller task rejects a reversed RPC edge",
			path: mutateFixture(t, controllerTaskFixtureDir, controllerTaskCompose,
				"actorspec.WireRPC(c, ctrl.SubmitTask, task.OnSubmitTask)",
				"actorspec.WireRPC(c, task.OnSubmitTask, ctrl.SubmitTask)"),
			want: "must run Controller -> TaskActor",
		},
		{
			name: "controller task rejects a reversed outbox edge",
			path: mutateFixture(t, controllerTaskFixtureDir, controllerTaskCompose,
				`"TaskActor", "TASK_TO_CONTROLLER", "Controller", "OnTaskComplete"`,
				`"Controller", "TASK_TO_CONTROLLER", "TaskActor", "OnTaskComplete"`),
			want: "actorspec.WireOutbox must be",
		},
		{
			name: "merge registry rejects a transient policy drift",
			path: mutateFixture(t, "merge_registry", mergeComposeFixture,
				"actorspec.WireRPC(c, merge.ReleaseClaim, reg.OnReleaseSlot, actorspec.AllowTransientError(true))",
				"actorspec.WireRPC(c, merge.ReleaseClaim, reg.OnReleaseSlot, actorspec.AllowTransientError(false))"),
			want: "transient-error policy",
		},
		{
			name: "custom obligation must exist in the emitted module",
			path: mutateFixture(t, taskRegistryFixtureDir, taskRegistryCompose,
				"//tla:wire_reply ClaimSlot = {Granted}",
				"//tla:invariant TypeOK\n//tla:property MissingOperator\n//tla:wire_reply ClaimSlot = {Granted}"),
			want: "not defined by the emitted module",
		},
		{
			name: "custom invariant cannot be a parameterized operator",
			path: mutateFixture(t, controllerTaskFixtureDir, controllerTaskCompose,
				"//tla:logical_clock name=Now max=MaxTime",
				"//tla:logical_clock name=Now max=MaxTime\n//tla:invariant TaskCreateRecord"),
			want: "parameterized",
		},
		{
			name: "custom invariant cannot be a model bound",
			path: mutateFixture(t, controllerTaskFixtureDir, controllerTaskCompose,
				"//tla:logical_clock name=Now max=MaxTime",
				"//tla:logical_clock name=Now max=MaxTime\n//tla:invariant MaxTime"),
			want: "model bound",
		},
		{
			name: "custom invariant cannot be an action formula",
			path: mutateFixture(t, controllerTaskFixtureDir, controllerTaskCompose,
				"//tla:logical_clock name=Now max=MaxTime",
				"//tla:logical_clock name=Now max=MaxTime\n//tla:invariant Tick"),
			want: "action formula",
		},
		{
			name: "custom invariant cannot be a liveness property",
			path: mutateFixture(t, taskRegistryFixtureDir, taskRegistryCompose,
				"//tla:wire_reply ClaimSlot = {Granted}",
				"//tla:invariant ClusterLive_NoLeaseAfterCancel\n//tla:wire_reply ClaimSlot = {Granted}"),
			want: "temporal formula",
		},
		{
			name: "module name must be a legal TLA+ identifier",
			path: mutateFixture(t, controllerTaskFixtureDir, controllerTaskCompose,
				"name=ControllerTask", "name=bad-name"),
			want: "not a valid TLA+ module identifier",
		},
		{
			name: "projection cannot shadow a generated definition",
			path: mutateFixture(t, controllerTaskFixtureDir, controllerTaskCompose,
				"//tla:logical_clock name=Now max=MaxTime",
				"//tla:logical_clock name=Now max=MaxTime\n//tla:bound Init = 1"),
			want: "collides with a generated module symbol",
		},
		{
			name: "model set cannot shadow a generated definition",
			path: mutateFixture(t, controllerTaskFixtureDir, controllerTaskCompose,
				"//tla:logical_clock name=Now max=MaxTime",
				"//tla:logical_clock name=Now max=MaxTime\n//tla:model_set Init = {x}"),
			want: "collides with a generated module symbol",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := specgen.ParseComposeFile(tc.path)
			if err == nil {
				t.Fatal("ParseComposeFile accepted a drifted declaration")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestGenerateCompose_CustomObligationKeepsPatternChecks proves a custom
// directive extends the cfg instead of replacing the blueprint's checks.
func TestGenerateCompose_CustomObligationKeepsPatternChecks(t *testing.T) {
	t.Parallel()

	path := mutateFixture(t, taskRegistryFixtureDir, taskRegistryCompose,
		"//tla:wire_reply ClaimSlot = {Granted}",
		"//tla:property TypeOK\n//tla:wire_reply ClaimSlot = {Granted}")
	unit, err := specgen.ParseComposeFile(path)
	if err != nil {
		t.Fatalf("ParseComposeFile: %v", err)
	}
	_, cfg, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	config := string(cfg)
	for _, want := range []string{
		"  TypeOK",
		"  ClusterInv_UniqueLease",
		"  ClusterInv_ClosedNeverReopened",
		"  ClusterInv_ReleaseConsistent",
		"  ClusterLive_NoLeaseAfterCancel",
	} {
		if !strings.Contains(config, want) {
			t.Fatalf("custom obligation dropped required check %q:\n%s", want, config)
		}
	}
}

// TestGenerateCompose_EveryActionConstrainsEveryLane is the Tier 1 stand-in
// for TLC's unconstrained-variable check on the two new patterns.
func TestGenerateCompose_EveryActionConstrainsEveryLane(t *testing.T) {
	t.Parallel()

	for _, fixture := range []struct {
		dir  string
		name string
	}{
		{taskRegistryFixtureDir, taskRegistryCompose},
		{controllerTaskFixtureDir, controllerTaskCompose},
	} {
		unit := parseFixtureCompose(t, fixture.dir, fixture.name)
		tla, _, err := specgen.GenerateCompose(unit)
		if err != nil {
			t.Fatalf("%s: GenerateCompose: %v", fixture.name, err)
		}
		module := string(tla)
		variables := varsOf(t, module)
		for _, action := range nextActionNames(t, module) {
			body := actionBody(t, module, action)
			constrained := map[string]bool{}
			for _, match := range laneAssignments.FindAllStringSubmatch(body, -1) {
				constrained[match[1]] = true
			}
			for _, match := range laneUnchanged.FindAllStringSubmatch(body, -1) {
				for _, name := range strings.Split(match[1], ",") {
					if name = strings.TrimSpace(name); name != "" {
						constrained[name] = true
					}
				}
			}
			for variable := range variables {
				if !constrained[variable] {
					t.Fatalf("%s action %s leaves lane %s unconstrained", fixture.name, action, variable)
				}
			}
		}
	}
}

var (
	laneAssignments = regexp.MustCompile(`(?m)^\s*(?:/\\\s*)?([A-Za-z_][A-Za-z0-9_]*)' =`)
	laneUnchanged   = regexp.MustCompile(`(?s)UNCHANGED <<(.*?)>>`)
	actionHeader    = regexp.MustCompile(`(?m)^([A-Za-z_][A-Za-z0-9_]*)(?:\([^)\n]*\))? ==`)
	varsTupleRE     = regexp.MustCompile(`(?s)vars == <<(.*?)>>`)
)

// varsOf returns the set of lanes declared by the module's vars tuple.
func varsOf(t *testing.T, module string) map[string]bool {
	t.Helper()
	match := varsTupleRE.FindStringSubmatch(module)
	if match == nil {
		t.Fatal("module has no vars tuple")
	}
	vars := map[string]bool{}
	for _, name := range strings.Split(match[1], ",") {
		if name = strings.TrimSpace(name); name != "" {
			vars[name] = true
		}
	}
	return vars
}

// actionBody returns the source of one named operator.
func actionBody(t *testing.T, module, name string) string {
	t.Helper()
	matches := actionHeader.FindAllStringSubmatchIndex(module, -1)
	for i, match := range matches {
		if module[match[2]:match[3]] != name {
			continue
		}
		end := len(module)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		return module[match[1]:end]
	}
	t.Fatalf("module does not define %s", name)
	return ""
}

// assertByteStable renders the same unit twice and requires identical bytes.
func assertByteStable(t *testing.T, unit *specgen.ComposeUnit, tla, cfg []byte) {
	t.Helper()
	againTLA, againCFG, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("second GenerateCompose: %v", err)
	}
	if !bytes.Equal(tla, againTLA) || !bytes.Equal(cfg, againCFG) {
		t.Fatal("GenerateCompose is not byte-stable across runs")
	}
}

// nextActionNames recovers the operator names enumerated by the rendered Next.
func nextActionNames(t *testing.T, module string) []string {
	t.Helper()
	start := strings.Index(module, "\nNext ==\n")
	if start < 0 {
		t.Fatal("module has no Next ==")
	}
	rest := module[start+len("\nNext ==\n"):]
	if end := strings.Index(rest, "\n\n"); end >= 0 {
		rest = rest[:end]
	}
	var names []string
	for _, line := range strings.Split(rest, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, `\/`) {
			continue
		}
		call := strings.TrimSpace(strings.TrimPrefix(line, `\/`))
		if i := strings.LastIndex(call, ":"); i >= 0 {
			call = strings.TrimSpace(call[i+1:])
		}
		if i := strings.Index(call, "("); i >= 0 {
			call = call[:i]
		}
		names = append(names, strings.TrimSpace(call))
	}
	return names
}

func contains(hay []string, needle string) bool {
	for _, item := range hay {
		if item == needle {
			return true
		}
	}
	return false
}

// boundValue returns one declared //tla:bound value.
func boundValue(t *testing.T, unit *specgen.ComposeUnit, name string) int {
	t.Helper()
	for _, bound := range unit.ModelBounds {
		if bound.Name == name {
			return bound.Value
		}
	}
	t.Fatalf("fixture does not declare //tla:bound %s", name)
	return 0
}
