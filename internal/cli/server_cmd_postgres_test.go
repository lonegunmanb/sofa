package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/pgmigrate"
	"github.com/lonegunmanb/sofa/nib/pgstore"
)

const testServerPostgresDSN = "postgres://sofa_user:sofa-secret-pass@127.0.0.1:5432/sofa_test?sslmode=disable"

const testServerPostgresSecret = "sofa-secret-pass"

type pgCloseRecorder struct {
	mu     sync.Mutex
	events []string
}

func (r *pgCloseRecorder) record(event string) {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
}

func (r *pgCloseRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

func (r *pgCloseRecorder) count(event string) int {
	count := 0
	for _, recorded := range r.snapshot() {
		if recorded == event {
			count++
		}
	}
	return count
}

type pgRecordingPinStore struct {
	*artifact.MemoryPinStore
	recorder *pgCloseRecorder
}

func (s *pgRecordingPinStore) Close() error {
	s.recorder.record("pin")
	return nil
}

func newUnreachableServerPostgresPool(t *testing.T, dsn string) *pgxpool.Pool {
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

func serverPostgresPoolIsClosed(t *testing.T, pool *pgxpool.Pool) bool {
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

func installDistributedPostgresHooks(
	t *testing.T,
	pool *pgxpool.Pool,
	verifyErr error,
	recorder *pgCloseRecorder,
) *string {
	t.Helper()
	origOpen := openDistributedPostgresPoolFn
	origVerify := verifyDistributedPostgresSchemaFn
	origPin := newDistributedPostgresPinStoreFn
	origClose := closeDistributedPostgresPoolFn
	t.Cleanup(func() {
		openDistributedPostgresPoolFn = origOpen
		verifyDistributedPostgresSchemaFn = origVerify
		newDistributedPostgresPinStoreFn = origPin
		closeDistributedPostgresPoolFn = origClose
	})
	verifiedSchema := new(string)
	openDistributedPostgresPoolFn = func(context.Context, pgstore.Config) (*pgxpool.Pool, error) {
		return pool, nil
	}
	verifyDistributedPostgresSchemaFn = func(_ context.Context, _ *pgxpool.Pool, schema string) error {
		*verifiedSchema = schema
		return verifyErr
	}
	newDistributedPostgresPinStoreFn = func(*pgxpool.Pool, string) (artifact.PinStore, error) {
		return &pgRecordingPinStore{MemoryPinStore: artifact.NewMemoryPinStore(), recorder: recorder}, nil
	}
	closeDistributedPostgresPoolFn = func(p *pgxpool.Pool) {
		recorder.record("pool")
		if p != nil {
			p.Close()
		}
	}
	return verifiedSchema
}

func TestResolveServerPostgresConfigMatrix(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		storeBackend string
		dsnFlag      string
		schemaFlag   string
		dev          bool
		env          map[string]string
		want         serverPostgresConfig
		wantErr      string
		wantUsage    bool
		wantSecret   string
	}{
		{
			name: "blank backend defaults to file and ignores env",
			env: map[string]string{
				envSofaPostgresDSN:    "not-a-valid-dsn",
				envNibPostgresDSN:     "not-a-valid-dsn",
				envSofaPostgresSchema: "Bad-Schema",
			},
			want: serverPostgresConfig{StoreBackend: serverStoreBackendFile},
		},
		{
			name:         "explicit file backend normalizes and ignores env",
			storeBackend: "  FiLe  ",
			env:          map[string]string{envSofaPostgresDSN: "not-a-valid-dsn"},
			want:         serverPostgresConfig{StoreBackend: serverStoreBackendFile},
		},
		{
			name:         "dev mode ignores ambient postgres env",
			storeBackend: serverStoreBackendFile,
			dev:          true,
			env:          map[string]string{envSofaPostgresDSN: "not-a-valid-dsn"},
			want:         serverPostgresConfig{StoreBackend: serverStoreBackendFile},
		},
		{
			name:         "dapr backend rejected",
			storeBackend: "dapr",
			wantErr:      "--store-backend=dapr is not supported",
			wantUsage:    true,
		},
		{
			name:         "unknown backend rejected",
			storeBackend: "memory",
			wantErr:      `--store-backend must be "file" or "postgres"`,
			wantUsage:    true,
		},
		{
			name:         "dev with postgres rejected",
			storeBackend: "postgres",
			dev:          true,
			dsnFlag:      testServerPostgresDSN,
			wantErr:      "cannot be combined with --dev",
			wantUsage:    true,
		},
		{
			name:         "postgres requires dsn",
			storeBackend: "POSTGRES",
			wantErr:      "requires a PostgreSQL DSN",
			wantUsage:    true,
		},
		{
			name:         "invalid dsn flag redacts password",
			storeBackend: "postgres",
			dsnFlag:      "postgres://sofa_user:sofa-secret-pass@127.0.0.1:notaport/sofa",
			wantErr:      "invalid --postgres-dsn",
			wantUsage:    true,
			wantSecret:   testServerPostgresSecret,
		},
		{
			name:         "invalid env dsn redacts password",
			storeBackend: "postgres",
			env: map[string]string{
				envSofaPostgresDSN: "postgres://sofa_user:sofa-secret-pass@127.0.0.1:notaport/sofa",
			},
			wantErr:    "invalid --postgres-dsn",
			wantUsage:  true,
			wantSecret: testServerPostgresSecret,
		},
		{
			name:         "invalid schema rejected",
			storeBackend: "postgres",
			dsnFlag:      testServerPostgresDSN,
			schemaFlag:   "Bad-Schema",
			wantErr:      "invalid postgres schema name",
			wantUsage:    true,
		},
		{
			name:         "flag dsn and schema win",
			storeBackend: "postgres",
			dsnFlag:      testServerPostgresDSN,
			schemaFlag:   "explicit_schema",
			env: map[string]string{
				envSofaPostgresDSN:    "postgres://other:otherpass@127.0.0.1:5432/other",
				envNibPostgresDSN:     "postgres://other:otherpass@127.0.0.1:5432/other",
				envSofaPostgresSchema: "env_schema",
			},
			want: serverPostgresConfig{
				StoreBackend: serverStoreBackendPostgres,
				DSN:          testServerPostgresDSN,
				Schema:       "explicit_schema",
			},
		},
		{
			name:         "sofa env wins over nib env",
			storeBackend: "postgres",
			env: map[string]string{
				envSofaPostgresDSN:    testServerPostgresDSN,
				envNibPostgresDSN:     "postgres://other:otherpass@127.0.0.1:5432/other",
				envSofaPostgresSchema: "sofa_schema",
				envNibPostgresSchema:  "nib_schema",
			},
			want: serverPostgresConfig{
				StoreBackend: serverStoreBackendPostgres,
				DSN:          testServerPostgresDSN,
				Schema:       "sofa_schema",
			},
		},
		{
			name:         "nib env fallback and public schema default",
			storeBackend: "postgres",
			env: map[string]string{
				envNibPostgresDSN:    testServerPostgresDSN,
				envNibPostgresSchema: "nib_schema",
			},
			want: serverPostgresConfig{
				StoreBackend: serverStoreBackendPostgres,
				DSN:          testServerPostgresDSN,
				Schema:       "nib_schema",
			},
		},
		{
			name:         "schema defaults to public",
			storeBackend: "postgres",
			env:          map[string]string{envSofaPostgresDSN: testServerPostgresDSN},
			want: serverPostgresConfig{
				StoreBackend: serverStoreBackendPostgres,
				DSN:          testServerPostgresDSN,
				Schema:       "public",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveServerPostgresConfig(
				tc.storeBackend, tc.dsnFlag, tc.schemaFlag, tc.dev, mapLookupEnv(tc.env),
			)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				if tc.wantUsage {
					assert.Equal(t, ExitUsage, ExitCode(err), "expected a usageError (exit code 2)")
				}
				if tc.wantSecret != "" {
					assert.NotContains(t, err.Error(), tc.wantSecret)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestServerCommandPostgresFlagsDefaultsAndHelp(t *testing.T) {
	const helpSecret = "help-secret-password"
	envDSN := "postgres://sofa_user:" + helpSecret + "@127.0.0.1:5432/sofa?sslmode=disable"
	opts := Options{LookupEnv: mapLookupEnv(map[string]string{
		envSofaPostgresDSN:    envDSN,
		envSofaPostgresSchema: "help_schema",
	})}
	cmd := newServerCommand(opts)
	flags := cmd.Flags()
	dsnDefault, err := flags.GetString("postgres-dsn")
	require.NoError(t, err)
	assert.Empty(t, dsnDefault, "--postgres-dsn default must stay empty to avoid --help leakage")
	schemaDefault, err := flags.GetString("postgres-schema")
	require.NoError(t, err)
	assert.Empty(t, schemaDefault)
	backendDefault, err := flags.GetString("store-backend")
	require.NoError(t, err)
	assert.Equal(t, "file", backendDefault)

	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--help"})
	require.NoError(t, cmd.Execute())
	help := stdout.String()
	assert.NotContains(t, help, helpSecret)
	assert.NotContains(t, help, envDSN)
	assert.Contains(t, help, envSofaPostgresDSN)
	assert.Contains(t, help, envNibPostgresDSN)
	assert.Contains(t, help, envSofaPostgresSchema)
	assert.Contains(t, help, envNibPostgresSchema)
	assert.Contains(t, help, "file or postgres")
}

func TestServerCommandRejectsInvalidBackendWithExitCode2(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "dev with postgres", args: []string{"server", "--dev", "--store-backend=postgres", "--postgres-dsn=" + testServerPostgresDSN}},
		{name: "dapr backend", args: []string{"server", "--store-backend=dapr"}},
		{name: "unknown backend", args: []string{"server", "--store-backend=sqlite"}},
		{name: "postgres without dsn", args: []string{"server", "--store-backend=postgres"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := Run(t.Context(), tc.args, strings.NewReader(""), &stdout, &stderr, Options{
				WorkingDir: t.TempDir(),
				LookupEnv:  mapLookupEnv(map[string]string{}),
			})
			assert.Equal(t, 2, code, "stderr=%s", stderr.String())
			assert.Empty(t, stdout.String())
			assert.NotContains(t, stderr.String(), testServerPostgresSecret)
		})
	}
}

func TestServerCommandIgnoresPostgresEnvInDevAndFileModes(t *testing.T) {
	env := map[string]string{
		envSofaPostgresDSN:    "postgres://sofa_user:sofa-secret-pass@127.0.0.1:notaport/sofa",
		envNibPostgresDSN:     "not-a-valid-dsn",
		envSofaPostgresSchema: "Bad-Schema",
	}

	t.Run("dev mode ignores ambient postgres env", func(t *testing.T) {
		captured := captureDevServerConfig(t)
		_, err := runServerCommandForTest(t, env,
			"server", "--dev", "--listen", "127.0.0.1:0", "--internal-listen", "127.0.0.1:0",
			"--api-token", "tok", "--state-dir", t.TempDir(), "--blob-dir", t.TempDir(),
		)
		require.ErrorIs(t, err, errDaemonCaptureStop)
		assert.Equal(t, "127.0.0.1:0", captured.PublicAddr)
	})

	t.Run("distributed file mode ignores ambient postgres env", func(t *testing.T) {
		captured := captureDistributedServerConfig(t)
		_, err := runServerCommandForTest(t, env,
			"server", "--listen", "127.0.0.1:0", "--api-token", "tok",
			"--state-dir", t.TempDir(), "--blob-dir", t.TempDir(),
		)
		require.ErrorIs(t, err, errDaemonCaptureStop)
		assert.Equal(t, serverStoreBackendFile, captured.StoreBackend)
		assert.Empty(t, captured.PostgresDSN)
		assert.Empty(t, captured.PostgresSchema)
	})
}

func TestServerCommandPostgresPreValidationHappensBeforeBlobOpenAndRedactsDSN(t *testing.T) {
	root := t.TempDir()
	blockedBlob := filepath.Join(root, "blocked-blob")
	require.NoError(t, os.WriteFile(blockedBlob, nil, 0o600))

	cases := []struct {
		name       string
		args       []string
		env        map[string]string
		want       string
		wantSecret string
	}{
		{
			name: "missing dsn",
			args: []string{"--store-backend=postgres"},
			want: "requires a PostgreSQL DSN",
		},
		{
			name: "invalid env dsn redacted",
			args: []string{"--store-backend=postgres"},
			env: map[string]string{
				envSofaPostgresDSN: "postgres://sofa_user:sofa-secret-pass@127.0.0.1:notaport/sofa",
			},
			want:       "invalid --postgres-dsn",
			wantSecret: testServerPostgresSecret,
		},
		{
			name:       "invalid schema",
			args:       []string{"--store-backend=postgres", "--postgres-dsn=" + testServerPostgresDSN, "--postgres-schema=Bad-Schema"},
			want:       "invalid postgres schema name",
			wantSecret: testServerPostgresSecret,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := filepath.Join(root, strings.ReplaceAll(tc.name, " ", "-")+"-state")
			args := append([]string{
				"server",
				"--listen", "127.0.0.1:0",
				"--internal-listen", "127.0.0.1:0",
				"--api-token", "tok",
				"--state-dir", stateDir,
				"--blob-dir", blockedBlob,
			}, tc.args...)
			var stdout, stderr bytes.Buffer
			code := Run(t.Context(), args, strings.NewReader(""), &stdout, &stderr, Options{
				WorkingDir: root,
				LookupEnv:  mapLookupEnv(tc.env),
			})
			assert.Equal(t, 2, code, "stderr=%s", stderr.String())
			assert.Contains(t, stderr.String(), tc.want)
			assert.NotContains(t, stderr.String(), "initialize BlobStore")
			if tc.wantSecret != "" {
				assert.NotContains(t, stderr.String(), tc.wantSecret)
			}
			_, statErr := os.Stat(stateDir)
			assert.ErrorIs(t, statErr, os.ErrNotExist, "pre-validation must fail before state dir creation")
		})
	}
}

func TestDistributedPostgresSchemaGateBlocksAllSentinelsAndClosesPoolOnce(t *testing.T) {
	sentinels := []error{
		pgmigrate.ErrSchemaNotInitialized,
		pgmigrate.ErrSchemaOutdated,
		pgmigrate.ErrSchemaTooNew,
		pgmigrate.ErrChecksumMismatch,
		pgmigrate.ErrSchemaCorrupted,
	}
	for _, sentinel := range sentinels {
		t.Run(sentinel.Error(), func(t *testing.T) {
			snapshotProcessEnv(t, "DAPR_GRPC_PORT", "DAPR_API_TOKEN")
			pool := newUnreachableServerPostgresPool(t, testServerPostgresDSN)
			recorder := &pgCloseRecorder{}
			verifiedSchema := installDistributedPostgresHooks(t, pool, sentinel, recorder)
			root := t.TempDir()
			var stdout, stderr bytes.Buffer
			code := Run(t.Context(), []string{
				"server",
				"--listen", "127.0.0.1:0",
				"--internal-listen", "127.0.0.1:0",
				"--api-token", "tok",
				"--state-dir", filepath.Join(root, "state"),
				"--blob-dir", filepath.Join(root, "blobs"),
				"--dapr-grpc-port", closedLoopbackPort(t),
				"--store-backend=postgres",
				"--postgres-dsn=" + testServerPostgresDSN,
				"--postgres-schema=tenant",
			}, strings.NewReader(""), &stdout, &stderr, Options{
				WorkingDir: root,
				LookupEnv:  mapLookupEnv(map[string]string{}),
			})
			assert.Equal(t, ExitFailure, code)
			assert.NotContains(t, stdout.String(), "sofa server listening", "schema gate must fail before public listener")
			assert.Contains(t, stderr.String(), "sofa db migrate")
			assert.NotContains(t, stderr.String(), testServerPostgresSecret)
			assert.Equal(t, "tenant", *verifiedSchema)
			assert.Equal(t, 1, recorder.count("pool"), "schema gate failure must close the pool exactly once")
			assert.True(t, serverPostgresPoolIsClosed(t, pool))
			assert.Zero(t, recorder.count("pin"), "schema gate must fail before constructing the pin store")
		})
	}
}

func TestDistributedPostgresClosesPoolOnceOnConnectFailure(t *testing.T) {
	snapshotProcessEnv(t, "DAPR_GRPC_PORT", "DAPR_API_TOKEN")
	origDialTimeout := externalDaprDialTimeout
	externalDaprDialTimeout = 100 * time.Millisecond
	t.Cleanup(func() { externalDaprDialTimeout = origDialTimeout })

	pool := newUnreachableServerPostgresPool(t, testServerPostgresDSN)
	recorder := &pgCloseRecorder{}
	installDistributedPostgresHooks(t, pool, nil, recorder)
	root := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := Run(t.Context(), []string{
		"server",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "tok",
		"--state-dir", filepath.Join(root, "state"),
		"--blob-dir", filepath.Join(root, "blobs"),
		"--dapr-grpc-port", closedLoopbackPort(t),
		"--store-backend=postgres",
		"--postgres-dsn=" + testServerPostgresDSN,
	}, strings.NewReader(""), &stdout, &stderr, Options{
		WorkingDir: root,
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	assert.Equal(t, ExitFailure, code)
	assert.Contains(t, stderr.String(), "connect external Dapr sidecar")
	assert.NotContains(t, stderr.String(), testServerPostgresSecret)
	assert.Equal(t, 1, recorder.count("pool"), "partial startup failure must close the pool exactly once")
	assert.Equal(t, 1, recorder.count("pin"), "partial startup failure must close the postgres pin store")
	assert.True(t, serverPostgresPoolIsClosed(t, pool))
	assert.Equal(t, []string{"pin", "pool"}, recorder.snapshot(), "pin store must close before the pool")
}

func TestDistributedPostgresNormalShutdownClosesResourcesOnceInOrder(t *testing.T) {
	snapshotProcessEnv(t, "DAPR_GRPC_PORT", "DAPR_API_TOKEN")
	port := startLoopbackGRPCServer(t)
	pool := newUnreachableServerPostgresPool(t, testServerPostgresDSN)
	recorder := &pgCloseRecorder{}
	installDistributedPostgresHooks(t, pool, nil, recorder)
	origBlobGC := startDistributedBlobGCFn
	t.Cleanup(func() { startDistributedBlobGCFn = origBlobGC })
	startDistributedBlobGCFn = func(context.Context, blob.Store, artifact.PinStore, time.Duration, string, *cobra.Command) (func(), error) {
		return func() { recorder.record("blob-gc") }, nil
	}
	root := t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stdout := &lockedBuffer{}
	stderr := &lockedBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{
			"server",
			"--listen", "127.0.0.1:0",
			"--internal-listen", "127.0.0.1:0",
			"--api-token", "tok",
			"--state-dir", filepath.Join(root, "state"),
			"--blob-dir", filepath.Join(root, "blobs"),
			"--dapr-grpc-port", port,
			"--store-backend=postgres",
			"--postgres-dsn=" + testServerPostgresDSN,
		}, strings.NewReader(""), stdout, stderr, Options{
			WorkingDir: root,
			LookupEnv:  mapLookupEnv(map[string]string{}),
		})
	}()

	awaitServerReady(t, stdout, done, stderr)
	cancel()
	select {
	case code := <-done:
		require.Equal(t, ExitSuccess, code, stderr.String())
	case <-time.After(20 * time.Second):
		t.Fatal("distributed postgres server did not shut down after cancellation")
	}

	assert.Equal(t, 1, recorder.count("pool"), "normal shutdown must close the pool exactly once")
	assert.Equal(t, 1, recorder.count("pin"), "normal shutdown must close the postgres pin store exactly once")
	assert.Equal(t, []string{"blob-gc", "pin", "pool"}, recorder.snapshot(),
		"blob GC must stop before the pin store and pool close")
	assert.True(t, serverPostgresPoolIsClosed(t, pool))
}

func TestDistributedPostgresClosesPoolOnceOnBlobGCStartupFailure(t *testing.T) {
	snapshotProcessEnv(t, "DAPR_GRPC_PORT", "DAPR_API_TOKEN")
	pool := newUnreachableServerPostgresPool(t, testServerPostgresDSN)
	recorder := &pgCloseRecorder{}
	installDistributedPostgresHooks(t, pool, nil, recorder)
	origBlobGC := startDistributedBlobGCFn
	t.Cleanup(func() { startDistributedBlobGCFn = origBlobGC })
	startDistributedBlobGCFn = func(context.Context, blob.Store, artifact.PinStore, time.Duration, string, *cobra.Command) (func(), error) {
		return nil, errors.New("injected blob gc startup failure")
	}
	root := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := Run(t.Context(), []string{
		"server",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "tok",
		"--state-dir", filepath.Join(root, "state"),
		"--blob-dir", filepath.Join(root, "blobs"),
		"--dapr-grpc-port", closedLoopbackPort(t),
		"--store-backend=postgres",
		"--postgres-dsn=" + testServerPostgresDSN,
	}, strings.NewReader(""), &stdout, &stderr, Options{
		WorkingDir: root,
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	assert.Equal(t, ExitFailure, code)
	assert.Contains(t, stderr.String(), "injected blob gc startup failure")
	assert.Equal(t, 1, recorder.count("pool"))
	assert.Equal(t, 1, recorder.count("pin"))
	assert.Equal(t, []string{"pin", "pool"}, recorder.snapshot())
	assert.True(t, serverPostgresPoolIsClosed(t, pool))
}

func TestDistributedPostgresSkipsLocalPinFileAndCloseIsIdempotent(t *testing.T) {
	pool := newUnreachableServerPostgresPool(t, testServerPostgresDSN)
	recorder := &pgCloseRecorder{}
	installDistributedPostgresHooks(t, pool, nil, recorder)
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")

	env, err := prepareDistributedEnvironment(t.Context(), distributedServerConfig{
		StateDir:       stateDir,
		BlobFlags:      blobStoreFlags{BlobDir: filepath.Join(root, "blobs")},
		StoreBackend:   serverStoreBackendPostgres,
		PostgresDSN:    testServerPostgresDSN,
		PostgresSchema: "public",
	})
	require.NoError(t, err)
	_, statErr := os.Stat(filepath.Join(stateDir, "artifact-pins.json"))
	assert.ErrorIs(t, statErr, os.ErrNotExist, "postgres pin store must never create artifact-pins.json")
	_, ok := env.pinStore.(*pgRecordingPinStore)
	assert.True(t, ok, "postgres mode must use the Postgres-backed pin store")

	require.NoError(t, env.Close())
	require.NoError(t, env.Close())
	assert.Equal(t, 1, recorder.count("pin"), "Close must be idempotent for the pin store")
	assert.Equal(t, 1, recorder.count("pool"), "Close must be idempotent for the pool")
	assert.Equal(t, []string{"pin", "pool"}, recorder.snapshot())
}

func TestOpenDistributedPostgresClosesPoolOnFactoryFailures(t *testing.T) {
	t.Run("pin store factory failure", func(t *testing.T) {
		pool := newUnreachableServerPostgresPool(t, testServerPostgresDSN)
		recorder := &pgCloseRecorder{}
		installDistributedPostgresHooks(t, pool, nil, recorder)
		newDistributedPostgresPinStoreFn = func(*pgxpool.Pool, string) (artifact.PinStore, error) {
			return nil, errors.New("injected pin store failure")
		}
		_, _, err := openDistributedPostgres(t.Context(), serverPostgresConfig{
			StoreBackend: serverStoreBackendPostgres,
			DSN:          testServerPostgresDSN,
			Schema:       "public",
		})
		require.ErrorContains(t, err, "injected pin store failure")
		assert.NotContains(t, err.Error(), testServerPostgresSecret)
		assert.Equal(t, 1, recorder.count("pool"))
	})

	t.Run("pool factory failure with non-nil pool closes once", func(t *testing.T) {
		pool := newUnreachableServerPostgresPool(t, testServerPostgresDSN)
		recorder := &pgCloseRecorder{}
		installDistributedPostgresHooks(t, pool, nil, recorder)
		openDistributedPostgresPoolFn = func(context.Context, pgstore.Config) (*pgxpool.Pool, error) {
			return pool, errors.New("injected open failure")
		}
		_, _, err := openDistributedPostgres(t.Context(), serverPostgresConfig{
			StoreBackend: serverStoreBackendPostgres,
			DSN:          testServerPostgresDSN,
			Schema:       "public",
		})
		require.ErrorContains(t, err, "injected open failure")
		assert.NotContains(t, err.Error(), testServerPostgresSecret)
		assert.Equal(t, 1, recorder.count("pool"))
	})
}
