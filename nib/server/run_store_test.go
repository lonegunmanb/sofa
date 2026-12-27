package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestRunStoreAdversarialParity(t *testing.T) {
	// Probe 1: concurrent List and Get around Upsert and AttachTasks, then Close.
	// Probe 2: namespace ownership and 4096-task replay at capacity.
	// Probe 3: File restart and Dapr retry, cache, and payload tests inspect external state.
	// Probe 4: invalid writes, File replacement failure, and Dapr cancellation leave state intact.
	// Probe 5: public constructors, JSON collections, file snapshots, and Dapr state bytes.
	backends := []struct {
		name string
		open func(*testing.T, RunStoreConfig) RunStore
	}{
		{"memory", func(t *testing.T, cfg RunStoreConfig) RunStore { return useRunStore(t, NewMemoryRunStore(cfg)) }},
		{"file", func(t *testing.T, cfg RunStoreConfig) RunStore {
			return openTestFileRunStore(t, filepath.Join(t.TempDir(), "runs.json"), cfg)
		}},
		{"dapr", func(t *testing.T, cfg RunStoreConfig) RunStore {
			return useRunStore(t, NewDaprRunStore(&runStateSpy{}, cfg))
		}},
	}
	cases := []struct {
		name string
		run  func(*testing.T, RunStore, *time.Time)
	}{
		{"upsert merge", testRunUpsertMerge}, {"attach tasks", testRunAttachTasks},
		{"ownership", testRunNamespaceConflict}, {"input validation", testRunValidation},
		{"list order and copy isolation", testRunReadIsolation}, {"list order after update", testRunListAfterUpdate},
		{"concurrent siblings", testRunConcurrentSiblings},
	}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					now := runTestTime()
					s := backend.open(t, RunStoreConfig{Clock: func() time.Time { return now }})
					tc.run(t, s, &now)
				})
			}
		})
	}
}

func runTestTime() time.Time {
	return time.Date(2026, 5, 1, 8, 0, 0, 0, time.FixedZone("test offset", 3600))
}

func useRunStore(t *testing.T, s RunStore) RunStore {
	t.Helper()
	require.NotNil(t, s)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

func openTestFileRunStore(t *testing.T, path string, cfg RunStoreConfig) RunStore {
	t.Helper()
	s, err := NewFileRunStore(path, cfg)
	require.NoError(t, err)
	return useRunStore(t, s)
}

func richRunRequest(id string) client.UpsertRunRequest {
	return client.UpsertRunRequest{
		RunID: id, Namespace: "team-a", Service: "compute", RunKind: "batch", DisplayName: "Batch Run",
		Labels: map[string]string{"tier": "gold"},
		PlannedNodes: []client.PlannedNode{{
			TaskID: "planned", TaskKind: "batch:prepare", Executor: "compute", DisplayName: "Prepare", DependsOn: []string{"upstream"}, ParentTaskIDs: []string{"parent"},
		}},
	}
}

func mustUpsertRun(t *testing.T, s RunStore, req client.UpsertRunRequest, replace bool) client.RunRecord {
	t.Helper()
	got, err := s.Upsert(t.Context(), req, replace)
	require.NoError(t, err)
	return got
}

func mustAttachRun(t *testing.T, s RunStore, ref model.RunRef, namespace string, tasks []string) client.RunRecord {
	t.Helper()
	got, err := s.AttachTasks(t.Context(), ref, namespace, tasks)
	require.NoError(t, err)
	return got
}

func mustGetRun(t *testing.T, s RunStore, id string) client.RunRecord {
	t.Helper()
	got, found, err := s.Get(t.Context(), id)
	require.NoError(t, err)
	require.True(t, found, "missing run %q", id)
	return got
}

func requireMissingRun(t *testing.T, s RunStore, id string) {
	t.Helper()
	_, found, err := s.Get(t.Context(), id)
	require.NoError(t, err)
	require.False(t, found, "unexpected run %q", id)
}

func mustListRuns(t *testing.T, s RunStore) []client.RunRecord {
	t.Helper()
	got, err := s.List(t.Context())
	require.NoError(t, err)
	require.NotNil(t, got)
	return got
}

func listedRunIDs(runs []client.RunRecord) []string {
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.RunID)
	}
	return ids
}

func requireRunClock(t *testing.T, want time.Time, got time.Time) {
	t.Helper()
	require.True(t, want.Equal(got), "want %s, got %s", want, got)
	require.Same(t, time.UTC, got.Location())
}

func testRunUpsertMerge(t *testing.T, s RunStore, now *time.Time) {
	cases := []struct {
		name, input, wantPlan, wantLabel string
		replace                          bool
	}{
		{"replace preserves omitted", `{}`, "planned", "gold", true},
		{"replace preserves null", `{"planned_nodes":null,"labels":null}`, "planned", "gold", true},
		{"replace clears explicit empty", `{"planned_nodes":[],"labels":{}}`, "", "", true},
		{"replace takes new values", `{"planned_nodes":[{"task_id":"new"}],"labels":{"tier":"silver"}}`, "new", "silver", true},
		{"merge preserves omitted", `{}`, "planned", "gold", false},
		{"merge keeps plan but clears labels", `{"planned_nodes":[],"labels":{}}`, "planned", "", false},
		{"merge keeps plan but replaces labels", `{"planned_nodes":[{"task_id":"new"}],"labels":{"tier":"silver"}}`, "planned", "silver", false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seed := richRunRequest(fmt.Sprintf("run-%d", i))
			seed.Labels["source"] = "original"
			createdAt := *now
			first := mustUpsertRun(t, s, seed, tc.replace)
			require.Equal(t, seed.PlannedNodes, first.PlannedNodes, "a new run stores its plan in either mode")
			require.Equal(t, seed.Labels, first.Labels)
			requireRunClock(t, createdAt, first.UpdatedAt)
			mustAttachRun(t, s, model.RunRef{RunID: seed.RunID}, seed.Namespace, []string{"real-task"})
			*now = now.Add(time.Minute)

			update := client.UpsertRunRequest{RunID: seed.RunID, Namespace: seed.Namespace, RunKind: "replay"}
			require.NoError(t, json.Unmarshal([]byte(tc.input), &update))
			got := mustUpsertRun(t, s, update, tc.replace)
			require.Equal(t, seed.Namespace, got.Namespace)
			require.Equal(t, seed.Service, got.Service)
			require.Equal(t, "replay", got.RunKind)
			require.Equal(t, seed.DisplayName, got.DisplayName)
			require.Equal(t, []string{"real-task"}, got.TaskIDs)
			require.True(t, createdAt.Equal(got.CreatedAt))
			requireRunClock(t, *now, got.UpdatedAt)
			persisted := mustGetRun(t, s, seed.RunID)
			require.Equal(t, got.TaskIDs, persisted.TaskIDs)
			require.Equal(t, got.RunKind, persisted.RunKind)
			if tc.wantPlan == "" {
				require.Empty(t, got.PlannedNodes)
				require.Empty(t, persisted.PlannedNodes)
				update.PlannedNodes = []client.PlannedNode{{TaskID: "backfill"}}
				require.Equal(t, update.PlannedNodes, mustUpsertRun(t, s, update, false).PlannedNodes)
			} else {
				require.Len(t, got.PlannedNodes, 1)
				require.Equal(t, tc.wantPlan, got.PlannedNodes[0].TaskID)
				require.Equal(t, got.PlannedNodes, persisted.PlannedNodes)
				if tc.wantPlan == "planned" {
					require.Equal(t, seed.PlannedNodes, got.PlannedNodes)
				}
			}
			if tc.wantLabel == "" {
				require.Empty(t, got.Labels)
				require.Empty(t, persisted.Labels)
			} else {
				want := map[string]string{"tier": tc.wantLabel}
				if tc.wantLabel == "gold" {
					want["source"] = "original"
				}
				require.Equal(t, want, got.Labels)
				require.Equal(t, want, persisted.Labels)
			}
		})
	}
	t.Run("explicit metadata overwrites", func(t *testing.T) {
		seed := richRunRequest("metadata")
		mustUpsertRun(t, s, seed, false)
		update := client.UpsertRunRequest{RunID: seed.RunID, Namespace: seed.Namespace,
			Service: "revised-service", RunKind: "revised-kind", DisplayName: "Revised name"}
		mustUpsertRun(t, s, update, false)
		got := mustGetRun(t, s, seed.RunID)
		require.Equal(t, update.Service, got.Service)
		require.Equal(t, update.RunKind, got.RunKind)
		require.Equal(t, update.DisplayName, got.DisplayName)
	})
}

func runTaskIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("task-%04d", i)
	}
	return ids
}

func testRunAttachTasks(t *testing.T, s RunStore, now *time.Time) {
	const ns = "team-a"
	ref := model.RunRef{RunID: "implicit", Service: "compute"}
	first := mustAttachRun(t, s, ref, ns, nil)
	require.Equal(t, ref.RunID, first.RunID)
	require.Equal(t, ns, first.Namespace)
	require.Equal(t, ref.Service, first.Service)
	require.Empty(t, first.TaskIDs)
	require.True(t, now.Equal(first.CreatedAt))
	requireRunClock(t, *now, first.UpdatedAt)
	require.Equal(t, first, mustAttachRun(t, s, ref, ns, []string{}))
	require.Equal(t, []string{ref.RunID}, listedRunIDs(mustListRuns(t, s)))
	emptyRef := model.RunRef{RunID: "implicit-empty"}
	empty := mustAttachRun(t, s, emptyRef, ns, []string{})
	require.Equal(t, emptyRef.RunID, empty.RunID)
	require.Empty(t, empty.TaskIDs)
	require.Equal(t, empty, mustGetRun(t, s, emptyRef.RunID))

	*now = now.Add(time.Minute)
	ref.Service, ref.RunKind, ref.DisplayName = "ignored", "batch", "Imported batch"
	ids := runTaskIDs(4096)
	// A 4097-element input fits because one occurrence is a duplicate.
	full := mustAttachRun(t, s, ref, ns, append(slices.Clone(ids), ids[0]))
	require.ElementsMatch(t, ids, full.TaskIDs)
	require.Equal(t, "compute", full.Service)
	require.Equal(t, ref.RunKind, full.RunKind)
	require.Equal(t, ref.DisplayName, full.DisplayName)
	require.True(t, first.CreatedAt.Equal(full.CreatedAt))

	ref.RunKind, ref.DisplayName = "ignored", "ignored"
	replay := mustAttachRun(t, s, ref, ns, []string{ids[4095], ids[0], ids[0]})
	require.ElementsMatch(t, ids, replay.TaskIDs, "deduplication must include existing membership")
	require.Equal(t, full.Service, replay.Service)
	require.Equal(t, full.RunKind, replay.RunKind)
	require.Equal(t, full.DisplayName, replay.DisplayName)
	unchanged := mustGetRun(t, s, ref.RunID)
	*now = now.Add(time.Minute)
	_, err := s.AttachTasks(t.Context(), ref, ns, []string{ids[1], "the-4097th-unique-task"})
	requireInvalidRun(t, err)
	require.Equal(t, unchanged, mustGetRun(t, s, ref.RunID))
}

func testRunNamespaceConflict(t *testing.T, s RunStore, now *time.Time) {
	seed := richRunRequest("shared")
	mustUpsertRun(t, s, seed, true)
	mustAttachRun(t, s, model.RunRef{RunID: seed.RunID}, seed.Namespace, []string{"owned-task"})
	before := mustGetRun(t, s, seed.RunID)
	*now = now.Add(time.Minute)

	other := client.UpsertRunRequest{RunID: seed.RunID, Namespace: "team-b", DisplayName: "foreign", PlannedNodes: []client.PlannedNode{}}
	_, err := s.Upsert(t.Context(), other, true)
	require.ErrorIs(t, err, ErrRunNamespaceConflict)
	for _, ids := range [][]string{nil, {"foreign-task"}} {
		_, err := s.AttachTasks(t.Context(), model.RunRef{RunID: seed.RunID}, other.Namespace, ids)
		require.ErrorIs(t, err, ErrRunNamespaceConflict)
	}
	require.Equal(t, before, mustGetRun(t, s, seed.RunID))
	require.Equal(t, []client.RunRecord{before}, mustListRuns(t, s))
}

func testRunReadIsolation(t *testing.T, s RunStore, now *time.Time) {
	requireMissingRun(t, s, "unknown")
	require.Empty(t, mustListRuns(t, s))
	seed := richRunRequest("a-earlier")
	upsert := mustUpsertRun(t, s, seed, true)
	ids := []string{"attached"}
	attached := mustAttachRun(t, s, model.RunRef{RunID: seed.RunID}, seed.Namespace, ids)

	seed.Labels["tier"] = "mutated input label"
	seed.PlannedNodes[0].TaskID = "mutated input node"
	seed.PlannedNodes[0].DependsOn[0] = "mutated input dependency"
	seed.PlannedNodes[0].ParentTaskIDs[0] = "mutated input parent"
	ids[0] = "mutated input task"
	mutateRunTestRecord(upsert)
	mutateRunTestRecord(attached)
	assertOriginalRunTestRecord(t, mustGetRun(t, s, seed.RunID))

	*now = now.Add(time.Minute)
	mustUpsertRun(t, s, richRunRequest("c-tie"), true)
	mustUpsertRun(t, s, richRunRequest("b-tie"), true)
	// The older run sorts last; the ties sort by ascending ID, opposite insertion order.
	wantIDs := []string{"b-tie", "c-tie", seed.RunID}
	read := mustGetRun(t, s, seed.RunID)
	list := mustListRuns(t, s)
	require.Equal(t, wantIDs, listedRunIDs(list))
	assertOriginalRunTestRecord(t, list[2])
	mutateRunTestRecord(read)
	assertOriginalRunTestRecord(t, list[2])
	mutateRunTestRecord(list[2])
	list[0] = client.RunRecord{RunID: "changed-list-element"}
	again := mustListRuns(t, s)
	require.Equal(t, wantIDs, listedRunIDs(again))
	assertOriginalRunTestRecord(t, again[2])
	assertOriginalRunTestRecord(t, mustGetRun(t, s, seed.RunID))
}

func testRunListAfterUpdate(t *testing.T, s RunStore, now *time.Time) {
	createdAt := *now
	older, newer := richRunRequest("z-earlier"), richRunRequest("a-later")
	mustUpsertRun(t, s, older, true)
	*now = now.Add(time.Minute)
	mustUpsertRun(t, s, newer, true)
	*now = now.Add(time.Minute)
	older.DisplayName = "Updated earlier run"
	mustUpsertRun(t, s, older, false)

	got := mustListRuns(t, s)
	require.Equal(t, []string{older.RunID, newer.RunID}, listedRunIDs(got))
	require.True(t, createdAt.Equal(got[0].CreatedAt), "update must preserve the original creation time")
	requireRunClock(t, *now, got[0].UpdatedAt)
	require.Equal(t, older.DisplayName, got[0].DisplayName)
}

func mutateRunTestRecord(run client.RunRecord) {
	run.Labels["tier"] = "mutated output label"
	run.PlannedNodes[0].DependsOn[0] = "mutated output dependency"
	run.PlannedNodes[0].ParentTaskIDs[0] = "mutated output parent"
	run.PlannedNodes[0].TaskKind = "mutated output node"
	if len(run.TaskIDs) > 0 {
		run.TaskIDs[0] = "mutated output task"
	}
}

func assertOriginalRunTestRecord(t *testing.T, got client.RunRecord) {
	t.Helper()
	want := richRunRequest("a-earlier")
	require.Equal(t, want.Labels, got.Labels)
	require.Equal(t, want.PlannedNodes, got.PlannedNodes)
	require.Equal(t, []string{"attached"}, got.TaskIDs)
}

func testRunConcurrentSiblings(t *testing.T, s RunStore, _ *time.Time) {
	seed := richRunRequest("shared-run")
	mustUpsertRun(t, s, seed, true)
	start := make(chan struct{})
	outcomes := make(chan error, 2)
	go func() {
		<-start
		_, err := s.Upsert(t.Context(), client.UpsertRunRequest{
			RunID: seed.RunID, Namespace: seed.Namespace, DisplayName: "Updated",
		}, false)
		if err == nil {
			_, err = s.AttachTasks(t.Context(), model.RunRef{RunID: seed.RunID}, seed.Namespace, []string{"joined"})
		}
		outcomes <- err
	}()
	go func() {
		<-start
		list, err := s.List(t.Context())
		if err == nil && (len(list) != 1 || list[0].RunID != seed.RunID) {
			err = fmt.Errorf("inconsistent run list: %+v", list)
		}
		if err == nil {
			_, found, getErr := s.Get(t.Context(), seed.RunID)
			if !found && getErr == nil {
				getErr = fmt.Errorf("seed run disappeared during update")
			}
			err = getErr
		}
		outcomes <- err
	}()
	close(start)
	first, second := <-outcomes, <-outcomes
	require.NoError(t, first)
	require.NoError(t, second)
	got := mustGetRun(t, s, seed.RunID)
	require.Equal(t, "Updated", got.DisplayName)
	require.Equal(t, []string{"joined"}, got.TaskIDs)
	require.Equal(t, seed.PlannedNodes, got.PlannedNodes)
}

func requireInvalidRun(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, ErrInvalidRunRecord)
	require.NotEqual(t, ErrInvalidRunRecord, err, "wrap the sentinel with validation details")
}

func testRunValidation(t *testing.T, s RunStore, now *time.Time) {
	seed := richRunRequest("valid-run")
	mustUpsertRun(t, s, seed, true)
	before := mustGetRun(t, s, seed.RunID)
	*now = now.Add(time.Minute)
	badSegments := []struct{ name, value string }{
		{"empty", ""}, {"over length", strings.Repeat("x", 65)}, {"dot", "."}, {"dot dot", ".."},
		{"wildcard", "*"}, {"forward slash", "a/b"}, {"backslash", `a\b`}, {"leading whitespace", " a"},
		{"trailing whitespace", "a "}, {"embedded whitespace", "a b"}, {"embedded control", "a\x01b"}, {"non ASCII", "é"},
	}
	for _, tc := range badSegments {
		t.Run("namespace/"+tc.name, func(t *testing.T) {
			req := seed
			req.Namespace = tc.value
			_, err := s.Upsert(t.Context(), req, true)
			requireInvalidRun(t, err)
			_, err = s.AttachTasks(t.Context(), model.RunRef{RunID: seed.RunID}, tc.value, nil)
			requireInvalidRun(t, err)
		})
	}
	for _, tc := range invalidRunRequests() {
		t.Run("upsert/"+tc.name, func(t *testing.T) {
			req := richRunRequest(seed.RunID)
			tc.change(&req)
			// Even an ignored planned replacement must be validated.
			_, err := s.Upsert(t.Context(), req, false)
			requireInvalidRun(t, err)
		})
	}
	for _, tc := range invalidRunAttachments() {
		t.Run("attach/"+tc.name, func(t *testing.T) {
			ref := model.RunRef{RunID: seed.RunID}
			tc.change(&ref)
			_, err := s.AttachTasks(t.Context(), ref, seed.Namespace, tc.ids)
			requireInvalidRun(t, err)
		})
	}
	require.Equal(t, []client.RunRecord{before}, mustListRuns(t, s), "invalid requests cannot mutate or create runs")
	t.Run("accepted boundaries", func(t *testing.T) { testValidRunBounds(t, s) })
}

func invalidRunRequests() []struct {
	name   string
	change func(*client.UpsertRunRequest)
} {
	return []struct {
		name   string
		change func(*client.UpsertRunRequest)
	}{
		{"run ID", func(r *client.UpsertRunRequest) { r.RunID = "a/b" }},
		{"service", func(r *client.UpsertRunRequest) { r.Service = ".." }},
		{"run kind", func(r *client.UpsertRunRequest) { r.RunKind = "." }},
		{"run display name", func(r *client.UpsertRunRequest) { r.DisplayName = "a\nb" }},
		{"33 labels", func(r *client.UpsertRunRequest) { r.Labels = runLabels(33) }},
		{"label key punctuation first", func(r *client.UpsertRunRequest) { r.Labels = map[string]string{".hidden": "ok"} }},
		{"label key space", func(r *client.UpsertRunRequest) { r.Labels = map[string]string{"two words": "ok"} }},
		{"label key too long", func(r *client.UpsertRunRequest) { r.Labels = map[string]string{strings.Repeat("x", 65): "ok"} }},
		{"label value UTF-8", func(r *client.UpsertRunRequest) { r.Labels = map[string]string{"x": "\xff"} }},
		{"label bytes over limit", func(r *client.UpsertRunRequest) { r.Labels = map[string]string{"k": strings.Repeat("x", 8192-8+1)} }},
		{"label JSON escapes count", func(r *client.UpsertRunRequest) { r.Labels = map[string]string{"k": strings.Repeat("\n", 4093)} }},
		{"257 planned nodes", func(r *client.UpsertRunRequest) { r.PlannedNodes = runPlannedNodes(257) }},
		{"duplicate planned IDs", func(r *client.UpsertRunRequest) { r.PlannedNodes = append(r.PlannedNodes, r.PlannedNodes[0]) }},
		{"empty planned ID", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].TaskID = "" }},
		{"padded planned ID", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].TaskID = "planned " }},
		{"planned task kind", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].TaskKind = "bad kind" }},
		{"planned task kind 65 bytes", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].TaskKind = strings.Repeat("k", 65) }},
		{"planned display name", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].DisplayName = "bad\x7f" }},
		{"planned display name 257 bytes", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].DisplayName = strings.Repeat("d", 257) }},
		{"planned display name UTF-8", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].DisplayName = "\xff" }},
		{"65 dependencies", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].DependsOn = runTaskIDs(65) }},
		{"empty dependency", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].DependsOn = []string{""} }},
		{"padded dependency", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].DependsOn = []string{" upstream"} }},
		{"self dependency", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].DependsOn = []string{"planned"} }},
		{"duplicate dependency", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].DependsOn = []string{"upstream", "upstream"} }},
		{"65 parents", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].ParentTaskIDs = runTaskIDs(65) }},
		{"empty parent", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].ParentTaskIDs = []string{""} }},
		{"padded parent", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].ParentTaskIDs = []string{"parent "} }},
		{"self parent", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].ParentTaskIDs = []string{"planned"} }},
		{"duplicate parent", func(r *client.UpsertRunRequest) { r.PlannedNodes[0].ParentTaskIDs = []string{"parent", "parent"} }},
	}
}

func invalidRunAttachments() []struct {
	name   string
	ids    []string
	change func(*model.RunRef)
} {
	return []struct {
		name   string
		ids    []string
		change func(*model.RunRef)
	}{
		{"zero tasks still validates RunID", nil, func(r *model.RunRef) { r.RunID = ".." }},
		{"zero tasks still validates service", nil, func(r *model.RunRef) { r.Service = "a/b" }},
		{"zero tasks still validates RunKind", nil, func(r *model.RunRef) { r.RunKind = "." }},
		{"zero tasks still validates DisplayName UTF-8", nil, func(r *model.RunRef) { r.DisplayName = "\xff" }},
		{"populated tasks validate RunKind", []string{"valid-task"}, func(r *model.RunRef) { r.RunKind = "." }},
		{"populated tasks validate DisplayName UTF-8", []string{"valid-task"}, func(r *model.RunRef) { r.DisplayName = "\xff" }},
		{"empty task ID", []string{"valid-first", ""}, func(*model.RunRef) {}},
		{"leading whitespace in task ID", []string{"valid-first", " task"}, func(*model.RunRef) {}},
		{"trailing whitespace in task ID", []string{"valid-first", "task "}, func(*model.RunRef) {}},
	}
}

func runLabels(n int) map[string]string {
	labels := make(map[string]string, n)
	for i := range n {
		labels[fmt.Sprintf("a.label:/_%d-", i)] = "日本語"
	}
	return labels
}

func runPlannedNodes(n int) []client.PlannedNode {
	nodes := make([]client.PlannedNode, n)
	for i := range nodes {
		nodes[i].TaskID = fmt.Sprintf("planned-%03d", i)
	}
	return nodes
}

func testValidRunBounds(t *testing.T, s RunStore) {
	req := client.UpsertRunRequest{RunID: "bounds", Namespace: strings.Repeat("n", 64), Labels: runLabels(32), PlannedNodes: runPlannedNodes(256)}
	req.PlannedNodes[0].TaskKind = strings.Repeat("k", 64)
	req.PlannedNodes[0].DisplayName = strings.Repeat("d", 256)
	req.PlannedNodes[0].DependsOn = runTaskIDs(64)
	req.PlannedNodes[0].ParentTaskIDs = runTaskIDs(64)
	got := mustUpsertRun(t, s, req, true)
	require.Equal(t, req.Labels, got.Labels)
	require.Len(t, got.PlannedNodes, 256)
	first := got.PlannedNodes[0]
	require.Equal(t, req.PlannedNodes[0], first)
	require.Equal(t, first, mustGetRun(t, s, req.RunID).PlannedNodes[0])

	req.Labels = map[string]string{"k": strings.Repeat("x", 8192-8)}
	wire, err := json.Marshal(req.Labels)
	require.NoError(t, err)
	require.Len(t, wire, 8192)
	req.PlannedNodes = nil
	got = mustUpsertRun(t, s, req, true)
	require.Equal(t, req.Labels, got.Labels)
}

type runTestSnapshot struct {
	Version int                `json:"version"`
	Runs    []client.RunRecord `json:"runs"`
}

func runSnapshotBytes(t *testing.T, version int, runs ...client.RunRecord) []byte {
	t.Helper()
	raw, err := json.Marshal(runTestSnapshot{Version: version, Runs: runs})
	require.NoError(t, err)
	return raw
}

func TestFileRunStoreRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runs.json")
	now := runTestTime()
	cfg := RunStoreConfig{Clock: func() time.Time { return now }}
	seed := richRunRequest("recover")
	var committed client.RunRecord
	t.Run("persist and close", func(t *testing.T) {
		s := openTestFileRunStore(t, path, cfg)
		mustUpsertRun(t, s, seed, true)
		committed = mustAttachRun(t, s, model.RunRef{RunID: seed.RunID}, seed.Namespace, []string{"first"})
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		var disk runTestSnapshot
		require.NoError(t, json.Unmarshal(raw, &disk))
		require.Equal(t, 1, disk.Version)
		require.Equal(t, []client.RunRecord{committed}, disk.Runs)
	})
	t.Run("reopen and append", func(t *testing.T) {
		s := openTestFileRunStore(t, path, cfg)
		require.Equal(t, committed, mustGetRun(t, s, seed.RunID))
		now = now.Add(time.Minute)
		committed = mustAttachRun(t, s, model.RunRef{RunID: seed.RunID}, seed.Namespace, []string{"second", "first"})
		require.ElementsMatch(t, []string{"first", "second"}, committed.TaskIDs)
	})
	t.Run("reopen again", func(t *testing.T) {
		s := openTestFileRunStore(t, path, cfg)
		require.Equal(t, []client.RunRecord{committed}, mustListRuns(t, s))
	})
}

func TestFileRunStoreRejectsInvalidSnapshot(t *testing.T) {
	a := client.RunRecord{RunID: "same", Namespace: "team-a"}
	b := client.RunRecord{RunID: "same", Namespace: "team-b"}
	for _, tc := range []struct {
		name    string
		version int
		runs    []client.RunRecord
	}{
		{"duplicate across namespaces", 1, []client.RunRecord{a, b}},
		{"duplicate within namespace", 1, []client.RunRecord{a, a}},
		{"unsupported version", 2, []client.RunRecord{a}},
		{"missing RunID", 1, []client.RunRecord{{Namespace: a.Namespace}}},
		{"missing namespace", 1, []client.RunRecord{{RunID: a.RunID}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runs.json")
			fixture := runSnapshotBytes(t, tc.version, tc.runs...)
			require.NoError(t, os.WriteFile(path, fixture, 0o600))
			s, err := NewFileRunStore(path, RunStoreConfig{})
			if s != nil {
				t.Cleanup(func() { require.NoError(t, s.Close()) })
			}
			// Probe a fresh valid path so an invalid snapshot returning (nil, nil)
			// fails once the file store exists, instead of being mistaken for the stub.
			openTestFileRunStore(t, filepath.Join(t.TempDir(), "valid.json"), RunStoreConfig{})
			require.Error(t, err)
			require.Nil(t, s)
			remaining, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			require.Equal(t, fixture, remaining, "a failed load must not rewrite the file")
		})
	}
}

func TestFileRunStoreFailedReplaceLeavesStateIntact(t *testing.T) {
	dir := t.TempDir()
	path, backup := filepath.Join(dir, "runs.json"), filepath.Join(dir, "committed.json")
	now := runTestTime()
	cfg := RunStoreConfig{Clock: func() time.Time { return now }}
	s := openTestFileRunStore(t, path, cfg)
	seed := richRunRequest("durable")
	mustUpsertRun(t, s, seed, true)
	before := mustAttachRun(t, s, model.RunRef{RunID: seed.RunID}, seed.Namespace, []string{"durable-task"})
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.Rename(path, backup))
	require.NoError(t, os.Mkdir(path, 0o700))
	blocker := filepath.Join(path, "blocker")
	require.NoError(t, os.WriteFile(blocker, []byte("directory cannot be replaced by a file"), 0o600))
	now = now.Add(time.Minute)

	update := richRunRequest(seed.RunID)
	update.PlannedNodes[0].DependsOn[0] = "uncommitted-dependency"
	update.Labels["tier"] = "uncommitted-label"
	_, err = s.Upsert(t.Context(), update, true)
	require.Error(t, err)
	require.Equal(t, before, mustGetRun(t, s, seed.RunID))
	_, err = s.AttachTasks(t.Context(), model.RunRef{RunID: seed.RunID}, seed.Namespace, []string{"uncommitted-task"})
	require.Error(t, err)
	_, err = s.AttachTasks(t.Context(), model.RunRef{RunID: "failed-create"}, seed.Namespace, nil)
	require.Error(t, err)
	requireMissingRun(t, s, "failed-create")
	require.Equal(t, []client.RunRecord{before}, mustListRuns(t, s))
	kept, err := os.ReadFile(backup)
	require.NoError(t, err)
	require.Equal(t, raw, kept)

	require.NoError(t, os.Remove(blocker))
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Rename(backup, path))
	mustAttachRun(t, s, model.RunRef{RunID: seed.RunID}, seed.Namespace, []string{"after-recovery"})
	reopened := openTestFileRunStore(t, path, cfg)
	got := mustGetRun(t, reopened, seed.RunID)
	require.ElementsMatch(t, []string{"durable-task", "after-recovery"}, got.TaskIDs)
	require.Equal(t, before.Labels, got.Labels)
	require.Equal(t, before.PlannedNodes, got.PlannedNodes)
}

const runTestStateKey = "nib:runs:v1"

// runStateSpy models one state store key with optimistic concurrency and records the SDK calls.
type runStateSpy struct {
	mu       sync.Mutex
	item     *daprclient.StateItem
	reads    []string
	writes   []daprclient.SetStateItem
	revision int
	onSave   func(attempt int) error // called under mu immediately before the ETag comparison
}

func (s *runStateSpy) GetState(ctx context.Context, store, key string) (*daprclient.StateItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var tag string
	if s.item != nil {
		tag = s.item.Etag
	}
	s.reads = append(s.reads, tag)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if store != daprhost.StateStoreComponentName || key != runTestStateKey {
		return nil, fmt.Errorf("unexpected GetState target %s/%s", store, key)
	}
	if s.item == nil {
		return nil, nil
	}
	copyItem := *s.item
	copyItem.Value = bytes.Clone(copyItem.Value)
	return &copyItem, nil
}

func (s *runStateSpy) SaveBulkState(ctx context.Context, store string, items ...*daprclient.SetStateItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(items) != 1 || items[0] == nil {
		return fmt.Errorf("expected exactly one state write, got %d", len(items))
	}
	item := *items[0]
	item.Value = bytes.Clone(item.Value)
	if item.Etag != nil {
		copyTag := *item.Etag
		item.Etag = &copyTag
	}
	if item.Options != nil {
		copyOptions := *item.Options
		item.Options = &copyOptions
	}
	s.writes = append(s.writes, item)
	if store != daprhost.StateStoreComponentName || item.Key != runTestStateKey {
		return fmt.Errorf("unexpected SaveBulkState target %s/%s", store, item.Key)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.onSave != nil {
		if err := s.onSave(len(s.writes)); err != nil {
			return err
		}
	}
	tag := ""
	if s.item != nil {
		tag = s.item.Etag
	}
	if (tag == "" && item.Etag != nil) || (tag != "" && (item.Etag == nil || item.Etag.Value != tag)) {
		return status.Error(codes.Aborted, "etag mismatch")
	}
	s.revision++
	s.item = &daprclient.StateItem{Key: item.Key, Etag: fmt.Sprintf("committed-%d", s.revision), Value: bytes.Clone(item.Value)}
	return nil
}

func runStateItem(tag string, payload []byte) *daprclient.StateItem {
	return &daprclient.StateItem{Key: runTestStateKey, Etag: tag, Value: payload}
}

func runStateRecord(id, display string) client.RunRecord {
	now := runTestTime().UTC()
	return client.RunRecord{RunID: id, Namespace: "team-a", DisplayName: display, CreatedAt: now, UpdatedAt: now}
}

func TestDaprRunStoreFirstWrite(t *testing.T) {
	for _, absent := range []struct {
		name string
		item *daprclient.StateItem
	}{
		{"nil item", nil}, {"empty item", &daprclient.StateItem{}},
	} {
		t.Run(absent.name, func(t *testing.T) {
			spy := &runStateSpy{item: absent.item}
			s := useRunStore(t, NewDaprRunStore(spy, RunStoreConfig{}))
			seed := richRunRequest("first")
			created := mustUpsertRun(t, s, seed, true)
			require.Equal(t, []string{""}, spy.reads)
			require.Len(t, spy.writes, 1)
			write := spy.writes[0]
			require.Nil(t, write.Etag, "the SDK must not send a pointer to an empty ETag")
			require.Equal(t, runTestStateKey, write.Key)
			require.NotNil(t, write.Options)
			require.Equal(t, daprclient.StateConcurrencyFirstWrite, write.Options.Concurrency)
			require.Equal(t, daprclient.StateConsistencyStrong, write.Options.Consistency)
			var stored runTestSnapshot
			require.NoError(t, json.Unmarshal(write.Value, &stored))
			require.Equal(t, seed.RunID, created.RunID)
			require.Equal(t, []client.RunRecord{created}, stored.Runs)

			lastEtag := spy.item.Etag
			attached := mustAttachRun(t, s, model.RunRef{RunID: seed.RunID}, seed.Namespace, []string{"joined"})
			require.Len(t, spy.writes, 2)
			require.Equal(t, &daprclient.ETag{Value: lastEtag}, spy.writes[1].Etag)
			require.Equal(t, []string{"joined"}, attached.TaskIDs)
		})
	}
}

func TestDaprRunStoreConflictRetryBudget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		conflicts int
		cancel    bool
	}{
		{"commits on attempt eight", 7, false},
		{"exhausted after attempt eight", 8, false},
		{"cancel during first conflict", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := runStateRecord("base", "Baseline")
			spy := &runStateSpy{item: runStateItem("rival-0", runSnapshotBytes(t, 1, base))}
			s := useRunStore(t, NewDaprRunStore(spy, RunStoreConfig{}))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rivalRuns := []client.RunRecord{base}
			spy.onSave = func(attempt int) error {
				if attempt <= tc.conflicts {
					id := fmt.Sprintf("rival-%d", attempt)
					rivalRuns = append(rivalRuns, runStateRecord(id, "Concurrent write"))
					spy.item = runStateItem(id, runSnapshotBytes(t, 1, rivalRuns...))
					if tc.cancel {
						cancel()
					}
				}
				return nil
			}
			got, err := s.Upsert(ctx, richRunRequest("target"), true)
			attempts := 8
			switch {
			case tc.cancel:
				attempts = 1
				require.ErrorIs(t, err, context.Canceled)
			case tc.conflicts == 8:
				require.Error(t, err)
			default:
				require.NoError(t, err)
				require.Equal(t, "target", got.RunID)
			}
			require.Len(t, spy.reads, attempts)
			require.Len(t, spy.writes, attempts)
			for i := range attempts {
				tag := fmt.Sprintf("rival-%d", i)
				require.Equal(t, tag, spy.reads[i], "retry must reload the new revision")
				require.Equal(t, &daprclient.ETag{Value: tag}, spy.writes[i].Etag)
			}
			ids := listedRunIDs(rivalRuns)
			if !tc.cancel && tc.conflicts < 8 {
				ids = append(ids, "target")
			}
			require.ElementsMatch(t, ids, listedRunIDs(mustListRuns(t, s)), "a retry must not overwrite concurrent runs or publish a failed candidate")
		})
	}
}

func TestDaprRunStoreStopsOnDeterministicErrors(t *testing.T) {
	seed := runStateRecord("stable", "Committed")
	for _, sentinel := range []error{ErrRunNamespaceConflict, ErrInvalidRunRecord, ErrRunPayloadTooLarge} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			raw := runSnapshotBytes(t, 1, seed)
			spy := &runStateSpy{item: runStateItem("stable", raw)}
			s := useRunStore(t, NewDaprRunStore(spy, RunStoreConfig{}))
			spy.onSave = func(int) error { return fmt.Errorf("etag write rejected: %w", sentinel) }
			_, err := s.Upsert(t.Context(), richRunRequest(seed.RunID), true)
			require.ErrorIs(t, err, sentinel, "deterministic errors take precedence over retryable ETag text")
			require.Len(t, spy.reads, 1)
			require.Len(t, spy.writes, 1)
			require.Equal(t, raw, spy.item.Value)
			require.Equal(t, seed, mustGetRun(t, s, seed.RunID))
		})
	}
	t.Run("local validation and ownership", func(t *testing.T) {
		spy := &runStateSpy{item: runStateItem("stable", runSnapshotBytes(t, 1, seed))}
		s := useRunStore(t, NewDaprRunStore(spy, RunStoreConfig{}))
		_, err := s.Upsert(t.Context(), client.UpsertRunRequest{RunID: "a/b", Namespace: seed.Namespace}, true)
		requireInvalidRun(t, err)
		require.LessOrEqual(t, len(spy.reads), 1)
		spy.reads = nil
		_, err = s.AttachTasks(t.Context(), model.RunRef{RunID: seed.RunID}, "team-b", nil)
		require.ErrorIs(t, err, ErrRunNamespaceConflict)
		require.Len(t, spy.reads, 1)
		require.Empty(t, spy.writes)
	})
	t.Run("already canceled", func(t *testing.T) {
		spy := &runStateSpy{}
		s := useRunStore(t, NewDaprRunStore(spy, RunStoreConfig{}))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := s.AttachTasks(ctx, model.RunRef{RunID: seed.RunID}, seed.Namespace, []string{"task"})
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, spy.reads)
		require.Empty(t, spy.writes)
	})
}

func TestDaprRunStoreETagCache(t *testing.T) {
	t.Run("unchanged nonempty tag reuses cache", func(t *testing.T) {
		seed := runStateRecord("cached", "Warm")
		spy := &runStateSpy{item: runStateItem("same", runSnapshotBytes(t, 1, seed))}
		s := useRunStore(t, NewDaprRunStore(spy, RunStoreConfig{}))
		require.Equal(t, seed, mustGetRun(t, s, seed.RunID))
		spy.item = runStateItem("same", []byte("not JSON"))
		require.Equal(t, []client.RunRecord{seed}, mustListRuns(t, s))
		require.Equal(t, seed, mustGetRun(t, s, seed.RunID))
		require.Equal(t, []string{"same", "same", "same"}, spy.reads)
	})
	t.Run("empty ETag never hits cache", func(t *testing.T) {
		seed := runStateRecord("cached", "Before")
		spy := &runStateSpy{item: runStateItem("", runSnapshotBytes(t, 1, seed))}
		s := useRunStore(t, NewDaprRunStore(spy, RunStoreConfig{}))
		require.Equal(t, []client.RunRecord{seed}, mustListRuns(t, s))
		seed.DisplayName = "After"
		spy.item = runStateItem("", runSnapshotBytes(t, 1, seed))
		require.Equal(t, seed, mustGetRun(t, s, seed.RunID))
	})
	t.Run("success invalidates cached tag before next read", testDaprRunWriteInvalidatesCache)
	for _, missing := range []struct {
		name string
		item *daprclient.StateItem
	}{
		{"missing item", nil}, {"zero item", &daprclient.StateItem{}}, {"empty value with same tag", runStateItem("same", []byte{})},
	} {
		t.Run(missing.name, func(t *testing.T) {
			t.Run("Get", func(t *testing.T) { testDaprRunEmptyRead(t, missing.item, false) })
			t.Run("List", func(t *testing.T) { testDaprRunEmptyRead(t, missing.item, true) })
		})
	}
}

func testDaprRunWriteInvalidatesCache(t *testing.T) {
	for _, byAttach := range []bool{false, true} {
		t.Run(fmt.Sprintf("attach=%t", byAttach), func(t *testing.T) {
			seed := runStateRecord("cached", "Before")
			spy := &runStateSpy{item: runStateItem("same", runSnapshotBytes(t, 1, seed))}
			s := useRunStore(t, NewDaprRunStore(spy, RunStoreConfig{}))
			require.Equal(t, seed, mustGetRun(t, s, seed.RunID))
			var committed client.RunRecord
			if byAttach {
				committed = mustAttachRun(t, s, model.RunRef{RunID: seed.RunID}, seed.Namespace, []string{"joined"})
			} else {
				committed = mustUpsertRun(t, s, richRunRequest(seed.RunID), true)
			}
			require.Len(t, spy.writes, 1)
			// Reuse the old tag on the next read to distinguish explicit invalidation
			// from a normal cache miss caused by an automatically incremented tag.
			withExternalUpdate := committed
			withExternalUpdate.DisplayName = "Fresh from state service"
			spy.item = runStateItem("same", runSnapshotBytes(t, 1, withExternalUpdate))
			require.Equal(t, withExternalUpdate, mustGetRun(t, s, seed.RunID))
			require.Equal(t, []client.RunRecord{withExternalUpdate}, mustListRuns(t, s))
		})
	}
}

func testDaprRunEmptyRead(t *testing.T, empty *daprclient.StateItem, usingList bool) {
	seed := runStateRecord("cached", "Before empty read")
	spy := &runStateSpy{item: runStateItem("same", runSnapshotBytes(t, 1, seed))}
	s := useRunStore(t, NewDaprRunStore(spy, RunStoreConfig{}))
	require.Equal(t, seed, mustGetRun(t, s, seed.RunID))
	spy.item = empty
	if usingList {
		require.Empty(t, mustListRuns(t, s))
	} else {
		requireMissingRun(t, s, seed.RunID)
	}
	seed.DisplayName = "After empty read"
	spy.item = runStateItem("same", runSnapshotBytes(t, 1, seed))
	// Restoring the old tag must not resurrect the old cached value.
	if usingList {
		require.Equal(t, seed, mustGetRun(t, s, seed.RunID))
	} else {
		require.Equal(t, []client.RunRecord{seed}, mustListRuns(t, s))
	}
}

func TestDaprRunStoreMaxRuns(t *testing.T) {
	for _, tc := range []struct {
		name        string
		config, cap int
	}{
		{"configured cap", 2, 2},
		{"default cap", 0, 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := runTestTime()
			cfg := RunStoreConfig{MaxRuns: tc.config, Clock: func() time.Time { return now }}
			seed := make([]client.RunRecord, tc.cap)
			for i := range seed {
				seed[i] = runStateRecord(fmt.Sprintf("existing-%04d", i), "Existing")
				seed[i].UpdatedAt = now.Add(time.Duration(i+1) * time.Minute).UTC()
			}
			spy := &runStateSpy{item: runStateItem("seed", runSnapshotBytes(t, 1, seed...))}
			s := useRunStore(t, NewDaprRunStore(spy, cfg))
			// Current write has the oldest timestamp and must still survive.
			mustUpsertRun(t, s, richRunRequest("current"), true)
			require.Len(t, spy.writes, 1)
			stored := decodeRunStateWrite(t, spy.writes[0])
			require.Len(t, stored, tc.cap)
			want := append(listedRunIDs(seed[1:]), "current")
			require.ElementsMatch(t, want, listedRunIDs(stored))
			requireMissingRun(t, s, seed[0].RunID)
			require.Equal(t, "current", mustGetRun(t, s, "current").RunID)
		})
	}
}

func TestDaprRunStoreMaxRunsEvictsLeastRecentlyUpdated(t *testing.T) {
	a, b := runStateRecord("a", "Updated"), runStateRecord("b", "Unchanged")
	b.CreatedAt = a.CreatedAt.Add(time.Minute)
	b.UpdatedAt = b.CreatedAt
	a.UpdatedAt = b.UpdatedAt.Add(time.Minute)
	now := a.UpdatedAt.Add(time.Minute)
	// A is first in the snapshot and was created first, but B is least recently updated.
	spy := &runStateSpy{item: runStateItem("seed", runSnapshotBytes(t, 1, a, b))}
	cfg := RunStoreConfig{MaxRuns: 2, Clock: func() time.Time { return now }}
	s := useRunStore(t, NewDaprRunStore(spy, cfg))
	mustUpsertRun(t, s, client.UpsertRunRequest{RunID: "c", Namespace: a.Namespace}, false)

	require.Len(t, spy.writes, 1)
	stored := decodeRunStateWrite(t, spy.writes[0])
	require.ElementsMatch(t, []string{"a", "c"}, listedRunIDs(stored))
}

func decodeRunStateWrite(t *testing.T, write daprclient.SetStateItem) []client.RunRecord {
	t.Helper()
	var snapshot runTestSnapshot
	require.NoError(t, json.Unmarshal(write.Value, &snapshot))
	return snapshot.Runs
}

func TestDaprRunStorePrunesPayload(t *testing.T) {
	const defaultPayloadLimit = 3 << 20
	for _, tc := range []struct {
		name                  string
		configured, wireLimit int
		seedBytes, newBytes   int
		keepNewer             bool
	}{
		{"default 3 MiB drops oldest", 0, defaultPayloadLimit, 1100 << 10, 1100 << 10, true},
		{"default 3 MiB drops multiple older runs", 0, defaultPayloadLimit, 1100 << 10, 2200 << 10, false},
		{"custom payload limit", 2048, 2048, 680, 680, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := runTestTime()
			old, newer := runStateRecord("old", "Old"), runStateRecord("newer", "Newer")
			old.CreatedAt = newer.CreatedAt.Add(time.Minute)
			old.UpdatedAt, newer.UpdatedAt = old.CreatedAt, old.CreatedAt.Add(time.Minute)
			old.TaskIDs = []string{strings.Repeat("o", tc.seedBytes)}
			newer.TaskIDs = []string{strings.Repeat("n", tc.seedBytes)}
			// The first-created and first-encoded run is also the most recently updated.
			base := runSnapshotBytes(t, 1, newer, old)
			require.LessOrEqual(t, len(base), tc.wireLimit)
			spy := &runStateSpy{item: runStateItem("seed", base)}
			cfg := RunStoreConfig{MaxPayloadBytes: tc.configured, Clock: func() time.Time { return now }}
			s := useRunStore(t, NewDaprRunStore(spy, cfg))
			newTasks := []string{strings.Repeat("c", tc.newBytes)}
			current := mustAttachRun(t, s, model.RunRef{RunID: "current"}, "team-a", newTasks)
			require.Equal(t, newTasks, current.TaskIDs)
			require.Greater(t, len(runSnapshotBytes(t, 1, old, newer, current)), tc.wireLimit)
			require.Len(t, spy.writes, 1)
			require.LessOrEqual(t, len(spy.writes[0].Value), tc.wireLimit)
			stored := decodeRunStateWrite(t, spy.writes[0])
			want := []string{"current"}
			if tc.keepNewer {
				want = []string{"newer", "current"}
			}
			require.ElementsMatch(t, want, listedRunIDs(stored))
			require.Equal(t, want, listedRunIDs(mustListRuns(t, s)))
			require.Equal(t, newTasks, mustGetRun(t, s, "current").TaskIDs)
		})
	}
}

func TestDaprRunStoreDefaultPayloadBoundary(t *testing.T) {
	const limit = 3 << 20
	now := runTestTime().UTC()
	record := runStateRecord("boundary", "")
	record.TaskIDs = []string{"x"}
	// Subtract all wire overhead, including the snapshot wrapper and timestamps.
	overhead := len(runSnapshotBytes(t, 1, record)) - len(record.TaskIDs[0])
	for _, tc := range []struct {
		name string
		size int
	}{
		{"exact limit", limit},
		{"one byte over", limit + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sized := record
			sized.TaskIDs = []string{strings.Repeat("x", tc.size-overhead)}
			require.Len(t, runSnapshotBytes(t, 1, sized), tc.size)

			spy := &runStateSpy{}
			cfg := RunStoreConfig{Clock: func() time.Time { return now }}
			s := useRunStore(t, NewDaprRunStore(spy, cfg))
			_, err := s.AttachTasks(t.Context(), model.RunRef{RunID: sized.RunID}, sized.Namespace, sized.TaskIDs)
			if tc.size > limit {
				require.ErrorIs(t, err, ErrRunPayloadTooLarge)
				require.Empty(t, spy.writes)
				require.Nil(t, spy.item)
				return
			}
			require.NoError(t, err)
			require.Len(t, spy.writes, 1)
			require.Len(t, spy.writes[0].Value, limit)
		})
	}
}

func TestDaprRunStoreOversizedSingleRunLeavesStateIntact(t *testing.T) {
	stable := runStateRecord("stable", "Committed")
	neighbor := runStateRecord("neighbor", "Other committed run")
	raw := runSnapshotBytes(t, 1, stable, neighbor)
	spy := &runStateSpy{item: runStateItem("seed", raw)}
	s := useRunStore(t, NewDaprRunStore(spy, RunStoreConfig{}))
	require.Equal(t, stable, mustGetRun(t, s, stable.RunID)) // warm the cache before failure
	spy.reads = nil
	_, err := s.AttachTasks(t.Context(), model.RunRef{RunID: stable.RunID}, stable.Namespace, []string{strings.Repeat("x", 3<<20)})
	require.ErrorIs(t, err, ErrRunPayloadTooLarge)
	require.Len(t, spy.reads, 1)
	require.Empty(t, spy.writes, "a failed candidate must not persist eviction of the neighbor")
	require.Equal(t, raw, spy.item.Value)
	require.ElementsMatch(t, []client.RunRecord{stable, neighbor}, mustListRuns(t, s))
}

func TestRunTopologyDTOJSON(t *testing.T) {
	stamp := time.Date(2026, 5, 1, 7, 0, 0, 0, time.UTC)
	response := client.RunTopologyResponse{
		Run: client.RunSummary{
			RunRecord: client.RunRecord{RunID: "run-1", Namespace: "team-a", CreatedAt: stamp, UpdatedAt: stamp},
			Status:    "QUEUED", TaskCounts: map[string]int{"PLANNED": 1},
		},
		Nodes: []client.TopologyNode{{TaskID: "child", Planned: true, Status: client.RunNodeStatusPlanned,
			SchemaRef: "compute/prepare", StageSnapshot: json.RawMessage(`{"phase":"prepare"}`), CreatedAt: stamp, UpdatedAt: stamp}},
		Edges: []client.TopologyEdge{
			{From: "upstream", To: "child", EdgeKind: client.TopologyEdgeScheduling, Condition: "on_ready"},
			{From: "parent", To: "child", EdgeKind: client.TopologyEdgeLogical},
		},
	}
	wire, err := json.Marshal(response)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"run":{"run_id":"run-1","namespace":"team-a","created_at":"2026-05-01T07:00:00Z","updated_at":"2026-05-01T07:00:00Z","status":"QUEUED","task_counts":{"PLANNED":1}},
		"nodes":[{"task_id":"child","planned":true,"status":"PLANNED","schema_ref":"compute/prepare","stage_snapshot":{"phase":"prepare"},"created_at":"2026-05-01T07:00:00Z","updated_at":"2026-05-01T07:00:00Z"}],
		"edges":[{"from":"upstream","to":"child","edge_kind":"scheduling","condition":"on_ready"},{"from":"parent","to":"child","edge_kind":"logical"}]
	}`, string(wire))
	wire, err = json.Marshal(client.ListRunsResponse{Runs: []client.RunSummary{}})
	require.NoError(t, err)
	require.JSONEq(t, `{"runs":[]}`, string(wire))
}

type runStoreObservation struct {
	snapshot func() []byte
	saves    func() int
}

func runStoreSnapshotBytes(obs runStoreObservation) []byte {
	if obs.snapshot == nil {
		return nil
	}
	return obs.snapshot()
}

func runStoreSaveCount(obs runStoreObservation) int {
	if obs.saves == nil {
		return 0
	}
	return obs.saves()
}

func TestRunStoreEmptyAttachReplayIsNoOp(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		now := runTestTime()
		s := useRunStore(t, NewMemoryRunStore(RunStoreConfig{Clock: func() time.Time { return now }}))
		assertEmptyAttachReplayNoOp(t, s, &now, runStoreObservation{})
		assertEmptyAttachCreatesAndBackfillsOnce(t, s, &now, runStoreObservation{})
	})
	t.Run("file", func(t *testing.T) {
		now := runTestTime()
		path := filepath.Join(t.TempDir(), "runs.json")
		s := openTestFileRunStore(t, path, RunStoreConfig{Clock: func() time.Time { return now }})
		obs := runStoreObservation{snapshot: func() []byte {
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			return raw
		}}
		assertEmptyAttachReplayNoOp(t, s, &now, obs)
		assertEmptyAttachCreatesAndBackfillsOnce(t, s, &now, obs)
	})
	t.Run("dapr", func(t *testing.T) {
		now := runTestTime()
		spy := &runStateSpy{}
		s := useRunStore(t, NewDaprRunStore(spy, RunStoreConfig{Clock: func() time.Time { return now }}))
		obs := runStoreObservation{
			snapshot: func() []byte {
				spy.mu.Lock()
				defer spy.mu.Unlock()
				if spy.item == nil {
					return nil
				}
				return bytes.Clone(spy.item.Value)
			},
			saves: func() int {
				spy.mu.Lock()
				defer spy.mu.Unlock()
				return len(spy.writes)
			},
		}
		assertEmptyAttachReplayNoOp(t, s, &now, obs)
		assertEmptyAttachCreatesAndBackfillsOnce(t, s, &now, obs)
	})
}

func assertEmptyAttachReplayNoOp(t *testing.T, s RunStore, now *time.Time, obs runStoreObservation) {
	t.Helper()
	refA := model.RunRef{RunID: "run-a", Service: "compute"}
	refB := model.RunRef{RunID: "run-b"}
	beforeA := mustAttachRun(t, s, refA, "team-a", nil)
	*now = now.Add(time.Minute)
	mustAttachRun(t, s, refB, "team-a", nil)
	*now = now.Add(time.Minute)
	snapBefore := runStoreSnapshotBytes(obs)
	savesBefore := runStoreSaveCount(obs)
	for _, tasks := range [][]string{nil, []string{}} {
		got := mustAttachRun(t, s, refA, "team-a", tasks)
		require.Equal(t, beforeA, got)
	}
	runs := mustListRuns(t, s)
	require.Equal(t, []string{"run-b", "run-a"}, listedRunIDs(runs))
	require.Equal(t, beforeA, runs[1])
	if obs.snapshot != nil {
		require.Equal(t, snapBefore, obs.snapshot(), "no-op replay must not rewrite snapshot")
	}
	if obs.saves != nil {
		require.Equal(t, savesBefore, obs.saves(), "no-op replay must not save")
	}
	got := mustAttachRun(t, s, refA, "team-a", nil)
	got.Service = "mutated-return"
	require.Equal(t, beforeA, mustGetRun(t, s, "run-a"), "no-op replay must return an isolated copy")
}

func assertEmptyAttachCreatesAndBackfillsOnce(t *testing.T, s RunStore, now *time.Time, obs runStoreObservation) {
	t.Helper()
	created := mustAttachRun(t, s, model.RunRef{RunID: "created-empty", Service: "compute"}, "team-a", nil)
	require.Equal(t, "created-empty", created.RunID)
	require.Equal(t, "compute", created.Service)
	require.Empty(t, created.TaskIDs)
	require.True(t, now.Equal(created.CreatedAt))
	requireRunClock(t, *now, created.UpdatedAt)
	require.Equal(t, created, mustGetRun(t, s, "created-empty"))

	*now = now.Add(time.Minute)
	bare := mustAttachRun(t, s, model.RunRef{RunID: "bare"}, "team-a", []string{})
	require.Empty(t, bare.Service)
	require.Empty(t, bare.RunKind)
	require.Empty(t, bare.DisplayName)

	*now = now.Add(time.Minute)
	backfilled := mustAttachRun(t, s, model.RunRef{RunID: "bare", Service: "compute", RunKind: "batch", DisplayName: "Bare Run"}, "team-a", nil)
	require.Equal(t, "compute", backfilled.Service)
	require.Equal(t, "batch", backfilled.RunKind)
	require.Equal(t, "Bare Run", backfilled.DisplayName)
	require.True(t, now.Equal(backfilled.UpdatedAt))
	require.True(t, bare.CreatedAt.Equal(backfilled.CreatedAt))

	*now = now.Add(time.Minute)
	snapBefore := runStoreSnapshotBytes(obs)
	savesBefore := runStoreSaveCount(obs)
	replay := mustAttachRun(t, s, model.RunRef{RunID: "bare", Service: "ignored", RunKind: "ignored", DisplayName: "ignored"}, "team-a", []string{})
	require.Equal(t, backfilled, replay)
	require.Equal(t, backfilled, mustGetRun(t, s, "bare"))
	if obs.snapshot != nil {
		require.Equal(t, snapBefore, obs.snapshot(), "backfilled replay must not rewrite snapshot")
	}
	if obs.saves != nil {
		require.Equal(t, savesBefore, obs.saves(), "backfilled replay must not save")
	}
}

func TestFileRunStoreRejectsBlankSnapshot(t *testing.T) {
	for _, tc := range []struct{ name, contents string }{
		{"zero bytes", ""},
		{"whitespace only", " \r\n\t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runs.json")
			fixture := []byte(tc.contents)
			require.NoError(t, os.WriteFile(path, fixture, 0o600))
			s, err := NewFileRunStore(path, RunStoreConfig{})
			if s != nil {
				t.Cleanup(func() { require.NoError(t, s.Close()) })
			}
			require.Error(t, err)
			require.Nil(t, s)
			remaining, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			require.Equal(t, fixture, remaining, "a failed load must not rewrite the file")
		})
	}
	t.Run("missing path initializes empty store", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing.json")
		s, err := NewFileRunStore(path, RunStoreConfig{})
		require.NoError(t, err)
		require.NotNil(t, s)
		t.Cleanup(func() { require.NoError(t, s.Close()) })
		list, err := s.List(t.Context())
		require.NoError(t, err)
		require.NotNil(t, list)
		require.Empty(t, list)
	})
}

func TestDaprRunStoreRejectsWhitespaceSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value []byte
	}{
		{"whitespace only", []byte(" \r\n\t")},
		{"unversioned object", []byte("{}")},
		{"truncated json", []byte("{")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &runStateSpy{item: runStateItem("seed", bytes.Clone(tc.value))}
			s := useRunStore(t, NewDaprRunStore(spy, RunStoreConfig{}))
			_, found, err := s.Get(t.Context(), "run-1")
			require.Error(t, err)
			require.False(t, found)
			_, err = s.List(t.Context())
			require.Error(t, err)
			_, err = s.Upsert(t.Context(), richRunRequest("run-1"), true)
			require.Error(t, err)
			_, err = s.AttachTasks(t.Context(), model.RunRef{RunID: "run-1"}, "team-a", nil)
			require.Error(t, err)
			require.Empty(t, spy.writes, "corrupt state must not be overwritten")
			require.Equal(t, tc.value, spy.item.Value)
		})
	}
	t.Run("zero-length value initializes empty", func(t *testing.T) {
		spy := &runStateSpy{item: runStateItem("seed", nil)}
		s := useRunStore(t, NewDaprRunStore(spy, RunStoreConfig{}))
		require.Empty(t, mustListRuns(t, s))
		created := mustUpsertRun(t, s, richRunRequest("fresh"), true)
		require.Equal(t, "fresh", created.RunID)
		require.Len(t, spy.writes, 1)
	})
}

func TestDaprRunStoreBoundedEncodingMatchesSharedSnapshotEncoder(t *testing.T) {
	store := &DaprRunStore{cfg: normalizeRunStoreConfig(RunStoreConfig{})}
	now := runTestTime().UTC()
	items := map[string]client.RunRecord{
		"a": {RunID: "a", Namespace: "team-a", CreatedAt: now, UpdatedAt: now, Labels: map[string]string{"k": "v"}, TaskIDs: []string{"t1"}},
		"b": {RunID: "b", Namespace: "team-a", CreatedAt: now.Add(time.Minute), UpdatedAt: now.Add(time.Minute)},
	}
	for _, tc := range []struct {
		name  string
		items map[string]client.RunRecord
	}{
		{"empty", nil},
		{"multiple", items},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := store.encodeBoundedRunState(tc.items, "a")
			require.NoError(t, err)
			want, err := encodeRunSnapshot(tc.items)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

func TestDaprRunStorePruningAllocationBudget(t *testing.T) {
	at := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	old := make([]client.RunRecord, defaultRunStoreMaxRuns)
	for i := range old {
		old[i] = client.RunRecord{
			RunID:     fmt.Sprintf("run-%04d", i),
			Namespace: "team-a",
			Labels:    map[string]string{"description": strings.Repeat("x", 2000)},
			CreatedAt: at,
			UpdatedAt: at.Add(time.Duration(i) * time.Second),
		}
	}
	payload := runSnapshotBytes(t, 1, old...)
	require.LessOrEqual(t, len(payload), defaultRunStoreMaxPayloadBytes)
	dep, parents := make([]string, runStoreMaxTaskLinkItems), make([]string, runStoreMaxTaskLinkItems)
	for i := range dep {
		dep[i] = fmt.Sprintf("dependency-%02d-%s", i, strings.Repeat("d", 70))
		parents[i] = fmt.Sprintf("parent-%02d-%s", i, strings.Repeat("p", 74))
	}
	plan := make([]client.PlannedNode, runStoreMaxPlannedNodes)
	for i := range plan {
		plan[i] = client.PlannedNode{TaskID: fmt.Sprintf("planned-%03d", i), DependsOn: dep, ParentTaskIDs: parents}
	}
	spy := &runStateSpy{item: runStateItem("seed", payload)}
	store := useRunStore(t, NewDaprRunStore(spy, RunStoreConfig{Clock: func() time.Time { return at.Add(time.Hour) }}))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	created, err := store.Upsert(t.Context(), client.UpsertRunRequest{
		RunID:        "planned-run",
		Namespace:    "team-a",
		PlannedNodes: plan,
	}, true)
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	require.Len(t, spy.writes, 1, "pruning must persist exactly one snapshot")
	require.LessOrEqual(t, len(spy.writes[0].Value), defaultRunStoreMaxPayloadBytes)
	allocated := after.TotalAlloc - before.TotalAlloc
	require.Less(t, allocated, uint64(128<<20), "allocated %.1f MiB to save %.2f MiB",
		float64(allocated)/(1<<20), float64(len(spy.writes[0].Value))/(1<<20))
	stored := decodeRunStateWrite(t, spy.writes[0])
	require.NotEmpty(t, stored)
	require.Equal(t, created, stored[0])
	require.Equal(t, plan, stored[0].PlannedNodes)
	require.Equal(t, expectedPrunedRunIDs(t, created, old, defaultRunStoreMaxPayloadBytes), listedRunIDs(stored))
	require.Equal(t, listedRunIDs(stored), listedRunIDs(mustListRuns(t, store)))
}

func expectedPrunedRunIDs(t *testing.T, current client.RunRecord, old []client.RunRecord, limit int) []string {
	t.Helper()
	ordered := make([]client.RunRecord, 0, len(old)+1)
	ordered = append(ordered, current)
	for i := len(old) - 1; i >= 0; i-- {
		ordered = append(ordered, old[i])
	}
	empty, err := encodeRunRecords([]client.RunRecord{})
	require.NoError(t, err)
	encoded := make([][]byte, len(ordered))
	for i := range ordered {
		raw, err := json.Marshal(ordered[i])
		require.NoError(t, err)
		encoded[i] = raw
	}
	total := len(empty) + len(encoded[0])
	keep := 1
	for keep < len(encoded) {
		next := total + len(encoded[keep]) + 1
		if next > limit {
			break
		}
		total = next
		keep++
	}
	raw, err := encodeRunRecords(ordered[:keep])
	require.NoError(t, err)
	require.Len(t, raw, total)
	require.LessOrEqual(t, len(raw), limit)
	if keep < len(encoded) {
		rawNext, err := encodeRunRecords(ordered[:keep+1])
		require.NoError(t, err)
		require.Greater(t, len(rawNext), limit)
	}
	ids := make([]string, keep)
	for i := 0; i < keep; i++ {
		ids[i] = ordered[i].RunID
	}
	return ids
}

func TestRunStoreRejectsInvalidUTF8Identifiers(t *testing.T) {
	backends := []struct {
		name string
		open func(*testing.T, *time.Time) RunStore
	}{
		{"memory", func(t *testing.T, now *time.Time) RunStore {
			return useRunStore(t, NewMemoryRunStore(RunStoreConfig{Clock: func() time.Time { return *now }}))
		}},
		{"file", func(t *testing.T, now *time.Time) RunStore {
			return openTestFileRunStore(t, filepath.Join(t.TempDir(), "runs.json"), RunStoreConfig{Clock: func() time.Time { return *now }})
		}},
		{"dapr", func(t *testing.T, now *time.Time) RunStore {
			return useRunStore(t, NewDaprRunStore(&runStateSpy{}, RunStoreConfig{Clock: func() time.Time { return *now }}))
		}},
	}
	badIDs := []string{"file-\xf6", "file-\xf8"}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			now := runTestTime()
			s := backend.open(t, &now)
			seed := richRunRequest("utf8-seed")
			mustUpsertRun(t, s, seed, true)
			before := mustGetRun(t, s, seed.RunID)
			for _, badID := range badIDs {
				cases := []struct {
					name string
					run  func() error
				}{
					{"planned task_id", func() error {
						req := client.UpsertRunRequest{RunID: seed.RunID, Namespace: seed.Namespace, PlannedNodes: []client.PlannedNode{{TaskID: badID}}}
						_, err := s.Upsert(t.Context(), req, false)
						return err
					}},
					{"planned depends_on", func() error {
						req := client.UpsertRunRequest{RunID: seed.RunID, Namespace: seed.Namespace, PlannedNodes: []client.PlannedNode{{TaskID: "planned", DependsOn: []string{badID}}}}
						_, err := s.Upsert(t.Context(), req, false)
						return err
					}},
					{"planned parent_task_ids", func() error {
						req := client.UpsertRunRequest{RunID: seed.RunID, Namespace: seed.Namespace, PlannedNodes: []client.PlannedNode{{TaskID: "planned", ParentTaskIDs: []string{badID}}}}
						_, err := s.Upsert(t.Context(), req, false)
						return err
					}},
					{"attached task_id", func() error {
						_, err := s.AttachTasks(t.Context(), model.RunRef{RunID: seed.RunID}, seed.Namespace, []string{badID})
						return err
					}},
				}
				for _, tc := range cases {
					t.Run(tc.name+"/"+fmt.Sprintf("%x", badID[len(badID)-1]), func(t *testing.T) {
						requireInvalidRun(t, tc.run())
						require.Equal(t, before, mustGetRun(t, s, seed.RunID))
						require.Equal(t, []client.RunRecord{before}, mustListRuns(t, s))
					})
				}
			}
			t.Run("distinct invalid IDs rejected as a batch", func(t *testing.T) {
				req := client.UpsertRunRequest{RunID: seed.RunID, Namespace: seed.Namespace, PlannedNodes: []client.PlannedNode{{TaskID: badIDs[0]}, {TaskID: badIDs[1]}}}
				_, err := s.Upsert(t.Context(), req, false)
				requireInvalidRun(t, err)
				_, err = s.AttachTasks(t.Context(), model.RunRef{RunID: seed.RunID}, seed.Namespace, badIDs)
				requireInvalidRun(t, err)
				require.Equal(t, before, mustGetRun(t, s, seed.RunID))
				require.Equal(t, []client.RunRecord{before}, mustListRuns(t, s))
			})
		})
	}
}

func TestRunStoreValidUnicodeIdentifiersRoundTrip(t *testing.T) {
	now := runTestTime()
	cfg := RunStoreConfig{Clock: func() time.Time { return now }}
	plannedID := "计划-�-file"
	depID := "依赖-�-upstream"
	parentID := "父-�-parent"
	taskID := "任务-�-attached"
	req := client.UpsertRunRequest{
		RunID:     "unicode-run",
		Namespace: "team-a",
		PlannedNodes: []client.PlannedNode{{
			TaskID:        plannedID,
			DependsOn:     []string{depID},
			ParentTaskIDs: []string{parentID},
		}},
	}
	want := func(s RunStore) {
		t.Helper()
		got := mustGetRun(t, s, req.RunID)
		require.Equal(t, req.PlannedNodes, got.PlannedNodes)
		require.Equal(t, []string{taskID}, got.TaskIDs)
		require.Equal(t, []string{req.RunID}, listedRunIDs(mustListRuns(t, s)))
	}
	t.Run("file reopen", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "runs.json")
		first, err := NewFileRunStore(path, cfg)
		require.NoError(t, err)
		mustUpsertRun(t, first, req, true)
		mustAttachRun(t, first, model.RunRef{RunID: req.RunID}, req.Namespace, []string{taskID})
		require.NoError(t, first.Close())
		second, err := NewFileRunStore(path, cfg)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, second.Close()) })
		want(second)
	})
	t.Run("fresh dapr store", func(t *testing.T) {
		spy := &runStateSpy{}
		first := useRunStore(t, NewDaprRunStore(spy, cfg))
		mustUpsertRun(t, first, req, true)
		mustAttachRun(t, first, model.RunRef{RunID: req.RunID}, req.Namespace, []string{taskID})
		second := useRunStore(t, NewDaprRunStore(spy, cfg))
		want(second)
	})
}
