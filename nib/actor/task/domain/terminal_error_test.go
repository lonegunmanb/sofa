package domain

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestCompletePersistsNormalizedErrorMessageOnTerminalReceipt(t *testing.T) {
	st := NewState()
	seedActiveTask(t, &st, 1)

	raw := "  provider session failed: " + string([]byte{0xff}) + " " +
		strings.Repeat("界", tasktypes.MaxErrorMessageBytes) + "  "
	verdict, resp, err := Complete(&st, &tasktypes.CompleteTaskReq{
		TaskID: st.Task.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1",
		Status: model.TaskStatusFailed, OutcomeDigest: "digest-failure",
		ErrorMessage: raw, FinishedAt: testNow(),
	}, testNow())
	require.NoError(t, err)
	require.Equal(t, CompleteAccepted, verdict, "%+v", resp)
	require.NotNil(t, st.Terminal)

	assert.True(t, utf8.ValidString(st.Terminal.ErrorMessage))
	assert.LessOrEqual(t, len(st.Terminal.ErrorMessage), tasktypes.MaxErrorMessageBytes)
	assert.True(t, strings.HasPrefix(st.Terminal.ErrorMessage, "provider session failed:"))

	projected := Project(st, tasktypes.GetTaskReq{TaskID: st.Task.TaskID})
	require.True(t, projected.Found)
	require.NotNil(t, projected.Terminal)
	assert.Equal(t, st.Terminal.ErrorMessage, projected.Terminal.ErrorMessage)
}

func TestCompleteSucceededKeepsEmptyErrorMessage(t *testing.T) {
	st := NewState()
	seedActiveTask(t, &st, 1)

	verdict, resp, err := Complete(&st, &tasktypes.CompleteTaskReq{
		TaskID: st.Task.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1",
		Status: model.TaskStatusSucceeded, OutcomeDigest: "digest-ok", FinishedAt: testNow(),
	}, testNow())
	require.NoError(t, err)
	require.Equal(t, CompleteAccepted, verdict, "%+v", resp)
	require.NotNil(t, st.Terminal)
	assert.Empty(t, st.Terminal.ErrorMessage)
}
