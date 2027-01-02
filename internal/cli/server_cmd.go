package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	genmerge "github.com/lonegunmanb/sofa/internal/actor/gen/merge"
	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/sandbox"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/webui"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	s3blob "github.com/lonegunmanb/sofa/nib/blob/s3"
	"github.com/lonegunmanb/sofa/nib/brand"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/spf13/cobra"
)

type blobStoreFlags struct {
	BlobDir          string
	S3Bucket         string
	S3Region         string
	S3Endpoint       string
	S3Prefix         string
	S3ForcePathStyle bool
}

func bindBlobStoreFlags(cmd *cobra.Command, bf *blobStoreFlags) {
	cmd.Flags().StringVar(&bf.BlobDir, "blob-dir", "", "local BlobStore directory (defaults to <state-dir>/blobs when S3 is not configured)")
	cmd.Flags().StringVar(&bf.S3Bucket, "s3-bucket", "", "S3/MinIO/OSS bucket name (enables S3 BlobStore)")
	cmd.Flags().StringVar(&bf.S3Region, "s3-region", "", "S3 region (default us-east-1)")
	cmd.Flags().StringVar(&bf.S3Endpoint, "s3-endpoint", "", "custom S3-compatible endpoint URL")
	cmd.Flags().StringVar(&bf.S3Prefix, "s3-prefix", "", "optional S3 key prefix")
	cmd.Flags().BoolVar(&bf.S3ForcePathStyle, "s3-force-path-style", false, "force path-style S3 addressing")
}

func openBlobStore(ctx context.Context, bf blobStoreFlags, defaultDir string) (blob.Store, error) {
	if strings.TrimSpace(bf.S3Bucket) != "" {
		return s3blob.NewStore(ctx, s3blob.Config{
			Bucket:       bf.S3Bucket,
			Region:       bf.S3Region,
			Endpoint:     bf.S3Endpoint,
			KeyPrefix:    bf.S3Prefix,
			UsePathStyle: bf.S3ForcePathStyle,
		})
	}
	dir := strings.TrimSpace(bf.BlobDir)
	if dir == "" {
		dir = defaultDir
	}
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("either --blob-dir or --s3-bucket must be configured")
	}
	return blob.NewLocalStore(dir)
}

// openRunArtifactPinner builds the durable sofa-owned terminal artifact pin boundary shared by
// the embedded nib server and the control-plane RunActor. A configured state directory persists
// pins across restarts; the no-state-directory distributed mode keeps an in-process registry.
func openRunArtifactPinner(stateDir string, shared ...artifact.PinStore) (run.RunArtifactPinner, error) {
	var store artifact.PinStore
	if len(shared) > 0 && shared[0] != nil {
		store = shared[0]
	} else {
		var err error
		store, err = openArtifactPinStore(stateDir)
		if err != nil {
			return nil, err
		}
	}
	return run.NewRunArtifactPinner(store), nil
}

func startControlPlaneBlobGC(
	ctx context.Context,
	store blob.Store,
	pins artifact.PinStore,
	interval time.Duration,
	prefix string,
	cmd *cobra.Command,
) (func(), error) {
	if interval <= 0 {
		return func() {}, nil
	}
	var onError func(error)
	if cmd != nil && cmd.ErrOrStderr() != nil {
		errOut := cmd.ErrOrStderr()
		onError = func(err error) {
			_, _ = fmt.Fprintf(errOut, "sofa server: warning: blob gc sweep failed: %v\n", err)
		}
	}
	return startPeriodicBlobGC(ctx, store, pins, blobGCOptions{
		Interval: interval,
		Prefix:   prefix,
		OnError:  onError,
	})
}

func openArtifactPinStore(stateDir string) (artifact.PinStore, error) {
	trimmed := strings.TrimSpace(stateDir)
	if trimmed == "" {
		return artifact.NewMemoryPinStore(), nil
	}
	store, err := artifact.NewFilePinStore(filepath.Join(trimmed, "artifact-pins.json"))
	if err != nil {
		return nil, err
	}
	return store, nil
}

func openNibDecisionStore(stateDir string, clock func() time.Time) (nibserver.DecisionStore, error) {
	trimmed := strings.TrimSpace(stateDir)
	if trimmed == "" {
		return nibserver.NewMemoryDecisionStore(clock), nil
	}
	store, err := nibserver.NewFileDecisionStoreWithClock(filepath.Join(trimmed, "nib-decisions.json"), clock)
	if err != nil {
		return nil, err
	}
	return store, nil
}

type serverCommandConfig struct {
	dev            bool
	nibEndpoint    string
	listen         string
	internalListen string
	stateDir       string
	maxConcurrency int
	pluginDir      string
	tempDir        string
	runtimeBin     string
	apiToken       string
	appAPIToken    string
	daprGRPCPort   string
	stallTimeout   time.Duration
	memoryReserve  string
	cpuReserve     string
	metaFlags      []string
	ignoredGPUIDs  []string
	disableGPU     bool
	allowHost      bool
	mcpMaxLineage  int
	mcpMaxActive   int
	mcpAllowHTTP   bool
	advertiseIP    string
	nestedVirt     string
	schedulerAlg   string
	taintFlags     []string
	bf             blobStoreFlags
	blobGCInterval time.Duration
	blobGCPrefix   string
	postgresDSN    string
	postgresSchema string
	storeBackend   string
}

type serverStartup struct {
	stallTimeout     time.Duration
	allowHostSandbox bool
	schedulerAlg     string
	taints           []string
	token            string
	publicAddr       string
	internalAddr     string
	advertiseIP      string
	nibEndpoint      string
	nibToken         string
	postgres         serverPostgresConfig
}

func newServerCommand(opts Options) *cobra.Command {
	cfg := &serverCommandConfig{}
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the sofa control-plane API server (or full single-node stack with --dev)",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			return runServerCommand(command, opts, cfg)
		},
	}

	cmd.Flags().BoolVar(&cfg.dev, "dev", false, "run all-in-one local mode (embedded Dapr scheduler/daprd + co-located nib work plane; implies --allow-host-sandbox)")
	cmd.Flags().StringVar(&cfg.nibEndpoint, "nib-endpoint", "", "external nib work-plane endpoint URL (pure control-plane mode: disables the embedded TaskActor, ProcessRegistryActor and local worker)")
	cmd.Flags().StringVar(&cfg.schedulerAlg, "scheduler-alg", DefaultSchedulerAlg, "multi-dimensional placement strategy: binpack (prefer fuller workers) or spread (prefer emptier workers)")
	cmd.Flags().IntVar(&cfg.mcpMaxLineage, "mcp-max-lineage-depth", 0, "opt-in run-away fuse: reject agent-created runs whose self-replication depth would exceed N (0 disables)")
	cmd.Flags().IntVar(&cfg.mcpMaxActive, "mcp-max-active-runs", 0, "opt-in run-away fuse: reject new agent-created runs while N non-terminal agent-created runs are active (0 disables)")
	cmd.Flags().BoolVar(&cfg.mcpAllowHTTP, "mcp-allow-insecure-webhooks", false, "allow plaintext http:// SEP-3415 webhook callback URLs outside --dev (loopback targets stay blocked outside --dev)")
	cmd.Flags().BoolVar(&cfg.allowHost, "allow-host-sandbox", false, `accept plans that declare "sandbox { runtime = \"host\" }" (env SOFA_ALLOW_HOST_SANDBOX; the serving worker must also pass --allow-host-sandbox)`)
	cmd.Flags().StringVar(&cfg.listen, "listen", "127.0.0.1:8080", "public HTTP/WebSocket listen address")
	cmd.Flags().StringVar(&cfg.internalListen, "internal-listen", "", "internal Dapr callback listen address (loopback)")
	cmd.Flags().StringVar(&cfg.stateDir, "state-dir", "", "persistent state directory (defaults to ~/.sofa/dev-state in --dev mode)")
	cmd.Flags().IntVar(&cfg.maxConcurrency, "max-concurrency", 2, "maximum concurrent node tasks for co-located --dev worker")
	cmd.Flags().StringVar(&cfg.pluginDir, "plugin-dir", "", "local harness plugin discovery directory")
	cmd.Flags().StringVar(&cfg.runtimeBin, "runtime-bin", "", "explicit container runtime CLI binary override (defaults to dynamic dispatch per sandbox.runtime)")
	cmd.Flags().StringVar(&cfg.memoryReserve, "memory-reserve", "", "memory reserved for the host; auto: min(1GiB, 10% of total RAM)")
	cmd.Flags().StringVar(&cfg.cpuReserve, "cpu-reserve", "0", "cpu cores reserved for the host (decimal, e.g. 0.5)")
	cmd.Flags().StringArrayVar(&cfg.metaFlags, "meta", nil, "node label key=value (repeatable)")
	cmd.Flags().StringSliceVar(&cfg.ignoredGPUIDs, "ignored-gpu-ids", nil, "GPU device UUIDs to skip for the --dev worker, comma-separated or repeated (case-insensitive)")
	cmd.Flags().BoolVar(&cfg.disableGPU, "disable-gpu", false, "run the --dev worker as a CPU-only node: skip GPU probing and the NVIDIA CDI startup check")
	cmd.Flags().StringVar(&cfg.advertiseIP, "advertise-ip", "", "IP address the co-located --dev worker advertises to the UI (overrides auto-detection; env SOFA_WORKER_ADVERTISE_IP)")
	cmd.Flags().StringVar(&cfg.nestedVirt, "nested-virt", "", "Host nested virtualization capability override for the co-located --dev worker (auto, true, or false; env SOFA_WORKER_NESTED_VIRT)")
	cmd.Flags().StringSliceVar(&cfg.taintFlags, "taint", nil, "startup taint for the co-located --dev worker (repeatable or comma-separated; env SOFA_WORKER_TAINTS; requires --dev)")
	cmd.Flags().DurationVar(&cfg.stallTimeout, "stall-timeout", server.DefaultStallTimeout, "harness stall watchdog threshold; 0 disables it (env: SOFA_STALL_TIMEOUT)")
	cmd.Flags().StringVar(&cfg.tempDir, "temp-dir", "", "worker scratch directory for --dev mode (defaults to <state-dir>/worker-tmp)")
	cmd.Flags().StringVar(&cfg.apiToken, "api-token", "", "API Bearer token (env: SOFA_API_TOKEN)")
	cmd.Flags().StringVar(&cfg.appAPIToken, "app-api-token", "", "Dapr internal callback token (env: APP_API_TOKEN)")
	cmd.Flags().StringVar(&cfg.daprGRPCPort, "dapr-grpc-port", "", "external Dapr sidecar gRPC port (env: DAPR_GRPC_PORT)")
	bindBlobStoreFlags(cmd, &cfg.bf)
	cmd.Flags().DurationVar(&cfg.blobGCInterval, "blob-gc-interval", 0, "periodic blob garbage collection interval (0 disables; default disabled; positive values are rejected until authoritative cross-process artifact retirement coordination exists)")
	cmd.Flags().StringVar(&cfg.blobGCPrefix, "blob-gc-prefix", "", "blob key prefix eligible for garbage collection (empty means the whole store; enforced as a hard deletion boundary)")
	cmd.Flags().StringVar(&cfg.postgresDSN, "postgres-dsn", "", "PostgreSQL connection string for --store-backend=postgres (env: SOFA_POSTGRES_DSN, NIB_POSTGRES_DSN)")
	cmd.Flags().StringVar(&cfg.postgresSchema, "postgres-schema", "", "PostgreSQL schema for --store-backend=postgres (env: SOFA_POSTGRES_SCHEMA, NIB_POSTGRES_SCHEMA, default public)")
	cmd.Flags().StringVar(&cfg.storeBackend, "store-backend", serverStoreBackendFile, "distributed control-plane store backend (file or postgres)")
	return cmd
}

func runServerCommand(command *cobra.Command, opts Options, cfg *serverCommandConfig) error {
	ctx := command.Context()
	// Taints belong to a WorkerDaemon; a control-plane-only server has none. Rejecting the explicit
	// flag keeps a misplaced `sofa server --taint` a deterministic usage error instead of a
	// silently ignored maintenance declaration.
	if !cfg.dev && command.Flags().Changed("taint") {
		return &usageError{err: errors.New("--taint is only supported with --dev (the co-located WorkerDaemon); start a control-plane-only server without it or run `sofa worker --taint`")}
	}
	if strings.TrimSpace(cfg.nibEndpoint) != "" && command.Flags().Changed("taint") {
		return &usageError{err: errors.New("--taint is not supported with --nib-endpoint (external mode launches no local worker); pass --taint to the external `nib worker` instead")}
	}
	startup, err := resolveServerStartup(command, opts, cfg)
	if err != nil {
		return err
	}
	if !cfg.dev {
		return runDistributedServerFn(ctx, command, opts, distributedConfigFrom(cfg, startup, opts))
	}
	host, capacityFlags, err := resolveDevServerHost(ctx, command, opts, cfg, startup)
	if err != nil {
		return err
	}
	return runDevServerFn(ctx, command, opts, devConfigFrom(cfg, startup, host, capacityFlags))
}

func resolveServerStartup(command *cobra.Command, opts Options, cfg *serverCommandConfig) (*serverStartup, error) {
	lookup := lookupEnvFunc(opts)
	postgres, err := ResolveServerPostgresConfig(cfg.storeBackend, cfg.postgresDSN, cfg.postgresSchema, cfg.dev, lookup)
	if err != nil {
		return nil, err
	}
	advertiseIP := ""
	if cfg.dev {
		// The advertised IP is a worker knob: it is resolved (and can fail) only when this process
		// actually launches a worker.
		resolved, err := ResolveWorkerAdvertiseIP(cfg.advertiseIP, lookup)
		if err != nil {
			return nil, &usageError{err: err}
		}
		advertiseIP = resolved
	}
	stallTimeout, err := ResolveStallTimeout(cfg.stallTimeout, command.Flags().Changed("stall-timeout"), lookup)
	if err != nil {
		return nil, err
	}
	allowHostSandbox, err := ResolveAllowHostSandbox(cfg.allowHost, cfg.dev, lookup)
	if err != nil {
		return nil, err
	}
	schedulerAlg, err := ResolveSchedulerAlg(cfg.schedulerAlg)
	if err != nil {
		return nil, err
	}
	nibEndpoint, err := ResolveNibEndpoint(cfg.nibEndpoint)
	if err != nil {
		return nil, &usageError{err: err}
	}
	taints, err := ResolveWorkerTaints(cfg.taintFlags, command.Flags().Changed("taint"), lookup)
	if err != nil {
		return nil, &usageError{err: err}
	}
	token := strings.TrimSpace(cfg.apiToken)
	if token == "" {
		token = envOrDefault(lookup, "SOFA_API_TOKEN", "")
	}
	nibToken := token
	if nibEndpoint != "" {
		nibToken = strings.TrimSpace(envOrDefault(lookup, "NIB_API_TOKEN", ""))
	}
	publicAddr := strings.TrimSpace(cfg.listen)
	if publicAddr == "" {
		publicAddr = "127.0.0.1:8080"
	}
	internalAddr := strings.TrimSpace(cfg.internalListen)
	if internalAddr == "" {
		if cfg.dev {
			internalAddr = "127.0.0.1:0"
		} else {
			internalAddr = "127.0.0.1:50050"
		}
	}
	if err := server.ValidateListenSecurity(publicAddr, internalAddr, token, cfg.dev); err != nil {
		return nil, err
	}
	return &serverStartup{
		stallTimeout:     stallTimeout,
		allowHostSandbox: allowHostSandbox,
		schedulerAlg:     schedulerAlg,
		taints:           taints,
		token:            token,
		publicAddr:       publicAddr,
		internalAddr:     internalAddr,
		advertiseIP:      advertiseIP,
		nibEndpoint:      nibEndpoint,
		nibToken:         nibToken,
		postgres:         postgres,
	}, nil
}

// ResolveNibEndpoint validates the optional external nib work-plane endpoint URL. Blank keeps the
// embedded --dev work plane; any non-blank value must be an absolute HTTP(S) URL with a host so a
// typo can never silently fall back to the embedded stack.
func ResolveNibEndpoint(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("--nib-endpoint: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("--nib-endpoint must be an http:// or https:// URL, got %q", trimmed)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return "", fmt.Errorf("--nib-endpoint must include a host, got %q", trimmed)
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return parsed.String(), nil
}

func resolveDevServerHost(
	ctx context.Context,
	command *cobra.Command,
	opts Options,
	cfg *serverCommandConfig,
	startup *serverStartup,
) (resolvedHostCapacity, hostCapacityFlags, error) {
	lookup := lookupEnvFunc(opts)
	resolvedNestedVirt, err := ResolveWorkerNestedVirt(cfg.nestedVirt, lookup)
	if err != nil {
		return resolvedHostCapacity{}, hostCapacityFlags{}, &usageError{err: err}
	}
	capacityFlags := hostCapacityFlags{
		MemoryReserve: cfg.memoryReserve,
		CPUReserve:    cfg.cpuReserve,
		Meta:          cfg.metaFlags,
		IgnoredGPUIDs: cfg.ignoredGPUIDs,
		DisableGPU:    cfg.disableGPU,
		// The dev stack must boot on a laptop whose runtime cannot see the GPU: warn and degrade
		// the embedded worker to CPU-only instead of failing.
		CDIDegrade:       true,
		AllowHostSandbox: startup.allowHostSandbox,
		AdvertiseIP:      startup.advertiseIP,
		NestedVirtMode:   resolvedNestedVirt,
		Reader:           opts.HostReader,
	}
	host, err := resolveHostCapacity(ctx, capacityFlags)
	if err != nil {
		return resolvedHostCapacity{}, hostCapacityFlags{}, err
	}
	if host.Warning != "" && command.ErrOrStderr() != nil {
		_, _ = fmt.Fprintf(command.ErrOrStderr(), "sofa server: warning: %s\n", host.Warning)
	}
	return host, capacityFlags, nil
}

func devConfigFrom(
	cfg *serverCommandConfig,
	startup *serverStartup,
	host resolvedHostCapacity,
	capacityFlags hostCapacityFlags,
) devServerConfig {
	return devServerConfig{
		PublicAddr:               startup.publicAddr,
		InternalAddr:             startup.internalAddr,
		APIToken:                 startup.token,
		NibEndpoint:              startup.nibEndpoint,
		NibToken:                 startup.nibToken,
		StateDir:                 cfg.stateDir,
		MaxConcurrency:           cfg.maxConcurrency,
		PluginDir:                cfg.pluginDir,
		TempDir:                  cfg.tempDir,
		RuntimeBin:               cfg.runtimeBin,
		StallTimeout:             startup.stallTimeout,
		BlobFlags:                cfg.bf,
		BlobGCInterval:           cfg.blobGCInterval,
		BlobGCPrefix:             cfg.blobGCPrefix,
		TotalMilliCPU:            host.Capacity.TotalMilliCPU,
		AllocatableMilliCPU:      host.Capacity.AllocatableMilliCPU,
		TotalMemoryBytes:         host.Capacity.TotalMemoryBytes,
		AllocatableMemoryBytes:   host.Capacity.AllocatableMemoryBytes,
		Attributes:               host.Attributes,
		Devices:                  host.Devices,
		DeviceProbe:              deviceHealthProbe(capacityFlags, host.Devices),
		AllowHostSandbox:         startup.allowHostSandbox,
		MCPMaxLineageDepth:       cfg.mcpMaxLineage,
		MCPMaxActiveRuns:         cfg.mcpMaxActive,
		MCPAllowInsecureWebhooks: cfg.mcpAllowHTTP,
		SchedulerAlg:             startup.schedulerAlg,
		InitialTaints:            startup.taints,
	}
}

func distributedConfigFrom(cfg *serverCommandConfig, startup *serverStartup, opts Options) distributedServerConfig {
	lookup := lookupEnvFunc(opts)
	appToken := strings.TrimSpace(cfg.appAPIToken)
	if appToken == "" {
		appToken = envOrDefault(lookup, "APP_API_TOKEN", "")
	}
	grpcPort := strings.TrimSpace(cfg.daprGRPCPort)
	if grpcPort == "" {
		grpcPort = envOrDefault(lookup, "DAPR_GRPC_PORT", "")
	}
	return distributedServerConfig{
		PublicAddr:               startup.publicAddr,
		InternalAddr:             startup.internalAddr,
		APIToken:                 startup.token,
		AppAPIToken:              appToken,
		NibEndpoint:              startup.nibEndpoint,
		NibToken:                 startup.nibToken,
		DaprGRPCPort:             grpcPort,
		DaprAPIToken:             envOrDefault(lookup, "DAPR_API_TOKEN", ""),
		StateDir:                 cfg.stateDir,
		PluginDir:                cfg.pluginDir,
		RuntimeBin:               cfg.runtimeBin,
		StallTimeout:             startup.stallTimeout,
		BlobFlags:                cfg.bf,
		BlobGCInterval:           cfg.blobGCInterval,
		BlobGCPrefix:             cfg.blobGCPrefix,
		AllowHostSandbox:         startup.allowHostSandbox,
		MCPMaxLineageDepth:       cfg.mcpMaxLineage,
		MCPMaxActiveRuns:         cfg.mcpMaxActive,
		MCPAllowInsecureWebhooks: cfg.mcpAllowHTTP,
		SchedulerAlg:             startup.schedulerAlg,
		StoreBackend:             startup.postgres.StoreBackend,
		PostgresDSN:              startup.postgres.DSN,
		PostgresSchema:           startup.postgres.Schema,
	}
}

// DevWorkerTempDir resolves the worker scratch directory for `sofa server --dev`:
// an explicit --temp-dir wins, otherwise it defaults under the resolved state dir.
func DevWorkerTempDir(absStateDir, explicit string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return filepath.Clean(trimmed)
	}
	return filepath.Join(absStateDir, "worker-tmp")
}

const stallTimeoutEnv = "SOFA_STALL_TIMEOUT"

// ResolveStallTimeout resolves the harness stall watchdog threshold. Precedence is the explicit
// --stall-timeout flag, then the SOFA_STALL_TIMEOUT environment variable, then
// server.DefaultStallTimeout. A resolved value of zero disables the watchdog; negative values are
// rejected so a typo cannot silently disable hang recovery.
func ResolveStallTimeout(flagValue time.Duration, flagChanged bool, lookup func(string) (string, bool)) (time.Duration, error) {
	if flagChanged {
		if flagValue < 0 {
			return 0, fmt.Errorf("--stall-timeout must be >= 0 (0 disables the watchdog), got %s", flagValue)
		}
		return flagValue, nil
	}
	if lookup != nil {
		if raw, ok := lookup(stallTimeoutEnv); ok {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				parsed, err := time.ParseDuration(trimmed)
				if err != nil {
					return 0, fmt.Errorf("parse %s: %w", stallTimeoutEnv, err)
				}
				if parsed < 0 {
					return 0, fmt.Errorf("%s must be >= 0 (0 disables the watchdog), got %s", stallTimeoutEnv, parsed)
				}
				return parsed, nil
			}
		}
	}
	return server.DefaultStallTimeout, nil
}

// runDevServerFn / runDistributedServerFn are test seams so the resolved host-sandbox policy can
// be asserted without booting daprd or the embedded scheduler.
var (
	runDevServerFn           = runDevServer
	runDistributedServerFn   = runDistributedServer
	startDistributedBlobGCFn = startControlPlaneBlobGC
)

const (
	// SchedulerAlgBinPack packs claims onto the fullest feasible worker.
	SchedulerAlgBinPack = "binpack"
	// SchedulerAlgSpread spreads claims across the emptiest feasible workers.
	SchedulerAlgSpread = "spread"
	// DefaultSchedulerAlg is the control-plane default placement strategy.
	DefaultSchedulerAlg = SchedulerAlgBinPack
)

// ResolveSchedulerAlg validates the --scheduler-alg flag. Blank falls back to the default so an
// explicitly empty value cannot silently select an undocumented strategy.
func ResolveSchedulerAlg(value string) (string, error) {
	switch normalized := strings.ToLower(strings.TrimSpace(value)); normalized {
	case "", SchedulerAlgBinPack:
		return SchedulerAlgBinPack, nil
	case SchedulerAlgSpread:
		return SchedulerAlgSpread, nil
	default:
		return "", fmt.Errorf("--scheduler-alg must be one of %s, %s (got %q)", SchedulerAlgBinPack, SchedulerAlgSpread, value)
	}
}

// ResolveAllowHostSandbox resolves the effective control-plane host-sandbox policy.
// `--dev` always wins because single-node deployments relied on host sandboxes before this
// gate existed. Otherwise an explicit --allow-host-sandbox beats SOFA_ALLOW_HOST_SANDBOX, and
// absent both the policy stays off (fail closed).
func ResolveAllowHostSandbox(flagValue, dev bool, lookup func(string) (string, bool)) (bool, error) {
	if dev || flagValue {
		return true, nil
	}
	if lookup == nil {
		return false, nil
	}
	raw, ok := lookup("SOFA_ALLOW_HOST_SANDBOX")
	if !ok {
		return false, nil
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false, nil
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("invalid SOFA_ALLOW_HOST_SANDBOX %q: expected a boolean such as true or false", raw)
	}
	return parsed, nil
}

type devServerConfig struct {
	// AllowHostSandbox is always true here: --dev implies it, which keeps single-node
	// deployments 100% backward compatible.
	AllowHostSandbox bool
	// MCPMaxLineageDepth and MCPMaxActiveRuns are the opt-in MCP runaway fuses (0 = disabled).
	MCPMaxLineageDepth int
	MCPMaxActiveRuns   int
	// MCPAllowInsecureWebhooks permits plaintext http:// SEP-3415 webhook callback URLs.
	MCPAllowInsecureWebhooks bool

	// InitialTaints are the startup taints for the co-located --dev WorkerDaemon.
	InitialTaints []string

	PublicAddr     string
	InternalAddr   string
	APIToken       string
	NibEndpoint    string
	NibToken       string
	StateDir       string
	MaxConcurrency int
	PluginDir      string
	TempDir        string
	RuntimeBin     string
	StallTimeout   time.Duration
	BlobFlags      blobStoreFlags
	BlobGCInterval time.Duration
	BlobGCPrefix   string
	SchedulerAlg   string

	TotalMilliCPU          int64
	AllocatableMilliCPU    int64
	TotalMemoryBytes       uint64
	AllocatableMemoryBytes uint64
	Attributes             map[string]string
	Devices                []wontonsched.NodeDeviceGroup
	DeviceProbe            func(ctx context.Context) ([]wontonsched.NodeDeviceGroup, error)
}

type devEnvironment struct {
	absStateDir    string
	blobStore      blob.Store
	pinStore       artifact.PinStore
	artifactPinner run.RunArtifactPinner
	maxConc        int
	runtimeBin     string
	tempDir        string
	eng            sandboxruntime.Engine
	platform       harnessinstaller.Platform
}

func runDevServer(ctx context.Context, cmd *cobra.Command, opts Options, cfg devServerConfig) error {
	env, err := prepareDevEnvironment(ctx, cfg)
	if err != nil {
		return err
	}
	stopBlobGC, err := startControlPlaneBlobGC(ctx, env.blobStore, env.pinStore, cfg.BlobGCInterval, cfg.BlobGCPrefix, cmd)
	if err != nil {
		return fmt.Errorf("initialize blob garbage collector: %w", err)
	}
	defer stopBlobGC()
	var cpClientRef atomic.Pointer[daprclient.Client]
	cpClientProvider := func() daprclient.Client {
		c := cpClientRef.Load()
		if c == nil {
			return nil
		}
		return *c
	}
	adapter := &daprControlPlaneAdapter{provider: cpClientProvider}
	gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: lookupEnvFunc(opts)})
	relayBus, taskDispatcher, probeDispatcher, err := newControlPlaneWiring(cpClientProvider, gitAdapter)
	if err != nil {
		return err
	}
	wiring := controlPlaneWiring{
		relayPublisher:  relayBus,
		taskDispatcher:  taskDispatcher,
		probeDispatcher: probeDispatcher.dispatch,
		artifactPinner:  env.artifactPinner,
	}
	var sidecarMgr atomic.Pointer[daprhost.Manager]
	plane, err := newDevNibWorkPlane(ctx, cfg, env, cpClientProvider, &sidecarMgr)
	if err != nil {
		return err
	}

	srv, err := newDevServer(cfg, opts, env, cpClientProvider, adapter, gitAdapter, relayBus, &sidecarMgr, wiring, plane)
	if err != nil {
		_ = plane.stop(context.Background())
		return err
	}
	mgr, err := newDevDaprHost(env.absStateDir, srv)
	if err != nil {
		_ = plane.stop(context.Background())
		return err
	}
	sidecarMgr.Store(mgr)
	srv.SetAppAPIToken(mgr.AppAPIToken())

	restoreDaprEnv, err := startDevControlPlane(ctx, cmd, srv, mgr, plane, &cpClientRef)
	if err != nil {
		_ = plane.stop(context.Background())
		return err
	}
	defer restoreDaprEnv()

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "sofa server --dev listening on http://%s\n", srv.PublicAddr())
	runErr := waitDevServer(ctx, mgr.Watch(), plane)
	shutErr := shutdownDevServerWithDrain(srv, plane, taskDispatcher, probeDispatcher, relayBus, mgr, runErr == nil)
	return errors.Join(runErr, shutErr)
}

func waitDevServer(ctx context.Context, watch <-chan error, plane *nibWorkPlane) error {
	var workerDone <-chan error
	if plane != nil {
		workerDone = plane.workerDone
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-watch:
		if err == nil {
			err = errors.New("daprhost: watched child process exited unexpectedly")
		}
		return fmt.Errorf("dapr child process exited unexpectedly: %w", err)
	case err := <-workerDone:
		if err == nil {
			return errors.New("co-located nib worker exited unexpectedly")
		}
		return fmt.Errorf("co-located nib worker exited: %w", err)
	}
}

func prepareDevEnvironment(ctx context.Context, cfg devServerConfig) (*devEnvironment, error) {
	stateDir := strings.TrimSpace(cfg.StateDir)
	if stateDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve user home dir for default --state-dir: %w", err)
		}
		stateDir = filepath.Join(home, ".sofa", "dev-state")
	}
	absStateDir, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, fmt.Errorf("resolve state-dir: %w", err)
	}
	if err := os.MkdirAll(absStateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state-dir %q: %w", absStateDir, err)
	}
	blobStore, err := openBlobStore(ctx, cfg.BlobFlags, filepath.Join(absStateDir, "blobs"))
	if err != nil {
		return nil, fmt.Errorf("initialize BlobStore: %w", err)
	}
	maxConc := cfg.MaxConcurrency
	if maxConc <= 0 {
		maxConc = registry.DefaultDevMaxConcurrency
	}
	runtimeBin := strings.TrimSpace(cfg.RuntimeBin)
	tempDir := DevWorkerTempDir(absStateDir, cfg.TempDir)
	containerEng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{
		RuntimeBin:  runtimeBin,
		TLSTempRoot: tempDir,
	})
	pinStore, err := openArtifactPinStore(absStateDir)
	if err != nil {
		return nil, fmt.Errorf("initialize artifact pin store: %w", err)
	}
	artifactPinner, err := openRunArtifactPinner(absStateDir, pinStore)
	if err != nil {
		return nil, fmt.Errorf("initialize artifact pinner: %w", err)
	}
	return &devEnvironment{
		absStateDir:    absStateDir,
		blobStore:      blobStore,
		pinStore:       pinStore,
		artifactPinner: artifactPinner,
		maxConc:        maxConc,
		runtimeBin:     runtimeBin,
		tempDir:        tempDir,
		eng:            devSandboxEngine(containerEng),
		// Prefer the container runtime's platform (unchanged container behaviour); fall back to the
		// real host platform so host-only dev workflows never require Podman.
		platform: detectTargetPlatformBestEffort(ctx, containerEng),
	}, nil
}

// nibWorkPlane holds the in-process nib server/worker stack used by embedded --dev mode. In
// external --nib-endpoint mode only client is populated; no local nib actor or worker exists.
type nibWorkPlane struct {
	server       *nibserver.Server
	dispatcher   *nibserver.Dispatcher
	worker       *nibworker.TaskWorker
	oneShot      *workerOneShotRoutes
	client       *nibclient.Client
	registration *workerStartupSignal
	workerDone   chan error
	workerCancel context.CancelFunc
}

// newSofaNibClient builds a nib client subscribed to both the generic nib
// worker topic and the SOFA brand topic so a remote standalone nib server and
// a SOFA-branded server are both observed without topic-filter drops.
func newSofaNibClient(baseURL, token string) *nibclient.Client {
	client := nibclient.New(baseURL, token)
	client.WorkerEventsTopics = []string{registry.DefaultWorkerEventsTopic, brand.DefaultSofa().WorkerEventsTopic()}
	return client
}

func newDevNibWorkPlane(
	ctx context.Context,
	cfg devServerConfig,
	env *devEnvironment,
	cpClientProvider func() daprclient.Client,
	sidecarMgrRef ...*atomic.Pointer[daprhost.Manager],
) (*nibWorkPlane, error) {
	if endpoint := strings.TrimSpace(cfg.NibEndpoint); endpoint != "" {
		return &nibWorkPlane{client: newSofaNibClient(endpoint, cfg.NibToken)}, nil
	}
	var sidecarMgr *atomic.Pointer[daprhost.Manager]
	if len(sidecarMgrRef) > 0 {
		sidecarMgr = sidecarMgrRef[0]
	}
	return newEmbeddedNibWorkPlane(ctx, cfg, env, cpClientProvider, sidecarMgr)
}

func newEmbeddedNibWorkPlane(
	ctx context.Context,
	cfg devServerConfig,
	env *devEnvironment,
	cpClientProvider func() daprclient.Client,
	sidecarMgr *atomic.Pointer[daprhost.Manager],
) (*nibWorkPlane, error) {
	evacuations := newEmbeddedEvacuationTracker()
	nibSrv, dispatcher, err := newEmbeddedNibServer(ctx, cfg, env, cpClientProvider, evacuations, sidecarMgr)
	if err != nil {
		return nil, err
	}
	client := newSofaNibClient("http://"+nibSrv.PublicAddr(), cfg.APIToken)
	registration := newWorkerStartupSignal()
	worker, oneShot, err := newEmbeddedNibWorkerWithShutdownRoutes(
		cfg, env, cpClientProvider, registration,
		embeddedShutdownPublisher{server: nibSrv, clientProvider: cpClientProvider, tracker: evacuations}, client,
	)
	if err != nil {
		_ = nibSrv.Stop(context.Background())
		return nil, err
	}
	return &nibWorkPlane{
		server: nibSrv, dispatcher: dispatcher, worker: worker, oneShot: oneShot, client: client, registration: registration,
	}, nil
}

func newEmbeddedNibServer(
	ctx context.Context,
	cfg devServerConfig,
	env *devEnvironment,
	cpClientProvider func() daprclient.Client,
	evacuations *embeddedEvacuationTracker,
	sidecarMgr *atomic.Pointer[daprhost.Manager],
) (*nibserver.Server, *nibserver.Dispatcher, error) {
	clock := func() time.Time { return time.Now().UTC() }
	stateDir := strings.TrimSpace(cfg.StateDir)
	if env != nil && strings.TrimSpace(env.absStateDir) != "" {
		stateDir = env.absStateDir
	}
	decisionStore, err := openNibDecisionStore(stateDir, clock)
	if err != nil {
		return nil, nil, fmt.Errorf("initialize embedded nib decision store: %w", err)
	}
	eventJournal, err := nibserver.OpenEmbeddedEventJournal(stateDir, nibserver.EventJournalConfig{Clock: clock})
	if err != nil {
		return nil, nil, fmt.Errorf("initialize embedded nib event journal: %w", err)
	}
	dispatcher := &nibserver.Dispatcher{Interval: 200 * time.Millisecond, Clock: clock}
	var tasks nibserver.TaskClient = nibserver.DaprTaskClient{ClientProvider: cpClientProvider}
	if evacuations != nil {
		tasks = embeddedTrackedTaskClient{TaskClient: tasks, tracker: evacuations}
	}
	httpPortProvider := func() int {
		if sidecarMgr == nil {
			return 0
		}
		if mgr := sidecarMgr.Load(); mgr != nil {
			return mgr.HTTPPort()
		}
		return 0
	}
	apiTokenProvider := func() string {
		if sidecarMgr == nil {
			return ""
		}
		if mgr := sidecarMgr.Load(); mgr != nil {
			return mgr.DaprAPIToken()
		}
		return ""
	}
	nibSrv, err := nibserver.New(nibserver.Config{
		PublicAddr:        "127.0.0.1:0",
		APIToken:          cfg.APIToken,
		DevMode:           true,
		WorkerEventsTopic: brand.DefaultSofa().WorkerEventsTopic(),
		Tasks:             tasks,
		DepGate:           nibserver.DaprDepGateClient{ClientProvider: cpClientProvider},
		Registry:          nibserver.DaprRegistryClient{ClientProvider: cpClientProvider},
		Workers: nibserver.DaprWorkerInvoker{
			ClientProvider:   cpClientProvider,
			HTTPPortProvider: httpPortProvider,
			APITokenProvider: apiTokenProvider,
		},
		Dispatcher:   dispatcher,
		BlobStore:    env.blobStore,
		Decisions:    decisionStore,
		EventJournal: eventJournal,
		Clock:        clock,
	})
	if err != nil {
		_ = eventJournal.Close()
		return nil, nil, fmt.Errorf("create embedded nib server: %w", err)
	}
	if err := nibSrv.StartPublic(ctx); err != nil {
		_ = nibSrv.Stop(context.Background())
		return nil, nil, fmt.Errorf("start embedded nib server: %w", err)
	}
	return nibSrv, dispatcher, nil
}

// embeddedEvacuationSettleTimeout bounds how long delivery of worker.shutdown_completed waits for
// the coordinator's in-flight evacuation goroutines to pause their task actors.
const embeddedEvacuationSettleTimeout = 5 * time.Second

// embeddedEvacuationTracker sequences the embedded graceful-shutdown publisher with the
// in-process nib EvacuationCoordinator. Receipt of worker.shutdown_requested spawns per-task
// evacuation goroutines that first drive the worker pause handoff and then call Tasks.PauseTask.
// The worker's drained signal fires before that handoff response reaches the coordinator, so
// worker.shutdown_completed must not be delivered until those in-flight evacuations have invoked
// Tasks.PauseTask; otherwise the coordinator classifies the still-running task as skipped and
// clears its bookkeeping before the pause commits.
type embeddedEvacuationTracker struct {
	mu      sync.Mutex
	pending map[string]struct{}
	changed chan struct{}
}

func newEmbeddedEvacuationTracker() *embeddedEvacuationTracker {
	return &embeddedEvacuationTracker{
		pending: make(map[string]struct{}),
		changed: make(chan struct{}),
	}
}

func (t *embeddedEvacuationTracker) broadcastLocked() {
	close(t.changed)
	t.changed = make(chan struct{})
}

func (t *embeddedEvacuationTracker) expect(refs []registry.ShutdownTaskRef) {
	if t == nil || len(refs) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	changed := false
	for _, ref := range refs {
		taskID := strings.TrimSpace(ref.TaskID)
		if taskID == "" {
			continue
		}
		if _, ok := t.pending[taskID]; !ok {
			t.pending[taskID] = struct{}{}
			changed = true
		}
	}
	if changed {
		t.broadcastLocked()
	}
}

func (t *embeddedEvacuationTracker) forget(refs []registry.ShutdownTaskRef) {
	if t == nil || len(refs) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	changed := false
	for _, ref := range refs {
		taskID := strings.TrimSpace(ref.TaskID)
		if taskID == "" {
			continue
		}
		if _, ok := t.pending[taskID]; ok {
			delete(t.pending, taskID)
			changed = true
		}
	}
	if changed {
		t.broadcastLocked()
	}
}

func (t *embeddedEvacuationTracker) resolved(taskID string) {
	if t == nil {
		return
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.pending[taskID]; ok {
		delete(t.pending, taskID)
		t.broadcastLocked()
	}
}

func (t *embeddedEvacuationTracker) wait(ctx context.Context) error {
	if t == nil {
		return nil
	}
	for {
		t.mu.Lock()
		if len(t.pending) == 0 {
			t.mu.Unlock()
			return nil
		}
		changed := t.changed
		t.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// embeddedTrackedTaskClient marks a pending coordinator evacuation as settled once the
// coordinator's Tasks.PauseTask call has committed the paused task state.
type embeddedTrackedTaskClient struct {
	nibserver.TaskClient
	tracker *embeddedEvacuationTracker
}

var _ nibserver.TaskDepsClient = embeddedTrackedTaskClient{}

func (c embeddedTrackedTaskClient) PauseTask(ctx context.Context, req *tasktypes.PauseTaskReq) (*tasktypes.PauseTaskResp, error) {
	resp, err := c.TaskClient.PauseTask(ctx, req)
	if err == nil && req != nil {
		c.tracker.resolved(req.TaskID)
	}
	return resp, err
}

func (c embeddedTrackedTaskClient) DependenciesSatisfied(
	ctx context.Context,
	req *tasktypes.DependenciesSatisfiedReq,
) (*tasktypes.DependenciesSatisfiedResp, error) {
	deps, ok := c.TaskClient.(nibserver.TaskDepsClient)
	if !ok {
		return nil, errors.New("embedded nib: task client does not support dependency transitions")
	}
	return deps.DependenciesSatisfied(ctx, req)
}

func (c embeddedTrackedTaskClient) DependencyFailed(
	ctx context.Context,
	req *tasktypes.DependencyFailedReq,
) (*tasktypes.DependencyFailedResp, error) {
	deps, ok := c.TaskClient.(nibserver.TaskDepsClient)
	if !ok {
		return nil, errors.New("embedded nib: task client does not support dependency transitions")
	}
	return deps.DependencyFailed(ctx, req)
}

// embeddedShutdownPublisher delivers graceful-shutdown lifecycle events from the co-located
// embedded worker straight to the in-process nib server receiver. External --nib-endpoint
// deployments never construct an embedded worker, so they never install a local subscription or
// publisher; external nib owns worker shutdown end-to-end.
type embeddedShutdownPublisher struct {
	server         *nibserver.Server
	clientProvider func() daprclient.Client
	tracker        *embeddedEvacuationTracker
}

// PublishShutdownEvent implements nibworker.WorkerShutdownPublisher.
func (p embeddedShutdownPublisher) PublishShutdownEvent(ctx context.Context, event registry.WorkerShutdownEvent) error {
	if p.server == nil {
		return errors.New("embedded nib worker: shutdown receiver is not configured")
	}
	if event.Kind == registry.WorkerEventShutdownCompleted && p.tracker != nil {
		settleCtx, cancel := context.WithTimeout(ctx, embeddedEvacuationSettleTimeout)
		err := p.tracker.wait(settleCtx)
		cancel()
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if event.Kind == registry.WorkerEventShutdownRequested {
		p.tracker.expect(event.ActiveTasks)
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return err
	}
	retry, err := p.server.HandleWorkerShutdownEvent(ctx, raw)
	if event.Kind == registry.WorkerEventShutdownRequested && (err != nil || retry) {
		p.tracker.forget(event.ActiveTasks)
	}
	if err != nil {
		return err
	}
	if retry {
		return errors.New("embedded nib worker: shutdown receiver requested retry")
	}
	return nil
}

// embeddedWorkerDefaultConstructor captures the stock workerDaemonNew implementation at package
// initialization. Production embedded dev servers must attach the graceful-shutdown publisher
// while constructing their co-located worker, but startup tests replace workerDaemonNew to inspect
// resolved runtime options without a live Dapr sidecar. When the seam has been replaced, route
// construction through it so those tests still intercept before any Dapr binary resolution.
var embeddedWorkerDefaultConstructor = workerDaemonNew

func embeddedWorkerConstructorOverridden() bool {
	if workerDaemonNew == nil || embeddedWorkerDefaultConstructor == nil {
		return false
	}
	return reflect.ValueOf(workerDaemonNew).Pointer() != reflect.ValueOf(embeddedWorkerDefaultConstructor).Pointer()
}

func newEmbeddedNibWorkerWithRoutes(
	cfg devServerConfig,
	env *devEnvironment,
	cpClientProvider func() daprclient.Client,
	registration *workerStartupSignal,
	nibClients ...*nibclient.Client,
) (*nibworker.TaskWorker, *workerOneShotRoutes, error) {
	return newEmbeddedNibWorkerWithPublisher(cfg, env, cpClientProvider, registration, nil, nibClients...)
}

func newEmbeddedNibWorkerWithShutdownRoutes(
	cfg devServerConfig,
	env *devEnvironment,
	cpClientProvider func() daprclient.Client,
	registration *workerStartupSignal,
	publisher nibworker.WorkerShutdownPublisher,
	nibClients ...*nibclient.Client,
) (*nibworker.TaskWorker, *workerOneShotRoutes, error) {
	return newEmbeddedNibWorkerWithPublisher(cfg, env, cpClientProvider, registration, publisher, nibClients...)
}

func newEmbeddedNibWorkerWithPublisher(
	cfg devServerConfig,
	env *devEnvironment,
	cpClientProvider func() daprclient.Client,
	registration *workerStartupSignal,
	publisher nibworker.WorkerShutdownPublisher,
	nibClients ...*nibclient.Client,
) (*nibworker.TaskWorker, *workerOneShotRoutes, error) {
	sidecarEvents := runner.NewDaprSidecarEventSink(cpClientProvider, brand.DefaultSofa())
	executors, err := newEmbeddedSofaExecutors(
		cfg,
		env,
		sidecarEvents,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("build co-located nib executors: %w", err)
	}
	taskBlobStore := newEnvTaskBlobStoreResolverWithProvider(os.LookupEnv, cpClientProvider)
	if len(nibClients) > 0 && nibClients[0] != nil {
		taskBlobStore = newTaskBlobStoreResolverWithProvider(nibClients[0], cpClientProvider)
	}
	runtimeOpts := workerRuntimeOptions{
		AppID:                  brand.DefaultSofa().AppName + "-dev",
		DevMode:                true,
		AllowHostSandbox:       cfg.AllowHostSandbox,
		MaxConcurrency:         env.maxConc,
		Arch:                   env.platform.Key(),
		InitialTaints:          slices.Clone(cfg.InitialTaints),
		TotalMilliCPU:          cfg.TotalMilliCPU,
		AllocatableMilliCPU:    cfg.AllocatableMilliCPU,
		TotalMemoryBytes:       cfg.TotalMemoryBytes,
		AllocatableMemoryBytes: cfg.AllocatableMemoryBytes,
		Attributes:             cfg.Attributes,
		Devices:                cfg.Devices,
		DeviceProbe:            cfg.DeviceProbe,
		BlobStore:              env.blobStore,
		TaskBlobStore:          taskBlobStore,
		SandboxEngine:          env.eng,
		SidecarEventSink:       sidecarEvents,
		TempDir:                env.tempDir,
		PluginDir:              strings.TrimSpace(cfg.PluginDir),
		Executors:              executors,
		Registry: &observedWorkerRegistry{
			inner:  nibworker.DaprRegistryClient{ClientProvider: cpClientProvider},
			signal: registration,
		},
		Tasks: nibworker.DaprTaskClient{ClientProvider: cpClientProvider},
		SecretResolver: configBackedSecretResolver{
			clientProvider: cpClientProvider,
			lookupEnv:      os.LookupEnv,
			authorizer:     embeddedSecretAuthorizer(),
		},
		HostHelpers: defaultWorkerHostHelpers(),
	}
	var worker *nibworker.TaskWorker
	if publisher == nil || embeddedWorkerConstructorOverridden() {
		worker, err = workerDaemonNew(runtimeOpts)
	} else {
		worker, err = newEmbeddedTaskWorkerWithShutdownPublisher(runtimeOpts, publisher)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("create co-located nib worker: %w", err)
	}
	return worker, newWorkerOneShotRoutes(runtimeOpts, worker), nil
}

// newEmbeddedTaskWorkerWithShutdownPublisher mirrors newTaskWorkerFromRuntimeOptions while
// installing the graceful-shutdown publisher required for the co-located embedded worker.
func newEmbeddedTaskWorkerWithShutdownPublisher(
	opts workerRuntimeOptions,
	publisher nibworker.WorkerShutdownPublisher,
) (*nibworker.TaskWorker, error) {
	executors := opts.Executors
	if executors == nil {
		var err error
		executors, err = buildSofaRuntimeExecutors(
			opts.SandboxEngine,
			opts.PluginDir,
			opts.TempDir,
			opts.ToolCacheDir,
			opts.SidecarEventSink,
		)
		if err != nil {
			return nil, err
		}
	}
	processID := strings.TrimSpace(opts.ProcessID)
	if processID == "" {
		processID = uuid.NewString()
	}
	appID := strings.TrimSpace(opts.AppID)
	if appID == "" {
		appID = brand.DefaultSofa().AppName + "-worker-" + processID
	}
	taskBlobStore := opts.TaskBlobStore
	if taskBlobStore == nil {
		taskBlobStore = newEnvTaskBlobStoreResolver(os.LookupEnv)
	}
	workerOpts := nibworker.Options{
		ProcessID: processID,
		AppID:     appID,
		Executors: executors,
		Capacity: nibworker.Capacity{
			MaxConcurrency:         opts.MaxConcurrency,
			Arch:                   opts.Arch,
			TotalMilliCPU:          opts.TotalMilliCPU,
			AllocatableMilliCPU:    opts.AllocatableMilliCPU,
			TotalMemoryBytes:       opts.TotalMemoryBytes,
			AllocatableMemoryBytes: opts.AllocatableMemoryBytes,
			Attributes:             opts.Attributes,
			Devices:                opts.Devices,
			AllowHostSandbox:       opts.AllowHostSandbox,
		},
		Taints:                       slices.Clone(opts.InitialTaints),
		Registry:                     opts.Registry,
		Tasks:                        opts.Tasks,
		BlobStore:                    opts.BlobStore,
		SecretResolver:               opts.SecretResolver,
		HostHelpers:                  opts.HostHelpers,
		DeviceProbe:                  opts.DeviceProbe,
		DeviceHealthInterval:         opts.DeviceHealthInterval,
		Warnf:                        opts.Warnf,
		ShutdownPublisher:            publisher,
		EmergencyWorkloadCleanupPlan: newEmergencyWorkloadCleanupPlan(executors, opts.SandboxEngine),
	}
	runner.ApplySofaWorkerOptions(&workerOpts, taskBlobStore)
	worker, err := nibworker.NewTaskWorker(workerOpts)
	if err != nil {
		return nil, err
	}
	resolvedOpts := opts
	resolvedOpts.TaskBlobStore = taskBlobStore
	RegisterCanonicalWorkerRoutes(worker, resolvedOpts)
	return worker, nil
}

func newEmbeddedSofaExecutors(
	cfg devServerConfig,
	env *devEnvironment,
	eventSinks ...runner.SidecarEventSink,
) (*nibexecutor.BuiltinExecutor, error) {
	registry := nibexecutor.NewBuiltinExecutor()
	workerExecutor := newEmbeddedSofaWorkerExecutor(cfg, env, eventSinks...)
	var worker nibexecutor.TaskExecutor = workerExecutor
	tempRoot := ""
	if env != nil {
		tempRoot = strings.TrimSpace(env.tempDir)
	}
	if tempRoot != "" {
		worker = &embeddedTempRootExecutor{inner: workerExecutor, tempRoot: tempRoot}
	}
	if err := registry.Register(runner.SofaWorkerExecutorName, worker); err != nil {
		return nil, err
	}
	mergeExecutor := &runner.SofaMergeTaskExecutor{}
	if env != nil {
		mergeExecutor.SandboxEngine = env.eng
	}
	if err := registry.Register(runner.SofaMergeExecutorName, mergeExecutor); err != nil {
		return nil, err
	}
	return registry, nil
}

func newEmbeddedSofaWorkerExecutor(
	cfg devServerConfig,
	env *devEnvironment,
	eventSinks ...runner.SidecarEventSink,
) *runner.SofaWorkerExecutor {
	workerExecutor := &runner.SofaWorkerExecutor{}
	if len(eventSinks) > 0 && eventSinks[0] != nil {
		workerExecutor.SidecarEventSink = eventSinks[0]
	}
	if env != nil {
		workerExecutor.SandboxEngine = env.eng
	}
	if pluginDir := strings.TrimSpace(cfg.PluginDir); pluginDir != "" {
		workerExecutor.LookupEnv = func(name string) (string, bool) {
			if name == "SOFA_PLUGIN_DIR" {
				return pluginDir, true
			}
			return "", false
		}
	}
	workerExecutor.SidecarOpener = newSofaSidecarOpener(workerExecutor.SessionLauncher)
	return workerExecutor
}

type embeddedTempRootExecutor struct {
	inner    nibexecutor.TaskExecutor
	tempRoot string
}

var (
	_ nibexecutor.InteractiveExecutor = (*embeddedTempRootExecutor)(nil)
	_ nibexecutor.EmergencyCleaner    = (*embeddedTempRootExecutor)(nil)
)

func (e *embeddedTempRootExecutor) Execute(
	ctx context.Context,
	task nibexecutor.AssignedTask,
	rt nibexecutor.Runtime,
) (nibexecutor.Outcome, error) {
	if e == nil || e.inner == nil {
		return nibexecutor.Outcome{}, errors.New("embedded sofa worker executor is not configured")
	}
	root := strings.TrimSpace(e.tempRoot)
	if root == "" {
		return e.inner.Execute(ctx, task, rt)
	}
	payload, err := runner.DecodeSofaWorkerTaskPayload(task.Spec.Payload)
	if err != nil {
		return e.inner.Execute(ctx, task, rt)
	}
	if strings.TrimSpace(payload.TempRoot) != "" {
		return e.inner.Execute(ctx, task, rt)
	}
	payload.TempRoot = root
	encoded, err := runner.EncodeSofaWorkerTaskPayload(payload)
	if err != nil {
		return nibexecutor.Outcome{}, fmt.Errorf("encode embedded sofa worker payload: %w", err)
	}
	task.Spec.Payload = encoded
	return e.inner.Execute(ctx, task, rt)
}

// Interact forwards the generic side-channel SPI to the wrapped sofa worker executor.
func (e *embeddedTempRootExecutor) Interact(
	ctx context.Context,
	req nibexecutor.InteractRequest,
	emit func(nibexecutor.InteractEvent) error,
) error {
	if e == nil || e.inner == nil {
		return errors.New("embedded sofa worker executor is not configured")
	}
	interactive, ok := e.inner.(nibexecutor.InteractiveExecutor)
	if !ok {
		return nibexecutor.ErrUnsupportedCapability
	}
	return interactive.Interact(ctx, req, emit)
}

// EmergencyCleanup forwards E-Stop cleanup to the wrapped executor when it implements the cleaner.
func (e *embeddedTempRootExecutor) EmergencyCleanup(ctx context.Context) int {
	if e == nil || e.inner == nil {
		return 0
	}
	cleaner, ok := e.inner.(nibexecutor.EmergencyCleaner)
	if !ok {
		return 0
	}
	return cleaner.EmergencyCleanup(ctx)
}

// PlanSidecarEmergencyCleanup forwards the generation-safe in-flight sidecar snapshot planner.
func (e *embeddedTempRootExecutor) PlanSidecarEmergencyCleanup() func(context.Context) int {
	if e == nil || e.inner == nil {
		return nil
	}
	planner, ok := e.inner.(interface {
		PlanSidecarEmergencyCleanup() func(context.Context) int
	})
	if !ok {
		return nil
	}
	return planner.PlanSidecarEmergencyCleanup()
}

type workerStartupSignal struct {
	once       sync.Once
	registered chan struct{}
}

func newWorkerStartupSignal() *workerStartupSignal {
	return &workerStartupSignal{registered: make(chan struct{})}
}

func (s *workerStartupSignal) markRegistered() {
	if s == nil {
		return
	}
	s.once.Do(func() { close(s.registered) })
}

type observedWorkerRegistry struct {
	inner  nibworker.RegistryClient
	signal *workerStartupSignal
}

func (r *observedWorkerRegistry) RegisterProcess(
	ctx context.Context,
	req *registry.RegisterProcessReq,
) (*registry.RegisterProcessResp, error) {
	resp, err := r.inner.RegisterProcess(ctx, req)
	if err == nil {
		r.signal.markRegistered()
	}
	return resp, err
}

func (r *observedWorkerRegistry) Heartbeat(ctx context.Context, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return r.inner.Heartbeat(ctx, req)
}

func (r *observedWorkerRegistry) ReportSuspect(ctx context.Context, req *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return r.inner.ReportSuspect(ctx, req)
}

// configBackedSecretResolver resolves task SecretRefs from the control-plane
// ConfigActor so that secrets set with `sofa secret set` are available to the
// co-located embedded worker in --dev mode without process-environment setup.
type configBackedSecretResolver struct {
	clientProvider func() daprclient.Client
	lookupEnv      secrets.LookupFunc
	authorizer     secrets.Authorizer
}

const embeddedSecretOwnerNamespace = "sofa"

func embeddedSecretAuthorizer() secrets.Authorizer {
	return secrets.NewNamespacePolicy(secrets.PolicyConfig{
		AllowedNamespaces: []string{embeddedSecretOwnerNamespace},
	})
}

func (r configBackedSecretResolver) Resolve(
	ctx context.Context,
	owner model.OwnerRef,
	refs []model.SecretRef,
) (*secrets.ResolvedSecrets, error) {
	if len(refs) == 0 {
		return secrets.NewEmpty(), nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateEmbeddedSecretRefs(owner, refs); err != nil {
		return nil, err
	}
	namespace, err := r.resolveRunNamespace(ctx, owner)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(refs))
	for _, ref := range refs {
		keys = append(keys, ref.Source)
	}
	values, err := r.resolveConfigValues(ctx, owner.ID, namespace, keys)
	if err != nil {
		return nil, err
	}
	hostAuthorizer := r.authorizer
	if hostAuthorizer == nil {
		hostAuthorizer = embeddedSecretAuthorizer()
	}
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if value, ok := values[key]; ok {
				return value, true
			}
			if r.lookupEnv != nil {
				return r.lookupEnv(key)
			}
			return "", false
		},
		Authorizer: embeddedConfigAwareAuthorizer{configValues: values, host: hostAuthorizer},
	})
	return resolver.Resolve(ctx, owner, refs)
}

type embeddedConfigAwareAuthorizer struct {
	configValues map[string]string
	host         secrets.Authorizer
}

func (a embeddedConfigAwareAuthorizer) Authorize(owner model.OwnerRef, ref model.SecretRef) error {
	if _, ok := a.configValues[ref.Source]; ok {
		return nil
	}
	return a.host.Authorize(owner, ref)
}

func validateEmbeddedSecretRefs(owner model.OwnerRef, refs []model.SecretRef) error {
	if err := owner.Validate(); err != nil {
		return &secrets.ResolveError{Code: secrets.CodeInvalidOwner, Reason: err.Error()}
	}
	if owner.Namespace != embeddedSecretOwnerNamespace {
		return &secrets.ResolveError{Code: secrets.CodeOwnerUnauthorized, Reason: "owner namespace is not allowed"}
	}
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		if err := validateEmbeddedSecretRef(ref); err != nil {
			return err
		}
		if _, duplicate := seen[ref.Name]; duplicate {
			return &secrets.ResolveError{Code: secrets.CodeInvalidRef, Reason: "duplicate secret ref name"}
		}
		seen[ref.Name] = struct{}{}
	}
	return nil
}

func validateEmbeddedSecretRef(ref model.SecretRef) error {
	if strings.TrimSpace(ref.Scope) == "" {
		return &secrets.ResolveError{Code: secrets.CodeInvalidRef, Reason: "secret ref scope is required"}
	}
	if !secrets.IsKnownScope(ref.Scope) {
		return &secrets.ResolveError{Code: secrets.CodeScopeUnauthorized, Reason: "secret scope is not allowed"}
	}
	if err := ref.Validate(); err != nil {
		return &secrets.ResolveError{Code: secrets.CodeInvalidRef, Reason: err.Error()}
	}
	return nil
}

func (r configBackedSecretResolver) resolveRunNamespace(ctx context.Context, owner model.OwnerRef) (string, error) {
	client, err := r.resolveDaprClient()
	if err != nil {
		return "", err
	}
	runClient, err := run.NewDaprRunClient(owner.ID, client)
	if err != nil {
		return "", &secrets.ResolveError{Code: secrets.CodeResolutionFailed, Reason: "trusted run metadata is unavailable"}
	}
	state, err := runClient.GetRunState(ctx, &run.GetRunStateReq{})
	if err != nil || state == nil {
		return "", &secrets.ResolveError{Code: secrets.CodeResolutionFailed, Reason: "trusted run metadata is unavailable"}
	}
	return strings.TrimSpace(state.Namespace), nil
}

func (r configBackedSecretResolver) resolveConfigValues(
	ctx context.Context,
	runID string,
	namespace string,
	keys []string,
) (map[string]string, error) {
	client, err := r.resolveDaprClient()
	if err != nil {
		return nil, err
	}
	resp, err := actorcfg.NewClientStub(client).ResolveForNode(ctx, &actorcfg.ResolveForNodeReq{
		RunID:     runID,
		Namespace: namespace,
		Keys:      keys,
	})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, &secrets.ResolveError{
			Code:   secrets.CodeResolutionFailed,
			Reason: "config resolver returned no response",
		}
	}
	return resp.Values, nil
}

func (r configBackedSecretResolver) resolveDaprClient() (daprclient.Client, error) {
	if r.clientProvider == nil {
		return nil, &secrets.ResolveError{
			Code:   secrets.CodeResolutionFailed,
			Reason: "dapr client provider is not configured",
		}
	}
	client := r.clientProvider()
	if client == nil {
		return nil, &secrets.ResolveError{
			Code:   secrets.CodeResolutionFailed,
			Reason: "dapr client is unavailable",
		}
	}
	return client, nil
}

func (p *nibWorkPlane) start(ctx context.Context) error {
	if p == nil || p.worker == nil || p.dispatcher == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if p.registration == nil {
		return errors.New("embedded nib worker registration signal is not configured")
	}
	// The co-located worker and dispatcher lifetimes are decoupled from the command context so
	// graceful shutdown can drain active tasks before teardown cancels them.
	workerCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan error, 1)
	p.workerCancel = cancel
	p.workerDone = done
	go func() { done <- p.worker.Start(workerCtx) }()

	select {
	case <-p.registration.registered:
		select {
		case err := <-done:
			cancel()
			return workerStartupError(err)
		default:
		}
		go p.dispatcher.Run(workerCtx)
		return nil
	case err := <-done:
		cancel()
		return workerStartupError(err)
	case <-ctx.Done():
		cancel()
		return ctx.Err()
	}
}

func workerStartupError(err error) error {
	if err == nil {
		err = errors.New("co-located nib worker exited before registration completed")
	}
	return fmt.Errorf("register co-located nib worker: %w", err)
}

func (p *nibWorkPlane) gracefulDrain(ctx context.Context) error {
	if p == nil || p.worker == nil || p.server == nil {
		return nil
	}
	return p.worker.BeginGracefulShutdown(ctx)
}

func (p *nibWorkPlane) stop(ctx context.Context) error {
	if p == nil {
		return nil
	}
	if p.workerCancel != nil {
		p.workerCancel()
	}
	if p.worker != nil {
		p.worker.Stop()
	}
	if p.server != nil {
		return p.server.Stop(ctx)
	}
	return nil
}

func mountNibWorkerHandlers(srv *server.Server, w *nibworker.TaskWorker, oneShot ...*workerOneShotRoutes) error {
	if srv == nil || w == nil {
		return nil
	}
	mux, ok := srv.InternalHandler().(*chi.Mux)
	if !ok {
		return errors.New("internal server handler is not a chi mux")
	}
	handler := w.Mux()
	for _, route := range []string{
		"/ping", "/start_task", "/abort_task", "/pause_task", "/emergency_stop",
		"/interact_task",
	} {
		mux.Handle(route, handler)
	}
	for _, routes := range oneShot {
		routes.register(mux)
	}
	return nil
}

func newDevServer(
	cfg devServerConfig,
	opts Options,
	env *devEnvironment,
	cpClientProvider func() daprclient.Client,
	adapter *daprControlPlaneAdapter,
	gitAdapter *git.CLIAdapter,
	relayBus *relay.DaprRelayBus,
	sidecarMgr *atomic.Pointer[daprhost.Manager],
	wiring controlPlaneWiring,
	plane *nibWorkPlane,
) (*server.Server, error) {
	var nibControlClient server.NibClient
	if plane.client != nil {
		nibControlClient = plane.client
	}
	terminalNotifier, readinessNotifier := nibPlaneNotifiers(plane)
	journalNotifier := nibPlaneJournalNotifier(plane)
	srv, err := server.New(server.Config{
		PublicAddr:               cfg.PublicAddr,
		InternalAddr:             cfg.InternalAddr,
		APIToken:                 cfg.APIToken,
		DevMode:                  true,
		AllowHostSandbox:         cfg.AllowHostSandbox,
		MCPMaxLineageDepth:       cfg.MCPMaxLineageDepth,
		MCPMaxActiveRuns:         cfg.MCPMaxActiveRuns,
		MCPAllowInsecureWebhooks: cfg.MCPAllowInsecureWebhooks,
		MCPBlockedLocalPorts:     localBlockedWebhookPorts(sidecarMgr, nil),
		Backend:                  server.NewCachingBackend(server.NewDaprBackend(cpClientProvider), server.StateCacheOptions{}),
		MCPJournal:               mcpjournal.NewDaprClient(cpClientProvider),
		RelayBus:                 relayBus,
		Workers:                  configuredWorkerLister(plane.client, adapter),
		NibClient:                nibControlClient,
		WorkerShutdownHandler:    embeddedWorkerShutdownHandler(plane),
		BlobStore:                env.blobStore,
		BranchAnchorer:           gitAdapter,
		UIHandler:                resolveUIHandler(opts.UIHandler),
		RunDefaults: server.RunStartDefaults{
			RequiredArch:          env.platform.Key(),
			TargetPlatform:        &env.platform,
			StallTimeout:          cfg.StallTimeout,
			WatchdogCheckInterval: server.DefaultWatchdogCheckInterval,
		},
		RegisterInternal: func(svc common.Service) error {
			registerControlPlaneActors(svc, controlPlaneActorOptions{
				clientProvider:    cpClientProvider,
				blobStore:         env.blobStore,
				bundleCacheRoot:   filepath.Join(env.absStateDir, "bundle-cache"),
				schedulerAlg:      cfg.SchedulerAlg,
				gitAdapter:        gitAdapter,
				wiring:            wiring,
				nibClient:         plane.client,
				embeddedNib:       plane.worker != nil,
				pinStore:          env.pinStore,
				terminalNotifier:  terminalNotifier,
				readinessNotifier: readinessNotifier,
				journalNotifier:   journalNotifier,
			})
			return nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create server: %w", err)
	}
	if err := wireEmbeddedWorkerJournalIngestion(srv, plane); err != nil {
		return nil, err
	}
	wireQCVerdictIngestion(srv)
	if err := mountNibWorkerHandlers(srv, plane.worker, plane.oneShot); err != nil {
		return nil, err
	}
	return srv, nil
}

// wireQCVerdictIngestion forwards qc_verdict_summary node log frames from the WebSocket hub to
// the SEP-3415 event journal asynchronously.
func wireQCVerdictIngestion(srv *server.Server) {
	if srv == nil {
		return
	}
	ingestor := srv.MCPEventIngestor()
	if ingestor == nil {
		return
	}
	srv.Hub().SetOnQCVerdict(func(ctx context.Context, ev mcpserver.QCVerdictEventInput) {
		_ = ingestor.RecordQCVerdict(ctx, ev)
	})
}

func wireEmbeddedWorkerJournalIngestion(srv *server.Server, plane *nibWorkPlane) error {
	if srv == nil || plane == nil || plane.server == nil {
		return nil
	}
	svc := srv.InternalService()
	if svc == nil {
		return errors.New("embedded nib worker journal: internal service is not initialized")
	}
	topic := brand.DefaultSofa().WorkerEventsTopic()
	sub, ingest := plane.server.WorkerLifecycleSubscription(topic, nibserver.EmbeddedWorkerJournalRoute)
	return svc.AddTopicEventHandler(sub, func(ctx context.Context, event *common.TopicEvent) (bool, error) {
		retry, err := ingest(ctx, event)
		if err != nil {
			return retry, err
		}
		if event == nil {
			return false, nil
		}
		return false, srv.HandlePubSubEvent(ctx, topic, event.RawData)
	})
}

func newDevDaprHost(absStateDir string, srv *server.Server) (*daprhost.Manager, error) {
	_, portStr, err := net.SplitHostPort(srv.InternalAddr())
	if err != nil {
		return nil, fmt.Errorf("parse internal callback address %q: %w", srv.InternalAddr(), err)
	}
	internalPort, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, fmt.Errorf("parse internal callback port %q: %w", portStr, err)
	}
	mgr, err := daprhost.NewManager(daprhost.Options{
		StateDir:             filepath.Join(absStateDir, "dapr"),
		AppID:                brand.DefaultSofa().AppName + "-dev",
		AppPort:              internalPort,
		NameResolutionDBPath: filepath.Join(absStateDir, "nameresolution.db"),
	})
	if err != nil {
		return nil, fmt.Errorf("create daprhost manager: %w", err)
	}
	return mgr, nil
}

func startDevControlPlane(
	ctx context.Context,
	cmd *cobra.Command,
	srv *server.Server,
	mgr *daprhost.Manager,
	plane *nibWorkPlane,
	cpClientRef *atomic.Pointer[daprclient.Client],
) (restoreEnv func(), err error) {
	if err := srv.StartInternal(ctx); err != nil {
		return nil, fmt.Errorf("start internal server: %w", err)
	}
	started := devStartupState{srv: true}
	cpClient, err := mgr.Start(ctx)
	if err != nil {
		started.cleanup(srv, mgr, plane, nil)
		return nil, fmt.Errorf("start daprhost: %w", err)
	}
	cpClientRef.Store(&cpClient)
	restoreEnv = setProcessEnv(map[string]string{
		"DAPR_GRPC_PORT": strconv.Itoa(mgr.GRPCPort()),
		"DAPR_API_TOKEN": mgr.DaprAPIToken(),
	})
	started.mgr = true
	started.plane = true
	if err := plane.start(ctx); err != nil {
		started.cleanup(srv, mgr, plane, restoreEnv)
		return nil, err
	}
	recoverActiveRuns(ctx, cmd, cpClient)
	if err := srv.StartPublic(ctx); err != nil {
		started.cleanup(srv, mgr, plane, restoreEnv)
		return nil, fmt.Errorf("start public server: %w", err)
	}
	return restoreEnv, nil
}

type devStartupState struct {
	srv   bool
	mgr   bool
	plane bool
}

func (s devStartupState) cleanup(srv *server.Server, mgr *daprhost.Manager, plane *nibWorkPlane, restore func()) {
	// Startup-failure cleanup must be unbounded, mirroring the deferred stop calls of the
	// pre-refactor error paths so a wedged stop is never truncated.
	shutCtx := context.Background()
	if s.plane {
		_ = plane.stop(shutCtx)
	}
	if restore != nil {
		restore()
	}
	if s.mgr {
		_ = mgr.Stop(shutCtx)
	}
	if s.srv {
		_ = srv.Stop(shutCtx)
	}
}

func recoverActiveRuns(ctx context.Context, cmd *cobra.Command, client daprclient.Client) {
	recCtx, recCancel := context.WithTimeout(ctx, 15*time.Second)
	_, recErr := run.NewOperatorClientStub(client).RecoverActiveRuns(recCtx, &run.RecoverActiveRunsReq{Reason: "server-startup"})
	recCancel()
	if recErr != nil && cmd.ErrOrStderr() != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: RecoverActiveRuns on startup failed: %v\n", recErr)
	}
}

func shutdownDevServerWithDrain(
	srv *server.Server,
	plane *nibWorkPlane,
	taskDispatcher *drainableTaskDispatcher,
	probeDispatcher *daprProbeDispatcher,
	relayBus *relay.DaprRelayBus,
	mgr *daprhost.Manager,
	drain bool,
) error {
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutCancel()
	var shutErrs []error
	// Stage 1: close the public port first so no new request observes a half-torn control plane.
	shutErrs = appendIfErr(shutErrs, srv.StopPublic(shutCtx))
	// Stage 2a: on normal shutdown, run the graceful-shutdown protocol while the worker,
	// dispatcher, embedded nib server, Dapr host, and internal callbacks are all still alive.
	if drain {
		shutErrs = appendIfErr(shutErrs, plane.gracefulDrain(shutCtx))
	}
	// Stage 2: stop the co-located nib worker/server so no new node work starts.
	shutErrs = appendIfErr(shutErrs, plane.stop(shutCtx))
	// Stage 3: drain detached work and the relay bus before the actor host goes away.
	shutErrs = appendIfErr(shutErrs, taskDispatcher.Shutdown(shutCtx))
	shutErrs = appendIfErr(shutErrs, probeDispatcher.Shutdown(shutCtx))
	shutErrs = appendIfErr(shutErrs, shutdownWebhookDispatcher(shutCtx, srv))
	relayBus.Shutdown()
	// Stage 4: stop the internal Dapr callback service and the HTTP control plane.
	shutErrs = appendIfErr(shutErrs, srv.Stop(shutCtx))
	// Stage 5: stop the embedded Dapr sidecar manager last.
	shutErrs = appendIfErr(shutErrs, mgr.Stop(shutCtx))
	return errors.Join(shutErrs...)
}

type distributedServerConfig struct {
	// AllowHostSandbox is the resolved control-plane policy for `runtime = "host"` sandboxes.
	AllowHostSandbox bool
	// MCPMaxLineageDepth and MCPMaxActiveRuns are the opt-in MCP runaway fuses (0 = disabled).
	MCPMaxLineageDepth int
	MCPMaxActiveRuns   int
	// MCPAllowInsecureWebhooks permits plaintext http:// SEP-3415 webhook callback URLs.
	MCPAllowInsecureWebhooks bool

	PublicAddr     string
	InternalAddr   string
	APIToken       string
	AppAPIToken    string
	NibEndpoint    string
	NibToken       string
	DaprGRPCPort   string
	DaprAPIToken   string
	StateDir       string
	PluginDir      string
	RuntimeBin     string
	StallTimeout   time.Duration
	BlobFlags      blobStoreFlags
	BlobGCInterval time.Duration
	BlobGCPrefix   string
	SchedulerAlg   string
	StoreBackend   string
	PostgresDSN    string
	PostgresSchema string
}

type distributedEnvironment struct {
	blobStore       blob.Store
	pinStore        artifact.PinStore
	artifactPinner  run.RunArtifactPinner
	bundleCacheRoot string
	runtimeBin      string
	eng             sandboxruntime.Engine
	platform        harnessinstaller.Platform
	postgres        *distributedPostgresResources
}

func runDistributedServer(ctx context.Context, cmd *cobra.Command, opts Options, cfg distributedServerConfig) error {
	env, err := prepareDistributedEnvironment(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = env.Close() }()
	stopBlobGC, err := startDistributedBlobGCFn(ctx, env.blobStore, env.pinStore, cfg.BlobGCInterval, cfg.BlobGCPrefix, cmd)
	if err != nil {
		return fmt.Errorf("initialize blob garbage collector: %w", err)
	}
	defer stopBlobGC()
	// dapr/go-sdk's actor container activation calls the parameterless dapr.NewClient(), which only
	// reads the process environment, so the resolved sidecar endpoint and token must be exported
	// before the internal callback service starts.
	restoreDaprEnv := setProcessEnv(daprProcessEnvOverrides(cfg.DaprGRPCPort, cfg.DaprAPIToken))
	defer restoreDaprEnv()
	daprClient, err := connectExternalDaprClient(cfg.DaprGRPCPort)
	if err != nil {
		return fmt.Errorf("connect external Dapr sidecar: %w", err)
	}
	defer daprClient.Close()
	cpClientProvider := newWorkerCPClientProvider(&daprClient)
	var nibClient *nibclient.Client
	if endpoint := strings.TrimSpace(cfg.NibEndpoint); endpoint != "" {
		nibClient = newSofaNibClient(endpoint, cfg.NibToken)
	}

	gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: lookupEnvFunc(opts)})
	relayBus, taskDispatcher, probeDispatcher, err := newControlPlaneWiring(cpClientProvider, gitAdapter)
	if err != nil {
		return err
	}
	wiring := controlPlaneWiring{
		relayPublisher:  relayBus,
		taskDispatcher:  taskDispatcher,
		probeDispatcher: probeDispatcher.dispatch,
		artifactPinner:  env.artifactPinner,
	}
	srv, err := newDistributedServer(cfg, opts, env, cpClientProvider, gitAdapter, relayBus, wiring, nibClient)
	if err != nil {
		return err
	}
	if err := startDistributedControlPlane(ctx, cmd, srv, daprClient); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "sofa server listening on http://%s\n", srv.PublicAddr())
	<-ctx.Done()
	return shutdownDistributedServer(srv, taskDispatcher, probeDispatcher, relayBus)
}

func prepareDistributedEnvironment(ctx context.Context, cfg distributedServerConfig) (*distributedEnvironment, error) {
	defaultBlobDir := ""
	bundleCacheRoot := ""
	tlsTempRoot := os.TempDir()
	if strings.TrimSpace(cfg.StateDir) != "" {
		absState, err := filepath.Abs(cfg.StateDir)
		if err != nil {
			return nil, fmt.Errorf("resolve state-dir: %w", err)
		}
		if err := os.MkdirAll(absState, 0o700); err != nil {
			return nil, fmt.Errorf("create state-dir %q: %w", absState, err)
		}
		defaultBlobDir = filepath.Join(absState, "blobs")
		bundleCacheRoot = filepath.Join(absState, "bundle-cache")
		tlsTempRoot = DevWorkerTempDir(absState, "")
	}
	blobStore, err := openBlobStore(ctx, cfg.BlobFlags, defaultBlobDir)
	if err != nil {
		return nil, fmt.Errorf("initialize BlobStore: %w", err)
	}
	runtimeBin := strings.TrimSpace(cfg.RuntimeBin)
	eng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{
		RuntimeBin:  runtimeBin,
		TLSTempRoot: tlsTempRoot,
	})
	var (
		pinStore artifact.PinStore
		postgres *distributedPostgresResources
	)
	if strings.ToLower(strings.TrimSpace(cfg.StoreBackend)) == serverStoreBackendPostgres {
		pool, pgPinStore, pgErr := openDistributedPostgresFn(ctx, serverPostgresConfig{
			StoreBackend: serverStoreBackendPostgres,
			DSN:          cfg.PostgresDSN,
			Schema:       cfg.PostgresSchema,
		})
		if pgErr != nil {
			return nil, pgErr
		}
		pinStore = pgPinStore
		postgres = &distributedPostgresResources{pool: pool, pinStore: pgPinStore}
	} else {
		pinStore, err = openArtifactPinStore(cfg.StateDir)
		if err != nil {
			return nil, fmt.Errorf("initialize artifact pin store: %w", err)
		}
	}
	artifactPinner, err := openRunArtifactPinner(cfg.StateDir, pinStore)
	if err != nil {
		if postgres != nil {
			_ = postgres.close()
		}
		return nil, fmt.Errorf("initialize artifact pinner: %w", err)
	}
	return &distributedEnvironment{
		blobStore:       blobStore,
		pinStore:        pinStore,
		artifactPinner:  artifactPinner,
		bundleCacheRoot: bundleCacheRoot,
		runtimeBin:      runtimeBin,
		eng:             eng,
		platform:        detectTargetPlatformBestEffort(ctx, eng),
		postgres:        postgres,
	}, nil
}

func newDistributedServer(
	cfg distributedServerConfig,
	opts Options,
	env *distributedEnvironment,
	cpClientProvider func() daprclient.Client,
	gitAdapter *git.CLIAdapter,
	relayBus *relay.DaprRelayBus,
	wiring controlPlaneWiring,
	nibClient *nibclient.Client,
) (*server.Server, error) {
	var nibControlClient server.NibClient
	if nibClient != nil {
		nibControlClient = nibClient
	}
	legacyWorkers := &daprControlPlaneAdapter{provider: cpClientProvider}
	srv, err := server.New(server.Config{
		PublicAddr:               cfg.PublicAddr,
		InternalAddr:             cfg.InternalAddr,
		APIToken:                 cfg.APIToken,
		AppAPIToken:              cfg.AppAPIToken,
		DevMode:                  false,
		AllowHostSandbox:         cfg.AllowHostSandbox,
		MCPMaxLineageDepth:       cfg.MCPMaxLineageDepth,
		MCPMaxActiveRuns:         cfg.MCPMaxActiveRuns,
		MCPAllowInsecureWebhooks: cfg.MCPAllowInsecureWebhooks,
		MCPBlockedLocalPorts:     localBlockedWebhookPorts(nil, nil),
		Backend:                  server.NewCachingBackend(server.NewDaprBackend(cpClientProvider), server.StateCacheOptions{}),
		MCPJournal:               mcpjournal.NewDaprClient(cpClientProvider),
		RelayBus:                 relayBus,
		Workers:                  configuredWorkerLister(nibClient, legacyWorkers),
		NibClient:                nibControlClient,
		BlobStore:                env.blobStore,
		BranchAnchorer:           gitAdapter,
		UIHandler:                resolveUIHandler(opts.UIHandler),
		RunDefaults: server.RunStartDefaults{
			RequiredArch:          env.platform.Key(),
			TargetPlatform:        &env.platform,
			StallTimeout:          cfg.StallTimeout,
			WatchdogCheckInterval: server.DefaultWatchdogCheckInterval,
		},
		RegisterInternal: func(svc common.Service) error {
			registerControlPlaneActors(svc, controlPlaneActorOptions{
				clientProvider:  cpClientProvider,
				blobStore:       env.blobStore,
				bundleCacheRoot: env.bundleCacheRoot,
				schedulerAlg:    cfg.SchedulerAlg,
				gitAdapter:      gitAdapter,
				wiring:          wiring,
				nibClient:       nibClient,
				embeddedNib:     strings.TrimSpace(cfg.NibEndpoint) == "",
				pinStore:        env.pinStore,
			})
			return nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create server: %w", err)
	}
	wireQCVerdictIngestion(srv)
	return srv, nil
}

func startDistributedControlPlane(ctx context.Context, cmd *cobra.Command, srv *server.Server, daprClient daprclient.Client) error {
	if err := srv.StartInternal(ctx); err != nil {
		return fmt.Errorf("start internal server: %w", err)
	}
	stopInternal := func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer shutCancel()
		_ = srv.Stop(shutCtx)
	}
	recoverActiveRuns(ctx, cmd, daprClient)
	if err := srv.StartPublic(ctx); err != nil {
		stopInternal()
		return fmt.Errorf("start public server: %w", err)
	}
	return nil
}

func shutdownDistributedServer(
	srv *server.Server,
	taskDispatcher *drainableTaskDispatcher,
	probeDispatcher *daprProbeDispatcher,
	relayBus *relay.DaprRelayBus,
) error {
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutCancel()
	var shutErrs []error
	// Stage 1: stop accepting public traffic before tearing anything down.
	shutErrs = appendIfErr(shutErrs, srv.StopPublic(shutCtx))
	// Stage 3: drain detached task/probe work and the relay bus while actors are still reachable.
	shutErrs = appendIfErr(shutErrs, taskDispatcher.Shutdown(shutCtx))
	shutErrs = appendIfErr(shutErrs, probeDispatcher.Shutdown(shutCtx))
	shutErrs = appendIfErr(shutErrs, shutdownWebhookDispatcher(shutCtx, srv))
	relayBus.Shutdown()
	// Stage 4: stop the internal Dapr callback service and the HTTP control plane.
	shutErrs = appendIfErr(shutErrs, srv.Stop(shutCtx))
	return errors.Join(shutErrs...)
}

// appendIfErr keeps shutdown errors ordered while ignoring nil stages.
// localBlockedWebhookPorts returns the live blocked-port policy for the SEP-3415 webhook dialer.
// The embedded daprd ports only exist after mgr.Start, so a nil-safe closure reads them at dial
// time instead of snapshotting zero ports before startup.
func localBlockedWebhookPorts(mgrRef *atomic.Pointer[daprhost.Manager], extra []int) func() []int {
	return func() []int {
		ports := make([]int, 0, len(extra)+2)
		ports = append(ports, extra...)
		if mgrRef != nil {
			if mgr := mgrRef.Load(); mgr != nil {
				return append(ports, mgr.GRPCPort(), mgr.HTTPPort())
			}
		}
		return append(ports, daprPortFromEnv("DAPR_GRPC_PORT", 0), daprPortFromEnv("DAPR_HTTP_PORT", 3500))
	}
}

// daprPortFromEnv mirrors daprd's own default when an external sidecar port is not exported here.
func daprPortFromEnv(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port <= 0 {
		return fallback
	}
	return port
}

// shutdownWebhookDispatcher drains Stage 3 of the graceful shutdown: in-flight SEP-3415 webhook
// deliveries settle while the actor host is still reachable.
func shutdownWebhookDispatcher(ctx context.Context, srv *server.Server) error {
	if srv == nil {
		return nil
	}
	dispatcher := srv.MCPWebhookDispatcher()
	if dispatcher == nil {
		return nil
	}
	return dispatcher.Shutdown(ctx)
}

func appendIfErr(errs []error, err error) []error {
	if err != nil {
		errs = append(errs, err)
	}
	return errs
}

// newControlPlaneWiring builds the relay bus and the two drainable dispatchers shared by every
// control-plane actor. Both server modes inject the same instances so shutdown can drain them.
func newControlPlaneWiring(
	cpClientProvider func() daprclient.Client,
	gitAdapter git.Adapter,
) (*relay.DaprRelayBus, *drainableTaskDispatcher, *daprProbeDispatcher, error) {
	relayBus, err := relay.NewDaprRelayBus(func() relay.EventPublisher {
		if cpClientProvider == nil {
			return nil
		}
		c := cpClientProvider()
		if c == nil {
			return nil
		}
		return c
	}, &daprActorInvoker{provider: cpClientProvider})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create relay bus: %w", err)
	}
	taskDispatcher := newDrainableTaskDispatcher(run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
		GitAdapter:       gitAdapter,
		ConfigManager:    run.NewDaprConfigManager(cpClientProvider),
		ActionDispatcher: run.NewDaprWorkerActionDispatcher(cpClientProvider),
		ProcessLister:    run.NewDaprProcessLister(cpClientProvider),
		SlotManager:      run.NewDaprAfterSlotManager(cpClientProvider),
		Callbacks:        &daprRunCallbackInvoker{provider: cpClientProvider},
	}))
	return relayBus, taskDispatcher, newDaprProbeDispatcher(cpClientProvider), nil
}

// controlPlaneWiring carries the async primitives every control-plane actor shares. A zero value
// keeps the legacy synchronous behaviour, which is what an embedded deployment without Dapr uses.
type controlPlaneWiring struct {
	relayPublisher  relay.Publisher
	taskDispatcher  run.TaskDispatcher
	probeDispatcher func([]registry.ProbeTargetSnapshot)
	artifactPinner  run.RunArtifactPinner
}

type controlPlaneActorOptions struct {
	clientProvider    func() daprclient.Client
	blobStore         blob.Store
	bundleCacheRoot   string
	schedulerAlg      string
	gitAdapter        git.Adapter
	wiring            controlPlaneWiring
	nibClient         *nibclient.Client
	embeddedNib       bool
	pinStore          artifact.PinStore
	terminalNotifier  gentask.TerminalNotifier
	readinessNotifier gentask.ReadinessNotifier
	journalNotifier   gentask.JournalNotifier
}

// embeddedWorkerShutdownHandler forwards worker shutdown events to the embedded nib server.
// External nib deployments own their own shutdown subscription and must not be wired here.
func embeddedWorkerShutdownHandler(plane *nibWorkPlane) func(context.Context, json.RawMessage) (bool, error) {
	if plane == nil || plane.server == nil {
		return nil
	}
	return plane.server.HandleWorkerShutdownEvent
}

func registerControlPlaneActors(svc common.Service, opts controlPlaneActorOptions) {
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return actorcfg.NewConfigActor(opts.clientProvider)
	})
	mergeOpts := genmerge.Options{
		ClientProvider: opts.clientProvider,
		BlobStore:      opts.blobStore,
		RelayPublisher: opts.wiring.relayPublisher,
	}
	if opts.nibClient != nil {
		mergeOpts.TaskClient = opts.nibClient
	}
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return genmerge.NewMergeActor(mergeOpts)
	})
	// The SEP-3415 event journal is a singleton control-plane actor: one bounded, idempotent ledger
	// shared by every replica so poll and push observe the same cursors.
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return mcpjournal.NewJournalActor(opts.clientProvider)
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return run.NewOperatorActor(run.OperatorOptions{
			NibClient:         opts.nibClient,
			ClientProvider:    opts.clientProvider,
			RelayPublisher:    opts.wiring.relayPublisher,
			ReminderScheduler: run.NewDaprReminderScheduler(opts.clientProvider),
		})
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		runOpts := newControlPlaneRunActorOptions(
			opts.clientProvider, opts.blobStore, opts.bundleCacheRoot, opts.gitAdapter, opts.wiring,
		)
		if opts.nibClient != nil {
			runOpts.NibClient = opts.nibClient
			runOpts.DecisionClient = opts.nibClient
		}
		return run.NewRunActor(runOpts)
	})
	if opts.embeddedNib {
		registerEmbeddedNibActors(svc, opts)
	}
}

func nibPlaneNotifiers(plane *nibWorkPlane) (gentask.TerminalNotifier, gentask.ReadinessNotifier) {
	if plane == nil || plane.server == nil {
		return nil, nil
	}
	return plane.server.TaskTerminalNotifier(), plane.server.TaskReadinessNotifier()
}

func nibPlaneJournalNotifier(plane *nibWorkPlane) gentask.JournalNotifier {
	if plane == nil || plane.server == nil {
		return nil
	}
	return plane.server.TaskJournalNotifier()
}

func registerEmbeddedNibActors(svc common.Service, opts controlPlaneActorOptions) {
	reminders := &nibserver.DaprReminderScheduler{ClientProvider: opts.clientProvider}
	publisher := &nibserver.DaprEventPublisher{ClientProvider: opts.clientProvider}
	invoker := &nibserver.DaprActorInvoker{ClientProvider: opts.clientProvider}
	var pinner tasktypes.ArtifactPinner
	if opts.pinStore != nil {
		pinner = nibTaskPinAdapter{store: opts.pinStore}
	}
	beat, suspect, probe, deadThreshold := registry.LivenessDefaultsFromEnv()
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return genregistry.NewProcessRegistryActor(genregistry.Options{
			ClientProvider:    opts.clientProvider,
			ReminderScheduler: reminders,
			RelayPublisher:    opts.wiring.relayPublisher,
			SchedulerAlg:      wontonsched.ScoringStrategy(opts.schedulerAlg),
			HeartbeatInterval: beat,
			SuspectTimeout:    suspect,
			ProbeInterval:     probe,
			DeadThreshold:     deadThreshold,
			EventPublisher:    publisher,
			PubSubName:        brand.DefaultSofa().PubSubName,
			WorkerEventsTopic: brand.DefaultSofa().WorkerEventsTopic(),
		})
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return gentask.NewTaskActor(gentask.Options{
			ClientProvider:        opts.clientProvider,
			ReminderScheduler:     reminders,
			Pinner:                pinner,
			Releaser:              gentask.InvokerClaimReleaser{Invoker: invoker},
			RelayPublisher:        opts.wiring.relayPublisher,
			TerminalNotifier:      opts.terminalNotifier,
			ReadinessNotifier:     opts.readinessNotifier,
			JournalNotifier:       opts.journalNotifier,
			HasDaprClient:         opts.clientProvider != nil,
			SuppressNonDaprOutbox: true,
		})
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return nibserver.NewHostedDependencyGateActor(opts.clientProvider)
	})
}

type nibTaskPinAdapter struct {
	store artifact.PinStore
}

func (a nibTaskPinAdapter) PinArtifacts(ctx context.Context, pin tasktypes.ArtifactPin) error {
	keys := make([]string, 0, len(pin.Refs))
	for _, ref := range pin.Refs {
		if key := strings.TrimSpace(ref.BlobKey); key != "" {
			keys = append(keys, key)
		}
	}
	return a.store.Pin(ctx, artifact.Pin{
		Holder:     pin.Holder,
		Scope:      artifact.PinScopeSystem,
		TaskID:     pin.TaskID,
		Generation: pin.Generation,
		BlobKeys:   keys,
		CreatedAt:  pin.PinnedAt,
	})
}

func (a nibTaskPinAdapter) UnpinArtifacts(ctx context.Context, holder string) error {
	return a.store.Unpin(ctx, holder)
}

var _ tasktypes.ArtifactPinner = nibTaskPinAdapter{}

func newControlPlaneRunActorOptions(
	cpClientProvider func() daprclient.Client,
	blobStore blob.Store,
	bundleCacheRoot string,
	gitAdapter git.Adapter,
	wiring controlPlaneWiring,
) run.RunOptions {
	return run.RunOptions{
		ClientProvider:     cpClientProvider,
		RelayPublisher:     wiring.relayPublisher,
		BlobStore:          blobStore,
		BundleCacheRoot:    bundleCacheRoot,
		GitAdapter:         gitAdapter,
		TaskDispatcher:     wiring.taskDispatcher,
		ArtifactPinner:     wiring.artifactPinner,
		PublicationFactory: sofahooks.NewPublicationControllerFactory(gitAdapter),
		Hooks:              sofahooks.SofaRunHooks{},
	}
}

func resolveUIHandler(override http.Handler) http.Handler {
	if override != nil {
		return override
	}
	return webui.NewHandler()
}

func detectTargetPlatformBestEffort(ctx context.Context, eng sandboxruntime.Engine) harnessinstaller.Platform {
	if eng != nil {
		detectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		p, err := eng.DetectPlatform(detectCtx)
		cancel()
		if err == nil && p.Validate() == nil {
			return p
		}
	}
	return harnessinstaller.Platform{OS: runtime.GOOS, Arch: normalizeHostArch(runtime.GOARCH)}
}

// normalizeHostArch clamps GOARCH to the architectures the toolchain and plugin installer support.
func normalizeHostArch(arch string) string {
	switch arch {
	case "amd64", "arm64", "386", "arm":
		return arch
	}
	return "amd64"
}

// devSandboxEngine builds the dispatching sandbox engine used by `sofa server --dev` and
// `sofa worker` so host sandboxes execute without any container runtime while container sandboxes
// keep their unchanged podman behaviour.
func devSandboxEngine(container *sandboxruntime.PodmanEngine) sandboxruntime.Engine {
	return sandboxruntime.NewDispatchEngine(sandboxruntime.DispatchEngineOptions{
		Host:      sandboxruntime.NewHostEngine(sandbox.ApplySofaHostEnvPolicy(sandboxruntime.HostEngineOptions{})),
		Container: container,
	})
}

// devSessionLauncher builds the dispatching session launcher for host + container phases.
func devSessionLauncher(installer *harnessinstaller.Installer, toolCacheDir string, startTimeout time.Duration) runner.SessionLauncher {
	return &runner.DispatchSessionLauncher{
		Host: &runner.HostSessionLauncher{
			Installer:    installer,
			ToolCacheDir: toolCacheDir,
			StartTimeout: startTimeout,
		},
		Container: &runner.ContainerSessionLauncher{
			Installer:    installer,
			ToolCacheDir: toolCacheDir,
			StartTimeout: startTimeout,
		},
	}
}

// externalDaprDialTimeout overrides the external Dapr sidecar dial timeout in
// tests so negative connection-error cases do not block for dapr/go-sdk's
// default 5s dial window. Zero preserves daprclient.NewClientWithPort's
// production behavior unchanged.
var externalDaprDialTimeout time.Duration

func connectExternalDaprClient(grpcPort string) (daprclient.Client, error) {
	if p := strings.TrimSpace(grpcPort); p != "" {
		if externalDaprDialTimeout > 0 {
			dialCtx, cancel := context.WithTimeout(context.Background(), externalDaprDialTimeout)
			defer cancel()
			return daprclient.NewClientWithAddressContext(dialCtx, net.JoinHostPort("127.0.0.1", p))
		}
		return daprclient.NewClientWithPort(p)
	}
	return daprclient.NewClient()
}

// setProcessEnv sets process-level environment variables and returns a restore
// function that reverts each key to its original presence and value.
// Used by `sofa server --dev`, distributed `sofa server`, and `sofa worker` so
// dapr/go-sdk's internal actor container activation (which calls dapr.NewClient())
// dials the actual daprd gRPC port instead of blocking for 5s per actor on the
// default 127.0.0.1:50001.
func setProcessEnv(overrides map[string]string) func() {
	type prevVal struct {
		val string
		ok  bool
	}
	prev := make(map[string]prevVal, len(overrides))
	for k, v := range overrides {
		if old, ok := os.LookupEnv(k); ok {
			prev[k] = prevVal{val: old, ok: true}
		} else {
			prev[k] = prevVal{ok: false}
		}
		_ = os.Setenv(k, v)
	}
	return func() {
		for k, p := range prev {
			if p.ok {
				_ = os.Setenv(k, p.val)
			} else {
				_ = os.Unsetenv(k)
			}
		}
	}
}

// daprProcessEnvOverrides builds the non-blank environment overrides that make
// dapr/go-sdk's parameterless client dial the resolved external sidecar. Blank values are
// omitted so an ambient setting is never clobbered with an empty string.
func daprProcessEnvOverrides(grpcPort, apiToken string) map[string]string {
	overrides := make(map[string]string, 2)
	if p := strings.TrimSpace(grpcPort); p != "" {
		overrides["DAPR_GRPC_PORT"] = p
	}
	if t := strings.TrimSpace(apiToken); t != "" {
		overrides["DAPR_API_TOKEN"] = t
	}
	return overrides
}

type daprControlPlaneAdapter struct {
	provider func() daprclient.Client
}

func configuredWorkerLister(client *nibclient.Client, fallback server.WorkerLister) server.WorkerLister {
	if client == nil {
		return fallback
	}
	return &nibWorkerLister{client: client}
}

type nibWorkerLister struct {
	client *nibclient.Client
}

func (l *nibWorkerLister) ListProcesses(
	ctx context.Context,
	_ *registry.ListProcessesReq,
) (*registry.ListProcessesResp, error) {
	if l == nil || l.client == nil {
		return nil, errors.New("nib client is not configured")
	}
	resp, err := l.client.ListWorkers(ctx, false)
	if err != nil {
		return nil, err
	}
	return listProcessesFromNib(resp), nil
}

func listProcessesFromNib(resp *nibclient.WorkersResponse) *registry.ListProcessesResp {
	out := &registry.ListProcessesResp{}
	if resp == nil {
		return out
	}
	out.Processes = make([]registry.ProcessRecord, 0, len(resp.Workers))
	for _, worker := range resp.Workers {
		out.Processes = append(out.Processes, processRecordFromNib(worker))
		for _, lease := range worker.ActiveLeases {
			out.Leases = append(out.Leases, slotLeaseFromNib(worker, lease))
		}
	}
	out.PendingQueue = make([]registry.PendingClaim, 0, len(resp.PendingClaims))
	for _, claim := range resp.PendingClaims {
		out.PendingQueue = append(out.PendingQueue, pendingClaimFromNib(claim))
	}
	if resp.ActiveDrain != nil {
		out.ActiveDrain = &registry.DrainReservation{
			LeaseKey:        resp.ActiveDrain.LeaseKey,
			RunID:           resp.ActiveDrain.RunID,
			NodeAddr:        resp.ActiveDrain.NodeAddr,
			TargetProcessID: resp.ActiveDrain.TargetProcessID,
			MilliCPU:        resp.ActiveDrain.MilliCPU,
			MemoryBytes:     resp.ActiveDrain.MemoryBytes,
			ReservedAt:      resp.ActiveDrain.ReservedAt,
		}
	}
	return out
}

func processRecordFromNib(worker nibclient.WorkerView) registry.ProcessRecord {
	return registry.ProcessRecord{
		ProcessID:              worker.ProcessID,
		AppID:                  worker.AppID,
		MaxConcurrency:         worker.MaxConcurrency,
		ActiveSlots:            worker.ActiveSlots,
		Arch:                   worker.Arch,
		TotalMilliCPU:          worker.TotalMilliCPU,
		AllocatableMilliCPU:    worker.AllocatableMilliCPU,
		TotalMemoryBytes:       worker.TotalMemoryBytes,
		AllocatableMemoryBytes: worker.AllocatableMemoryBytes,
		Attributes:             worker.Attributes,
		Devices:                worker.Devices,
		AllowHostSandbox:       worker.AllowHostSandbox,
		SupportedExecutors:     worker.SupportedExecutors,
		Status:                 registry.ProcessStatus(worker.Status),
		RegisteredAt:           worker.RegisteredAt,
		LastHeartbeatAt:        worker.LastHeartbeatAt,
		Taints:                 worker.Taints,
	}
}

func slotLeaseFromNib(worker nibclient.WorkerView, lease nibclient.WorkerLeaseView) registry.SlotLease {
	return registry.SlotLease{
		LeaseKey:    lease.LeaseKey,
		ProcessID:   worker.ProcessID,
		AppID:       worker.AppID,
		RunID:       lease.RunID,
		NodeAddr:    lease.NodeAddr,
		MilliCPU:    lease.MilliCPU,
		MemoryBytes: lease.MemoryBytes,
		DeviceIDs:   lease.DeviceIDs,
	}
}

func pendingClaimFromNib(claim nibclient.WorkerPendingClaimView) registry.PendingClaim {
	return registry.PendingClaim{
		LeaseKey:           claim.LeaseKey,
		RunID:              claim.RunID,
		NodeAddr:           claim.NodeAddr,
		MilliCPU:           claim.MilliCPU,
		MemoryBytes:        claim.MemoryBytes,
		RequiredArch:       claim.RequiredArch,
		RequireHostSandbox: claim.RequireHostSandbox,
		RequestedAt:        claim.RequestedAt,
		Attempts:           claim.Attempts,
		LastRejections: registry.PlacementRejections{
			UnhealthyOrDead: claim.LastRejections.UnhealthyOrDead,
			HostDisabled:    claim.LastRejections.HostDisabled,
			Tainted:         claim.LastRejections.Tainted,
			Constraint:      claim.LastRejections.Constraint,
			CPUMemory:       claim.LastRejections.CPUMemory,
			Device:          claim.LastRejections.Device,
			ActiveDrain:     claim.LastRejections.ActiveDrain,
		},
	}
}

func (a *daprControlPlaneAdapter) RegisterProcess(ctx context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	return registry.NewClientStub(a.provider()).RegisterProcess(ctx, req)
}

func (a *daprControlPlaneAdapter) Heartbeat(ctx context.Context, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return registry.NewClientStub(a.provider()).Heartbeat(ctx, req)
}

func (a *daprControlPlaneAdapter) ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	return registry.NewClientStub(a.provider()).ReleaseSlot(ctx, req)
}

// ListProcesses exposes the live slot leases so a one-shot action, trap probe or merge can resolve
// the allocation granted to the node execution it serves (slice 065). Optional on RegistryClient,
// mandatory here: the daemon probes for it and would otherwise run every one-shot grantless.
func (a *daprControlPlaneAdapter) ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	return runner.ListSlotLeases(ctx, a.provider(), req)
}

// Compile-time guard: the adapter handed to the daemon must always serve the lease view.
var _ runner.LeaseLister = (*daprControlPlaneAdapter)(nil)

func (a *daprControlPlaneAdapter) PublishEvent(ctx context.Context, pubsubName, topicName string, data any) error {
	return a.provider().PublishEvent(ctx, pubsubName, topicName, data)
}

func (a *daprControlPlaneAdapter) ReportNodeOutcome(ctx context.Context, report runner.NodeOutcomeReport) error {
	stub, err := run.NewClientStubForNode(report.RunID, report.NodeAddr, a.provider())
	if err != nil {
		return err
	}
	_, err = stub.ReportNodeOutcome(ctx, &report)
	return err
}

func (a *daprControlPlaneAdapter) ReportCandidateResult(ctx context.Context, report runner.MergeOutcomeReport) error {
	stub := merge.NewClientStub(report.MergeActorID, a.provider())
	_, err := stub.ReportCandidateResult(ctx, &report)
	return err
}

// *relay.DaprRelayBus already implements both relay handlers the server subscribes to.
var _ server.RelaySubscriber = (*relay.DaprRelayBus)(nil)

// daprActorInvoker routes relay outbox/wake turns to Dapr actors over the control-plane client.
type daprActorInvoker struct {
	provider func() daprclient.Client
}

func (i *daprActorInvoker) InvokeActor(ctx context.Context, actorType, actorID, method string, payload []byte) ([]byte, error) {
	c, err := resolveDaprClient(i.provider, "invoke actor "+actorType+"/"+method)
	if err != nil {
		return nil, err
	}
	resp, err := c.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Method:    method,
		Data:      payload,
	})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, nil
	}
	return resp.Data, nil
}

// daprRunCallbackInvoker re-enters a RunActor with the outcome of a dispatched task.
type daprRunCallbackInvoker struct {
	provider func() daprclient.Client
}

func (i *daprRunCallbackInvoker) stub(runID string) (*run.RunClientStub, error) {
	trimmed := strings.TrimSpace(runID)
	if trimmed == "" {
		return nil, errors.New("cli: run callback requires a run id")
	}
	c, err := resolveDaprClient(i.provider, "run callback for "+trimmed)
	if err != nil {
		return nil, err
	}
	return run.NewRunClientStub(trimmed, c), nil
}

func (i *daprRunCallbackInvoker) InvokeOnGitTaskResult(ctx context.Context, runID string, req *run.GitTaskResultReq) (*run.GitTaskResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		return nil, err
	}
	if stub.OnGitTaskResult == nil {
		return nil, errors.New("cli: OnGitTaskResult callback is not wired on the run stub")
	}
	return stub.OnGitTaskResult(ctx, req)
}

func (i *daprRunCallbackInvoker) InvokeOnAfterStepResult(ctx context.Context, runID string, req *run.AfterStepResultNotification) (*run.OnAfterStepResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		return nil, err
	}
	if stub.OnAfterStepResult == nil {
		return nil, errors.New("cli: OnAfterStepResult callback is not wired on the run stub")
	}
	return stub.OnAfterStepResult(ctx, req)
}

func (i *daprRunCallbackInvoker) InvokeOnTrapPollResult(ctx context.Context, runID string, req *run.TrapPollResultReq) (*run.TrapPollResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		return nil, err
	}
	if stub.OnTrapPollResult == nil {
		return nil, errors.New("cli: OnTrapPollResult callback is not wired on the run stub")
	}
	return stub.OnTrapPollResult(ctx, req)
}

// daprProbeDispatchTimeout bounds one detached SUSPECT-probe round.
const daprProbeDispatchTimeout = 10 * time.Second

// daprProbeDispatcher probes SUSPECT workers off-turn and reports the fenced outcomes back to the
// registry actor. dispatch MUST return promptly: the registry calls it right after releasing its
// mutex, so the pings always run on a detached goroutine.
type daprProbeDispatcher struct {
	provider func() daprclient.Client
	timeout  time.Duration

	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func newDaprProbeDispatcher(provider func() daprclient.Client) *daprProbeDispatcher {
	return &daprProbeDispatcher{provider: provider, timeout: daprProbeDispatchTimeout}
}

func (d *daprProbeDispatcher) dispatch(snapshots []registry.ProbeTargetSnapshot) {
	if d == nil || len(snapshots) == 0 {
		return
	}
	pending := make([]registry.ProbeTargetSnapshot, len(snapshots))
	copy(pending, snapshots)

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.wg.Add(1)
	d.mu.Unlock()

	go func() {
		defer d.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), d.timeout)
		defer cancel()
		d.report(ctx, pending)
	}()
}

func (d *daprProbeDispatcher) report(ctx context.Context, snapshots []registry.ProbeTargetSnapshot) {
	c, err := resolveDaprClient(d.provider, "probe dispatch")
	if err != nil {
		return
	}
	results := make([]registry.ProbeResultItem, 0, len(snapshots))
	for _, snapshot := range snapshots {
		item := registry.ProbeResultItem{
			ProcessID:           snapshot.ProcessID,
			ProbeNonce:          snapshot.ProbeNonce,
			SnapshotHeartbeated: snapshot.SnapshotHeartbeated,
		}
		if probeErr := probeProcess(ctx, c, snapshot); probeErr != nil {
			item.Healthy = false
			item.ErrorMessage = probeErr.Error()
		} else {
			item.Healthy = true
		}
		results = append(results, item)
	}
	body, marshalErr := json.Marshal(registry.ReportProbeResultsReq{Results: results})
	if marshalErr != nil {
		return
	}
	_, _ = c.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: registry.ActorType,
		ActorID:   registry.GlobalActorID,
		Method:    "ReportProbeResults",
		Data:      body,
	})
}

func probeProcess(ctx context.Context, c daprclient.Client, snapshot registry.ProbeTargetSnapshot) error {
	payload, err := json.Marshal(registry.PingRequest{ProcessID: snapshot.ProcessID})
	if err != nil {
		return err
	}
	raw, err := c.InvokeMethodWithContent(ctx, snapshot.AppID, "ping", "POST", &daprclient.DataContent{
		ContentType: "application/json",
		Data:        payload,
	})
	if err != nil {
		return err
	}
	var resp registry.PingResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("decode ping response from %s: %w", snapshot.AppID, err)
	}
	if !resp.OK || resp.ProcessID != snapshot.ProcessID {
		return fmt.Errorf("ping mismatch from %s: ok=%v got_process_id=%q want=%q", snapshot.AppID, resp.OK, resp.ProcessID, snapshot.ProcessID)
	}
	return nil
}

// Shutdown fences new dispatches and waits for the in-flight probe rounds, bounded by ctx.
func (d *daprProbeDispatcher) Shutdown(ctx context.Context) error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.mu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// drainableTaskDispatcher fences new task dispatches once Shutdown starts and then waits for the
// in-flight detached work, giving the process a bounded, lossless drain window.
type drainableTaskDispatcher struct {
	inner run.TaskDispatcher

	mu     sync.RWMutex
	closed bool
}

func newDrainableTaskDispatcher(inner run.TaskDispatcher) *drainableTaskDispatcher {
	return &drainableTaskDispatcher{inner: inner}
}

func (d *drainableTaskDispatcher) DispatchGitOp(ctx context.Context, req run.GitTaskRequest) {
	if d == nil || d.inner == nil {
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return
	}
	d.inner.DispatchGitOp(ctx, req) //nolint:tmgocheck // RLock intentionally gates async dispatch enqueue against Shutdown()
}

func (d *drainableTaskDispatcher) DispatchAfterStep(ctx context.Context, req run.AfterStepTaskRequest) {
	d.DispatchAfterStepAdmitted(ctx, req, nil)
}

func (d *drainableTaskDispatcher) DispatchAfterStepAdmitted(ctx context.Context, req run.AfterStepTaskRequest, release func(context.Context)) {
	releaseOnce := func() {
		if release != nil {
			release(ctx)
		}
	}
	if d == nil || d.inner == nil {
		releaseOnce()
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		releaseOnce()
		return
	}
	if admitted, ok := d.inner.(run.AfterStepAdmissionDispatcher); ok {
		admitted.DispatchAfterStepAdmitted(ctx, req, release) //nolint:tmgocheck // RLock intentionally gates async dispatch enqueue against Shutdown()
		return
	}
	d.inner.DispatchAfterStep(ctx, req) //nolint:tmgocheck // RLock intentionally gates async dispatch enqueue against Shutdown()
	releaseOnce()
}

func (d *drainableTaskDispatcher) DispatchTrapPoll(ctx context.Context, req run.TrapPollTaskRequest) {
	d.DispatchTrapPollAdmitted(ctx, req, nil)
}

func (d *drainableTaskDispatcher) DispatchTrapPollAdmitted(ctx context.Context, req run.TrapPollTaskRequest, release func(context.Context)) {
	releaseOnce := func() {
		if release != nil {
			release(ctx)
		}
	}
	if d == nil || d.inner == nil {
		releaseOnce()
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		releaseOnce()
		return
	}
	if admitted, ok := d.inner.(run.TrapPollAdmissionDispatcher); ok {
		admitted.DispatchTrapPollAdmitted(ctx, req, release) //nolint:tmgocheck // RLock intentionally gates async dispatch enqueue against Shutdown()
		return
	}
	d.inner.DispatchTrapPoll(ctx, req) //nolint:tmgocheck // RLock intentionally gates async dispatch enqueue against Shutdown()
	releaseOnce()
}

// Shutdown stops accepting new dispatches, then waits for the inner dispatcher's work queue.
func (d *drainableTaskDispatcher) Shutdown(ctx context.Context) error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.mu.Unlock()

	waiter, ok := d.inner.(interface{ Wait() })
	if !ok {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan struct{})
	go func() {
		waiter.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func resolveDaprClient(provider func() daprclient.Client, purpose string) (daprclient.Client, error) {
	if provider == nil {
		return nil, fmt.Errorf("cli: dapr client provider is not configured for %s", purpose)
	}
	c := provider()
	if c == nil {
		return nil, fmt.Errorf("cli: dapr client is not connected for %s", purpose)
	}
	return c, nil
}
