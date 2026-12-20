package merge

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestQueryProjectStateSerializesEmptyCollections(t *testing.T) {
	t.Parallel()
	var logic MergeLogic
	resp, err := logic.QueryProjectState(MergeCtrl{}, MergeDomain{}, GetStateRequest{})
	require.NoError(t, err)
	raw, err := json.Marshal(resp)
	require.NoError(t, err)
	require.JSONEq(t, `{"queued_tickets":[],"pending_acks":[]}`, string(raw))
}
