package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	checkpointfailover "github.com/lonegunmanb/sofa/nib/examples/checkpoint_failover"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/plugin/installer"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/sysinfo"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/executor/container"
	processexecutor "github.com/lonegunmanb/sofa/nib/worker/executor/process"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const (
	envWorkerTaints                  = "NIB_WORKER_TAINTS"
	envWorkerTaintsCompat            = "SOFA" + "_WORKER_TAINTS" // compat: legacy sofa env fallback
	envWorkerExecutorPlugins         = "NIB_WORKER_EXECUTOR_PLUGINS"
	envWorkerExecutorPluginsCompat   = "SOFA" + "_WORKER_EXECUTOR_PLUGINS" // compat: legacy sofa env fallback
	envWorkerHostHelperPlugins       = "NIB_WORKER_HOST_HELPER_PLUGINS"
	envWorkerSecretAllowedNamespaces = "NIB_SECRET_ALLOWED_NAMESPACES"
	envWorkerSecretSharedSources     = "NIB_SECRET_SHARED_SOURCES"
	envWorkerServerURL               = "NIB_SERVER_URL"
	envWorkerServerToken             = "NIB_SERVER_TOKEN" //nolint:gosec // G101: environment variable name constant, not a credential
	envWorkerBlobSigningKey          = "NIB_BLOB_SIGNING_KEY"
	defaultExecutorHandshake         = 5 * time.Second
	executorCloseTimeout             = 5 * time.Second
)

type workerConfig struct {
	id                       string
	appID                    string
	listen                   string
	stateDir                 string
	appAPIToken              string
	daprAPIToken             string
	daprGRPCPort             string
	schedulerBin             string
	daprdBin                 string
	externalScheduler        string
	nameResolutionDB         string
	taintFlags               []string
	maxConcurrency           int
	heartbeatInterval        time.Duration
	arch                     string
	allowHostSandbox         bool
	memoryReserve            string
	cpuReserve               string
	metaFlags                []string
	executorPlugins          []string
	executorSocketDir        string
	executorHandshake        time.Duration
	hostHelperPlugins        []string
	hostHelperLegacyGitScope bool
	redisHost                string
	redisPassword            string
	redisTLS                 bool
	secretAllowed            []string
	secretShared             []string
	serverURL                string
	serverToken              string
	blobSigningKey           string
	blobLegacyPrefixes       []string
	blob                     blobFlags
	pluginCacheDir           string
	pluginOffline            bool
	allowExecutorSources     []string
	allowHostHelperSources   []string
	pluginIdleTTL            time.Duration
	pluginMaxPooled          int
}

type workerPrepared struct {
	stateDir                 string
	nameResolutionDB         string
	processID                string
	appID                    string
	taints                   []string
	secretAllowedNamespaces  []string
	secretSharedSources      []string
	capacity                 worker.Capacity
	blobStore                blob.Store
	blobPresigner            worker.BlobPresigner
	blobGrantSigner          *blob.GrantSigner
	blobLegacyPrefixes       map[string][]string
	enforceNamespaceBlobKeys bool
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
	cmd.Flags().StringSliceVar(&cfg.taintFlags, "taint", nil, "startup taint (repeatable or comma-separated; env: NIB_WORKER_TAINTS)")
	cmd.Flags().IntVar(&cfg.maxConcurrency, "max-concurrency", 0, "maximum concurrent task slots (0 = resource-driven with 256 safety guard)")
	cmd.Flags().DurationVar(&cfg.heartbeatInterval, "heartbeat-interval", 0, "heartbeat interval override (default registry value)")
	cmd.Flags().StringVar(&cfg.arch, "arch", runtime.GOARCH, "advertised CPU architecture")
	cmd.Flags().BoolVar(&cfg.allowHostSandbox, "allow-host-sandbox", false, "advertise host sandbox capability")
	cmd.Flags().StringVar(&cfg.memoryReserve, "memory-reserve", "", "memory reserved for the host")
	cmd.Flags().StringVar(&cfg.cpuReserve, "cpu-reserve", "0", "cpu cores reserved for the host")
	cmd.Flags().StringArrayVar(&cfg.metaFlags, "meta", nil, "node label key=value (repeatable)")
	cmd.Flags().StringSliceVar(&cfg.executorPlugins, "executor-plugin", nil,
		"executor plugin binary path (repeatable or comma-separated; env: NIB_WORKER_EXECUTOR_PLUGINS)")
	cmd.Flags().StringVar(&cfg.executorSocketDir, "executor-socket-dir", "",
		"directory for host-local executor UDS endpoints (default short temp dir)")
	cmd.Flags().DurationVar(&cfg.executorHandshake, "executor-handshake-timeout", defaultExecutorHandshake,
		"timeout for external executor plugin handshakes")
	cmd.Flags().StringArrayVar(&cfg.hostHelperPlugins, "host-helper-plugin", nil,
		"host helper plugin (<name>=<binary>, repeatable or comma-separated; env: NIB_WORKER_HOST_HELPER_PLUGINS)")
	cmd.Flags().BoolVar(&cfg.hostHelperLegacyGitScope, "host-helper-legacy-git-scope", false,
		"also grant the legacy git_cred_helper secret scope to registered host helpers")
	cmd.Flags().StringVar(&cfg.redisHost, "redis-host", envDefault("NIB_REDIS_HOST"), "Redis host:port for cluster pubsub.redis (env: NIB_REDIS_HOST; empty keeps pubsub.in-memory)")
	cmd.Flags().StringVar(&cfg.redisPassword, "redis-password", envDefault("NIB_REDIS_PASSWORD"), "Redis password for cluster pubsub.redis (env: NIB_REDIS_PASSWORD)")
	cmd.Flags().BoolVar(&cfg.redisTLS, "redis-tls", false, "enable TLS for cluster pubsub.redis")
	cmd.Flags().StringArrayVar(&cfg.secretAllowed, "secret-allowed-namespaces", nil,
		"allowed Owner.Namespace values for host secret resolution (repeatable or comma-separated; env: NIB_SECRET_ALLOWED_NAMESPACES)")
	cmd.Flags().StringArrayVar(&cfg.secretShared, "secret-shared-sources", nil,
		"host secret source names shared across namespaces (repeatable or comma-separated; env: NIB_SECRET_SHARED_SOURCES)")
	cmd.Flags().StringVar(&cfg.serverURL, "server-url", envDefault(envWorkerServerURL),
		"nib server URL for distributed blob presigning (env: NIB_SERVER_URL)")
	cmd.Flags().StringVar(&cfg.serverToken, "server-token", "",
		"bearer token for the nib server (env: NIB_SERVER_TOKEN)")
	cmd.Flags().StringVar(&cfg.blobSigningKey, "blob-signing-key", "",
		"HMAC signing key for embedded blob grant verification (env: NIB_BLOB_SIGNING_KEY)")
	cmd.Flags().StringArrayVar(&cfg.blobLegacyPrefixes, "blob-legacy-read-prefix", nil,
		"legacy blob read prefix allowlist entry (<namespace>=<prefix>)")
	cmd.Flags().StringVar(&cfg.pluginCacheDir, "plugin-cache-dir", "",
		"verified content-addressed cache directory for versioned plugins")
	cmd.Flags().BoolVar(&cfg.pluginOffline, "plugin-offline", false,
		"refuse to download versioned plugins missing from the cache")
	cmd.Flags().StringArrayVar(&cfg.allowExecutorSources, "allow-executor-source", nil,
		"allowed versioned executor plugin source (repeatable; default deny)")
	cmd.Flags().StringArrayVar(&cfg.allowHostHelperSources, "allow-host-helper-source", nil,
		"allowed versioned host helper source (<helper>=<source>, repeatable; default deny)")
	cmd.Flags().DurationVar(&cfg.pluginIdleTTL, "plugin-idle-ttl", 10*time.Minute,
		"idle TTL for pooled versioned executor processes")
	cmd.Flags().IntVar(&cfg.pluginMaxPooled, "plugin-max-pooled", 16,
		"maximum pooled versioned executor processes")
	bindBlobFlags(cmd, &cfg.blob)
	return cmd
}

func runWorkerCommand(cmd *cobra.Command, cfg workerConfig) error {
	ctx := cmd.Context()
	cfg = resolveWorkerBlobConfig(cmd, cfg)
	prepared, err := prepareWorker(ctx, cmd, cfg)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.daprGRPCPort) != "" {
		return runExternalWorker(ctx, cmd, cfg, prepared)
	}
	return runManagedWorker(ctx, cmd, cfg, prepared)
}

func resolveWorkerBlobConfig(cmd *cobra.Command, cfg workerConfig) workerConfig {
	cfg.serverToken = resolveWorkerFlagEnv(cmd, "server-token", cfg.serverToken, envWorkerServerToken)
	cfg.blobSigningKey = resolveWorkerFlagEnv(cmd, "blob-signing-key", cfg.blobSigningKey, envWorkerBlobSigningKey)
	return cfg
}

func resolveWorkerFlagEnv(cmd *cobra.Command, flagName, current, envName string) string {
	if cmd != nil && cmd.Flags().Changed(flagName) {
		return current
	}
	if value, ok := os.LookupEnv(envName); ok {
		return value
	}
	return current
}

func prepareWorker(ctx context.Context, cmd *cobra.Command, cfg workerConfig) (*workerPrepared, error) {
	stateDir, err := ensureStateDir(cfg.stateDir)
	if err != nil {
		return nil, err
	}
	blobPresigner, blobGrantSigner, blobLegacyPrefixes, err := resolveWorkerBlobAuth(cfg)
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
		stateDir:                 stateDir,
		nameResolutionDB:         resolveNameResolutionDB(cfg.nameResolutionDB, stateDir),
		processID:                processID,
		appID:                    appID,
		taints:                   taints,
		secretAllowedNamespaces:  allowedNamespaces,
		secretSharedSources:      sharedSources,
		capacity:                 capacity,
		blobStore:                blobStore,
		blobPresigner:            blobPresigner,
		blobGrantSigner:          blobGrantSigner,
		blobLegacyPrefixes:       blobLegacyPrefixes,
		enforceNamespaceBlobKeys: len(blobLegacyPrefixes) > 0,
	}, nil
}

func resolveWorkerBlobAuth(cfg workerConfig) (worker.BlobPresigner, *blob.GrantSigner, map[string][]string, error) {
	serverURL, err := validateWorkerServerURL(cfg.serverURL)
	if err != nil {
		return nil, nil, nil, err
	}
	legacyPrefixes, err := parseWorkerBlobLegacyReadPrefixes(cfg.blobLegacyPrefixes)
	if err != nil {
		return nil, nil, nil, err
	}
	var presigner worker.BlobPresigner
	if serverURL != "" {
		apiClient := client.New(serverURL, cfg.serverToken)
		apiClient.HTTPClient = newWorkerPresignHTTPClient()
		presigner = &clientBlobPresigner{client: apiClient}
	}
	var grantSigner *blob.GrantSigner
	if strings.TrimSpace(cfg.blobSigningKey) != "" {
		grantSigner, err = blob.NewGrantSigner([]byte(cfg.blobSigningKey), nil)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("--blob-signing-key: %w", err)
		}
	}
	return presigner, grantSigner, legacyPrefixes, nil
}

func newWorkerPresignHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       client.DefaultHTTPTimeout,
		CheckRedirect: workerPresignRedirect,
	}
}

func workerPresignRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("nib worker: stopped after 10 blob presign redirects")
	}
	if req == nil || req.URL == nil || len(via) == 0 || via[0] == nil || via[0].URL == nil {
		return errors.New("nib worker: invalid blob presign redirect")
	}
	if req.URL.User != nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") ||
		!sameWorkerOrigin(via[0].URL, req.URL) {
		return errors.New("nib worker: refusing blob presign redirect outside configured server origin")
	}
	return nil
}

func sameWorkerOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		workerEffectivePort(a) == workerEffectivePort(b)
}

func workerEffectivePort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if port := u.Port(); port != "" {
		if number, err := strconv.Atoi(port); err == nil {
			return strconv.Itoa(number)
		}
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func validateWorkerServerURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", errors.New("--server-url must be a valid http or https URL with a host")
	}
	return trimmed, nil
}

func parseWorkerBlobLegacyReadPrefixes(raw []string) (map[string][]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	result := make(map[string][]string, len(raw))
	for _, entry := range raw {
		ns, prefix, ok := strings.Cut(entry, "=")
		if !ok || ns == "" || prefix == "" {
			return nil, fmt.Errorf("--blob-legacy-read-prefix: invalid entry %q: expected <namespace>=<prefix>", entry)
		}
		if blob.ValidateKey(ns) != nil || strings.Contains(ns, "/") {
			return nil, fmt.Errorf("--blob-legacy-read-prefix: invalid namespace %q", ns)
		}
		normalized, err := blob.ValidateLegacyCompatPrefix(prefix)
		if err != nil {
			return nil, fmt.Errorf("--blob-legacy-read-prefix: invalid prefix %q for namespace %q: %w", prefix, ns, err)
		}
		result[ns] = append(result[ns], normalized)
	}
	return result, nil
}

func resolveWorkerTaints(flagValues []string, flagChanged bool) ([]string, error) {
	if flagChanged {
		if len(flagValues) == 0 {
			return nil, errors.New("--taint requires at least one taint token")
		}
		return parseWorkerTaints(flagValues, "--taint")
	}
	raw, source, ok := lookupWorkerTaintEnv()
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	return parseWorkerTaints([]string{raw}, source)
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
	schemaSyncer, err := newWorkerSchemaSyncer(cfg)
	if err != nil {
		return nil, err
	}
	hostHelpers, err := resolveWorkerHostHelpers(
		cfg.hostHelperPlugins,
		cmd != nil && cmd.Flags().Changed("host-helper-plugin"),
		cfg.hostHelperLegacyGitScope,
	)
	if err != nil {
		return nil, err
	}
	executors, err := buildWorkerExecutors(ctx, cmd, cfg, prep)
	if err != nil {
		return nil, err
	}
	versionedExecutors, hostHelperResolver, err := buildWorkerVersionedPlugins(cfg)
	if err != nil {
		closeWorkerExecutors(executors)
		return nil, err
	}
	sandboxPolicy, err := workerSandboxPolicy(prep)
	if err != nil {
		closeWorkerExecutors(executors)
		return nil, err
	}
	var warnWriter io.Writer
	if cmd != nil {
		warnWriter = cmd.ErrOrStderr()
	}
	w, err := worker.NewTaskWorker(worker.Options{
		ProcessID:                prep.processID,
		AppID:                    prep.appID,
		Executors:                executors,
		SchemaSyncer:             schemaSyncer,
		Capacity:                 prep.capacity,
		Taints:                   append([]string(nil), prep.taints...),
		HeartbeatInterval:        cfg.heartbeatInterval,
		Registry:                 worker.DaprRegistryClient{ClientProvider: provider},
		Tasks:                    worker.DaprTaskClient{ClientProvider: provider},
		ShutdownPublisher:        worker.DaprShutdownPublisher{ClientProvider: provider},
		BlobStore:                prep.blobStore,
		BlobPresigner:            prep.blobPresigner,
		BlobGrantSigner:          prep.blobGrantSigner,
		BlobLegacyReadPrefixes:   prep.blobLegacyPrefixes,
		EnforceNamespaceBlobKeys: prep.enforceNamespaceBlobKeys,
		SecretResolver:           newWorkerSecretResolver(prep),
		HostHelpers:              hostHelpers,
		VersionedHostHelpers:     hostHelperResolver,
		VersionedExecutors:       versionedExecutors,
		AllowedExecutorSources:   append([]string(nil), cfg.allowExecutorSources...),
		SandboxEngine:            sandboxruntime.NewDispatchEngine(sandboxruntime.DispatchEngineOptions{}),
		SandboxPolicy:            sandboxPolicy,
		Warnf:                    func(format string, args ...any) { warnWorkerWriter(warnWriter, format, args...) },
	})
	if err != nil {
		closeWorkerExecutors(executors)
		return nil, err
	}
	return w, nil
}

func buildWorkerVersionedPlugins(cfg workerConfig) (*worker.VersionedExecutorResolver, worker.HostHelperResolver, error) {
	allowedExecutors := make([]string, 0, len(cfg.allowExecutorSources))
	for _, raw := range cfg.allowExecutorSources {
		source := strings.TrimSpace(raw)
		if source == "" {
			return nil, nil, fmt.Errorf("--allow-executor-source contains an empty entry")
		}
		allowedExecutors = append(allowedExecutors, source)
	}
	allowedHelpers, err := parseWorkerHostHelperSources(cfg.allowHostHelperSources)
	if err != nil {
		return nil, nil, err
	}
	cache := &installer.CacheStore{
		CacheDir: cfg.pluginCacheDir,
		Policy: installer.TrustPolicy{
			AllowedSources: allowedExecutors,
			Offline:        cfg.pluginOffline,
		},
	}
	executorResolver := worker.NewVersionedExecutorResolver(worker.VersionedExecutorOptions{
		Cache:              cache,
		MaxPooledExecutors: cfg.pluginMaxPooled,
		IdleTTL:            cfg.pluginIdleTTL,
		Launcher:           launchVersionedProcessExecutor,
	})
	helperResolver := worker.NewVersionedHostHelperResolver(worker.VersionedHostHelperOptions{
		Cache:          cache,
		AllowedSources: allowedHelpers,
		LegacyGitScope: cfg.hostHelperLegacyGitScope,
	})
	return executorResolver, helperResolver, nil
}

func launchVersionedProcessExecutor(ctx context.Context, binary string) (executor.TaskExecutor, error) {
	proc, err := processexecutor.New(processexecutor.Config{Plugins: []processexecutor.PluginConfig{{
		Name:    filepath.Base(binary),
		Command: binary,
	}}})
	if err != nil {
		return nil, err
	}
	if err := proc.Start(ctx); err != nil {
		_ = proc.Close(context.Background())
		return nil, err
	}
	return proc, nil
}

func parseWorkerHostHelperSources(values []string) (map[string][]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	allowed := make(map[string][]string, len(values))
	for _, raw := range values {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return nil, fmt.Errorf("--allow-host-helper-source contains an empty entry")
		}
		name, source, ok := strings.Cut(entry, "=")
		name = strings.TrimSpace(name)
		source = strings.TrimSpace(source)
		if !ok || name == "" || source == "" {
			return nil, fmt.Errorf("--allow-host-helper-source entry %q must be <helper>=<source>", entry)
		}
		if !hostHelperPluginNamePattern.MatchString(name) {
			return nil, fmt.Errorf("--allow-host-helper-source contains invalid host helper name %q", name)
		}
		canonical, err := model.NormalizePluginSource(source)
		if err != nil {
			return nil, fmt.Errorf("--allow-host-helper-source entry %q: %w", entry, err)
		}
		allowed[name] = append(allowed[name], canonical)
	}
	return allowed, nil
}

func newWorkerSchemaSyncer(cfg workerConfig) (worker.SchemaSyncer, error) {
	serverURL, err := validateWorkerServerURL(cfg.serverURL)
	if err != nil {
		return nil, err
	}
	if serverURL == "" {
		return nil, nil
	}
	apiClient := client.New(serverURL, cfg.serverToken)
	apiClient.HTTPClient = newWorkerSchemaHTTPClient()
	return &clientSchemaSyncer{client: apiClient}, nil
}

func newWorkerSchemaHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       client.DefaultHTTPTimeout,
		CheckRedirect: workerSchemaRedirect,
	}
}

func workerSchemaRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("nib worker: stopped after 10 schema sync redirects")
	}
	if req == nil || req.URL == nil || len(via) == 0 || via[0] == nil || via[0].URL == nil {
		return errors.New("nib worker: invalid schema sync redirect")
	}
	if req.URL.User != nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") ||
		!sameWorkerOrigin(via[0].URL, req.URL) {
		return errors.New("nib worker: refusing schema sync redirect outside configured server origin")
	}
	return nil
}

type clientSchemaSyncer struct {
	client *client.Client
}

func (s *clientSchemaSyncer) SyncSchemas(ctx context.Context, schemas []executor.ExecutorSchema) error {
	if s == nil || s.client == nil {
		return errors.New("nib worker: schema syncer client is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var errs []error
	for _, schema := range schemas {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if _, err := s.client.PutSchema(ctx, schemaToClient(schema)); err != nil {
			errs = append(errs, fmt.Errorf("sync schema %s/%s: %w",
				strings.TrimSpace(schema.Service), strings.TrimSpace(schema.Executor), err))
		}
	}
	return errors.Join(errs...)
}

func schemaToClient(in executor.ExecutorSchema) client.ExecutorSchema {
	out := client.ExecutorSchema{
		Service:     in.Service,
		Executor:    in.Executor,
		DisplayName: in.DisplayName,
		Version:     in.Version,
	}
	if in.TaskKinds != nil {
		out.TaskKinds = make([]client.TaskKindSchema, len(in.TaskKinds))
		for i, kind := range in.TaskKinds {
			out.TaskKinds[i] = taskKindSchemaToClient(kind)
		}
	}
	return out
}

func taskKindSchemaToClient(in executor.TaskKindSchema) client.TaskKindSchema {
	out := client.TaskKindSchema{
		Kind:          in.Kind,
		DisplayName:   in.DisplayName,
		Description:   in.Description,
		Icon:          in.Icon,
		PayloadSchema: bytes.Clone(in.PayloadSchema),
		Capabilities: client.TaskCapabilities{
			Checkpoint: in.Capabilities.Checkpoint,
			Pause:      in.Capabilities.Pause,
			Decision:   in.Capabilities.Decision,
			LiveQuery:  in.Capabilities.LiveQuery,
			Readiness:  in.Capabilities.Readiness,
		},
	}
	if in.Stages != nil {
		out.Stages = make([]client.StageDefinition, len(in.Stages))
		for i, stage := range in.Stages {
			out.Stages[i] = client.StageDefinition{ID: stage.ID, Label: stage.Label, Color: stage.Color}
		}
	}
	return out
}

type clientBlobPresigner struct {
	client *client.Client
}

func (p *clientBlobPresigner) PresignBlob(ctx context.Context, req worker.BlobPresignRequest) (blob.PresignedURL, error) {
	if p == nil || p.client == nil {
		return blob.PresignedURL{}, fmt.Errorf("%w: blob presigner unavailable", blob.ErrAccessDenied)
	}
	resp, err := p.client.PresignBlob(ctx, client.PresignBlobRequest{
		Key:        req.Key,
		GrantToken: req.GrantToken,
		Method:     req.Method,
		SHA256:     req.SHA256,
		SizeBytes:  req.SizeBytes,
		TTL:        req.TTL,
	})
	if err != nil {
		return blob.PresignedURL{}, translateClientBlobError(err)
	}
	if resp == nil {
		return blob.PresignedURL{}, fmt.Errorf("%w: empty blob presign response", blob.ErrAccessDenied)
	}
	return blob.PresignedURL{
		URL:       resp.URL,
		Method:    resp.Method,
		ExpiresAt: resp.ExpiresAt,
		Headers:   resp.Headers,
	}, nil
}

func translateClientBlobError(err error) error {
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		return errors.New("nib worker: blob presign request failed")
	}
	switch {
	case apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: status %d %s", blob.ErrAccessDenied, apiErr.StatusCode, apiErr.Code)
	case apiErr.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w: status %d %s", blob.ErrNotFound, apiErr.StatusCode, apiErr.Code)
	case apiErr.StatusCode == http.StatusBadRequest &&
		(strings.EqualFold(apiErr.Code, "DIGEST_MISMATCH") || strings.Contains(strings.ToUpper(apiErr.Message), "DIGEST_MISMATCH")):
		return fmt.Errorf("%w: status %d %s", blob.ErrDigestMismatch, apiErr.StatusCode, apiErr.Code)
	default:
		return fmt.Errorf("nib worker: blob presign failed: status %d %s", apiErr.StatusCode, apiErr.Code)
	}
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

var hostHelperPluginNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}\z`)

func resolveWorkerHostHelpers(
	flagValues []string,
	flagChanged bool,
	legacyGitScope bool,
) (map[string]worker.HostHelperRegistration, error) {
	raw := flagValues
	source := "--host-helper-plugin"
	if !flagChanged {
		value, ok := os.LookupEnv(envWorkerHostHelperPlugins)
		if !ok || strings.TrimSpace(value) == "" {
			return nil, nil
		}
		raw = []string{value}
		source = envWorkerHostHelperPlugins
	}
	plugins, err := parseHostHelperPlugins(raw, source)
	if err != nil {
		return nil, err
	}
	if len(plugins) == 0 {
		return nil, nil
	}
	scopes := []string{model.SecretScopeHostHelper}
	if legacyGitScope {
		scopes = append(scopes, model.SecretScopeGitCredHelper)
	}
	helpers := make(map[string]worker.HostHelperRegistration, len(plugins))
	for name, binary := range plugins {
		helpers[name] = worker.HostHelperRegistration{
			Scopes:         append([]string(nil), scopes...),
			ExternalBinary: binary,
		}
	}
	return helpers, nil
}

func parseHostHelperPlugins(values []string, source string) (map[string]string, error) {
	plugins := make(map[string]string, len(values))
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			entry := strings.TrimSpace(part)
			if entry == "" {
				return nil, fmt.Errorf("%s contains an empty host helper plugin entry", source)
			}
			name, binary, ok := strings.Cut(entry, "=")
			name = strings.TrimSpace(name)
			binary = strings.TrimSpace(binary)
			if !ok || name == "" || binary == "" {
				return nil, fmt.Errorf("%s entry %q must be <name>=<binary>", source, entry)
			}
			if !hostHelperPluginNamePattern.MatchString(name) {
				return nil, fmt.Errorf("%s contains invalid host helper name %q", source, name)
			}
			if existing, duplicate := plugins[name]; duplicate {
				if existing == binary {
					continue
				}
				return nil, fmt.Errorf("%s defines host helper %q more than once", source, name)
			}
			plugins[name] = binary
		}
	}
	return plugins, nil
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
	raw, source, ok := lookupWorkerExecutorPluginsEnv()
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	return parseExecutorPlugins([]string{raw}, source)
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
	if cmd == nil {
		return
	}
	warnWorkerWriter(cmd.ErrOrStderr(), format, args...)
}

func warnWorkerWriter(writer io.Writer, format string, args ...any) {
	if writer == nil {
		return
	}
	_, _ = fmt.Fprintf(writer, "nib worker: warning: "+format+"\n", args...)
}

func lookupWorkerTaintEnv() (string, string, bool) {
	if value, ok := os.LookupEnv(envWorkerTaints); ok {
		return value, envWorkerTaints, true
	}
	value, ok := os.LookupEnv(envWorkerTaintsCompat)
	return value, envWorkerTaintsCompat, ok
}

func lookupWorkerExecutorPluginsEnv() (string, string, bool) {
	if value, ok := os.LookupEnv(envWorkerExecutorPlugins); ok {
		return value, envWorkerExecutorPlugins, true
	}
	value, ok := os.LookupEnv(envWorkerExecutorPluginsCompat)
	return value, envWorkerExecutorPluginsCompat, ok
}
