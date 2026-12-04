package cli

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveWorkerBlobFlags(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		flags      blobStoreFlags
		stateDir   string
		wantExpl   bool
		wantDefDir string
	}{
		{
			name:     "no flags keeps zero-credential mode",
			stateDir: "",
		},
		{
			name:     "state-dir alone never implies state/blobs",
			stateDir: "/var/lib/sofa/worker",
		},
		{
			name:       "explicit blob dir",
			flags:      blobStoreFlags{BlobDir: "/tmp/sofa-blobs"},
			stateDir:   "/var/lib/sofa/worker",
			wantExpl:   true,
			wantDefDir: "/tmp/sofa-blobs",
		},
		{
			name:     "explicit s3 bucket",
			flags:    blobStoreFlags{S3Bucket: "sofa-artifacts"},
			wantExpl: true,
		},
		{
			name:     "blank values are not explicit",
			flags:    blobStoreFlags{BlobDir: "   ", S3Bucket: "  "},
			stateDir: "/var/lib/sofa/worker",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			explicit, defDir := resolveWorkerBlobFlags(tc.flags, tc.stateDir)
			assert.Equal(t, tc.wantExpl, explicit)
			assert.Equal(t, tc.wantDefDir, defDir)
		})
	}
}

func TestWorkerCommandStateDirOnlySkipsBlobStore(t *testing.T) {
	// No AWS_* variables are set: any S3 client construction would fail loudly, so a
	// Dapr connection error proves the worker never touched blob-store configuration.
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_ENDPOINT_URL", "")

	stateDir := filepath.Join(t.TempDir(), "state")
	port := closedLoopbackPort(t)

	cmd := NewCommand(Options{LookupEnv: func(key string) (string, bool) { return "", false }})
	out := &bytes.Buffer{}
	cmd.SetOut(out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{
		"worker",
		"--state-dir", stateDir,
		"--dapr-grpc-port", port,
		"--listen", closedLoopbackAddr(t),
	})

	err := cmd.ExecuteContext(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Dapr", "worker must fail on the Dapr connection, not on blob configuration")
	assert.NotContains(t, err.Error(), "BlobStore")
	assert.NotContains(t, err.Error(), "blob-dir")
	assert.NotContains(t, err.Error(), "s3")

	assert.Contains(t, out.String(), "zero-credential mode")

	_, statErr := os.Stat(filepath.Join(stateDir, "blobs"))
	assert.ErrorIs(t, statErr, os.ErrNotExist, "--state-dir must not create <state-dir>/blobs")
}

func closedLoopbackPort(t *testing.T) string {
	t.Helper()
	addr := closedLoopbackAddr(t)
	_, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	return port
}

func closedLoopbackAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	_, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	_, err = strconv.Atoi(port)
	require.NoError(t, err)
	return addr
}
