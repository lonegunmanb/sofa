package runner

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/blob"
)

func TestAttemptScopeRejectsCrossAttemptWritesButPreservesReads(t *testing.T) {
	ctx := context.Background()
	scope := newAttemptScope(1, 1)
	newerBranch := "sofa/candidate/run/node/g1-a2/e1"
	assert.Equal(t, newerBranch, scope.scopeBranch(newerBranch), "reads must preserve a prior attempt prefix")
	_, err := scope.scopeBranchWrite(newerBranch)
	require.ErrorContains(t, err, "g1-a2")
	scopedBranch, err := scope.scopeBranchWrite("sofa/candidate/run/node/e1")
	require.NoError(t, err)
	assert.Equal(t, "sofa/candidate/run/node/g1-a1/e1", scopedBranch)

	newerKey := "g1-a2/runs/run/artifacts/report.json"
	assert.Equal(t, newerKey, scope.scopeBlobKey(newerKey), "reads must preserve a prior attempt prefix")
	_, err = scope.scopeBlobKeyWrite(newerKey)
	require.ErrorContains(t, err, "g1-a2")

	local, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	_, err = local.Put(ctx, newerKey, strings.NewReader("newer-attempt"), "")
	require.NoError(t, err)
	store := &attemptScopedBlobStore{inner: local, scope: scope}
	_, err = store.Put(ctx, newerKey, strings.NewReader("stale-attempt"), "")
	require.ErrorContains(t, err, "g1-a2")
	reader, _, err := local.Get(ctx, newerKey, "")
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	assert.Equal(t, "newer-attempt", string(data), "a stale attempt must not overwrite the newer destination")

	meta, err := store.Put(ctx, "runs/run/artifacts/report.json", strings.NewReader("attempt-one"), "")
	require.NoError(t, err)
	assert.Equal(t, "g1-a1/runs/run/artifacts/report.json", meta.Key)
}

func TestDefaultSessionLauncherPreservesHostRouting(t *testing.T) {
	launcher := (&SofaWorkerExecutor{}).resolveSessionLauncher(nil)
	wrapped, ok := launcher.(*llmProxySessionLauncher)
	require.True(t, ok)
	dispatch, ok := wrapped.inner.(*DispatchSessionLauncher)
	require.True(t, ok, "default launcher must dispatch by sandbox runtime instead of forcing containers")
	assert.IsType(t, &HostSessionLauncher{}, dispatch.Host)
	assert.IsType(t, &ContainerSessionLauncher{}, dispatch.Container)
}
