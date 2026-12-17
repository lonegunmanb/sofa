package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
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
	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	genmerge "github.com/lonegunmanb/sofa/internal/actor/gen/merge"
	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	runsofahooks "github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/node/sofahooks"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/webui"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	s3blob "github.com/lonegunmanb/sofa/nib/blob/s3"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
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
func openRunArtifactPinner(stateDir string) (run.RunArtifactPinner, error) {
	trimmed := strings.TrimSpace(stateDir)
	if trimmed == "" {
		return run.NewRunArtifactPinner(artifact.NewMemoryPinStore()), nil
	}
	store, err := artifact.NewFilePinStore(filepath.Join(trimmed, "artifact-pins.json"))
	if err != nil {
		return nil, err
	}
	return run.NewRunArtifactPinner(store), nil
}

type serverCommandConfig struct {
	dev            bool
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

	cmd.Flags().BoolVar(&cfg.dev, "dev", false, "run all-in-one local mode (embedded Dapr scheduler/daprd + local WorkerDaemon; implies --allow-host-sandbox)")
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
	taints, err := ResolveWorkerTaints(cfg.taintFlags, command.Flags().Changed("taint"), lookup)
	if err != nil {
		return nil, &usageError{err: err}
	}
	token := strings.TrimSpace(cfg.apiToken)
	if token == "" {
		token = envOrDefault(lookup, "SOFA_API_TOKEN", "")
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
	}, nil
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
		StateDir:                 cfg.stateDir,
		MaxConcurrency:           cfg.maxConcurrency,
		PluginDir:                cfg.pluginDir,
		TempDir:                  cfg.tempDir,
		RuntimeBin:               cfg.runtimeBin,
		StallTimeout:             startup.stallTimeout,
		BlobFlags:                cfg.bf,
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
		DaprGRPCPort:             grpcPort,
		DaprAPIToken:             envOrDefault(lookup, "DAPR_API_TOKEN", ""),
		StateDir:                 cfg.stateDir,
		PluginDir:                cfg.pluginDir,
		RuntimeBin:               cfg.runtimeBin,
		StallTimeout:             startup.stallTimeout,
		BlobFlags:                cfg.bf,
		AllowHostSandbox:         startup.allowHostSandbox,
		MCPMaxLineageDepth:       cfg.mcpMaxLineage,
		MCPMaxActiveRuns:         cfg.mcpMaxActive,
		MCPAllowInsecureWebhooks: cfg.mcpAllowHTTP,
		SchedulerAlg:             startup.schedulerAlg,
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
	runDevServerFn         = runDevServer
	runDistributedServerFn = runDistributedServer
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
	StateDir       string
	MaxConcurrency int
	PluginDir      string
	TempDir        string
	RuntimeBin     string
	StallTimeout   time.Duration
	BlobFlags      blobStoreFlags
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
	wd, err := newDevWorkerDaemon(cmd, cfg, env, cpClientProvider, adapter, wiring)
	if err != nil {
		return err
	}

	var sidecarMgr atomic.Pointer[daprhost.Manager]
	srv, err := newDevServer(cfg, opts, env, cpClientProvider, adapter, gitAdapter, relayBus, &sidecarMgr, wiring, wd)
	if err != nil {
		return err
	}
	mgr, err := newDevDaprHost(env.absStateDir, srv)
	if err != nil {
		return err
	}
	sidecarMgr.Store(mgr)
	srv.SetAppAPIToken(mgr.AppAPIToken())

	restoreDaprEnv, err := startDevControlPlane(ctx, cmd, srv, mgr, wd, &cpClientRef)
	if err != nil {
		return err
	}
	defer restoreDaprEnv()

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "sofa server --dev listening on http://%s\n", srv.PublicAddr())
	<-ctx.Done()
	return shutdownDevServer(srv, wd, taskDispatcher, probeDispatcher, relayBus, mgr)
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
	artifactPinner, err := openRunArtifactPinner(absStateDir)
	if err != nil {
		return nil, fmt.Errorf("initialize artifact pin store: %w", err)
	}
	return &devEnvironment{
		absStateDir:    absStateDir,
		blobStore:      blobStore,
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

func newDevWorkerDaemon(
	cmd *cobra.Command,
	cfg devServerConfig,
	env *devEnvironment,
	cpClientProvider func() daprclient.Client,
	adapter *daprControlPlaneAdapter,
	wiring controlPlaneWiring,
) (*daemon.WorkerDaemon, error) {
	wd, err := workerDaemonNew(daemon.Options{
		AppID:                  "sofa-dev",
		FixedAppID:             "sofa-dev",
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
		Warnf:                  daemonWarnf(cmd, "sofa server"),
		Registry:               adapter,
		PubSub:                 adapter,
		BlobStore:              env.blobStore,
		SandboxEngine:          env.eng,
		NodeReporter:           adapter,
		MergeReporter:          adapter,
		TempDir:                env.tempDir,
		PluginDir:              strings.TrimSpace(cfg.PluginDir),
		ActionExecutor:         runner.NewSofaActionExecutor(),
		TrapPoller:             runner.NewSofaTrapPoller(),
		MergeExecutor:          runner.NewSofaMergeExecutor(),
		SidecarOpener:          runner.NewSofaSidecarOpener(),
		NodeExecutor:           newDevNodeExecutor(env, cpClientProvider),
	})
	if err != nil {
		return nil, fmt.Errorf("create co-located WorkerDaemon: %w", err)
	}
	return wd, nil
}

func newDevNodeExecutor(env *devEnvironment, cpClientProvider func() daprclient.Client) *runner.SofaNodeExecutor {
	return &runner.SofaNodeExecutor{
		BlobStore: env.blobStore,
		DepsProvider: func(_ context.Context, req runner.NodeExecutionRequest) (runner.WorkerRunnerDeps, error) {
			remoteCP, cpErr := node.NewRemoteNodeControlPlaneForNode(cpClientProvider(), req.RunID, req.NodeAddr, req.Epoch)
			if cpErr != nil {
				return runner.WorkerRunnerDeps{}, cpErr
			}
			remoteCP.WithDomain(sofahooks.New())
			gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: req.LookupEnv})
			nodeEng := sandboxruntime.NewDispatchEngine(sandboxruntime.DispatchEngineOptions{
				Host: sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{GitAdapter: gitAdapter}),
				Container: sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{
					RuntimeBin:  env.runtimeBin,
					GitAdapter:  gitAdapter,
					TLSTempRoot: env.tempDir,
				}),
			})
			installer := harnessinstaller.NewInstaller()
			toolCacheDir := filepath.Join(env.absStateDir, "tool-cache")
			return runner.WorkerRunnerDeps{
				ControlPlane:    remoteCP,
				GitAdapter:      gitAdapter,
				BlobStore:       env.blobStore,
				ArtifactSvc:     artifact.NewService(env.blobStore, artifact.ServiceOptions{}),
				SandboxEngine:   nodeEng,
				SessionLauncher: devSessionLauncher(installer, toolCacheDir, 60*time.Second),
				ToolExecFactory: func(containerID string) toolruntime.ContainerExecFunc {
					return toolruntime.NewPodmanContainerExec(nodeEng, containerID)
				},
			}, nil
		},
	}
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
	wd *daemon.WorkerDaemon,
) (*server.Server, error) {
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
		Workers:                  adapter,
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
			registerControlPlaneActors(svc, cpClientProvider, env.blobStore,
				filepath.Join(env.absStateDir, "bundle-cache"), cfg.SchedulerAlg, gitAdapter, wiring)
			return wd.RegisterHandlers(svc)
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create server: %w", err)
	}
	return srv, nil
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
		AppID:                "sofa-dev",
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
	wd *daemon.WorkerDaemon,
	cpClientRef *atomic.Pointer[daprclient.Client],
) (restoreEnv func(), err error) {
	if err := srv.StartInternal(ctx); err != nil {
		return nil, fmt.Errorf("start internal server: %w", err)
	}
	started := devStartupState{srv: true}
	cpClient, err := mgr.Start(ctx)
	if err != nil {
		started.cleanup(srv, mgr, wd, nil)
		return nil, fmt.Errorf("start daprhost: %w", err)
	}
	cpClientRef.Store(&cpClient)
	restoreEnv = setProcessEnv(map[string]string{
		"DAPR_GRPC_PORT": strconv.Itoa(mgr.GRPCPort()),
		"DAPR_API_TOKEN": mgr.DaprAPIToken(),
	})
	started.mgr = true
	if err := wd.Start(ctx); err != nil {
		started.cleanup(srv, mgr, wd, restoreEnv)
		return nil, fmt.Errorf("start co-located WorkerDaemon: %w", err)
	}
	started.wd = true
	recoverActiveRuns(ctx, cmd, cpClient)
	if err := srv.StartPublic(ctx); err != nil {
		started.cleanup(srv, mgr, wd, restoreEnv)
		return nil, fmt.Errorf("start public server: %w", err)
	}
	return restoreEnv, nil
}

type devStartupState struct {
	srv bool
	mgr bool
	wd  bool
}

func (s devStartupState) cleanup(srv *server.Server, mgr *daprhost.Manager, wd *daemon.WorkerDaemon, restore func()) {
	// Startup-failure cleanup must be unbounded, mirroring the deferred stop calls of the
	// pre-refactor error paths so a wedged stop is never truncated.
	shutCtx := context.Background()
	if s.wd {
		_ = wd.Stop(shutCtx)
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

func shutdownDevServer(
	srv *server.Server,
	wd *daemon.WorkerDaemon,
	taskDispatcher *drainableTaskDispatcher,
	probeDispatcher *daprProbeDispatcher,
	relayBus *relay.DaprRelayBus,
	mgr *daprhost.Manager,
) error {
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutCancel()
	var shutErrs []error
	// Stage 1: close the public port first so no new request observes a half-torn control plane.
	shutErrs = appendIfErr(shutErrs, srv.StopPublic(shutCtx))
	// Stage 2: stop the co-located worker daemon (dev only) so no new node work starts.
	shutErrs = appendIfErr(shutErrs, wd.Stop(shutCtx))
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

	PublicAddr   string
	InternalAddr string
	APIToken     string
	AppAPIToken  string
	DaprGRPCPort string
	DaprAPIToken string
	StateDir     string
	PluginDir    string
	RuntimeBin   string
	StallTimeout time.Duration
	BlobFlags    blobStoreFlags
	SchedulerAlg string
}

type distributedEnvironment struct {
	blobStore       blob.Store
	artifactPinner  run.RunArtifactPinner
	bundleCacheRoot string
	runtimeBin      string
	eng             sandboxruntime.Engine
	platform        harnessinstaller.Platform
}

func runDistributedServer(ctx context.Context, cmd *cobra.Command, opts Options, cfg distributedServerConfig) error {
	env, err := prepareDistributedEnvironment(ctx, cfg)
	if err != nil {
		return err
	}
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
	srv, err := newDistributedServer(cfg, opts, env, cpClientProvider, gitAdapter, relayBus, wiring)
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
	artifactPinner, err := openRunArtifactPinner(cfg.StateDir)
	if err != nil {
		return nil, fmt.Errorf("initialize artifact pin store: %w", err)
	}
	return &distributedEnvironment{
		blobStore:       blobStore,
		artifactPinner:  artifactPinner,
		bundleCacheRoot: bundleCacheRoot,
		runtimeBin:      runtimeBin,
		eng:             eng,
		platform:        detectTargetPlatformBestEffort(ctx, eng),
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
) (*server.Server, error) {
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
		Workers:                  &daprControlPlaneAdapter{provider: cpClientProvider},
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
			registerControlPlaneActors(svc, cpClientProvider, env.blobStore, env.bundleCacheRoot,
				cfg.SchedulerAlg, gitAdapter, wiring)
			return nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create server: %w", err)
	}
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

func registerControlPlaneActors(
	svc common.Service,
	cpClientProvider func() daprclient.Client,
	blobStore blob.Store,
	bundleCacheRoot string,
	schedulerAlg string,
	gitAdapter git.Adapter,
	wiring controlPlaneWiring,
) {
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return actorcfg.NewConfigActor(cpClientProvider)
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return genregistry.NewProcessRegistryActor(genregistry.Options{
			ClientProvider:  cpClientProvider,
			SchedulerAlg:    wontonsched.ScoringStrategy(schedulerAlg),
			RelayPublisher:  wiring.relayPublisher,
			ProbeDispatcher: wiring.probeDispatcher,
			// Without a publisher the actor keeps every worker lifecycle event local: the drain and
			// taint bookkeeping stays durable but nothing reaches /api/v1/ws or SEP-3415.
			EventPublisher: &daprWorkerEventPublisher{provider: cpClientProvider},
		})
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return node.NewNodeActor(node.Options{
			ClientProvider: cpClientProvider,
			BlobStore:      blobStore,
			RelayPublisher: wiring.relayPublisher,
			Hooks:          sofahooks.New(),
			Domain:         sofahooks.New(),
		})
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return genmerge.NewMergeActor(genmerge.Options{
			ClientProvider: cpClientProvider,
			BlobStore:      blobStore,
			RelayPublisher: wiring.relayPublisher,
		})
	})
	// The SEP-3415 event journal is a singleton control-plane actor: one bounded, idempotent ledger
	// shared by every replica so poll and push observe the same cursors.
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return mcpjournal.NewJournalActor(cpClientProvider)
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return run.NewOperatorActor(run.OperatorOptions{
			ClientProvider: cpClientProvider,
			RelayPublisher: wiring.relayPublisher,
		})
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return run.NewRunActor(newControlPlaneRunActorOptions(
			cpClientProvider, blobStore, bundleCacheRoot, gitAdapter, wiring,
		))
	})
}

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
		PublicationFactory: runsofahooks.NewPublicationControllerFactory(gitAdapter),
		Hooks:              runsofahooks.SofaRunHooks{},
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
		Host:      sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{}),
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

func connectExternalDaprClient(grpcPort string) (daprclient.Client, error) {
	if p := strings.TrimSpace(grpcPort); p != "" {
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
	return daemon.ListSlotLeases(ctx, a.provider(), req)
}

// Compile-time guard: the adapter handed to the daemon must always serve the lease view.
var _ daemon.LeaseLister = (*daprControlPlaneAdapter)(nil)

func (a *daprControlPlaneAdapter) PublishEvent(ctx context.Context, pubsubName, topicName string, data any) error {
	return a.provider().PublishEvent(ctx, pubsubName, topicName, data)
}

// daprWorkerEventPublisher bridges the generated ProcessRegistryActor's post-commit worker lifecycle
// events onto the control-plane PubSub bus. It mirrors run.NewDaprEventPublisher so a single-node
// --dev host and a distributed daprd deployment publish through the same component.
type daprWorkerEventPublisher struct {
	provider func() daprclient.Client
}

func (p *daprWorkerEventPublisher) PublishWorkerEvent(ctx context.Context, pubSubName, topic string, event registry.WorkerLifecycleEvent) error {
	c, err := resolveDaprClient(p.provider, "publish worker lifecycle event to "+topic)
	if err != nil {
		return err
	}
	return c.PublishEvent(ctx, pubSubName, topic, event)
}

// The generated actor only ever holds the interface, so a signature drift must fail the build.
var _ registry.WorkerEventPublisher = (*daprWorkerEventPublisher)(nil)

func (a *daprControlPlaneAdapter) ReportNodeOutcome(ctx context.Context, report daemon.NodeOutcomeReport) error {
	stub, err := node.NewClientStubForNode(report.RunID, report.NodeAddr, a.provider())
	if err != nil {
		return err
	}
	_, err = stub.ReportNodeOutcome(ctx, &report)
	return err
}

func (a *daprControlPlaneAdapter) ReportCandidateResult(ctx context.Context, report daemon.MergeOutcomeReport) error {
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
	d.inner.DispatchGitOp(ctx, req)
}

func (d *drainableTaskDispatcher) DispatchAfterStep(ctx context.Context, req run.AfterStepTaskRequest) {
	if d == nil || d.inner == nil {
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return
	}
	d.inner.DispatchAfterStep(ctx, req)
}

func (d *drainableTaskDispatcher) DispatchTrapPoll(ctx context.Context, req run.TrapPollTaskRequest) {
	if d == nil || d.inner == nil {
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return
	}
	d.inner.DispatchTrapPoll(ctx, req)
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
