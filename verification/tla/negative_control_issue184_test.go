//go:build formal

package tla

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
	"github.com/lonegunmanb/sofa/nib/specgen"
)

const (
	issue184Model  = "RunPauseGitMerge"
	issue184Spec   = "contracts/actors/run_pause_git_merge_spec.go"
	issue184Pause  = "Live_PauseGitMergeNoStrandedPausing"
	issue184Stale  = "Inv_PauseGitMergeRejectsStaleCallbacks"
	issue184Resume = "Live_PauseGitMergeConsumesResumeWake"
	issue184Wake   = "Inv_PauseGitMergePreservesResumeWake"
	issue184Outbox = "Inv_PauseGitMergePreservesOutbox"
	issue184Rework = "Inv_PauseGitMergeReworkDedup"
)

func TestFormal_Issue184PauseGitMergeNegativeControls(t *testing.T) {
	t.Parallel()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tlcrunner.ResolveJarPath(root)); err != nil {
		t.Fatalf("pinned TLC jar required (run scripts/fetch-tla2tools): %v", err)
	}
	if _, err := tlcrunner.DetectRuntime(nil); err != nil {
		t.Fatalf("executable TLC runtime required: %v", err)
	}
	t.Run("mutation_fixture", func(t *testing.T) {
		checkIssue184Mutations(t, root, []byte(issue184FixtureTLA), []byte(issue184FixtureCFG))
	})
	t.Run("generated_contract", func(t *testing.T) {
		source := filepath.Join(root, filepath.FromSlash(issue184Spec))
		if _, err := os.Stat(source); os.IsNotExist(err) {
			t.Fatalf("Issue #184 contract %s is missing", issue184Spec)
		} else if err != nil {
			t.Fatal(err)
		}
		model, cfg := renderIssue184Model(t, source)
		checkIssue184Mutations(t, root, model, cfg)
	})
}

func checkIssue184Mutations(t *testing.T, root string, model, cfg []byte) {
	t.Helper()
	assertIssue184Obligations(t, model, cfg)
	baseline := runStage13TLC(t, root, issue184Model, model, cfg)
	if baseline.ExitCode != 0 || baseline.DistinctStates <= 0 || !strings.Contains(baseline.Stdout+baseline.Stderr, "No error has been found") {
		t.Fatalf("original model did not pass TLC (exit %d):\n%s%s", baseline.ExitCode, baseline.Stdout, baseline.Stderr)
	}
	for _, tc := range issue184Scenarios() {
		t.Run(tc.name, func(t *testing.T) { checkIssue184Scenario(t, root, model, tc) })
	}
	t.Run("stranded_pausing", func(t *testing.T) {
		mutant := issue184Mutate(t, model, "ReconcilePause", `(state.run_status = "PAUSING")`,
			`((state.run_status = "PAUSING") /\ state.git_pending = 0)`, 1)
		result := runStage13TLC(t, root, issue184Model, mutant, cfg)
		trace := assertStage13Violated(t, result, "Temporal properties were violated")
		assertIssue184TraceOrder(t, trace, []string{"StartWork", "PauseRun", "NodeHandIn"})
		if !strings.Contains(trace, "Stuttering") && !strings.Contains(trace, "Back to state") {
			t.Fatalf("missing infinite PAUSING suffix:\n%s", trace)
		}
	})
	t.Run("merge_only_pause_stranded", func(t *testing.T) {
		mutant := issue184Mutate(t, model, "ReconcilePause", `(~(state.node_active) /\ ~(state.merge_active))`,
			`(state.node_active)`, 1)
		result := runStage13TLC(t, root, issue184Model, mutant, cfg)
		trace := assertStage13Violated(t, result, "Temporal properties were violated")
		assertIssue184TraceOrder(t, trace, []string{"PauseRun"})
		if !strings.Contains(trace, "Stuttering") && !strings.Contains(trace, "Back to state") {
			t.Fatalf("missing infinite merge-only PAUSING suffix:\n%s", trace)
		}
	})
	t.Run("repeated_rework_advance", func(t *testing.T) {
		mutant := issue184Mutate(t, model, "AdvanceMergeSource", `(state.rework_state = "A_PENDING")`,
			`((state.rework_state = "A_PENDING") \/ (state.rework_state = "A_ADVANCED"))`, 1)
		result := runStage13TLC(t, root, issue184Model, mutant, cfg)
		trace := assertStage13Violated(t, result, "Invariant "+issue184Rework+" is violated")
		assertIssue184TraceOrder(t, trace, []string{"StartMerge", "MergeFinish", "Deliver", "AdvanceMergeSource", "AdvanceMergeSource"})
	})
}

type issue184Scenario struct {
	name        string
	actions     []string
	checks      map[int]string // state after the numbered action (one-based)
	mutate      func(*testing.T, []byte) []byte
	mutateWant  string
	mutateTrace []string
}

func issue184Scenarios() []issue184Scenario {
	const heldGitIdentity = `state.git_epoch = state.captured_git_epoch /\ state.generation = state.captured_git_generation`
	gitPause := []string{"StartWork", "PauseCooperative", "QueueResume", "NodeHandIn", "ReconcilePause", "ConsumeResumeWake"}
	immediateActions := []string{"StartWork", "StartMerge", "MergeFinishA", "PauseImmediate", "QueueResume", "ForceSettlePause", "ConsumeResumeWake", "OnGitTaskResult", "DeliverA", "AckA"}
	immediateChecks := map[int]string{
		6:  `state.run_status = "PAUSED" /\ state.resume_queued /\ state.resume_wake /\ state.force_paused /\ state.git_pending = 0 /\ ~state.merge_active /\ ~state.node_active /\ state.outbox_state["A"] = "PENDING" /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
		7:  `state.run_status = "RUNNING" /\ state.resumed /\ state.force_paused`,
		8:  `~state.git_published_stale /\ state.git_delivery = 0 /\ state.git_pending = 0 /\ state.git_published = 0`,
		9:  `state.outbox_state["A"] = "DELIVERED" /\ ~state.merge_applied_stale /\ state.rework_count = 0 /\ state.rework_state = "NONE"`,
		10: `state.outbox_state["A"] = "ACKED" /\ QueueLenIs(0)`,
	}
	graceActions := []string{"StartWork", "StartMerge", "MergeFinishA", "PauseGrace", "QueueResume", "ExpireGrace", "ForceSettlePause", "ConsumeResumeWake", "OnGitTaskResult", "DeliverA", "AckA"}
	graceChecks := map[int]string{
		4:  `state.run_status = "PAUSING" /\ state.pause_mode = "GRACE"`,
		6:  `state.run_status = "PAUSING" /\ state.pause_mode = "IMMEDIATE"`,
		7:  `state.run_status = "PAUSED" /\ state.resume_queued /\ state.resume_wake /\ state.force_paused /\ state.git_pending = 0 /\ ~state.merge_active /\ ~state.node_active /\ state.outbox_state["A"] = "PENDING" /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
		8:  `state.run_status = "RUNNING" /\ state.resumed /\ state.force_paused`,
		9:  `~state.git_published_stale /\ state.git_delivery = 0 /\ state.git_pending = 0 /\ state.git_published = 0`,
		10: `state.outbox_state["A"] = "DELIVERED" /\ ~state.merge_applied_stale /\ state.rework_count = 0 /\ state.rework_state = "NONE"`,
		11: `state.outbox_state["A"] = "ACKED" /\ QueueLenIs(0)`,
	}
	return []issue184Scenario{
		{
			name:    "git_pause_fence_at_resume_commit",
			actions: append(append([]string(nil), gitPause...), "OnGitTaskResult"),
			checks: map[int]string{
				4: `state.git_delivery = 1 /\ state.git_pending = 1 /\ ~state.node_active`,
				6: `state.run_status = "RUNNING" /\ state.git_delivery = 1 /\ state.git_pending = 0 /\ ` + heldGitIdentity,
				7: `~state.git_published_stale /\ state.git_delivery = 0 /\ state.git_pending = 0 /\ state.git_published = 0 /\ ` + heldGitIdentity,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "ReconcilePause", `!.git_pending = ClampMaxGitPending(0)`, `!.git_pending = state.git_pending`, 1)
			},
			mutateWant: issue184Stale,
		},
		{
			name:    "fresh_git_token_two_after_resume",
			actions: append(append([]string(nil), gitPause...), "OnGitTaskResult", "PlanFreshGit", "DeliverFreshGit", "OnGitTaskResult"),
			checks: map[int]string{
				7:  `~state.git_published_stale /\ state.git_delivery = 0 /\ state.git_pending = 0 /\ state.git_published = 0`,
				8:  `state.git_pending = 2 /\ state.run_status = "RUNNING"`,
				9:  `state.git_delivery = 2 /\ state.git_pending = 2`,
				10: `~state.git_published_stale /\ state.git_published = 2 /\ state.git_delivery = 0 /\ state.git_pending = 0`,
			},
		},
		{
			name:    "stale_git_epoch_supersession",
			actions: []string{"StartWork", "AdvanceGitEpoch", "OnGitTaskResult"},
			checks: map[int]string{
				2: `state.git_epoch = 1 /\ state.captured_git_epoch = 0 /\ state.git_pending = 1 /\ state.git_delivery = 1`,
				3: `~state.git_published_stale /\ state.git_published = 0 /\ state.git_delivery = 0 /\ state.git_pending = 0`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "OnGitTaskResult", `(state.captured_git_epoch = state.git_epoch)`, `TRUE`, 3)
			},
			mutateWant: issue184Stale,
		},
		{
			name:    "stale_git_generation_supersession",
			actions: []string{"StartWork", "AdvanceGitGeneration", "OnGitTaskResult"},
			checks: map[int]string{
				2: `state.generation = 1 /\ state.captured_git_generation = 0 /\ state.git_pending = 1 /\ state.git_delivery = 1`,
				3: `~state.git_published_stale /\ state.git_published = 0 /\ state.git_delivery = 0 /\ state.git_pending = 0`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "OnGitTaskResult", `(state.captured_git_generation = state.generation)`, `TRUE`, 3)
			},
			mutateWant: issue184Stale,
		},
		{
			name:    "stale_git_preserves_fresh_owner",
			actions: append(append([]string(nil), gitPause...), "PlanFreshGit", "OnGitTaskResult", "DeliverFreshGit", "OnGitTaskResult"),
			checks: map[int]string{
				7:  `state.git_pending = 2 /\ state.git_delivery = 1 /\ ` + heldGitIdentity,
				8:  `~state.git_published_stale /\ state.git_delivery = 0 /\ state.git_pending = 2 /\ state.git_published = 0`,
				10: `~state.git_published_stale /\ state.git_published = 2 /\ state.git_delivery = 0 /\ state.git_pending = 0`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "OnGitTaskResult", `(state.git_pending = state.git_delivery)`, `TRUE`, 5)
			},
			mutateWant:  issue184Stale,
			mutateTrace: []string{"StartWork", "PauseCooperative", "QueueResume", "NodeHandIn", "ReconcilePause", "ConsumeResumeWake", "PlanFreshGit", "OnGitTaskResult"},
		},
		{
			name:    "queued_merge_blocks_pause_until_intake",
			actions: []string{"StartWork", "StartMerge", "PauseCooperative", "QueueResume", "MergeFinishA", "NodeHandIn", "DeliverA", "ReconcilePause", "ConsumeResumeWake", "AckA"},
			checks: map[int]string{
				6:  `state.run_status = "PAUSING" /\ state.resume_queued /\ ~state.resume_wake /\ ~state.node_active /\ state.merge_active /\ state.outbox_state["A"] = "PENDING" /\ QueueHeadIs("A") /\ QueueLenIs(1) /\ ~(ENABLED ReconcilePause)`,
				7:  `~state.merge_active /\ state.outbox_state["A"] = "DELIVERED" /\ state.rework_state = "A_PENDING" /\ state.rework_count = 1 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				8:  `state.run_status = "PAUSED" /\ state.resume_queued /\ state.resume_wake /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				9:  `state.run_status = "RUNNING" /\ ~state.resume_queued /\ ~state.resume_wake /\ state.ticket_epoch = state.merge_epoch /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				10: `state.outbox_state["A"] = "ACKED" /\ QueueLenIs(0)`,
			},
		},
		{
			name:    "merge_only_cooperative_pause_converges",
			actions: []string{"StartMerge", "PauseCooperative", "QueueResume", "MergeFinishA", "DeliverA", "ReconcilePause", "ConsumeResumeWake", "AckA"},
			checks: map[int]string{
				3: `state.run_status = "PAUSING" /\ ~state.node_active /\ state.merge_active /\ state.resume_queued /\ ~(ENABLED ReconcilePause)`,
				4: `state.run_status = "PAUSING" /\ state.merge_active /\ state.outbox_state["A"] = "PENDING" /\ QueueHeadIs("A") /\ QueueLenIs(1) /\ ~(ENABLED ReconcilePause)`,
				5: `~state.merge_active /\ state.outbox_state["A"] = "DELIVERED" /\ state.rework_state = "A_PENDING" /\ state.rework_count = 1 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				6: `state.run_status = "PAUSED" /\ state.resume_queued /\ state.resume_wake /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				7: `state.run_status = "RUNNING" /\ state.resumed /\ ~state.resume_queued /\ ~state.resume_wake /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				8: `state.outbox_state["A"] = "ACKED" /\ QueueLenIs(0)`,
			},
		},
		{
			name:    "stale_merge_after_host_reset_and_resume",
			actions: []string{"StartWork", "StartMerge", "MergeFinishA", "ResetMergeHost", "PauseCooperative", "QueueResume", "NodeHandIn", "ReconcilePause", "ConsumeResumeWake", "DeliverA", "AckA"},
			checks: map[int]string{
				4:  `state.merge_epoch > state.ticket_epoch /\ ~state.merge_active /\ state.outbox_state["A"] = "PENDING" /\ state.outbox_accepted["A"] /\ state.outbox_epoch["A"] = 0 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				9:  `state.run_status = "RUNNING" /\ state.merge_epoch > state.ticket_epoch /\ state.outbox_state["A"] = "PENDING" /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				10: `state.outbox_state["A"] = "DELIVERED" /\ ~state.merge_applied_stale /\ ~state.merge_active /\ state.rework_count = 0 /\ state.outbox_epoch["A"] = 0 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				11: `state.outbox_state["A"] = "ACKED" /\ QueueLenIs(0)`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "Deliver", `(state.outbox_epoch[req_head] = state.merge_epoch)`, `TRUE`, 5)
			},
			mutateWant:  issue184Stale,
			mutateTrace: []string{"StartWork", "StartMerge", "MergeFinishA", "ResetMergeHost", "PauseCooperative", "QueueResume", "NodeHandIn", "ReconcilePause", "ConsumeResumeWake", "DeliverA"},
		},
		{
			name:    "stale_merge_after_host_reset_new_ticket_active",
			actions: []string{"StartMerge", "MergeFinishA", "ResetMergeHost", "StartMerge", "DeliverA", "AckA"},
			checks: map[int]string{
				2: `state.outbox_state["A"] = "PENDING" /\ state.outbox_epoch["A"] = 0 /\ state.outbox_source_epoch["A"] = 0 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				3: `state.merge_epoch = 1 /\ ~state.merge_active /\ state.outbox_epoch["A"] = 0 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				4: `state.merge_active /\ state.ticket_epoch = 1 /\ state.merge_epoch = 1 /\ state.outbox_epoch["A"] = 0 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				5: `state.outbox_state["A"] = "DELIVERED" /\ ~state.merge_applied_stale /\ state.merge_active /\ state.rework_count = 0 /\ state.ticket_epoch = 1 /\ state.outbox_epoch["A"] = 0 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				6: `state.outbox_state["A"] = "ACKED" /\ QueueLenIs(0) /\ state.merge_active`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "Deliver", `(state.outbox_epoch[req_head] = state.merge_epoch)`, `TRUE`, 5)
			},
			mutateWant:  issue184Stale,
			mutateTrace: []string{"StartMerge", "MergeFinishA", "ResetMergeHost", "StartMerge", "DeliverA"},
		},
		{
			name:    "stale_merge_source_under_same_host_epoch",
			actions: []string{"StartMerge", "MergeFinishA", "MergeFinishB", "DeliverA", "AckA", "AdvanceMergeSource", "StartMerge", "DeliverB", "AckB"},
			checks: map[int]string{
				3: `state.outbox_state["A"] = "PENDING" /\ state.outbox_state["B"] = "PENDING" /\ state.outbox_epoch["A"] = 0 /\ state.outbox_epoch["B"] = 0 /\ state.outbox_source_epoch["A"] = 0 /\ state.outbox_source_epoch["B"] = 0 /\ QueueHeadIs("A") /\ QueueLenIs(2) /\ QueueHas("B")`,
				4: `state.outbox_state["A"] = "DELIVERED" /\ state.rework_state = "A_PENDING" /\ state.rework_count = 1 /\ ~state.merge_active /\ QueueHeadIs("A") /\ QueueLenIs(2)`,
				5: `state.outbox_state["A"] = "ACKED" /\ QueueHeadIs("B") /\ QueueLenIs(1)`,
				6: `state.merge_source_epoch = 1 /\ state.rework_state = "A_ADVANCED" /\ state.outbox_source_epoch["B"] = 0 /\ state.ticket_source_epoch = 0 /\ state.ticket_epoch = state.merge_epoch /\ QueueHeadIs("B") /\ QueueLenIs(1)`,
				7: `state.merge_active /\ state.ticket_source_epoch = 1 /\ state.merge_source_epoch = 1 /\ state.outbox_source_epoch["B"] = 0 /\ QueueHeadIs("B") /\ QueueLenIs(1)`,
				8: `state.outbox_state["B"] = "DELIVERED" /\ ~state.merge_applied_stale /\ state.merge_active /\ state.rework_count = 1 /\ state.outbox_source_epoch["B"] = 0 /\ QueueHeadIs("B") /\ QueueLenIs(1)`,
				9: `state.outbox_state["B"] = "ACKED" /\ QueueLenIs(0)`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "Deliver", `(state.outbox_source_epoch[req_head] = state.merge_source_epoch)`, `TRUE`, 5)
			},
			mutateWant:  issue184Stale,
			mutateTrace: []string{"StartMerge", "MergeFinishA", "MergeFinishB", "DeliverA", "AckA", "AdvanceMergeSource", "StartMerge", "DeliverB"},
		},
		{
			name:    "rework_replay_before_source_advance",
			actions: []string{"StartMerge", "MergeFinishA", "DeliverA", "LoseAckA", "DeliverA", "AckA", "AdvanceMergeSource"},
			checks: map[int]string{
				3: `state.outbox_state["A"] = "DELIVERED" /\ state.rework_state = "A_PENDING" /\ state.rework_count = 1 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				4: `state.outbox_state["A"] = "PENDING" /\ state.rework_count = 1 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				5: `state.outbox_state["A"] = "DELIVERED" /\ state.rework_state = "A_PENDING" /\ state.rework_count = 1 /\ state.outbox_deliveries["A"] = 2 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				6: `state.outbox_state["A"] = "ACKED" /\ QueueLenIs(0)`,
				7: `state.merge_source_epoch = 1 /\ state.rework_state = "A_ADVANCED" /\ state.rework_count = 1 /\ QueueLenIs(0)`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "Deliver", `((req_head = "A") /\ (state.rework_state = "NONE"))`, `(req_head = "A")`, 4)
			},
			mutateWant:  issue184Rework,
			mutateTrace: []string{"StartMerge", "MergeFinishA", "DeliverA", "LoseAckA", "DeliverA"},
		},
		{
			name:    "rework_replay_after_source_advance",
			actions: []string{"StartMerge", "MergeFinishA", "DeliverA", "LoseAckA", "AdvanceMergeSource", "DeliverA", "AckA"},
			checks: map[int]string{
				5: `state.merge_source_epoch = 1 /\ state.rework_state = "A_ADVANCED" /\ state.rework_count = 1 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				6: `state.outbox_state["A"] = "DELIVERED" /\ ~state.merge_applied_stale /\ state.rework_state = "A_ADVANCED" /\ state.rework_count = 1 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				7: `state.outbox_state["A"] = "ACKED" /\ QueueLenIs(0)`,
			},
		},
		{
			name:    "outbox_preserved_across_lost_ack_pause_resume",
			actions: []string{"StartMerge", "MergeFinishA", "DeliverA", "LoseAckA", "PauseCooperative", "QueueResume", "ReconcilePause", "ConsumeResumeWake", "DeliverA", "AckA"},
			checks: map[int]string{
				4:  `state.outbox_state["A"] = "PENDING" /\ state.outbox_accepted["A"] /\ state.rework_count = 1 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				7:  `state.run_status = "PAUSED" /\ state.resume_queued /\ state.resume_wake /\ state.outbox_state["A"] = "PENDING" /\ state.outbox_accepted["A"] /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				8:  `state.run_status = "RUNNING" /\ state.outbox_state["A"] = "PENDING" /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				9:  `state.outbox_state["A"] = "DELIVERED" /\ state.rework_count = 1 /\ state.outbox_deliveries["A"] = 2 /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				10: `state.outbox_state["A"] = "ACKED" /\ QueueLenIs(0)`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "ReconcilePause", `!.git_pending = ClampMaxGitPending(0)`,
					`!.git_pending = ClampMaxGitPending(0), !.outbox_state = [state.outbox_state EXCEPT !["A"] = "NONE"]`, 1)
			},
			mutateWant:  issue184Outbox,
			mutateTrace: []string{"StartMerge", "MergeFinishA", "DeliverA", "LoseAckA", "PauseCooperative", "QueueResume", "ReconcilePause"},
		},
		{
			name:    "duplicate_ack_keeps_other_head_pending",
			actions: []string{"StartMerge", "MergeFinishA", "MergeFinishB", "DeliverA", "AckA", "DuplicateAckA", "DeliverB", "AckB"},
			checks: map[int]string{
				3: `state.outbox_state["A"] = "PENDING" /\ state.outbox_state["B"] = "PENDING" /\ QueueHeadIs("A") /\ QueueLenIs(2) /\ QueueHas("B")`,
				5: `state.outbox_state["A"] = "ACKED" /\ state.outbox_state["B"] = "PENDING" /\ QueueHeadIs("B") /\ QueueLenIs(1)`,
				6: `state.outbox_state["A"] = "ACKED" /\ state.outbox_state["B"] = "PENDING" /\ QueueHeadIs("B") /\ QueueLenIs(1)`,
				7: `state.outbox_state["A"] = "ACKED" /\ state.outbox_state["B"] = "DELIVERED" /\ QueueHeadIs("B") /\ QueueLenIs(1)`,
				8: `state.outbox_state["A"] = "ACKED" /\ state.outbox_state["B"] = "ACKED" /\ QueueLenIs(0)`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "DuplicateAck", `state' = CanonicalizeState(state, probes, reminders)`,
					`state' = CanonicalizeState([state EXCEPT !.outbox_state = [state.outbox_state EXCEPT !["B"] = "NONE"]], probes, reminders)`, 1)
			},
			mutateWant:  issue184Outbox,
			mutateTrace: []string{"StartMerge", "MergeFinishA", "MergeFinishB", "DeliverA", "AckA", "DuplicateAckA"},
		},
		{
			name:    "outbox_sender_queue_preserved_across_pause_resume",
			actions: []string{"StartMerge", "MergeFinishA", "MergeFinishB", "PauseCooperative", "QueueResume", "DeliverA", "LoseAckA", "ReconcilePause", "ConsumeResumeWake", "DeliverA", "AckA", "DuplicateAckA", "DeliverB", "AckB"},
			checks: map[int]string{
				3:  `state.outbox_state["A"] = "PENDING" /\ state.outbox_state["B"] = "PENDING" /\ QueueHeadIs("A") /\ QueueLenIs(2) /\ QueueHas("B")`,
				6:  `state.run_status = "PAUSING" /\ state.resume_queued /\ state.outbox_state["A"] = "DELIVERED" /\ ~state.merge_active /\ QueueHeadIs("A") /\ QueueLenIs(2) /\ QueueHas("B")`,
				7:  `state.outbox_state["A"] = "PENDING" /\ state.rework_count = 1 /\ QueueHeadIs("A") /\ QueueLenIs(2) /\ QueueHas("B")`,
				8:  `state.run_status = "PAUSED" /\ state.resume_queued /\ state.resume_wake /\ state.outbox_state["A"] = "PENDING" /\ QueueHeadIs("A") /\ QueueLenIs(2) /\ QueueHas("B")`,
				9:  `state.run_status = "RUNNING" /\ state.outbox_state["A"] = "PENDING" /\ QueueHeadIs("A") /\ QueueLenIs(2) /\ QueueHas("B")`,
				10: `state.outbox_state["A"] = "DELIVERED" /\ state.rework_count = 1 /\ state.outbox_deliveries["A"] = 2 /\ QueueHeadIs("A") /\ QueueLenIs(2) /\ QueueHas("B")`,
				11: `state.outbox_state["A"] = "ACKED" /\ state.outbox_state["B"] = "PENDING" /\ QueueHeadIs("B") /\ QueueLenIs(1)`,
				12: `state.outbox_state["A"] = "ACKED" /\ state.outbox_state["B"] = "PENDING" /\ QueueHeadIs("B") /\ QueueLenIs(1)`,
				13: `state.outbox_state["B"] = "DELIVERED" /\ QueueHeadIs("B") /\ QueueLenIs(1)`,
				14: `state.outbox_state["B"] = "ACKED" /\ QueueLenIs(0)`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "ReconcilePause", `!.git_pending = ClampMaxGitPending(0)`,
					`!.git_pending = ClampMaxGitPending(0), !.sender_queue = Tail(state.sender_queue)`, 1)
			},
			mutateWant:  issue184Outbox,
			mutateTrace: []string{"StartMerge", "MergeFinishA", "MergeFinishB", "PauseCooperative", "QueueResume", "DeliverA", "LoseAckA", "ReconcilePause"},
		},
		{
			name:    "outbox_delivery_cannot_retire_unacked_head",
			actions: []string{"StartMerge", "MergeFinishA", "MergeFinishB", "PauseCooperative", "QueueResume", "DeliverA", "LoseAckA", "ReconcilePause", "ConsumeResumeWake", "DeliverA", "AckA", "DuplicateAckA", "DeliverB", "AckB"},
			checks: map[int]string{
				3:  `state.outbox_state["A"] = "PENDING" /\ state.outbox_state["B"] = "PENDING" /\ QueueHeadIs("A") /\ QueueLenIs(2) /\ QueueHas("B")`,
				6:  `state.outbox_state["A"] = "DELIVERED" /\ state.rework_count = 1 /\ QueueHeadIs("A") /\ QueueLenIs(2) /\ QueueHas("B")`,
				7:  `state.outbox_state["A"] = "PENDING" /\ QueueHeadIs("A") /\ QueueLenIs(2) /\ QueueHas("B")`,
				8:  `state.run_status = "PAUSED" /\ state.outbox_state["A"] = "PENDING" /\ QueueHeadIs("A") /\ QueueLenIs(2) /\ QueueHas("B")`,
				10: `state.outbox_state["A"] = "DELIVERED" /\ state.rework_count = 1 /\ QueueHeadIs("A") /\ QueueLenIs(2) /\ QueueHas("B")`,
				11: `state.outbox_state["A"] = "ACKED" /\ state.outbox_state["B"] = "PENDING" /\ QueueHeadIs("B") /\ QueueLenIs(1)`,
				12: `state.outbox_state["A"] = "ACKED" /\ state.outbox_state["B"] = "PENDING" /\ QueueHeadIs("B") /\ QueueLenIs(1)`,
				14: `state.outbox_state["B"] = "ACKED" /\ QueueLenIs(0)`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "Deliver", `!.outbox_state = [state.outbox_state EXCEPT ![req_head] = "DELIVERED"]`,
					`!.outbox_state = [state.outbox_state EXCEPT ![req_head] = "DELIVERED"], !.sender_queue = Tail(state.sender_queue)`, 5)
			},
			mutateWant:  issue184Outbox,
			mutateTrace: []string{"StartMerge", "MergeFinishA", "MergeFinishB", "PauseCooperative", "QueueResume", "DeliverA"},
		},
		{
			name:    "immediate_pause_revokes_git",
			actions: immediateActions,
			checks:  immediateChecks,
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "ForceSettlePause", `!.git_pending = ClampMaxGitPending(0)`, `!.git_pending = state.git_pending`, 1)
			},
			mutateWant:  issue184Stale,
			mutateTrace: immediateActions[:8],
		},
		{
			name:    "immediate_pause_fences_merge_delivery",
			actions: immediateActions,
			checks:  immediateChecks,
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "Deliver", `~(state.force_paused)`, `TRUE`, 5)
			},
			mutateWant:  issue184Stale,
			mutateTrace: immediateActions[:9],
		},
		{
			name:    "grace_expiry_revokes_git",
			actions: graceActions,
			checks:  graceChecks,
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "ForceSettlePause", `!.git_pending = ClampMaxGitPending(0)`, `!.git_pending = state.git_pending`, 1)
			},
			mutateWant:  issue184Stale,
			mutateTrace: graceActions[:9],
		},
		{
			name:    "grace_expiry_fences_merge_delivery",
			actions: graceActions,
			checks:  graceChecks,
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "Deliver", `~(state.force_paused)`, `TRUE`, 5)
			},
			mutateWant:  issue184Stale,
			mutateTrace: graceActions[:10],
		},
		{
			name:    "dropped_cooperative_resume_wake",
			actions: []string{"StartMerge", "MergeFinishA", "DeliverA", "PauseCooperative", "QueueResume", "ReconcilePause"},
			checks: map[int]string{
				6: `state.run_status = "PAUSED" /\ state.resume_queued /\ state.resume_wake`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "ReconcilePause", `!.resume_wake = state.resume_queued`, `!.resume_wake = FALSE`, 1)
			},
			mutateWant: issue184Wake,
		},
		{
			name:    "dropped_forced_resume_wake",
			actions: []string{"StartMerge", "MergeFinishA", "PauseImmediate", "QueueResume", "ForceSettlePause"},
			checks: map[int]string{
				5: `state.run_status = "PAUSED" /\ state.resume_queued /\ state.resume_wake`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "ForceSettlePause", `!.resume_wake = state.resume_queued`, `!.resume_wake = FALSE`, 1)
			},
			mutateWant: issue184Wake,
		},
		{
			name:    "ack_preserves_resume_wake_before_consume",
			actions: []string{"StartMerge", "MergeFinishA", "DeliverA", "PauseCooperative", "QueueResume", "ReconcilePause", "AckA", "ConsumeResumeWake"},
			checks: map[int]string{
				6: `state.run_status = "PAUSED" /\ state.resume_queued /\ state.resume_wake /\ state.outbox_state["A"] = "DELIVERED" /\ QueueHeadIs("A") /\ QueueLenIs(1)`,
				7: `state.run_status = "PAUSED" /\ state.resume_queued /\ state.resume_wake /\ state.outbox_state["A"] = "ACKED" /\ QueueLenIs(0)`,
				8: `state.run_status = "RUNNING" /\ state.resumed /\ ~state.resume_queued /\ ~state.resume_wake`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "Ack", `!.sender_queue = Tail(state.sender_queue)`,
					`!.resume_wake = FALSE, !.sender_queue = Tail(state.sender_queue)`, 1)
			},
			mutateWant:  issue184Wake,
			mutateTrace: []string{"StartMerge", "MergeFinishA", "DeliverA", "PauseCooperative", "QueueResume", "ReconcilePause", "AckA"},
		},
		{
			name:    "forced_pause_retains_rework_dedup",
			actions: []string{"StartMerge", "MergeFinishA", "DeliverA", "LoseAckA", "PauseImmediate", "QueueResume", "ForceSettlePause", "ConsumeResumeWake", "DeliverA", "AckA", "AdvanceMergeSource"},
			checks: map[int]string{
				3:  `state.rework_state = "A_PENDING" /\ state.rework_count = 1 /\ state.outbox_state["A"] = "DELIVERED"`,
				4:  `state.outbox_state["A"] = "PENDING"`,
				7:  `state.run_status = "PAUSED" /\ state.force_paused /\ state.resume_wake /\ state.rework_state = "A_PENDING" /\ state.rework_count = 1 /\ state.outbox_state["A"] = "PENDING"`,
				8:  `state.run_status = "RUNNING" /\ state.resumed /\ state.force_paused`,
				9:  `state.outbox_state["A"] = "DELIVERED" /\ ~state.merge_applied_stale /\ state.rework_state = "A_PENDING" /\ state.rework_count = 1`,
				10: `state.outbox_state["A"] = "ACKED"`,
				11: `state.merge_source_epoch = 1 /\ state.rework_state = "A_ADVANCED" /\ state.rework_count = 1`,
			},
			mutate: func(t *testing.T, model []byte) []byte {
				return issue184Mutate(t, model, "ForceSettlePause", `!.force_paused = TRUE`, `!.force_paused = TRUE, !.rework_state = "NONE"`, 1)
			},
			mutateWant:  issue184Rework,
			mutateTrace: []string{"StartMerge", "MergeFinishA", "DeliverA", "LoseAckA", "PauseImmediate", "QueueResume", "ForceSettlePause"},
		},
	}
}

func issue184Mutate(t *testing.T, model []byte, action, old, replacement string, want int) []byte {
	t.Helper()
	return mutateIssue165Action(t, model, action, func(body string) string {
		if got := strings.Count(body, old); got != want {
			t.Fatalf("%s: found %d copies of %q, want %d", action, got, old, want)
		}
		return strings.ReplaceAll(body, old, replacement)
	})
}

// Compose a test driver with the actual actions. An intentional reachability
// violation distinguishes a completed baseline schedule from an unreachable one.
func issue184Schedule(t *testing.T, model []byte, tc issue184Scenario) []byte {
	t.Helper()
	var operators strings.Builder
	operators.WriteString("VARIABLE step\nScenarioInit == Init /\\ step = 0\n\n")
	operators.WriteString(issue184ScenarioHelpers)
	for i, action := range tc.actions {
		fmt.Fprintf(&operators, "Scheduled%d%s == step = %d /\\ %s /\\ step' = %d\n", i+1, action, i, action, i+1)
	}
	operators.WriteString("\nScenarioNext ==\n")
	for i, action := range tc.actions {
		fmt.Fprintf(&operators, "  \\/ Scheduled%d%s\n", i+1, action)
	}
	operators.WriteString("\nScenarioChecks ==\n")
	for i := range tc.actions {
		if check := tc.checks[i+1]; check != "" {
			fmt.Fprintf(&operators, "  /\\ step = %d => (%s)\n", i+1, check)
		}
	}
	fmt.Fprintf(&operators, "\nScenarioNotReached == ~(step = %d /\\ ScenarioChecks)\n", len(tc.actions))
	return appendStage13Operator(t, model, operators.String())
}

func checkIssue184Scenario(t *testing.T, root string, model []byte, tc issue184Scenario) {
	t.Helper()
	cfg := "INIT ScenarioInit\nNEXT ScenarioNext\nCHECK_DEADLOCK FALSE\nINVARIANTS\n  TypeOK\n  " +
		issue184Stale + "\n  " + issue184Wake + "\n  " + issue184Outbox + "\n  " + issue184Rework + "\n"
	baselineCfg := []byte(cfg + "  ScenarioChecks\n  ScenarioNotReached\n")
	baseline := runStage13TLC(t, root, issue184Model, issue184Schedule(t, model, tc), baselineCfg)
	trace := assertStage13Violated(t, baseline, "Invariant ScenarioNotReached is violated")
	assertIssue184TraceOrder(t, trace, issue184ScheduledActions(tc.actions))
	if tc.mutate == nil {
		return
	}
	mutant := issue184Schedule(t, tc.mutate(t, model), tc)
	result := runStage13TLC(t, root, issue184Model, mutant, []byte(cfg))
	want := tc.mutateWant
	if want == "" {
		want = issue184Stale
	}
	trace = assertStage13Violated(t, result, "Invariant "+want+" is violated")
	failedAt := tc.mutateTrace
	if len(failedAt) == 0 {
		failedAt = tc.actions
	}
	assertIssue184TraceOrder(t, trace, issue184ScheduledActions(failedAt))
}

func issue184ScheduledActions(actions []string) []string {
	names := make([]string, 0, len(actions))
	for i, action := range actions {
		names = append(names, fmt.Sprintf("Scheduled%d%s", i+1, action))
	}
	return names
}

func renderIssue184Model(t *testing.T, source string) ([]byte, []byte) {
	t.Helper()
	ir, issues, err := specgen.Check(source)
	if err != nil || len(issues) != 0 {
		t.Fatalf("specgen.Check(%s): %v, %v", issue184Spec, err, issues)
	}
	if ir.Name != issue184Model {
		t.Fatalf("model name = %q, want %q", ir.Name, issue184Model)
	}
	model, cfg, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatal(err)
	}
	return model, cfg
}

func assertIssue184Obligations(t *testing.T, model, cfg []byte) {
	t.Helper()
	for _, property := range []string{issue184Pause, issue184Stale, issue184Wake, issue184Outbox, issue184Rework, issue184Resume} {
		if !strings.Contains(string(model), "\n"+property+" ==") || !strings.Contains(string(cfg), "\n  "+property+"\n") {
			t.Fatalf("%s must be defined and enabled", property)
		}
	}
	for _, action := range []string{"ReconcilePause", "ForceSettlePause", "ConsumeResumeWake"} {
		if !strings.Contains(string(model), "WF_vars("+action+")") {
			t.Fatalf("%s must be weakly fair", action)
		}
	}
	if !strings.Contains(string(model), `Heads == {"A", "B"}`) {
		t.Fatal("the model must distinguish bounded outbox heads A and B")
	}
	if !strings.Contains(string(model), "MessageSet == {}") {
		t.Fatal("the generic outbox/network channel must stay empty; state.sender_queue is the single authoritative sender queue")
	}
	if !strings.Contains(string(model), "sender_queue : Seq(Heads)") {
		t.Fatal("the model must carry an authoritative head-of-line sender queue")
	}
	if !strings.Contains(string(model), "DOMAIN state.sender_queue") {
		t.Fatal("Inv_PauseGitMergePreservesOutbox must range over the authoritative sender queue")
	}
	for _, action := range []string{
		"AdvanceGitEpoch", "AdvanceGitGeneration", "PlanFreshGit", "DeliverFreshGit", "OnGitTaskResult",
		"MergeFinish", "ResetMergeHost", "Deliver", "LoseAck", "Ack", "DuplicateAck", "AdvanceMergeSource",
		"PauseRun", "ExpireGrace", "ForceSettlePause",
	} {
		if !strings.Contains(string(model), "\n"+action+" ==\n") {
			t.Fatalf("model is missing required Issue #184 action %s", action)
		}
	}
}

func assertIssue184TraceOrder(t *testing.T, trace string, actions []string) {
	t.Helper()
	remaining := trace
	for _, action := range actions {
		_, rest, ok := strings.Cut(remaining, ": <"+action)
		if !ok {
			t.Fatalf("counterexample lacks ordered transition %s:\n%s", action, trace)
		}
		remaining = rest
	}
}

const issue184ScenarioHelpers = `PauseCooperative == PauseRun /\ state'.pause_mode = "COOPERATIVE"

PauseGrace == PauseRun /\ state'.pause_mode = "GRACE"

PauseImmediate == PauseRun /\ state'.pause_mode = "IMMEDIATE"

MergeFinishA == MergeFinish /\ state.outbox_state["A"] # "PENDING" /\ state'.outbox_state["A"] = "PENDING"

MergeFinishB == MergeFinish /\ state.outbox_state["B"] # "PENDING" /\ state'.outbox_state["B"] = "PENDING"

DeliverA == Deliver /\ state.outbox_state["A"] = "PENDING" /\ state'.outbox_state["A"] = "DELIVERED"

DeliverB == Deliver /\ state.outbox_state["B"] = "PENDING" /\ state'.outbox_state["B"] = "DELIVERED"

LoseAckA == LoseAck /\ state.outbox_state["A"] = "DELIVERED" /\ state'.outbox_state["A"] = "PENDING"

AckA == Ack /\ state.outbox_state["A"] = "DELIVERED" /\ state'.outbox_state["A"] = "ACKED"

AckB == Ack /\ state.outbox_state["B"] = "DELIVERED" /\ state'.outbox_state["B"] = "ACKED"

DuplicateAckA == DuplicateAck /\ state.outbox_state["A"] = "ACKED"

QueueHeadIs(h) == \E i \in DOMAIN state.sender_queue : i = 1 /\ state.sender_queue[i] = h

QueueHas(h) == \E i \in DOMAIN state.sender_queue : state.sender_queue[i] = h

QueueLenIs(n) == Len(state.sender_queue) = n

`

// The fixture mirrors the generated control projection without the message
// queue variables so the mutation harness stays fast. It retains the same
// head-keyed outbox, Git supersession, merge-source, and forced-pause actions.
const issue184FixtureTLA = `---- MODULE RunPauseGitMerge ----
EXTENDS Naturals, Sequences, FiniteSets

Heads == {"A", "B"}
Modes == {"COOPERATIVE", "GRACE", "IMMEDIATE"}

MaxOutbox == 2
MaxCapturedGitEpoch == 1
MaxCapturedGitGeneration == 1
MaxGeneration == 1
MaxGitDelivery == 2
MaxGitEpoch == 1
MaxGitPending == 2
MaxGitPublished == 2
MaxMergeEpoch == 1
MaxMergeSourceEpoch == 2
MaxOutboxDeliveries == 2
MaxOutboxEpoch == 1
MaxOutboxSourceEpoch == 2
MaxReworkCount == 2
MaxSenderQueue == 2
MaxTicketEpoch == 1
MaxTicketSourceEpoch == 1

ClampMaxCapturedGitEpoch(v) == IF v <= MaxCapturedGitEpoch THEN v ELSE MaxCapturedGitEpoch
ClampMaxCapturedGitGeneration(v) == IF v <= MaxCapturedGitGeneration THEN v ELSE MaxCapturedGitGeneration
ClampMaxGeneration(v) == IF v <= MaxGeneration THEN v ELSE MaxGeneration
ClampMaxGitDelivery(v) == IF v <= MaxGitDelivery THEN v ELSE MaxGitDelivery
ClampMaxGitEpoch(v) == IF v <= MaxGitEpoch THEN v ELSE MaxGitEpoch
ClampMaxGitPending(v) == IF v <= MaxGitPending THEN v ELSE MaxGitPending
ClampMaxGitPublished(v) == IF v <= MaxGitPublished THEN v ELSE MaxGitPublished
ClampMaxMergeEpoch(v) == IF v <= MaxMergeEpoch THEN v ELSE MaxMergeEpoch
ClampMaxMergeSourceEpoch(v) == IF v <= MaxMergeSourceEpoch THEN v ELSE MaxMergeSourceEpoch
ClampMaxOutboxDeliveries(v) == IF v <= MaxOutboxDeliveries THEN v ELSE MaxOutboxDeliveries
ClampMaxOutboxEpoch(v) == IF v <= MaxOutboxEpoch THEN v ELSE MaxOutboxEpoch
ClampMaxOutboxSourceEpoch(v) == IF v <= MaxOutboxSourceEpoch THEN v ELSE MaxOutboxSourceEpoch
ClampMaxReworkCount(v) == IF v <= MaxReworkCount THEN v ELSE MaxReworkCount
ClampMaxTicketEpoch(v) == IF v <= MaxTicketEpoch THEN v ELSE MaxTicketEpoch
ClampMaxTicketSourceEpoch(v) == IF v <= MaxTicketSourceEpoch THEN v ELSE MaxTicketSourceEpoch

MessageSet == {}

ReminderSet == [name : {"run-pause-reconcile", "run-resume-wake"}, epoch : 0..MaxCapturedGitEpoch]

VARIABLES state, outbox, network, reminders, probes

vars == <<state, outbox, network, reminders, probes>>

StateSet == [run_status : {"RUNNING", "PAUSING", "PAUSED"}, resumed : BOOLEAN, node_active : BOOLEAN, pause_mode : {"NONE", "COOPERATIVE", "GRACE", "IMMEDIATE"}, git_epoch : 0..MaxGitEpoch, generation : 0..MaxGeneration, git_pending : 0..MaxGitPending, git_delivery : 0..MaxGitDelivery, captured_git_epoch : 0..MaxCapturedGitEpoch, captured_git_generation : 0..MaxCapturedGitGeneration, git_published : 0..MaxGitPublished, git_published_stale : BOOLEAN, merge_epoch : 0..MaxMergeEpoch, merge_source_epoch : 0..MaxMergeSourceEpoch, merge_active : BOOLEAN, ticket_epoch : 0..MaxTicketEpoch, ticket_source_epoch : 0..MaxTicketSourceEpoch, merge_applied_stale : BOOLEAN, force_paused : BOOLEAN, rework_state : {"NONE", "A_PENDING", "A_ADVANCED"}, rework_count : 0..MaxReworkCount, resume_queued : BOOLEAN, resume_wake : BOOLEAN, outbox_state : [Heads -> {"NONE", "PENDING", "DELIVERED", "ACKED"}], outbox_accepted : [Heads -> BOOLEAN], outbox_epoch : [Heads -> 0..MaxOutboxEpoch], outbox_source_epoch : [Heads -> 0..MaxOutboxSourceEpoch], outbox_deliveries : [Heads -> 0..MaxOutboxDeliveries], sender_queue : Seq(Heads)]

TypeOK ==
  /\ state \in StateSet
  /\ outbox \in Seq(MessageSet)
  /\ network \subseteq MessageSet
  /\ reminders \subseteq ReminderSet
  /\ probes = {}

Init ==
  /\ state = [run_status |-> "RUNNING", resumed |-> FALSE, node_active |-> FALSE, pause_mode |-> "NONE", git_epoch |-> 0, generation |-> 0, git_pending |-> 0, git_delivery |-> 0, captured_git_epoch |-> 0, captured_git_generation |-> 0, git_published |-> 0, git_published_stale |-> FALSE, merge_epoch |-> 0, merge_source_epoch |-> 0, merge_active |-> FALSE, ticket_epoch |-> 0, ticket_source_epoch |-> 0, merge_applied_stale |-> FALSE, force_paused |-> FALSE, rework_state |-> "NONE", rework_count |-> 0, resume_queued |-> FALSE, resume_wake |-> FALSE, outbox_state |-> [k \in Heads |-> "NONE"], outbox_accepted |-> [k \in Heads |-> FALSE], outbox_epoch |-> [k \in Heads |-> 0], outbox_source_epoch |-> [k \in Heads |-> 0], outbox_deliveries |-> [k \in Heads |-> 0], sender_queue |-> <<>>]
  /\ outbox = <<>>
  /\ network = {}
  /\ reminders = {}
  /\ probes = {}

CanonicalizeState(raw, nextProbes, nextReminders) ==
  raw

StartWork ==
  \/ /\ (state.run_status = "RUNNING")
     /\ ~(state.resumed)
     /\ ~(state.node_active)
     /\ state' = CanonicalizeState([state EXCEPT !.captured_git_epoch = ClampMaxCapturedGitEpoch(state.git_epoch), !.captured_git_generation = ClampMaxCapturedGitGeneration(state.generation), !.git_delivery = ClampMaxGitDelivery(1), !.git_pending = ClampMaxGitPending(1), !.git_published_stale = FALSE, !.node_active = TRUE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

AdvanceGitEpoch ==
  \/ /\ (state.git_epoch < 1)
     /\ ((state.git_pending # 0) \/ (state.git_delivery # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.git_epoch = ClampMaxGitEpoch((state.git_epoch + 1))], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

AdvanceGitGeneration ==
  \/ /\ (state.generation < 1)
     /\ ((state.git_pending # 0) \/ (state.git_delivery # 0))
     /\ state' = CanonicalizeState([state EXCEPT !.generation = ClampMaxGeneration((state.generation + 1))], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

PauseRun ==
  \/ \E req_mode \in Modes :
     /\ ((state.run_status = "RUNNING") \/ (((state.run_status = "PAUSING") /\ (req_mode = "IMMEDIATE"))))
     /\ ~(state.resumed)
     /\ state' = CanonicalizeState([state EXCEPT !.pause_mode = req_mode, !.run_status = "PAUSING"], probes, (reminders \cup {[name |-> "run-pause-reconcile", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-pause-reconcile", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ExpireGrace ==
  \/ /\ (state.run_status = "PAUSING")
     /\ (state.pause_mode = "GRACE")
     /\ state' = CanonicalizeState([state EXCEPT !.pause_mode = "IMMEDIATE"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

NodeHandIn ==
  \/ /\ (state.run_status = "PAUSING")
     /\ state.node_active
     /\ state' = CanonicalizeState([state EXCEPT !.node_active = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

QueueResume ==
  \/ /\ (state.run_status = "PAUSING")
     /\ ~(state.resume_queued)
     /\ state' = CanonicalizeState([state EXCEPT !.resume_queued = TRUE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ReconcilePause ==
  \/ \E req \in {r \in reminders : r.name = "run-pause-reconcile"} :
     /\ (state.run_status = "PAUSING")
     /\ ((state.pause_mode = "COOPERATIVE") \/ (state.pause_mode = "GRACE"))
     /\ (~(state.node_active) /\ ~(state.merge_active))
     /\ state' = CanonicalizeState([state EXCEPT !.git_pending = ClampMaxGitPending(0), !.pause_mode = "NONE", !.resume_wake = state.resume_queued, !.run_status = "PAUSED"], probes, (reminders \cup {[name |-> "run-resume-wake", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-resume-wake", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ForceSettlePause ==
  \/ \E req \in {r \in reminders : r.name = "run-pause-reconcile"} :
     /\ (state.run_status = "PAUSING")
     /\ (state.pause_mode = "IMMEDIATE")
     /\ state' = CanonicalizeState([state EXCEPT !.force_paused = TRUE, !.git_pending = ClampMaxGitPending(0), !.merge_active = FALSE, !.merge_applied_stale = FALSE, !.node_active = FALSE, !.pause_mode = "NONE", !.resume_wake = state.resume_queued, !.run_status = "PAUSED"], probes, (reminders \cup {[name |-> "run-resume-wake", epoch |-> 0]}))
     /\ probes' = probes
     /\ reminders' = (reminders \cup {[name |-> "run-resume-wake", epoch |-> 0]})
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ConsumeResumeWake ==
  \/ \E req \in {r \in reminders : r.name = "run-resume-wake"} :
     /\ (state.run_status = "PAUSED")
     /\ state.resume_queued
     /\ state.resume_wake
     /\ state' = CanonicalizeState([state EXCEPT !.resume_queued = FALSE, !.resume_wake = FALSE, !.resumed = TRUE, !.run_status = "RUNNING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

PlanFreshGit ==
  \/ /\ state.resumed
     /\ (state.git_pending = 0)
     /\ (state.git_published # 2)
     /\ state' = CanonicalizeState([state EXCEPT !.captured_git_epoch = ClampMaxCapturedGitEpoch(state.git_epoch), !.captured_git_generation = ClampMaxCapturedGitGeneration(state.generation), !.git_pending = ClampMaxGitPending(2)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

DeliverFreshGit ==
  \/ /\ (state.git_pending = 2)
     /\ (state.git_delivery = 0)
     /\ state' = CanonicalizeState([state EXCEPT !.git_delivery = ClampMaxGitDelivery(2)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

OnGitTaskResult ==
  \/ /\ (state.git_delivery # 0)
     /\ ((((state.run_status # "PAUSED") /\ (state.git_pending = state.git_delivery)) /\ (state.captured_git_epoch = state.git_epoch)) /\ (state.captured_git_generation = state.generation))
     /\ state' = CanonicalizeState([state EXCEPT !.git_delivery = ClampMaxGitDelivery(0), !.git_pending = ClampMaxGitPending(0), !.git_published = ClampMaxGitPublished(state.git_delivery), !.git_published_stale = (((((state.run_status = "PAUSED") \/ (state.git_pending # state.git_delivery)) \/ (state.captured_git_epoch # state.git_epoch)) \/ (state.captured_git_generation # state.generation)) \/ ((state.resumed /\ (state.git_delivery = 1))))], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.git_delivery # 0)
     /\ ~(((((state.run_status # "PAUSED") /\ (state.git_pending = state.git_delivery)) /\ (state.captured_git_epoch = state.git_epoch)) /\ (state.captured_git_generation = state.generation)))
     /\ (state.git_pending = state.git_delivery)
     /\ state' = CanonicalizeState([state EXCEPT !.git_delivery = ClampMaxGitDelivery(0), !.git_pending = ClampMaxGitPending(0), !.git_published_stale = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ /\ (state.git_delivery # 0)
     /\ ~(((((state.run_status # "PAUSED") /\ (state.git_pending = state.git_delivery)) /\ (state.captured_git_epoch = state.git_epoch)) /\ (state.captured_git_generation = state.generation)))
     /\ ~((state.git_pending = state.git_delivery))
     /\ state' = CanonicalizeState([state EXCEPT !.git_delivery = ClampMaxGitDelivery(0), !.git_published_stale = FALSE], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

StartMerge ==
  \/ /\ (state.run_status = "RUNNING")
     /\ ~(state.resumed)
     /\ ~(state.merge_active)
     /\ state' = CanonicalizeState([state EXCEPT !.force_paused = FALSE, !.merge_active = TRUE, !.merge_applied_stale = FALSE, !.ticket_epoch = ClampMaxTicketEpoch(state.merge_epoch), !.ticket_source_epoch = ClampMaxTicketSourceEpoch(state.merge_source_epoch)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

MergeFinish ==
  \/ \E req_head \in Heads :
     /\ state.merge_active
     /\ ((state.outbox_state[req_head] = "NONE") \/ (state.outbox_state[req_head] = "ACKED"))
     /\ Len(state.sender_queue) < MaxSenderQueue
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_accepted = [state.outbox_accepted EXCEPT ![req_head] = TRUE], !.outbox_deliveries = [state.outbox_deliveries EXCEPT ![req_head] = ClampMaxOutboxDeliveries(0)], !.outbox_epoch = [state.outbox_epoch EXCEPT ![req_head] = ClampMaxOutboxEpoch(state.ticket_epoch)], !.outbox_source_epoch = [state.outbox_source_epoch EXCEPT ![req_head] = ClampMaxOutboxSourceEpoch(state.ticket_source_epoch)], !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "PENDING"], !.sender_queue = Append(state.sender_queue, req_head)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

ResetMergeHost ==
  \/ /\ (state.run_status = "RUNNING")
     /\ state.merge_active
     /\ ~(state.force_paused)
     /\ (state.merge_epoch < 1)
     /\ ((state.outbox_state["A"] = "PENDING") \/ (state.outbox_state["B"] = "PENDING"))
     /\ state' = CanonicalizeState([state EXCEPT !.merge_active = FALSE, !.merge_applied_stale = FALSE, !.merge_epoch = ClampMaxMergeEpoch((state.merge_epoch + 1))], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Deliver ==
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "PENDING")
     /\ ((Len(state.sender_queue) > 0) /\ (Head(state.sender_queue) = req_head))
     /\ ((((state.outbox_epoch[req_head] = state.merge_epoch) /\ (state.outbox_source_epoch[req_head] = state.merge_source_epoch)) /\ ~(state.force_paused)) /\ (state.run_status # "PAUSED"))
     /\ ((req_head = "A") /\ (state.rework_state = "NONE"))
     /\ ((state.merge_active /\ (state.outbox_epoch[req_head] = state.ticket_epoch)) /\ (state.outbox_source_epoch[req_head] = state.ticket_source_epoch))
     /\ state' = CanonicalizeState([state EXCEPT !.merge_active = FALSE, !.merge_applied_stale = ((((state.outbox_epoch[req_head] # state.merge_epoch) \/ (state.outbox_source_epoch[req_head] # state.merge_source_epoch)) \/ state.force_paused) \/ (state.run_status = "PAUSED")), !.outbox_deliveries = [state.outbox_deliveries EXCEPT ![req_head] = ClampMaxOutboxDeliveries((state.outbox_deliveries[req_head] + 1))], !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "DELIVERED"], !.rework_count = ClampMaxReworkCount((state.rework_count + 1)), !.rework_state = "A_PENDING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "PENDING")
     /\ ((Len(state.sender_queue) > 0) /\ (Head(state.sender_queue) = req_head))
     /\ ((((state.outbox_epoch[req_head] = state.merge_epoch) /\ (state.outbox_source_epoch[req_head] = state.merge_source_epoch)) /\ ~(state.force_paused)) /\ (state.run_status # "PAUSED"))
     /\ ((req_head = "A") /\ (state.rework_state = "NONE"))
     /\ ~(((state.merge_active /\ (state.outbox_epoch[req_head] = state.ticket_epoch)) /\ (state.outbox_source_epoch[req_head] = state.ticket_source_epoch)))
     /\ state' = CanonicalizeState([state EXCEPT !.merge_applied_stale = ((((state.outbox_epoch[req_head] # state.merge_epoch) \/ (state.outbox_source_epoch[req_head] # state.merge_source_epoch)) \/ state.force_paused) \/ (state.run_status = "PAUSED")), !.outbox_deliveries = [state.outbox_deliveries EXCEPT ![req_head] = ClampMaxOutboxDeliveries((state.outbox_deliveries[req_head] + 1))], !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "DELIVERED"], !.rework_count = ClampMaxReworkCount((state.rework_count + 1)), !.rework_state = "A_PENDING"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "PENDING")
     /\ ((Len(state.sender_queue) > 0) /\ (Head(state.sender_queue) = req_head))
     /\ ((((state.outbox_epoch[req_head] = state.merge_epoch) /\ (state.outbox_source_epoch[req_head] = state.merge_source_epoch)) /\ ~(state.force_paused)) /\ (state.run_status # "PAUSED"))
     /\ ~(((req_head = "A") /\ (state.rework_state = "NONE")))
     /\ ((state.merge_active /\ (state.outbox_epoch[req_head] = state.ticket_epoch)) /\ (state.outbox_source_epoch[req_head] = state.ticket_source_epoch))
     /\ state' = CanonicalizeState([state EXCEPT !.merge_active = FALSE, !.merge_applied_stale = ((((state.outbox_epoch[req_head] # state.merge_epoch) \/ (state.outbox_source_epoch[req_head] # state.merge_source_epoch)) \/ state.force_paused) \/ (state.run_status = "PAUSED")), !.outbox_deliveries = [state.outbox_deliveries EXCEPT ![req_head] = ClampMaxOutboxDeliveries((state.outbox_deliveries[req_head] + 1))], !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "DELIVERED"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "PENDING")
     /\ ((Len(state.sender_queue) > 0) /\ (Head(state.sender_queue) = req_head))
     /\ ((((state.outbox_epoch[req_head] = state.merge_epoch) /\ (state.outbox_source_epoch[req_head] = state.merge_source_epoch)) /\ ~(state.force_paused)) /\ (state.run_status # "PAUSED"))
     /\ ~(((req_head = "A") /\ (state.rework_state = "NONE")))
     /\ ~(((state.merge_active /\ (state.outbox_epoch[req_head] = state.ticket_epoch)) /\ (state.outbox_source_epoch[req_head] = state.ticket_source_epoch)))
     /\ state' = CanonicalizeState([state EXCEPT !.merge_applied_stale = ((((state.outbox_epoch[req_head] # state.merge_epoch) \/ (state.outbox_source_epoch[req_head] # state.merge_source_epoch)) \/ state.force_paused) \/ (state.run_status = "PAUSED")), !.outbox_deliveries = [state.outbox_deliveries EXCEPT ![req_head] = ClampMaxOutboxDeliveries((state.outbox_deliveries[req_head] + 1))], !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "DELIVERED"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "PENDING")
     /\ ((Len(state.sender_queue) > 0) /\ (Head(state.sender_queue) = req_head))
     /\ ~(((((state.outbox_epoch[req_head] = state.merge_epoch) /\ (state.outbox_source_epoch[req_head] = state.merge_source_epoch)) /\ ~(state.force_paused)) /\ (state.run_status # "PAUSED")))
     /\ state' = CanonicalizeState([state EXCEPT !.merge_applied_stale = FALSE, !.outbox_deliveries = [state.outbox_deliveries EXCEPT ![req_head] = ClampMaxOutboxDeliveries((state.outbox_deliveries[req_head] + 1))], !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "DELIVERED"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

LoseAck ==
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "DELIVERED")
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "PENDING"]], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

Ack ==
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "DELIVERED")
     /\ ((Len(state.sender_queue) > 0) /\ (Head(state.sender_queue) = req_head))
     /\ state' = CanonicalizeState([state EXCEPT !.outbox_state = [state.outbox_state EXCEPT ![req_head] = "ACKED"], !.sender_queue = Tail(state.sender_queue)], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

DuplicateAck ==
  \/ \E req_head \in Heads :
     /\ (state.outbox_state[req_head] = "ACKED")
     /\ state' = CanonicalizeState(state, probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

AdvanceMergeSource ==
  \/ /\ (state.rework_state = "A_PENDING")
     /\ (state.merge_source_epoch < 2)
     /\ state' = CanonicalizeState([state EXCEPT !.merge_applied_stale = FALSE, !.merge_source_epoch = ClampMaxMergeSourceEpoch((state.merge_source_epoch + 1)), !.rework_state = "A_ADVANCED"], probes, reminders)
     /\ probes' = probes
     /\ reminders' = reminders
     /\ UNCHANGED outbox
     /\ UNCHANGED network

PublishHeadOutbox ==
  /\ Len(outbox) > 0
  /\ Head(outbox) \notin network
  /\ network' = network \cup {Head(outbox)}
  /\ UNCHANGED outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes

SettleNetworkMsg(m) ==
  /\ m \in network
  /\ network' = network \ {m}
  /\ \/ (Len(outbox) > 0 /\ Head(outbox) = m) /\ outbox' = Tail(outbox)
     \/ (Len(outbox) = 0 \/ Head(outbox) # m) /\ outbox' = outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes

RetryHeadOutbox ==
  /\ Len(outbox) > 0
  /\ Head(outbox) \in network
  /\ network' = {Head(outbox)}
  /\ UNCHANGED outbox
  /\ UNCHANGED state
  /\ UNCHANGED reminders
  /\ UNCHANGED probes

Next ==
  \/ StartWork
  \/ AdvanceGitEpoch
  \/ AdvanceGitGeneration
  \/ PauseRun
  \/ ExpireGrace
  \/ NodeHandIn
  \/ QueueResume
  \/ ReconcilePause
  \/ ForceSettlePause
  \/ ConsumeResumeWake
  \/ PlanFreshGit
  \/ DeliverFreshGit
  \/ OnGitTaskResult
  \/ StartMerge
  \/ MergeFinish
  \/ ResetMergeHost
  \/ Deliver
  \/ LoseAck
  \/ Ack
  \/ DuplicateAck
  \/ AdvanceMergeSource
  \/ PublishHeadOutbox
  \/ \E m \in network : SettleNetworkMsg(m)
  \/ RetryHeadOutbox


Spec == Init /\ [][Next]_vars /\ WF_vars(ReconcilePause) /\ WF_vars(ForceSettlePause) /\ WF_vars(ConsumeResumeWake)

Inv_PauseGitMergeRejectsStaleCallbacks == (~(state.git_published_stale) /\ ~(state.merge_applied_stale))

Inv_PauseGitMergePreservesResumeWake == ((((state.run_status = "PAUSED") /\ state.resume_queued)) => (state.resume_wake))

Inv_PauseGitMergePreservesOutbox == ((((((state.outbox_accepted["A"]) => ((state.outbox_state["A"] # "NONE"))) /\ ((state.outbox_accepted["B"]) => ((state.outbox_state["B"] # "NONE")))) /\ (((state.outbox_accepted["A"] /\ (state.outbox_state["A"] # "ACKED"))) => ((\E i \in DOMAIN state.sender_queue : state.sender_queue[i] = "A")))) /\ (((state.outbox_accepted["B"] /\ (state.outbox_state["B"] # "ACKED"))) => ((\E i \in DOMAIN state.sender_queue : state.sender_queue[i] = "B")))) /\ (\A qIdx1 \in DOMAIN state.sender_queue : ((state.outbox_state[state.sender_queue[qIdx1]] # "ACKED"))))

Inv_PauseGitMergeReworkDedup == (((((state.rework_count <= 1) /\ (((state.rework_state = "NONE")) => ((state.rework_count = 0)))) /\ (((state.rework_state # "NONE")) => ((state.rework_count >= 1)))) /\ (((state.rework_state = "A_PENDING")) => ((state.merge_source_epoch = 0)))) /\ (((state.rework_state = "A_ADVANCED")) => ((state.merge_source_epoch = 1))))

Live_PauseGitMergeNoStrandedPausing == []((([]((((state.run_status = "PAUSING") /\ ~(state.node_active)) /\ ~(state.merge_active)))) => (<>((state.run_status # "PAUSING")))))

Live_PauseGitMergeConsumesResumeWake == (((state.run_status = "PAUSED") /\ state.resume_queued)) ~> (state.resumed)

====
`

const issue184FixtureCFG = `SPECIFICATION Spec
CHECK_DEADLOCK FALSE
INVARIANTS
  TypeOK
  Inv_PauseGitMergeRejectsStaleCallbacks
  Inv_PauseGitMergePreservesResumeWake
  Inv_PauseGitMergePreservesOutbox
  Inv_PauseGitMergeReworkDedup
PROPERTIES
  Live_PauseGitMergeNoStrandedPausing
  Live_PauseGitMergeConsumesResumeWake
`
