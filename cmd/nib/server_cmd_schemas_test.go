package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/server"
)

const (
	schemaBackendFlag    = "schema-store-backend"
	schemaCapacityFlag   = "schema-store-max-schemas"
	schemaSnapshotFile   = "nib-schemas.json"
	schemaBundleStateKey = "nib:schemas:v1"
)

// PENDING_IMPL: the guard keeps pending assertions reachable for static analysis.
var schemaCLIImplementationPending = true

func TestServerSchemaStoreFlags(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		flags := newServerCommand().Flags()
		backend, backendErr := flags.GetString(schemaBackendFlag)
		capacity, capacityErr := flags.GetInt(schemaCapacityFlag)
		if schemaCLIImplementationPending {
			// PENDING_IMPL: Cobra exposes file storage and capacity 256 by default.
			t.Skip("pending implementation in next worker")
		}
		require.NoError(t, backendErr)
		require.NoError(t, capacityErr)
		require.Equal(t, "file", backend)
		require.Equal(t, 256, capacity)
	})
	for _, tc := range []struct{ flag, value string }{
		{schemaBackendFlag, "memory"}, {schemaBackendFlag, ""}, {schemaBackendFlag, "   "},
		{schemaCapacityFlag, "0"}, {schemaCapacityFlag, "-1"},
	} {
		t.Run(tc.flag+"="+tc.value, func(t *testing.T) {
			err, statErr := runSchemaFlagCase(t, "--"+tc.flag+"="+tc.value)
			if schemaCLIImplementationPending {
				// PENDING_IMPL: invalid parsed configuration fails before initialization.
				t.Skip("pending implementation in next worker")
			}
			require.ErrorContains(t, err, tc.flag)
			require.NotContains(t, err.Error(), "unknown flag")
			require.ErrorIs(t, statErr, os.ErrNotExist)
		})
	}
	for _, backend := range []string{" FiLe ", " DaPr "} {
		t.Run(backend, func(t *testing.T) {
			err, statErr := runSchemaFlagCase(t, "--"+schemaBackendFlag+"="+backend, "--"+schemaCapacityFlag+"=1")
			if schemaCLIImplementationPending {
				// PENDING_IMPL: normalized backend and positive capacity reach the downstream sentinel.
				t.Skip("pending implementation in next worker")
			}
			require.ErrorContains(t, err, "initialize BlobStore")
			require.NoError(t, statErr)
		})
	}
}

func runSchemaFlagCase(t *testing.T, args ...string) (error, error) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "uncreated")
	blobPath := filepath.Join(root, "blob-file")
	require.NoError(t, os.WriteFile(blobPath, nil, 0o600))
	cmd := newServerCommand()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	// Valid flags reach state initialization and then fail before starting Dapr.
	cmd.SetArgs(append([]string{"--dev", "--listen=127.0.0.1:0", "--internal-listen=127.0.0.1:0",
		"--auth-principals-file=", "--api-token=", "--state-dir=" + stateDir, "--blob-dir=" + blobPath}, args...))
	err := cmd.ExecuteContext(t.Context())
	_, statErr := os.Stat(stateDir)
	return err, statErr
}

func schemaBundleFixture(executor string) client.ExecutorSchema {
	return client.ExecutorSchema{Service: "team", Executor: executor, DisplayName: "Runner",
		TaskKinds: []client.TaskKindSchema{{Kind: "job", DisplayName: "Job"}}}
}

func cleanupSchemaBundle(t *testing.T, srv *server.Server) {
	t.Helper()
	if srv != nil {
		t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	}
}

func TestServerSchemaStoreBundleZeroValue(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg, base := runBundleFixture("")
	dapr := &journalBundleDaprClient{}
	srv, _, _, err := newServerBundle(cfg, base, func() daprclient.Client { return dapr }, nil, nil)
	cleanupSchemaBundle(t, srv)
	if schemaCLIImplementationPending {
		// PENDING_IMPL: an unset backend, capacity and state dir use the default memory store.
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, err)
	require.NotNil(t, srv)
	store := srv.Schemas()
	require.IsType(t, (*server.MemorySchemaStore)(nil), store)
	for i := range 257 {
		_, err := store.Put(t.Context(), schemaBundleFixture(fmt.Sprintf("runner-%03d", i)))
		require.NoError(t, err)
	}
	rows, err := store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 256)
	require.Equal(t, base.clock(), rows[0].UpdatedAt)
	require.Empty(t, dapr.reads)
	require.NoFileExists(t, schemaSnapshotFile)
	requireSchemaBundleClosed(t, srv)
}

func TestServerSchemaStoreBundleFile(t *testing.T) {
	cfg, base := runBundleFixture(t.TempDir())
	cfg.schemaStoreBackend, cfg.schemaStoreMaxSchemas = "file", 1
	dapr := &journalBundleDaprClient{}
	provider := func() daprclient.Client { return dapr }
	srv, _, _, err := newServerBundle(cfg, base, provider, nil, nil)
	cleanupSchemaBundle(t, srv)
	if schemaCLIImplementationPending {
		// PENDING_IMPL: the configured file backend enforces capacity and survives reopening.
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, err)
	require.NotNil(t, srv)
	store := srv.Schemas()
	require.IsType(t, (*server.FileSchemaStore)(nil), store)
	want := requireSchemaBundleCapacity(t, store)
	require.Equal(t, base.clock(), want.UpdatedAt)
	require.FileExists(t, filepath.Join(base.stateDir, schemaSnapshotFile))
	requireSchemaBundleClosed(t, srv)
	reopened, _, _, err := newServerBundle(cfg, base, provider, nil, nil)
	cleanupSchemaBundle(t, reopened)
	require.NoError(t, err)
	require.NotNil(t, reopened)
	rows, err := reopened.Schemas().List(t.Context())
	require.NoError(t, err)
	require.Equal(t, []client.ExecutorSchema{want}, rows)
	require.Empty(t, dapr.reads)
}

func requireSchemaBundleCapacity(t *testing.T, store server.SchemaStore) client.ExecutorSchema {
	t.Helper()
	_, err := store.Put(t.Context(), schemaBundleFixture("older"))
	require.NoError(t, err)
	want, err := store.Put(t.Context(), schemaBundleFixture("newer"))
	require.NoError(t, err)
	rows, err := store.List(t.Context())
	require.NoError(t, err)
	require.Equal(t, []client.ExecutorSchema{want}, rows)
	return want
}

func requireSchemaBundleClosed(t *testing.T, srv *server.Server) {
	t.Helper()
	require.NoError(t, srv.Stop(t.Context()))
	_, err := srv.Schemas().List(t.Context())
	require.ErrorContains(t, err, "closed")
}

type schemaBundleDaprClient struct {
	journalBundleDaprClient
	state  []byte
	writes []journalBundleStateRead
}

func (c *schemaBundleDaprClient) GetState(ctx context.Context, store, key string, meta map[string]string) (*daprclient.StateItem, error) {
	item, err := c.journalBundleDaprClient.GetState(ctx, store, key, meta)
	if key == schemaBundleStateKey && len(c.state) != 0 {
		item.Value = append([]byte(nil), c.state...)
		item.Etag = fmt.Sprint(len(c.writes))
	}
	return item, err
}

func (c *schemaBundleDaprClient) SaveBulkState(_ context.Context, store string, items ...*daprclient.SetStateItem) error {
	for _, item := range items {
		c.writes = append(c.writes, journalBundleStateRead{store, item.Key})
		c.state = append([]byte(nil), item.Value...)
	}
	return nil
}

func TestServerSchemaStoreBundleDapr(t *testing.T) {
	cfg, base := runBundleFixture(t.TempDir())
	cfg.schemaStoreBackend, cfg.schemaStoreMaxSchemas = "dapr", 1
	dapr := &schemaBundleDaprClient{}
	srv, _, _, err := newServerBundle(cfg, base, func() daprclient.Client { return dapr }, nil, nil)
	cleanupSchemaBundle(t, srv)
	if schemaCLIImplementationPending {
		// PENDING_IMPL: the schema store is wired to the provider and uses the schema state key.
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, err)
	require.NotNil(t, srv)
	store := srv.Schemas()
	require.IsType(t, (*server.DaprSchemaStore)(nil), store)
	want := requireSchemaBundleCapacity(t, store)
	require.Equal(t, base.clock(), want.UpdatedAt)
	wire := journalBundleStateRead{daprhost.StateStoreComponentName, schemaBundleStateKey}
	require.Equal(t, []journalBundleStateRead{wire, wire}, dapr.writes)
	require.NotEmpty(t, dapr.reads)
	for _, read := range dapr.reads {
		require.Equal(t, wire, read)
	}
	require.NoFileExists(t, filepath.Join(base.stateDir, schemaSnapshotFile))
	requireSchemaBundleClosed(t, srv)
}

func TestServerSchemaStoreBundleFailure(t *testing.T) {
	for _, tc := range []struct {
		name, wantErr string
		invalidate    func(*testing.T, *serverConfig, string)
	}{
		{"unknown backend", "invalid-backend", func(_ *testing.T, cfg *serverConfig, _ string) {
			cfg.schemaStoreBackend = "invalid-backend"
		}},
		{"corrupt schema snapshot", "load schema store file", func(t *testing.T, _ *serverConfig, snapshot string) {
			require.NoError(t, os.WriteFile(snapshot, []byte("{"), 0o600))
		}},
		{"server construction fails after stores open", "invalid blob legacy read namespace", func(_ *testing.T, cfg *serverConfig, _ string) {
			cfg.blobLegacyReadPrefixMap = map[string][]string{"invalid namespace": {"legacy/"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			cfg, base := runBundleFixture(stateDir)
			dapr := &journalBundleDaprClient{}
			provider := func() daprclient.Client { return dapr }
			journal := filepath.Join(stateDir, "nib-events.jsonl")
			probeSchemaBundleJournalFD(t, cfg, base, provider, journal)
			snapshot := filepath.Join(stateDir, schemaSnapshotFile)
			tc.invalidate(t, &cfg, snapshot)
			srv, dispatcher, pins, err := newServerBundle(cfg, base, provider, nil, nil)
			cleanupSchemaBundle(t, srv)
			if schemaCLIImplementationPending {
				// PENDING_IMPL: release storage already opened before a later startup failure.
				t.Skip("pending implementation in next worker")
			}
			require.ErrorContains(t, err, tc.wantErr)
			require.Nil(t, srv)
			require.Nil(t, dispatcher)
			require.Nil(t, pins)
			if runtime.GOOS == "linux" {
				require.Empty(t, runBundleOpenFiles(t, journal))
				require.Empty(t, runBundleOpenFiles(t, filepath.Join(stateDir, "nib-runs.json")))
				require.Empty(t, runBundleOpenFiles(t, snapshot))
			}
			if tc.name == "corrupt schema snapshot" {
				require.NoError(t, os.Remove(snapshot))
			}
			require.NoError(t, os.Rename(journal, journal+".closed"))
			require.NoError(t, os.Rename(journal+".closed", journal))
			cleanCfg, _ := runBundleFixture(stateDir)
			reopened, _, _, reopenErr := newServerBundle(cleanCfg, base, provider, nil, nil)
			cleanupSchemaBundle(t, reopened)
			require.NoError(t, reopenErr)
			require.NotNil(t, reopened)
			requireSchemaBundleClosed(t, reopened)
		})
	}
}

func probeSchemaBundleJournalFD(t *testing.T, cfg serverConfig, base serverBase, provider server.DaprClientProvider, journal string) {
	t.Helper()
	srv, _, _, err := newServerBundle(cfg, base, provider, nil, nil)
	cleanupSchemaBundle(t, srv)
	require.NoError(t, err)
	require.NotNil(t, srv)
	require.FileExists(t, journal)
	if runtime.GOOS == "linux" {
		require.NotEmpty(t, runBundleOpenFiles(t, journal), "descriptor oracle must detect an open journal")
	}
	require.NoError(t, srv.Stop(t.Context()))
}
