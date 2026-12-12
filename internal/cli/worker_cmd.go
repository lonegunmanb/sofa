package cli

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	daprhttp "github.com/dapr/go-sdk/service/http"
	"github.com/go-chi/chi/v5"
	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/node/sofahooks"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/blob/presigned"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessinstaller "github.com/lonegunmanb/sofa/internal/harness/installer"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	"github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/internal/sysinfo"
	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
	toolruntime "github.com/lonegunmanb/sofa/internal/tool/runtime"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/spf13/cobra"
)

func newWorkerCommand(opts Options) *cobra.Command {
	var (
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
	)

	cmd := &cobra.Command{
		Use:   "worker",
		Short: "Run a standalone sofa compute worker daemon",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			ctx := command.Context()
			lookup := lookupEnvFunc(opts)

			// An operator-supplied IP must fail as a usage error before any Dapr, blob store,
			// or state-dir work; only auto-detection is allowed to degrade to a warning.
			resolvedAdvertiseIP, advErr := ResolveWorkerAdvertiseIP(advertiseIP, lookup)
			if advErr != nil {
				return &usageError{err: advErr}
			}

			resolvedNestedVirt, nvErr := ResolveWorkerNestedVirt(nestedVirt, lookup)
			if nvErr != nil {
				return &usageError{err: nvErr}
			}

			// Startup taints are validated before Dapr, the BlobStore or the state dir are
			// touched: an unset shell variable must never silently boot an untainted worker.
			resolvedTaints, taintErr := ResolveWorkerTaints(taintFlags, command.Flags().Changed("taint"), lookup)
			if taintErr != nil {
				return &usageError{err: taintErr}
			}

			capacityFlags := hostCapacityFlags{
				MemoryReserve:    memoryReserve,
				CPUReserve:       cpuReserve,
				Meta:             metaFlags,
				IgnoredGPUIDs:    ignoredGPUIDs,
				DisableGPU:       disableGPU,
				AllowHostSandbox: allowHost,
				AdvertiseIP:      resolvedAdvertiseIP,
				NestedVirtMode:   resolvedNestedVirt,
				Reader:           opts.HostReader,
			}
			// A standalone worker hard-fails on a missing NVIDIA CDI spec: a GPU worker that
			// cannot start GPU containers is useless. `sofa server --dev` degrades instead.
			resolvedHost, err := resolveHostCapacity(ctx, capacityFlags)
			if err != nil {
				return err
			}
			if resolvedHost.Warning != "" && command.ErrOrStderr() != nil {
				_, _ = fmt.Fprintf(command.ErrOrStderr(), "sofa worker: warning: %s\n", resolvedHost.Warning)
			}

			resolvedListen := strings.TrimSpace(listen)
			if resolvedListen == "" {
				if port := envOrDefault(lookup, "APP_PORT", ""); port != "" {
					resolvedListen = "127.0.0.1:" + port
				} else {
					resolvedListen = "127.0.0.1:50051"
				}
			}
			resolvedAppID := strings.TrimSpace(appID)
			if resolvedAppID == "" {
				resolvedAppID = envOrDefault(lookup, "APP_ID", "")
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

			toolCacheDir := ""
			resolvedTempDir := strings.TrimSpace(tempDir)
			if strings.TrimSpace(stateDir) != "" {
				absState, err := filepath.Abs(stateDir)
				if err != nil {
					return fmt.Errorf("resolve state-dir: %w", err)
				}
				if err := os.MkdirAll(absState, 0o700); err != nil {
					return fmt.Errorf("create state-dir %q: %w", absState, err)
				}
				toolCacheDir = filepath.Join(absState, "tool-cache")
				if resolvedTempDir == "" {
					resolvedTempDir = filepath.Join(absState, "worker-tmp")
				}
			}

			// A global store exists only when the operator asked for one. --state-dir alone
			// never implies <state-dir>/blobs: standalone workers default to zero-credential
			// mode with one presigned store per task.
			explicitBlobs, defaultBlobDir := resolveWorkerBlobFlags(bf, stateDir)
			var blobStore blob.Store
			if explicitBlobs {
				opened, err := openBlobStore(ctx, bf, defaultBlobDir)
				if err != nil {
					return fmt.Errorf("initialize BlobStore: %w", err)
				}
				blobStore = opened
			} else {
				_, _ = fmt.Fprintln(command.OutOrStdout(),
					"sofa worker: zero-credential mode — per-task presigned blob stores (pass --blob-dir or --s3-bucket to configure a global store)")
			}

			// dapr/go-sdk's internal client factory only reads the process environment,
			// so export the resolved sidecar endpoint/token for the worker's lifetime.
			restoreDaprEnv := setProcessEnv(daprProcessEnvOverrides(resolvedGRPCPort, resolvedDaprAPIToken))
			defer restoreDaprEnv()

			daprClient, err := connectExternalDaprClient(resolvedGRPCPort)
			if err != nil {
				return fmt.Errorf("connect external Dapr sidecar: %w", err)
			}
			defer daprClient.Close()

			var cpClientRef atomic.Pointer[daprclient.Client]
			cpClientRef.Store(&daprClient)
			cpClientProvider := func() daprclient.Client {
				c := cpClientRef.Load()
				if c == nil {
					return nil
				}
				return *c
			}

			if maxConcurrency <= 0 {
				maxConcurrency = registry.DefaultWorkerMaxConcurrency
			}
			rtBin := strings.TrimSpace(runtimeBin)
			containerEng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{
				RuntimeBin:  rtBin,
				TLSTempRoot: resolvedTempDir,
			})
			eng := devSandboxEngine(containerEng)
			platform := detectTargetPlatformBestEffort(ctx, containerEng)

			adapter := &daprControlPlaneAdapter{provider: cpClientProvider}
			wd, err := workerDaemonNew(daemon.Options{
				AppID:                  resolvedAppID,
				DevMode:                false,
				AllowHostSandbox:       allowHost,
				MaxConcurrency:         maxConcurrency,
				Arch:                   platform.Key(),
				InitialTaints:          resolvedTaints,
				TotalMilliCPU:          resolvedHost.Capacity.TotalMilliCPU,
				AllocatableMilliCPU:    resolvedHost.Capacity.AllocatableMilliCPU,
				TotalMemoryBytes:       resolvedHost.Capacity.TotalMemoryBytes,
				AllocatableMemoryBytes: resolvedHost.Capacity.AllocatableMemoryBytes,
				Attributes:             resolvedHost.Attributes,
				Devices:                resolvedHost.Devices,
				DeviceProbe:            deviceHealthProbe(capacityFlags, resolvedHost.Devices),
				Warnf:                  daemonWarnf(command, "sofa worker"),
				Registry:               adapter,
				PubSub:                 adapter,
				BlobStore:              blobStore,
				SandboxEngine:          eng,
				NodeReporter:           adapter,
				MergeReporter:          adapter,
				TempDir:                resolvedTempDir,
				PluginDir:              strings.TrimSpace(pluginDir),
				TaskBlobURLMinter: func(ctx context.Context, runID, nodeAddr string, epoch uint64) (presigned.URLMinter, error) {
					remoteCP, cpErr := node.NewRemoteNodeControlPlaneForNode(cpClientProvider(), runID, nodeAddr, epoch)
					if cpErr != nil {
						return nil, cpErr
					}
					remoteCP.WithDomain(sofahooks.New())
					return &nodeScopedURLMinter{cp: remoteCP, epoch: epoch}, nil
				},
				ActionExecutor: runner.NewSofaActionExecutor(),
				TrapPoller:     runner.NewSofaTrapPoller(),
				MergeExecutor:  runner.NewSofaMergeExecutor(),
				SidecarOpener:  runner.NewSofaSidecarOpener(),
				NodeExecutor: &runner.SofaNodeExecutor{
					BlobStore: blobStore,
					DepsProvider: func(ctx context.Context, req runner.NodeExecutionRequest) (runner.WorkerRunnerDeps, error) {
						c := cpClientProvider()
						remoteCP, cpErr := node.NewRemoteNodeControlPlaneForNode(c, req.RunID, req.NodeAddr, req.Epoch)
						if cpErr != nil {
							return runner.WorkerRunnerDeps{}, cpErr
						}
						remoteCP.WithDomain(sofahooks.New())
						gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: req.LookupEnv})
						nodeEng := sandboxruntime.NewDispatchEngine(sandboxruntime.DispatchEngineOptions{
							Host: sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{GitAdapter: gitAdapter}),
							Container: sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{
								RuntimeBin:  rtBin,
								GitAdapter:  gitAdapter,
								TLSTempRoot: resolvedTempDir,
							}),
						})
						installer := harnessinstaller.NewInstaller()
						taskStore := blobStore
						if resolved, ok := daemon.TaskBlobStoreFromContext(ctx); ok {
							taskStore = resolved
						}
						return runner.WorkerRunnerDeps{
							ControlPlane:    remoteCP,
							GitAdapter:      gitAdapter,
							BlobStore:       taskStore,
							ArtifactSvc:     artifact.NewService(taskStore, artifact.ServiceOptions{}),
							SandboxEngine:   nodeEng,
							SessionLauncher: devSessionLauncher(installer, toolCacheDir, 60*time.Second),
							ToolExecFactory: func(containerID string) toolruntime.ContainerExecFunc {
								return toolruntime.NewPodmanContainerExec(nodeEng, containerID)
							},
						}, nil
					},
				},
			})
			if err != nil {
				return fmt.Errorf("create WorkerDaemon: %w", err)
			}

			mux := chi.NewRouter()
			if resolvedAppToken != "" {
				mux.Use(func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						got := r.Header.Get(common.APITokenKey)
						if subtle.ConstantTimeCompare([]byte(got), []byte(resolvedAppToken)) != 1 {
							http.Error(w, "unauthorized dapr-api-token", http.StatusUnauthorized)
							return
						}
						next.ServeHTTP(w, r)
					})
				})
			}

			svc := daprhttp.NewServiceWithMux(resolvedListen, mux)
			if err := wd.RegisterHandlers(svc); err != nil {
				return err
			}

			svcErrCh := make(chan error, 1)
			go func() {
				err := svc.Start()
				if err != nil && !errors.Is(err, http.ErrServerClosed) {
					svcErrCh <- err
				}
				close(svcErrCh)
			}()

			if err := wd.Start(ctx); err != nil {
				_ = svc.Stop()
				return fmt.Errorf("start WorkerDaemon: %w", err)
			}

			_, _ = fmt.Fprintf(command.OutOrStdout(), "sofa worker listening on %s (process_id=%s, app_id=%s, max_concurrency=%d)\n",
				resolvedListen, wd.ProcessID(), wd.AppID(), maxConcurrency)

			var runErr error
			select {
			case <-ctx.Done():
			case err := <-svcErrCh:
				if err != nil {
					runErr = fmt.Errorf("worker callback server exited: %w", err)
				}
			}

			shutCtx, shutCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer shutCancel()
			return errors.Join(runErr, wd.Stop(shutCtx), svc.Stop())
		},
	}

	cmd.Flags().StringVar(&listen, "listen", "", "internal Dapr callback listen address (default 127.0.0.1:50051 or 127.0.0.1:$APP_PORT)")
	cmd.Flags().StringVar(&appID, "app-id", "", "Dapr App ID (env: APP_ID; defaults to sofa-worker-<process_id>)")
	cmd.Flags().StringVar(&appAPIToken, "app-api-token", "", "Dapr internal callback token (env: APP_API_TOKEN)")
	cmd.Flags().StringVar(&daprGRPCPort, "dapr-grpc-port", "", "external Dapr sidecar gRPC port (env: DAPR_GRPC_PORT)")
	cmd.Flags().IntVar(&maxConcurrency, "max-concurrency", registry.DefaultWorkerMaxConcurrency, "maximum concurrent node tasks")
	cmd.Flags().StringVar(&pluginDir, "plugin-dir", "", "local harness plugin discovery directory")
	cmd.Flags().StringVar(&stateDir, "state-dir", "", "optional worker state/cache directory")
	cmd.Flags().StringVar(&tempDir, "temp-dir", "", "temporary workspace root")
	cmd.Flags().StringVar(&runtimeBin, "runtime-bin", "", "explicit container runtime CLI binary override (defaults to dynamic dispatch per sandbox.runtime)")
	cmd.Flags().StringVar(&memoryReserve, "memory-reserve", "", "memory reserved for the host; auto: min(1GiB, 10% of total RAM)")
	cmd.Flags().StringVar(&cpuReserve, "cpu-reserve", "0", "cpu cores reserved for the host (decimal, e.g. 0.5)")
	cmd.Flags().StringArrayVar(&metaFlags, "meta", nil, "node label key=value (repeatable)")
	cmd.Flags().StringSliceVar(&ignoredGPUIDs, "ignored-gpu-ids", nil, "GPU device UUIDs to skip, comma-separated or repeated (case-insensitive)")
	cmd.Flags().BoolVar(&disableGPU, "disable-gpu", false, "run as a CPU-only node: skip GPU probing and the NVIDIA CDI startup check")
	cmd.Flags().BoolVar(&allowHost, "allow-host-sandbox", false, `accept "sandbox { runtime = \"host\" }" work on this machine (advertised as "host" in the runtime capability; the control plane must also allow it)`)
	cmd.Flags().StringVar(&advertiseIP, "advertise-ip", "", "IP address advertised to the control plane and UI (overrides auto-detection; env SOFA_WORKER_ADVERTISE_IP)")
	cmd.Flags().StringVar(&nestedVirt, "nested-virt", "", "Host nested virtualization capability override (auto, true, or false; env SOFA_WORKER_NESTED_VIRT)")
	cmd.Flags().StringSliceVar(&taintFlags, "taint", nil, "startup taint for this worker (repeatable or comma-separated; env SOFA_WORKER_TAINTS)")
	bindBlobStoreFlags(cmd, &bf)
	return cmd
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

// nodeScopedURLMinter mints per-task presigned URLs through the run's NodeActor, which
// enforces the epoch fence and the key allow-list.
type nodeScopedURLMinter struct {
	cp    *node.RemoteNodeControlPlane
	epoch uint64
}

func (m *nodeScopedURLMinter) MintGetURL(ctx context.Context, key string) (blob.PresignedURL, error) {
	return m.mint(ctx, http.MethodGet, key, "", 0)
}

func (m *nodeScopedURLMinter) MintHeadURL(ctx context.Context, key string) (blob.PresignedURL, error) {
	return m.mint(ctx, http.MethodHead, key, "", 0)
}

func (m *nodeScopedURLMinter) MintPutURL(ctx context.Context, key, sha256Hex string, sizeBytes int64) (blob.PresignedURL, error) {
	return m.mint(ctx, http.MethodPut, key, sha256Hex, sizeBytes)
}

func (m *nodeScopedURLMinter) mint(ctx context.Context, method, key, sha256Hex string, sizeBytes int64) (blob.PresignedURL, error) {
	if m == nil || m.cp == nil {
		return blob.PresignedURL{}, fmt.Errorf("mint %s url for %q: %w", strings.ToLower(method), key, blob.ErrPresignerUnavailable)
	}
	return m.cp.MintScopedBlobURL(ctx, node.MintScopedBlobURLReq{
		Epoch:     m.epoch,
		Method:    method,
		Key:       key,
		SHA256:    sha256Hex,
		SizeBytes: sizeBytes,
	})
}

// Compile-time unused import guard for merge/node if needed in worker tests.
var (
	_ = merge.ActorType
	_ = node.ActorType
)

// workerDaemonNew makes daemon construction injectable so startup tests can capture the
// resolved capacity/labels without a live Dapr sidecar.
var workerDaemonNew = daemon.New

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
