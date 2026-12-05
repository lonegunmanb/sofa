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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/actor/relay"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/blob"
	s3blob "github.com/lonegunmanb/sofa/internal/blob/s3"
	"github.com/lonegunmanb/sofa/internal/daprhost"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessinstaller "github.com/lonegunmanb/sofa/internal/harness/installer"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
	toolruntime "github.com/lonegunmanb/sofa/internal/tool/runtime"
	"github.com/lonegunmanb/sofa/internal/webui"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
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

func newServerCommand(opts Options) *cobra.Command {
	var (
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
		schedulerAlg   string
		bf             blobStoreFlags
	)

	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the sofa control-plane API server (or full single-node stack with --dev)",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			ctx := command.Context()
			lookup := lookupEnvFunc(opts)

			resolvedStallTimeout, err := ResolveStallTimeout(stallTimeout, command.Flags().Changed("stall-timeout"), lookup)
			if err != nil {
				return err
			}

			resolvedAllowHostSandbox, err := ResolveAllowHostSandbox(allowHost, dev, lookup)
			if err != nil {
				return err
			}

			resolvedSchedulerAlg, err := ResolveSchedulerAlg(schedulerAlg)
			if err != nil {
				return err
			}

			resolvedToken := strings.TrimSpace(apiToken)
			if resolvedToken == "" {
				resolvedToken = envOrDefault(lookup, "SOFA_API_TOKEN", "")
			}

			resolvedPublic := strings.TrimSpace(listen)
			if resolvedPublic == "" {
				resolvedPublic = "127.0.0.1:8080"
			}
			resolvedInternal := strings.TrimSpace(internalListen)
			if resolvedInternal == "" {
				if dev {
					resolvedInternal = "127.0.0.1:0"
				} else {
					resolvedInternal = "127.0.0.1:50050"
				}
			}

			if err := server.ValidateListenSecurity(resolvedPublic, resolvedInternal, resolvedToken, dev); err != nil {
				return err
			}

			if dev {
				// Worker capacity belongs to the co-located WorkerDaemon only. A
				// control-plane-only server launches no worker, so it must never probe
				// hardware or validate worker reserve/label flags.
				capacityFlags := hostCapacityFlags{
					MemoryReserve: memoryReserve,
					CPUReserve:    cpuReserve,
					Meta:          metaFlags,
					IgnoredGPUIDs: ignoredGPUIDs,
					DisableGPU:    disableGPU,
					// The dev stack must boot on a laptop whose runtime cannot see the GPU:
					// warn and degrade the embedded worker to CPU-only instead of failing.
					CDIDegrade:       true,
					AllowHostSandbox: resolvedAllowHostSandbox,
					Reader:           opts.HostReader,
				}
				resolvedHost, err := resolveHostCapacity(ctx, capacityFlags)
				if err != nil {
					return err
				}
				if resolvedHost.Warning != "" && command.ErrOrStderr() != nil {
					_, _ = fmt.Fprintf(command.ErrOrStderr(), "sofa server: warning: %s\n", resolvedHost.Warning)
				}
				return runDevServerFn(ctx, command, opts, devServerConfig{
					PublicAddr:             resolvedPublic,
					InternalAddr:           resolvedInternal,
					APIToken:               resolvedToken,
					StateDir:               stateDir,
					MaxConcurrency:         maxConcurrency,
					PluginDir:              pluginDir,
					TempDir:                tempDir,
					RuntimeBin:             runtimeBin,
					StallTimeout:           resolvedStallTimeout,
					BlobFlags:              bf,
					TotalMilliCPU:          resolvedHost.Capacity.TotalMilliCPU,
					AllocatableMilliCPU:    resolvedHost.Capacity.AllocatableMilliCPU,
					TotalMemoryBytes:       resolvedHost.Capacity.TotalMemoryBytes,
					AllocatableMemoryBytes: resolvedHost.Capacity.AllocatableMemoryBytes,
					Attributes:             resolvedHost.Attributes,
					Devices:                resolvedHost.Devices,
					DeviceProbe:            deviceHealthProbe(capacityFlags, resolvedHost.Devices),
					AllowHostSandbox:       resolvedAllowHostSandbox,
					SchedulerAlg:           resolvedSchedulerAlg,
				})
			}

			resolvedAppToken := strings.TrimSpace(appAPIToken)
			if resolvedAppToken == "" {
				resolvedAppToken = envOrDefault(lookup, "APP_API_TOKEN", "")
			}
			resolvedGRPCPort := strings.TrimSpace(daprGRPCPort)
			if resolvedGRPCPort == "" {
				resolvedGRPCPort = envOrDefault(lookup, "DAPR_GRPC_PORT", "")
			}
			resolvedDaprAPIToken := envOrDefault(lookup, "DAPR_API_TOKEN", "")

			return runDistributedServerFn(ctx, command, opts, distributedServerConfig{
				PublicAddr:   resolvedPublic,
				InternalAddr: resolvedInternal,
				APIToken:     resolvedToken,
				AppAPIToken:  resolvedAppToken,
				DaprGRPCPort: resolvedGRPCPort,
				DaprAPIToken: resolvedDaprAPIToken,
				StateDir:     stateDir,
				PluginDir:    pluginDir,
				RuntimeBin:   runtimeBin,
				StallTimeout: resolvedStallTimeout,
				BlobFlags:    bf,

				AllowHostSandbox: resolvedAllowHostSandbox,
				SchedulerAlg:     resolvedSchedulerAlg,
			})
		},
	}

	cmd.Flags().BoolVar(&dev, "dev", false, "run all-in-one local mode (embedded Dapr scheduler/daprd + local WorkerDaemon; implies --allow-host-sandbox)")
	cmd.Flags().StringVar(&schedulerAlg, "scheduler-alg", DefaultSchedulerAlg, "multi-dimensional placement strategy: binpack (prefer fuller workers) or spread (prefer emptier workers)")
	cmd.Flags().BoolVar(&allowHost, "allow-host-sandbox", false, `accept plans that declare "sandbox { runtime = \"host\" }" (env SOFA_ALLOW_HOST_SANDBOX; the serving worker must also pass --allow-host-sandbox)`)
	cmd.Flags().StringVar(&listen, "listen", "127.0.0.1:8080", "public HTTP/WebSocket listen address")
	cmd.Flags().StringVar(&internalListen, "internal-listen", "", "internal Dapr callback listen address (loopback)")
	cmd.Flags().StringVar(&stateDir, "state-dir", "", "persistent state directory (defaults to ~/.sofa/dev-state in --dev mode)")
	cmd.Flags().IntVar(&maxConcurrency, "max-concurrency", 2, "maximum concurrent node tasks for co-located --dev worker")
	cmd.Flags().StringVar(&pluginDir, "plugin-dir", "", "local harness plugin discovery directory")
	cmd.Flags().StringVar(&runtimeBin, "runtime-bin", "podman", "container runtime CLI binary (podman, docker, nerdctl)")
	cmd.Flags().StringVar(&memoryReserve, "memory-reserve", "", "memory reserved for the host; auto: min(1GiB, 10% of total RAM)")
	cmd.Flags().StringVar(&cpuReserve, "cpu-reserve", "0", "cpu cores reserved for the host (decimal, e.g. 0.5)")
	cmd.Flags().StringArrayVar(&metaFlags, "meta", nil, "node label key=value (repeatable)")
	cmd.Flags().StringSliceVar(&ignoredGPUIDs, "ignored-gpu-ids", nil, "GPU device UUIDs to skip for the --dev worker, comma-separated or repeated (case-insensitive)")
	cmd.Flags().BoolVar(&disableGPU, "disable-gpu", false, "run the --dev worker as a CPU-only node: skip GPU probing and the NVIDIA CDI startup check")
	cmd.Flags().DurationVar(&stallTimeout, "stall-timeout", server.DefaultStallTimeout, "harness stall watchdog threshold; 0 disables it (env: SOFA_STALL_TIMEOUT)")
	cmd.Flags().StringVar(&tempDir, "temp-dir", "", "worker scratch directory for --dev mode (defaults to <state-dir>/worker-tmp)")
	cmd.Flags().StringVar(&apiToken, "api-token", "", "API Bearer token (env: SOFA_API_TOKEN)")
	cmd.Flags().StringVar(&appAPIToken, "app-api-token", "", "Dapr internal callback token (env: APP_API_TOKEN)")
	cmd.Flags().StringVar(&daprGRPCPort, "dapr-grpc-port", "", "external Dapr sidecar gRPC port (env: DAPR_GRPC_PORT)")
	bindBlobStoreFlags(cmd, &bf)
	return cmd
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

func runDevServer(ctx context.Context, cmd *cobra.Command, opts Options, cfg devServerConfig) error {
	stateDir := strings.TrimSpace(cfg.StateDir)
	if stateDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("resolve user home dir for default --state-dir: %w", err)
		}
		stateDir = filepath.Join(home, ".sofa", "dev-state")
	}
	absStateDir, err := filepath.Abs(stateDir)
	if err != nil {
		return fmt.Errorf("resolve state-dir: %w", err)
	}
	if err := os.MkdirAll(absStateDir, 0o700); err != nil {
		return fmt.Errorf("create state-dir %q: %w", absStateDir, err)
	}

	blobStore, err := openBlobStore(ctx, cfg.BlobFlags, filepath.Join(absStateDir, "blobs"))
	if err != nil {
		return fmt.Errorf("initialize BlobStore: %w", err)
	}

	maxConc := cfg.MaxConcurrency
	if maxConc <= 0 {
		maxConc = registry.DefaultDevMaxConcurrency
	}
	runtimeBin := strings.TrimSpace(cfg.RuntimeBin)
	if runtimeBin == "" {
		runtimeBin = "podman"
	}

	containerEng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{RuntimeBin: runtimeBin})
	eng := devSandboxEngine(containerEng)
	// Prefer the container runtime's platform (unchanged container behaviour); fall back to the
	// real host platform so host-only dev workflows never require Podman.
	platform := detectTargetPlatformBestEffort(ctx, containerEng)

	var cpClientRef atomic.Pointer[daprclient.Client]
	cpClientProvider := func() daprclient.Client {
		c := cpClientRef.Load()
		if c == nil {
			return nil
		}
		return *c
	}

	adapter := &daprControlPlaneAdapter{provider: cpClientProvider}
	wd, err := workerDaemonNew(daemon.Options{
		AppID:                  "sofa-dev",
		FixedAppID:             "sofa-dev",
		DevMode:                true,
		AllowHostSandbox:       cfg.AllowHostSandbox,
		MaxConcurrency:         maxConc,
		Arch:                   platform.Key(),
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
		BlobStore:              blobStore,
		SandboxEngine:          eng,
		NodeReporter:           adapter,
		MergeReporter:          adapter,
		TempDir:                DevWorkerTempDir(absStateDir, cfg.TempDir),
		PluginDir:              strings.TrimSpace(cfg.PluginDir),
		NodeRunnerDepsProvider: func(_ context.Context, req runner.NodeExecutionRequest) (runner.WorkerRunnerDeps, error) {
			c := cpClientProvider()
			remoteCP, cpErr := node.NewRemoteNodeControlPlaneForNode(c, req.RunID, req.NodeAddr, req.Epoch)
			if cpErr != nil {
				return runner.WorkerRunnerDeps{}, cpErr
			}
			gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: req.LookupEnv})
			nodeEng := sandboxruntime.NewDispatchEngine(sandboxruntime.DispatchEngineOptions{
				Host: sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{GitAdapter: gitAdapter}),
				Container: sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{
					RuntimeBin: runtimeBin,
					GitAdapter: gitAdapter,
				}),
			})
			installer := harnessinstaller.NewInstaller()
			toolCacheDir := filepath.Join(absStateDir, "tool-cache")
			return runner.WorkerRunnerDeps{
				ControlPlane:    remoteCP,
				GitAdapter:      gitAdapter,
				BlobStore:       blobStore,
				ArtifactSvc:     artifact.NewService(blobStore, artifact.ServiceOptions{}),
				SandboxEngine:   nodeEng,
				SessionLauncher: devSessionLauncher(installer, toolCacheDir, 60*time.Second),
				ToolExecFactory: func(containerID string) toolruntime.ContainerExecFunc {
					return toolruntime.NewPodmanContainerExec(nodeEng, containerID)
				},
			}, nil
		},
	})
	if err != nil {
		return fmt.Errorf("create co-located WorkerDaemon: %w", err)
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
	}

	srv, err := server.New(server.Config{
		PublicAddr:       cfg.PublicAddr,
		InternalAddr:     cfg.InternalAddr,
		APIToken:         cfg.APIToken,
		DevMode:          true,
		AllowHostSandbox: cfg.AllowHostSandbox,
		Backend:          server.NewCachingBackend(server.NewDaprBackend(cpClientProvider), server.StateCacheOptions{}),
		RelayBus:         relayBus,
		Workers:          adapter,
		BlobStore:        blobStore,
		BranchAnchorer:   gitAdapter,
		UIHandler:        resolveUIHandler(opts.UIHandler),
		RunDefaults: server.RunStartDefaults{
			RequiredArch:          platform.Key(),
			TargetPlatform:        &platform,
			StallTimeout:          cfg.StallTimeout,
			WatchdogCheckInterval: server.DefaultWatchdogCheckInterval,
		},
		RegisterInternal: func(svc common.Service) error {
			registerControlPlaneActors(svc, cpClientProvider, blobStore, filepath.Join(absStateDir, "bundle-cache"), cfg.SchedulerAlg, gitAdapter, wiring)
			return wd.RegisterHandlers(svc)
		},
	})
	if err != nil {
		return fmt.Errorf("create server: %w", err)
	}

	_, portStr, err := net.SplitHostPort(srv.InternalAddr())
	if err != nil {
		return fmt.Errorf("parse internal callback address %q: %w", srv.InternalAddr(), err)
	}
	internalPort, err := strconv.Atoi(portStr)
	if err != nil {
		return fmt.Errorf("parse internal callback port %q: %w", portStr, err)
	}

	mgr, err := daprhost.NewManager(daprhost.Options{
		StateDir:             filepath.Join(absStateDir, "dapr"),
		AppID:                "sofa-dev",
		AppPort:              internalPort,
		NameResolutionDBPath: filepath.Join(absStateDir, "nameresolution.db"),
	})
	if err != nil {
		return fmt.Errorf("create daprhost manager: %w", err)
	}
	srv.SetAppAPIToken(mgr.AppAPIToken())

	if err := srv.StartInternal(ctx); err != nil {
		return fmt.Errorf("start internal server: %w", err)
	}
	cleanupSrv := true
	defer func() {
		if cleanupSrv {
			_ = srv.Stop(context.Background())
		}
	}()

	cpClient, err := mgr.Start(ctx)
	if err != nil {
		return fmt.Errorf("start daprhost: %w", err)
	}
	cpClientRef.Store(&cpClient)
	restoreDaprEnv := setProcessEnv(map[string]string{
		"DAPR_GRPC_PORT": strconv.Itoa(mgr.GRPCPort()),
		"DAPR_API_TOKEN": mgr.DaprAPIToken(),
	})
	defer restoreDaprEnv()
	cleanupMgr := true
	defer func() {
		if cleanupMgr {
			_ = mgr.Stop(context.Background())
		}
	}()

	if err := wd.Start(ctx); err != nil {
		return fmt.Errorf("start co-located WorkerDaemon: %w", err)
	}
	cleanupWD := true
	defer func() {
		if cleanupWD {
			_ = wd.Stop(context.Background())
		}
	}()

	recCtx, recCancel := context.WithTimeout(ctx, 15*time.Second)
	_, recErr := run.NewOperatorClientStub(cpClient).RecoverActiveRuns(recCtx, &run.RecoverActiveRunsReq{Reason: "server-startup"})
	recCancel()
	if recErr != nil && cmd.ErrOrStderr() != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: RecoverActiveRuns on startup failed: %v\n", recErr)
	}

	if err := srv.StartPublic(ctx); err != nil {
		return fmt.Errorf("start public server: %w", err)
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "sofa server --dev listening on http://%s\n", srv.PublicAddr())

	<-ctx.Done()

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutCancel()

	cleanupWD = false
	cleanupSrv = false
	cleanupMgr = false
	// Ordered, lossless drain: stop new public work, stop local workers, drain async side effects,
	// then close the internal Dapr callback service and the sidecar.
	stopRelayBus := func() error {
		relayBus.Shutdown()
		return nil
	}
	return errors.Join(
		srv.StopPublic(shutCtx),
		wd.Stop(shutCtx),
		taskDispatcher.Shutdown(shutCtx),
		probeDispatcher.Shutdown(shutCtx),
		stopRelayBus(),
		srv.Stop(shutCtx),
		mgr.Stop(shutCtx),
	)
}

type distributedServerConfig struct {
	// AllowHostSandbox is the resolved control-plane policy for `runtime = "host"` sandboxes.
	AllowHostSandbox bool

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

func runDistributedServer(ctx context.Context, cmd *cobra.Command, opts Options, cfg distributedServerConfig) error {
	defaultBlobDir := ""
	bundleCacheRoot := ""
	if strings.TrimSpace(cfg.StateDir) != "" {
		absState, err := filepath.Abs(cfg.StateDir)
		if err != nil {
			return fmt.Errorf("resolve state-dir: %w", err)
		}
		if err := os.MkdirAll(absState, 0o700); err != nil {
			return fmt.Errorf("create state-dir %q: %w", absState, err)
		}
		defaultBlobDir = filepath.Join(absState, "blobs")
		bundleCacheRoot = filepath.Join(absState, "bundle-cache")
	}

	blobStore, err := openBlobStore(ctx, cfg.BlobFlags, defaultBlobDir)
	if err != nil {
		return fmt.Errorf("initialize BlobStore: %w", err)
	}

	// dapr/go-sdk's actor container activation calls the parameterless dapr.NewClient(),
	// which only reads the process environment, so the resolved sidecar endpoint and token
	// must be exported before the internal callback service starts.
	restoreDaprEnv := setProcessEnv(daprProcessEnvOverrides(cfg.DaprGRPCPort, cfg.DaprAPIToken))
	defer restoreDaprEnv()

	daprClient, err := connectExternalDaprClient(cfg.DaprGRPCPort)
	if err != nil {
		return fmt.Errorf("connect external Dapr sidecar: %w", err)
	}
	cleanupDaprClient := true
	defer func() {
		if cleanupDaprClient {
			daprClient.Close()
		}
	}()

	var cpClientRef atomic.Pointer[daprclient.Client]
	cpClientRef.Store(&daprClient)
	cpClientProvider := func() daprclient.Client {
		c := cpClientRef.Load()
		if c == nil {
			return nil
		}
		return *c
	}

	runtimeBin := strings.TrimSpace(cfg.RuntimeBin)
	if runtimeBin == "" {
		runtimeBin = "podman"
	}
	eng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{RuntimeBin: runtimeBin})
	platform := detectTargetPlatformBestEffort(ctx, eng)

	gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: lookupEnvFunc(opts)})
	relayBus, taskDispatcher, probeDispatcher, err := newControlPlaneWiring(cpClientProvider, gitAdapter)
	if err != nil {
		return err
	}
	wiring := controlPlaneWiring{
		relayPublisher:  relayBus,
		taskDispatcher:  taskDispatcher,
		probeDispatcher: probeDispatcher.dispatch,
	}

	srv, err := server.New(server.Config{
		PublicAddr:       cfg.PublicAddr,
		InternalAddr:     cfg.InternalAddr,
		APIToken:         cfg.APIToken,
		AppAPIToken:      cfg.AppAPIToken,
		DevMode:          false,
		AllowHostSandbox: cfg.AllowHostSandbox,
		Backend:          server.NewCachingBackend(server.NewDaprBackend(cpClientProvider), server.StateCacheOptions{}),
		RelayBus:         relayBus,
		Workers:          &daprControlPlaneAdapter{provider: cpClientProvider},
		BlobStore:        blobStore,
		BranchAnchorer:   gitAdapter,
		UIHandler:        resolveUIHandler(opts.UIHandler),
		RunDefaults: server.RunStartDefaults{
			RequiredArch:          platform.Key(),
			TargetPlatform:        &platform,
			StallTimeout:          cfg.StallTimeout,
			WatchdogCheckInterval: server.DefaultWatchdogCheckInterval,
		},
		RegisterInternal: func(svc common.Service) error {
			registerControlPlaneActors(svc, cpClientProvider, blobStore, bundleCacheRoot, cfg.SchedulerAlg, gitAdapter, wiring)
			return nil
		},
	})
	if err != nil {
		return fmt.Errorf("create server: %w", err)
	}

	if err := srv.StartInternal(ctx); err != nil {
		return fmt.Errorf("start internal server: %w", err)
	}
	cleanupSrv := true
	defer func() {
		if cleanupSrv {
			_ = srv.Stop(context.Background())
		}
	}()

	recCtx, recCancel := context.WithTimeout(ctx, 15*time.Second)
	_, recErr := run.NewOperatorClientStub(daprClient).RecoverActiveRuns(recCtx, &run.RecoverActiveRunsReq{Reason: "server-startup"})
	recCancel()
	if recErr != nil && cmd.ErrOrStderr() != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: RecoverActiveRuns on startup failed: %v\n", recErr)
	}

	if err := srv.StartPublic(ctx); err != nil {
		return fmt.Errorf("start public server: %w", err)
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "sofa server listening on http://%s\n", srv.PublicAddr())

	<-ctx.Done()

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutCancel()

	cleanupSrv = false
	cleanupDaprClient = false
	// Ordered, lossless drain: public port first, then async side effects, then the internal
	// Dapr callback service, and only then the sidecar connection that feeds it.
	stopRelayBus := func() error {
		relayBus.Shutdown()
		return nil
	}
	closeDaprClient := func() error {
		daprClient.Close()
		return nil
	}
	return errors.Join(
		srv.StopPublic(shutCtx),
		taskDispatcher.Shutdown(shutCtx),
		probeDispatcher.Shutdown(shutCtx),
		stopRelayBus(),
		srv.Stop(shutCtx),
		closeDaprClient(),
	)
}

// controlPlaneWiring bundles the async collaborators every control-plane Actor factory needs.
type controlPlaneWiring struct {
	relayPublisher  relay.Publisher
	taskDispatcher  run.TaskDispatcher
	probeDispatcher func([]registry.ProbeTargetSnapshot)
}

// daprActorInvoker adapts the Dapr client to relay.ActorInvoker so RelayBus can route outbox
// envelopes without importing the Dapr SDK itself.
type daprActorInvoker struct {
	provider func() daprclient.Client
}

func (i *daprActorInvoker) InvokeActor(ctx context.Context, actorType, actorID, method string, payload []byte) ([]byte, error) {
	client := i.provider()
	if client == nil {
		return nil, errors.New("cli: dapr client is not ready for InvokeActor")
	}
	resp, err := client.InvokeActor(ctx, &daprclient.InvokeActorRequest{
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

// daprRunCallbackInvoker delivers TaskDispatcher results back to a RunActor.
type daprRunCallbackInvoker struct {
	provider func() daprclient.Client
}

func (i *daprRunCallbackInvoker) stub(runID string) (*run.RunClientStub, error) {
	if strings.TrimSpace(runID) == "" {
		return nil, errors.New("cli: run callback is missing a run_id")
	}
	client := i.provider()
	if client == nil {
		return nil, errors.New("cli: dapr client is not ready for run callbacks")
	}
	return run.NewRunClientStub(runID, client), nil
}

func (i *daprRunCallbackInvoker) InvokeOnGitTaskResult(ctx context.Context, runID string, req *run.GitTaskResultReq) (*run.GitTaskResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		return nil, err
	}
	if stub.OnGitTaskResult == nil {
		return nil, fmt.Errorf("cli: run %q stub has no OnGitTaskResult callback", runID)
	}
	return stub.OnGitTaskResult(ctx, req)
}

func (i *daprRunCallbackInvoker) InvokeOnAfterStepResult(ctx context.Context, runID string, req *run.AfterStepResultNotification) (*run.OnAfterStepResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		return nil, err
	}
	if stub.OnAfterStepResult == nil {
		return nil, fmt.Errorf("cli: run %q stub has no OnAfterStepResult callback", runID)
	}
	return stub.OnAfterStepResult(ctx, req)
}

func (i *daprRunCallbackInvoker) InvokeOnTrapPollResult(ctx context.Context, runID string, req *run.TrapPollResultReq) (*run.TrapPollResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		return nil, err
	}
	if stub.OnTrapPollResult == nil {
		return nil, fmt.Errorf("cli: run %q stub has no OnTrapPollResult callback", runID)
	}
	return stub.OnTrapPollResult(ctx, req)
}

// daprProbeDispatcher runs registry SUSPECT probes out of the Actor turn. dispatch must return
// promptly because ProcessRegistryActor calls it after releasing its mutex but still inside its
// Dapr message loop.
type daprProbeDispatcher struct {
	provider func() daprclient.Client

	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func (d *daprProbeDispatcher) dispatch(targets []registry.ProbeTargetSnapshot) {
	if len(targets) == 0 {
		return
	}
	snapshot := make([]registry.ProbeTargetSnapshot, len(targets))
	copy(snapshot, targets)

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.wg.Add(1)
	d.mu.Unlock()

	go func() {
		defer d.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		d.report(ctx, snapshot)
	}()
}

func (d *daprProbeDispatcher) report(ctx context.Context, targets []registry.ProbeTargetSnapshot) {
	client := d.provider()
	if client == nil {
		return
	}
	results := make([]registry.ProbeResultItem, 0, len(targets))
	for _, target := range targets {
		item := registry.ProbeResultItem{
			ProcessID:           target.ProcessID,
			ProbeNonce:          target.ProbeNonce,
			SnapshotHeartbeated: target.SnapshotHeartbeated,
		}
		if err := d.ping(ctx, client, target); err != nil {
			item.ErrorMessage = err.Error()
		} else {
			item.Healthy = true
		}
		results = append(results, item)
	}
	payload, err := json.Marshal(registry.ReportProbeResultsReq{Results: results})
	if err != nil {
		return
	}
	// ClientStub does not expose ReportProbeResults, so invoke the actor RPC directly.
	_, _ = client.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: registry.ActorType,
		ActorID:   registry.GlobalActorID,
		Method:    "ReportProbeResults",
		Data:      payload,
	})
}

func (d *daprProbeDispatcher) ping(ctx context.Context, client daprclient.Client, target registry.ProbeTargetSnapshot) error {
	payload, err := json.Marshal(registry.PingRequest{ProcessID: target.ProcessID})
	if err != nil {
		return err
	}
	raw, err := client.InvokeMethodWithContent(ctx, target.AppID, "ping", "POST", &daprclient.DataContent{
		ContentType: "application/json",
		Data:        payload,
	})
	if err != nil {
		return err
	}
	var resp registry.PingResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("decode ping response from %s: %w", target.AppID, err)
	}
	if !resp.OK || resp.ProcessID != target.ProcessID {
		return fmt.Errorf("ping mismatch from %s: ok=%v got_process_id=%q want=%q",
			target.AppID, resp.OK, resp.ProcessID, target.ProcessID)
	}
	return nil
}

// Shutdown fences new probe dispatches and waits for the in-flight ones within ctx.
func (d *daprProbeDispatcher) Shutdown(ctx context.Context) error {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()

	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("cli: probe dispatcher shutdown: %w", ctx.Err())
	}
}

// drainableTaskDispatcher adapts run.TaskDispatcher to a context-bounded shutdown without editing
// the actor package: it fences new admissions, drains admitted submissions, then joins inner work.
type drainableTaskDispatcher struct {
	inner *run.DefaultTaskDispatcher

	mu     sync.RWMutex
	closed bool
	wg     sync.WaitGroup
}

func (d *drainableTaskDispatcher) admit() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return false
	}
	d.wg.Add(1)
	return true
}

func (d *drainableTaskDispatcher) DispatchGitOp(ctx context.Context, req run.GitTaskRequest) {
	if !d.admit() {
		return
	}
	defer d.wg.Done()
	d.inner.DispatchGitOp(ctx, req)
}

func (d *drainableTaskDispatcher) DispatchAfterStep(ctx context.Context, req run.AfterStepTaskRequest) {
	if !d.admit() {
		return
	}
	defer d.wg.Done()
	d.inner.DispatchAfterStep(ctx, req)
}

func (d *drainableTaskDispatcher) DispatchTrapPoll(ctx context.Context, req run.TrapPollTaskRequest) {
	if !d.admit() {
		return
	}
	defer d.wg.Done()
	d.inner.DispatchTrapPoll(ctx, req)
}

// Shutdown fences new dispatches, waits for admitted submissions, then joins the inner work queue.
func (d *drainableTaskDispatcher) Shutdown(ctx context.Context) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.mu.Unlock()

	admitted := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(admitted)
	}()
	select {
	case <-admitted:
	case <-ctx.Done():
		return fmt.Errorf("cli: task dispatcher admission drain: %w", ctx.Err())
	}

	drained := make(chan struct{})
	go func() {
		d.inner.Wait()
		close(drained)
	}()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("cli: task dispatcher work drain: %w", ctx.Err())
	}
}

// newControlPlaneWiring builds the one relay bus / task dispatcher / probe dispatcher triple that
// both server modes inject into every control-plane Actor factory.
func newControlPlaneWiring(
	cpClientProvider func() daprclient.Client,
	gitAdapter git.Adapter,
) (*relay.DaprRelayBus, *drainableTaskDispatcher, *daprProbeDispatcher, error) {
	relayBus, err := relay.NewDaprRelayBus(func() relay.EventPublisher {
		client := cpClientProvider()
		if client == nil {
			return nil
		}
		return client
	}, &daprActorInvoker{provider: cpClientProvider})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create relay bus: %w", err)
	}
	tasks := &drainableTaskDispatcher{inner: run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
		GitAdapter:       gitAdapter,
		ConfigManager:    run.NewDaprConfigManager(cpClientProvider),
		ActionDispatcher: run.NewDaprWorkerActionDispatcher(cpClientProvider),
		ProcessLister:    run.NewDaprProcessLister(cpClientProvider),
		Callbacks:        &daprRunCallbackInvoker{provider: cpClientProvider},
	})}
	probes := &daprProbeDispatcher{provider: cpClientProvider}
	return relayBus, tasks, probes, nil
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
		return registry.NewProcessRegistryActor(registry.Options{
			ClientProvider:  cpClientProvider,
			SchedulerAlg:    wontonsched.ScoringStrategy(schedulerAlg),
			RelayPublisher:  wiring.relayPublisher,
			ProbeDispatcher: wiring.probeDispatcher,
		})
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return node.NewNodeActor(node.Options{
			ClientProvider: cpClientProvider,
			BlobStore:      blobStore,
			RelayPublisher: wiring.relayPublisher,
		})
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return merge.NewMergeActor(merge.Options{
			ClientProvider: cpClientProvider,
			BlobStore:      blobStore,
			RelayPublisher: wiring.relayPublisher,
		})
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return run.NewOperatorActor(run.OperatorOptions{
			ClientProvider: cpClientProvider,
			RelayPublisher: wiring.relayPublisher,
		})
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return run.NewRunActor(run.RunOptions{
			ClientProvider:  cpClientProvider,
			BlobStore:       blobStore,
			BundleCacheRoot: bundleCacheRoot,
			GitAdapter:      gitAdapter,
			RelayPublisher:  wiring.relayPublisher,
			TaskDispatcher:  wiring.taskDispatcher,
		})
	})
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
