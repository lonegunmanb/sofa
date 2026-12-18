package task

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTaskEventBufferDeduplicatesAndReturnsNewestTail(t *testing.T) {
	buffer := NewTaskEventBuffer(8, 4)
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	for index, id := range []string{"e1", "e2", "e2", "e3", "e4", "e5"} {
		_, accepted := buffer.Append(TaskEvent{
			EventID:    id,
			TaskID:     "task-1",
			Generation: 2,
			Attempt:    1,
			LeaseID:    "lease-1",
			Type:       "harness.assistant_message",
			Payload:    json.RawMessage(`{"text":"hello"}`),
			CreatedAt:  now.Add(time.Duration(index) * time.Second),
		}, now)
		if id == "e2" && index == 2 {
			assert.False(t, accepted, "duplicate event_id must be dropped")
			continue
		}
		assert.True(t, accepted, "event %s must be accepted", id)
	}

	generation, events, truncated := buffer.List("task-1", 2, 2)
	assert.Equal(t, uint64(2), generation)
	assert.True(t, truncated)
	require.Len(t, events, 2)
	assert.Equal(t, "e4", events[0].EventID)
	assert.Equal(t, "e5", events[1].EventID)
}

func TestTaskEventBufferRejectsStaleGenerationAndAttempt(t *testing.T) {
	buffer := NewTaskEventBuffer(8, 16)
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	_, ok := buffer.Append(TaskEvent{EventID: "g1", TaskID: "t", Generation: 1, Attempt: 1, Type: "a"}, now)
	require.True(t, ok)
	_, ok = buffer.Append(TaskEvent{EventID: "g2", TaskID: "t", Generation: 2, Attempt: 1, Type: "b"}, now)
	require.True(t, ok)
	_, ok = buffer.Append(TaskEvent{EventID: "stale-gen", TaskID: "t", Generation: 1, Attempt: 2, Type: "c"}, now)
	assert.False(t, ok)
	_, ok = buffer.Append(TaskEvent{EventID: "a1", TaskID: "t", Generation: 2, Attempt: 2, Type: "d"}, now)
	require.True(t, ok)
	_, ok = buffer.Append(TaskEvent{EventID: "stale-attempt", TaskID: "t", Generation: 2, Attempt: 1, Type: "e"}, now)
	assert.False(t, ok)

	generation, events, _ := buffer.List("t", 0, 0)
	assert.Equal(t, uint64(2), generation)
	require.Len(t, events, 1)
	assert.Equal(t, "a1", events[0].EventID)

	otherGen, otherEvents, _ := buffer.List("other", 0, 10)
	assert.Zero(t, otherGen)
	assert.Empty(t, otherEvents, "tasks must be isolated")
}

func TestTaskEventBufferBoundsTasksAndEvents(t *testing.T) {
	buffer := NewTaskEventBuffer(2, 2)
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	for _, taskID := range []string{"t1", "t2", "t3"} {
		for index := 0; index < 3; index++ {
			_, ok := buffer.Append(TaskEvent{
				EventID:    taskID + "-" + string(rune('a'+index)),
				TaskID:     taskID,
				Generation: 1,
				Attempt:    1,
				Type:       "x",
			}, now)
			require.True(t, ok)
		}
	}
	_, oldEvents, _ := buffer.List("t1", 0, 10)
	assert.Empty(t, oldEvents, "oldest task must be evicted")
	_, t3Events, _ := buffer.List("t3", 0, 10)
	require.Len(t, t3Events, 2, "per-task history must stay bounded")
}

func TestTaskEventBufferRejectsMismatchedLeaseAndDuplicateID(t *testing.T) {
	buffer := NewTaskEventBuffer(4, 8)
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	_, ok := buffer.Append(TaskEvent{
		EventID: "l1", TaskID: "t", Generation: 1, Attempt: 2, LeaseID: "lease-a", Type: "a",
	}, now)
	require.True(t, ok)
	_, ok = buffer.Append(TaskEvent{
		EventID: "l2", TaskID: "t", Generation: 1, Attempt: 2, LeaseID: "lease-b", Type: "b",
	}, now)
	assert.False(t, ok, "same generation/attempt with a different lease must be rejected")
	_, ok = buffer.Append(TaskEvent{
		EventID: "l3", TaskID: "t", Generation: 1, Attempt: 2, LeaseID: "", Type: "c",
	}, now)
	assert.False(t, ok, "missing lease must not bypass the active lease fence")
	_, ok = buffer.Append(TaskEvent{
		EventID: "l1", TaskID: "t", Generation: 1, Attempt: 2, LeaseID: "lease-a", Type: "a",
	}, now)
	assert.False(t, ok, "duplicate event id must be rejected")

	_, events, _ := buffer.List("t", 1, 0)
	require.Len(t, events, 1)
	assert.Equal(t, "lease-a", events[0].LeaseID)
}

func TestListTaskEventsRespJSONCompatibility(t *testing.T) {
	resp := ListTaskEventsResp{
		TaskID:     "task-1",
		Generation: 1,
		Events: []TaskEvent{{
			EventID:    "e1",
			TaskID:     "task-1",
			Generation: 1,
			Type:       TaskEventTaskStarted,
			CreatedAt:  time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC),
		}},
	}
	raw, err := json.Marshal(resp)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.Equal(t, "task-1", decoded["task_id"])
	events, ok := decoded["events"].([]any)
	require.True(t, ok)
	require.Len(t, events, 1)
	assert.Equal(t, TopicTaskLogs, "nib.task.logs")
}
