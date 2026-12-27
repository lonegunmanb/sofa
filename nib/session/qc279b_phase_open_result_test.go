package session

import (
	"context"
	"errors"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/require"
	"testing"
)

type qc279bRejectOpener struct{ issue82Opener }

func (*qc279bRejectOpener) Open(context.Context, runtime.SessionConfig) (runtime.Session, error) {
	return nil, &runtime.HarnessError{Category: runtime.ErrorCategoryUnsupportedCapability, Message: "mode unavailable"}
}

func TestQC279bPhaseOpenResult(t *testing.T) {
	res, err := RunGenericPhase(t.Context(), GenericPhaseConfig{
		Opener: &qc279bRejectOpener{}, ToolCallQuota: map[string]int{"bash": 2},
	})
	require.ErrorContains(t, err, "mode unavailable")
	var harnessErr *runtime.HarnessError
	require.True(t, errors.As(err, &harnessErr))
	require.Equal(t, runtime.ErrorCategoryUnsupportedCapability, harnessErr.Category)
	require.Equal(t, "mode unavailable", harnessErr.Message)
	require.Empty(t, res.SessionID)
	require.Empty(t, res.Diaries)
	require.Equal(t, map[string]int{"bash": 2}, res.QuotaRemaining)
}
