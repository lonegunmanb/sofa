package node_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
)

// mustWorkerPlan is the t-free variant for shared request builders.
func mustWorkerPlan(cfg workerspec.Config) json.RawMessage {
	raw, err := json.Marshal(cfg)
	if err != nil {
		panic(err)
	}
	return raw
}

// workerPlan encodes a worker config into the opaque substrate worker payload.
func workerPlan(t *testing.T, cfg workerspec.Config) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	return raw
}
