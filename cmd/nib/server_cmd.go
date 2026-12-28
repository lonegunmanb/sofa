package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/spf13/cobra"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/server"
)

type serverConfig struct {
	listen                  string
	internalListen          string
	stateDir                string
	appID                   string
	apiToken                string
	authPrincipalsFile      string
	authPrincipals          []server.AuthPrincipal
	appAPIToken             string
	daprAPIToken            string
	daprGRPCPort            string
	schedulerBin            string
	daprdBin                string
	externalScheduler       string
	nameResolutionDB        string
	dispatcherInterval      time.Duration
	blobSigningKey          string
	blobPresignTTL          time.Duration
	schedulerAlg            string
	redisHost               string
	redisPassword           string
	redisTLS                bool
	dev                     bool
	blob                    blobFlags
	blobLegacyReadPrefixes  []string
	blobLegacyReadPrefixMap map[string][]string
	blobGCInterval          time.Duration
	blobGCPrefix            string
	eventJournalBackend     string
	eventJournalMaxEvents   int
	eventJournalMaxAge      time.Duration
	runStoreBackend         string
	runStoreMaxRuns         int
	schemaStoreBackend      string
	schemaStoreMaxSchemas   int
}

type serverBase struct {
	stateDir         string
	nameResolutionDB string
	internalAddr     string
	appToken         string
	blobStore        blob.Store
	blobSigningKey   []byte
	clock            func() time.Time
}

func newServerCommand() *cobra.Command {
	cfg := serverConfig{}
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the standalone nib work-plane server",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServerCommand(cmd.Context(), cmd, cfg)
		},
	}
	cmd.Flags().StringVar(&cfg.listen, "listen", "127.0.0.1:8080", "public HTTP/WebSocket listen address")
	cmd.Flags().StringVar(&cfg.internalListen, "internal-listen", "127.0.0.1:0", "internal Dapr callback listen address (loopback only)")
	cmd.Flags().StringVar(&cfg.stateDir, "state-dir", "./nib-state", "persistent state directory")
	cmd.Flags().StringVar(&cfg.appID, "app-id", "nib-server", "Dapr App ID")
	cmd.Flags().StringVar(&cfg.apiToken, "api-token", envDefault("NIB_API_TOKEN"), "public API bearer token (env: NIB_API_TOKEN)")
	cmd.Flags().StringVar(&cfg.authPrincipalsFile, "auth-principals-file", envDefault("NIB_AUTH_PRINCIPALS_FILE"), "JSON file of public API bearer principals (env: NIB_AUTH_PRINCIPALS_FILE)")
	cmd.Flags().StringVar(&cfg.appAPIToken, "app-api-token", envDefault("APP_API_TOKEN"), "Dapr internal callback token (env: APP_API_TOKEN)")
	cmd.Flags().StringVar(&cfg.daprAPIToken, "dapr-api-token", envDefault("DAPR_API_TOKEN"), "Dapr sidecar API token (env: DAPR_API_TOKEN)")
	cmd.Flags().StringVar(&cfg.daprGRPCPort, "dapr-grpc-port", envDefault("DAPR_GRPC_PORT"), "external Dapr sidecar gRPC port (env: DAPR_GRPC_PORT)")
	cmd.Flags().StringVar(&cfg.schedulerBin, "scheduler-bin", "", "explicit path to the Dapr scheduler binary")
	cmd.Flags().StringVar(&cfg.daprdBin, "daprd-bin", "", "explicit path to the daprd binary")
	cmd.Flags().StringVar(&cfg.externalScheduler, "external-scheduler", envDefault("DAPR_SCHEDULER_ADDR"), "external Dapr scheduler host:port (env: DAPR_SCHEDULER_ADDR)")
	cmd.Flags().StringVar(&cfg.nameResolutionDB, "name-resolution-db", "", "name resolution SQLite DB path (default <state-dir>/nameresolution.db)")
	cmd.Flags().DurationVar(&cfg.dispatcherInterval, "dispatcher-interval", 200*time.Millisecond, "task dispatcher polling interval")
	cmd.Flags().StringVar(&cfg.blobSigningKey, "blob-signing-key", envDefault("NIB_BLOB_SIGNING_KEY"), "local blob capability signing key (env: NIB_BLOB_SIGNING_KEY)")
	cmd.Flags().DurationVar(&cfg.blobPresignTTL, "blob-presign-ttl", blob.DefaultPresignTTL, "default blob presign TTL")
	cmd.Flags().StringVar(&cfg.schedulerAlg, "scheduler-alg", "", "wontonsched placement strategy override")
	cmd.Flags().StringVar(&cfg.redisHost, "redis-host", envDefault("NIB_REDIS_HOST"), "Redis host:port for cluster pubsub.redis (env: NIB_REDIS_HOST; empty keeps pubsub.in-memory)")
	cmd.Flags().StringVar(&cfg.redisPassword, "redis-password", envDefault("NIB_REDIS_PASSWORD"), "Redis password for cluster pubsub.redis (env: NIB_REDIS_PASSWORD)")
	cmd.Flags().BoolVar(&cfg.redisTLS, "redis-tls", false, "enable TLS for cluster pubsub.redis")
	cmd.Flags().BoolVar(&cfg.dev, "dev", false, "allow tokenless loopback development mode")
	cmd.Flags().DurationVar(&cfg.blobGCInterval, "blob-gc-interval", 0, "periodic blob garbage collection interval (0 disables; default disabled; positive values are rejected until authoritative cross-process artifact retirement coordination exists)")
	cmd.Flags().StringVar(&cfg.blobGCPrefix, "blob-gc-prefix", "", "blob key prefix eligible for garbage collection (empty means the whole store; enforced as a hard deletion boundary)")
	cmd.Flags().StringArrayVar(&cfg.blobLegacyReadPrefixes, "blob-legacy-read-prefix", nil, "legacy blob read prefix allowlist entry (<namespace>=<prefix>)")
	cmd.Flags().StringVar(&cfg.eventJournalBackend, "event-journal-backend", "file", "event journal storage backend (file or dapr)")
	cmd.Flags().IntVar(&cfg.eventJournalMaxEvents, "event-journal-max-events", server.DefaultEventJournalMaxEvents, "maximum retained event journal entries")
	cmd.Flags().DurationVar(&cfg.eventJournalMaxAge, "event-journal-max-age", server.DefaultEventJournalMaxAge, "maximum retained event journal age")
	cmd.Flags().StringVar(&cfg.runStoreBackend, "run-store-backend", "file", "run store storage backend (file or dapr)")
	cmd.Flags().IntVar(&cfg.runStoreMaxRuns, "run-store-max-runs", 1000, "maximum run records retained by the Dapr run store (other backends do not evict)")
	cmd.Flags().StringVar(&cfg.schemaStoreBackend, "schema-store-backend", "file", "schema store storage backend (file or dapr)")
	cmd.Flags().IntVar(&cfg.schemaStoreMaxSchemas, "schema-store-max-schemas", 256, "maximum retained executor schemas")
	bindBlobFlags(cmd, &cfg.blob)
	return cmd
}

func startServerBlobGC(
	ctx context.Context,
	store blob.Store,
	pins artifact.PinStore,
	cfg serverConfig,
	cmd *cobra.Command,
) (func(), error) {
	if cfg.blobGCInterval <= 0 {
		return func() {}, nil
	}
	var onError func(error)
	if cmd != nil && cmd.ErrOrStderr() != nil {
		errOut := cmd.ErrOrStderr()
		onError = func(err error) {
			_, _ = fmt.Fprintf(errOut, "nib server: warning: blob gc sweep failed: %v\n", err)
		}
	}
	return startPeriodicBlobGC(ctx, store, pins, blobGCOptions{
		Interval: cfg.blobGCInterval,
		Prefix:   cfg.blobGCPrefix,
		OnError:  onError,
	})
}

func runServerCommand(ctx context.Context, cmd *cobra.Command, cfg serverConfig) error {
	if err := validateEventJournalConfig(cfg); err != nil {
		return err
	}
	if err := validateRunStoreConfig(cfg); err != nil {
		return err
	}
	if err := validateSchemaStoreConfig(cfg); err != nil {
		return err
	}
	cfg.schemaStoreBackend = strings.ToLower(strings.TrimSpace(cfg.schemaStoreBackend))
	if path := strings.TrimSpace(cfg.authPrincipalsFile); path != "" {
		principals, err := loadAuthPrincipalsFile(path)
		if err != nil {
			return err
		}
		cfg.authPrincipals = principals
	}
	if err := server.ValidateAuthPrincipalsWithAPIToken(cfg.apiToken, cfg.authPrincipals); err != nil {
		return fmt.Errorf("auth principals: %w", err)
	}
	legacyReadPrefixes, err := parseBlobLegacyReadPrefixes(cfg.blobLegacyReadPrefixes)
	if err != nil {
		return fmt.Errorf("blob legacy read prefixes: %w", err)
	}
	cfg.blobLegacyReadPrefixMap = legacyReadPrefixes
	stateDir, err := ensureStateDir(cfg.stateDir)
	if err != nil {
		return err
	}
	blobStore, err := cfg.blob.open(ctx, filepath.Join(stateDir, "blobs"))
	if err != nil {
		return fmt.Errorf("initialize BlobStore: %w", err)
	}
	if cfg.dispatcherInterval <= 0 {
		cfg.dispatcherInterval = 200 * time.Millisecond
	}
	base := serverBase{
		stateDir:         stateDir,
		nameResolutionDB: resolveNameResolutionDB(cfg.nameResolutionDB, stateDir),
		blobStore:        blobStore,
		blobSigningKey:   []byte(cfg.blobSigningKey),
		clock:            func() time.Time { return time.Now().UTC() },
	}
	if strings.TrimSpace(cfg.daprGRPCPort) != "" {
		return runExternalServer(ctx, cmd, cfg, base)
	}
	return runManagedServer(ctx, cmd, cfg, base)
}

func validateEventJournalConfig(cfg serverConfig) error {
	backend := strings.TrimSpace(cfg.eventJournalBackend)
	if backend != "file" && backend != "dapr" {
		return fmt.Errorf("event-journal-backend must be \"file\" or \"dapr\", got %q", cfg.eventJournalBackend)
	}
	if cfg.eventJournalMaxEvents <= 0 {
		return fmt.Errorf("event-journal-max-events must be > 0, got %d", cfg.eventJournalMaxEvents)
	}
	if cfg.eventJournalMaxAge <= 0 {
		return fmt.Errorf("event-journal-max-age must be > 0, got %s", cfg.eventJournalMaxAge)
	}
	return nil
}

func validateRunStoreConfig(cfg serverConfig) error {
	backend := strings.TrimSpace(cfg.runStoreBackend)
	if backend != "file" && backend != "dapr" {
		return fmt.Errorf("run-store-backend must be \"file\" or \"dapr\", got %q", cfg.runStoreBackend)
	}
	if cfg.runStoreMaxRuns <= 0 {
		return fmt.Errorf("run-store-max-runs must be > 0, got %d", cfg.runStoreMaxRuns)
	}
	return nil
}

func validateSchemaStoreConfig(cfg serverConfig) error {
	backend := strings.ToLower(strings.TrimSpace(cfg.schemaStoreBackend))
	if backend != "file" && backend != "dapr" {
		return fmt.Errorf("schema-store-backend must be \"file\" or \"dapr\", got %q", cfg.schemaStoreBackend)
	}
	if cfg.schemaStoreMaxSchemas <= 0 {
		return fmt.Errorf("schema-store-max-schemas must be > 0, got %d", cfg.schemaStoreMaxSchemas)
	}
	return nil
}

func parseBlobLegacyReadPrefixes(raw []string) (map[string][]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	result := make(map[string][]string, len(raw))
	for _, entry := range raw {
		ns, prefix, ok := strings.Cut(entry, "=")
		if !ok || ns == "" || prefix == "" {
			return nil, fmt.Errorf("invalid blob legacy read prefix %q: expected <namespace>=<prefix>", entry)
		}
		if blob.ValidateKey(ns) != nil || strings.Contains(ns, "/") {
			return nil, fmt.Errorf("invalid blob legacy read namespace %q", ns)
		}
		normalized, err := blob.ValidateLegacyCompatPrefix(prefix)
		if err != nil {
			return nil, fmt.Errorf("invalid blob legacy read prefix %q for namespace %q: %w", prefix, ns, err)
		}
		result[ns] = append(result[ns], normalized)
	}
	return result, nil
}

const maxAuthPrincipalsFileBytes = 1 << 20

func loadAuthPrincipalsFile(path string) ([]server.AuthPrincipal, error) {
	raw, err := readAuthPrincipalsFile(path)
	if err != nil {
		return nil, err
	}
	principals, err := decodeAuthPrincipals(raw)
	if err != nil {
		return nil, fmt.Errorf("auth principals file %q: %w", path, err)
	}
	if err := server.ValidateAuthPrincipals(principals); err != nil {
		return nil, fmt.Errorf("auth principals file %q: %w", path, err)
	}
	return principals, nil
}

func readAuthPrincipalsFile(path string) ([]byte, error) {
	file, err := os.Open(path) // #nosec G304 -- operator-supplied --auth-principals-file path is intentionally read
	if err != nil {
		return nil, fmt.Errorf("auth principals file %q: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	if info, statErr := file.Stat(); statErr == nil && info.Size() > maxAuthPrincipalsFileBytes {
		return nil, fmt.Errorf("auth principals file %q exceeds 1 MiB limit", path)
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxAuthPrincipalsFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("auth principals file %q: %w", path, err)
	}
	if len(raw) > maxAuthPrincipalsFileBytes {
		return nil, fmt.Errorf("auth principals file %q exceeds 1 MiB limit", path)
	}
	return raw, nil
}

func decodeAuthPrincipals(raw []byte) ([]server.AuthPrincipal, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var principals []server.AuthPrincipal
	if err := dec.Decode(&principals); err != nil {
		return nil, fmt.Errorf("decode: %s", classifyAuthPrincipalsDecodeError(err))
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("must contain a single JSON array")
	}
	if len(principals) == 0 {
		return nil, errors.New("must contain at least one principal")
	}
	return principals, nil
}

// classifyAuthPrincipalsDecodeError reports only safe metadata so raw input
// (including unknown member names) never reaches startup diagnostics.
func classifyAuthPrincipalsDecodeError(err error) string {
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return fmt.Sprintf("invalid JSON at offset %d", syntaxErr.Offset)
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		if typeErr.Field != "" {
			return fmt.Sprintf("invalid value type for field %s at offset %d", typeErr.Field, typeErr.Offset)
		}
		return fmt.Sprintf("invalid value type at offset %d", typeErr.Offset)
	}
	if strings.HasPrefix(err.Error(), "json: unknown field ") {
		return "unknown field in principal object"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "unexpected end of JSON input"
	}
	return "invalid principal JSON"
}

func redisPubSubOptions(host, password string, tls bool) daprhost.PubSubOptions {
	return daprhost.PubSubOptions{
		RedisHost:     strings.TrimSpace(host),
		RedisPassword: strings.TrimSpace(password),
		EnableTLS:     tls,
	}
}

func runManagedServer(ctx context.Context, cmd *cobra.Command, cfg serverConfig, base serverBase) error {
	internalAddr, err := ensureConcreteAddr(cfg.internalListen)
	if err != nil {
		return err
	}
	appPort, err := portFromAddr(internalAddr)
	if err != nil {
		return err
	}
	mgr, err := daprhost.NewManager(daprhost.Options{
		StateDir:              filepath.Join(base.stateDir, "dapr"),
		AppID:                 cfg.appID,
		AppPort:               appPort,
		AppAPIToken:           cfg.appAPIToken,
		DaprAPIToken:          cfg.daprAPIToken,
		SchedulerBin:          cfg.schedulerBin,
		DaprdBin:              cfg.daprdBin,
		ExternalSchedulerAddr: cfg.externalScheduler,
		NameResolutionDBPath:  base.nameResolutionDB,
		PubSub:                redisPubSubOptions(cfg.redisHost, cfg.redisPassword, cfg.redisTLS),
	})
	if err != nil {
		return fmt.Errorf("create daprhost manager: %w", err)
	}
	restoreAppToken := setProcessEnv(map[string]string{common.AppAPITokenEnvVar: mgr.AppAPIToken()})
	defer restoreAppToken()
	base.internalAddr = internalAddr
	base.appToken = mgr.AppAPIToken()
	var clientRef atomic.Pointer[daprclient.Client]
	provider := clientProvider(&clientRef)
	srv, dispatcher, pinStore, err := newServerBundle(cfg, base, provider, mgr.HTTPPort, mgr.DaprAPIToken)
	if err != nil {
		return err
	}
	stopBlobGC, err := startServerBlobGC(ctx, base.blobStore, pinStore, cfg, cmd)
	if err != nil {
		return errors.Join(fmt.Errorf("initialize blob garbage collector: %w", err), stopServer(srv, nil, nil))
	}
	defer stopBlobGC()
	if err := srv.StartInternal(ctx); err != nil {
		return errors.Join(fmt.Errorf("start internal server: %w", err), stopServer(srv, nil, nil))
	}
	client, err := mgr.Start(ctx)
	if err != nil {
		return errors.Join(fmt.Errorf("start daprhost: %w", err), stopServer(srv, nil, nil))
	}
	clientRef.Store(&client)
	restoreDaprEnv := setProcessEnv(daprProcessEnvOverrides(strconv.Itoa(mgr.GRPCPort()), mgr.DaprAPIToken()))
	defer restoreDaprEnv()
	if err := srv.StartPublic(ctx); err != nil {
		return errors.Join(fmt.Errorf("start public server: %w", err), stopServer(srv, mgr, nil))
	}
	go dispatcher.Run(ctx)
	printServerBanner(cmd, srv)
	runErr := runWithWatch(ctx, mgr.Watch(), func(runCtx context.Context) error {
		<-runCtx.Done()
		return nil
	})
	return errors.Join(runErr, stopServer(srv, mgr, nil))
}

func runExternalServer(ctx context.Context, cmd *cobra.Command, cfg serverConfig, base serverBase) error {
	internalAddr, err := ensureConcreteAddr(cfg.internalListen)
	if err != nil {
		return err
	}
	restoreEnv := setProcessEnv(map[string]string{
		common.AppAPITokenEnvVar: cfg.appAPIToken,
		"DAPR_GRPC_PORT":         cfg.daprGRPCPort,
		"DAPR_API_TOKEN":         cfg.daprAPIToken,
	})
	defer restoreEnv()
	client, err := connectExternalDapr(cfg.daprGRPCPort)
	if err != nil {
		return err
	}
	var clientRef atomic.Pointer[daprclient.Client]
	clientRef.Store(&client)
	base.internalAddr = internalAddr
	base.appToken = cfg.appAPIToken
	srv, dispatcher, pinStore, err := newServerBundle(cfg, base, clientProvider(&clientRef), nil, func() string {
		return cfg.daprAPIToken
	})
	if err != nil {
		client.Close()
		return err
	}
	stopBlobGC, err := startServerBlobGC(ctx, base.blobStore, pinStore, cfg, cmd)
	if err != nil {
		return errors.Join(fmt.Errorf("initialize blob garbage collector: %w", err), stopServer(srv, nil, client))
	}
	defer stopBlobGC()
	if err := srv.StartInternal(ctx); err != nil {
		return errors.Join(fmt.Errorf("start internal server: %w", err), stopServer(srv, nil, client))
	}
	if err := srv.StartPublic(ctx); err != nil {
		return errors.Join(fmt.Errorf("start public server: %w", err), stopServer(srv, nil, client))
	}
	go dispatcher.Run(ctx)
	printServerBanner(cmd, srv)
	<-ctx.Done()
	return stopServer(srv, nil, client)
}

func newServerBundle(
	cfg serverConfig,
	base serverBase,
	provider server.DaprClientProvider,
	httpPortProvider func() int,
	apiTokenProvider func() string,
) (*server.Server, *server.Dispatcher, artifact.PinStore, error) {
	pinStore, err := artifact.NewFilePinStore(filepath.Join(base.stateDir, "artifact-pins.json"))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("initialize artifact pin store: %w", err)
	}
	var decisionStore server.DecisionStore
	if strings.TrimSpace(base.stateDir) != "" {
		decisionStore, err = server.NewFileDecisionStoreWithClock(filepath.Join(base.stateDir, "nib-decisions.json"), base.clock)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("initialize decision store: %w", err)
		}
	} else {
		decisionStore = server.NewMemoryDecisionStore(base.clock)
	}
	eventJournal, err := newEventJournalStore(cfg, base, provider)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("initialize event journal: %w", err)
	}
	runStore, err := newRunStoreForBundle(cfg, base, provider)
	if err != nil {
		_ = eventJournal.Close()
		return nil, nil, nil, fmt.Errorf("initialize run store: %w", err)
	}
	schemaStore, err := newSchemaStoreForBundle(cfg, base, provider)
	if err != nil {
		_ = eventJournal.Close()
		_ = runStore.Close()
		return nil, nil, nil, fmt.Errorf("initialize schema store: %w", err)
	}
	dispatcher := &server.Dispatcher{Interval: cfg.dispatcherInterval, Clock: base.clock}
	srv, err := server.New(server.Config{
		PublicAddr:     cfg.listen,
		InternalAddr:   base.internalAddr,
		APIToken:       cfg.apiToken,
		AuthPrincipals: cfg.authPrincipals,
		AppAPIToken:    base.appToken,
		DevMode:        cfg.dev,
		Tasks:          server.DaprTaskClient{ClientProvider: provider},
		DepGate:        server.DaprDepGateClient{ClientProvider: provider},
		Registry:       server.DaprRegistryClient{ClientProvider: provider},
		Workers: server.DaprWorkerInvoker{
			ClientProvider:   provider,
			HTTPPortProvider: httpPortProvider,
			APITokenProvider: apiTokenProvider,
		},
		Dispatcher:             dispatcher,
		BlobStore:              base.blobStore,
		BlobLegacyReadPrefixes: cfg.blobLegacyReadPrefixMap,
		BlobSigningKey:         base.blobSigningKey,
		BlobPresignTTL:         cfg.blobPresignTTL,
		Decisions:              decisionStore,
		EventJournal:           eventJournal,
		Runs:                   runStore,
		Schemas:                schemaStore,
		Clock:                  base.clock,
		ActorHost: &server.ActorHostConfig{
			ClientProvider: provider,
			SchedulerAlg:   sched.ScoringStrategy(cfg.schedulerAlg),
			PinStore:       pinStore,
		},
	})
	if err != nil {
		_ = eventJournal.Close()
		_ = runStore.Close()
		_ = schemaStore.Close()
		return nil, nil, nil, fmt.Errorf("create nib server: %w", err)
	}
	return srv, dispatcher, pinStore, nil
}

func newRunStoreForBundle(
	cfg serverConfig,
	base serverBase,
	provider server.DaprClientProvider,
) (server.RunStore, error) {
	backend := strings.TrimSpace(cfg.runStoreBackend)
	if backend == "" {
		backend = "file"
	}
	maxRuns := cfg.runStoreMaxRuns
	if maxRuns <= 0 {
		maxRuns = 1000
	}
	storeCfg := server.RunStoreConfig{MaxRuns: maxRuns, Clock: base.clock}
	switch backend {
	case "file":
		if strings.TrimSpace(base.stateDir) == "" {
			return server.NewMemoryRunStore(storeCfg), nil
		}
		return server.NewFileRunStore(filepath.Join(base.stateDir, "nib-runs.json"), storeCfg)
	case "dapr":
		return server.NewDaprRunStore(server.DaprStateClientAdapter{ClientProvider: provider}, storeCfg), nil
	default:
		return nil, fmt.Errorf("unknown run store backend %q", cfg.runStoreBackend)
	}
}

func newSchemaStoreForBundle(
	cfg serverConfig,
	base serverBase,
	provider server.DaprClientProvider,
) (server.SchemaStore, error) {
	backend := strings.ToLower(strings.TrimSpace(cfg.schemaStoreBackend))
	if backend == "" {
		backend = "file"
	}
	maxSchemas := cfg.schemaStoreMaxSchemas
	if maxSchemas <= 0 {
		maxSchemas = 256
	}
	storeCfg := server.SchemaStoreConfig{MaxSchemas: maxSchemas, Clock: base.clock}
	switch backend {
	case "file":
		if strings.TrimSpace(base.stateDir) == "" {
			return server.NewMemorySchemaStore(storeCfg), nil
		}
		return server.NewFileSchemaStore(filepath.Join(base.stateDir, "nib-schemas.json"), storeCfg)
	case "dapr":
		return server.NewDaprSchemaStore(server.DaprStateClientAdapter{ClientProvider: provider}, storeCfg), nil
	default:
		return nil, fmt.Errorf("unknown schema store backend %q", cfg.schemaStoreBackend)
	}
}

func newEventJournalStore(
	cfg serverConfig,
	base serverBase,
	provider server.DaprClientProvider,
) (server.EventJournalStore, error) {
	journalCfg := server.EventJournalConfig{
		MaxEvents: cfg.eventJournalMaxEvents,
		MaxAge:    cfg.eventJournalMaxAge,
		Clock:     base.clock,
	}
	switch backend := strings.TrimSpace(cfg.eventJournalBackend); backend {
	case "", "file":
		return server.NewFileEventJournalStore(filepath.Join(base.stateDir, "nib-events.jsonl"), journalCfg)
	case "dapr":
		return server.NewDaprEventJournalStore(server.DaprStateClientAdapter{ClientProvider: provider}, journalCfg), nil
	default:
		return nil, fmt.Errorf("unsupported backend %q", backend)
	}
}

func stopServer(srv *server.Server, mgr *daprhost.Manager, client daprclient.Client) error {
	ctx, cancel := shutdownContext()
	defer cancel()
	var errs []error
	if srv != nil {
		errs = append(errs, srv.Stop(ctx))
	}
	if mgr != nil {
		errs = append(errs, mgr.Stop(ctx))
	} else if client != nil {
		client.Close()
	}
	return errors.Join(errs...)
}

func printServerBanner(cmd *cobra.Command, srv *server.Server) {
	if cmd == nil {
		return
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "nib server listening on http://%s (internal=%s)\n", srv.PublicAddr(), srv.InternalAddr())
}
