package cli

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQCVerdictEventIsKnownAndSubscribable(t *testing.T) {
	t.Parallel()
	assert.True(t, knownEventName(eventQCVerdict))

	cmd := &cobra.Command{}
	cmd.Flags().StringArray("event", nil, "")
	names, err := normalizeEventNames(cmd, []string{eventQCVerdict})
	require.NoError(t, err)
	assert.Equal(t, []string{eventQCVerdict}, names)

	require.NoError(t, validateWatchFilters(names, "", "", false, nil))

	stream, args := eventSubscription(names, "", "run-1", "", "", false, nil)
	assert.Equal(t, eventQCVerdict, stream)
	assert.Equal(t, map[string]any{"run_id": "run-1"}, args)
}
