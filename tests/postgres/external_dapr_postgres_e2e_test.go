//go:build postgres_e2e

package postgres_e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/pgmigrate"
	"github.com/lonegunmanb/sofa/nib/pgstore"
)

const (
	e2eDSNEnv             = "SOFA_TEST_POSTGRES_DSN"
	e2eFallbackDSNEnv     = "NIB_TEST_POSTGRES_DSN"
	e2eRequireEnv         = "NIB_REQUIRE_POSTGRES_E2E"
	e2eFallbackRequireEnv = "SOFA_REQUIRE_POSTGRES_E2E"
	e2eSchemaPrefix       = "sofa_ext_dapr_"
	e2eNamespace          = "ext-dapr-e2e"
	e2eAPIKey             = "ext-dapr-e2e-api-token"
	e2eAppTokenNib        = "ext-dapr-e2e-nib-app-token"
	e2eAppTokenSofa       = "ext-dapr-e2e-sofa-app-token"
	e2eDaprTokenNib       = "ext-dapr-e2e-nib-dapr-token"
	e2eDaprTokenSofa      = "ext-dapr-e2e-sofa-dapr-token"
	e2eNibAppID           = "nib-ext-dapr-e2e"
	e2eSofaAppID          = "sofa-ext-dapr-e2e"
	e2eStartupTimeout     = 60 * time.Second
	e2eShutdownTimeout    = 15 * time.Second
	e2eCLITimeout         = 45 * time.Second
	e2eCleanupTimeout     = 15 * time.Second
	e2eActorInvokeTimeout = 20 * time.Second
	e2eTaskExecutor       = "sofa.worker.v1"
	e2eTaskRunID          = "run-ext-dapr-e2e"
	e2eTaskGeneration     = uint64(1)
	e2eLeaseID            = "lease-ext-dapr-e2e"
	e2eLeaseKey           = "lease-key-ext-dapr-e2e"
	e2eLeaseProcessID     = "worker-ext-dapr-e2e"
	e2eDecisionID         = "decision-ext-dapr-e2e"
	e2eSchemaService      = "ext-dapr-service"
	e2eSchemaExecutor     = "echo"
	e2eEnvKey             = "SOFA_EXT_DAPR_E2E_KEY"
	e2eEnvValue           = "persisted-through-config-actor"
	e2eSofaPinHolder      = "sofa.ext-dapr-e2e"
	e2eSofaPinBlobKey     = "sofa/ext-dapr-e2e/artifact.bin"
	e2eNibPinBlobKey      = "nib/ext-dapr-e2e/result.txt"
	e2eDaprStateTable     = "dapr_actor_state"
	e2eDaprMetadataTable  = "dapr_actor_metadata"
)

var e2eForbiddenLocalFiles = []string{
	"actor-state.db",
	"nameresolution.db",
	"nib-decisions.json",
	"artifact-pins.json",
	"nib-runs.json",
	"nib-schemas.json",
	"nib-events.jsonl",
	"dapr-config.yaml",
}

type e2ePostgresEnv struct {
	dsn    string
	schema string
	admin  *pgx.Conn
	pool   *pgxpool.Pool
}

type managedProc struct {
	name     string
	cmd      *exec.Cmd
	logPath  string
	exited   chan struct{}
	waitErr  error
	stopOnce sync.Once
}

type e2eScheduler struct {
	proc      *managedProc
	addr      string
	healthURL string
}

type e2eDaprSpec struct {
	name          string
	appID         string
	appPort       int
	appAPIToken   string
	daprAPIToken  string
	schedulerAddr string
	resourcesDir  string
	workDir       string
	logPath       string
}

type e2eDapr struct {
	proc         *managedProc
	appID        string
	httpPort     int
	grpcPort     int
	appPort      int
	appAPIToken  string
	daprAPIToken string
}

type e2eServerSpec struct {
	name         string
	bin          string
	args         []string
	workDir      string
	logPath      string
	env          map[string]string
	healthURL    string
	apiToken     string
	internalPort int
	publicPort   int
}

type e2eServer struct {
	proc       *managedProc
	baseURL    string
	apiToken   string
	publicPort int
}

type cliResult struct {
	stdout   string
	stderr   string
	exitCode int
	err      error
}

func TestExternalDaprPostgresRestartRecoveryE2E(t *testing.T) {
	dsn := requireE2EDSN(t)
	daprdBin, schedulerBin := requireE2EDaprBinaries(t)
	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	logDir := filepath.Join(root, "logs")
	mustMkdirAll(t, workDir, 0o755)
	mustMkdirAll(t, logDir, 0o755)
	repoRoot := findRepoRoot(t)
	nibBin := buildE2EBinary(t, repoRoot, "nib", "./nib/cmd/nib", filepath.Join(root, "bin"))
	sofaBin := buildE2EBinary(t, repoRoot, "sofa", "./cmd/sofa", filepath.Join(root, "bin"))

	pgEnv := newE2EPostgresEnv(t, dsn)
	scheduler := startE2EScheduler(t, schedulerBin, root, workDir)
	resourcesDir := filepath.Join(root, "components")
	writeE2EComponents(t, resourcesDir, pgEnv.schema, dsn)
	mustNotExist(t, filepath.Join(resourcesDir, "dapr-config.yaml"))

	nibInternalPort := reserveLoopbackPort(t)
	nibPublicPort := reserveLoopbackPort(t)
	sofaInternalPort := reserveLoopbackPort(t)
	sofaPublicPort := reserveLoopbackPort(t)

	uninitNib := runCLI(t, e2eCLITimeout, nibBin, []string{
		"server",
		"--listen=127.0.0.1:" + strconv.Itoa(nibPublicPort),
		"--internal-listen=127.0.0.1:" + strconv.Itoa(nibInternalPort),
		"--dapr-grpc-port=65535",
		"--store-backend=postgres",
		"--postgres-dsn=" + dsn,
		"--postgres-schema=" + pgEnv.schema,
		"--blob-dir=" + filepath.Join(root, "uninit-blob-nib"),
		"--api-token=" + e2eAPIKey,
		"--app-api-token=" + e2eAppTokenNib,
		"--dapr-api-token=" + e2eDaprTokenNib,
	}, workDir, nil)
	requireCLIFailureMentions(t, "nib server uninitialized schema gate", uninitNib, "nib db migrate")
	requirePortClosed(t, nibPublicPort)

	uninitSofa := runCLI(t, e2eCLITimeout, sofaBin, []string{
		"server",
		"--listen=127.0.0.1:" + strconv.Itoa(sofaPublicPort),
		"--internal-listen=127.0.0.1:" + strconv.Itoa(sofaInternalPort),
		"--dapr-grpc-port=65535",
		"--store-backend=postgres",
		"--postgres-dsn=" + dsn,
		"--postgres-schema=" + pgEnv.schema,
		"--blob-dir=" + filepath.Join(root, "uninit-blob-sofa"),
		"--api-token=" + e2eAPIKey,
		"--app-api-token=" + e2eAppTokenSofa,
	}, workDir, map[string]string{"DAPR_API_TOKEN": e2eDaprTokenSofa})
	requireCLIFailureMentions(t, "sofa server uninitialized schema gate", uninitSofa, "sofa db migrate")
	requirePortClosed(t, sofaPublicPort)

	verifyE2EDatabaseMigrations(t, nibBin, sofaBin, dsn, pgEnv.schema, workDir)
	pgEnv.pool = openE2EPool(t, dsn, pgEnv.schema)

	nibDapr := startE2EDaprd(t, daprdBin, e2eDaprSpec{
		name: "daprd-nib-1", appID: e2eNibAppID, appPort: nibInternalPort,
		appAPIToken: e2eAppTokenNib, daprAPIToken: e2eDaprTokenNib,
		schedulerAddr: scheduler.addr, resourcesDir: resourcesDir,
		workDir: workDir, logPath: filepath.Join(logDir, "daprd-nib-1.log"),
	})
	sofaDapr := startE2EDaprd(t, daprdBin, e2eDaprSpec{
		name: "daprd-sofa-1", appID: e2eSofaAppID, appPort: sofaInternalPort,
		appAPIToken: e2eAppTokenSofa, daprAPIToken: e2eDaprTokenSofa,
		schedulerAddr: scheduler.addr, resourcesDir: resourcesDir,
		workDir: workDir, logPath: filepath.Join(logDir, "daprd-sofa-1.log"),
	})

	nibSrv1 := startE2EServer(t, e2eServerSpec{
		name: "nib-server-1", bin: nibBin,
		args: []string{
			"server",
			"--listen=127.0.0.1:" + strconv.Itoa(nibPublicPort),
			"--internal-listen=127.0.0.1:" + strconv.Itoa(nibInternalPort),
			"--dapr-grpc-port=" + strconv.Itoa(nibDapr.grpcPort),
			"--store-backend=postgres",
			"--postgres-dsn=" + dsn,
			"--postgres-schema=" + pgEnv.schema,
			"--blob-dir=" + filepath.Join(root, "blob-nib-1"),
			"--api-token=" + e2eAPIKey,
			"--app-api-token=" + e2eAppTokenNib,
			"--dapr-api-token=" + e2eDaprTokenNib,
		},
		workDir: workDir, logPath: filepath.Join(logDir, "nib-server-1.log"),
		healthURL: "http://127.0.0.1:" + strconv.Itoa(nibPublicPort) + "/healthz",
		apiToken:  e2eAPIKey, internalPort: nibInternalPort, publicPort: nibPublicPort,
	})
	sofaSrv1 := startE2EServer(t, e2eServerSpec{
		name: "sofa-server-1", bin: sofaBin,
		args: []string{
			"server",
			"--listen=127.0.0.1:" + strconv.Itoa(sofaPublicPort),
			"--internal-listen=127.0.0.1:" + strconv.Itoa(sofaInternalPort),
			"--dapr-grpc-port=" + strconv.Itoa(sofaDapr.grpcPort),
			"--store-backend=postgres",
			"--postgres-dsn=" + dsn,
			"--postgres-schema=" + pgEnv.schema,
			"--blob-dir=" + filepath.Join(root, "blob-sofa-1"),
			"--api-token=" + e2eAPIKey,
			"--app-api-token=" + e2eAppTokenSofa,
		},
		env:     map[string]string{"DAPR_API_TOKEN": e2eDaprTokenSofa},
		workDir: workDir, logPath: filepath.Join(logDir, "sofa-server-1.log"),
		healthURL: "http://127.0.0.1:" + strconv.Itoa(sofaPublicPort) + "/healthz",
		apiToken:  e2eAPIKey, internalPort: sofaInternalPort, publicPort: sofaPublicPort,
	})

	writeE2ENibData(t, nibSrv1, nibDapr)
	writeE2ESofaData(t, sofaSrv1, pgEnv.pool, pgEnv.schema)
	verifyE2ENibData(t, nibSrv1, pgEnv.pool, pgEnv.schema)
	verifyE2ESofaData(t, sofaSrv1, pgEnv.pool, pgEnv.schema)

	nibSrv1.proc.stop()
	sofaSrv1.proc.stop()
	nibDapr.proc.stop()
	sofaDapr.proc.stop()

	nibDapr2 := startE2EDaprd(t, daprdBin, e2eDaprSpec{
		name: "daprd-nib-2", appID: e2eNibAppID, appPort: nibInternalPort,
		appAPIToken: e2eAppTokenNib, daprAPIToken: e2eDaprTokenNib,
		schedulerAddr: scheduler.addr, resourcesDir: resourcesDir,
		workDir: workDir, logPath: filepath.Join(logDir, "daprd-nib-2.log"),
	})
	sofaDapr2 := startE2EDaprd(t, daprdBin, e2eDaprSpec{
		name: "daprd-sofa-2", appID: e2eSofaAppID, appPort: sofaInternalPort,
		appAPIToken: e2eAppTokenSofa, daprAPIToken: e2eDaprTokenSofa,
		schedulerAddr: scheduler.addr, resourcesDir: resourcesDir,
		workDir: workDir, logPath: filepath.Join(logDir, "daprd-sofa-2.log"),
	})
	nibSrv2 := startE2EServer(t, e2eServerSpec{
		name: "nib-server-2", bin: nibBin,
		args: []string{
			"server",
			"--listen=127.0.0.1:" + strconv.Itoa(nibPublicPort),
			"--internal-listen=127.0.0.1:" + strconv.Itoa(nibInternalPort),
			"--dapr-grpc-port=" + strconv.Itoa(nibDapr2.grpcPort),
			"--store-backend=postgres",
			"--postgres-dsn=" + dsn,
			"--postgres-schema=" + pgEnv.schema,
			"--blob-dir=" + filepath.Join(root, "blob-nib-2"),
			"--api-token=" + e2eAPIKey,
			"--app-api-token=" + e2eAppTokenNib,
			"--dapr-api-token=" + e2eDaprTokenNib,
		},
		workDir: workDir, logPath: filepath.Join(logDir, "nib-server-2.log"),
		healthURL: "http://127.0.0.1:" + strconv.Itoa(nibPublicPort) + "/healthz",
		apiToken:  e2eAPIKey, internalPort: nibInternalPort, publicPort: nibPublicPort,
	})
	sofaSrv2 := startE2EServer(t, e2eServerSpec{
		name: "sofa-server-2", bin: sofaBin,
		args: []string{
			"server",
			"--listen=127.0.0.1:" + strconv.Itoa(sofaPublicPort),
			"--internal-listen=127.0.0.1:" + strconv.Itoa(sofaInternalPort),
			"--dapr-grpc-port=" + strconv.Itoa(sofaDapr2.grpcPort),
			"--store-backend=postgres",
			"--postgres-dsn=" + dsn,
			"--postgres-schema=" + pgEnv.schema,
			"--blob-dir=" + filepath.Join(root, "blob-sofa-2"),
			"--api-token=" + e2eAPIKey,
			"--app-api-token=" + e2eAppTokenSofa,
		},
		env:     map[string]string{"DAPR_API_TOKEN": e2eDaprTokenSofa},
		workDir: workDir, logPath: filepath.Join(logDir, "sofa-server-2.log"),
		healthURL: "http://127.0.0.1:" + strconv.Itoa(sofaPublicPort) + "/healthz",
		apiToken:  e2eAPIKey, internalPort: sofaInternalPort, publicPort: sofaPublicPort,
	})

	verifyE2ENibData(t, nibSrv2, pgEnv.pool, pgEnv.schema)
	verifyE2ESofaData(t, sofaSrv2, pgEnv.pool, pgEnv.schema)
	verifyE2EDaprStateRows(t, pgEnv.pool, pgEnv.schema)
	verifyE2EPostgresStoreRows(t, pgEnv.pool, pgEnv.schema)
	verifyNoForbiddenLocalFiles(t, root)
	verifyE2EDaprTables(t, pgEnv.pool, pgEnv.schema)
}

func e2eRequireEnabled() bool {
	return strings.TrimSpace(os.Getenv(e2eRequireEnv)) == "1" || strings.TrimSpace(os.Getenv(e2eFallbackRequireEnv)) == "1"
}

func requireE2EDSN(t *testing.T) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv(e2eDSNEnv))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv(e2eFallbackDSNEnv))
	}
	if dsn == "" {
		if e2eRequireEnabled() {
			t.Fatalf("%s (or %s) is required when %s/%s=1", e2eDSNEnv, e2eFallbackDSNEnv, e2eRequireEnv, e2eFallbackRequireEnv)
		}
		t.Skipf("%s (or %s) is not set; skipping external Dapr PostgreSQL E2E", e2eDSNEnv, e2eFallbackDSNEnv)
	}
	return dsn
}

func requireE2EDaprBinaries(t *testing.T) (string, string) {
	t.Helper()
	daprd := resolveE2EBinary([]string{"daprd"}, []string{"SOFA_TEST_DAPRD_BIN", "DAPRD_BIN", "NIB_TEST_DAPRD_BIN"})
	scheduler := resolveE2EBinary([]string{"scheduler", "dapr-scheduler-server"}, []string{"SOFA_TEST_SCHEDULER_BIN", "SCHEDULER_BIN", "NIB_TEST_SCHEDULER_BIN"})
	if daprd != "" && scheduler != "" {
		return daprd, scheduler
	}
	if e2eRequireEnabled() {
		t.Fatalf("external Dapr E2E requires daprd and scheduler binaries (daprd=%q scheduler=%q)", daprd, scheduler)
	}
	t.Skipf("daprd or scheduler binary not found (daprd=%q scheduler=%q); skipping external Dapr PostgreSQL E2E", daprd, scheduler)
	return "", ""
}

func resolveE2EBinary(names, envKeys []string) string {
	for _, key := range envKeys {
		candidate := strings.TrimSpace(os.Getenv(key))
		if candidate != "" && isExecutableFile(candidate) {
			return candidate
		}
	}
	for _, name := range names {
		if path, err := exec.LookPath(name); err == nil && path != "" {
			return path
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, name := range names {
			candidate := filepath.Join(home, ".dapr", "bin", name+exeSuffix())
			if isExecutableFile(candidate) {
				return candidate
			}
		}
	}
	return ""
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode().Perm()&0o111 != 0
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate repository root containing go.mod")
		}
		dir = parent
	}
}

func buildE2EBinary(t *testing.T, repoRoot, name, pkg, outDir string) string {
	t.Helper()
	mustMkdirAll(t, outDir, 0o755)
	output := filepath.Join(outDir, name+exeSuffix())
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", output, pkg)
	cmd.Dir = repoRoot
	cmd.Env = os.Environ()
	combined, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build %s (%s): %v\n%s", name, pkg, err, combined)
	}
	return output
}

func uniqueE2ESchema(t *testing.T) string {
	t.Helper()
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatalf("generate schema suffix: %v", err)
	}
	schema := e2eSchemaPrefix + hex.EncodeToString(raw[:])
	if err := pgstore.ValidateSchemaName(schema); err != nil {
		t.Fatalf("generated invalid schema %q: %v", schema, err)
	}
	return schema
}

func newE2EPostgresEnv(t *testing.T, dsn string) *e2ePostgresEnv {
	t.Helper()
	schema := uniqueE2ESchema(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect PostgreSQL admin for schema %s: %s", schema, redactE2EDSNError(err, dsn))
	}
	var exists bool
	if err := admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = $1)", schema).Scan(&exists); err != nil {
		_ = admin.Close(ctx)
		t.Fatalf("inspect temporary schema %s: %s", schema, redactE2EDSNError(err, dsn))
	}
	if exists {
		_ = admin.Close(ctx)
		t.Fatalf("temporary schema %s already exists", schema)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), e2eCleanupTimeout)
		defer cleanupCancel()
		if _, dropErr := admin.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); dropErr != nil {
			t.Errorf("drop temporary schema %s: %s", schema, redactE2EDSNError(dropErr, dsn))
		}
		if closeErr := admin.Close(cleanupCtx); closeErr != nil {
			t.Errorf("close PostgreSQL admin connection: %v", closeErr)
		}
	})
	return &e2ePostgresEnv{dsn: dsn, schema: schema, admin: admin}
}

func openE2EPool(t *testing.T, dsn, schema string) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := pgstore.OpenPool(ctx, pgstore.Config{DSN: dsn, Schema: schema, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("open PostgreSQL pool for schema %s: %s", schema, redactE2EDSNError(err, dsn))
	}
	t.Cleanup(pool.Close)
	return pool
}

func redactE2EDSNError(err error, dsn string) string {
	if err == nil {
		return ""
	}
	message := err.Error()
	if strings.TrimSpace(dsn) != "" {
		message = strings.ReplaceAll(message, dsn, pgstore.RedactDSN(dsn))
	}
	return message
}

func writeE2EComponents(t *testing.T, dir, schema, dsn string) {
	t.Helper()
	mustMkdirAll(t, dir, 0o755)
	stateYAML, err := daprhost.RenderPostgresStateStoreYAML(daprhost.StateStoreOptions{
		Type:                           daprhost.StateStoreTypePostgres,
		Schema:                         schema,
		ConnectionString:               dsn,
		AllowPlaintextConnectionString: true,
	})
	if err != nil {
		t.Fatalf("render state.postgresql component: %s", redactE2EDSNError(err, dsn))
	}
	if err := os.WriteFile(filepath.Join(dir, "statestore.yaml"), stateYAML, 0o600); err != nil {
		t.Fatalf("write statestore.yaml: %v", err)
	}
	pubsubYAML := fmt.Sprintf("apiVersion: dapr.io/v1alpha1\nkind: Component\nmetadata:\n  name: %s\nspec:\n  type: pubsub.in-memory\n  version: v1\n", daprhost.PubSubComponentName)
	if err := os.WriteFile(filepath.Join(dir, "pubsub.yaml"), []byte(pubsubYAML), 0o600); err != nil {
		t.Fatalf("write pubsub.yaml: %v", err)
	}
}

func startE2EScheduler(t *testing.T, bin, root, workDir string) *e2eScheduler {
	t.Helper()
	ports := reserveLoopbackPorts(t, 5)
	dataDir := filepath.Join(root, "scheduler-data")
	mustMkdirAll(t, dataDir, 0o700)
	args := []string{
		"--mode=standalone",
		"--id=dapr-scheduler-server-0",
		"--etcd-embed=true",
		"--etcd-data-dir=" + dataDir,
		"--placement-enabled=true",
		"--listen-address=127.0.0.1",
		"--port=" + strconv.Itoa(ports[0]),
		"--healthz-listen-address=127.0.0.1",
		"--healthz-port=" + strconv.Itoa(ports[1]),
		"--metrics-listen-address=127.0.0.1",
		"--metrics-port=" + strconv.Itoa(ports[2]),
		"--enable-metrics=false",
		"--etcd-client-listen-address=127.0.0.1",
		"--etcd-client-port=" + strconv.Itoa(ports[3]),
		"--etcd-initial-cluster=dapr-scheduler-server-0=http://127.0.0.1:" + strconv.Itoa(ports[4]),
		"--log-level=info",
	}
	logPath := filepath.Join(root, "logs", "scheduler.log")
	proc := startManagedProc(t, "scheduler", bin, args, os.Environ(), workDir, logPath)
	healthURL := "http://127.0.0.1:" + strconv.Itoa(ports[1]) + "/healthz"
	waitHTTPService(t, healthURL, proc, nil, e2eStartupTimeout, http.StatusOK)
	return &e2eScheduler{proc: proc, addr: "127.0.0.1:" + strconv.Itoa(ports[0]), healthURL: healthURL}
}

func startE2EDaprd(t *testing.T, bin string, spec e2eDaprSpec) *e2eDapr {
	t.Helper()
	ports := reserveLoopbackPorts(t, 5)
	httpPort, grpcPort := ports[0], ports[1]
	args := []string{
		"--mode=standalone",
		"--app-id=" + spec.appID,
		"--dapr-listen-addresses=127.0.0.1",
		"--dapr-http-port=" + strconv.Itoa(httpPort),
		"--dapr-grpc-port=" + strconv.Itoa(grpcPort),
		"--dapr-internal-grpc-listen-address=127.0.0.1",
		"--dapr-internal-grpc-port=" + strconv.Itoa(ports[2]),
		"--dapr-public-listen-address=127.0.0.1",
		"--dapr-public-port=" + strconv.Itoa(ports[3]),
		"--metrics-listen-address=127.0.0.1",
		"--metrics-port=" + strconv.Itoa(ports[4]),
		"--enable-metrics=false",
		"--scheduler-host-address=" + spec.schedulerAddr,
		"--resources-path=" + spec.resourcesDir,
		"--disable-builtin-k8s-secret-store=true",
		"--enable-mtls=false",
		"--dapr-graceful-shutdown-seconds=2",
		"--log-level=info",
		"--app-port=" + strconv.Itoa(spec.appPort),
		"--app-channel-address=127.0.0.1",
		"--app-protocol=http",
	}
	env := mergeE2EEnv(os.Environ(), map[string]string{
		"APP_API_TOKEN":  spec.appAPIToken,
		"DAPR_API_TOKEN": spec.daprAPIToken,
		"DAPR_HOST_IP":   "127.0.0.1",
	})
	proc := startManagedProc(t, spec.name, bin, args, env, spec.workDir, spec.logPath)
	healthURL := "http://127.0.0.1:" + strconv.Itoa(httpPort) + "/v1.0/healthz/outbound"
	waitHTTPService(t, healthURL, proc, map[string]string{"dapr-api-token": spec.daprAPIToken}, e2eStartupTimeout, http.StatusOK, http.StatusNoContent)
	return &e2eDapr{
		proc: proc, appID: spec.appID, httpPort: httpPort, grpcPort: grpcPort,
		appPort: spec.appPort, appAPIToken: spec.appAPIToken, daprAPIToken: spec.daprAPIToken,
	}
}

func startE2EServer(t *testing.T, spec e2eServerSpec) *e2eServer {
	t.Helper()
	proc := startManagedProc(t, spec.name, spec.bin, spec.args, mergeE2EEnv(os.Environ(), spec.env), spec.workDir, spec.logPath)
	waitHTTPService(t, spec.healthURL, proc, map[string]string{"Authorization": "Bearer " + spec.apiToken}, e2eStartupTimeout, http.StatusOK)
	return &e2eServer{
		proc: proc, baseURL: "http://127.0.0.1:" + strconv.Itoa(spec.publicPort),
		apiToken: spec.apiToken, publicPort: spec.publicPort,
	}
}

func startManagedProc(t *testing.T, name, bin string, args, env []string, dir, logPath string) *managedProc {
	t.Helper()
	mustMkdirAll(t, filepath.Dir(logPath), 0o755)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open %s log %s: %v", name, logPath, err)
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatalf("start %s: %v", name, err)
	}
	p := &managedProc{name: name, cmd: cmd, logPath: logPath, exited: make(chan struct{})}
	go func() {
		p.waitErr = cmd.Wait()
		_ = logFile.Close()
		close(p.exited)
	}()
	t.Cleanup(func() { p.stop() })
	return p
}

func (p *managedProc) stop() {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return
	}
	p.stopOnce.Do(func() {
		select {
		case <-p.exited:
			return
		default:
		}
		_ = p.cmd.Process.Signal(os.Interrupt)
		select {
		case <-p.exited:
		case <-time.After(e2eShutdownTimeout):
			_ = p.cmd.Process.Kill()
			<-p.exited
		}
	})
}

func (p *managedProc) running() bool {
	if p == nil {
		return false
	}
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

func reserveLoopbackPorts(t *testing.T, count int) []int {
	t.Helper()
	listeners := make([]net.Listener, 0, count)
	ports := make([]int, 0, count)
	for range count {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			for _, open := range listeners {
				_ = open.Close()
			}
			t.Fatalf("reserve loopback port: %v", err)
		}
		listeners = append(listeners, listener)
		ports = append(ports, listener.Addr().(*net.TCPAddr).Port)
	}
	for _, open := range listeners {
		_ = open.Close()
	}
	return ports
}

func reserveLoopbackPort(t *testing.T) int {
	t.Helper()
	return reserveLoopbackPorts(t, 1)[0]
}

func waitHTTPService(t *testing.T, target string, proc *managedProc, headers map[string]string, timeout time.Duration, accepted ...int) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	httpClient := &http.Client{Timeout: time.Second}
	var lastErr error
	var lastStatus int
	for time.Now().Before(deadline) {
		if proc != nil && !proc.running() {
			t.Fatalf("%s exited before %s became ready: %v\n%s", proc.name, target, proc.waitErr, readLogTail(proc.logPath, 60))
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			cancel()
			t.Fatalf("build readiness request for %s: %v", target, err)
		}
		for key, value := range headers {
			if strings.TrimSpace(value) != "" {
				req.Header.Set(key, value)
			}
		}
		resp, err := httpClient.Do(req)
		cancel()
		if err == nil {
			lastStatus = resp.StatusCode
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			for _, code := range accepted {
				if resp.StatusCode == code {
					return
				}
			}
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	logTail := ""
	if proc != nil {
		logTail = "\n" + readLogTail(proc.logPath, 60)
	}
	t.Fatalf("timed out waiting for %s (last status=%d last error=%v)%s", target, lastStatus, lastErr, logTail)
}

func readLogTail(path string, lines int) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("read log %s: %v", path, err)
	}
	all := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return strings.Join(all, "\n")
}

func runCLI(t *testing.T, timeout time.Duration, bin string, args []string, dir string, extraEnv map[string]string) cliResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = mergeE2EEnv(os.Environ(), extraEnv)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return cliResult{stdout: stdout.String(), stderr: stderr.String(), exitCode: exitCode, err: err}
}

func requireCLIFailureMentions(t *testing.T, label string, result cliResult, want string) {
	t.Helper()
	if result.exitCode == 0 {
		t.Fatalf("%s unexpectedly succeeded\nstdout:\n%s\nstderr:\n%s", label, result.stdout, result.stderr)
	}
	combined := result.stdout + "\n" + result.stderr
	if !strings.Contains(combined, want) {
		t.Fatalf("%s failed without guidance %q\nstdout:\n%s\nstderr:\n%s", label, want, result.stdout, result.stderr)
	}
}

func requirePortClosed(t *testing.T, port int) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 250*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		t.Fatalf("port 127.0.0.1:%d is unexpectedly listening", port)
	}
}

func mergeE2EEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok && e2eEnvHasKey(overrides, key) {
			continue
		}
		out = append(out, entry)
	}
	for key, value := range overrides {
		out = append(out, key+"="+value)
	}
	return out
}

func e2eEnvHasKey(overrides map[string]string, key string) bool {
	for candidate := range overrides {
		if strings.EqualFold(candidate, key) {
			return true
		}
	}
	return false
}

func mustMkdirAll(t *testing.T, dir string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(dir, perm); err != nil {
		t.Fatalf("create directory %s: %v", dir, err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err == nil {
		t.Fatalf("forbidden path exists: %s", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat %s: %v", path, err)
	}
}

func verifyE2EDatabaseMigrations(t *testing.T, nibBin, sofaBin, dsn, schema, workDir string) {
	t.Helper()
	nibMigrateArgs := []string{
		"db", "migrate", "--create-schema",
		"--postgres-dsn=" + dsn,
		"--postgres-schema=" + schema,
		"--json",
	}
	initial := decodeCLIJSON[pgmigrate.MigrateResult](t, "nib db migrate initial",
		runCLI(t, e2eCLITimeout, nibBin, nibMigrateArgs, workDir, nil))
	requireInitializedMigration(t, "nib db migrate initial", initial, schema)

	nibStatus := decodeCLIJSON[pgmigrate.SchemaStatus](t, "nib db status",
		runCLI(t, e2eCLITimeout, nibBin, []string{
			"db", "status", "--postgres-dsn=" + dsn, "--postgres-schema=" + schema, "--json",
		}, workDir, nil))
	requireUpToDateSchemaStatus(t, "nib db status", nibStatus, schema)

	nibRepeat := decodeCLIJSON[pgmigrate.MigrateResult](t, "nib db migrate repeat",
		runCLI(t, e2eCLITimeout, nibBin, []string{
			"db", "migrate", "--postgres-dsn=" + dsn, "--postgres-schema=" + schema, "--json",
		}, workDir, nil))
	requireUpToDateMigration(t, "nib db migrate repeat", nibRepeat, schema)

	sofaMigrate := decodeCLIJSON[pgmigrate.MigrateResult](t, "sofa db migrate",
		runCLI(t, e2eCLITimeout, sofaBin, []string{
			"db", "migrate", "--postgres-dsn=" + dsn, "--postgres-schema=" + schema, "--json",
		}, workDir, nil))
	requireUpToDateMigration(t, "sofa db migrate", sofaMigrate, schema)

	sofaStatus := decodeCLIJSON[pgmigrate.SchemaStatus](t, "sofa db status",
		runCLI(t, e2eCLITimeout, sofaBin, []string{
			"db", "status", "--postgres-dsn=" + dsn, "--postgres-schema=" + schema, "--json",
		}, workDir, nil))
	requireUpToDateSchemaStatus(t, "sofa db status", sofaStatus, schema)

	sofaRepeat := decodeCLIJSON[pgmigrate.MigrateResult](t, "sofa db migrate repeat",
		runCLI(t, e2eCLITimeout, sofaBin, []string{
			"db", "migrate", "--postgres-dsn=" + dsn, "--postgres-schema=" + schema, "--json",
		}, workDir, nil))
	requireUpToDateMigration(t, "sofa db migrate repeat", sofaRepeat, schema)
}

func requireInitializedMigration(t *testing.T, label string, result pgmigrate.MigrateResult, schema string) {
	t.Helper()
	if result.Schema != schema || result.Action != pgmigrate.ActionInitialized ||
		result.PreviousVersion != 0 || result.CurrentVersion != 1 || result.TargetVersion != 1 ||
		!containsInt(result.AppliedVersions, 1) {
		t.Fatalf("%s result = %+v, want initialized v1 on schema %s", label, result, schema)
	}
}

func requireUpToDateMigration(t *testing.T, label string, result pgmigrate.MigrateResult, schema string) {
	t.Helper()
	if result.Schema != schema || result.Action != pgmigrate.ActionUpToDate ||
		result.CurrentVersion != 1 || result.TargetVersion != 1 || len(result.AppliedVersions) != 0 {
		t.Fatalf("%s result = %+v, want up_to_date v1 on schema %s", label, result, schema)
	}
}

func requireUpToDateSchemaStatus(t *testing.T, label string, status pgmigrate.SchemaStatus, schema string) {
	t.Helper()
	if status.Schema != schema || !status.Initialized || !status.ChecksumOK ||
		status.CurrentVersion != 1 || status.TargetVersion != 1 ||
		len(status.PendingVersions) != 0 || !strings.Contains(strings.ToLower(status.State), "up_to_date") {
		t.Fatalf("%s status = %+v, want up_to_date v1 with valid checksum on schema %s", label, status, schema)
	}
}

func writeE2ENibData(t *testing.T, srv *e2eServer, dapr *e2eDapr) {
	t.Helper()
	runReq := client.UpsertRunRequest{
		RunID:       e2eTaskRunID,
		Namespace:   e2eNamespace,
		Service:     e2eSchemaService,
		RunKind:     "workflow",
		DisplayName: "External Dapr PostgreSQL E2E",
		Labels:      map[string]string{"persistence": "postgres"},
	}
	var run client.RunRecord
	e2eHTTPJSON(t, http.MethodPost, srv.baseURL+"/api/v1/runs", srv.apiToken, runReq, &run,
		http.StatusOK, http.StatusCreated)
	if run.RunID != e2eTaskRunID || run.Namespace != e2eNamespace {
		t.Fatalf("created run = %+v, want run_id=%q namespace=%q", run, e2eTaskRunID, e2eNamespace)
	}

	owner := e2eTaskOwner()
	var decision client.Decision
	e2eHTTPJSON(t, http.MethodPost, srv.baseURL+"/api/v1/decisions", srv.apiToken,
		client.CreateDecisionRequest{
			ID:       e2eDecisionID,
			OwnerRef: owner,
			Prompt:   "Approve external Dapr PostgreSQL persistence?",
		}, &decision, http.StatusOK)
	if decision.ID != e2eDecisionID || decision.Status != "PENDING" {
		t.Fatalf("created decision = %+v, want PENDING id=%q", decision, e2eDecisionID)
	}
	var answered client.AnswerDecisionResponse
	e2eHTTPJSON(t, http.MethodPost, srv.baseURL+"/api/v1/decisions/"+url.PathEscape(e2eDecisionID)+"/answer",
		srv.apiToken, client.AnswerDecisionRequest{
			OwnerRef: &owner,
			Answer:   json.RawMessage(`{"approved":true}`),
		}, &answered, http.StatusOK)
	if !answered.Accepted || answered.Decision.Status != "ANSWERED" {
		t.Fatalf("answered decision = %+v, want accepted ANSWERED", answered)
	}

	schema := client.ExecutorSchema{
		Service:     e2eSchemaService,
		Executor:    e2eSchemaExecutor,
		DisplayName: "External Dapr Echo",
		Version:     "1.0.0",
		TaskKinds: []client.TaskKindSchema{{
			Kind:         "echo",
			DisplayName:  "Echo",
			Capabilities: client.TaskCapabilities{},
		}},
	}
	var storedSchema client.ExecutorSchema
	e2eHTTPJSON(t, http.MethodPut,
		srv.baseURL+"/api/v1/schemas/"+url.PathEscape(e2eSchemaService)+"/"+url.PathEscape(e2eSchemaExecutor),
		srv.apiToken, schema, &storedSchema, http.StatusOK)
	if storedSchema.Service != e2eSchemaService || storedSchema.Executor != e2eSchemaExecutor {
		t.Fatalf("stored schema = %+v, want service=%q executor=%q", storedSchema, e2eSchemaService, e2eSchemaExecutor)
	}

	taskID := e2eDeterministicTaskID()
	now := time.Now().UTC()
	var submitResp tasktypes.SubmitTaskResp
	invokeE2EActor(t, dapr, tasktypes.ActorType, taskID, "SubmitTask", tasktypes.SubmitTaskReq{
		Spec: model.TaskSpec{
			TaskID:      taskID,
			Owner:       owner,
			Executor:    e2eTaskExecutor,
			Generation:  e2eTaskGeneration,
			Payload:     json.RawMessage(`{"message":"external-dapr-postgres-e2e"}`),
			Run:         &model.RunRef{RunID: e2eTaskRunID, Service: e2eSchemaService, RunKind: "workflow", DisplayName: "External Dapr PostgreSQL E2E"},
			TaskKind:    "echo",
			DisplayName: "External Dapr E2E Task",
		},
		IssuedAt:       now,
		SubmitDeadline: now.Add(5 * time.Minute),
	}, &submitResp)
	if !submitResp.Accepted || submitResp.TaskID != taskID {
		t.Fatalf("SubmitTask response = %+v, want accepted task_id=%q", submitResp, taskID)
	}

	var bindResp tasktypes.BindLeaseResp
	invokeE2EActor(t, dapr, tasktypes.ActorType, taskID, "BindLease", tasktypes.BindLeaseReq{
		TaskID:     taskID,
		Generation: e2eTaskGeneration,
		Attempt:    1,
		LeaseID:    e2eLeaseID,
		LeaseKey:   e2eLeaseKey,
		ProcessID:  e2eLeaseProcessID,
	}, &bindResp)
	if !bindResp.Accepted {
		t.Fatalf("BindLease response = %+v, want accepted", bindResp)
	}
	attempt := bindResp.Attempt
	if attempt == 0 {
		attempt = 1
	}

	var startResp tasktypes.StartExecutionResp
	invokeE2EActor(t, dapr, tasktypes.ActorType, taskID, "StartExecution", tasktypes.StartExecutionReq{
		TaskID:     taskID,
		Generation: e2eTaskGeneration,
		Attempt:    attempt,
		LeaseID:    e2eLeaseID,
	}, &startResp)
	if !startResp.Accepted {
		t.Fatalf("StartExecution response = %+v, want accepted", startResp)
	}

	var completeResp tasktypes.CompleteTaskResp
	invokeE2EActor(t, dapr, tasktypes.ActorType, taskID, "CompleteTask", tasktypes.CompleteTaskReq{
		TaskID:        taskID,
		Generation:    e2eTaskGeneration,
		Attempt:       attempt,
		LeaseID:       e2eLeaseID,
		Status:        model.TaskStatusSucceeded,
		OutcomeDigest: "sha256:external-dapr-postgres-e2e",
		ArtifactRefs: []model.ArtifactRef{{
			Name:      "result.txt",
			Type:      "file",
			BlobKey:   e2eNibPinBlobKey,
			SizeBytes: 12,
		}},
		FinishedAt: time.Now().UTC(),
	}, &completeResp)
	if !completeResp.Accepted || !completeResp.Terminal || !completeResp.Pinned {
		t.Fatalf("CompleteTask response = %+v, want accepted terminal pinned", completeResp)
	}
}

func verifyE2ENibData(t *testing.T, srv *e2eServer, pool *pgxpool.Pool, schema string) {
	t.Helper()
	var run client.RunSummary
	e2eHTTPJSON(t, http.MethodGet, srv.baseURL+"/api/v1/runs/"+url.PathEscape(e2eTaskRunID),
		srv.apiToken, nil, &run, http.StatusOK)
	if run.RunID != e2eTaskRunID || run.Namespace != e2eNamespace || run.Labels["persistence"] != "postgres" {
		t.Fatalf("recovered run = %+v, want persisted labels and identity", run)
	}

	decisionQuery := url.Values{}
	decisionQuery.Set("owner_namespace", e2eNamespace)
	decisionQuery.Set("owner_kind", "sofa.run")
	decisionQuery.Set("owner_id", e2eTaskRunID)
	decisionQuery.Set("owner_sub_id", "node-1")
	var decisions client.ListDecisionsResponse
	e2eHTTPJSON(t, http.MethodGet, e2eQueryPath(srv.baseURL+"/api/v1/decisions", decisionQuery),
		srv.apiToken, nil, &decisions, http.StatusOK)
	decisionFound := false
	for _, decision := range decisions.Decisions {
		if decision.ID != e2eDecisionID {
			continue
		}
		decisionFound = true
		if decision.Status != "ANSWERED" || !strings.Contains(decision.Prompt, "External Dapr") ||
			!strings.Contains(string(decision.Answer), "approved") {
			t.Fatalf("recovered decision = %+v, want ANSWERED prompt and answer", decision)
		}
	}
	if !decisionFound {
		t.Fatalf("recovered decisions = %+v, missing %q", decisions.Decisions, e2eDecisionID)
	}

	schemaQuery := url.Values{}
	schemaQuery.Set("service", e2eSchemaService)
	schemaQuery.Set("executor", e2eSchemaExecutor)
	var catalog client.CatalogResponse
	e2eHTTPJSON(t, http.MethodGet, e2eQueryPath(srv.baseURL+"/api/v1/catalog", schemaQuery),
		srv.apiToken, nil, &catalog, http.StatusOK)
	schemaFound := false
	for _, stored := range catalog.Schemas {
		if stored.Service != e2eSchemaService || stored.Executor != e2eSchemaExecutor {
			continue
		}
		schemaFound = true
		if stored.DisplayName != "External Dapr Echo" || stored.Version != "1.0.0" ||
			len(stored.TaskKinds) != 1 || stored.TaskKinds[0].Kind != "echo" {
			t.Fatalf("recovered schema = %+v, want External Dapr Echo v1.0.0", stored)
		}
	}
	if !schemaFound {
		t.Fatalf("recovered catalog = %+v, missing schema %s/%s", catalog.Schemas, e2eSchemaService, e2eSchemaExecutor)
	}

	taskID := e2eDeterministicTaskID()
	eventQuery := url.Values{}
	eventQuery.Set("namespace", e2eNamespace)
	eventQuery.Set("run_id", e2eTaskRunID)
	eventQuery.Set("task_id", taskID)
	eventQuery.Set("limit", "100")
	var events client.EventPage
	e2eHTTPJSON(t, http.MethodGet, e2eQueryPath(srv.baseURL+"/api/v1/events", eventQuery),
		srv.apiToken, nil, &events, http.StatusOK)
	sawStatus, sawTerminal := false, false
	for _, event := range events.Events {
		if event.TaskID != taskID {
			continue
		}
		switch event.Type {
		case "task.status_changed":
			sawStatus = true
		case "task.terminal":
			sawTerminal = true
		}
	}
	if !sawStatus || !sawTerminal {
		t.Fatalf("recovered journal events = %+v, want task.status_changed and task.terminal for %s", events.Events, taskID)
	}

	var taskView map[string]any
	e2eHTTPJSON(t, http.MethodGet, srv.baseURL+"/api/v1/tasks/"+url.PathEscape(taskID),
		srv.apiToken, nil, &taskView, http.StatusOK)
	if !jsonContainsString(taskView, "task_id", taskID) || !jsonContainsString(taskView, "status", "SUCCEEDED") {
		t.Fatalf("recovered task = %v, want task_id=%q status=SUCCEEDED", taskView, taskID)
	}

	store, err := artifact.NewPostgresPinStore(pool, schema)
	if err != nil {
		t.Fatalf("open Postgres pin store for nib verification: %v", err)
	}
	defer func() { _ = store.Close() }()
	pin, ok, err := store.Get(t.Context(), tasktypes.TerminalPinHolder(taskID))
	if err != nil {
		t.Fatalf("get nib terminal pin: %v", err)
	}
	if !ok || !containsString(pin.BlobKeys, e2eNibPinBlobKey) {
		t.Fatalf("recovered nib terminal pin = %+v (found=%v), want blob key %q", pin, ok, e2eNibPinBlobKey)
	}
}

func writeE2ESofaData(t *testing.T, srv *e2eServer, pool *pgxpool.Pool, schema string) {
	t.Helper()
	var upsert struct {
		Updated []string `json:"updated"`
	}
	e2eHTTPJSON(t, http.MethodPut, srv.baseURL+"/api/v1/envs", srv.apiToken, map[string]any{
		"scope": "global",
		"entries": []map[string]string{{
			"name":  e2eEnvKey,
			"value": e2eEnvValue,
		}},
	}, &upsert, http.StatusOK)
	if !containsString(upsert.Updated, e2eEnvKey) {
		t.Fatalf("sofa env upsert = %+v, want updated key %q", upsert, e2eEnvKey)
	}
	verifyE2ESofaEnv(t, srv)
	e2eHTTPJSON(t, http.MethodGet, srv.baseURL+"/api/v1/runs", srv.apiToken, nil, nil, http.StatusOK)

	store, err := artifact.NewPostgresPinStore(pool, schema)
	if err != nil {
		t.Fatalf("open Postgres pin store for sofa write: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Pin(t.Context(), artifact.Pin{
		Holder:   e2eSofaPinHolder,
		Scope:    artifact.PinScopeBusiness,
		BlobKeys: []string{e2eSofaPinBlobKey},
	}); err != nil {
		t.Fatalf("pin sofa artifact in PostgreSQL: %v", err)
	}
}

func verifyE2ESofaData(t *testing.T, srv *e2eServer, pool *pgxpool.Pool, schema string) {
	t.Helper()
	verifyE2ESofaEnv(t, srv)
	e2eHTTPJSON(t, http.MethodGet, srv.baseURL+"/api/v1/runs", srv.apiToken, nil, nil, http.StatusOK)

	store, err := artifact.NewPostgresPinStore(pool, schema)
	if err != nil {
		t.Fatalf("open Postgres pin store for sofa verification: %v", err)
	}
	defer func() { _ = store.Close() }()
	pin, ok, err := store.Get(t.Context(), e2eSofaPinHolder)
	if err != nil {
		t.Fatalf("get sofa artifact pin: %v", err)
	}
	if !ok || !containsString(pin.BlobKeys, e2eSofaPinBlobKey) {
		t.Fatalf("recovered sofa artifact pin = %+v (found=%v), want blob key %q", pin, ok, e2eSofaPinBlobKey)
	}
}

func verifyE2ESofaEnv(t *testing.T, srv *e2eServer) {
	t.Helper()
	query := url.Values{}
	query.Set("scope", "global")
	var response struct {
		Envs []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
			Scope string `json:"scope"`
		} `json:"envs"`
	}
	e2eHTTPJSON(t, http.MethodGet, e2eQueryPath(srv.baseURL+"/api/v1/envs", query),
		srv.apiToken, nil, &response, http.StatusOK)
	for _, entry := range response.Envs {
		if entry.Name != e2eEnvKey {
			continue
		}
		if entry.Value != e2eEnvValue || entry.Scope != "global" {
			t.Fatalf("recovered sofa env = %+v, want global %s=%s", entry, e2eEnvKey, e2eEnvValue)
		}
		return
	}
	t.Fatalf("recovered sofa envs = %+v, missing %q", response.Envs, e2eEnvKey)
}

func verifyE2EPostgresStoreRows(t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	for _, table := range []struct {
		name string
		min  int64
	}{
		{name: "nib_schema_migrations", min: 1},
		{name: "nib_decisions", min: 1},
		{name: "nib_artifact_pins", min: 2},
		{name: "nib_artifact_pin_keys", min: 2},
		{name: "nib_runs", min: 1},
		{name: "nib_executor_schemas", min: 1},
		{name: "nib_event_journal", min: 1},
		{name: "nib_event_journal_meta", min: 1},
	} {
		requirePostgresTableMinRows(t, pool, schema, table.name, table.min)
	}
}

func verifyE2EDaprStateRows(t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	requirePostgresTableMinRows(t, pool, schema, e2eDaprStateTable, 1)
}

func verifyE2EDaprTables(t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	for _, table := range []string{e2eDaprStateTable, e2eDaprMetadataTable} {
		if !postgresTableExists(t, pool, schema, table) {
			t.Fatalf("Dapr PostgreSQL table %s.%s does not exist", schema, table)
		}
	}
}

func postgresTableExists(t *testing.T, pool *pgxpool.Pool, schema, table string) bool {
	t.Helper()
	var count int64
	if err := pool.QueryRow(t.Context(), `
		SELECT COUNT(*) FROM information_schema.tables
		WHERE table_schema = $1 AND table_name = $2`, schema, table).Scan(&count); err != nil {
		t.Fatalf("inspect PostgreSQL table %s.%s: %v", schema, table, err)
	}
	return count > 0
}

func requirePostgresTableMinRows(t *testing.T, pool *pgxpool.Pool, schema, table string, min int64) {
	t.Helper()
	if !postgresTableExists(t, pool, schema, table) {
		t.Fatalf("PostgreSQL table %s.%s does not exist", schema, table)
	}
	qualified := pgx.Identifier{schema, table}.Sanitize()
	var count int64
	if err := pool.QueryRow(t.Context(), "SELECT COUNT(*) FROM "+qualified).Scan(&count); err != nil {
		t.Fatalf("count PostgreSQL table %s.%s: %v", schema, table, err)
	}
	if count < min {
		t.Fatalf("PostgreSQL table %s.%s row count = %d, want at least %d", schema, table, count, min)
	}
}

func e2eTaskOwner() model.OwnerRef {
	return model.OwnerRef{
		Namespace: e2eNamespace,
		Kind:      "sofa.run",
		ID:        e2eTaskRunID,
		SubID:     "node-1",
	}
}

func e2eDeterministicTaskID() string {
	return model.TaskID(e2eTaskOwner(), e2eTaskGeneration)
}

func invokeE2EActor(t *testing.T, dapr *e2eDapr, actorType, actorID, method string, requestBody, responseBody any) {
	t.Helper()
	target := fmt.Sprintf("http://127.0.0.1:%d/v1.0/actors/%s/%s/method/%s",
		dapr.httpPort, url.PathEscape(actorType), url.PathEscape(actorID), url.PathEscape(method))
	payload, err := json.Marshal(requestBody)
	if err != nil {
		t.Fatalf("encode Dapr actor %s/%s/%s request: %v", actorType, actorID, method, err)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(e2eActorInvokeTimeout)
	var lastErr error
	for {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, target, bytes.NewReader(payload))
		if reqErr != nil {
			t.Fatalf("build Dapr actor %s/%s/%s request: %v", actorType, actorID, method, reqErr)
		}
		req.Header.Set("Content-Type", "application/json")
		if strings.TrimSpace(dapr.daprAPIToken) != "" {
			req.Header.Set("dapr-api-token", dapr.daprAPIToken)
		}
		resp, doErr := client.Do(req)
		if doErr == nil {
			raw, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil {
				lastErr = readErr
			} else if resp.StatusCode == http.StatusOK {
				if responseBody != nil {
					if unmarshalErr := json.Unmarshal(raw, responseBody); unmarshalErr != nil {
						t.Fatalf("decode Dapr actor %s/%s/%s response: %v\nbody: %s", actorType, actorID, method, unmarshalErr, raw)
					}
				}
				return
			} else {
				lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
				if resp.StatusCode < http.StatusInternalServerError && resp.StatusCode != http.StatusNotFound {
					t.Fatalf("invoke Dapr actor %s/%s/%s: %v", actorType, actorID, method, lastErr)
				}
			}
		} else {
			lastErr = doErr
		}
		if time.Now().After(deadline) {
			t.Fatalf("invoke Dapr actor %s/%s/%s timed out: %v", actorType, actorID, method, lastErr)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func e2eHTTPJSON(
	t *testing.T,
	method, target, token string,
	requestBody, responseBody any,
	acceptedStatuses ...int,
) []byte {
	t.Helper()
	if len(acceptedStatuses) == 0 {
		acceptedStatuses = []int{http.StatusOK}
	}
	var body io.Reader
	if requestBody != nil {
		raw, err := json.Marshal(requestBody)
		if err != nil {
			t.Fatalf("encode %s %s request: %v", method, target, err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, target, body)
	if err != nil {
		t.Fatalf("build %s %s request: %v", method, target, err)
	}
	if requestBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	raw, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read %s %s response: %v", method, target, readErr)
	}
	accepted := false
	for _, status := range acceptedStatuses {
		if resp.StatusCode == status {
			accepted = true
			break
		}
	}
	if !accepted {
		t.Fatalf("%s %s returned HTTP %d, want %v\nbody:\n%s", method, target, resp.StatusCode, acceptedStatuses, raw)
	}
	if responseBody != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, responseBody); err != nil {
			t.Fatalf("decode %s %s response: %v\nbody:\n%s", method, target, err, raw)
		}
	}
	return raw
}

func e2eQueryPath(base string, values url.Values) string {
	if encoded := values.Encode(); encoded != "" {
		return base + "?" + encoded
	}
	return base
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func containsInt(values []int, want int) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func jsonContainsString(value any, key, want string) bool {
	switch typed := value.(type) {
	case map[string]any:
		if got, ok := typed[key].(string); ok && got == want {
			return true
		}
		for _, child := range typed {
			if jsonContainsString(child, key, want) {
				return true
			}
		}
	case []any:
		for _, child := range typed {
			if jsonContainsString(child, key, want) {
				return true
			}
		}
	}
	return false
}

func verifyNoForbiddenLocalFiles(t *testing.T, root string) {
	t.Helper()
	forbidden := make(map[string]struct{}, len(e2eForbiddenLocalFiles))
	for _, name := range e2eForbiddenLocalFiles {
		forbidden[name] = struct{}{}
	}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if _, ok := forbidden[entry.Name()]; ok {
			t.Errorf("forbidden local state file exists: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s for forbidden local state files: %v", root, err)
	}
}

func requireCLISuccess(t *testing.T, label string, result cliResult) {
	t.Helper()
	if result.exitCode == 0 && result.err == nil {
		return
	}
	t.Fatalf("%s failed (exit=%d err=%v)\nstdout:\n%s\nstderr:\n%s", label, result.exitCode, result.err, result.stdout, result.stderr)
}

func decodeCLIJSON[T any](t *testing.T, label string, result cliResult) T {
	t.Helper()
	requireCLISuccess(t, label, result)
	var decoded T
	raw := bytes.TrimSpace([]byte(result.stdout))
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode %s JSON: %v\nstdout:\n%s\nstderr:\n%s", label, err, result.stdout, result.stderr)
	}
	return decoded
}
