package executor_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/nib/redact"
)

// recordingControlPlane embeds the interface so only the decorated method needs a body.
type recordingControlPlane struct {
	executor.NodeControlPlane
	posted string
	seq    uint64
}

func (c *recordingControlPlane) PostBoardMessage(_ context.Context, text string) (executor.BoardPostResult, error) {
	c.posted = text
	return executor.BoardPostResult{Seq: c.seq}, nil
}

func TestNewScrubbingNodeControlPlaneIsTransparentWhenDisabled(t *testing.T) {
	t.Parallel()

	cp := &recordingControlPlane{}

	assert.Nil(t, executor.NewScrubbingNodeControlPlane(nil, redact.New([]string{"secret-value"})),
		"a nil control plane has nothing to decorate")
	assert.Same(t, cp, executor.NewScrubbingNodeControlPlane(cp, nil),
		"a nil redactor returns the control plane unchanged instead of wrapping it")
}

func TestNewScrubbingNodeControlPlaneScrubsBoardMessages(t *testing.T) {
	t.Parallel()

	cp := &recordingControlPlane{seq: 7}
	wrapped := executor.NewScrubbingNodeControlPlane(cp, redact.New([]string{"supersecret"}))
	require.NotNil(t, wrapped)
	assert.NotSame(t, cp, wrapped)

	res, err := wrapped.PostBoardMessage(context.Background(), "token is supersecret please")
	require.NoError(t, err)
	assert.Equal(t, uint64(7), res.Seq)
	assert.NotContains(t, cp.posted, "supersecret")
	assert.Contains(t, cp.posted, redact.Placeholder)
}
