package run

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestNibTerminalAdoptionSurfacesScrubbedFailureMessage(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		receiptMsg string
		reason     string
		want       string
	}{
		{
			name:       "receipt message preferred over reason",
			receiptMsg: "provider session failed: upstream 502 from gateway",
			reason:     "generic task actor reason",
			want:       "provider session failed: upstream 502 from gateway",
		},
		{
			name:   "reason fallback when receipt message is empty",
			reason: "task actor reported a scrubbed cause",
			want:   "task actor reported a scrubbed cause",
		},
		{
			name: "generic fallback only when both are empty",
			want: "nib task failed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runID := "run-terminal-error-" + tc.name
			now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
			issuedAt := now.Add(-time.Hour)
			taskID := nibTaskID(runID, "worker.w1", NibTaskRoleWorker, 1)
			sm := newProbeStateManager()
			sm.seed(t, runStateKey, persistedRunState{
				RunID: runID, Status: RunStatusRunning,
				Nodes: map[string]*nodeStateRecord{
					"worker.w1": {
						Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
						Status: node.StatusRunning, CurrentEpoch: 1, TaskID: taskID,
						Generation: 1, IssuedAt: issuedAt,
					},
				},
			})
			client := &nibTerminalTestClient{
				getFn: func(string, uint64) (*task.GetTaskResp, error) {
					return &task.GetTaskResp{
						Found: true, Status: model.TaskStatusFailed, Reason: tc.reason,
						Terminal: &task.TerminalReceipt{
							TaskID: taskID, Generation: 1, Status: model.TaskStatusFailed,
							OutcomeDigest: "digest-failure", ErrorMessage: tc.receiptMsg, FinishedAt: now,
						},
					}, nil
				},
			}
			opts := RunOptions{
				NibBridge: NewNibTaskBridge(client, func() time.Time { return now }),
				Clock:     func() time.Time { return now },
			}
			a := newProbeRunActor(t, runID, sm, opts)
			check := nibTerminalCheck{canonAddr: "worker.w1", taskID: taskID, generation: 1, issuedAt: issuedAt}
			changed, err := a.reconcileNibTerminalCheck(context.Background(), a.nibBridge(), check)
			require.NoError(t, err)
			assert.True(t, changed)

			cur, ok, err := a.loadStateLocked(context.Background())
			require.NoError(t, err)
			require.True(t, ok)
			rec := cur.Nodes["worker.w1"]
			require.NotNil(t, rec)
			assert.Equal(t, node.StatusFailed, rec.Status)
			assert.Equal(t, tc.want, rec.ErrorMessage)
			assert.Equal(t, RunStatusFailed, cur.Status)
			assert.Equal(t, fmt.Sprintf("node worker.w1 failed: %s", tc.want), cur.ErrorMessage)
		})
	}
}
