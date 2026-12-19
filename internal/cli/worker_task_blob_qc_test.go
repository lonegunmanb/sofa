package cli

import (
	"context"
	"testing"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// QC-002: an unchanged standalone worker deployment configured only with Dapr
// must still resolve a usable task-scoped blob store without SOFA_SERVER_ADDR.
func TestQC215cTaskBlobStandaloneWithoutEnv(t *testing.T) {
	t.Setenv("SOFA_SERVER_ADDR", "")
	t.Setenv("SOFA_API_TOKEN", "")
	opts := captureFactoryOptions(t, func() error {
		return startStandaloneWorker(context.Background(), &cobra.Command{},
			&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
			&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil,
			func() daprclient.Client { return &recordingDaprClient{} })
	})
	require.Nil(t, opts.BlobStore)
	require.NotNil(t, opts.TaskBlobStore)
	store, err := opts.TaskBlobStore(context.Background(), "r", "worker.a", 2)
	require.NoError(t, err)
	require.NotNil(t, store)
}
