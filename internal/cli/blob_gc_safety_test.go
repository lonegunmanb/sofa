package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	runpkg "github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
)

type recordingBlobGCStore struct {
	blob.Store
	mu       sync.Mutex
	prefixes []string
}

func (s *recordingBlobGCStore) List(ctx context.Context, prefix string) ([]string, error) {
	lister, ok := s.Store.(blob.KeyLister)
	if !ok {
		return nil, errors.New("blob gc: store does not support key listing")
	}
	keys, err := lister.List(ctx, prefix)
	if err == nil {
		s.mu.Lock()
		s.prefixes = append(s.prefixes, prefix)
		s.mu.Unlock()
	}
	return keys, err
}

func (s *recordingBlobGCStore) listedPrefixes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.prefixes...)
}

type attemptPrefixPutStore struct {
	blob.Store
	prefix string
}

func (s attemptPrefixPutStore) Put(
	ctx context.Context, key string, r io.Reader, expectedSHA256 string,
) (blob.ObjectMeta, error) {
	return s.Store.Put(ctx, s.prefix+key, r, expectedSHA256)
}

func requireUnsupportedBlobGCStartup(
	t *testing.T, store blob.Store, pins artifact.PinStore, prefix string,
) {
	t.Helper()
	called := false
	stop, err := startPeriodicBlobGC(context.Background(), store, pins, blobGCOptions{
		Interval: 10 * time.Millisecond,
		Prefix:   prefix,
		OnResult: func(blob.GCResult) { called = true },
		OnError:  func(error) { called = true },
	})
	if stop != nil {
		stop()
	}
	require.Error(t, err)
	require.ErrorContains(t, err, "unsupported")
	require.ErrorContains(t, err, "authoritative cross-process artifact retirement")
	assert.Nil(t, stop)
	assert.False(t, called, "unsupported periodic blob gc must not start a sweep")
}

func newBlobGCFilePinStore(t *testing.T, path string) artifact.PinStore {
	t.Helper()
	pins, err := artifact.NewFilePinStore(path)
	require.NoError(t, err)
	return pins
}

func pinBlobGCKey(t *testing.T, pins artifact.PinStore, holder, key string) {
	t.Helper()
	scope := artifact.PinScopeBusiness
	if strings.HasPrefix(holder, artifact.SystemPinHolderPrefix) {
		scope = artifact.PinScopeSystem
	}
	require.NoError(t, pins.Pin(context.Background(), artifact.Pin{
		Holder:   holder,
		Scope:    scope,
		BlobKeys: []string{key},
	}))
}

func requireBlobGCBytes(t *testing.T, store blob.Store, key, expected string) {
	t.Helper()
	reader, _, err := store.Get(context.Background(), key, "")
	require.NoError(t, err)
	data, readErr := io.ReadAll(reader)
	require.NoError(t, readErr)
	require.NoError(t, reader.Close())
	assert.Equal(t, expected, string(data), key)
}

func assertNoBlobGCPinFor(
	t *testing.T, pins artifact.PinStore, key string,
) {
	t.Helper()
	active, err := pins.List(context.Background())
	require.NoError(t, err)
	for _, pin := range active {
		assert.NotContains(t, pin.BlobKeys, key, "active pin %q still protects %s", pin.Holder, key)
	}
}

func seedRetiredAttemptBlobGCFixture(
	t *testing.T, store blob.Store,
) artifact.PinStore {
	t.Helper()
	const (
		releasedKey   = "g2-a1/runs/r1/artifacts/released.zip"
		liveKey       = "g2-a1/runs/r1/artifacts/live.zip"
		checkpointKey = "g2-a1/runs/r1/checkpoints/live.zip"
		seededKey     = "runs/r1/artifacts/seeded.zip"
	)
	putBlobGCTest(t, store, releasedKey, "released-bytes")
	putBlobGCTest(t, store, liveKey, "live-bytes")
	putBlobGCTest(t, store, checkpointKey, "checkpoint-bytes")
	putBlobGCTest(t, store, seededKey, "seeded-bytes")
	pins := artifact.NewMemoryPinStore()
	pinBlobGCKey(t, pins, artifact.SystemPinHolder("live"), liveKey)
	pinBlobGCKey(t, pins, artifact.SystemPinHolder("finished"), releasedKey)
	require.NoError(t, pins.Unpin(context.Background(), artifact.SystemPinHolder("finished")))
	assertNoBlobGCPinFor(t, pins, releasedKey)
	return pins
}

func assertRetiredAttemptUnsupported(t *testing.T, prefix string) {
	t.Helper()
	raw, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	store := &recordingBlobGCStore{Store: raw}
	pins := seedRetiredAttemptBlobGCFixture(t, store)
	requireUnsupportedBlobGCStartup(t, store, pins, prefix)
	assert.Empty(t, store.listedPrefixes())
	requireBlobGCBytes(t, store, "g2-a1/runs/r1/artifacts/released.zip", "released-bytes")
	requireBlobGCBytes(t, store, "g2-a1/runs/r1/artifacts/live.zip", "live-bytes")
	requireBlobGCBytes(t, store, "g2-a1/runs/r1/checkpoints/live.zip", "checkpoint-bytes")
	requireBlobGCBytes(t, store, "runs/r1/artifacts/seeded.zip", "seeded-bytes")
}

func assertAttemptPrefixBoundary(t *testing.T, prefix string) {
	t.Helper()
	raw, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	store := &recordingBlobGCStore{Store: raw}
	const (
		baseKey    = "runs/r1/artifacts/base.zip"
		attemptKey = "g2-a1/runs/r1/artifacts/live.zip"
	)
	putBlobGCTest(t, store, baseKey, "base-bytes")
	putBlobGCTest(t, store, attemptKey, "attempt-bytes")

	requireUnsupportedBlobGCStartup(t, store, artifact.NewMemoryPinStore(), prefix)
	assert.Empty(t, store.listedPrefixes())
	requireBlobGCBytes(t, store, baseKey, "base-bytes")
	requireBlobGCBytes(t, store, attemptKey, "attempt-bytes")
}

func assertFullScanPreservesUnpinnedArtifacts(t *testing.T) {
	t.Helper()
	raw, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	store := &recordingBlobGCStore{Store: raw}
	putBlobGCTest(t, store, "runs/r1/artifacts/live.zip", "legacy-bytes")
	putBlobGCTest(t, store, "g2-a1/runs/r1/artifacts/live.zip", "attempt-bytes")
	putBlobGCTest(t, store, "g2-a1/runs/r1/checkpoints/live.zip", "checkpoint-bytes")

	requireUnsupportedBlobGCStartup(t, store, artifact.NewMemoryPinStore(), "")
	assert.Empty(t, store.listedPrefixes())
	requireBlobGCBytes(t, store, "runs/r1/artifacts/live.zip", "legacy-bytes")
	requireBlobGCBytes(t, store, "g2-a1/runs/r1/artifacts/live.zip", "attempt-bytes")
	requireBlobGCBytes(t, store, "g2-a1/runs/r1/checkpoints/live.zip", "checkpoint-bytes")
}

func setupExternalBlobGCRow(t *testing.T) (*blob.LocalStore, *blob.LocalStore, artifact.PinStore, artifact.PinStore, string) {
	t.Helper()
	root := t.TempDir()
	sofaStore, err := blob.NewLocalStore(root)
	require.NoError(t, err)
	nibStore, err := blob.NewLocalStore(root)
	require.NoError(t, err)
	sofaPins := newBlobGCFilePinStore(t, filepath.Join(t.TempDir(), "sofa-state", "pins.json"))
	nibPins := newBlobGCFilePinStore(t, filepath.Join(t.TempDir(), "nib-state", "pins.json"))
	const attemptKey = "g2-a1/runs/r1/artifacts/live.zip"
	putBlobGCTest(t, sofaStore, attemptKey, "live-bytes")
	return sofaStore, nibStore, sofaPins, nibPins, attemptKey
}

func assertExternalSofaSweepPreservesNibPin(t *testing.T) {
	t.Helper()
	sofaStore, nibStore, sofaPins, nibPins, key := setupExternalBlobGCRow(t)
	pinBlobGCKey(t, nibPins, artifact.SystemPinHolder("task-1"), key)
	requireUnsupportedBlobGCStartup(t, sofaStore, sofaPins, "")
	requireBlobGCBytes(t, nibStore, key, "live-bytes")
}

func assertExternalNibSweepPreservesSofaBusinessPinAfterACK(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	sofaStore, nibStore, sofaPins, nibPins, key := setupExternalBlobGCRow(t)
	nibHolder := artifact.SystemPinHolder("task-1")
	pinBlobGCKey(t, nibPins, nibHolder, key)
	pinner := runpkg.NewRunArtifactPinner(sofaPins)
	require.NotNil(t, pinner)
	require.NoError(t, pinner.PinArtifacts(ctx, task.ArtifactPin{
		Holder: "sofa.run:r1",
		Refs:   []model.ArtifactRef{{Name: "live.zip", BlobKey: key}},
	}))
	require.NoError(t, nibPins.Unpin(ctx, nibHolder))
	requireUnsupportedBlobGCStartup(t, nibStore, nibPins, "")
	requireBlobGCBytes(t, sofaStore, key, "live-bytes")
}

func assertSamePinFileTwoOpenHandles(t *testing.T) {
	t.Helper()
	pinPath := filepath.Join(t.TempDir(), "shared-state", "pins.json")
	firstPins := newBlobGCFilePinStore(t, pinPath)
	secondPins := newBlobGCFilePinStore(t, pinPath)
	root := t.TempDir()
	firstStore, err := blob.NewLocalStore(root)
	require.NoError(t, err)
	secondStore, err := blob.NewLocalStore(root)
	require.NoError(t, err)
	const key = "g2-a1/runs/r1/artifacts/live.zip"
	putBlobGCTest(t, firstStore, key, "live-bytes")
	pinBlobGCKey(t, secondPins, artifact.SystemPinHolder("task-1"), key)
	requireUnsupportedBlobGCStartup(t, firstStore, firstPins, "")
	requireBlobGCBytes(t, secondStore, key, "live-bytes")
}

func assertPublicationBeforeFirstPinSurvives(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	rawStore, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	artifactsDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(artifactsDir, "report.txt"), []byte("report"), 0o600))
	service := artifact.NewService(attemptPrefixPutStore{Store: rawStore, prefix: "g2-a1/"}, artifact.ServiceOptions{})
	published, err := service.Publish(ctx, "r1", artifactsDir, []artifact.Artifact{{
		Name: "report",
		Type: "file",
		Path: "report.txt",
	}})
	require.NoError(t, err)
	require.Len(t, published, 1)
	physicalKey := "g2-a1/" + published[0].BlobKey

	pins := artifact.NewMemoryPinStore()
	requireUnsupportedBlobGCStartup(t, rawStore, pins, "")
	_, err = rawStore.Stat(ctx, physicalKey)
	require.NoError(t, err)
	pinBlobGCKey(t, pins, artifact.SystemPinHolder("task-1"), physicalKey)
	reader, meta, err := rawStore.Get(ctx, physicalKey, published[0].SHA256)
	require.NoError(t, err)
	data, readErr := io.ReadAll(reader)
	require.NoError(t, readErr)
	require.NoError(t, reader.Close())
	assert.NotEmpty(t, data)
	assert.Equal(t, published[0].SHA256, meta.SHA256)
}

func TestQCBlobGC_SafetyMatrix(t *testing.T) {
	t.Parallel()
	rows := []struct {
		name string
		run  func(*testing.T)
	}{
		{name: "retired_attempt_default_prefix_rejected_without_sweep", run: func(t *testing.T) {
			assertRetiredAttemptUnsupported(t, "")
		}},
		{name: "retired_attempt_explicit_attempt_prefix_rejected_without_sweep", run: func(t *testing.T) {
			assertRetiredAttemptUnsupported(t, "g2-a1/")
		}},
		{name: "explicit_runs_slash_prefix_is_hard_boundary", run: func(t *testing.T) {
			assertAttemptPrefixBoundary(t, "runs/")
		}},
		{name: "explicit_runs_prefix_is_hard_boundary", run: func(t *testing.T) {
			assertAttemptPrefixBoundary(t, "runs")
		}},
		{name: "full_scan_preserves_unpinned_artifacts", run: assertFullScanPreservesUnpinnedArtifacts},
		{name: "external_sofa_sweeps_nib_attempt_pin", run: assertExternalSofaSweepPreservesNibPin},
		{name: "external_nib_sweeps_sofa_business_pin_after_ack", run: assertExternalNibSweepPreservesSofaBusinessPinAfterACK},
		{name: "two_open_handles_same_pin_file", run: assertSamePinFileTwoOpenHandles},
		{name: "publication_before_first_pin", run: assertPublicationBeforeFirstPinSurvives},
	}
	for _, row := range rows {
		row := row
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			row.run(t)
		})
	}
}
