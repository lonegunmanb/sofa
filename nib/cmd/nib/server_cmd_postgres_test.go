package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/pgmigrate"
	"github.com/lonegunmanb/sofa/nib/pgstore"
	"github.com/lonegunmanb/sofa/nib/server"
)

const testServerPostgresDSN = "postgres://nib:super-secret-password@127.0.0.1:1/nib?sslmode=disable"

func isolateServerPostgresEnv(t *testing.T) {
	t.Helper()
	for key, value := range map[string]string{
		"DAPR_GRPC_PORT":              "",
		"DAPR_API_TOKEN":              "",
		"APP_API_TOKEN":               "",
		"NIB_API_TOKEN":               "",
		"NIB_AUTH_PRINCIPALS_FILE":    "",
		"NIB_BLOB_SIGNING_KEY":        "",
		"DAPR_CLIENT_TIMEOUT_SECONDS": "2",
		envPostgresDSN:                "",
		envPostgresSchema:             "",
	} {
		t.Setenv(key, value)
	}
}

func TestServerCommandPostgresFlagsDefaultsAndHelp(t *testing.T) {
	isolateServerPostgresEnv(t)
	const secret = "super-secret-help-password"
	const envDSN = "postgres://nib:" + secret + "@127.0.0.1:5432/nib?sslmode=disable"
	t.Setenv(envPostgresDSN, envDSN)
	t.Setenv(envPostgresSchema, "env_schema")

	cmd := newServerCommand()
	flags := cmd.Flags()
	getString := func(name string) string {
		value, err := flags.GetString(name)
		require.NoError(t, err)
		return value
	}
	require.Empty(t, getString("postgres-dsn"), "postgres dsn default must stay empty to avoid --help leakage")
	require.Empty(t, getString("postgres-schema"))
	require.Empty(t, getString("store-backend"))
	require.Equal(t, "file", getString("decision-store-backend"))
	require.Equal(t, "file", getString("pin-store-backend"))
	require.Equal(t, "file", getString("event-journal-backend"))
	require.Equal(t, "file", getString("run-store-backend"))
	require.Equal(t, "file", getString("schema-store-backend"))

	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--help"})
	require.NoError(t, cmd.Execute())
	help := stdout.String()
	require.NotContains(t, help, secret)
	require.NotContains(t, help, envDSN)
	require.Contains(t, help, `file, dapr, or postgres`)
	require.Contains(t, help, `file or postgres`)
	require.Contains(t, help, envPostgresDSN)

	dsn, schema := resolveServerPostgresConnection(serverConfig{})
	require.Equal(t, envDSN, dsn)
	require.Equal(t, "env_schema", schema)

	t.Setenv(envPostgresSchema, "")
	_, schema = resolveServerPostgresConnection(serverConfig{})
	require.Equal(t, defaultPostgresSchema, schema)
	dsn, schema = resolveServerPostgresConnection(serverConfig{postgresDSN: testServerPostgresDSN, postgresSchema: "explicit_schema"})
	require.Equal(t, testServerPostgresDSN, dsn)
	require.Equal(t, "explicit_schema", schema)
}

func newBackendResolutionCommand(t *testing.T, cfg *serverConfig, args ...string) *cobra.Command {
	t.Helper()
	defaultValue := func(value, fallback string) string {
		if value != "" {
			return value
		}
		return fallback
	}
	cmd := &cobra.Command{Use: "server"}
	cmd.Flags().StringVar(&cfg.storeBackend, "store-backend", cfg.storeBackend, "")
	cmd.Flags().StringVar(&cfg.eventJournalBackend, "event-journal-backend", defaultValue(cfg.eventJournalBackend, "file"), "")
	cmd.Flags().StringVar(&cfg.runStoreBackend, "run-store-backend", defaultValue(cfg.runStoreBackend, "file"), "")
	cmd.Flags().StringVar(&cfg.schemaStoreBackend, "schema-store-backend", defaultValue(cfg.schemaStoreBackend, "file"), "")
	cmd.Flags().StringVar(&cfg.decisionStoreBackend, "decision-store-backend", defaultValue(cfg.decisionStoreBackend, "file"), "")
	cmd.Flags().StringVar(&cfg.pinStoreBackend, "pin-store-backend", defaultValue(cfg.pinStoreBackend, "file"), "")
	cmd.Flags().StringVar(&cfg.postgresDSN, "postgres-dsn", cfg.postgresDSN, "")
	cmd.Flags().StringVar(&cfg.postgresSchema, "postgres-schema", cfg.postgresSchema, "")
	require.NoError(t, cmd.Flags().Parse(args))
	return cmd
}

func TestResolveStoreBackendsMatrix(t *testing.T) {
	isolateServerPostgresEnv(t)

	t.Run("defaults to file", func(t *testing.T) {
		cfg := serverConfig{daprGRPCPort: "50001"}
		cmd := newBackendResolutionCommand(t, &cfg)
		backends, err := resolveStoreBackends(cmd, cfg)
		require.NoError(t, err)
		require.Equal(t, storeBackends{
			eventJournal: "file", run: "file", schema: "file", decision: "file", pin: "file",
		}, backends)
	})

	t.Run("store-backend postgres inherits to all five", func(t *testing.T) {
		cfg := serverConfig{daprGRPCPort: "50001", postgresDSN: testServerPostgresDSN}
		cmd := newBackendResolutionCommand(t, &cfg, "--store-backend=POSTGRES")
		backends, err := resolveStoreBackends(cmd, cfg)
		require.NoError(t, err)
		require.Equal(t, storeBackends{
			eventJournal: "postgres", run: "postgres", schema: "postgres", decision: "postgres", pin: "postgres",
		}, backends)
	})

	t.Run("explicit event journal dapr overrides global postgres", func(t *testing.T) {
		cfg := serverConfig{daprGRPCPort: "50001", postgresDSN: testServerPostgresDSN}
		cmd := newBackendResolutionCommand(t, &cfg, "--store-backend=postgres", "--event-journal-backend=dapr")
		backends, err := resolveStoreBackends(cmd, cfg)
		require.NoError(t, err)
		require.Equal(t, "dapr", backends.eventJournal)
		require.Equal(t, "postgres", backends.run)
		require.Equal(t, "postgres", backends.schema)
		require.Equal(t, "postgres", backends.decision)
		require.Equal(t, "postgres", backends.pin)
	})

	t.Run("store-backend dapr requires explicit decision and pin backends", func(t *testing.T) {
		const want = `decision-store-backend and pin-store-backend do not support "dapr"; explicitly set each to "file" or "postgres"`
		for _, args := range [][]string{
			{"--store-backend=dapr"},
			{"--store-backend=dapr", "--decision-store-backend=file"},
			{"--store-backend=dapr", "--pin-store-backend=file"},
			{"--store-backend=dapr", "--decision-store-backend=dapr", "--pin-store-backend=file"},
			{"--store-backend=dapr", "--decision-store-backend=memory", "--pin-store-backend=file"},
		} {
			cfg := serverConfig{daprGRPCPort: "50001"}
			cmd := newBackendResolutionCommand(t, &cfg, args...)
			_, err := resolveStoreBackends(cmd, cfg)
			require.EqualError(t, err, want, "args=%v", args)
		}
	})

	t.Run("store-backend dapr fails when decision and pin flags are not registered", func(t *testing.T) {
		cfg := serverConfig{
			daprGRPCPort:         "50001",
			decisionStoreBackend: "file",
			pinStoreBackend:      "file",
		}
		cmd := &cobra.Command{Use: "server"}
		cmd.Flags().StringVar(&cfg.storeBackend, "store-backend", "", "")
		require.NoError(t, cmd.Flags().Parse([]string{"--store-backend=dapr"}))
		_, err := resolveStoreBackends(cmd, cfg)
		require.EqualError(t, err, `decision-store-backend and pin-store-backend do not support "dapr"; explicitly set each to "file" or "postgres"`)
	})

	t.Run("store-backend dapr accepts explicit decision and pin", func(t *testing.T) {
		cfg := serverConfig{daprGRPCPort: "50001", postgresDSN: testServerPostgresDSN}
		cmd := newBackendResolutionCommand(t, &cfg,
			"--store-backend=dapr",
			"--decision-store-backend=postgres",
			"--pin-store-backend=file",
		)
		backends, err := resolveStoreBackends(cmd, cfg)
		require.NoError(t, err)
		require.Equal(t, "dapr", backends.eventJournal)
		require.Equal(t, "dapr", backends.run)
		require.Equal(t, "dapr", backends.schema)
		require.Equal(t, "postgres", backends.decision)
		require.Equal(t, "file", backends.pin)
	})

	t.Run("invalid and managed postgres configurations fail fast", func(t *testing.T) {
		cases := []struct {
			name   string
			cfg    serverConfig
			args   []string
			want   string
			secret string
		}{
			{
				name: "invalid global backend",
				cfg:  serverConfig{daprGRPCPort: "50001"},
				args: []string{"--store-backend=memory"},
				want: "store-backend must be",
			},
			{
				name: "managed mode refuses postgres",
				cfg:  serverConfig{postgresDSN: testServerPostgresDSN},
				args: []string{"--store-backend=postgres"},
				want: "require external Dapr mode",
			},
			{
				name: "missing dsn",
				cfg:  serverConfig{daprGRPCPort: "50001"},
				args: []string{"--store-backend=postgres"},
				want: "postgres dsn is required",
			},
			{
				name:   "invalid dsn redacts password",
				cfg:    serverConfig{daprGRPCPort: "50001"},
				args:   []string{"--store-backend=postgres", "--postgres-dsn=postgres://nib:super-secret-password@127.0.0.1:notaport/nib"},
				want:   "invalid postgres dsn",
				secret: "super-secret-password",
			},
			{
				name: "invalid schema",
				cfg:  serverConfig{daprGRPCPort: "50001", postgresDSN: testServerPostgresDSN},
				args: []string{"--store-backend=postgres", "--postgres-schema=Bad-Schema"},
				want: "invalid postgres schema",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := tc.cfg
				cmd := newBackendResolutionCommand(t, &cfg, tc.args...)
				_, err := resolveStoreBackends(cmd, cfg)
				require.Error(t, err)
				require.ErrorContains(t, err, tc.want)
				if tc.secret != "" {
					require.NotContains(t, err.Error(), tc.secret)
				}
			})
		}
	})
}

func TestNeedsStateDirMatrix(t *testing.T) {
	postgresAll := serverConfig{
		daprGRPCPort:         "50001",
		storeBackend:         "postgres",
		decisionStoreBackend: "postgres",
		pinStoreBackend:      "postgres",
	}
	withBlobDir := postgresAll
	withBlobDir.blob = blobFlags{dir: "/tmp/nib-blobs"}
	withBucket := postgresAll
	withBucket.blob = blobFlags{bucket: "nib-bucket"}

	managedWithBucket := withBucket
	managedWithBucket.daprGRPCPort = ""
	require.True(t, needsStateDir(managedWithBucket))
	require.True(t, needsStateDir(postgresAll), "default local BlobStore needs a state dir")

	withFileDecision := withBucket
	withFileDecision.decisionStoreBackend = "file"
	require.True(t, needsStateDir(withFileDecision), "any file store needs a state dir")

	require.False(t, needsStateDir(withBlobDir))
	require.False(t, needsStateDir(withBucket))

	mixedDapr := serverConfig{
		daprGRPCPort:         "50001",
		blob:                 blobFlags{bucket: "nib-bucket"},
		eventJournalBackend:  "dapr",
		runStoreBackend:      "dapr",
		schemaStoreBackend:   "dapr",
		decisionStoreBackend: "postgres",
		pinStoreBackend:      "postgres",
	}
	require.False(t, needsStateDir(mixedDapr))
}

func executeServerCommand(ctx context.Context, args ...string) error {
	cmd := newServerCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args)
	return cmd.ExecuteContext(ctx)
}

func TestServerCommandPostgresPreValidationBeforeStateDirAndRedaction(t *testing.T) {
	isolateServerPostgresEnv(t)
	root := t.TempDir()
	blockedBlob := filepath.Join(root, "blocked-blob")
	require.NoError(t, os.WriteFile(blockedBlob, nil, 0o600))

	cases := []struct {
		name       string
		args       []string
		envDSN     string
		want       string
		wantSecret string
	}{
		{
			name: "missing dsn",
			args: []string{"--dev", "--dapr-grpc-port=50001", "--store-backend=postgres"},
			want: "postgres dsn is required",
		},
		{
			name:       "invalid env dsn redacted",
			args:       []string{"--dev", "--dapr-grpc-port=50001", "--store-backend=postgres"},
			envDSN:     "postgres://nib:super-secret-password@127.0.0.1:notaport/nib",
			want:       "invalid postgres dsn",
			wantSecret: "super-secret-password",
		},
		{
			name: "managed mode rejected",
			args: []string{"--dev", "--store-backend=postgres", "--postgres-dsn=" + testServerPostgresDSN},
			want: "require external Dapr mode",
		},
		{
			name: "invalid schema rejected",
			args: []string{"--dev", "--dapr-grpc-port=50001", "--store-backend=postgres", "--postgres-dsn=" + testServerPostgresDSN, "--postgres-schema=Bad-Schema"},
			want: "invalid postgres schema",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateServerPostgresEnv(t)
			t.Setenv(envPostgresDSN, tc.envDSN)
			stateDir := filepath.Join(root, strings.ReplaceAll(tc.name, " ", "-")+"-state")
			args := append([]string{
				"--state-dir=" + stateDir,
				"--blob-dir=" + blockedBlob,
				"--auth-principals-file=",
				"--api-token=",
			}, tc.args...)
			err := executeServerCommand(t.Context(), args...)
			require.Error(t, err)
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "initialize BlobStore")
			if tc.wantSecret != "" {
				require.NotContains(t, err.Error(), tc.wantSecret)
			}
			_, statErr := os.Stat(stateDir)
			require.ErrorIs(t, statErr, os.ErrNotExist, "pre-validation must happen before state dir creation")
		})
	}
}

type closeFunc func() error

func (f closeFunc) Close() error { return f() }

type closeRecorder struct {
	mu     sync.Mutex
	events []string
}

func (r *closeRecorder) record(event string) {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
}

func (r *closeRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

type orderedPutDecisionStore struct {
	*server.MemoryDecisionStore
	recorder *closeRecorder
}

func (s *orderedPutDecisionStore) Close() error {
	s.recorder.record("decision")
	return nil
}

type orderedPinStore struct {
	*artifact.MemoryPinStore
	recorder *closeRecorder
}

func (s *orderedPinStore) Close() error {
	s.recorder.record("pin")
	return nil
}

type orderedEventJournalStore struct {
	*server.MemoryEventJournalStore
	recorder *closeRecorder
}

func (s *orderedEventJournalStore) Close() error {
	s.recorder.record("event-journal")
	return s.MemoryEventJournalStore.Close()
}

func newUnreachablePostgresPool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	poolCfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	poolCfg.MinConns = 0
	poolCfg.MaxConns = 1
	poolCfg.ConnConfig.ConnectTimeout = 50 * time.Millisecond
	pool, err := pgxpool.NewWithConfig(t.Context(), poolCfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func postgresPoolIsClosed(t *testing.T, pool *pgxpool.Pool) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	conn, err := pool.Acquire(ctx)
	if err == nil {
		conn.Release()
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "closed")
}

func installServerPostgresPoolHooks(t *testing.T, pool *pgxpool.Pool, verifyErr error) {
	t.Helper()
	origOpen := openServerPostgresPool
	origVerify := verifyServerPostgresSchema
	t.Cleanup(func() {
		openServerPostgresPool = origOpen
		verifyServerPostgresSchema = origVerify
	})
	openServerPostgresPool = func(context.Context, pgstore.Config) (*pgxpool.Pool, error) {
		return pool, nil
	}
	verifyServerPostgresSchema = func(context.Context, *pgxpool.Pool, string) error {
		return verifyErr
	}
}

func installMemoryPostgresStoreHooks(t *testing.T, recorder *closeRecorder) {
	t.Helper()
	origDecision := newPostgresDecisionStoreForBundle
	origPin := newPostgresPinStoreForBundle
	origRun := newPostgresRunStoreForBundle
	origSchema := newPostgresSchemaStoreForBundle
	origEvent := newPostgresEventJournalStoreForBundle
	t.Cleanup(func() {
		newPostgresDecisionStoreForBundle = origDecision
		newPostgresPinStoreForBundle = origPin
		newPostgresRunStoreForBundle = origRun
		newPostgresSchemaStoreForBundle = origSchema
		newPostgresEventJournalStoreForBundle = origEvent
	})
	newPostgresDecisionStoreForBundle = func(_ *pgxpool.Pool, _ string, clock func() time.Time) (server.DecisionStore, error) {
		return &orderedPutDecisionStore{MemoryDecisionStore: server.NewMemoryDecisionStore(clock), recorder: recorder}, nil
	}
	newPostgresPinStoreForBundle = func(_ *pgxpool.Pool, _ string) (artifact.PinStore, error) {
		return &orderedPinStore{MemoryPinStore: artifact.NewMemoryPinStore(), recorder: recorder}, nil
	}
	newPostgresRunStoreForBundle = func(_ *pgxpool.Pool, _ string, cfg server.RunStoreConfig) (server.RunStore, error) {
		return server.NewMemoryRunStore(cfg), nil
	}
	newPostgresSchemaStoreForBundle = func(_ *pgxpool.Pool, _ string, cfg server.SchemaStoreConfig) (server.SchemaStore, error) {
		return server.NewMemorySchemaStore(cfg), nil
	}
	newPostgresEventJournalStoreForBundle = func(_ *pgxpool.Pool, _ string, cfg server.EventJournalConfig) (server.EventJournalStore, error) {
		return &orderedEventJournalStore{MemoryEventJournalStore: server.NewMemoryEventJournalStore(cfg), recorder: recorder}, nil
	}
}

func startDummyDaprGRPC(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	transport := grpc.NewServer()
	t.Cleanup(transport.Stop)
	go func() { _ = transport.Serve(listener) }()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	return port
}

func TestServerPostgresSchemaGateFailuresClosePool(t *testing.T) {
	isolateServerPostgresEnv(t)
	sentinels := []error{
		pgmigrate.ErrSchemaNotInitialized,
		pgmigrate.ErrSchemaOutdated,
		pgmigrate.ErrSchemaTooNew,
		pgmigrate.ErrChecksumMismatch,
		pgmigrate.ErrSchemaCorrupted,
	}
	for _, sentinel := range sentinels {
		t.Run(sentinel.Error(), func(t *testing.T) {
			isolateServerPostgresEnv(t)
			pool := newUnreachablePostgresPool(t, testServerPostgresDSN)
			installServerPostgresPoolHooks(t, pool, sentinel)
			root := t.TempDir()
			args := []string{
				"--dev", "--auth-principals-file=", "--api-token=",
				"--state-dir=" + filepath.Join(root, "state"),
				"--blob-dir=" + filepath.Join(root, "blobs"),
				"--dapr-grpc-port=50001",
				"--store-backend=postgres",
				"--postgres-dsn=" + testServerPostgresDSN,
			}
			err := executeServerCommand(t.Context(), args...)
			require.Error(t, err)
			require.ErrorIs(t, err, sentinel)
			require.ErrorContains(t, err, "nib db migrate")
			require.NotContains(t, err.Error(), "super-secret-password")
			require.True(t, postgresPoolIsClosed(t, pool), "schema gate failure must close the shared pool")
		})
	}
}

func TestExternalServerClosesPoolOnBundleFailure(t *testing.T) {
	isolateServerPostgresEnv(t)
	grpcPort := startDummyDaprGRPC(t)
	pool := newUnreachablePostgresPool(t, testServerPostgresDSN)
	installServerPostgresPoolHooks(t, pool, nil)
	recorder := &closeRecorder{}
	installMemoryPostgresStoreHooks(t, recorder)
	newPostgresDecisionStoreForBundle = func(*pgxpool.Pool, string, func() time.Time) (server.DecisionStore, error) {
		return nil, errors.New("injected decision store failure")
	}
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	args := []string{
		"--dev", "--auth-principals-file=", "--api-token=",
		"--listen=127.0.0.1:0", "--internal-listen=127.0.0.1:0",
		"--state-dir=" + stateDir,
		"--blob-dir=" + filepath.Join(root, "blobs"),
		"--dapr-grpc-port=" + grpcPort,
		"--store-backend=postgres",
		"--postgres-dsn=" + testServerPostgresDSN,
	}
	err := executeServerCommand(t.Context(), args...)
	require.Error(t, err)
	require.ErrorContains(t, err, "initialize decision store")
	require.ErrorContains(t, err, "injected decision store failure")
	require.NotContains(t, err.Error(), "super-secret-password")
	require.True(t, postgresPoolIsClosed(t, pool), "bundle failure must close the shared pool")
	require.Equal(t, []string{"pin"}, recorder.snapshot(), "bundle rollback must close the already-created pin store")
	_, statErr := os.Stat(stateDir)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestExternalServerClosesPoolOnStartInternalFailure(t *testing.T) {
	isolateServerPostgresEnv(t)
	grpcPort := startDummyDaprGRPC(t)
	pool := newUnreachablePostgresPool(t, testServerPostgresDSN)
	installServerPostgresPoolHooks(t, pool, nil)
	recorder := &closeRecorder{}
	installMemoryPostgresStoreHooks(t, recorder)

	origStartInternal := startServerInternal
	t.Cleanup(func() { startServerInternal = origStartInternal })
	startServerInternal = func(*server.Server, context.Context) error {
		return errors.New("injected internal start failure")
	}
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	args := []string{
		"--dev", "--auth-principals-file=", "--api-token=",
		"--listen=127.0.0.1:0", "--internal-listen=127.0.0.1:0",
		"--state-dir=" + stateDir,
		"--blob-dir=" + filepath.Join(root, "blobs"),
		"--dapr-grpc-port=" + grpcPort,
		"--store-backend=postgres",
		"--postgres-dsn=" + testServerPostgresDSN,
	}
	err := executeServerCommand(t.Context(), args...)
	require.Error(t, err)
	require.ErrorContains(t, err, "start internal server")
	require.ErrorContains(t, err, "injected internal start failure")
	require.NotContains(t, err.Error(), "super-secret-password")
	require.True(t, postgresPoolIsClosed(t, pool), "StartInternal failure must close the shared pool")
	require.Equal(t, []string{"event-journal", "decision", "pin"}, recorder.snapshot())
	_, statErr := os.Stat(stateDir)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

type notifyBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	once    sync.Once
	written chan struct{}
}

func newNotifyBuffer() *notifyBuffer {
	return &notifyBuffer{written: make(chan struct{})}
}

func (w *notifyBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	w.once.Do(func() { close(w.written) })
	return n, err
}

func TestExternalPostgresServerSkipsStateDirAndWritesNoLocalState(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stateDir func(root string) string
	}{
		{name: "explicit unused state dir", stateDir: func(root string) string { return filepath.Join(root, "state") }},
		{name: "empty state dir", stateDir: func(string) string { return "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateServerPostgresEnv(t)
			grpcPort := startDummyDaprGRPC(t)
			pool := newUnreachablePostgresPool(t, testServerPostgresDSN)
			installServerPostgresPoolHooks(t, pool, nil)
			recorder := &closeRecorder{}
			installMemoryPostgresStoreHooks(t, recorder)

			root := t.TempDir()
			stateDir := tc.stateDir(root)
			args := []string{
				"--dev", "--auth-principals-file=", "--api-token=",
				"--listen=127.0.0.1:0", "--internal-listen=127.0.0.1:0",
				"--state-dir=" + stateDir,
				"--blob-dir=" + filepath.Join(root, "blobs"),
				"--dapr-grpc-port=" + grpcPort,
				"--store-backend=postgres",
				"--postgres-dsn=" + testServerPostgresDSN,
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cmd := newServerCommand()
			out := newNotifyBuffer()
			cmd.SetOut(out)
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs(args)
			errCh := make(chan error, 1)
			go func() { errCh <- cmd.ExecuteContext(ctx) }()

			select {
			case <-out.written:
			case <-time.After(5 * time.Second):
				cancel()
				t.Fatal("timed out waiting for nib server banner")
			}
			cancel()
			select {
			case err := <-errCh:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for nib server shutdown")
			}

			require.True(t, postgresPoolIsClosed(t, pool))
			require.Equal(t, []string{"event-journal", "decision", "pin"}, recorder.snapshot())
			if stateDir != "" {
				_, statErr := os.Stat(stateDir)
				require.ErrorIs(t, statErr, os.ErrNotExist, "external postgres mode must not create a state dir")
			}
			for _, name := range []string{
				"artifact-pins.json", "nib-decisions.json", "nib-runs.json",
				"nib-schemas.json", "nib-events.jsonl", "nameresolution.db",
			} {
				_, statErr := os.Stat(filepath.Join(root, name))
				require.ErrorIs(t, statErr, os.ErrNotExist, "unexpected local state file %s", name)
			}
		})
	}
}

type recordingDaprClient struct {
	daprclient.Client
	onClose func()
}

func (c *recordingDaprClient) Close() {
	if c.onClose != nil {
		c.onClose()
	}
}

func TestExternalServerCleanupLIFOOrder(t *testing.T) {
	recorder := &closeRecorder{}
	pool := newUnreachablePostgresPool(t, testServerPostgresDSN)
	closers := &serverStoreClosers{}
	closers.add(closeFunc(func() error {
		recorder.record("first-added")
		return nil
	}))
	closers.add(closeFunc(func() error {
		recorder.record("second-added")
		return nil
	}))
	client := &recordingDaprClient{onClose: func() {
		recorder.record("client")
		require.False(t, postgresPoolIsClosed(t, pool), "dapr client must close before the postgres pool")
	}}
	cleanup := &externalServerCleanup{
		stopBlobGC: func() { recorder.record("blob-gc") },
		closers:    closers,
		client:     client,
		pool:       pool,
	}
	require.NoError(t, cleanup.close())
	require.Equal(t, []string{"blob-gc", "second-added", "first-added", "client"}, recorder.snapshot())
	require.True(t, postgresPoolIsClosed(t, pool))
}
