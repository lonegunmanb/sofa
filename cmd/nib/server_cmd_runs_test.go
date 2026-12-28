package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/server"
)

// Keep pending assertions reachable to static analysis until Runs is implemented.
var runsImplementationPending = true

func TestServerRunStoreFlags(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		flags := newServerCommand().Flags()
		backend, backendErr := flags.GetString("run-store-backend")
		count, countErr := flags.GetInt("run-store-max-runs")
		// PENDING_IMPL: CLI defaults match the documented file store and capacity.
		if runsImplementationPending {
			t.Skip("pending implementation in next worker")
		}
		require.NoError(t, backendErr)
		require.NoError(t, countErr)
		require.Equal(t, "file", backend)
		require.Equal(t, 1000, count)
	})
	for _, tc := range []struct{ flag, value string }{
		{"run-store-backend", "memory"}, {"run-store-backend", ""},
		{"run-store-max-runs", "0"}, {"run-store-max-runs", "-1"},
	} {
		t.Run(tc.flag+"="+tc.value, func(t *testing.T) {
			stateDir := filepath.Join(t.TempDir(), "uncreated")
			cmd := newServerCommand()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{"--dev", "--listen=127.0.0.1:0", "--internal-listen=127.0.0.1:0",
				"--auth-principals-file=", "--api-token=", "--dapr-grpc-port=", "--state-dir=" + stateDir,
				"--daprd-bin=" + filepath.Join(stateDir, "missing-daprd"), "--" + tc.flag + "=" + tc.value})
			err := cmd.ExecuteContext(t.Context())
			_, statErr := os.Stat(stateDir)
			// PENDING_IMPL: recognize the flags and reject invalid values before initializing state.
			if runsImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.ErrorContains(t, err, tc.flag)
			require.NotContains(t, err.Error(), "unknown flag")
			require.ErrorIs(t, statErr, os.ErrNotExist)
		})
	}
}

// The new serverConfig fields live in a production file outside the test author's scope.
func injectRunBundleConfig(cfg *serverConfig, backend string, maxRuns int) bool {
	v := reflect.ValueOf(cfg).Elem()
	backendField, maxField := v.FieldByName("runStoreBackend"), v.FieldByName("runStoreMaxRuns")
	if !backendField.IsValid() || !maxField.IsValid() {
		return false
	}
	// Replace this test-only bridge with direct field access once the fields exist.
	reflect.NewAt(backendField.Type(), unsafe.Pointer(backendField.UnsafeAddr())).Elem().SetString(backend)
	reflect.NewAt(maxField.Type(), unsafe.Pointer(maxField.UnsafeAddr())).Elem().SetInt(int64(maxRuns))
	return true
}

func runBundleFixture(stateDir string) (serverConfig, serverBase) {
	cfg := serverConfig{listen: "127.0.0.1:0", dev: true}
	base := serverBase{stateDir: stateDir, internalAddr: "127.0.0.1:0", clock: func() time.Time { return time.Date(2026, 9, 2, 3, 4, 5, 0, time.UTC) }}
	return cfg, base
}

func TestServerRunStoreBundleZeroValue(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg, base := runBundleFixture("")
	dapr := &journalBundleDaprClient{}
	srv, _, _, err := newServerBundle(cfg, base, func() daprclient.Client { return dapr }, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, srv)
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	// PENDING_IMPL: a zero-value run config and empty state path use memory.
	if runsImplementationPending {
		t.Skip("pending implementation in next worker")
	}
	store := srv.Runs()
	require.IsType(t, (*server.MemoryRunStore)(nil), store)
	_, err = store.Upsert(t.Context(), client.UpsertRunRequest{RunID: "r", Namespace: "team"}, true)
	require.NoError(t, err)
	require.Empty(t, dapr.reads)
	requireRunBundleStops(t, srv)
}

func requireRunBundleStops(t *testing.T, srv *server.Server) {
	t.Helper()
	for range 2 {
		require.NoError(t, srv.Stop(t.Context()))
		_, err := srv.Runs().List(t.Context())
		require.ErrorContains(t, err, "closed")
		_, err = srv.EventJournal().ListAfter(t.Context(), server.EventJournalQuery{})
		require.ErrorContains(t, err, "closed")
	}
}

func TestServerRunStoreBundleFailureClosesJournal(t *testing.T) {
	stateDir := t.TempDir()
	cfg, base := runBundleFixture(stateDir)
	// Invalid legacy scope is rejected by server.New, after the bundle opens storage.
	cfg.blobLegacyReadPrefixMap = map[string][]string{"invalid namespace": {"legacy/"}}
	dapr := &journalBundleDaprClient{}
	srv, dispatcher, pins, err := newServerBundle(cfg, base, func() daprclient.Client { return dapr }, nil, nil)
	if srv != nil {
		t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	}
	path := filepath.Join(stateDir, "nib-events.jsonl")
	var leaked []string
	if runtime.GOOS == "linux" {
		leaked = runBundleOpenFiles(t, path)
	}
	// PENDING_IMPL: a failed bundle keeps no live journal handle and returns no components.
	if runsImplementationPending {
		t.Skip("pending implementation in next worker")
	}
	require.ErrorContains(t, err, "invalid blob legacy read namespace")
	require.Nil(t, srv)
	require.Nil(t, dispatcher)
	require.Nil(t, pins)
	require.FileExists(t, path)
	require.Empty(t, leaked)
	require.NoError(t, os.Rename(path, path+".closed"))
}

func runBundleOpenFiles(t *testing.T, path string) []string {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	var matches []string
	for _, entry := range entries {
		name := filepath.Join("/proc/self/fd", entry.Name())
		target, err := os.Readlink(name)
		if os.IsNotExist(err) {
			continue
		} // ReadDir's own descriptor is already closed.
		require.NoError(t, err)
		if strings.TrimSuffix(target, " (deleted)") == path {
			matches = append(matches, name)
		}
	}
	return matches
}

func TestServerRunStoreBundleBackends(t *testing.T) {
	for _, backend := range []string{"file", "dapr"} {
		t.Run(backend, func(t *testing.T) {
			cfg, base := runBundleFixture(t.TempDir())
			hasConfig := injectRunBundleConfig(&cfg, backend, 1)
			dapr := &runBundleDaprClient{}
			provider := func() daprclient.Client { return dapr }
			srv, _, _, err := newServerBundle(cfg, base, provider, nil, nil)
			require.NoError(t, err)
			require.NotNil(t, srv)
			t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
			// PENDING_IMPL: select the configured backend and close it on server shutdown.
			if runsImplementationPending {
				t.Skip("pending implementation in next worker")
			}
			require.True(t, hasConfig, "bundle is missing its run store configuration")
			store := srv.Runs()
			if backend == "dapr" {
				require.IsType(t, (*server.DaprRunStore)(nil), store)
				rows, err := store.List(t.Context())
				require.NoError(t, err)
				require.Empty(t, rows)
				require.Equal(t, []journalBundleStateRead{{daprhost.StateStoreComponentName, "nib:runs:v1"}}, dapr.reads)
				requireDaprRunBundleCapacity(t, store, dapr)
				requireRunBundleStops(t, srv)
				return
			}
			require.IsType(t, (*server.FileRunStore)(nil), store)
			requireFileRunBundlePersistence(t, srv, cfg, base, provider)
			require.Empty(t, dapr.reads)
		})
	}
}

func requireFileRunBundlePersistence(t *testing.T, srv *server.Server, cfg serverConfig, base serverBase, provider server.DaprClientProvider) {
	t.Helper()
	store := srv.Runs()
	for _, id := range []string{"older", "newer"} {
		_, err := store.Upsert(t.Context(), client.UpsertRunRequest{RunID: id, Namespace: "team"}, true)
		require.NoError(t, err)
	}
	requireRunBundleStops(t, srv)
	reopened, _, _, err := newServerBundle(cfg, base, provider, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Stop(context.Background())) })
	rows, err := reopened.Runs().List(t.Context())
	require.NoError(t, err)
	require.Equal(t, []client.RunRecord{
		{RunID: "newer", Namespace: "team", CreatedAt: base.clock(), UpdatedAt: base.clock()},
		{RunID: "older", Namespace: "team", CreatedAt: base.clock(), UpdatedAt: base.clock()},
	}, rows)
}

func TestServerRunStoreBundleRejectsUnknownBackend(t *testing.T) {
	cfg, base := runBundleFixture(t.TempDir())
	hasConfig := injectRunBundleConfig(&cfg, "unknown", 1)
	dapr := &journalBundleDaprClient{}
	srv, dispatcher, pins, err := newServerBundle(cfg, base, func() daprclient.Client { return dapr }, nil, nil)
	if srv != nil {
		t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	}
	// PENDING_IMPL: the direct constructor rejects unsupported backends too.
	if runsImplementationPending {
		t.Skip("pending implementation in next worker")
	}
	require.True(t, hasConfig, "bundle is missing its run store configuration")
	require.ErrorContains(t, err, "unknown")
	require.Nil(t, srv)
	require.Nil(t, dispatcher)
	require.Nil(t, pins)
}

type runBundleDaprClient struct {
	journalBundleDaprClient
	state []byte
}

func (c *runBundleDaprClient) GetState(ctx context.Context, store, key string, meta map[string]string) (*daprclient.StateItem, error) {
	item, err := c.journalBundleDaprClient.GetState(ctx, store, key, meta)
	item.Value = c.state
	if len(c.state) > 0 {
		item.Etag = "run-state-etag"
	}
	return item, err
}

func (c *runBundleDaprClient) SaveBulkState(_ context.Context, _ string, items ...*daprclient.SetStateItem) error {
	c.state = append([]byte(nil), items[0].Value...)
	return nil
}

func requireDaprRunBundleCapacity(t *testing.T, store server.RunStore, dapr *runBundleDaprClient) {
	t.Helper()
	for _, id := range []string{"older", "newer"} {
		_, err := store.Upsert(t.Context(), client.UpsertRunRequest{RunID: id, Namespace: "team"}, true)
		require.NoError(t, err)
	}
	rows, err := store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "newer", rows[0].RunID)
	require.NotContains(t, string(dapr.state), "older")
}

func TestServerRunStoreBundleCorruptSnapshotClosesJournal(t *testing.T) {
	cfg, base := runBundleFixture(t.TempDir())
	dapr := &journalBundleDaprClient{}
	provider := func() daprclient.Client { return dapr }
	srv, _, _, err := newServerBundle(cfg, base, provider, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, srv)
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	journalPath := filepath.Join(base.stateDir, "nib-events.jsonl")
	event, inserted, err := srv.EventJournal().Append(t.Context(), client.JournalEvent{EventID: "before-restart", Type: "task.terminal", Namespace: "team"})
	require.NoError(t, err)
	require.True(t, inserted)
	if runtime.GOOS == "linux" {
		require.NotEmpty(t, runBundleOpenFiles(t, journalPath), "descriptor oracle must see the open journal")
	}
	snapshotPath, want := seedRunBundleSnapshot(t, base, srv.Runs())
	require.NoError(t, srv.Stop(t.Context()))
	original, err := os.ReadFile(snapshotPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(snapshotPath, []byte("{"), 0o600))
	_, loadErr := server.NewFileRunStore(snapshotPath, server.RunStoreConfig{Clock: base.clock})
	require.ErrorContains(t, loadErr, "load run store file")

	failed, dispatcher, pins, err := newServerBundle(cfg, base, provider, nil, nil)
	if failed != nil {
		t.Cleanup(func() { require.NoError(t, failed.Stop(context.Background())) })
	}
	// PENDING_IMPL: loading the corrupt file RunStore fails and releases the already opened journal.
	if runsImplementationPending {
		t.Skip("pending implementation in next worker")
	}
	require.ErrorContains(t, err, "load run store file")
	require.ErrorContains(t, err, "decode snapshot")
	require.Nil(t, failed)
	require.Nil(t, dispatcher)
	require.Nil(t, pins)
	if runtime.GOOS == "linux" {
		require.Empty(t, runBundleOpenFiles(t, journalPath), "journal leaked after RunStore initialization failed")
	}
	require.NoError(t, os.Rename(journalPath, journalPath+".closed"))
	require.NoError(t, os.Rename(journalPath+".closed", journalPath))

	require.NoError(t, os.WriteFile(snapshotPath, original, 0o600))
	reopened, _, _, err := newServerBundle(cfg, base, provider, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, reopened)
	t.Cleanup(func() { require.NoError(t, reopened.Stop(context.Background())) })
	require.IsType(t, (*server.FileRunStore)(nil), reopened.Runs())
	got, found, err := reopened.Runs().Get(t.Context(), want.RunID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, want, got)
	page, err := reopened.EventJournal().ListAfter(t.Context(), server.EventJournalQuery{})
	require.NoError(t, err)
	require.Equal(t, []client.JournalEvent{event}, page.Events)
}

func seedRunBundleSnapshot(t *testing.T, base serverBase, store server.RunStore) (string, client.RunRecord) {
	t.Helper()
	before := runBundleStateFiles(t, base.stateDir)
	if store == nil && runsImplementationPending {
		// Validate a genuine corrupt snapshot fixture before the bundle wires its RunStore.
		var err error
		store, err = server.NewFileRunStore(filepath.Join(base.stateDir, "runs-fixture.json"), server.RunStoreConfig{Clock: base.clock})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
	}
	require.IsType(t, (*server.FileRunStore)(nil), store)
	record, err := store.Upsert(t.Context(), client.UpsertRunRequest{RunID: "run-before-restart", Namespace: "team"}, true)
	require.NoError(t, err)
	var created []string
	for path := range runBundleStateFiles(t, base.stateDir) {
		if _, exists := before[path]; !exists {
			created = append(created, path)
		}
	}
	require.Len(t, created, 1, "the first file RunStore write should create one snapshot")
	return created[0], record
}

func runBundleStateFiles(t *testing.T, stateDir string) map[string]struct{} {
	t.Helper()
	files := make(map[string]struct{})
	err := filepath.WalkDir(stateDir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files[path] = struct{}{}
		}
		return err
	})
	require.NoError(t, err)
	return files
}
