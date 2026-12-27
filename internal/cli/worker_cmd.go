package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	daprhttp "github.com/dapr/go-sdk/service/http"
	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/sysinfo"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	githosthelper "github.com/lonegunmanb/sofa/pkg/hosthelper/git"
	"github.com/spf13/cobra"
)

type workerCommandConfig struct {
	listen         string
	appID          string
	appAPIToken    string
	daprGRPCPort   string
	maxConcurrency int
	pluginDir      string
	stateDir       string
	tempDir        string
	runtimeBin     string
	memoryReserve  string
	cpuReserve     string
	metaFlags      []string
	ignoredGPUIDs  []string
	disableGPU     bool
	allowHost      bool
	advertiseIP    string
	nestedVirt     string
	taintFlags     []string
	bf             blobStoreFlags
}

type workerStartup struct {
	capacityFlags hostCapacityFlags
	taints        []string
	host          resolvedHostCapacity
	listen        string
	appID         string
	appToken      string
	grpcPort      string
	daprAPIToken  string
	toolCacheDir  string
	tempDir       string
}

func newWorkerCommand(opts Options) *cobra.Command {
	cfg := &workerCommandConfig{}
	cmd := &cobra.Command{
		Use:   "worker",
		Short: "Run a standalone sofa compute worker daemon",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			return runWorkerCommand(command, opts, cfg)
		},
	}

	cmd.Flags().StringVar(&cfg.listen, "listen", "", "internal Dapr callback listen address (default 127.0.0.1:50051 or 127.0.0.1:$APP_PORT)")
	cmd.Flags().StringVar(&cfg.appID, "app-id", "", "Dapr App ID (env: APP_ID; defaults to sofa-worker-<process_id>)")
	cmd.Flags().StringVar(&cfg.appAPIToken, "app-api-token", "", "Dapr internal callback token (env: APP_API_TOKEN)")
	cmd.Flags().StringVar(&cfg.daprGRPCPort, "dapr-grpc-port", "", "external Dapr sidecar gRPC port (env: DAPR_GRPC_PORT)")
	cmd.Flags().IntVar(&cfg.maxConcurrency, "max-concurrency", registry.DefaultWorkerMaxConcurrency, "maximum concurrent node tasks")
	cmd.Flags().StringVar(&cfg.pluginDir, "plugin-dir", "", "local harness plugin discovery directory")
	cmd.Flags().StringVar(&cfg.stateDir, "state-dir", "", "optional worker state/cache directory")
	cmd.Flags().StringVar(&cfg.tempDir, "temp-dir", "", "temporary workspace root")
	cmd.Flags().StringVar(&cfg.runtimeBin, "runtime-bin", "", "explicit container runtime CLI binary override (defaults to dynamic dispatch per sandbox.runtime)")
	cmd.Flags().StringVar(&cfg.memoryReserve, "memory-reserve", "", "memory reserved for the host; auto: min(1GiB, 10% of total RAM)")
	cmd.Flags().StringVar(&cfg.cpuReserve, "cpu-reserve", "0", "cpu cores reserved for the host (decimal, e.g. 0.5)")
	cmd.Flags().StringArrayVar(&cfg.metaFlags, "meta", nil, "node label key=value (repeatable)")
	cmd.Flags().StringSliceVar(&cfg.ignoredGPUIDs, "ignored-gpu-ids", nil, "GPU device UUIDs to skip, comma-separated or repeated (case-insensitive)")
	cmd.Flags().BoolVar(&cfg.disableGPU, "disable-gpu", false, "run as a CPU-only node: skip GPU probing and the NVIDIA CDI startup check")
	cmd.Flags().BoolVar(&cfg.allowHost, "allow-host-sandbox", false, `accept "sandbox { runtime = \"host\" }" work on this machine (advertised as "host" in the runtime capability; the control plane must also allow it)`)
	cmd.Flags().StringVar(&cfg.advertiseIP, "advertise-ip", "", "IP address advertised to the control plane and UI (overrides auto-detection; env SOFA_WORKER_ADVERTISE_IP)")
	cmd.Flags().StringVar(&cfg.nestedVirt, "nested-virt", "", "Host nested virtualization capability override (auto, true, or false; env SOFA_WORKER_NESTED_VIRT)")
	cmd.Flags().StringSliceVar(&cfg.taintFlags, "taint", nil, "startup taint for this worker (repeatable or comma-separated; env SOFA_WORKER_TAINTS)")
	bindBlobStoreFlags(cmd, &cfg.bf)
	return cmd
}

func runWorkerCommand(command *cobra.Command, opts Options, cfg *workerCommandConfig) error {
	ctx := command.Context()
	startup, err := resolveWorkerStartup(ctx, command, opts, *cfg)
	if err != nil {
		return err
	}
	blobStore, err := openWorkerBlobStore(ctx, command, cfg.bf, cfg.stateDir)
	if err != nil {
		return err
	}

	// dapr/go-sdk's internal client factory only reads the process environment, so export the
	// resolved sidecar endpoint/token for the worker's lifetime.
	restoreDaprEnv := setProcessEnv(daprProcessEnvOverrides(startup.grpcPort, startup.daprAPIToken))
	defer restoreDaprEnv()

	daprClient, err := connectExternalDaprClient(startup.grpcPort)
	if err != nil {
		return fmt.Errorf("connect external Dapr sidecar: %w", err)
	}
	defer daprClient.Close()
	return startStandaloneWorker(ctx, command, cfg, startup, blobStore, newWorkerCPClientProvider(&daprClient))
}

func newWorkerCPClientProvider(client *daprclient.Client) func() daprclient.Client {
	var cpClientRef atomic.Pointer[daprclient.Client]
	cpClientRef.Store(client)
	return func() daprclient.Client {
		c := cpClientRef.Load()
		if c == nil {
			return nil
		}
		return *c
	}
}

func startStandaloneWorker(
	ctx context.Context,
	command *cobra.Command,
	cfg *workerCommandConfig,
	startup *workerStartup,
	blobStore blob.Store,
	cpClientProvider func() daprclient.Client,
) error {
	maxConcurrency := cfg.maxConcurrency
	if maxConcurrency <= 0 {
		maxConcurrency = registry.DefaultWorkerMaxConcurrency
	}
	rtBin := strings.TrimSpace(cfg.runtimeBin)
	containerEng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{
		RuntimeBin:  rtBin,
		TLSTempRoot: startup.tempDir,
	})
	eng := devSandboxEngine(containerEng)
	platform := detectTargetPlatformBestEffort(ctx, containerEng)
	processID := uuid.NewString()
	appID := strings.TrimSpace(startup.appID)
	if appID == "" {
		appID = strings.TrimSpace(cfg.appID)
	}
	if appID == "" {
		if envAppID, ok := os.LookupEnv("APP_ID"); ok {
			appID = strings.TrimSpace(envAppID)
		}
	}
	if appID == "" {
		appID = "sofa-worker-" + processID
	}

	runtimeOpts := workerRuntimeOptions{
		ProcessID:              processID,
		AppID:                  appID,
		DevMode:                false,
		AllowHostSandbox:       cfg.allowHost,
		MaxConcurrency:         maxConcurrency,
		Arch:                   platform.Key(),
		InitialTaints:          startup.taints,
		TotalMilliCPU:          startup.host.Capacity.TotalMilliCPU,
		AllocatableMilliCPU:    startup.host.Capacity.AllocatableMilliCPU,
		TotalMemoryBytes:       startup.host.Capacity.TotalMemoryBytes,
		AllocatableMemoryBytes: startup.host.Capacity.AllocatableMemoryBytes,
		Attributes:             startup.host.Attributes,
		Devices:                startup.host.Devices,
		DeviceProbe:            deviceHealthProbe(startup.capacityFlags, startup.host.Devices),
		Warnf:                  daemonWarnf(command, "sofa worker"),
		ToolCacheDir:           startup.toolCacheDir,
		BlobStore:              blobStore,
		TaskBlobStore:          newEnvTaskBlobStoreResolverWithProvider(os.LookupEnv, cpClientProvider),
		SandboxEngine:          eng,
		TempDir:                startup.tempDir,
		PluginDir:              strings.TrimSpace(cfg.pluginDir),
		Registry:               nibworker.DaprRegistryClient{ClientProvider: cpClientProvider},
		Tasks:                  nibworker.DaprTaskClient{ClientProvider: cpClientProvider},
		SidecarEventSink:       nibworker.DaprSidecarEventSink{ClientProvider: cpClientProvider},
		SecretResolver: configBackedSecretResolver{
			clientProvider: cpClientProvider,
			lookupEnv:      os.LookupEnv,
			authorizer:     embeddedSecretAuthorizer(),
		},
		HostHelpers: defaultWorkerHostHelpers(),
	}
	wd, err := workerDaemonNew(runtimeOpts)
	if err != nil {
		return fmt.Errorf("create TaskWorker: %w", err)
	}
	return serveStandaloneWorker(ctx, command, wd, startup.listen, startup.appToken, maxConcurrency)
}

func defaultWorkerHostHelpers() map[string]nibworker.HostHelperRegistration {
	return map[string]nibworker.HostHelperRegistration{
		githosthelper.HelperName: {
			Scopes: []string{model.SecretScopeGitCredHelper},
			Helper: githosthelper.New(),
		},
	}
}

type standaloneWorkerWait struct {
	registered     bool
	workerReturned bool
	svcReturned    bool
	runErr         error
}

func waitForStandaloneWorkerReady(
	ctx context.Context,
	wd *nibworker.TaskWorker,
	svcErrCh, workerErrCh <-chan error,
) standaloneWorkerWait {
	var state standaloneWorkerWait
	for ctx.Err() == nil && !state.svcReturned && state.runErr == nil {
		select {
		case <-ctx.Done():
			return state
		case <-wd.Ready():
			state.registered = true
			return state
		case err := <-svcErrCh:
			state.svcReturned = true
			if err != nil {
				state.runErr = fmt.Errorf("worker callback server exited: %w", err)
			}
			return state
		case err := <-workerErrCh:
			state.workerReturned = true
			if err != nil {
				state.runErr = fmt.Errorf("start TaskWorker: %w", err)
			}
			return state
		}
	}
	return state
}

func awaitStandaloneWorkerShutdown(
	ctx context.Context, svcErrCh, workerErrCh <-chan error,
) (workerReturned, svcReturned bool, runErr error) {
	select {
	case <-ctx.Done():
	case err := <-svcErrCh:
		svcReturned = true
		if err != nil {
			runErr = fmt.Errorf("worker callback server exited: %w", err)
		}
	case err := <-workerErrCh:
		workerReturned = true
		if err != nil {
			runErr = fmt.Errorf("start TaskWorker: %w", err)
		}
	}
	return workerReturned, svcReturned, runErr
}

func serveStandaloneWorker(
	ctx context.Context,
	command *cobra.Command,
	wd *nibworker.TaskWorker,
	listen, appToken string,
	maxConcurrency int,
	oneShot ...*workerOneShotRoutes,
) error {
	mux := wd.MuxWithAppToken(appToken)
	for _, routes := range oneShot {
		routes.register(mux)
	}
	svc := daprhttp.NewServiceWithMux(listen, mux)

	svcErrCh := make(chan error, 1)
	go func() {
		err := svc.Start()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			svcErrCh <- err
		}
		close(svcErrCh)
	}()

	workerErrCh := make(chan error, 1)
	go func() { workerErrCh <- wd.Start(ctx) }()

	state := waitForStandaloneWorkerReady(ctx, wd, svcErrCh, workerErrCh)
	if state.registered && state.runErr == nil && ctx.Err() == nil {
		_, _ = fmt.Fprintf(command.OutOrStdout(), "sofa worker listening on %s (process_id=%s, app_id=%s, max_concurrency=%d)\n",
			listen, wd.ProcessID(), wd.AppID(), maxConcurrency)
		workerReturned, svcReturned, runErr := awaitStandaloneWorkerShutdown(ctx, svcErrCh, workerErrCh)
		state.workerReturned = state.workerReturned || workerReturned
		state.svcReturned = state.svcReturned || svcReturned
		if state.runErr == nil {
			state.runErr = runErr
		}
	}

	wd.Stop()
	if !state.workerReturned {
		select {
		case err := <-workerErrCh:
			if state.runErr == nil && err != nil {
				state.runErr = fmt.Errorf("start TaskWorker: %w", err)
			}
		case <-time.After(2 * time.Second):
		}
	}
	if state.svcReturned {
		return state.runErr
	}
	return errors.Join(state.runErr, svc.Stop())
}

func resolveWorkerStartup(ctx context.Context, command *cobra.Command, opts Options, cfg workerCommandConfig) (*workerStartup, error) {
	lookup := lookupEnvFunc(opts)
	// An operator-supplied IP must fail as a usage error before any Dapr, blob store, or state-dir
	// work; only auto-detection is allowed to degrade to a warning.
	advertiseIP, err := ResolveWorkerAdvertiseIP(cfg.advertiseIP, lookup)
	if err != nil {
		return nil, &usageError{err: err}
	}
	nestedVirt, err := ResolveWorkerNestedVirt(cfg.nestedVirt, lookup)
	if err != nil {
		return nil, &usageError{err: err}
	}
	// Startup taints are validated before Dapr, the BlobStore or the state dir are touched: an unset
	// shell variable must never silently boot an untainted worker.
	taints, err := ResolveWorkerTaints(cfg.taintFlags, command.Flags().Changed("taint"), lookup)
	if err != nil {
		return nil, &usageError{err: err}
	}
	capacityFlags := hostCapacityFlags{
		MemoryReserve:    cfg.memoryReserve,
		CPUReserve:       cfg.cpuReserve,
		Meta:             cfg.metaFlags,
		IgnoredGPUIDs:    cfg.ignoredGPUIDs,
		DisableGPU:       cfg.disableGPU,
		AllowHostSandbox: cfg.allowHost,
		AdvertiseIP:      advertiseIP,
		NestedVirtMode:   nestedVirt,
		Reader:           opts.HostReader,
	}
	host, err := resolveHostCapacity(ctx, capacityFlags)
	if err != nil {
		return nil, err
	}
	if host.Warning != "" && command.ErrOrStderr() != nil {
		_, _ = fmt.Fprintf(command.ErrOrStderr(), "sofa worker: warning: %s\n", host.Warning)
	}
	listen, appID, appToken, grpcPort, daprAPIToken := resolveWorkerEndpoints(cfg, lookup)
	toolCacheDir, tempDir, err := prepareWorkerDirs(cfg.stateDir, cfg.tempDir)
	if err != nil {
		return nil, err
	}
	return &workerStartup{
		capacityFlags: capacityFlags,
		taints:        taints,
		host:          host,
		listen:        listen,
		appID:         appID,
		appToken:      appToken,
		grpcPort:      grpcPort,
		daprAPIToken:  daprAPIToken,
		toolCacheDir:  toolCacheDir,
		tempDir:       tempDir,
	}, nil
}

func resolveWorkerEndpoints(cfg workerCommandConfig, lookup func(string) (string, bool)) (listen, appID, appToken, grpcPort, daprAPIToken string) {
	listen = strings.TrimSpace(cfg.listen)
	if listen == "" {
		if port := envOrDefault(lookup, "APP_PORT", ""); port != "" {
			listen = "127.0.0.1:" + port
		} else {
			listen = "127.0.0.1:50051"
		}
	}
	appID = strings.TrimSpace(cfg.appID)
	if appID == "" {
		appID = envOrDefault(lookup, "APP_ID", "")
	}
	appToken = strings.TrimSpace(cfg.appAPIToken)
	if appToken == "" {
		appToken = envOrDefault(lookup, "APP_API_TOKEN", "")
	}
	grpcPort = strings.TrimSpace(cfg.daprGRPCPort)
	if grpcPort == "" {
		grpcPort = envOrDefault(lookup, "DAPR_GRPC_PORT", "")
	}
	return listen, appID, appToken, grpcPort, envOrDefault(lookup, "DAPR_API_TOKEN", "")
}

func prepareWorkerDirs(stateDir, tempDir string) (toolCacheDir, resolvedTempDir string, err error) {
	resolvedTempDir = strings.TrimSpace(tempDir)
	if strings.TrimSpace(stateDir) == "" {
		return "", resolvedTempDir, nil
	}
	absState, err := filepath.Abs(stateDir)
	if err != nil {
		return "", "", fmt.Errorf("resolve state-dir: %w", err)
	}
	if err := os.MkdirAll(absState, 0o700); err != nil {
		return "", "", fmt.Errorf("create state-dir %q: %w", absState, err)
	}
	toolCacheDir = filepath.Join(absState, "tool-cache")
	if resolvedTempDir == "" {
		resolvedTempDir = filepath.Join(absState, "worker-tmp")
	}
	return toolCacheDir, resolvedTempDir, nil
}

func openWorkerBlobStore(ctx context.Context, command *cobra.Command, bf blobStoreFlags, stateDir string) (blob.Store, error) {
	// A global store exists only when the operator asked for one. --state-dir alone never implies
	// <state-dir>/blobs: standalone workers default to zero-credential mode with one presigned
	// store per task.
	explicit, defaultDir := resolveWorkerBlobFlags(bf, stateDir)
	if !explicit {
		_, _ = fmt.Fprintln(command.OutOrStdout(),
			"sofa worker: zero-credential mode — per-task presigned blob stores (pass --blob-dir or --s3-bucket to configure a global store)")
		return nil, nil
	}
	opened, err := openBlobStore(ctx, bf, defaultDir)
	if err != nil {
		return nil, fmt.Errorf("initialize BlobStore: %w", err)
	}
	return opened, nil
}

// EnvWorkerAdvertiseIP is the environment twin of --advertise-ip.
const EnvWorkerAdvertiseIP = "SOFA_WORKER_ADVERTISE_IP"

// EnvWorkerTaints is the environment twin of --taint.
const EnvWorkerTaints = "SOFA_WORKER_TAINTS"

// ResolveWorkerTaints applies the documented taint precedence: an explicit --taint (even an
// empty one) beats SOFA_WORKER_TAINTS, which beats no taints at all. Parsing is Fail-Closed: an
// explicitly declared set may never contain an empty token, because that turns a shell typo
// (`--taint "$UNSET"`) into a silently untainted production worker. A blank environment value is
// indistinguishable from unset and therefore means "no startup taints".
func ResolveWorkerTaints(flagValues []string, flagChanged bool, lookup func(string) (string, bool)) ([]string, error) {
	if flagChanged {
		if len(flagValues) == 0 {
			return nil, errors.New("--taint requires at least one taint token")
		}
		return parseWorkerTaintValues(flagValues, "--taint")
	}
	if lookup == nil {
		return nil, nil
	}
	raw, ok := lookup(EnvWorkerTaints)
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	return parseWorkerTaintValues([]string{raw}, EnvWorkerTaints)
}

// parseWorkerTaintValues splits repeated and comma-separated declarations, rejecting every empty
// segment before handing the tokens to the frozen taint grammar/limit validator.
func parseWorkerTaintValues(raw []string, source string) ([]string, error) {
	tokens := make([]string, 0, len(raw))
	for _, value := range raw {
		for _, part := range strings.Split(value, ",") {
			token := strings.TrimSpace(part)
			if token == "" {
				return nil, fmt.Errorf("%s contains an empty taint token: refusing to start with an ambiguous taint set", source)
			}
			tokens = append(tokens, token)
		}
	}
	normalized, err := spec.NormalizeTaintSet(tokens)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	return normalized, nil
}

// ResolveWorkerAdvertiseIP applies the documented precedence: an explicit flag beats the
// environment, which beats auto-detection. Only an operator-supplied value is validated here;
// auto-detection failures stay non-fatal warnings inside sysinfo.Probe.
func ResolveWorkerAdvertiseIP(flagValue string, lookup func(string) (string, bool)) (string, error) {
	if flag := strings.TrimSpace(flagValue); flag != "" {
		normalized, err := sysinfo.NormalizeAdvertiseIP(flag)
		if err != nil {
			return "", fmt.Errorf("invalid --advertise-ip %q: %w", flag, err)
		}
		return normalized, nil
	}
	if lookup == nil {
		return "", nil
	}
	raw, ok := lookup(EnvWorkerAdvertiseIP)
	if !ok || strings.TrimSpace(raw) == "" {
		return "", nil
	}
	normalized, err := sysinfo.NormalizeAdvertiseIP(raw)
	if err != nil {
		return "", fmt.Errorf("invalid %s %q: %w", EnvWorkerAdvertiseIP, strings.TrimSpace(raw), err)
	}
	return normalized, nil
}

// EnvWorkerNestedVirt is the environment twin of --nested-virt.
const EnvWorkerNestedVirt = "SOFA_WORKER_NESTED_VIRT"

// ResolveWorkerNestedVirt applies the documented precedence: an explicit flag beats the
// environment, which beats auto-detection.
func ResolveWorkerNestedVirt(flagValue string, lookup func(string) (string, bool)) (sysinfo.NestedVirtMode, error) {
	if flag := strings.TrimSpace(flagValue); flag != "" {
		mode, err := sysinfo.ParseNestedVirtMode(flag)
		if err != nil {
			return "", fmt.Errorf("invalid --nested-virt %q: %w", flag, err)
		}
		return mode, nil
	}
	if lookup == nil {
		return sysinfo.NestedVirtAuto, nil
	}
	raw, ok := lookup(EnvWorkerNestedVirt)
	if !ok || strings.TrimSpace(raw) == "" {
		return sysinfo.NestedVirtAuto, nil
	}
	mode, err := sysinfo.ParseNestedVirtMode(raw)
	if err != nil {
		return "", fmt.Errorf("invalid %s %q: %w", EnvWorkerNestedVirt, strings.TrimSpace(raw), err)
	}
	return mode, nil
}

// resolveWorkerBlobFlags decides whether `sofa worker` builds a single global blob store.
// Only an explicit blob flag (--blob-dir or --s3-bucket) enables one; --state-dir alone
// keeps the worker in zero-credential mode and must never create <state-dir>/blobs.
func resolveWorkerBlobFlags(bf blobStoreFlags, stateDir string) (explicit bool, defaultDir string) {
	_ = stateDir // state-dir only ever holds tool-cache and worker-tmp.
	if strings.TrimSpace(bf.S3Bucket) != "" {
		return true, ""
	}
	if dir := strings.TrimSpace(bf.BlobDir); dir != "" {
		return true, dir
	}
	return false, ""
}

// workerRuntimeOptions carries the resolved worker configuration from both the standalone
// `sofa worker` CLI and the embedded `sofa server --dev` work plane into TaskWorker construction.
// It remains injectable so startup tests can capture resolved capacity/labels without a live Dapr
// sidecar while production code always builds a real nib TaskWorker.
type workerRuntimeOptions struct {
	ProcessID              string
	AppID                  string
	DevMode                bool
	AllowHostSandbox       bool
	MaxConcurrency         int
	Arch                   string
	InitialTaints          []string
	TotalMilliCPU          int64
	AllocatableMilliCPU    int64
	TotalMemoryBytes       uint64
	AllocatableMemoryBytes uint64
	Attributes             map[string]string
	Devices                []wontonsched.NodeDeviceGroup
	DeviceProbe            func(context.Context) ([]wontonsched.NodeDeviceGroup, error)
	DeviceHealthInterval   time.Duration
	Warnf                  func(format string, args ...any)
	ToolCacheDir           string
	BlobStore              blob.Store
	TaskBlobStore          func(ctx context.Context, runID, nodeAddr string, epoch uint64) (blob.Store, error)
	SandboxEngine          sandboxruntime.Engine
	TempDir                string
	PluginDir              string
	Executors              nibexecutor.ExecutorRegistry
	Registry               nibworker.RegistryClient
	Tasks                  nibworker.TaskClient
	SecretResolver         secrets.SecretResolver
	HostHelpers            map[string]nibworker.HostHelperRegistration
	SidecarOpener          nibworker.SidecarOpener
	SidecarEventSink       nibworker.SidecarEventSink
	ActionGitHubAPIBase    string
	ActionHTTPClient       *http.Client
}

// WorkerRuntimeOptions is the exported alias of the canonical runtime option set used to assemble
// a production TaskWorker without legacy daemons.
type WorkerRuntimeOptions = workerRuntimeOptions

// NewTaskWorkerFromRuntimeOptions builds the production canonical TaskWorker and registers the
// execute_action and poll_trap callback routes on its router.
func NewTaskWorkerFromRuntimeOptions(opts WorkerRuntimeOptions) (*nibworker.TaskWorker, error) {
	return newTaskWorkerFromRuntimeOptions(opts)
}

// RegisterCanonicalWorkerRoutes installs the production execute_action and poll_trap callback
// routes on an already-built TaskWorker.
func RegisterCanonicalWorkerRoutes(worker *nibworker.TaskWorker, opts WorkerRuntimeOptions) {
	if worker == nil {
		return
	}
	worker.RegisterRoutes(newWorkerOneShotRoutes(opts, worker).register)
}

func newTaskWorkerFromRuntimeOptions(opts workerRuntimeOptions) (*nibworker.TaskWorker, error) {
	executors := opts.Executors
	if executors == nil {
		var err error
		executors, err = buildSofaRuntimeExecutors(
			opts.SandboxEngine,
			opts.PluginDir,
			opts.TempDir,
			opts.ToolCacheDir,
			runner.NibSidecarEventSink{Sink: opts.SidecarEventSink},
		)
		if err != nil {
			return nil, err
		}
	}
	sidecarOpener := opts.SidecarOpener
	if sidecarOpener == nil {
		sidecarOpener = buildWorkerSidecarOpener(executors, opts.ToolCacheDir)
	}
	processID := strings.TrimSpace(opts.ProcessID)
	if processID == "" {
		processID = uuid.NewString()
	}
	appID := strings.TrimSpace(opts.AppID)
	if appID == "" {
		appID = "sofa-worker-" + processID
	}
	taskBlobStore := opts.TaskBlobStore
	if taskBlobStore == nil {
		taskBlobStore = newEnvTaskBlobStoreResolver(os.LookupEnv)
	}
	workerOpts := nibworker.Options{
		ProcessID:        processID,
		AppID:            appID,
		Executors:        executors,
		SidecarOpener:    sidecarOpener,
		SidecarEventSink: opts.SidecarEventSink,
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

func buildSofaRuntimeExecutors(
	engine sandboxruntime.Engine,
	pluginDir, tempRoot, toolCacheDir string,
	eventSinks ...runner.SidecarEventSink,
) (*nibexecutor.BuiltinExecutor, error) {
	registry := nibexecutor.NewBuiltinExecutor()
	workerExecutor := &runner.SofaWorkerExecutor{SandboxEngine: engine}
	if len(eventSinks) > 0 && eventSinks[0] != nil {
		workerExecutor.SidecarEventSink = eventSinks[0]
	}
	if cacheDir := strings.TrimSpace(toolCacheDir); cacheDir != "" {
		workerExecutor.SessionLauncher = newWorkerSessionLauncher(cacheDir, 2*time.Minute)
	}
	if trimmed := strings.TrimSpace(pluginDir); trimmed != "" {
		workerExecutor.LookupEnv = func(name string) (string, bool) {
			if name == "SOFA_PLUGIN_DIR" {
				return trimmed, true
			}
			return "", false
		}
	}
	workerExecutor.SidecarOpener = newSofaSidecarOpener(workerExecutor.SessionLauncher)
	var worker nibexecutor.TaskExecutor = workerExecutor
	if root := strings.TrimSpace(tempRoot); root != "" {
		worker = &embeddedTempRootExecutor{inner: workerExecutor, tempRoot: root}
	}
	if err := registry.Register(runner.SofaWorkerExecutorName, worker); err != nil {
		return nil, err
	}
	mergeExecutor := &runner.SofaMergeTaskExecutor{SandboxEngine: engine}
	if err := registry.Register(runner.SofaMergeExecutorName, mergeExecutor); err != nil {
		return nil, err
	}
	return registry, nil
}

// newSofaSidecarOpener builds the active sidecar opener shared by the embedded dev server and the
// standalone worker. When the worker already owns a session launcher it is reused for container
// sidecars; HostLauncher stays unset so SidecarExecutor.hostLauncher() keeps its
// GIT_OPTIONAL_LOCKS=0 isolation. A nil launcher (for example `sofa server --dev` or a worker
// without --state-dir) still yields a live opener instead of ClosedSidecarOpener.
func newSofaSidecarOpener(sessionLauncher runner.SessionLauncher) *runner.SofaSidecarOpener {
	executor := &runner.SidecarExecutor{
		Installer:    harnessinstaller.NewInstaller(),
		StartTimeout: 2 * time.Minute,
	}
	if sessionLauncher != nil {
		executor.ContainerLauncher = sessionLauncher
	}
	return &runner.SofaSidecarOpener{Executor: executor}
}

func newWorkerSessionLauncher(toolCacheDir string, startTimeout time.Duration) runner.SessionLauncher {
	return devSessionLauncher(harnessinstaller.NewInstaller(), toolCacheDir, startTimeout)
}

func buildWorkerSidecarOpener(executors nibexecutor.ExecutorRegistry, toolCacheDir string) nibworker.SidecarOpener {
	launcher := workerSidecarLauncher(executors, toolCacheDir)
	sidecarExecutor := &runner.SidecarExecutor{
		ContainerLauncher: launcher,
		HostLauncher:      launcher,
		Installer:         harnessinstaller.NewInstaller(),
		StartTimeout:      2 * time.Minute,
	}
	return &runner.SofaSidecarBridge{Opener: &runner.SofaSidecarOpener{Executor: sidecarExecutor}}
}

func workerSidecarLauncher(executors nibexecutor.ExecutorRegistry, toolCacheDir string) runner.SessionLauncher {
	if executors != nil {
		if exec, ok := executors.Lookup(runner.SofaWorkerExecutorName); ok {
			if workerExecutor, found := unwrapSofaWorkerExecutor(exec); found && workerExecutor.SessionLauncher != nil {
				return workerExecutor.SessionLauncher
			}
		}
	}
	return newWorkerSessionLauncher(toolCacheDir, 2*time.Minute)
}

func unwrapSofaWorkerExecutor(exec nibexecutor.TaskExecutor) (*runner.SofaWorkerExecutor, bool) {
	switch typed := exec.(type) {
	case *runner.SofaWorkerExecutor:
		return typed, typed != nil
	case *embeddedTempRootExecutor:
		if typed == nil {
			return nil, false
		}
		return unwrapSofaWorkerExecutor(typed.inner)
	default:
		return nil, false
	}
}

// workerDaemonNew makes TaskWorker construction injectable so startup tests can capture the
// resolved capacity/labels without a live Dapr sidecar.
var workerDaemonNew = NewTaskWorkerFromRuntimeOptions

// hostCapacityFlags are the startup knobs that shape the reported node capacity.
type hostCapacityFlags struct {
	MemoryReserve    string
	CPUReserve       string
	Meta             []string
	AllowHostSandbox bool
	// IgnoredGPUIDs skips probed GPU device instances by index/UUID (case-insensitive).
	IgnoredGPUIDs []string
	// DisableGPU turns the node CPU-only: no GPU probe, no CDI validation, no health re-probe.
	DisableGPU bool
	// CDIDegrade downgrades a missing NVIDIA CDI spec to a warning plus CPU-only devices.
	// The zero value is strict, so `sofa worker` fails and only `sofa server --dev` degrades.
	CDIDegrade bool
	// CDISearchDirs overrides the CDI spec lookup directories. Empty uses hostCDISearchDirs.
	CDISearchDirs []string
	// AdvertiseIP is the already-validated operator IP override. Empty means auto-detect.
	AdvertiseIP string
	// NestedVirtMode overrides the auto-detected cpu.nested_virt capability.
	NestedVirtMode sysinfo.NestedVirtMode
	Reader         sysinfo.HostReader
	// GPUProbe overrides the zero-CGo GPU probe. Nil falls back to hostGPUProbe.
	GPUProbe func(context.Context, sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error)
}

// resolvedHostCapacity is the probe result. CapacityKnown is false when the host memory
// reader failed; startup then continues with attributes only and a warning.
type resolvedHostCapacity struct {
	Capacity      sysinfo.Capacity
	Attributes    map[string]string
	Devices       []wontonsched.NodeDeviceGroup
	CapacityKnown bool
	Warning       string
}

// hostGPUProbe is the default zero-CGo GPU probe. Tests swap it to stay hardware-free.
var hostGPUProbe = sysinfo.ProbeGPUs

// hostCDISearchDirs overrides the CDI spec directories. Tests point it at a temp dir so the
// host's /etc/cdi can never decide the outcome.
var hostCDISearchDirs []string

// gpuProbeTimeout bounds the startup GPU probe. A GPU in an error state can make nvidia-smi
// hang, and startup must never wait on it indefinitely; the probe degrades to a warning.
var gpuProbeTimeout = 10 * time.Second

// resolveHostCapacity validates --meta and reserve literals and probes the host. Flag and
// validation errors are fatal; a failing host reader becomes a warning so the worker can
// still register its attributes.
func resolveHostCapacity(ctx context.Context, flags hostCapacityFlags) (resolvedHostCapacity, error) {
	meta, err := sysinfo.ParseMeta(flags.Meta)
	if err != nil {
		return resolvedHostCapacity{}, err
	}
	reserveOpts := sysinfo.ReserveOptions{
		MemoryReserve: flags.MemoryReserve,
		CPUReserve:    flags.CPUReserve,
	}
	// Flag validity must never depend on hardware availability: reject bad literals before
	// probing so a degrading host reader cannot turn `--memory-reserve=abc` into a warning.
	if err := sysinfo.ValidateReserveLiterals(reserveOpts); err != nil {
		return resolvedHostCapacity{}, err
	}
	info, probeErr := sysinfo.Probe(ctx, sysinfo.ProbeOptions{
		Reader:           flags.Reader,
		Meta:             meta,
		AllowHostSandbox: flags.AllowHostSandbox,
		AdvertiseIP:      flags.AdvertiseIP,
		NestedVirtMode:   flags.NestedVirtMode,
	})
	devices, gpuErr := probeHostDevices(ctx, flags)
	resolved := resolvedHostCapacity{Attributes: info.Attributes, Devices: devices}
	if gpuErr != nil {
		// A GPU probe failure is a degradation, never a startup blocker.
		resolved.Warning = gpuErr.Error()
	}
	// The CDI check must run before the memory-probe early return so a GPU host with a broken
	// memory reader still fails (or warns) on the GPU problem the operator can actually fix.
	if err := validateHostCDI(flags, &resolved); err != nil {
		return resolvedHostCapacity{}, err
	}
	if probeErr != nil {
		// Memory is unavailable, but a known CPU total can still reject a reserve that
		// leaves no allocatable CPU.
		if err := sysinfo.ValidateCPUReserve(info.TotalMilliCPU, flags.CPUReserve); err != nil {
			return resolvedHostCapacity{}, err
		}
		resolved.Warning = joinCapacityWarnings(resolved.Warning, probeErr.Error())
		return resolved, nil
	}
	capacity, err := sysinfo.ComputeCapacity(info, reserveOpts)
	if err != nil {
		return resolvedHostCapacity{}, err
	}
	resolved.Capacity = capacity
	resolved.CapacityKnown = true
	return resolved, nil
}

// probeHostDevices reports the host GPU devices. Missing vendor tools return no devices and
// no error; genuine probe failures are surfaced so the caller can downgrade them to warning.
func probeHostDevices(ctx context.Context, flags hostCapacityFlags) ([]wontonsched.NodeDeviceGroup, error) {
	if flags.DisableGPU {
		return nil, nil
	}
	probe := flags.GPUProbe
	if probe == nil {
		probe = hostGPUProbe
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Deriving from the caller context keeps interrupt cancellation immediate while adding
	// the startup deadline that stops a wedged nvidia-smi from blocking the worker.
	probeCtx, cancel := context.WithTimeout(ctx, gpuProbeTimeout)
	defer cancel()
	return probe(probeCtx, sysinfo.GPUProbeOptions{
		AllowHostSandbox: flags.AllowHostSandbox,
		IgnoredGPUIDs:    flags.IgnoredGPUIDs,
	})
}

// validateHostCDI enforces the NVIDIA CDI prerequisite when the host can actually hand the GPU
// to a container: an NVIDIA device was probed AND a container runtime is configured. Pure
// host-mode nodes and `--disable-gpu` nodes are never validated.
func validateHostCDI(flags hostCapacityFlags, resolved *resolvedHostCapacity) error {
	if flags.DisableGPU || resolved == nil {
		return nil
	}
	if !sysinfo.HasContainerRuntime(resolved.Attributes) {
		return nil
	}
	searchDirs := flags.CDISearchDirs
	if len(searchDirs) == 0 {
		searchDirs = hostCDISearchDirs
	}
	err := sysinfo.EnsureNVIDIACDI(sysinfo.CDIOptions{
		SearchDirs: searchDirs,
		Devices:    resolved.Devices,
	})
	if err == nil {
		return nil
	}
	if !flags.CDIDegrade {
		return err
	}
	// The dev stack must still boot: drop the GPUs so the node registers as CPU-only and tell
	// the operator exactly what to run.
	resolved.Devices = nil
	resolved.Warning = joinCapacityWarnings(resolved.Warning, err.Error())
	return nil
}

// daemonWarnf forwards non-fatal daemon degradations (for example a partial GPU probe) to the
// operator's stderr. The daemon owns no logger, so the CLI supplies the sink.
func daemonWarnf(command *cobra.Command, prefix string) func(format string, args ...any) {
	if command == nil || command.ErrOrStderr() == nil {
		return nil
	}
	stderr := command.ErrOrStderr()
	return func(format string, args ...any) {
		_, _ = fmt.Fprintf(stderr, "%s: warning: %s\n", prefix, fmt.Sprintf(format, args...))
	}
}

// deviceHealthProbe builds the daemon's periodic GPU re-probe. A CPU-only node (explicitly
// disabled, or degraded to zero devices because its CDI spec was unusable) has none: there is
// no device health to refresh.
func deviceHealthProbe(flags hostCapacityFlags, devices []wontonsched.NodeDeviceGroup) func(context.Context) ([]wontonsched.NodeDeviceGroup, error) {
	if flags.DisableGPU || len(devices) == 0 {
		return nil
	}
	return func(ctx context.Context) ([]wontonsched.NodeDeviceGroup, error) {
		return probeHostDevices(ctx, flags)
	}
}

func joinCapacityWarnings(existing, next string) string {
	if existing == "" {
		return next
	}
	if next == "" {
		return existing
	}
	return existing + "; " + next
}
