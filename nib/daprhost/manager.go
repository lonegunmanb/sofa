package daprhost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
)

// NewActorStateManager binds an actor instance's StateManagerContext to a specific
// Manager-issued Dapr client instead of the SDK's process-global default client.
func NewActorStateManager(actorType, actorID string, client daprclient.Client) actor.StateManagerContext {
	if client == nil {
		return nil
	}
	return newCachedStateManager(actorType, actorID, client)
}

const (
	defaultReadinessTimeout    = 30 * time.Second
	defaultStopTimeout         = 10 * time.Second
	maxOutputBufferBytes       = 64 * 1024
	daprdLogFileName           = "daprd.log"
	schedulerLogFileName       = "scheduler.log"
	daprdStderrLogFileName     = "daprd.stderr.log"
	schedulerStderrLogFileName = "scheduler.stderr.log"
)

// Options configures a managed local Dapr runtime (scheduler + daprd).
type Options struct {
	StateDir              string        // Required: persistent root directory
	AppID                 string        // Required: Dapr app ID (e.g. "sofa-dev" or "sofa-worker-<id>")
	AppPort               int           // Local dapr/go-sdk callback port (127.0.0.1:<AppPort>)
	AppAPIToken           string        // Optional: auto-generated 32-byte random hex token when empty
	DaprAPIToken          string        // Optional: auto-generated 32-byte random hex token when empty
	SchedulerBin          string        // Optional explicit path to scheduler binary
	DaprdBin              string        // Optional explicit path to daprd binary
	ExternalSchedulerAddr string        // Optional external scheduler host:port; skips embedded scheduler launch when non-empty
	NameResolutionDBPath  string        // Optional SQLite DB path for nameresolution.sqlite across local daprd peers
	PubSub                PubSubOptions // Optional cluster Pub/Sub component configuration
}

type managedProc struct {
	name           string
	cmd            *exec.Cmd
	done           chan struct{}
	exitErr        error
	nativeLogPath  string
	nativeLogStart int64
	rawLogPath     string
	rawLog         *rotatingLogFile
}

func (p *managedProc) outputString() string {
	if p == nil {
		return ""
	}
	if p.rawLog != nil {
		if rawTail := p.rawLog.Tail(maxOutputBufferBytes); rawTail != "" {
			return rawTail
		}
	}
	return tailLogFile(p.nativeLogPath, p.nativeLogStart, maxOutputBufferBytes)
}

func (p *managedProc) closeRawLog() error {
	if p == nil || p.rawLog == nil {
		return nil
	}
	return p.rawLog.Close()
}

// Manager supervises local Dapr scheduler and daprd processes and issues a
// token-authenticated Dapr gRPC client.
type Manager struct {
	mu sync.Mutex

	stateDir              string
	appID                 string
	appPort               int
	appAPIToken           string
	daprAPIToken          string
	schedulerBin          string
	daprdBin              string
	externalSchedulerAddr string
	nameResolutionDBPath  string
	pubSub                PubSubOptions

	started          bool
	schedulerPort    int
	daprHTTPPort     int
	daprGRPCPort     int
	schedProc        *managedProc
	daprdProc        *managedProc
	client           daprclient.Client
	httpProbeClient  *http.Client
	readinessTimeout time.Duration
	stopGrace        time.Duration
	watchCh          chan error
	stopCh           chan struct{}
	stopping         atomic.Bool
}

// NewManager validates options, resolves Dapr binaries, and prepares per-instance API tokens.
func NewManager(opts Options) (*Manager, error) {
	stateDir := strings.TrimSpace(opts.StateDir)
	if stateDir == "" {
		return nil, errors.New("daprhost: StateDir is required")
	}
	absStateDir, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, fmt.Errorf("daprhost: resolve StateDir: %w", err)
	}

	appID := strings.TrimSpace(opts.AppID)
	if appID == "" {
		return nil, errors.New("daprhost: AppID is required")
	}
	if opts.AppPort < 0 || opts.AppPort > 65535 {
		return nil, fmt.Errorf("daprhost: invalid AppPort %d", opts.AppPort)
	}

	homeDir, _ := os.UserHomeDir()
	execDir := ""
	if exePath, exeErr := os.Executable(); exeErr == nil && strings.TrimSpace(exePath) != "" {
		execDir = filepath.Dir(exePath)
	}
	daprdBin, err := resolveBinaryWithExecDir(opts.DaprdBin, "daprd", execDir, homeDir, exec.LookPath)
	if err != nil {
		return nil, fmt.Errorf("daprhost: resolve daprd binary: %w", err)
	}

	externalSched := strings.TrimSpace(opts.ExternalSchedulerAddr)
	pubSub, err := opts.PubSub.normalized()
	if err != nil {
		return nil, err
	}
	var schedulerBin string
	if externalSched == "" {
		schedulerBin, err = resolveBinaryWithExecDir(opts.SchedulerBin, "scheduler", execDir, homeDir, exec.LookPath)
		if err != nil {
			return nil, fmt.Errorf("daprhost: resolve scheduler binary: %w", err)
		}
	}

	appToken := opts.AppAPIToken
	if appToken == "" {
		appToken, err = randomHex32()
		if err != nil {
			return nil, fmt.Errorf("daprhost: generate AppAPIToken: %w", err)
		}
	}

	daprToken := opts.DaprAPIToken
	if daprToken == "" {
		daprToken, err = randomHex32()
		if err != nil {
			return nil, fmt.Errorf("daprhost: generate DaprAPIToken: %w", err)
		}
	}

	return &Manager{
		stateDir:              absStateDir,
		appID:                 appID,
		appPort:               opts.AppPort,
		appAPIToken:           appToken,
		daprAPIToken:          daprToken,
		schedulerBin:          schedulerBin,
		daprdBin:              daprdBin,
		externalSchedulerAddr: externalSched,
		nameResolutionDBPath:  strings.TrimSpace(opts.NameResolutionDBPath),
		pubSub:                pubSub,
		httpProbeClient:       &http.Client{Timeout: 2 * time.Second},
		readinessTimeout:      defaultReadinessTimeout,
		watchCh:               make(chan error, 1),
	}, nil
}

// AppAPIToken returns the per-instance token daprd sends to the application callback server.
func (m *Manager) AppAPIToken() string {
	return m.appAPIToken
}

// DaprAPIToken returns the per-instance token required when calling daprd APIs.
func (m *Manager) DaprAPIToken() string {
	return m.daprAPIToken
}

// GRPCAddress returns daprd's loopback gRPC address ("127.0.0.1:<port>") once started.
func (m *Manager) GRPCAddress() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.daprGRPCPort == 0 {
		return ""
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(m.daprGRPCPort))
}

// HTTPAddress returns daprd's loopback HTTP address ("127.0.0.1:<port>") once started.
func (m *Manager) HTTPAddress() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.daprHTTPPort == 0 {
		return ""
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(m.daprHTTPPort))
}

// HTTPPort returns daprd's allocated HTTP port (0 before Start).
func (m *Manager) HTTPPort() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.daprHTTPPort
}

// GRPCPort returns daprd's allocated gRPC port (0 before Start).
func (m *Manager) GRPCPort() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.daprGRPCPort
}

// SchedulerAddress returns the scheduler host:port used by daprd.
func (m *Manager) SchedulerAddress() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.externalSchedulerAddr != "" {
		return m.externalSchedulerAddr
	}
	if m.schedulerPort == 0 {
		return ""
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(m.schedulerPort))
}

func nativeLogArgs(logPath string) []string {
	return []string{
		"--log-file=" + logPath,
		"--log-file-max-size=" + strconv.Itoa(logRotationMaxSizeMB),
		"--log-file-max-backups=" + strconv.Itoa(logRotationMaxBackups),
		"--log-file-max-age=" + strconv.Itoa(logRotationMaxAgeDays),
	}
}

func (m *Manager) buildDaprdArgs(
	daprHTTPPort, daprGRPCPort, daprInternalGRPCPort, daprPublicPort, daprMetricsPort int,
	schedAddr, componentsDir, configPath string,
) []string {
	args := []string{
		"--mode=standalone",
		"--app-id=" + m.appID,
		"--dapr-listen-addresses=127.0.0.1",
		"--dapr-http-port=" + strconv.Itoa(daprHTTPPort),
		"--dapr-grpc-port=" + strconv.Itoa(daprGRPCPort),
		"--dapr-internal-grpc-listen-address=127.0.0.1",
		"--dapr-internal-grpc-port=" + strconv.Itoa(daprInternalGRPCPort),
		"--dapr-public-listen-address=127.0.0.1",
		"--dapr-public-port=" + strconv.Itoa(daprPublicPort),
		"--metrics-listen-address=127.0.0.1",
		"--metrics-port=" + strconv.Itoa(daprMetricsPort),
		"--enable-metrics=false",
		"--scheduler-host-address=" + schedAddr,
		"--resources-path=" + componentsDir,
		"--disable-builtin-k8s-secret-store=true",
		"--enable-mtls=false",
		"--dapr-graceful-shutdown-seconds=2",
		"--log-level=info",
	}
	args = append(args, nativeLogArgs(filepath.Join(m.stateDir, daprdLogFileName))...)
	if configPath != "" {
		args = append(args, "--config="+configPath)
	}
	if m.appPort > 0 {
		args = append(args,
			"--app-port="+strconv.Itoa(m.appPort),
			"--app-channel-address=127.0.0.1",
			"--app-protocol=http",
		)
	}
	return args
}

// Client returns the active Dapr client once Start succeeds, or nil when stopped.
func (m *Manager) Client() daprclient.Client {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.client
}

// Watch returns a buffered channel that receives an error when a managed child
// (daprd or scheduler) exits unexpectedly after Start succeeds. Intentional Stop
// never emits on this channel.
func (m *Manager) Watch() <-chan error {
	return m.watchCh
}

// Start prepares keys/components, starts local scheduler (unless ExternalSchedulerAddr is set)
// and daprd, waits for health and actor placement readiness, and returns an authenticated Dapr client.
func (m *Manager) Start(ctx context.Context) (daprclient.Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.started {
		return nil, errors.New("daprhost: manager already started")
	}

	m.stopping.Store(false)
	drainWatchChannel(m.watchCh)
	m.stopCh = make(chan struct{})

	componentsDir, configPath, err := m.prepareComponents()
	if err != nil {
		return nil, err
	}
	rollback := func() {
		_ = m.stopLocked(context.Background())
	}

	schedAddr, err := m.startScheduler(ctx, rollback)
	if err != nil {
		return nil, err
	}
	daprdProc, err := m.startDaprd(ctx, schedAddr, componentsDir, configPath, rollback)
	if err != nil {
		return nil, err
	}
	client, err := m.connectClient(ctx, daprdProc, rollback)
	if err != nil {
		return nil, err
	}
	if err := m.waitForReadiness(ctx, client, daprdProc, rollback); err != nil {
		return nil, err
	}

	m.started = true
	go m.superviseChildren(m.stopCh, m.schedProc, daprdProc)
	return client, nil
}

func (m *Manager) prepareComponents() (string, string, error) {
	keyPath, err := EnsureMasterKey(m.stateDir)
	if err != nil {
		return "", "", err
	}
	componentsDir, err := WriteComponentsWithOptions(m.stateDir, keyPath, ComponentsOptions{PubSub: m.pubSub})
	if err != nil {
		return "", "", err
	}
	var configPath string
	if m.nameResolutionDBPath != "" {
		configPath, err = WriteNameResolutionConfig(m.stateDir, m.nameResolutionDBPath)
		if err != nil {
			return "", "", err
		}
	}
	return componentsDir, configPath, nil
}

func (m *Manager) startScheduler(ctx context.Context, rollback func()) (string, error) {
	if m.externalSchedulerAddr != "" {
		return m.externalSchedulerAddr, nil
	}

	schedDir := filepath.Join(m.stateDir, "scheduler")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		return "", fmt.Errorf("daprhost: create scheduler data dir: %w", err)
	}

	schedPorts, err := reserveLoopbackPorts(5) // grpc, healthz, metrics, etcd-client, etcd-peer
	if err != nil {
		return "", fmt.Errorf("daprhost: allocate scheduler loopback ports: %w", err)
	}
	schedPort := schedPorts[0]
	schedHealthzPort := schedPorts[1]
	schedMetricsPort := schedPorts[2]
	etcdClientPort := schedPorts[3]
	etcdPeerPort := schedPorts[4]

	schedArgs := []string{
		"--mode=standalone",
		"--id=dapr-scheduler-server-0",
		"--etcd-embed=true",
		"--etcd-data-dir=" + schedDir,
		"--placement-enabled=true",
		"--listen-address=127.0.0.1",
		"--port=" + strconv.Itoa(schedPort),
		"--healthz-listen-address=127.0.0.1",
		"--healthz-port=" + strconv.Itoa(schedHealthzPort),
		"--metrics-listen-address=127.0.0.1",
		"--metrics-port=" + strconv.Itoa(schedMetricsPort),
		"--enable-metrics=false",
		"--etcd-client-listen-address=127.0.0.1",
		"--etcd-client-port=" + strconv.Itoa(etcdClientPort),
		"--etcd-initial-cluster=dapr-scheduler-server-0=http://127.0.0.1:" + strconv.Itoa(etcdPeerPort),
		"--log-level=info",
	}
	schedArgs = append(schedArgs, nativeLogArgs(filepath.Join(m.stateDir, schedulerLogFileName))...)

	schedProc, err := startManagedProcess(
		"scheduler",
		m.schedulerBin,
		schedArgs,
		nil,
		filepath.Join(m.stateDir, schedulerLogFileName),
		filepath.Join(m.stateDir, schedulerStderrLogFileName),
	)
	if err != nil {
		return "", fmt.Errorf("daprhost: start scheduler: %w", err)
	}
	m.schedProc = schedProc
	m.schedulerPort = schedPort
	schedAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(schedPort))

	healthzURL := fmt.Sprintf("http://127.0.0.1:%d/healthz", schedHealthzPort)
	if err := m.waitForHTTPReady(ctx, healthzURL, schedProc, http.StatusOK); err != nil {
		rollback()
		return "", fmt.Errorf("daprhost: scheduler readiness check failed: %w\noutput:\n%s", err, schedProc.outputString())
	}
	return schedAddr, nil
}

func (m *Manager) startDaprd(
	ctx context.Context,
	schedAddr, componentsDir, configPath string,
	rollback func(),
) (*managedProc, error) {
	daprPorts, err := reserveLoopbackPorts(5) // http, grpc, internal-grpc, public, metrics
	if err != nil {
		rollback()
		return nil, fmt.Errorf("daprhost: allocate daprd loopback ports: %w", err)
	}
	daprHTTPPort := daprPorts[0]
	daprGRPCPort := daprPorts[1]
	daprInternalGRPCPort := daprPorts[2]
	daprPublicPort := daprPorts[3]
	daprMetricsPort := daprPorts[4]

	daprdArgs := m.buildDaprdArgs(
		daprHTTPPort,
		daprGRPCPort,
		daprInternalGRPCPort,
		daprPublicPort,
		daprMetricsPort,
		schedAddr,
		componentsDir,
		configPath,
	)

	childEnv := buildIsolatedEnv(os.Environ(), map[string]string{
		"APP_API_TOKEN":  m.appAPIToken,
		"DAPR_API_TOKEN": m.daprAPIToken,
	})
	daprdProc, err := startManagedProcess(
		"daprd",
		m.daprdBin,
		daprdArgs,
		childEnv,
		filepath.Join(m.stateDir, daprdLogFileName),
		filepath.Join(m.stateDir, daprdStderrLogFileName),
	)
	if err != nil {
		rollback()
		return nil, fmt.Errorf("daprhost: start daprd: %w", err)
	}
	m.daprdProc = daprdProc
	m.daprHTTPPort = daprHTTPPort
	m.daprGRPCPort = daprGRPCPort

	outboundURL := fmt.Sprintf("http://127.0.0.1:%d/v1.0/healthz/outbound", daprHTTPPort)
	if err := m.waitForHTTPReady(ctx, outboundURL, daprdProc, http.StatusNoContent, http.StatusOK); err != nil {
		rollback()
		return nil, fmt.Errorf("daprhost: daprd outbound readiness check failed: %w\noutput:\n%s", err, daprdProc.outputString())
	}
	return daprdProc, nil
}

func (m *Manager) connectClient(
	ctx context.Context,
	daprdProc *managedProc,
	rollback func(),
) (daprclient.Client, error) {
	grpcAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(m.daprGRPCPort))
	client, err := daprclient.NewClientWithAddressContext(ctx, grpcAddr)
	if err != nil {
		rollback()
		return nil, fmt.Errorf("daprhost: connect Dapr gRPC client: %w\noutput:\n%s", err, daprdProc.outputString())
	}
	client.WithAuthToken(m.daprAPIToken)
	m.client = client
	return client, nil
}

func (m *Manager) waitForReadiness(
	ctx context.Context,
	client daprclient.Client,
	daprdProc *managedProc,
	rollback func(),
) error {
	if m.appPort > 0 {
		if err := m.waitForActorPlacementReady(ctx, client, daprdProc); err != nil {
			rollback()
			return fmt.Errorf("daprhost: actor runtime readiness check failed: %w\noutput:\n%s", err, daprdProc.outputString())
		}
		return nil
	}
	waitCtx, cancel := m.withReadinessDeadline(ctx)
	err := client.Wait(waitCtx, m.readinessTimeout)
	cancel()
	if err != nil {
		rollback()
		return fmt.Errorf("daprhost: dapr gRPC readiness check failed: %w\noutput:\n%s", err, daprdProc.outputString())
	}
	return nil
}

// Stop gracefully closes the Dapr client, shuts down daprd and scheduler, and
// waits for both processes to exit so SQLite and etcd locks are released.
func (m *Manager) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopLocked(ctx)
}

func (m *Manager) stopLocked(ctx context.Context) error {
	var errs []error
	m.stopping.Store(true)
	if m.stopCh != nil {
		close(m.stopCh)
		m.stopCh = nil
	}

	if m.client != nil {
		shutCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_ = m.client.Shutdown(shutCtx)
		cancel()
		m.client.Close()
		m.client = nil
	}

	if m.daprdProc != nil {
		if err := stopOrAwaitProcess(ctx, m.daprdProc, m.effectiveStopGrace()); err != nil {
			errs = append(errs, fmt.Errorf("stop daprd: %w", err))
		}
		_ = m.daprdProc.closeRawLog()
		m.daprdProc = nil
	}

	if m.schedProc != nil {
		if err := stopChildProcess(m.schedProc.cmd, m.schedProc.done, 3*time.Second); err != nil {
			errs = append(errs, fmt.Errorf("stop scheduler: %w", err))
		}
		_ = m.schedProc.closeRawLog()
		m.schedProc = nil
	}

	m.started = false
	m.schedulerPort = 0
	m.daprHTTPPort = 0
	m.daprGRPCPort = 0

	return errors.Join(errs...)
}

func drainWatchChannel(ch <-chan error) {
	for {
		select {
		case err := <-ch:
			_ = err
		default:
			return
		}
	}
}

func (m *Manager) superviseChildren(stopCh <-chan struct{}, schedProc, daprdProc *managedProc) {
	var schedDone, daprdDone <-chan struct{}
	if schedProc != nil {
		schedDone = schedProc.done
	}
	if daprdProc != nil {
		daprdDone = daprdProc.done
	}

	select {
	case <-stopCh:
		return
	case <-schedDone:
		if m.stopping.Load() || channelClosed(stopCh) {
			return
		}
		m.emitUnexpectedExit(schedProc)
	case <-daprdDone:
		if m.stopping.Load() || channelClosed(stopCh) {
			return
		}
		m.emitUnexpectedExit(daprdProc)
	}
}

func channelClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (m *Manager) emitUnexpectedExit(proc *managedProc) {
	if proc == nil {
		return
	}
	err := formatUnexpectedExit(proc.name, proc.rawLogPath, proc.nativeLogPath, proc.exitErr, proc.outputString())
	select {
	case m.watchCh <- err:
	default:
	}
}

func formatUnexpectedExit(name, rawLogPath, nativeLogPath string, exitErr error, tail string) error {
	var detail string
	var execErr *exec.ExitError
	switch {
	case errors.As(exitErr, &execErr):
		detail = fmt.Sprintf("exit code %d", execErr.ExitCode())
	case exitErr == nil:
		detail = "exit code 0"
	default:
		detail = fmt.Sprintf("wait error: %v", exitErr)
	}
	if tail == "" {
		return fmt.Errorf("daprhost: %s exited unexpectedly (%s); logs %s and %s are empty", name, detail, rawLogPath, nativeLogPath)
	}
	return fmt.Errorf("daprhost: %s exited unexpectedly (%s)\nraw log: %s\nnative log: %s\ntail:\n%s", name, detail, rawLogPath, nativeLogPath, tail)
}

func (m *Manager) effectiveStopGrace() time.Duration {
	if m.stopGrace > 0 {
		return m.stopGrace
	}
	return 5 * time.Second
}

func stopOrAwaitProcess(ctx context.Context, proc *managedProc, grace time.Duration) error {
	if proc == nil || proc.cmd == nil || proc.cmd.Process == nil {
		return nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, grace)
	defer cancel()

	select {
	case <-proc.done:
		return nil
	case <-waitCtx.Done():
		return stopChildProcess(proc.cmd, proc.done, 2*time.Second)
	}
}

func (m *Manager) waitForHTTPReady(ctx context.Context, url string, proc *managedProc, acceptedStatuses ...int) error {
	waitCtx, cancel := m.withReadinessDeadline(ctx)
	defer cancel()

	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	var lastErr error
	for {
		select {
		case <-proc.done:
			return fmt.Errorf("process exited prematurely: %w", proc.exitErr)
		case <-waitCtx.Done():
			if lastErr != nil {
				return fmt.Errorf("timed out waiting for %s: %w", url, lastErr)
			}
			return fmt.Errorf("timed out waiting for %s: %w", url, waitCtx.Err())
		case <-ticker.C:
			reqCtx, reqCancel := context.WithTimeout(waitCtx, time.Second)
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
			if err != nil {
				reqCancel()
				return err
			}
			resp, err := m.httpProbeClient.Do(req)
			reqCancel()
			if err != nil {
				lastErr = err
				continue
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()

			for _, code := range acceptedStatuses {
				if resp.StatusCode == code {
					return nil
				}
			}
			lastErr = fmt.Errorf("unexpected status %d", resp.StatusCode)
		}
	}
}

func (m *Manager) waitForActorPlacementReady(ctx context.Context, client daprclient.Client, proc *managedProc) error {
	waitCtx, cancel := m.withReadinessDeadline(ctx)
	defer cancel()

	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	var lastState string
	var lastErr error
	for {
		select {
		case <-proc.done:
			return fmt.Errorf("daprd exited prematurely: %w", proc.exitErr)
		case <-waitCtx.Done():
			if lastErr != nil {
				return fmt.Errorf("timed out waiting for actor runtime placement (%s): %w", lastState, lastErr)
			}
			return fmt.Errorf("timed out waiting for actor runtime placement (%s): %w", lastState, waitCtx.Err())
		case <-ticker.C:
			callCtx, callCancel := context.WithTimeout(waitCtx, time.Second)
			resp, err := client.GrpcClient().GetMetadata(callCtx, &pb.GetMetadataRequest{})
			callCancel()
			if err != nil {
				lastErr = err
				continue
			}
			ar := resp.GetActorRuntime()
			if ar == nil {
				lastState = "actorRuntime=nil"
				continue
			}
			lastState = fmt.Sprintf("status=%s hostReady=%v placement=%q", ar.GetRuntimeStatus().String(), ar.GetHostReady(), ar.GetPlacement())
			if ar.GetRuntimeStatus() != pb.ActorRuntime_RUNNING {
				continue
			}
			if m.appPort > 0 && (!ar.GetHostReady() || !strings.Contains(ar.GetPlacement(), "connected")) {
				continue
			}
			return nil
		}
	}
}

func (m *Manager) withReadinessDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, m.readinessTimeout)
}

func resolveBinary(explicit, name, homeDir string, lookPath func(string) (string, error)) (string, error) {
	return resolveBinaryWithExecDir(explicit, name, "", homeDir, lookPath)
}

func resolveBinaryWithExecDir(explicit, name, execDir, homeDir string, lookPath func(string) (string, error)) (string, error) {
	if explicit = strings.TrimSpace(explicit); explicit != "" {
		info, err := os.Stat(explicit)
		if err != nil {
			return "", fmt.Errorf("explicit %s binary %q not accessible: %w", name, explicit, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("explicit %s binary %q is a directory", name, explicit)
		}
		return filepath.Abs(explicit)
	}

	candidates := []string{name}
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		candidates = []string{name + ".exe", name}
	}

	if strings.TrimSpace(execDir) != "" {
		for _, cand := range candidates {
			p := filepath.Join(execDir, cand)
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				return p, nil
			}
		}
	}

	if strings.TrimSpace(homeDir) != "" {
		for _, cand := range candidates {
			p := filepath.Join(homeDir, ".dapr", "bin", cand)
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				return p, nil
			}
		}
	}

	resolved, err := lookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s not found alongside sofa binary, in ~/.dapr/bin, or in PATH: %w", name, err)
	}
	return resolved, nil
}

const maxReservedLoopbackPorts = 16

func reserveLoopbackPorts(count int) ([]int, error) {
	if count <= 0 || count > maxReservedLoopbackPorts {
		return nil, fmt.Errorf("reserve loopback ports: count %d out of range [1,%d]", count, maxReservedLoopbackPorts)
	}
	listeners := make([]net.Listener, 0, count)
	ports := make([]int, 0, count)
	closeAll := func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}

	for i := 0; i < count; i++ {
		var lc net.ListenConfig
		ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			closeAll()
			return nil, err
		}
		listeners = append(listeners, ln)
		ports = append(ports, ln.Addr().(*net.TCPAddr).Port)
	}
	closeAll()
	return ports, nil
}

func buildIsolatedEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, replaced := overrides[k]; replaced {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func startManagedProcess(name, bin string, args, env []string, nativeLogPath, rawLogPath string) (*managedProc, error) {
	rawLog, err := newRotatingLogFile(rawLogPath, rawLogMaxBytes, rawLogMaxBackups, rawLogMaxAge)
	if err != nil {
		return nil, fmt.Errorf("open %s log: %w", name, err)
	}
	nativeLogStart := logFileSize(nativeLogPath)
	//nolint:gosec // G204: bin is a vetted Dapr runtime binary resolved from configured/installed paths
	cmd := exec.CommandContext(context.Background(), bin, args...)
	configureManagedProcess(cmd)
	if env != nil {
		cmd.Env = env
	}
	cmd.Stdout = rawLog
	cmd.Stderr = rawLog
	if err := cmd.Start(); err != nil {
		_ = rawLog.Close()
		return nil, err
	}
	done := make(chan struct{})
	proc := &managedProc{
		name:           name,
		cmd:            cmd,
		done:           done,
		nativeLogPath:  nativeLogPath,
		nativeLogStart: nativeLogStart,
		rawLogPath:     rawLogPath,
		rawLog:         rawLog,
	}
	go func() {
		proc.exitErr = cmd.Wait()
		_ = proc.closeRawLog()
		close(done)
	}()
	return proc, nil
}

func logFileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return 0
	}
	return info.Size()
}

func tailLogFile(logPath string, startOffset int64, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = maxOutputBufferBytes
	}
	//nolint:gosec // G304: logPath is an internal managed-process log path resolved by the manager
	f, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || info.Size() <= 0 {
		return ""
	}
	size := info.Size()
	readStart := size - int64(maxBytes)
	if readStart < 0 {
		readStart = 0
	}
	if startOffset >= 0 && startOffset < size && readStart < startOffset {
		readStart = startOffset
	}
	if readStart >= size {
		return ""
	}
	buf := make([]byte, size-readStart)
	n, err := f.ReadAt(buf, readStart)
	if err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	return string(buf[:n])
}
