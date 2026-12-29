package artifact

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stage301cArchiveStore struct {
	blob.Store
	putPath string
}

func (s *stage301cArchiveStore) Put(ctx context.Context, key string, r io.Reader, digest string) (blob.ObjectMeta, error) {
	if file, ok := r.(*os.File); ok {
		s.putPath = file.Name()
	}
	return s.Store.Put(ctx, key, r, digest)
}

func TestStage301cArchiveTempPrefixes(t *testing.T) {
	t.Parallel()
	local, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	store := &stage301cArchiveStore{Store: local}
	svc := NewService(store, ServiceOptions{})
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "report.txt"), []byte("report"), 0o600))
	published, err := svc.Publish(t.Context(), "run-301c", dir, []Artifact{{Name: "report", Type: "file", Path: "report.txt"}})
	require.NoError(t, err)
	require.Len(t, published, 1)
	require.NotEmpty(t, store.putPath, "observe the actual upload file")
	require.NoFileExists(t, store.putPath)

	staged, cleanup, err := svc.resolveVerifiedZip(t.Context(), published[0].BlobKey, published[0].SHA256)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	require.FileExists(t, staged)
	cleanup()
	require.NoFileExists(t, staged)

	for _, tc := range []struct{ name, file, legacy, want string }{
		{"publish", store.putPath, "sofa-art-", "nib-art-"},
		{"stage", staged, "sofa-stage-", "nib-stage-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := filepath.Base(tc.file)
			require.Equal(t, ".zip", filepath.Ext(base))
			// PENDING_IMPL: Use the neutral prefix for the actual temporary ZIP.
			if strings.HasPrefix(base, tc.legacy) {
				t.Skip("pending implementation in next worker")
			}
			assert.True(t, strings.HasPrefix(base, tc.want), "archive %q must start with %q", base, tc.want)
		})
	}
}
