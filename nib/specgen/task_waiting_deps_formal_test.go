//go:build formal

package specgen_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/specgen"
	"github.com/lonegunmanb/sofa/nib/tlcrunner"
)

func renderTaskWaitingDeps290a(t *testing.T) (root, model string, cfg []byte) {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	require.NoError(t, err)
	ir, issues, err := specgen.Check(filepath.Join(root, "nib", "contracts", "task", "task_spec.go"))
	require.NoError(t, err)
	require.Empty(t, issues)
	tla, cfg, err := specgen.GenerateTLA(ir)
	require.NoError(t, err)
	return root, string(tla), cfg
}

func TestFormalTaskWaitingDepsNegativeControls(t *testing.T) {
	root, model, cfg := renderTaskWaitingDeps290a(t)
	require.Contains(t, model, "\nBindLease ==\n")
	require.Contains(t, model, "\nPauseTask ==\n")
	before := []string{`status |-> "WAITING_DEPS"`, `deps_pending |-> TRUE`, `lease_held |-> FALSE`, `artifact_pinned |-> FALSE`, `terminal_status |-> "none"`}
	t.Run("pause before release", func(t *testing.T) {
		runTaskWaitingDepsPauseMutant290a(t, root, model, cfg)
	})
	for _, tc := range []struct {
		name, action, marker, invariant, old, replacement string
		after                                             []string
	}{
		{
			name: "bind a lease before release", action: "BindLease", invariant: "Inv_WaitingDepsClean",
			marker: `!.attempt = ClampMaxAttempt(1), !.attempt_started`,
			old:    `(state.status = "QUEUED")`, replacement: `((state.status = "QUEUED") \/ (state.status = "WAITING_DEPS"))`,
			after: []string{`status |-> "LAUNCHING"`, `lease_held |-> TRUE`, `deps_pending |-> TRUE`},
		},
		{
			name: "omit pin on dependency cancellation", action: "DependencyFailed", invariant: "Inv_PinnedUntilAck",
			marker: `!.terminal_status = "CANCELED"`, old: `!.artifact_pinned = TRUE`, replacement: `!.artifact_pinned = state.artifact_pinned`,
			after: []string{`terminal_status |-> "CANCELED"`, `deps_pending |-> FALSE`, `terminal_acked |-> FALSE`, `artifact_pinned |-> FALSE`},
		},
		{
			name: "omit pin on dependency failure", action: "DependencyFailed", invariant: "Inv_PinnedUntilAck",
			marker: `!.terminal_status = "FAILED"`, old: `!.artifact_pinned = TRUE`, replacement: `!.artifact_pinned = state.artifact_pinned`,
			after: []string{`terminal_status |-> "FAILED"`, `deps_pending |-> FALSE`, `terminal_acked |-> FALSE`, `artifact_pinned |-> FALSE`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Contains(t, strings.Fields(string(cfg)), tc.invariant, "production config must check the invariant")
			mutant := stage16MutateWorkerAction(t, model, tc.action, tc.marker, func(branch string) string {
				require.Equal(t, 1, strings.Count(branch, tc.old), "mutate only the selected state-changing branch")
				return strings.Replace(branch, tc.old, tc.replacement, 1)
			})
			result := runTaskWorkerLossModel(t, root, mutant, cfg)
			requireTaskWorkerLossViolation(t, result, tc.invariant, tc.action, before, tc.after)
		})
	}
}

const (
	taskPauseHeader290a          = "\nPauseTask ==\n"
	taskPauseDisjunct290a        = "\n  \\/ "
	taskPauseWaitingGuard290a    = `(state.status # "WAITING_DEPS")`
	taskPauseWritesPaused290a    = `!.status = "PAUSED"`
	taskWaitingDepsInvariant290a = "Inv_WaitingDepsClean"
)

func taskPauseBranches290a(t *testing.T, model string) (prefix string, branches []string, suffix string) {
	t.Helper()
	prefix, action, found := strings.Cut(model, taskPauseHeader290a)
	require.True(t, found, "missing generated PauseTask action")
	body, suffix, found := strings.Cut(action, "\n\n")
	require.True(t, found, "missing PauseTask separator")
	require.Equal(t, 2, strings.Count(body, taskPauseWritesPaused290a), "expected PauseAccepted and PausePaused to both write PAUSED")
	return prefix + taskPauseHeader290a, strings.Split(body, taskPauseDisjunct290a), "\n\n" + suffix
}

func mutantTaskWaitingDepsPause290a(t *testing.T, model string) string {
	t.Helper()
	prefix, branches, suffix := taskPauseBranches290a(t, model)
	changed := 0
	for i, branch := range branches {
		// The rejection disjunct may also mention the exclusion, and the
		// PausePaused convergence disjunct also writes PAUSED. Match both.
		if !strings.Contains(branch, taskPauseWaitingGuard290a) || !strings.Contains(branch, taskPauseWritesPaused290a) {
			continue
		}
		require.Equal(t, 1, strings.Count(branch, taskPauseWaitingGuard290a))
		branches[i] = strings.Replace(branch, taskPauseWaitingGuard290a, "TRUE", 1)
		changed++
	}
	require.Equal(t, 1, changed, "expected only the zero-lease PauseAccepted branch to change")
	return prefix + strings.Join(branches, taskPauseDisjunct290a) + suffix
}

func runTaskWaitingDepsPauseMutant290a(t *testing.T, root, model string, cfg []byte) {
	t.Helper()
	require.Contains(t, strings.Fields(string(cfg)), taskWaitingDepsInvariant290a)
	mutant := mutantTaskWaitingDepsPause290a(t, model)
	result := runTaskWorkerLossModel(t, root, mutant, cfg)
	requireTaskWorkerLossViolation(t, result, taskWaitingDepsInvariant290a, "PauseTask",
		[]string{`status |-> "WAITING_DEPS"`, `deps_pending |-> TRUE`, `lease_held |-> FALSE`, `artifact_pinned |-> FALSE`, `terminal_status |-> "none"`},
		[]string{`status |-> "PAUSED"`, `deps_pending |-> TRUE`, `lease_held |-> FALSE`},
	)
}

// Use the real generated action in a small fixture so the mutation can be
// verified before the full WAITING_DEPS model is available.
func TestFormalTaskWaitingDepsPauseMutationIsolation(t *testing.T) {
	root, model, generatedCfg := renderTaskWaitingDeps290a(t)
	if states, ok := specgenProofMatchesLock(root, "Task", []byte(model), generatedCfg); ok {
		require.Greater(t, states, int64(0))
		require.LessOrEqual(t, states, int64(50000))
	} else {
		result := runTaskWorkerLossModel(t, root, model, generatedCfg)
		require.Zero(t, result.ExitCode, "full Task model must satisfy all invariants:\n%s\n%s", result.Stdout, result.Stderr)
		require.Greater(t, result.DistinctStates, int64(1), "TLC must explore the full Task model")
		require.LessOrEqual(t, result.DistinctStates, int64(50000), "Task model exceeded the 50,000-state budget")
	}
	_, branches, _ := taskPauseBranches290a(t, model)
	const zeroLeaseAccepted = `     /\ (state.status # "PAUSING")`
	target := -1
	for i, branch := range branches {
		if strings.Contains(branch, zeroLeaseAccepted) && strings.Contains(branch, taskPauseWritesPaused290a) {
			require.Equal(t, -1, target, "expected one zero-lease accepted pause")
			target = i
		}
	}
	require.NotEqual(t, -1, target)
	if !strings.Contains(branches[target], taskPauseWaitingGuard290a) {
		branches[target] = strings.Replace(branches[target], zeroLeaseAccepted,
			`     /\ `+taskPauseWaitingGuard290a+"\n"+zeroLeaseAccepted, 1)
	}

	fixture := taskWaitingDepsPauseFixture290a(t, model, strings.Join(branches, taskPauseDisjunct290a))
	before, generated, after := taskPauseBranches290a(t, fixture)
	generated[target] = strings.Replace(generated[target], taskPauseWaitingGuard290a, "TRUE", 1)
	require.Equal(t, before+strings.Join(generated, taskPauseDisjunct290a)+after, mutantTaskWaitingDepsPause290a(t, fixture),
		"only the accepted pause guard may change; PausePaused convergence must stay intact")

	fixtureCfg := []byte("INIT Init\nNEXT Next\nINVARIANT Inv_WaitingDepsClean\n")
	baseline := runTaskWorkerLossModel(t, root, fixture, fixtureCfg)
	require.Zero(t, baseline.ExitCode, "guarded fixture must satisfy the invariant:\n%s\n%s", baseline.Stdout, baseline.Stderr)
	require.Greater(t, baseline.DistinctStates, int64(1), "fixture must reach WAITING_DEPS")
	runTaskWaitingDepsPauseMutant290a(t, root, fixture, fixtureCfg)
}

func taskWaitingDepsPauseFixture290a(t *testing.T, model, pauseBranches string) string {
	t.Helper()
	_, init, found := strings.Cut(model, "\nInit ==\n")
	require.True(t, found, "use the generated initial state record")
	init, _, found = strings.Cut(init, "\n\n")
	require.True(t, found)
	if !strings.Contains(init, `deps_pending |->`) {
		init = strings.Replace(init, `/\ state = [`, `/\ state = [deps_pending |-> FALSE, `, 1)
	}
	return `---- MODULE Task ----
EXTENDS Naturals, Sequences, FiniteSets
VARIABLES state, outbox, network, reminders, probes
Init ==
` + init + `

CanonicalizeState(raw, nextProbes, nextReminders) == raw

` + taskPauseHeader290a + pauseBranches + `

EnterWaitingDeps ==
  /\ state.status = "QUEUED"
  /\ state' = [state EXCEPT !.status = "WAITING_DEPS", !.deps_pending = TRUE]
  /\ UNCHANGED <<outbox, network, reminders, probes>>

Next == EnterWaitingDeps \/ PauseTask
Inv_WaitingDepsClean ==
  /\ state.deps_pending = (state.status = "WAITING_DEPS")
  /\ state.deps_pending =>
       /\ ~state.lease_held /\ ~state.claim_pending /\ ~state.ready /\ ~state.attempt_started
       /\ state.attempt = 0 /\ state.checkpoint_seq = 0 /\ state.terminal_status = "none"
       /\ Cardinality(state.pending_releases) = 0
====
`
}
