package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	daprhttp "github.com/dapr/go-sdk/service/http"
	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	checkpointfailover "github.com/lonegunmanb/sofa/nib/examples/checkpoint_failover"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/sysinfo"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/executor/container"
	processexecutor "github.com/lonegunmanb/sofa/nib/worker/executor/process"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	githosthelper "github.com/lonegunmanb/sofa/pkg/hosthelper/git"
)

const (
	envWorkerTaints                  = "SOFA_WORKER_TAINTS"
	envWorkerExecutorPlugins         = "SOFA_WORKER_EXECUTOR_PLUGINS"
	envWorkerSecretAllowedNamespaces = "NIB_SECRET_ALLOWED_NAMESPACES"
	envWorkerSecretSharedSources     = "NIB_SECRET_SHARED_SOURCES"
	defaultExecutorHandshake         = 5 * time.Second
	executorCloseTimeout             = 5 * time.Second
)

type workerConfig struct {
	id                string
	appID             string
	listen            string
	stateDir          string
	appAPIToken       string
	daprAPIToken      string
	daprGRPCPort      string
	schedulerBin      string
	daprdBin          string
	externalScheduler string
	nameResolutionDB  string
	taintFlags        []string
	maxConcurrency    int
	heartbeatInterval time.Duration
	arch              string
	allowHostSandbox  bool
	memoryReserve     string
	cpuReserve        string
	metaFlags         []string
	executorPlugins   []string
	executorSocketDir string
	executorHandshake time.Duration
	redisHost         string
	redisPassword     string
	redisTLS          bool
	secretAllowed     []string
	secretShared      []string
	blob              blobFlags
}

type workerPrepared struct {
	stateDir                string
	nameResolutionDB        string
	processID               string
	appID                   string
	taints                  []string
	secretAllowedNamespaces []string
	secretSharedSources     []string
	capacity                worker.Capacity
	blobStore               blob.Store
}

func newWorkerCommand() *cobra.Command {
	cfg := workerConfig{}
	cmd := &cobra.Command{
		Use:   "worker",
		Short: "Run a standalone nib task worker",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runWorkerCommand(cmd, cfg)
		},
	}
	cmd.Flags().StringVar(&cfg.id, "id", "", "worker process id (default generated UUID)")
	cmd.Flags().StringVar(&cfg.appID, "app-id", "", "Dapr App ID (default nib-worker-<id>)")
	cmd.Flags().StringVar(&cfg.listen, "listen", "127.0.0.1:0", "internal Dapr callback listen address (loopback only)")
	cmd.Flags().StringVar(&cfg.stateDir, "state-dir", "./nib-state", "persistent state directory")
	cmd.Flags().StringVar(&cfg.appAPIToken, "app-api-token", envDefault("APP_API_TOKEN"), "Dapr internal callback token (env: APP_API_TOKEN)")
	cmd.Flags().StringVar(&cfg.daprAPIToken, "dapr-api-token", envDefault("DAPR_API_TOKEN"), "Dapr sidecar API token (env: DAPR_API_TOKEN)")
	cmd.Flags().StringVar(&cfg.daprGRPCPort, "dapr-grpc-port", envDefault("DAPR_GRPC_PORT"), "external Dapr sidecar gRPC port (env: DAPR_GRPC_PORT)")
	cmd.Flags().StringVar(&cfg.schedulerBin, "scheduler-bin", "", "explicit path to the Dapr scheduler binary")
	cmd.Flags().StringVar(&cfg.daprdBin, "daprd-bin", "", "explicit path to the daprd binary")
	cmd.Flags().StringVar(&cfg.externalScheduler, "external-scheduler", envDefault("DAPR_SCHEDULER_ADDR"), "external Dapr scheduler host:port (env: DAPR_SCHEDULER_ADDR)")
	cmd.Flags().StringVar(&cfg.nameResolutionDB, "name-resolution-db", "", "name resolution SQLite DB path (default <state-dir>/nameresolution.db)")
	cmd.Flags().StringSliceVar(&cfg.taintFlags, "taint", nil, "startup taint (repeatable or comma-separated; env: SOFA_WORKER_TAINTS)")
	cmd.Flags().IntVar(&cfg.maxConcurrency, "max-concurrency", 0, "maximum concurrent task slots (0 = resource-driven with 256 safety guard)")
	cmd.Flags().DurationVar(&cfg.heartbeatInterval, "heartbeat-interval", 0, "heartbeat interval override (default registry value)")
	cmd.Flags().StringVar(&cfg.arch, "arch", runtime.GOARCH, "advertised CPU architecture")
	cmd.Flags().BoolVar(&cfg.allowHostSandbox, "allow-host-sandbox", false, "advertise host sandbox capability")
	cmd.Flags().StringVar(&cfg.memoryReserve, "memory-reserve", "", "memory reserved for the host")
	cmd.Flags().StringVar(&cfg.cpuReserve, "cpu-reserve", "0", "cpu cores reserved for the host")
	cmd.Flags().StringArrayVar(&cfg.metaFlags, "meta", nil, "node label key=value (repeatable)")
	cmd.Flags().StringSliceVar(&cfg.executorPlugins, "executor-plugin", nil,
		"executor plugin binary path (repeatable or comma-separated; env: SOFA_WORKER_EXECUTOR_PLUGINS)")
	cmd.Flags().StringVar(&cfg.executorSocketDir, "executor-socket-dir", "",
		"directory for host-local executor UDS endpoints (default short temp dir)")
	cmd.Flags().DurationVar(&cfg.executorHandshake, "executor-handshake-timeout", defaultExecutorHandshake,
		"timeout for external executor plugin handshakes")
	cmd.Flags().StringVar(&cfg.redisHost, "redis-host", envDefault("NIB_REDIS_HOST"), "Redis host:port for cluster pubsub.redis (env: NIB_REDIS_HOST; empty keeps pubsub.in-memory)")
	cmd.Flags().StringVar(&cfg.redisPassword, "redis-password", envDefault("NIB_REDIS_PASSWORD"), "Redis password for cluster pubsub.redis (env: NIB_REDIS_PASSWORD)")
	cmd.Flags().BoolVar(&cfg.redisTLS, "redis-tls", false, "enable TLS for cluster pubsub.redis")
	cmd.Flags().StringArrayVar(&cfg.secretAllowed, "secret-allowed-namespaces", nil,
		"allowed Owner.Namespace values for host secret resolution (repeatable or comma-separated; env: NIB_SECRET_ALLOWED_NAMESPACES)")
	cmd.Flags().StringArrayVar(&cfg.secretShared, "secret-shared-sources", nil,
		"host secret source names shared across namespaces (repeatable or comma-separated; env: NIB_SECRET_SHARED_SOURCES)")
	bindBlobFlags(cmd, &cfg.blob)
	return cmd
}

func runWorkerCommand(cmd *cobra.Command, cfg workerConfig) error {
	ctx := cmd.Context()
	prepared, err := prepareWorker(ctx, cmd, cfg)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.daprGRPCPort) != "" {
		return runExternalWorker(ctx, cmd, cfg, prepared)
	}
	return runManagedWorker(ctx, cmd, cfg, prepared)
}

func prepareWorker(ctx context.Context, cmd *cobra.Command, cfg workerConfig) (*workerPrepared, error) {
	stateDir, err := ensureStateDir(cfg.stateDir)
	if err != nil {
		return nil, err
	}
	taints, err := resolveWorkerTaints(cfg.taintFlags, cmd.Flags().Changed("taint"))
	if err != nil {
		return nil, err
	}
	allowedNamespaces, err := resolveWorkerSecretAllowedNamespaces(cfg.secretAllowed, cmd.Flags().Changed("secret-allowed-namespaces"))
	if err != nil {
		return nil, err
	}
	sharedSources, err := resolveWorkerSecretSharedSources(cfg.secretShared, cmd.Flags().Changed("secret-shared-sources"))
	if err != nil {
		return nil, err
	}
	reserveOpts := sysinfo.ReserveOptions{MemoryReserve: cfg.memoryReserve, CPUReserve: cfg.cpuReserve}
	if err := sysinfo.ValidateReserveLiterals(reserveOpts); err != nil {
		return nil, err
	}
	meta, err := sysinfo.ParseMeta(cfg.metaFlags)
	if err != nil {
		return nil, err
	}
	info, probeErr := sysinfo.Probe(ctx, sysinfo.ProbeOptions{Meta: meta, AllowHostSandbox: cfg.allowHostSandbox})
	if probeErr != nil {
		warnWorker(cmd, "host probe warning: %v", probeErr)
	}
	capacity, err := buildWorkerCapacity(cfg, info, reserveOpts, probeErr)
	if err != nil {
		return nil, err
	}
	devices, gpuErr := sysinfo.ProbeGPUs(ctx, sysinfo.GPUProbeOptions{AllowHostSandbox: cfg.allowHostSandbox})
	if gpuErr != nil {
		warnWorker(cmd, "GPU probe warning: %v", gpuErr)
	}
	capacity.Devices = devices
	blobStore, err := cfg.blob.open(ctx, filepath.Join(stateDir, "blobs"))
	if err != nil {
		return nil, fmt.Errorf("initialize BlobStore: %w", err)
	}
	processID := strings.TrimSpace(cfg.id)
	if processID == "" {
		processID = uuid.NewString()
	}
	appID := strings.TrimSpace(cfg.appID)
	if appID == "" {
		appID = "nib-worker-" + processID
	}
	return &workerPrepared{
		stateDir:                stateDir,
		nameResolutionDB:        resolveNameResolutionDB(cfg.nameResolutionDB, stateDir),
		processID:               processID,
		appID:                   appID,
		taints:                  taints,
		secretAllowedNamespaces: allowedNamespaces,
		secretSharedSources:     sharedSources,
		capacity:                capacity,
		blobStore:               blobStore,
	}, nil
}

func resolveWorkerTaints(flagValues []string, flagChanged bool) ([]string, error) {
	if flagChanged {
		if len(flagValues) == 0 {
			return nil, errors.New("--taint requires at least one taint token")
		}
		return parseWorkerTaints(flagValues, "--taint")
	}
	raw, ok := lookupWorkerTaintEnv()
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	return parseWorkerTaints([]string{raw}, envWorkerTaints)
}

func parseWorkerTaints(values []string, source string) ([]string, error) {
	tokens := make([]string, 0, len(values))
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			token := strings.TrimSpace(part)
			if token == "" {
				return nil, fmt.Errorf("%s contains an empty taint token", source)
			}
			tokens = append(tokens, token)
		}
	}
	normalized, err := model.NormalizeTaints(tokens)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	return normalized, nil
}

func resolveWorkerSecretAllowedNamespaces(flagValues []string, flagChanged bool) ([]string, error) {
	if flagChanged {
		if len(flagValues) == 0 {
			return nil, errors.New("--secret-allowed-namespaces requires at least one namespace")
		}
		return parseSecretAllowedNamespaces(flagValues, "--secret-allowed-namespaces")
	}
	raw, ok := lookupWorkerSecretAllowedNamespacesEnv()
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	return parseSecretAllowedNamespaces([]string{raw}, envWorkerSecretAllowedNamespaces)
}

func parseSecretAllowedNamespaces(values []string, source string) ([]string, error) {
	namespaces := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			namespace := strings.TrimSpace(part)
			if namespace == "" {
				return nil, fmt.Errorf("%s contains an empty namespace", source)
			}
			if _, duplicate := seen[namespace]; duplicate {
				continue
			}
			seen[namespace] = struct{}{}
			namespaces = append(namespaces, namespace)
		}
	}
	if len(namespaces) == 0 {
		return nil, fmt.Errorf("%s requires at least one namespace", source)
	}
	return namespaces, nil
}

func resolveWorkerSecretSharedSources(flagValues []string, flagChanged bool) ([]string, error) {
	if flagChanged {
		if len(flagValues) == 0 {
			return nil, errors.New("--secret-shared-sources requires at least one source name")
		}
		return parseSecretSharedSources(flagValues, "--secret-shared-sources")
	}
	raw, ok := lookupWorkerSecretSharedSourcesEnv()
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	return parseSecretSharedSources([]string{raw}, envWorkerSecretSharedSources)
}

func parseSecretSharedSources(values []string, source string) ([]string, error) {
	sources := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			token := strings.TrimSpace(part)
			if token == "" {
				return nil, fmt.Errorf("%s contains an empty secret source", source)
			}
			ref := model.SecretRef{Name: "shared", Source: token, Scope: model.SecretScopeRedactOnly}
			if err := ref.Validate(); err != nil {
				return nil, fmt.Errorf("%s: %w", source, err)
			}
			if _, duplicate := seen[token]; duplicate {
				continue
			}
			seen[token] = struct{}{}
			sources = append(sources, token)
		}
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("%s requires at least one secret source", source)
	}
	return sources, nil
}

func lookupWorkerSecretAllowedNamespacesEnv() (string, bool) {
	return os.LookupEnv(envWorkerSecretAllowedNamespaces)
}

func lookupWorkerSecretSharedSourcesEnv() (string, bool) {
	return os.LookupEnv(envWorkerSecretSharedSources)
}

func buildWorkerCapacity(cfg workerConfig, info sysinfo.HostInfo, opts sysinfo.ReserveOptions, probeErr error) (worker.Capacity, error) {
	capacity := worker.Capacity{
		MaxConcurrency:   registry.EffectiveMaxConcurrency(cfg.maxConcurrency),
		Arch:             strings.TrimSpace(cfg.arch),
		TotalMilliCPU:    info.TotalMilliCPU,
		Attributes:       info.Attributes,
		AllowHostSandbox: cfg.allowHostSandbox,
	}
	if capacity.Arch == "" {
		capacity.Arch = runtime.GOARCH
	}
	if probeErr != nil {
		if err := sysinfo.ValidateCPUReserve(info.TotalMilliCPU, opts.CPUReserve); err != nil {
			return worker.Capacity{}, err
		}
		reserve, err := parseCPUReserve(opts.CPUReserve)
		if err != nil {
			return worker.Capacity{}, err
		}
		if info.TotalMilliCPU > reserve {
			capacity.AllocatableMilliCPU = info.TotalMilliCPU - reserve
		}
		return capacity, nil
	}
	computed, err := sysinfo.ComputeCapacity(info, opts)
	if err != nil {
		return worker.Capacity{}, err
	}
	capacity.TotalMilliCPU = computed.TotalMilliCPU
	capacity.AllocatableMilliCPU = computed.AllocatableMilliCPU
	capacity.TotalMemoryBytes = computed.TotalMemoryBytes
	capacity.AllocatableMemoryBytes = computed.AllocatableMemoryBytes
	return capacity, nil
}

func parseCPUReserve(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "0" {
		return 0, nil
	}
	return sched.ParseMilliCPU(raw)
}

func runManagedWorker(ctx context.Context, cmd *cobra.Command, cfg workerConfig, prep *workerPrepared) error {
	listen, err := ensureConcreteAddr(cfg.listen)
	if err != nil {
		return err
	}
	appPort, err := portFromAddr(listen)
	if err != nil {
		return err
	}
	mgr, err := daprhost.NewManager(daprhost.Options{
		StateDir:              filepath.Join(prep.stateDir, "dapr"),
		AppID:                 prep.appID,
		AppPort:               appPort,
		AppAPIToken:           cfg.appAPIToken,
		DaprAPIToken:          cfg.daprAPIToken,
		SchedulerBin:          cfg.schedulerBin,
		DaprdBin:              cfg.daprdBin,
		ExternalSchedulerAddr: cfg.externalScheduler,
		NameResolutionDBPath:  prep.nameResolutionDB,
		PubSub:                redisPubSubOptions(cfg.redisHost, cfg.redisPassword, cfg.redisTLS),
	})
	if err != nil {
		return fmt.Errorf("create daprhost manager: %w", err)
	}
	restoreAppToken := setProcessEnv(map[string]string{common.AppAPITokenEnvVar: mgr.AppAPIToken()})
	defer restoreAppToken()
	var clientRef atomic.Pointer[daprclient.Client]
	provider := clientProvider(&clientRef)
	w, err := newTaskWorker(ctx, cmd, cfg, prep, provider)
	if err != nil {
		return err
	}
	svc, svcErr, err := startWorkerCallback(ctx, listen, w, mgr.AppAPIToken())
	if err != nil {
		w.Stop()
		return err
	}
	client, err := mgr.Start(ctx)
	if err != nil {
		w.Stop()
		return errors.Join(fmt.Errorf("start daprhost: %w", err), svc.Stop())
	}
	clientRef.Store(&client)
	restoreDaprEnv := setProcessEnv(daprProcessEnvOverrides(strconv.Itoa(mgr.GRPCPort()), mgr.DaprAPIToken()))
	defer restoreDaprEnv()
	printWorkerBanner(cmd, w, listen)
	runErr := superviseWorker(ctx, forceContextFrom(ctx), mgr.Watch(), w, svcErr)
	shutdownCtx, cancel := shutdownContext()
	defer cancel()
	return errors.Join(runErr, svc.Stop(), mgr.Stop(shutdownCtx))
}

func runExternalWorker(ctx context.Context, cmd *cobra.Command, cfg workerConfig, prep *workerPrepared) error {
	listen, err := ensureConcreteAddr(cfg.listen)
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
	w, err := newTaskWorker(ctx, cmd, cfg, prep, clientProvider(&clientRef))
	if err != nil {
		client.Close()
		return err
	}
	svc, svcErr, err := startWorkerCallback(ctx, listen, w, cfg.appAPIToken)
	if err != nil {
		w.Stop()
		client.Close()
		return err
	}
	printWorkerBanner(cmd, w, listen)
	runErr := superviseWorker(ctx, forceContextFrom(ctx), nil, w, svcErr)
	svcStopErr := svc.Stop()
	client.Close()
	return errors.Join(runErr, svcStopErr)
}

func newTaskWorker(
	ctx context.Context,
	cmd *cobra.Command,
	cfg workerConfig,
	prep *workerPrepared,
	provider worker.DaprClientProvider,
) (*worker.TaskWorker, error) {
	executors, err := buildWorkerExecutors(ctx, cmd, cfg, prep)
	if err != nil {
		return nil, err
	}
	sandboxPolicy, err := workerSandboxPolicy(prep)
	if err != nil {
		closeWorkerExecutors(executors)
		return nil, err
	}
	w, err := worker.NewTaskWorker(worker.Options{
		ProcessID:         prep.processID,
		AppID:             prep.appID,
		Executors:         executors,
		Capacity:          prep.capacity,
		Taints:            append([]string(nil), prep.taints...),
		HeartbeatInterval: cfg.heartbeatInterval,
		Registry:          worker.DaprRegistryClient{ClientProvider: provider},
		Tasks:             worker.DaprTaskClient{ClientProvider: provider},
		ShutdownPublisher: worker.DaprShutdownPublisher{ClientProvider: provider},
		BlobStore:         prep.blobStore,
		SecretResolver:    newWorkerSecretResolver(prep),
		HostHelpers:       workerHostHelpers(),
		SandboxEngine:     sandboxruntime.NewDispatchEngine(sandboxruntime.DispatchEngineOptions{}),
		SandboxPolicy:     sandboxPolicy,
	})
	if err != nil {
		closeWorkerExecutors(executors)
		return nil, err
	}
	return w, nil
}

func workerSandboxPolicy(prep *workerPrepared) (worker.WorkerSandboxPolicy, error) {
	if prep == nil || strings.TrimSpace(prep.stateDir) == "" {
		return worker.WorkerSandboxPolicy{}, nil
	}
	scratchRoot := filepath.Join(prep.stateDir, "scratch")
	if err := os.MkdirAll(scratchRoot, 0o700); err != nil {
		return worker.WorkerSandboxPolicy{}, fmt.Errorf("create worker sandbox scratch dir: %w", err)
	}
	return worker.WorkerSandboxPolicy{ScratchRoot: scratchRoot}, nil
}

func newWorkerSecretResolver(prep *workerPrepared) secrets.SecretResolver {
	return secrets.NewHostResolver(secrets.HostResolverOptions{
		Authorizer: secrets.NewNamespacePolicy(secrets.PolicyConfig{
			AllowedNamespaces: prep.secretAllowedNamespaces,
			SharedSources:     prep.secretSharedSources,
		}),
	})
}

func workerHostHelpers() map[string]worker.HostHelperRegistration {
	return map[string]worker.HostHelperRegistration{
		githosthelper.HelperName: {
			Scopes: []string{model.SecretScopeGitCredHelper, model.SecretScopeHostHelper},
			Helper: githosthelper.New(),
		},
	}
}

func buildWorkerExecutors(
	ctx context.Context,
	cmd *cobra.Command,
	cfg workerConfig,
	prep *workerPrepared,
) (executor.ExecutorRegistry, error) {
	builtin := executor.NewBuiltinExecutor()
	if err := builtin.Register(checkpointfailover.DemoExecutorName, checkpointfailover.NewDemoExecutor()); err != nil {
		return nil, fmt.Errorf("register %s executor: %w", checkpointfailover.DemoExecutorName, err)
	}
	if err := builtin.Register(container.ExecutorName, container.New()); err != nil {
		return nil, fmt.Errorf("register %s executor: %w", container.ExecutorName, err)
	}
	paths, err := resolveWorkerExecutorPlugins(cfg.executorPlugins, cmd.Flags().Changed("executor-plugin"))
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return builtin, nil
	}
	process, err := processexecutor.New(processexecutor.Config{
		Plugins:          buildExecutorPluginConfigs(paths, cfg.executorHandshake),
		SocketDir:        cfg.executorSocketDir,
		HandshakeTimeout: cfg.executorHandshake,
		HostName:         workerHostName(prep),
		HostVersion:      "stage13",
	})
	if err != nil {
		return nil, err
	}
	if startErr := process.Start(ctx); startErr != nil {
		warnWorker(cmd, "executor plugin startup: %v", startErr)
	}
	return executor.NewCompositeExecutor(builtin, process), nil
}

func resolveWorkerExecutorPlugins(flagValues []string, flagChanged bool) ([]string, error) {
	if flagChanged {
		return parseExecutorPlugins(flagValues, "--executor-plugin")
	}
	raw, ok := os.LookupEnv(envWorkerExecutorPlugins)
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	return parseExecutorPlugins([]string{raw}, envWorkerExecutorPlugins)
}

func parseExecutorPlugins(values []string, source string) ([]string, error) {
	plugins := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			path := strings.TrimSpace(part)
			if path == "" {
				return nil, fmt.Errorf("%s contains an empty executor plugin path", source)
			}
			if _, duplicate := seen[path]; duplicate {
				continue
			}
			seen[path] = struct{}{}
			plugins = append(plugins, path)
		}
	}
	return plugins, nil
}

func buildExecutorPluginConfigs(paths []string, handshakeTimeout time.Duration) []processexecutor.PluginConfig {
	configs := make([]processexecutor.PluginConfig, 0, len(paths))
	for _, path := range paths {
		configs = append(configs, processexecutor.PluginConfig{
			Name:             filepath.Base(path),
			Command:          path,
			HandshakeTimeout: handshakeTimeout,
		})
	}
	return configs
}

func workerHostName(prep *workerPrepared) string {
	if prep != nil && strings.TrimSpace(prep.appID) != "" {
		return prep.appID
	}
	return "nib-worker"
}

func closeWorkerExecutors(executors executor.ExecutorRegistry) {
	closer, ok := executors.(executor.ExecutorCloser)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), executorCloseTimeout)
	defer cancel()
	_ = closer.Close(ctx)
}

func startWorkerCallback(ctx context.Context, listen string, w *worker.TaskWorker, appToken string) (common.Service, <-chan error, error) {
	svc := daprhttp.NewServiceWithMux(listen, w.MuxWithAppToken(appToken))
	errCh := make(chan error, 1)
	go func() {
		err := svc.Start()
		if !isErrServerClosed(err) {
			errCh <- err
		}
		close(errCh)
	}()
	if err := waitTCPReady(ctx, listen, 5*time.Second); err != nil {
		_ = svc.Stop()
		return nil, nil, fmt.Errorf("nib worker: wait callback listener %q: %w", listen, err)
	}
	return svc, errCh, nil
}

func printWorkerBanner(cmd *cobra.Command, w *worker.TaskWorker, listen string) {
	if cmd == nil {
		return
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "nib worker listening on %s (process_id=%s, app_id=%s, executors=%d)\n",
		listen, w.ProcessID(), w.AppID(), len(w.SupportedExecutors()))
}

func warnWorker(cmd *cobra.Command, format string, args ...any) {
	if cmd == nil || cmd.ErrOrStderr() == nil {
		return
	}
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "nib worker: warning: "+format+"\n", args...)
}

func lookupWorkerTaintEnv() (string, bool) {
	return os.LookupEnv(envWorkerTaints)
}
