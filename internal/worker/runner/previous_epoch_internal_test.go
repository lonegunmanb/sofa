package runner

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/blob/presigned"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type previousRefPrepareCall struct {
	branch string
	pin    string
	dest   string
}

type previousRefGit struct {
	git.Adapter
	mu      sync.Mutex
	prepare []previousRefPrepareCall
}

func (f *previousRefGit) PrepareWorkspace(_ context.Context, _ string, branch, pinSHA, destDir string, _ git.AuthConfig) error {
	if err := os.MkdirAll(filepath.Join(destDir, ".git"), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(destDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		return err
	}
	f.mu.Lock()
	f.prepare = append(f.prepare, previousRefPrepareCall{branch: branch, pin: pinSHA, dest: destDir})
	f.mu.Unlock()
	return nil
}

func previousSHAs() (string, string) {
	return strings.Repeat("a", 40), strings.Repeat("b", 40)
}

func madeArtifactZip(t *testing.T, files map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestPreparePreviousEpochReferenceUsesColdPresignedGETAndSkipsMissingCandidates(t *testing.T) {
	ctx := context.Background()
	baseSHA, finalSHA := previousSHAs()
	objects := map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/")
		data, ok := objects[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		sum := sha256.Sum256(data)
		w.Header().Set("X-Amz-Meta-Sofa-Sha256", hex.EncodeToString(sum[:]))
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	defer server.Close()

	seq3Key := "runs/run/checkpoints/node/seq-000003-e1-artifacts.zip"
	seq4Key := "runs/run/checkpoints/node/seq-000004-e1-artifacts.zip"
	seq5Key := "runs/run/checkpoints/node/seq-000005-e1-artifacts.zip"
	zip3, sha3 := madeArtifactZip(t, map[string]string{"kept.txt": "kept\n"})
	zip4, sha4 := madeArtifactZip(t, map[string]string{"missing.txt": "missing\n"})
	zip5, sha5 := madeArtifactZip(t, map[string]string{"unauthorized.txt": "no\n"})
	objects[seq3Key] = zip3
	// seq4 is intentionally seeded but absent from the object store: remote ErrNotFound.
	// seq5 has no presigned GET at all: the key is not authorized.

	seed := map[string]blob.PresignedURL{
		seq3Key: {URL: server.URL + "/" + seq3Key, Method: http.MethodGet},
		seq4Key: {URL: server.URL + "/" + seq4Key, Method: http.MethodGet},
	}
	store, err := presigned.New(presigned.Options{InitialGet: seed})
	require.NoError(t, err)
	cacheDir := t.TempDir()
	artSvc := artifact.NewService(store, artifact.ServiceOptions{CacheDir: cacheDir})
	fakeGit := &previousRefGit{}
	r := &WorkerRunner{deps: WorkerRunnerDeps{
		GitAdapter:  fakeGit,
		BlobStore:   store,
		ArtifactSvc: artSvc,
	}}
	var warnings []string
	req := NodeExecutionRequest{
		RepoURL: "https://example.com/repo.git",
		PreviousBaselineCheckpoints: []checkpoint.CheckpointRecord{
			{Seq: 5, Epoch: 1, Branch: "ckpt-5", BaseSHA: baseSHA, InitialSHA: baseSHA, FinalSHA: finalSHA, Status: checkpoint.StatusComplete,
				ArtifactsSnapshot: &blob.ObjectMeta{Key: seq5Key, SHA256: sha5, SizeBytes: int64(len(zip5))}},
			{Seq: 4, Epoch: 1, Branch: "ckpt-4", BaseSHA: baseSHA, InitialSHA: baseSHA, FinalSHA: finalSHA, Status: checkpoint.StatusComplete,
				ArtifactsSnapshot: &blob.ObjectMeta{Key: seq4Key, SHA256: sha4, SizeBytes: int64(len(zip4))}},
			{Seq: 3, Epoch: 1, Branch: "ckpt-3", BaseSHA: baseSHA, InitialSHA: baseSHA, FinalSHA: finalSHA, Status: checkpoint.StatusComplete,
				ArtifactsSnapshot: &blob.ObjectMeta{Key: seq3Key, SHA256: sha3, SizeBytes: int64(len(zip3))}},
		},
		OnEvent: func(ev harnessruntime.Event) { warnings = append(warnings, ev.ErrorMessage) },
	}
	execRoot := t.TempDir()
	// A prior attempt may have left bytes at the same deterministic candidate path. Extraction must
	// start from an empty directory so stale content can never be presented as previous evidence.
	staleDir := filepath.Join(execRoot, "attempt-seq-3")
	require.NoError(t, os.MkdirAll(staleDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(staleDir, "stale.txt"), []byte("stale"), 0o600))

	ref := r.preparePreviousEpochReference(ctx, req, execRoot)
	require.NotNil(t, ref, "the third candidate is fully restorable")
	assert.Equal(t, uint64(3), ref.Seq)
	assert.Equal(t, baseSHA, ref.SourceBaseSHA)
	assert.Equal(t, finalSHA, ref.SourceFinalSHA)
	assert.Equal(t, filepath.Join(execRoot, "prev-epoch-ref", "workspace"), ref.WorkspaceDir)
	assert.Equal(t, filepath.Join(execRoot, "prev-epoch-ref", "artifacts"), ref.ArtifactsDir)
	_, statErr := os.Stat(ref.WorkspaceDir)
	require.NoError(t, statErr)
	restored, err := os.ReadFile(filepath.Join(ref.ArtifactsDir, "kept.txt"))
	require.NoError(t, err)
	assert.Equal(t, "kept\n", string(restored))
	_, staleErr := os.Stat(filepath.Join(ref.ArtifactsDir, "stale.txt"))
	assert.ErrorIs(t, staleErr, os.ErrNotExist, "stale candidate bytes must not survive extraction")

	fakeGit.mu.Lock()
	prepares := append([]previousRefPrepareCall(nil), fakeGit.prepare...)
	fakeGit.mu.Unlock()
	require.Len(t, prepares, 1, "only the successful candidate is checked out")
	assert.Equal(t, "ckpt-3", prepares[0].branch)
	assert.Equal(t, finalSHA, prepares[0].pin)

	entries, err := os.ReadDir(execRoot)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.ElementsMatch(t, []string{"prev-epoch-ref"}, names,
		"failed per-candidate directories must not survive")
	assert.Len(t, warnings, 2)
	assert.True(t, containsSubstring(warnings, "not authorized") || containsSubstring(warnings, "missing"),
		"warnings: %v", warnings)
}

func containsSubstring(values []string, want string) bool {
	for _, value := range values {
		if strings.Contains(value, want) {
			return true
		}
	}
	return false
}

func TestPreparePreviousEpochReferenceNoCandidates(t *testing.T) {
	r := &WorkerRunner{deps: WorkerRunnerDeps{GitAdapter: &previousRefGit{}}}
	ref := r.preparePreviousEpochReference(context.Background(), NodeExecutionRequest{}, t.TempDir())
	assert.Nil(t, ref)
}

func TestPreviousArtifactFailureKindDistinguishesCapabilityFromMissingObject(t *testing.T) {
	assert.Contains(t, previousArtifactFailureKind(blob.ErrPresignerUnavailable), "not authorized")
	assert.Contains(t, previousArtifactFailureKind(blob.ErrNotFound), "missing remotely")
	assert.Contains(t, previousArtifactFailureKind(blob.ErrDigestMismatch), "digest")
}
