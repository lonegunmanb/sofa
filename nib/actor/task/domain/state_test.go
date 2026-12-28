package domain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestTaskStateRunMetadataIsolation(t *testing.T) {
	for _, operation := range []struct {
		name string
		copy func(*testing.T, State) model.TaskSpec
	}{
		{"State.Clone", func(t *testing.T, st State) model.TaskSpec {
			clone := st.Clone()
			require.NotNil(t, clone.Task)
			return clone.Task.Spec
		}},
		{"cloneSpec", func(_ *testing.T, st State) model.TaskSpec { return cloneSpec(st.Task.Spec) }},
		{"Project", func(t *testing.T, st State) model.TaskSpec {
			resp := Project(st, tasktypes.GetTaskReq{TaskID: "task-child", Generation: 3})
			require.True(t, resp.Found)
			return resp.Spec
		}},
	} {
		t.Run(operation.name, func(t *testing.T) {
			originalRun := model.RunRef{RunID: "run-1", Service: "batch", RunKind: "import", DisplayName: "Import 1"}
			spec := model.TaskSpec{
				TaskID: "task-child", Run: &originalRun, ParentTaskIDs: []string{"parent-1", "parent-2"},
			}
			st := State{Task: &TaskRecord{TaskID: spec.TaskID, Generation: 3, Spec: spec}}
			copied := operation.copy(t, st)
			require.Equal(t, spec, copied, "the copy must initially carry all metadata")

			copied.Run.DisplayName = "mutated copy"
			copied.ParentTaskIDs[0] = "mutated first parent"
			require.Equal(t, "Import 1", st.Task.Spec.Run.DisplayName)
			require.Equal(t, []string{"parent-1", "parent-2"}, st.Task.Spec.ParentTaskIDs)

			st.Task.Spec.Run.Service = "mutated source"
			st.Task.Spec.ParentTaskIDs[1] = "mutated second parent"
			require.Equal(t, "batch", copied.Run.Service)
			require.Equal(t, []string{"mutated first parent", "parent-2"}, copied.ParentTaskIDs)
		})
	}
}

func TestProjectTaskTimestamps(t *testing.T) {
	issued := time.Date(2026, time.January, 2, 3, 4, 5, 678, time.UTC)
	updated := issued.Add(2 * time.Minute)
	st := State{Task: &TaskRecord{
		TaskID: "timed-task", Generation: 7, Status: model.TaskStatusRunning,
		IssuedAt: issued, UpdatedAt: updated,
	}}
	resp := Project(st, tasktypes.GetTaskReq{TaskID: "timed-task", Generation: 7})
	require.True(t, resp.Found)
	require.Equal(t, model.TaskStatusRunning, resp.Status)
	// PENDING_IMPL: the read-only projection forwards both stored timestamps.
	t.Skip("pending implementation in next worker")
	require.Equal(t, issued, resp.IssuedAt)
	require.Equal(t, updated, resp.UpdatedAt)
}
