package domain

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStateProjectSerializesEmptyCollections(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(State{}.Project())
	require.NoError(t, err)
	require.JSONEq(t, `{"queue":[],"history":[]}`, string(raw))
}
