package domain

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/require"
)

func TestStateCloneDeepCopiesNotices(t *testing.T) {
	t.Parallel()

	orig := State{
		Notices: []Notice{
			{
				RequestID: "req-1",
				Result: runner.MergeCandidateResult{
					ConflictFiles: []string{"a.go"},
					GatekeeperFailure: &sandboxruntime.GatekeeperFailure{
						Name:       "lint",
						Command:    []string{"golangci-lint", "run"},
						DirtyFiles: []string{"dirty.go"},
					},
				},
			},
		},
	}

	cloned := orig.Clone()
	notice, ok := cloned.NoticeFor("req-1")
	require.True(t, ok)
	notice.Result.ConflictFiles[0] = "mutated.go"
	notice.Result.GatekeeperFailure.Name = "mutated-gk"
	notice.Result.GatekeeperFailure.Command[0] = "mutated-cmd"
	notice.Result.GatekeeperFailure.DirtyFiles[0] = "mutated-dirty.go"

	origNotice := orig.Notices[0]
	require.Equal(t, []string{"a.go"}, origNotice.Result.ConflictFiles, "ConflictFiles must not alias across Clone")
	require.Equal(t, "lint", origNotice.Result.GatekeeperFailure.Name, "GatekeeperFailure pointer must not alias across Clone")
	require.Equal(t, []string{"golangci-lint", "run"}, origNotice.Result.GatekeeperFailure.Command, "GatekeeperFailure.Command must not alias across Clone")
	require.Equal(t, []string{"dirty.go"}, origNotice.Result.GatekeeperFailure.DirtyFiles, "GatekeeperFailure.DirtyFiles must not alias across Clone")
}
