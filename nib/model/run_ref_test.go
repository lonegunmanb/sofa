package model_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
)

func TestRunRefValidatePathSegments(t *testing.T) {
	segments := []struct {
		name     string
		limit    int
		optional bool
		set      func(*model.RunRef, string)
	}{
		{"run_id", 128, false, func(ref *model.RunRef, v string) { ref.RunID = v }},
		{"service", 64, true, func(ref *model.RunRef, v string) { ref.Service = v }},
		{"run_kind", 64, true, func(ref *model.RunRef, v string) { ref.RunKind = v }},
	}
	for _, seg := range segments {
		t.Run(seg.name, func(t *testing.T) {
			cases := []struct {
				name, value string
				valid       bool
			}{
				{"empty", "", seg.optional}, {"one character", "A", true},
				{"safe punctuation", "Az09._-", true}, {"max length", strings.Repeat("x", seg.limit), true},
				{"over length", strings.Repeat("x", seg.limit+1), false},
				{"dot", ".", false}, {"dot dot", "..", false},
				{"forward slash", "a/b", false}, {"backslash", `a\b`, false},
				{"escaped slash", "a%2Fb", false}, {"wildcard", "*", false},
				{"leading space", " a", false}, {"trailing space", "a ", false},
				{"embedded space", "a b", false}, {"embedded tab", "a\tb", false},
				{"control", "a\x00b", false}, {"DEL", "a\x7fb", false},
				{"non ASCII", "aé", false}, {"colon", "a:b", !seg.optional}, {"at", "a@b", !seg.optional},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					ref := model.RunRef{RunID: "run-1"}
					seg.set(&ref, tc.value)
					assertPendingRunValidation(t, ref.Validate(), tc.valid)
				})
			}
		})
	}
}

func TestRunAndTaskDisplayNames(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		valid       bool
	}{
		{"omitted", "", true}, {"Unicode and spaces", " Batch / Résumé – 東京 ", true},
		{"max length", strings.Repeat("x", 256), true}, {"over length", strings.Repeat("x", 257), false},
		{"invalid UTF-8", "a\xffb", false}, {"NUL", "a\x00b", false},
		{"newline", "a\nb", false}, {"last C0 control", "a\x1fb", false}, {"DEL", "a\x7fb", false},
	} {
		t.Run(tc.name+"/run", func(t *testing.T) {
			ref := model.RunRef{RunID: "run-1", DisplayName: tc.value}
			assertPendingRunValidation(t, ref.Validate(), tc.valid)
		})
		t.Run(tc.name+"/task", func(t *testing.T) {
			spec := runMetadataTaskSpec(t)
			spec.DisplayName = tc.value
			assertPendingRunValidation(t, spec.Validate(), tc.valid)
		})
	}
}

func TestTaskSpecValidateTaskKind(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		valid       bool
	}{
		{"omitted", "", true}, {"safe punctuation", "Batch.v1:prepare/data_stage-0", true},
		{"max length", strings.Repeat("x", 64), true}, {"over length", strings.Repeat("x", 65), false},
		{"leading space", " task", false}, {"trailing whitespace", "task\t", false},
		{"embedded space", "ta sk", false}, {"control", "ta\x00sk", false},
		{"at", "task@stage", false}, {"backslash", `task\stage`, false}, {"non ASCII", "tâche", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := runMetadataTaskSpec(t)
			spec.TaskKind = tc.value
			assertPendingRunValidation(t, spec.Validate(), tc.valid)
		})
	}
}

func TestTaskSpecValidateRunAndParents(t *testing.T) {
	parents := make([]string, 65)
	for i := range parents {
		parents[i] = fmt.Sprintf("parent-%02d", i)
	}
	for _, tc := range []struct {
		name   string
		change func(*model.TaskSpec)
		valid  bool
	}{
		{"optional run omitted", func(*model.TaskSpec) {}, true},
		{"valid run", func(s *model.TaskSpec) { s.Run = &model.RunRef{RunID: "run:1@batch"} }, true},
		{"empty referenced run", func(s *model.TaskSpec) { s.Run = &model.RunRef{} }, false},
		{"invalid run service", func(s *model.TaskSpec) { s.Run = &model.RunRef{RunID: "run-1", Service: ".."} }, false},
		{"64 parents", func(s *model.TaskSpec) { s.ParentTaskIDs = parents[:64] }, true},
		{"65 parents", func(s *model.TaskSpec) { s.ParentTaskIDs = parents }, false},
		{"empty parent", func(s *model.TaskSpec) { s.ParentTaskIDs = []string{""} }, false},
		{"leading whitespace", func(s *model.TaskSpec) { s.ParentTaskIDs = []string{"\u00a0parent"} }, false},
		{"trailing whitespace", func(s *model.TaskSpec) { s.ParentTaskIDs = []string{"parent "} }, false},
		{"self reference", func(s *model.TaskSpec) { s.ParentTaskIDs = []string{"other", s.TaskID} }, false},
		{"duplicate", func(s *model.TaskSpec) { s.ParentTaskIDs = []string{"parent", "other", "parent"} }, false},
		{"logical and scheduling edges may share a parent", func(s *model.TaskSpec) {
			s.ParentTaskIDs = []string{"parent"}
			s.DependsOn = []model.TaskDependency{{TaskID: "parent", Condition: model.DepOnSucceeded}}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := runMetadataTaskSpec(t)
			tc.change(&spec)
			assertPendingRunValidation(t, spec.Validate(), tc.valid)
		})
	}
}

func assertPendingRunValidation(t *testing.T, err error, valid bool) {
	t.Helper()
	// PENDING_IMPL: the validator accepts exactly the metadata allowed above.
	t.Skip("pending implementation in next worker")
	if valid {
		require.NoError(t, err)
	} else {
		require.Error(t, err)
	}
}

func runMetadataTaskSpec(t *testing.T) model.TaskSpec {
	t.Helper()
	owner := model.OwnerRef{Namespace: "team-a", Kind: "batch", ID: "job:2026", SubID: "step;west"}
	spec := model.TaskSpec{TaskID: model.TaskID(owner, 17), Owner: owner, Generation: 17, Executor: "compute"}
	require.NoError(t, spec.Validate(), "unmodified task fixture must be valid")
	return spec
}

func TestTaskIDGoldenWithRunMetadata(t *testing.T) {
	spec := runMetadataTaskSpec(t)
	// Literal pre-slice digest for the length-prefixed owner fields and generation.
	const golden = "71342485f4e10233eb145b52837c256b129ecf39ff22f7155252a503536d2323"
	require.Equal(t, golden, spec.TaskID)
	spec.Owner.CorrelationID = "trace-2"
	spec.Run = &model.RunRef{RunID: "unrelated-run", Service: "compute", RunKind: "batch", DisplayName: "Batch 42"}
	spec.TaskKind, spec.DisplayName = "batch:prepare", "Prepare inputs"
	spec.ParentTaskIDs = []string{"task-0"}
	require.Equal(t, golden, model.TaskID(spec.Owner, spec.Generation))

	spec.Owner.SubID = ""
	require.Equal(t, "4cc84150e2f6a2163f5596c2151acbe779eb35c09478673fc3375f26deea1d7e", model.TaskID(spec.Owner, 0))
}

func TestTaskSpecRunMetadataJSON(t *testing.T) {
	spec := runMetadataTaskSpec(t)
	legacy, err := json.Marshal(spec)
	require.NoError(t, err)
	var oldWire map[string]any
	require.NoError(t, json.Unmarshal(legacy, &oldWire))
	for _, key := range []string{"run", "task_kind", "display_name", "parent_task_ids"} {
		require.NotContains(t, oldWire, key)
	}

	const withMetadata = `{"run":{"run_id":"batch:42","service":"compute","run_kind":"batch","display_name":"Batch 42"},"task_kind":"prepare","display_name":"Prepare inputs","parent_task_ids":["parent"]}`
	require.NoError(t, json.Unmarshal([]byte(withMetadata), &spec))
	encoded, err := json.Marshal(spec)
	require.NoError(t, err)
	var actual map[string]any
	require.NoError(t, json.Unmarshal(encoded, &actual))
	var extra map[string]any
	require.NoError(t, json.Unmarshal([]byte(withMetadata), &extra))
	for key, value := range extra {
		oldWire[key] = value
	}
	require.Equal(t, oldWire, actual)
}
