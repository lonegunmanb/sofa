package sofahooks

import (
	"context"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/require"
)

func TestIssue198_ValidateStartRequiresValidBaseSHA(t *testing.T) {
	t.Parallel()

	hooks := New()
	req := run.StartNodeRequest{BaseSHA: strings.Repeat("a", 40)}
	require.NoError(t, hooks.ValidateStart(context.Background(), req))

	req.BaseSHA = "stale-or-malformed-base"
	err := hooks.ValidateStart(context.Background(), req)
	require.ErrorIs(t, err, run.ErrInvalidRevision)
}
