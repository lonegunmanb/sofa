//go:build formal

package specgen_test

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/specgen"
	"github.com/lonegunmanb/sofa/nib/tlcrunner"
)

func TestFormalTaskWorkerLossNegativeControls(t *testing.T) {
	root, err := tlcrunner.FindRepoRoot()
	require.NoError(t, err)
	ir, issues, err := specgen.Check(filepath.Join(root, "contracts", "actors", "task_spec.go"))
	require.NoError(t, err)
	require.Empty(t, issues)
	tla, cfg, err := specgen.GenerateTLA(ir)
	require.NoError(t, err)
	model := string(tla)
	require.Contains(t, model, "\nOnWorkerDead ==\n")
	// PENDING_IMPL: run the production Task model with each wrong WorkerDead transition in isolation.
	t.Skip("pending implementation in next worker")

	const (
		requeueBranch = `!.requeue_after_release = TRUE`
		failedBranch  = `!.terminal_status = "FAILED"`
		deadAction    = "OnWorkerDead"
	)
	for _, tc := range []struct {
		name, marker, invariant, oldText, newText string
		before, after                             []string
	}{
		{
			name: "requeue started nonreplayable task", marker: requeueBranch,
			invariant: "Inv_NonReplayableNeverRequeuesAfterStart",
			oldText:   `(state.status # "RUNNING")`, newText: `TRUE`,
			before: []string{`status |-> "RUNNING"`, `requeue_on_worker_loss |-> FALSE`, `attempt_started |-> TRUE`},
			after:  []string{`status |-> "PAUSING"`, `requeue_after_release |-> TRUE`, `attempt_started |-> TRUE`},
		},
		{
			name: "leave readiness set on terminal failure", marker: failedBranch,
			invariant: "Inv_ReadyOnlyWhileRunning",
			oldText:   `!.ready = FALSE`, newText: `!.ready = state.ready`,
			before: []string{`status |-> "RUNNING"`, `ready |-> TRUE`},
			after:  []string{`status |-> "FAILED"`, `ready |-> TRUE`, `lease_held |-> FALSE`},
		},
		{
			name: "omit terminal artifact pin", marker: failedBranch,
			invariant: "Inv_PinnedUntilAck",
			oldText:   `!.artifact_pinned = TRUE`, newText: `!.artifact_pinned = state.artifact_pinned`,
			before: []string{`status |-> "RUNNING"`, `artifact_pinned |-> FALSE`},
			after:  []string{`terminal_status |-> "FAILED"`, `terminal_acked |-> FALSE`, `artifact_pinned |-> FALSE`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Contains(t, strings.Fields(string(cfg)), tc.invariant, "production TLC config must check the invariant")
			mutant := stage16MutateWorkerAction(t, model, deadAction, tc.marker, func(branch string) string {
				require.Equal(t, 1, strings.Count(branch, tc.oldText), "edit only the matching WorkerDead branch")
				return strings.Replace(branch, tc.oldText, tc.newText, 1)
			})
			result := runTaskWorkerLossModel(t, root, mutant, cfg)
			requireTaskWorkerLossViolation(t, result, tc.invariant, deadAction, tc.before, tc.after)
		})
	}
}

func runTaskWorkerLossModel(t *testing.T, root, model string, cfg []byte) tlcrunner.Result {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Task.tla"), []byte(model), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Task.cfg"), cfg, 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), workerStateFormalTimeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	result, err := runner.Verify(ctx, tlcrunner.ModelArtifact{Name: "Task", Dir: dir})
	require.NoError(t, err)
	return result
}

func requireTaskWorkerLossViolation(t *testing.T, result tlcrunner.Result, invariant, action string, before, after []string) {
	t.Helper()
	output := result.Stdout + "\n" + result.Stderr
	require.NotZero(t, result.ExitCode, "TLC accepted the mutant:\n%s", output)
	require.Greater(t, result.DistinctStates, int64(1), "TLC must explore real states:\n%s", output)
	_, trace, found := strings.Cut(output, "Invariant "+invariant+" is violated.")
	require.True(t, found, "TLC must report %s:\n%s", invariant, output)
	steps := stage16TLCStateHeader.FindAllStringSubmatchIndex(trace, -1)
	require.GreaterOrEqual(t, len(steps), 3, "counterexample must reach a started task before worker loss:\n%s", trace)
	previous, final := steps[len(steps)-2], steps[len(steps)-1]
	require.Equal(t, action, trace[final[2]:final[3]])
	for _, field := range before {
		require.Regexp(t, `\b`+regexp.QuoteMeta(field), trace[previous[1]:final[0]])
	}
	for _, field := range after {
		require.Regexp(t, `\b`+regexp.QuoteMeta(field), trace[final[1]:])
	}
}
