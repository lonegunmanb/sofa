package run_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/merge"
	run "github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

const runEventsRoots = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}
`

// eventsSnapshot copies the raw published payloads so assertions never race a late publish.
func (p *fakeEventPublisher) eventsSnapshot() []any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]any(nil), p.events...)
}

// eventsOfKind returns every published payload whose `kind` field matches, in publish order.
func (p *fakeEventPublisher) eventsOfKind(kind string) []map[string]any {
	out := make([]map[string]any, 0, 4)
	for _, raw := range p.eventsSnapshot() {
		payload, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if got, _ := payload["kind"].(string); got == kind {
			out = append(out, payload)
		}
	}
	return out
}

func eventString(t *testing.T, payload map[string]any, key string) string {
	t.Helper()
	value, ok := payload[key]
	require.Truef(t, ok, "payload is missing %q: %v", key, payload)
	if s, isString := value.(string); isString {
		return s
	}
	return fmt.Sprintf("%v", value)
}

func eventInt(t *testing.T, payload map[string]any, key string) int {
	t.Helper()
	value, ok := payload[key]
	require.Truef(t, ok, "payload is missing %q: %v", key, payload)
	switch typed := value.(type) {
	case int:
		return typed
	case int64:
		return int(typed)
	case uint64:
		return int(typed)
	case float64:
		return int(typed)
	}
	t.Fatalf("payload field %q is not an integer: %v", key, value)
	return 0
}

// nodeStatusEventsFor narrows the node_status stream to one node address.
func (p *fakeEventPublisher) nodeStatusEventsFor(t *testing.T, addr string) []map[string]any {
	t.Helper()
	out := make([]map[string]any, 0, 4)
	for _, payload := range p.eventsOfKind("node_status") {
		if eventString(t, payload, "node_addr") == addr {
			out = append(out, payload)
		}
	}
	return out
}

func sortedAddrs(added []any) []string {
	out := make([]string, 0, len(added))
	for _, raw := range added {
		if payload, ok := raw.(map[string]any); ok {
			if addr, isString := payload["node_addr"].(string); isString {
				out = append(out, addr)
			}
			continue
		}
		out = append(out, fmt.Sprintf("%v", raw))
	}
	sort.Strings(out)
	return out
}

// runWithTimeout fails the test instead of hanging forever when a publish happens under the actor
// mutex: every scenario in this file must complete promptly.
func runWithTimeout(t *testing.T, budget time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(budget):
		t.Fatalf("scenario did not finish within %s: a publish is likely holding the actor mutex", budget)
	}
}

func startSingleWorkerRun(t *testing.T, runID string) *runHarness {
	t.Helper()
	h := newRunHarness(t, runID)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": runEventsRoots + `
worker "build" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Build"
}
`,
	})
	resp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusRunning, resp.Status)
	return h
}

// TestRunEvents_NodeStatusTransitionPublishesExactlyOnce covers the dispatch transition, the
// same-status dedupe and the repeated-ack dedupe on a single node.
func TestRunEvents_NodeStatusTransitionPublishesExactlyOnce(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := startSingleWorkerRun(t, "run-events-node-status")

		events := h.events.nodeStatusEventsFor(t, "worker.build")
		require.Len(t, events, 1, "the dispatch transition must publish exactly one node_status")
		first := events[0]
		assert.Equal(t, "RUNNING", eventString(t, first, "status"))
		assert.Equal(t, "QUEUED_SLOT", eventString(t, first, "prior_status"))
		assert.Equal(t, 1, eventInt(t, first, "epoch"))
		assert.Equal(t, "worker", eventString(t, first, "block_kind"))
		assert.Equal(t, h.runID, eventString(t, first, "run_id"))
		ts, err := time.Parse(time.RFC3339Nano, eventString(t, first, "ts"))
		require.NoError(t, err, "ts must be RFC3339Nano")
		assert.Equal(t, h.clock.Now().UTC(), ts.UTC())

		// A re-delivered RUNNING notice changes neither the status nor the error: no event.
		_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID:    h.runID,
			NodeAddr: "worker.build",
			Epoch:    1,
			Status:   node.StatusRunning,
		})
		require.NoError(t, err)
		assert.Len(t, h.events.nodeStatusEventsFor(t, "worker.build"), 1,
			"an unchanged status must not publish a second node_status")

		h.completeNode(t, "worker.build", git.WorkBranchName(h.runID, "worker.build"), shaW1, nil)
		events = h.events.nodeStatusEventsFor(t, "worker.build")
		require.Len(t, events, 2, "the terminal transition must publish exactly one node_status")
		assert.Equal(t, "SUCCEEDED", eventString(t, events[1], "status"))
		assert.Equal(t, "RUNNING", eventString(t, events[1], "prior_status"))

		// Replaying the same acked event is deduped by the ack fence: still no third event.
		_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID:    h.runID,
			NodeAddr: "worker.build",
			Epoch:    1,
			Status:   node.StatusSucceeded,
			Outcome: &runner.NodeOutcome{
				Status:     runner.StatusSucceeded,
				WorkBranch: git.WorkBranchName(h.runID, "worker.build"),
				CommitSHA:  shaW1,
			},
		})
		require.NoError(t, err)
		assert.Len(t, h.events.nodeStatusEventsFor(t, "worker.build"), 2,
			"a duplicate ack must not publish another node_status")
	})
}

// reentrantEventPublisher re-enters the actor through a read-only, lock-taking RPC from inside
// PublishEvent. A publish performed under the actor mutex would deadlock, which runWithTimeout
// reports as a failure instead of a hung suite.
type reentrantEventPublisher struct {
	mu     sync.Mutex
	actor  *run.RunActor
	events []any
}

func (p *reentrantEventPublisher) PublishEvent(ctx context.Context, _, _ string, data any) error {
	p.mu.Lock()
	p.events = append(p.events, data)
	p.mu.Unlock()
	if p.actor == nil {
		return nil
	}
	if _, err := p.actor.GetRunState(ctx, &run.GetRunStateReq{}); err != nil {
		return fmt.Errorf("re-entrant state read: %w", err)
	}
	if _, err := p.actor.ListDecisions(ctx, &run.ListDecisionsReq{}); err != nil {
		return fmt.Errorf("re-entrant decision read: %w", err)
	}
	return nil
}

func (p *reentrantEventPublisher) eventsOfKind(kind string) []map[string]any {
	p.mu.Lock()
	raw := append([]any(nil), p.events...)
	p.mu.Unlock()
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		payload, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if got, _ := payload["kind"].(string); got == kind {
			out = append(out, payload)
		}
	}
	return out
}

// TestRunEvents_PublishesOutsideTheActorMutex drives both Reconcile transitions (queued->running
// and running->failed) with a publisher that re-enters the actor read-only.
func TestRunEvents_PublishesOutsideTheActorMutex(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 60*time.Second, func() {
		h := newRunHarness(t, "run-events-unlocked")
		pub := &reentrantEventPublisher{}
		actor := newRunActorWithPublisher(t, h, pub)
		pub.actor = actor

		meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
			"main.sofa.hcl": runEventsRoots + `
worker "build" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Build"
}
`,
		})
		resp, err := actor.StartRun(h.ctx, &run.StartRunReq{
			RunID:       h.runID,
			PlanBlobKey: meta.Key,
			PlanSHA256:  meta.SHA256,
		})
		require.NoError(t, err)
		require.Equal(t, run.RunStatusRunning, resp.Status)

		queuedToRunning := pub.eventsOfKind("node_status")
		require.Len(t, queuedToRunning, 1)
		assert.Equal(t, "RUNNING", eventString(t, queuedToRunning[0], "status"))
		assert.Equal(t, "QUEUED_SLOT", eventString(t, queuedToRunning[0], "prior_status"))

		_, err = actor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID:        h.runID,
			NodeAddr:     "worker.build",
			Epoch:        1,
			Status:       node.StatusFailed,
			ErrorMessage: "build exploded",
		})
		require.NoError(t, err)

		events := pub.eventsOfKind("node_status")
		require.Len(t, events, 2, "the running->failed transition must publish exactly one event")
		assert.Equal(t, "FAILED", eventString(t, events[1], "status"))
		assert.Equal(t, "RUNNING", eventString(t, events[1], "prior_status"))
		assert.Equal(t, "build exploded", eventString(t, events[1], "error"))
	})
}

// TestRunEvents_ErrorOnlyTransitionPublishesNodeStatus pins the dedupe rule to BOTH dimensions: a
// transition that keeps its status but changes its failure text is new information, so the frame
// must still be published. Suppressing it would leave the dashboard showing a stale error.
func TestRunEvents_ErrorOnlyTransitionPublishesNodeStatus(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := startSingleWorkerRun(t, "run-events-error-only")

		_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID:        h.runID,
			NodeAddr:     "worker.build",
			Epoch:        1,
			Status:       node.StatusFailed,
			ErrorMessage: "first failure",
		})
		require.NoError(t, err)
		events := h.events.nodeStatusEventsFor(t, "worker.build")
		require.Len(t, events, 2, "the running->failed transition must publish one node_status")
		assert.Equal(t, "first failure", eventString(t, events[1], "error"))

		// Same status, new failure text: an error-only transition.
		_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID:        h.runID,
			NodeAddr:     "worker.build",
			Epoch:        2,
			Status:       node.StatusFailed,
			ErrorMessage: "second failure",
		})
		require.NoError(t, err)

		events = h.events.nodeStatusEventsFor(t, "worker.build")
		require.Len(t, events, 3, "an error-only transition must publish a node_status")
		last := events[2]
		assert.Equal(t, "FAILED", eventString(t, last, "status"))
		assert.Equal(t, "FAILED", eventString(t, last, "prior_status"))
		assert.Equal(t, "second failure", eventString(t, last, "error"))

		// Repeating the exact same status and error is the real no-op: still three events.
		_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID:        h.runID,
			NodeAddr:     "worker.build",
			Epoch:        3,
			Status:       node.StatusFailed,
			ErrorMessage: "second failure",
		})
		require.NoError(t, err)
		assert.Len(t, h.events.nodeStatusEventsFor(t, "worker.build"), 3,
			"an unchanged status AND unchanged error must not publish")
	})
}

// TestRunEvents_DynamicWorkerExpansionPublishesTopologyOnce proves the expansion publishes exactly
// one topology_changed carrying every expanded instance address.
func TestRunEvents_DynamicWorkerExpansionPublishesTopologyOnce(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := newRunHarness(t, "run-events-topology")
		meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
			"main.sofa.hcl": runEventsRoots + `
dynamic_worker "tasks" {
  workers = [
    for item_key in toset(["a", "b"]) : {
      name          = item_key
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "Do ${item_key}"
    }
  ]
}

merge "integrate" {
  upstream    = source.project
  sources     = dynamic_worker.tasks
  max_reworks = 2
}
`,
		})
		resp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
			RunID:       h.runID,
			PlanBlobKey: meta.Key,
			PlanSHA256:  meta.SHA256,
		})
		require.NoError(t, err)
		require.Equal(t, run.RunStatusRunning, resp.Status)

		// A second planning pass must not re-announce the already expanded topology.
		_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "rerun"})
		require.NoError(t, err)

		topology := h.events.eventsOfKind("topology_changed")
		require.Len(t, topology, 1, "dynamic_worker expansion must publish exactly one topology_changed")
		payload := topology[0]
		assert.Equal(t, "dynamic_worker_expanded", eventString(t, payload, "reason"))
		assert.Equal(t, h.runID, eventString(t, payload, "run_id"))
		assert.GreaterOrEqual(t, eventInt(t, payload, "epoch"), 0)

		added, ok := payload["added"].([]any)
		require.True(t, ok, "added must be a list: %v", payload)
		assert.Equal(t, []string{"dynamic_worker.tasks[a]", "dynamic_worker.tasks[b]"}, sortedAddrs(added))
		for _, raw := range added {
			item := raw.(map[string]any)
			assert.Equal(t, "worker", eventString(t, item, "kind"))
			assert.Equal(t, "dynamic_worker.tasks", eventString(t, item, "parent"))
		}
	})
}

// TestTopologyChangedReasonsMatchTheDeclaredContract pins the closed reason set the actor can emit to
// the active wire contract, so a new expansion can never ship an undeclared frame shape.
func TestTopologyChangedReasonsMatchTheDeclaredContract(t *testing.T) {
	t.Parallel()
	// Keep in sync with the topologyReason* constants in run_actor.go.
	emitted := []string{
		"dynamic_worker_expanded",
		"merge_candidate_enqueued",
		"merge_candidate_result",
		"node_event",
		"serialized_worker_expanded",
	}
	path := filepath.Join(
		"..", "..", "..", "specs", "adhoc-issue-17-dag-webui-parity", "contracts", "ws-run-events.md",
	)
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "the active wire contract must be readable from the package dir")

	assert.Equal(t, emitted, declaredTopologyReasons(t, string(raw)),
		"every emitted topology reason must be declared, with no stale reason left in the contract")
}

// declaredTopologyReasons reads the first column of the contract's "Declared reasons" table.
func declaredTopologyReasons(t *testing.T, doc string) []string {
	t.Helper()
	idx := strings.Index(doc, "Declared reasons")
	require.GreaterOrEqual(t, idx, 0, "the contract must document its declared reasons")

	var reasons []string
	for _, line := range strings.Split(doc[idx:], "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "| `") {
			cell := strings.Trim(strings.TrimSpace(strings.Split(strings.TrimPrefix(line, "|"), "|")[0]), "`")
			if cell != "reason" {
				reasons = append(reasons, cell)
			}
			continue
		}
		if len(reasons) > 0 {
			break // the declared-reasons table is contiguous
		}
	}
	sort.Strings(reasons)
	return reasons
}

// TestRunEvents_SerializedWorkerExpansionPublishesDeclaredReason pins the fourth topology reason:
// a serialized_worker slice really does add graph nodes, so it announces its own declared reason
// instead of borrowing the dynamic_worker label.
func TestRunEvents_SerializedWorkerExpansionPublishesDeclaredReason(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := newRunHarness(t, "run-events-serialized")
		meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
			"main.sofa.hcl": runEventsRoots + `
serialized_worker "chain" {
  upstream = source.project

  workers = [
    for slice in ["slice-0", "slice-1"] : {
      name          = slice
      model         = "gpt-5"
      system_prompt = "Do ${slice}"
    }
  ]
}
`,
		})
		resp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
			RunID:       h.runID,
			PlanBlobKey: meta.Key,
			PlanSHA256:  meta.SHA256,
		})
		require.NoError(t, err)
		require.Equal(t, run.RunStatusRunning, resp.Status)

		// The latched expansion must not re-announce on a later planning pass.
		_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "rerun"})
		require.NoError(t, err)

		topology := h.events.eventsOfKind("topology_changed")
		require.Len(t, topology, 1, "serialized expansion must publish exactly one topology_changed")
		payload := topology[0]
		assert.Equal(t, "serialized_worker_expanded", eventString(t, payload, "reason"))
		assert.Equal(t, h.runID, eventString(t, payload, "run_id"))

		added, ok := payload["added"].([]any)
		require.True(t, ok, "added must be a list: %v", payload)
		assert.Equal(t,
			[]string{"serialized_worker.chain[slice-0]", "serialized_worker.chain[slice-1]"},
			sortedAddrs(added))
		for _, raw := range added {
			item := raw.(map[string]any)
			assert.Equal(t, "worker", eventString(t, item, "kind"))
			assert.Equal(t, "serialized_worker.chain", eventString(t, item, "parent"))
		}
	})
}

// TestRunEvents_MergeCandidateResultPublishesNodeStatus proves the merge host announces its own
// terminal transition when the candidate result settles it.
func TestRunEvents_MergeCandidateResultPublishesNodeStatus(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := newRunHarness(t, "run-events-merge")
		meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
			"main.sofa.hcl": runEventsRoots + `
worker "base" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Base"
}

worker "feature" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Feature"
}

merge "integrate" {
  upstream    = worker.base
  sources     = [worker.feature]
  max_reworks = 2
}
`,
		})
		resp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
			RunID:       h.runID,
			PlanBlobKey: meta.Key,
			PlanSHA256:  meta.SHA256,
		})
		require.NoError(t, err)
		require.Equal(t, run.RunStatusRunning, resp.Status)

		h.completeNode(t, "worker.base", git.WorkBranchName(h.runID, "worker.base"), shaW1, nil)
		h.completeNode(t, "worker.feature", git.WorkBranchName(h.runID, "worker.feature"), shaW2, nil)
		h.pumpReconcile(t)

		mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
		_, err = h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
			RunID:          h.runID,
			MergeNodeAddr:  "merge.integrate",
			MergeEpoch:     1,
			SourceNodeAddr: "worker.feature",
			SourceEpoch:    1,
			TargetBranch:   mergeBranch,
			Result: runner.MergeCandidateResult{
				Status:          runner.MergeStatusSucceeded,
				TargetBranch:    mergeBranch,
				LatestTargetSHA: shaMerge,
				MergedCommitSHA: shaMerge,
			},
		})
		require.NoError(t, err)
		h.pumpReconcile(t)

		events := h.events.nodeStatusEventsFor(t, "merge.integrate")
		require.NotEmpty(t, events, "the merge host must publish a node_status")
		assert.Equal(t, "SUCCEEDED", eventString(t, events[len(events)-1], "status"))
	})
}

// TestRunEvents_AfterStepResultPublishesNodeStatus proves an after/gate step transition reaches
// the event stream once the host record settles.
func TestRunEvents_AfterStepResultPublishesNodeStatus(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := startAfterChainRun(t, "run-events-after-step", `
action "tool" "publish" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [action.tool.publish]
}
`)

		release, _ := blockActionDispatches(h)
		defer close(release)

		h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
		awaitAfterDispatches(t, h, 1)
		host := afterChainNode(t, h, "worker.w1")
		require.Len(t, host.AfterSteps, 1)

		resp, err := h.runActor.OnAfterStepResult(h.ctx, &run.AfterStepResultNotification{
			RunID:        h.runID,
			HostNodeAddr: "worker.w1",
			Epoch:        host.CurrentEpoch,
			StepIndex:    0,
			Succeeded:    true,
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted)

		events := h.events.nodeStatusEventsFor(t, "worker.w1")
		require.NotEmpty(t, events, "an after step transition must publish a node_status")
		assert.Equal(t, "SUCCEEDED", eventString(t, events[len(events)-1], "status"))
	})
}

// newRunActorWithPublisher builds a RunActor on the harness dependencies with a custom publisher.
func newRunActorWithPublisher(t *testing.T, h *runHarness, pub run.EventPublisher) *run.RunActor {
	t.Helper()
	actor := run.NewRunActor(withCompatNibClient(run.RunOptions{
		Hooks:             sofahooks.SofaRunHooks{},
		BlobStore:         h.blobStore,
		BundleCacheRoot:   t.TempDir(),
		NodeController:    h.nodeCtrl,
		MergeController:   h.mergeCtrl,
		ConfigManager:     h.cfgMgr,
		EventPublisher:    pub,
		ReminderScheduler: h.remSched,
		GitAdapter:        h.gitAdapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
		Clock:             h.clock.Now,
	}))
	actor.SetID(h.runID)
	actor.SetStateManager(h.runSM)
	return actor
}

type failingEventPublisher struct {
	calls atomic.Int32
}

func (p *failingEventPublisher) PublishEvent(context.Context, string, string, any) error {
	p.calls.Add(1)
	return errors.New("pubsub unavailable")
}

// TestRunEvents_NilOrFailingPublisherDoesNotFailRun proves publishing is best effort.
func TestRunEvents_NilOrFailingPublisherDoesNotFailRun(t *testing.T) {
	t.Parallel()

	t.Run("nil publisher", func(t *testing.T) {
		runWithTimeout(t, 30*time.Second, func() {
			h := newRunHarness(t, "run-events-nil-publisher")
			actor := newRunActorWithPublisher(t, h, nil)
			meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
				"main.sofa.hcl": runEventsRoots + `
worker "build" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Build"
}
`,
			})
			resp, err := actor.StartRun(h.ctx, &run.StartRunReq{
				RunID:       h.runID,
				PlanBlobKey: meta.Key,
				PlanSHA256:  meta.SHA256,
			})
			require.NoError(t, err)
			assert.Equal(t, run.RunStatusRunning, resp.Status)

			_, err = actor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
				RunID:    h.runID,
				NodeAddr: "worker.build",
				Epoch:    1,
				Status:   node.StatusSucceeded,
				Outcome: &runner.NodeOutcome{
					Status:     runner.StatusSucceeded,
					WorkBranch: git.WorkBranchName(h.runID, "worker.build"),
					CommitSHA:  shaW1,
				},
			})
			require.NoError(t, err)
		})
	})

	t.Run("failing publisher", func(t *testing.T) {
		runWithTimeout(t, 30*time.Second, func() {
			h := newRunHarness(t, "run-events-failing-publisher")
			pub := &failingEventPublisher{}
			actor := newRunActorWithPublisher(t, h, pub)
			meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
				"main.sofa.hcl": runEventsRoots + `
worker "build" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Build"
}
`,
			})
			resp, err := actor.StartRun(h.ctx, &run.StartRunReq{
				RunID:       h.runID,
				PlanBlobKey: meta.Key,
				PlanSHA256:  meta.SHA256,
			})
			require.NoError(t, err)
			assert.Equal(t, run.RunStatusRunning, resp.Status)
			assert.Greater(t, int(pub.calls.Load()), 0, "the publisher must have been exercised")

			_, err = actor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
				RunID:        h.runID,
				NodeAddr:     "worker.build",
				Epoch:        1,
				Status:       node.StatusFailed,
				ErrorMessage: "boom",
			})
			require.NoError(t, err)

			state, err := actor.GetRunState(h.ctx, &run.GetRunStateReq{})
			require.NoError(t, err)
			assert.Equal(t, run.RunStatusFailed, state.Status)
		})
	})
}
