package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa/nib/brand"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
)

// CommandRunner abstracts container CLI process execution for deterministic Tier 1 tests.
type CommandRunner interface {
	Run(ctx context.Context, bin string, args []string, stdin io.Reader) (stdout string, stderr string, exitCode int, err error)
}

// StreamCommandRunner is the optional capability of a CommandRunner that can tee a command's raw
// stdout and stderr into live writers while it runs.
type StreamCommandRunner interface {
	RunStream(ctx context.Context, bin string, args []string, stdin io.Reader, stdout, stderr io.Writer) (exitCode int, err error)
}

type execCommandRunner struct{}

func (execCommandRunner) Run(ctx context.Context, bin string, args []string, stdin io.Reader) (string, string, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", "", -1, err
	}
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // G204: bin is the vetted container runtime CLI configured for the engine
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = stdin
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	runErr := cmd.Run()
	stdoutStr := stdoutBuf.String()
	stderrStr := stderrBuf.String()
	if runErr == nil {
		return stdoutStr, stderrStr, 0, nil
	}
	exitCode := -1
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		exitCode = exitErr.ExitCode()
	}
	return stdoutStr, stderrStr, exitCode, runErr
}

// RunStream mirrors the child's output into stdout/stderr as it arrives.
func (execCommandRunner) RunStream(ctx context.Context, bin string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // G204: bin is the vetted container runtime CLI configured for the engine
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()
	if runErr == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return exitErr.ExitCode(), runErr
	}
	return -1, runErr
}

// PodmanEngineOptions configures a PodmanEngine.
type PodmanEngineOptions struct {
	RuntimeBin string
	GitAdapter GitAdapter
	Runner     CommandRunner
	// Brand controls generated container, sidecar, network, volume, and diagnostic prefixes.
	// A zero Brand defaults to brand.DefaultNib(); sofa callers pass brand.DefaultSofa().
	Brand brand.Config
	// Sleep waits for a retry delay while honoring ctx cancellation. Nil uses a context-aware
	// timer; Tier 1 tests inject a recorder so port-inspect retries never really sleep.
	Sleep func(ctx context.Context, delay time.Duration) error
	// TLSTempRoot is the directory under which the two-phase container_nesting sidecar PKI
	// stages its 0600 private keys. Empty defers to the process default temp directory.
	TLSTempRoot string
}

// sidecarResources records the sidecar container and temporary named volumes paired with a
// primary container that runs a nested container engine.
type sidecarResources struct {
	sidecarName string
	sockVol     string
	tmpVol      string
	// networkName is the dedicated CNI bridge of an isolated-kernel sidecar. It stays empty for the
	// shared-network-namespace UDS path, which reuses the sandbox network instead.
	networkName string
	// tlsOuterDir is the host-private 0700 root of the RSA-4096 sidecar PKI.
	tlsOuterDir string
	// isolatedBridge marks a sidecar whose primary container keeps its own network namespace and
	// therefore still owns the published plugin port.
	isolatedBridge bool
}

// PodmanEngine implements Engine against podman, docker, nerdctl, and katacontainer
// sandbox runtimes, resolving the owning CLI per call from the sandbox runtime.
type PodmanEngine struct {
	RuntimeBin string
	GitAdapter GitAdapter
	runner     CommandRunner
	brand      brand.Config

	// explicitBin is the caller-supplied CLI override. When empty the CLI is derived from each
	// sandbox runtime instead, so one engine drives every runtime in the same process.
	explicitBin      string
	containers       map[string]ContainerBackend
	containerSeq     map[string]uint64
	nextContainerSeq uint64
	sidecarSeq       map[string]uint64
	nextSidecarSeq   uint64

	// tlsTempRoot keeps every generated sidecar private key inside the run's temp directory so a
	// host with a shared /tmp never exposes an engine credential to another user.
	tlsTempRoot string

	sleep                 func(ctx context.Context, delay time.Duration) error
	mu                    sync.Mutex
	sidecars              map[string]sidecarResources
	pluginPortByContainer map[string]int
	pluginPortOwner       map[int]string
}

// globalContainerBackends shares container ownership across every PodmanEngine in this process.
// A cleanup engine (a daemon reaper, or a freshly constructed engine after a worker restart) can
// therefore never guess the wrong CLI and silently leak a container it does not own.
var globalContainerBackends sync.Map // map[string]ContainerBackend

// nerdctlPortAllocMu serializes concurrent nerdctl port-publishing container starts (nerdctl,
// katacontainer) across the process. nerdctl's ephemeral `-p 127.0.0.1::19500` port
// probe is not synchronized across concurrent CLI invocations and can assign the same host port
// to two containers started simultaneously.
var nerdctlPortAllocMu sync.Mutex

// NewPodmanEngine constructs a PodmanEngine with defaults for RuntimeBin ("podman"),
// GitAdapter (CLIAdapter), and Runner (os/exec).
func NewPodmanEngine(opts PodmanEngineOptions) *PodmanEngine {
	explicit := strings.TrimSpace(opts.RuntimeBin)
	bin := explicit
	if bin == "" {
		bin = "podman"
	}
	ga := opts.GitAdapter
	if ga == nil {
		ga = defaultGitAdapter()
	}
	runner := opts.Runner
	if runner == nil {
		runner = execCommandRunner{}
	}
	sleep := opts.Sleep
	if sleep == nil {
		sleep = sleepWithContext
	}
	brandCfg := opts.Brand
	if brandCfg == (brand.Config{}) {
		brandCfg = brand.DefaultNib()
	} else {
		brandCfg = brandCfg.WithDefaults()
	}
	return &PodmanEngine{
		RuntimeBin:  bin,
		GitAdapter:  ga,
		runner:      runner,
		sleep:       sleep,
		brand:       brandCfg,
		explicitBin: explicit,
		tlsTempRoot: strings.TrimSpace(opts.TLSTempRoot),
	}
}

// brandConfig returns the engine's effective brand configuration.
func (e *PodmanEngine) brandConfig() brand.Config {
	if e == nil || e.brand == (brand.Config{}) {
		return brand.DefaultNib()
	}
	return e.brand.WithDefaults()
}

// resolveLayoutBrand fills a zero layout brand from the engine brand so allocation, launch,
// mount budgeting, and cleanup all derive the same resource names.
func (e *PodmanEngine) resolveLayoutBrand(layout SessionMountLayout) SessionMountLayout {
	if layout.Brand == (brand.Config{}) {
		layout.Brand = e.brandConfig()
	}
	return layout
}

// effectiveBrand resolves an optional caller brand against the engine brand.
func (e *PodmanEngine) effectiveBrand(cfg brand.Config) brand.Config {
	if cfg == (brand.Config{}) {
		return e.brandConfig()
	}
	return cfg.WithDefaults()
}

// tlsRoot reports the staging root for container_nesting sidecar PKI material.
func (e *PodmanEngine) tlsRoot() string {
	if e == nil {
		return ""
	}
	return e.tlsTempRoot
}

// TLSTempRoot reports the staging root for container_nesting sidecar PKI material so callers can
// account for the isolated-kernel client mount before the container engine starts.
func (e *PodmanEngine) TLSTempRoot() string {
	return e.tlsRoot()
}

var _ Engine = (*PodmanEngine)(nil)
var _ VolumeManager = (*PodmanEngine)(nil)

func (e *PodmanEngine) runtimeBin() string {
	if e != nil && strings.TrimSpace(e.RuntimeBin) != "" {
		return strings.TrimSpace(e.RuntimeBin)
	}
	return "podman"
}

// effectiveExplicitBin reports the caller-supplied CLI override, if any. A directly constructed
// &PodmanEngine{RuntimeBin: "custom"} counts as an override; the "podman" default does not.
func (e *PodmanEngine) effectiveExplicitBin() string {
	if e == nil {
		return ""
	}
	if bin := strings.TrimSpace(e.explicitBin); bin != "" {
		return bin
	}
	if bin := strings.TrimSpace(e.RuntimeBin); bin != "" && bin != "podman" {
		return bin
	}
	return ""
}

// backendForSandbox resolves the CLI + OCI runtime that must serve cfg.
func (e *PodmanEngine) backendForSandbox(cfg sandboxspec.SandboxConfig) (ContainerBackend, error) {
	return ResolveSandboxBackend(cfg, e.effectiveExplicitBin())
}

// containerBin returns the CLI that owns containerName, falling back to the engine default when
// the container was never recorded (e.g. it predates this process).
func (e *PodmanEngine) containerBin(containerName string) string {
	if b, ok := e.lookupContainerBackend(containerName); ok {
		return b.CLIBin
	}
	return e.runtimeBin()
}

func (e *PodmanEngine) rememberContainer(name string, backend ContainerBackend) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	globalContainerBackends.Store(name, backend)
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.containers == nil {
		e.containers = map[string]ContainerBackend{}
	}
	if e.containerSeq == nil {
		e.containerSeq = map[string]uint64{}
	}
	e.nextContainerSeq++
	e.containers[name] = backend
	e.containerSeq[name] = e.nextContainerSeq
}

func (e *PodmanEngine) forgetContainer(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	globalContainerBackends.Delete(name)
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.containers, name)
	delete(e.containerSeq, name)
	e.releasePluginPortLocked(name)
}

func (e *PodmanEngine) claimPluginPort(name string, port int) error {
	if e == nil || port <= 0 {
		return nil
	}
	name = strings.TrimSpace(name)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pluginPortByContainer == nil {
		e.pluginPortByContainer = make(map[string]int)
	}
	if e.pluginPortOwner == nil {
		e.pluginPortOwner = make(map[int]string)
	}
	if owner, exists := e.pluginPortOwner[port]; exists && owner != name {
		return fmt.Errorf("published plugin port %d already owned by container %q", port, owner)
	}
	if prev, hadPrev := e.pluginPortByContainer[name]; hadPrev && prev != port {
		delete(e.pluginPortOwner, prev)
	}
	e.pluginPortByContainer[name] = port
	e.pluginPortOwner[port] = name
	return nil
}

func (e *PodmanEngine) releasePluginPortLocked(name string) {
	if e == nil {
		return
	}
	if port, ok := e.pluginPortByContainer[name]; ok {
		delete(e.pluginPortByContainer, name)
		if e.pluginPortOwner[port] == name {
			delete(e.pluginPortOwner, port)
		}
	}
}

func (e *PodmanEngine) lookupContainerBackend(name string) (ContainerBackend, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return ContainerBackend{}, false
	}
	if e != nil {
		e.mu.Lock()
		backend, ok := e.containers[name]
		e.mu.Unlock()
		if ok {
			return backend, true
		}
	}
	if value, ok := globalContainerBackends.Load(name); ok {
		if backend, ok := value.(ContainerBackend); ok {
			return backend, true
		}
	}
	return ContainerBackend{}, false
}

// rmSupportsTimeout reports whether cliBin is podman, the only supported runtime whose `rm`
// accepts -t <seconds>.
func rmSupportsTimeout(cliBin string) bool {
	base := strings.TrimSpace(cliBin)
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	return strings.EqualFold(base, "podman")
}

func (e *PodmanEngine) cmdRunner() CommandRunner {
	if e != nil && e.runner != nil {
		return e.runner
	}
	return execCommandRunner{}
}

func (e *PodmanEngine) gitAdapter() GitAdapter {
	if e != nil && e.GitAdapter != nil {
		return e.GitAdapter
	}
	return defaultGitAdapter()
}

func (e *PodmanEngine) storeSidecar(mainContainerName string, res sidecarResources) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sidecars == nil {
		e.sidecars = map[string]sidecarResources{}
	}
	if e.sidecarSeq == nil {
		e.sidecarSeq = map[string]uint64{}
	}
	e.nextSidecarSeq++
	e.sidecars[mainContainerName] = res
	e.sidecarSeq[mainContainerName] = e.nextSidecarSeq
}

func (e *PodmanEngine) lookupSidecar(mainContainerName string) (sidecarResources, bool) {
	if e == nil {
		return sidecarResources{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	res, ok := e.sidecars[mainContainerName]
	return res, ok
}

func (e *PodmanEngine) forgetSidecar(mainContainerName string) (sidecarResources, bool) {
	if e == nil {
		return sidecarResources{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	res, ok := e.sidecars[mainContainerName]
	if ok {
		delete(e.sidecars, mainContainerName)
		delete(e.sidecarSeq, mainContainerName)
	}
	return res, ok
}

// CreateVolume creates a runtime-native named volume using the CLI that owns sandbox.Runtime.
func (e *PodmanEngine) CreateVolume(ctx context.Context, sandbox sandboxspec.SandboxConfig, name string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	validated, err := validateNestingName(name, "volume")
	if err != nil {
		return err
	}
	backend, err := e.backendForSandbox(sandbox)
	if err != nil {
		return err
	}
	_, stderr, _, err := e.cmdRunner().Run(ctx, backend.CLIBin, []string{"volume", "create", validated}, nil)
	if err != nil {
		return fmt.Errorf("create volume %q: %w (%s)", validated, err, strings.TrimSpace(stderr))
	}
	return nil
}

// RemoveVolume force-removes a runtime-native named volume using the CLI that owns sandbox.Runtime.
func (e *PodmanEngine) RemoveVolume(ctx context.Context, sandbox sandboxspec.SandboxConfig, name string) error {
	backend, err := e.backendForSandbox(sandbox)
	if err != nil {
		return err
	}
	return e.removeVolumesWithBin(ctx, backend.CLIBin, name)
}

func (e *PodmanEngine) removeVolumesWithBin(ctx context.Context, cliBin string, names ...string) error {
	if len(names) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	validated := make([]string, 0, len(names))
	for _, name := range names {
		v, err := validateNestingName(name, "volume")
		if err != nil {
			return err
		}
		validated = append(validated, v)
	}
	args := append([]string{"volume", "rm", "-f"}, validated...)
	_, stderr, _, err := e.cmdRunner().Run(ctx, cliBin, args, nil)
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if isAbsentResource(stderr) {
		return nil
	}
	return fmt.Errorf("remove volumes %v via %s: %w (%s)", validated, cliBin, err, strings.TrimSpace(stderr))
}

// isAbsentResource reports whether the runtime said the resource was already gone, so repeated
// teardown stays idempotent.
func isAbsentResource(stderr string) bool {
	lower := strings.ToLower(stderr)
	for _, marker := range []string{
		"no such container",
		"no such volume",
		"no such network",
		"no such object",
		"does not exist",
		"not found",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// removeContainerWithVolumes force-removes a container together with the anonymous volumes it
// owns. The CLI is taken from the container ledger so a Kata MicroVM is never handed to podman.
// An already-absent container is not an error.
func (e *PodmanEngine) removeContainerWithVolumes(ctx context.Context, containerName string) error {
	if strings.TrimSpace(containerName) == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if backend, ok := e.lookupContainerBackend(containerName); ok {
		if err := e.removeContainerWithBin(ctx, backend, containerName); err != nil {
			return err
		}
		e.forgetContainer(containerName)
		return nil
	}

	// Orphan sweep: the owning engine is gone, so the ledger is cold. Never trust a single CLI
	// here - `podman rm` answering "no such container" says nothing about a Kata MicroVM that only
	// nerdctl can see. An explicit override still wins over probing.
	if bin := e.effectiveExplicitBin(); bin != "" {
		return e.removeContainerWithBin(ctx, ContainerBackend{CLIBin: bin, SupportsRmTimeout: rmSupportsTimeout(bin)}, containerName)
	}
	candidates := []ContainerBackend{
		{CLIBin: "podman", SupportsRmTimeout: true},
		{CLIBin: "docker"},
		{CLIBin: "nerdctl"},
	}
	available := make([]ContainerBackend, 0, len(candidates))
	for _, cand := range candidates {
		if _, lookErr := exec.LookPath(cand.CLIBin); lookErr == nil {
			available = append(available, cand)
		}
	}
	if len(available) == 0 {
		// No container CLI on PATH (pure fakeRunner tests, or a worker without an engine): fall back
		// to the engine default so teardown stays observable and retryable.
		bin := e.runtimeBin()
		available = append(available, ContainerBackend{CLIBin: bin, SupportsRmTimeout: rmSupportsTimeout(bin)})
	}
	var errs []error
	for _, cand := range available {
		if rmErr := e.removeContainerWithBin(ctx, cand, containerName); rmErr != nil {
			errs = append(errs, rmErr)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	e.forgetContainer(containerName)
	return nil
}

// removeContainerWithBin runs one idempotent `rm -f -v` through backend's CLI. Only podman accepts
// -t <seconds>; docker and nerdctl reject it.
func (e *PodmanEngine) removeContainerWithBin(ctx context.Context, backend ContainerBackend, containerName string) error {
	args := []string{"rm", "-f", "-v"}
	if backend.SupportsRmTimeout {
		args = append(args, "-t", "2")
	}
	args = append(args, containerName)
	_, stderr, _, err := e.cmdRunner().Run(ctx, backend.CLIBin, args, nil)
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if isAbsentResource(stderr) {
		return nil
	}
	return fmt.Errorf("remove container %q via %s: %w (%s)", containerName, backend.CLIBin, err, strings.TrimSpace(stderr))
}

// releaseSidecarResources removes the primary container, its sidecar and the temporary volumes in
// reverse creation order. The registry entry is dropped only once every owned resource is
// confirmed removed, so a transient or canceled teardown stays retryable through RemoveContainer.
// A caller-supplied image-store volume is never touched.
func (e *PodmanEngine) releaseSidecarResources(ctx context.Context, mainContainerName string, res sidecarResources) error {
	// Removing the primary container drops its ledger entry, so the CLI that owns every sidecar
	// resource is captured before the first teardown step.
	cliBin := e.containerBin(mainContainerName)
	var errs []error
	if err := e.removeContainerWithVolumes(ctx, mainContainerName); err != nil {
		errs = append(errs, err)
	}
	if name := strings.TrimSpace(res.sidecarName); name != "" {
		if res.isolatedBridge {
			// A rootful sidecar runs inner containers as UID 0 over the shared workspace, so it may
			// leave 0000 subdirectories that block a non-root worker's host-side cleanup.
			e.releaseWorkspaceOwnership(cliBin, name)
		}
		if err := e.removeContainerWithVolumes(ctx, name); err != nil {
			errs = append(errs, err)
		}
	}
	volumes := make([]string, 0, 2)
	for _, vol := range []string{res.sockVol, res.tmpVol} {
		if strings.TrimSpace(vol) != "" {
			volumes = append(volumes, vol)
		}
	}
	// The temporary volumes were created by the CLI of the outer sandbox runtime.
	if err := e.removeVolumesWithBin(ctx, cliBin, volumes...); err != nil {
		errs = append(errs, err)
	}
	if network := strings.TrimSpace(res.networkName); network != "" {
		if err := e.removeNetwork(ctx, cliBin, network); err != nil {
			errs = append(errs, err)
		}
	}
	if dir := strings.TrimSpace(res.tlsOuterDir); dir != "" {
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, fmt.Errorf("remove sidecar TLS bundle %q: %w", dir, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	e.forgetSidecar(mainContainerName)
	return nil
}

// releaseWorkspaceOwnership best-effort hands /workspace back to the worker uid after an isolated
// sidecar ran inner containers as root. The two-second budget is independent from the caller's
// context so an already-cancelled teardown still attempts the hand-back, and every error is
// ignored: a failed chmod must never block resource reclamation.
func (e *PodmanEngine) releaseWorkspaceOwnership(cliBin, sidecarName string) {
	permCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, _, _ = e.cmdRunner().Run(permCtx, cliBin,
		[]string{"exec", sidecarName, "chmod", "-R", "u+rwX,go+rX", DefaultContainerWorkingDir}, nil)
}

// createNetwork creates the dedicated isolated-kernel CNI bridge. An already-existing bridge is
// treated as success so a retried start stays idempotent.
func (e *PodmanEngine) createNetwork(ctx context.Context, cliBin, name string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	validated, err := validateNestingName(name, "network")
	if err != nil {
		return err
	}
	_, stderr, _, err := e.cmdRunner().Run(ctx, cliBin, []string{"network", "create", validated}, nil)
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if strings.Contains(strings.ToLower(stderr), "already exists") {
		return nil
	}
	return fmt.Errorf("create network %q via %s: %w (%s)", validated, cliBin, err, strings.TrimSpace(stderr))
}

// removeNetwork deletes the dedicated isolated-kernel CNI bridge, tolerating an absent bridge so
// repeated teardown stays idempotent.
func (e *PodmanEngine) removeNetwork(ctx context.Context, cliBin, name string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	validated, err := validateNestingName(name, "network")
	if err != nil {
		return err
	}
	_, stderr, _, err := e.cmdRunner().Run(ctx, cliBin, []string{"network", "rm", validated}, nil)
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if isAbsentResource(stderr) {
		return nil
	}
	return fmt.Errorf("remove network %q via %s: %w (%s)", validated, cliBin, err, strings.TrimSpace(stderr))
}

func (e *PodmanEngine) cleanupContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), nestingCleanupTimeout)
}

// waitForSidecar polls the nested engine daemon inside sidecarName until it reports ready or the
// configured startup_timeout elapses. Every probe runs under a deadline derived from
// startup_timeout, so a wedged engine command cannot outlive the deadline and a readiness signal
// observed after the deadline is rejected.
func (e *PodmanEngine) waitForSidecar(ctx context.Context, cliBin string, sandbox sandboxspec.SandboxConfig, sidecarName string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	runtimeName, err := validateNestedRuntime(nestingRuntimeOrEmpty(sandbox.ContainerNesting))
	if err != nil {
		return err
	}
	timeout, err := parseNestingStartupTimeout(nestingStartupTimeoutOrEmpty(sandbox.ContainerNesting))
	if err != nil {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	probeArgs := sidecarProbeArgs(sidecarName, runtimeName)
	var lastStderr string
	notReady := func() error {
		if lastStderr != "" {
			return fmt.Errorf("nested engine sidecar %q did not become ready within %s: %s", sidecarName, timeout, lastStderr)
		}
		return fmt.Errorf("nested engine sidecar %q did not become ready within %s", sidecarName, timeout)
	}

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if probeCtx.Err() != nil {
			return notReady()
		}
		_, stderr, exitCode, probeErr := e.cmdRunner().Run(probeCtx, cliBin, probeArgs, nil)
		if s := strings.TrimSpace(stderr); s != "" {
			lastStderr = s
		}
		// Cancellation of the caller's context always wins over a readiness result.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		// The deadline may have elapsed while the probe was running; a late success is not ready.
		if probeCtx.Err() != nil {
			return notReady()
		}
		if probeErr == nil && exitCode == 0 {
			return nil
		}

		timer := time.NewTimer(nestingProbeInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-probeCtx.Done():
			timer.Stop()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return notReady()
		case <-timer.C:
		}
	}
}

func nestingRuntimeOrEmpty(nesting *sandboxspec.ContainerNestingSpec) string {
	if nesting == nil {
		return ""
	}
	return nesting.Runtime
}

func nestingStartupTimeoutOrEmpty(nesting *sandboxspec.ContainerNestingSpec) string {
	if nesting == nil {
		return ""
	}
	return nesting.StartupTimeout
}

// prepareNestingRunArgs renders primary container args, starting the sidecar and its temporary
// volumes first when container nesting is enabled. The returned cleanup reverses the setup in
// main-then-sidecar-then-volumes order, reports every removal failure, and never removes an
// externally supplied image-store volume. Any setup failure rolls the partial setup back and
// joins the rollback error into the returned error.
func (e *PodmanEngine) prepareNestingRunArgs(ctx context.Context, layout SessionMountLayout) ([]string, func() error, error) {
	noop := func() error { return nil }
	layout = e.resolveLayoutBrand(layout)
	backend, err := e.backendForSandbox(layout.Sandbox)
	if err != nil {
		return nil, noop, err
	}
	// Ownership is registered before `run` so any later teardown - including from another engine in
	// this process - dispatches to the CLI that actually created the container.
	e.rememberContainer(layout.ContainerName, backend)
	if layout.Sandbox.ContainerNesting == nil {
		args, err := BuildRunArgs(layout)
		return args, noop, err
	}
	mainName := strings.TrimSpace(layout.ContainerName)
	if mainName == "" {
		return nil, noop, errors.New("container name is required when container nesting is enabled")
	}
	// An isolated kernel (Kata dual MicroVM / gVisor DinG) cannot share a network namespace or a
	// unix socket, so it runs the dedicated CNI bridge + mTLS sidecar orchestration instead.
	if sandboxspec.IsIsolatedKernelRuntime(layout.Sandbox.Runtime) {
		return e.prepareIsolatedNestingRunArgs(ctx, layout, backend)
	}
	res := sidecarResources{
		sidecarName: nestingSidecarNameFor(layout.brandConfig(), mainName),
	}
	res.sockVol, res.tmpVol = nestingVolumeNamesFor(layout.brandConfig(), mainName)

	// Ownership is registered before any resource exists so a partially created setup and a failed
	// rollback both stay retryable through RemoveContainer.
	e.storeSidecar(mainName, res)
	e.rememberContainer(res.sidecarName, backend)
	cleanup := func() error {
		cleanupCtx, cancel := e.cleanupContext()
		defer cancel()
		return e.releaseSidecarResources(cleanupCtx, mainName, res)
	}
	rollback := func(cause error) error {
		if cleanupErr := cleanup(); cleanupErr != nil {
			return errors.Join(cause, fmt.Errorf("roll back nested sidecar for %q: %w", mainName, cleanupErr))
		}
		return cause
	}

	if err := e.CreateVolume(ctx, layout.Sandbox, res.sockVol); err != nil {
		return nil, noop, rollback(err)
	}
	if err := e.CreateVolume(ctx, layout.Sandbox, res.tmpVol); err != nil {
		return nil, noop, rollback(err)
	}
	sidecarArgs, err := BuildSidecarRunArgs(layout, res.sidecarName, res.sockVol, res.tmpVol)
	if err != nil {
		return nil, noop, rollback(err)
	}
	if _, stderr, _, err := e.cmdRunner().Run(ctx, backend.CLIBin, sidecarArgs, nil); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, noop, rollback(ctxErr)
		}
		return nil, noop, rollback(fmt.Errorf("start nested engine sidecar %q: %w (%s)", res.sidecarName, err, strings.TrimSpace(stderr)))
	}
	if err := e.waitForSidecar(ctx, backend.CLIBin, layout.Sandbox, res.sidecarName); err != nil {
		return nil, noop, rollback(err)
	}
	runArgs, err := buildRunArgs(layout, res.sidecarName)
	if err != nil {
		return nil, noop, rollback(err)
	}
	return runArgs, cleanup, nil
}

// isolatedSidecarIPFormat renders the bridge address of a sidecar. A Kata MicroVM reports its
// address only through NetworkSettings.Networks, so stdout is read (never stderr) and the
// top-level IPAddress is kept as a fallback.
const isolatedSidecarIPFormat = "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}{{.NetworkSettings.IPAddress}}"

// parseIsolatedSidecarIP returns the first usable, non-loopback address of an inspect reply.
func parseIsolatedSidecarIP(raw string) (string, bool) {
	for _, field := range strings.Fields(raw) {
		ip := net.ParseIP(field)
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
			continue
		}
		return ip.String(), true
	}
	return "", false
}

// pollIsolatedSidecar runs attempt until it reports ready or the startup deadline elapses. The
// deadline context is derived from startup_timeout once, so both the address and readiness phases
// share one budget and no wedge can outlive it.
func (e *PodmanEngine) pollIsolatedSidecar(startCtx, probeCtx context.Context, sidecarName, what string,
	attempt func(context.Context) (string, bool, string)) (string, error) {
	var lastDetail string
	notReady := func() error {
		if lastDetail != "" {
			return fmt.Errorf("isolated-kernel sidecar %q %s within the startup timeout: %s", sidecarName, what, lastDetail)
		}
		return fmt.Errorf("isolated-kernel sidecar %q %s within the startup timeout", sidecarName, what)
	}
	for {
		if ctxErr := startCtx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		if probeCtx.Err() != nil {
			return "", notReady()
		}
		value, ready, detail := attempt(probeCtx)
		// Cancellation of the caller's context always wins over a readiness result.
		if ctxErr := startCtx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		if probeCtx.Err() != nil {
			return "", notReady()
		}
		if ready {
			return value, nil
		}
		if detail != "" {
			lastDetail = detail
		}
		timer := time.NewTimer(nestingProbeInterval)
		select {
		case <-startCtx.Done():
			timer.Stop()
			return "", startCtx.Err()
		case <-probeCtx.Done():
			timer.Stop()
			return "", notReady()
		case <-timer.C:
		}
	}
}

// prepareIsolatedNestingRunArgs starts the dedicated CNI bridge, the RSA-4096 mTLS engine sidecar
// and the 0600 probe, activates the server certificate for the observed sidecar address, and only
// then renders the zero-privilege primary container arguments. Every step failure rolls the whole
// partial setup back in reverse order; nothing is leaked.
func (e *PodmanEngine) prepareIsolatedNestingRunArgs(ctx context.Context, layout SessionMountLayout, backend ContainerBackend) ([]string, func() error, error) {
	noop := func() error { return nil }
	layout = e.resolveLayoutBrand(layout)
	mainName := strings.TrimSpace(layout.ContainerName)
	if mainName == "" {
		return nil, noop, errors.New("container name is required when container nesting is enabled")
	}
	// Phase one mints every RSA-4096 private key before the sidecar starts, so key generation never
	// sits on the readiness critical path.
	tlsBundle, err := PrepareSidecarTLSBundle(e.tlsTempRoot)
	if err != nil {
		return nil, noop, err
	}
	_, tmpVol := nestingVolumeNamesFor(layout.brandConfig(), mainName)
	res := sidecarResources{
		sidecarName:    nestingSidecarNameFor(layout.brandConfig(), mainName),
		tmpVol:         tmpVol,
		networkName:    nestingNetworkNameFor(layout.brandConfig(), mainName),
		tlsOuterDir:    tlsBundle.OuterHostDir,
		isolatedBridge: true,
	}
	// Ownership is registered before any resource exists so a partially created setup and a failed
	// rollback both stay retryable through RemoveContainer.
	e.storeSidecar(mainName, res)
	e.rememberContainer(res.sidecarName, backend)
	cleanup := func() error {
		cleanupCtx, cancel := e.cleanupContext()
		defer cancel()
		return e.releaseSidecarResources(cleanupCtx, mainName, res)
	}
	rollback := func(cause error) error {
		if cleanupErr := cleanup(); cleanupErr != nil {
			return errors.Join(cause, fmt.Errorf("roll back isolated nested sidecar for %q: %w", mainName, cleanupErr))
		}
		return cause
	}

	tlsClientInNibRO := layout.isDualRoot() && sandboxspec.IsIsolatedKernelRuntime(layout.Sandbox.Runtime)
	if tlsClientInNibRO {
		if stageErr := tlsBundle.StageClientCerts(filepath.Join(layout.nibRORootDir(), "engine-tls")); stageErr != nil {
			return nil, noop, rollback(fmt.Errorf("stage isolated nesting TLS client certificates: %w", stageErr))
		}
	}

	if err := e.startIsolatedNestingSidecar(ctx, layout, backend, res, tlsBundle, rollback); err != nil {
		return nil, noop, err
	}
	sidecarIP, err := e.awaitIsolatedNestingSidecar(ctx, layout, backend, res, tlsBundle, rollback)
	if err != nil {
		return nil, noop, err
	}

	runArgs, err := buildRunArgsWithNesting(layout, "", &isolatedNestingAttach{
		networkName:      res.networkName,
		tmpVol:           res.tmpVol,
		tlsClientHostDir: tlsBundle.ClientHostDir,
		sidecarIP:        sidecarIP,
		tlsClientInNibRO: tlsClientInNibRO,
	})
	if err != nil {
		return nil, noop, rollback(err)
	}
	return runArgs, cleanup, nil
}

func (e *PodmanEngine) startIsolatedNestingSidecar(
	ctx context.Context,
	layout SessionMountLayout,
	backend ContainerBackend,
	res sidecarResources,
	tlsBundle *SidecarTLSBundle,
	rollback func(error) error,
) error {
	if err := e.createNetwork(ctx, backend.CLIBin, res.networkName); err != nil {
		return rollback(err)
	}
	if err := e.CreateVolume(ctx, layout.Sandbox, res.tmpVol); err != nil {
		return rollback(err)
	}
	sidecarArgs, err := BuildIsolatedSidecarRunArgs(layout, res.sidecarName, res.networkName, res.tmpVol, tlsBundle.ServerHostDir)
	if err != nil {
		return rollback(err)
	}
	if _, stderr, _, runErr := e.cmdRunner().Run(ctx, backend.CLIBin, sidecarArgs, nil); runErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return rollback(ctxErr)
		}
		return rollback(fmt.Errorf("start isolated-kernel sidecar %q: %w (%s)", res.sidecarName, runErr, strings.TrimSpace(stderr)))
	}
	return nil
}

func (e *PodmanEngine) awaitIsolatedNestingSidecar(
	ctx context.Context,
	layout SessionMountLayout,
	backend ContainerBackend,
	res sidecarResources,
	tlsBundle *SidecarTLSBundle,
	rollback func(error) error,
) (string, error) {
	timeout, err := parseNestingStartupTimeout(nestingStartupTimeoutOrEmpty(layout.Sandbox.ContainerNesting))
	if err != nil {
		return "", rollback(err)
	}
	probeCtx, cancelProbe := context.WithTimeout(ctx, timeout)
	defer cancelProbe()

	inspectArgs := []string{"inspect", "--format", isolatedSidecarIPFormat, res.sidecarName}
	sidecarIP, err := e.pollIsolatedSidecar(ctx, probeCtx, res.sidecarName, "did not publish a bridge address",
		func(pc context.Context) (string, bool, string) {
			stdout, stderr, _, inspectErr := e.cmdRunner().Run(pc, backend.CLIBin, inspectArgs, nil)
			if inspectErr != nil {
				return "", false, strings.TrimSpace(stderr)
			}
			ip, ok := parseIsolatedSidecarIP(stdout)
			return ip, ok, ""
		})
	if err != nil {
		return "", rollback(err)
	}
	// Phase two performs exactly one RSA signature for the observed address, then publishes the
	// ready marker the sidecar entrypoint is waiting on.
	if err := tlsBundle.ActivateServerCert(sidecarIP); err != nil {
		return "", rollback(err)
	}
	containerRoot, err := NormalizeContainerRoot(layout.ContainerRoot)
	if err != nil {
		return "", rollback(err)
	}
	probeArgs := isolatedSidecarProbeArgs(res.sidecarName, containerRoot)
	if _, err := e.pollIsolatedSidecar(ctx, probeCtx, res.sidecarName, "did not become ready",
		func(pc context.Context) (string, bool, string) {
			_, stderr, exitCode, probeErr := e.cmdRunner().Run(pc, backend.CLIBin, probeArgs, nil)
			if probeErr == nil && exitCode == 0 {
				return "", true, ""
			}
			return "", false, strings.TrimSpace(stderr)
		}); err != nil {
		return "", rollback(err)
	}
	return sidecarIP, nil
}

// DetectPlatform queries the container engine and normalizes its target Linux OS/architecture.
// Without an explicit override it probes every supported CLI, so a box that only ships docker or
// nerdctl still reports its platform.
func (e *PodmanEngine) DetectPlatform(ctx context.Context) (Platform, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	formats := []string{
		"{{.Version.OsArch}}",
		"{{.Host.OS}}/{{.Host.Arch}}",
		"{{.OSType}}/{{.Architecture}}",
	}
	bins := []string{"podman", "docker", "nerdctl"}
	if explicit := e.effectiveExplicitBin(); explicit != "" {
		bins = []string{explicit}
	}
	var errs []string
	for _, bin := range bins {
		for _, tmpl := range formats {
			stdout, stderr, _, err := e.cmdRunner().Run(ctx, bin, []string{"info", "--format", tmpl}, nil)
			if err != nil {
				if ctx.Err() != nil {
					return Platform{}, ctx.Err()
				}
				errs = append(errs, fmt.Sprintf("%s %s: %v (%s)", bin, tmpl, err, strings.TrimSpace(stderr)))
				continue
			}
			if p, ok := parseOSArch(stdout); ok {
				if err := p.Validate(); err != nil {
					return Platform{}, err
				}
				return p, nil
			}
			errs = append(errs, fmt.Sprintf("%s %s: unparseable output %q", bin, tmpl, strings.TrimSpace(stdout)))
		}
	}
	return Platform{}, fmt.Errorf("detect container engine platform via %s: %s", strings.Join(bins, ", "), strings.Join(errs, "; "))
}

func parseOSArch(raw string) (Platform, bool) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 {
		return Platform{}, false
	}
	osPart := strings.TrimSpace(parts[0])
	archPart := strings.TrimSpace(parts[1])
	switch archPart {
	case "x86_64":
		archPart = "amd64"
	case "aarch64":
		archPart = "arm64"
	}
	if osPart == "" || archPart == "" {
		return Platform{}, false
	}
	return Platform{OS: osPart, Arch: archPart}, true
}

// Exec runs command inside an already-running container via `<runtimeBin> exec -i`.
// Non-zero command exit codes are returned in ExecResult.ExitCode with err == nil;
// errors are returned only on context cancellation/timeout or CLI spawn failures.
func (e *PodmanEngine) Exec(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader) (ExecResult, error) {
	return e.ExecStream(ctx, containerName, workDir, command, env, stdin, nil, nil)
}

// ExecStream runs command inside an already-running container via `<runtimeBin> exec -i` and
// mirrors its raw stdout/stderr into the supplied writers as the process produces them. The
// captured ExecResult stays bounded, so a runaway tool can never exhaust worker memory.
func (e *PodmanEngine) ExecStream(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader, stdoutStream, stderrStream io.Writer) (ExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(containerName) == "" {
		return ExecResult{ExitCode: -1}, errors.New("container name is required for exec")
	}
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return ExecResult{ExitCode: -1}, errors.New("exec command must not be empty")
	}
	resolvedWorkDir, err := ResolveContainerWorkDir(workDir)
	if err != nil {
		return ExecResult{ExitCode: -1}, err
	}

	args := []string{"exec", "-i", "-w", resolvedWorkDir}
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		for k := range env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "-e", k+"="+env[k])
		}
	}
	args = append(args, containerName)
	args = append(args, command...)
	cliBin := e.containerBin(containerName)

	if stdoutStream == nil && stderrStream == nil {
		stdout, stderr, exitCode, runErr := e.cmdRunner().Run(ctx, cliBin, args, stdin)
		if runErr == nil {
			return newExecResult(stdout, stderr, exitCode), nil
		}
		if ctx.Err() != nil {
			return newExecResult(stdout, stderr, exitCode), ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) || exitCode >= 0 {
			return newExecResult(stdout, stderr, exitCode), nil
		}
		return newExecResult(stdout, stderr, -1), fmt.Errorf("container exec %q: %w", containerName, runErr)
	}

	stdoutBuf := NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)
	stderrBuf := NewCappedBuffer(DefaultMaxCapturedStdioBytes + 1)
	var stdoutWriter io.Writer = stdoutBuf
	if stdoutStream != nil {
		stdoutWriter = io.MultiWriter(stdoutBuf, NewSafeStreamWriter(stdoutStream))
	}
	var stderrWriter io.Writer = stderrBuf
	if stderrStream != nil {
		stderrWriter = io.MultiWriter(stderrBuf, NewSafeStreamWriter(stderrStream))
	}

	var exitCode int
	var runErr error
	if streamRunner, ok := e.cmdRunner().(StreamCommandRunner); ok {
		exitCode, runErr = streamRunner.RunStream(ctx, cliBin, args, stdin, stdoutWriter, stderrWriter)
	} else {
		stdout, stderr, bufferedExit, bufferedErr := e.cmdRunner().Run(ctx, cliBin, args, stdin)
		_, _ = stdoutWriter.Write([]byte(stdout))
		_, _ = stderrWriter.Write([]byte(stderr))
		exitCode, runErr = bufferedExit, bufferedErr
	}

	result := newExecResult(stdoutBuf.String(), stderrBuf.String(), exitCode)
	if runErr == nil {
		return result, nil
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) || exitCode >= 0 {
		return result, nil
	}
	result.ExitCode = -1
	return result, fmt.Errorf("container exec %q: %w", containerName, runErr)
}

// StartDetached launches a detached container with a unique name and returns that container name.
// With container nesting enabled it first creates the socket/temp volumes, starts the sidecar and
// waits for it to become ready before starting the primary container in the sidecar network.
func (e *PodmanEngine) StartDetached(ctx context.Context, layout SessionMountLayout) (containerName string, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	layoutCopy := layout
	layoutCopy.Detached = true
	layoutCopy = e.resolveLayoutBrand(layoutCopy)
	if strings.TrimSpace(layoutCopy.ContainerName) == "" {
		layoutCopy.ContainerName = layoutCopy.brandConfig().AppName + "-" + uuid.NewString()[:12]
	}
	if layoutCopy.Sandbox.ContainerNesting == nil {
		backend, err := e.backendForSandbox(layoutCopy.Sandbox)
		if err != nil {
			return "", err
		}
		runArgs, err := BuildRunArgs(layoutCopy)
		if err != nil {
			return "", err
		}
		e.rememberContainer(layoutCopy.ContainerName, backend)
		_, stderr, _, err := e.cmdRunner().Run(ctx, backend.CLIBin, runArgs, nil)
		if err != nil {
			e.forgetContainer(layoutCopy.ContainerName)
			return "", fmt.Errorf("start detached container %q: %w (%s)", layoutCopy.ContainerName, err, strings.TrimSpace(stderr))
		}
		return layoutCopy.ContainerName, nil
	}

	mainName := layoutCopy.ContainerName
	runArgs, cleanup, err := e.prepareNestingRunArgs(ctx, layoutCopy)
	if err != nil {
		return "", err
	}
	started := false
	defer func() {
		if started {
			return
		}
		// Reverse cleanup: main container, sidecar, then both temporary volumes. Removal failures
		// are joined into the returned error instead of being discarded.
		if cleanupErr := cleanup(); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("roll back nested sidecar for %q: %w", mainName, cleanupErr))
		}
	}()

	backend, err := e.backendForSandbox(layoutCopy.Sandbox)
	if err != nil {
		return "", err
	}
	if _, stderr, _, err := e.cmdRunner().Run(ctx, backend.CLIBin, runArgs, nil); err != nil {
		e.forgetContainer(mainName)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", fmt.Errorf("start detached container %q: %w (%s)", mainName, err, strings.TrimSpace(stderr))
	}
	started = true
	return mainName, nil
}

// RemoveContainer force-removes a container if it still exists, together with any anonymous
// volumes it owns. When the container owns a nested container sidecar, the sidecar and its
// temporary volumes are removed as well; an externally supplied image-store volume is never
// touched. Ownership is retained until every owned resource is confirmed removed, so a transient
// or canceled teardown can be retried by calling RemoveContainer again.
func (e *PodmanEngine) RemoveContainer(ctx context.Context, containerName string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	name := strings.TrimSpace(containerName)
	if name == "" {
		return nil
	}
	res, hasSidecar := e.lookupSidecar(name)
	if !hasSidecar {
		return e.removeContainerWithVolumes(ctx, name)
	}
	return e.releaseSidecarResources(ctx, name, res)
}

const (
	defaultPortRetryMaxAttempts    = 4
	defaultPortRetryInitialBackoff = 200 * time.Millisecond
	defaultPortRetryMaxBackoff     = 2 * time.Second
)

// nonRetryablePortErrorPatterns are deterministic port-inspection rejections. They always win over
// a transient phrase in the same output so an absent container or invalid port never consumes the
// retry budget and masks the real caller error.
var nonRetryablePortErrorPatterns = []string{
	"no such container",
	"container not found",
	"no container with name or id",
	"invalid container port",
	"invalid port",
}

// transientPortErrorPatterns is the explicit allowlist of CLI/WSL failures worth retrying right
// after `run -d`. Unknown failures fail fast rather than being blanket-retried.
var transientPortErrorPatterns = []string{
	"exit status 0xffffffff",
	"exit status 4294967295",
	"exit status -1",
	"0xffffffff",
	"4294967295",
	"wsl proxy",
	"wsl relay",
	"wsl: proxy",
	"wsl: relay",
	"proxyconnect",
	"relay failure",
	"connection reset by peer",
	"broken pipe",
	"temporarily unavailable",
}

type portRetryOptions struct {
	maxAttempts    int
	initialBackoff time.Duration
	maxBackoff     time.Duration
	sleep          func(context.Context, time.Duration) error
}

func (e *PodmanEngine) portRetryConfig() portRetryOptions {
	opts := portRetryOptions{
		maxAttempts:    defaultPortRetryMaxAttempts,
		initialBackoff: defaultPortRetryInitialBackoff,
		maxBackoff:     defaultPortRetryMaxBackoff,
		sleep:          sleepWithContext,
	}
	if e != nil && e.sleep != nil {
		opts.sleep = e.sleep
	}
	return opts
}

func sleepWithContext(ctx context.Context, delay time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func portRetryBackoff(initial, maximum time.Duration, attempt int) time.Duration {
	if initial <= 0 {
		return 0
	}
	if maximum < initial {
		maximum = initial
	}
	delay := initial
	for i := 1; i < attempt; i++ {
		if delay >= maximum || delay > maximum/2 {
			return maximum
		}
		delay *= 2
	}
	if delay > maximum {
		return maximum
	}
	return delay
}

func isTransientPortFailure(err error, stderr string, exitCode int) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error() + "\n" + stderr)
	for _, pattern := range nonRetryablePortErrorPatterns {
		if strings.Contains(text, pattern) {
			return false
		}
	}
	if strings.Contains(text, "wsl") && (strings.Contains(text, "proxy") || strings.Contains(text, "relay")) {
		return true
	}
	for _, pattern := range transientPortErrorPatterns {
		if strings.Contains(text, pattern) {
			return true
		}
	}
	return exitCode == -1 || int64(exitCode) == 0xffffffff
}

func portAttemptError(containerPort int, target, stderr string, exitCode int, err error) error {
	if err != nil {
		return fmt.Errorf("inspect port %d on container %q: %w (%s)", containerPort, target, err, strings.TrimSpace(stderr))
	}
	return fmt.Errorf("inspect port %d on container %q: container runtime exited with code %d (%s)", containerPort, target, exitCode, strings.TrimSpace(stderr))
}

// Port queries the published host address (e.g. "127.0.0.1:49152") for containerPort.
// For a container backed by a nested engine sidecar the query is redirected to the sidecar,
// which owns the port publication for the shared network namespace. The first query runs
// immediately after `run -d`, so transient CLI/WSL failures and an unready empty publication are
// retried with bounded exponential backoff; deterministic errors and ctx cancellation fail fast.
func (e *PodmanEngine) Port(ctx context.Context, containerName string, containerPort int) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	target := containerName
	// Only a sidecar that shares the primary network namespace owns the publication. An isolated
	// kernel keeps two network namespaces, so the primary container publishes the port itself.
	if res, ok := e.lookupSidecar(containerName); ok && !res.isolatedBridge && strings.TrimSpace(res.sidecarName) != "" {
		target = res.sidecarName
	}
	opts := e.portRetryConfig()
	for attempt := 1; attempt <= opts.maxAttempts; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		stdout, stderr, exitCode, err := e.cmdRunner().Run(ctx, e.containerBin(target), []string{"port", target, fmt.Sprintf("%d", containerPort)}, nil)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", err
		}

		var attemptErr error
		retryable := false
		if err == nil && exitCode == 0 {
			addr, _, normalizeErr := NormalizePublishedLoopbackAddr(stdout)
			if normalizeErr == nil {
				return addr, nil
			}
			attemptErr = fmt.Errorf("inspect port %d on container %q: %w", containerPort, target, normalizeErr)
			retryable = strings.TrimSpace(stdout) == ""
		} else {
			attemptErr = portAttemptError(containerPort, target, stderr, exitCode, err)
			retryable = isTransientPortFailure(err, stderr, exitCode)
		}

		if !retryable {
			return "", attemptErr
		}
		if attempt >= opts.maxAttempts {
			return "", fmt.Errorf("inspect port %d on container %q failed after %d attempts: %w", containerPort, target, attempt, attemptErr)
		}

		if sleepErr := opts.sleep(ctx, portRetryBackoff(opts.initialBackoff, opts.maxBackoff, attempt)); sleepErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", ctxErr
			}
			return "", sleepErr
		}
	}
	return "", fmt.Errorf("inspect port %d on container %q: retry loop exhausted", containerPort, target)
}

// RunCommands sequentially executes each command in an isolated short-lived container.
// When RequireCleanWorktree is true, it snapshots pre-command workspace state (preserving
// pre-existing uncommitted Worker edits) and rejects + restores any additions, deletions,
// or mutations introduced by the command.
//
// When ContainerName is set every command execs into the shared epoch container instead;
// that path never judges the workspace, because the runner anchors and restores the epoch workspace
// around each command itself.
func (e *PodmanEngine) RunCommands(ctx context.Context, spec CommandBatchSpec) (*CommandFailure, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(spec.Commands) == 0 {
		return nil, nil
	}
	if err := spec.Sandbox.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(spec.HostWorkspaceDir) == "" {
		return nil, errors.New("command host workspace directory is required")
	}
	if _, err := ResolveCommandContainerPrefix(spec.ContainerPrefix); err != nil {
		return nil, err
	}

	if existing := strings.TrimSpace(spec.ContainerName); existing != "" {
		for _, command := range spec.Commands {
			failure, err := e.execCommand(ctx, spec, existing, command)
			if err != nil {
				if failure != nil {
					return failure, err
				}
				return nil, err
			}
			if failure != nil {
				return failure, nil
			}
		}
		return nil, nil
	}

	for _, command := range spec.Commands {
		failure, err := e.runCommand(ctx, spec, command)
		if err != nil {
			if failure != nil {
				return failure, err
			}
			return nil, err
		}
		if failure != nil {
			return failure, nil
		}
	}

	return nil, nil
}

// runCommand executes one command in a short-lived isolated container. When container
// nesting is enabled a fresh sidecar (never reusing an image store) is started before the command
// and the sidecar plus its temporary volumes are destroyed on every return path.
func (e *PodmanEngine) runCommand(ctx context.Context, spec CommandBatchSpec, command CommandSpec) (failure *CommandFailure, err error) {
	timeout, ga, cmd, containerName, backend, layout, err := e.preparePodmanCommand(spec, command)
	if err != nil {
		return nil, err
	}
	runArgs, cleanup, err := e.prepareNestingRunArgs(ctx, layout)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = joinCommandCleanupErr(err, cleanup(), command.Name)
	}()

	snap, err := capturePodmanCommandSnapshot(ctx, ga, spec, command)
	if err != nil {
		return nil, err
	}
	stdout, stderr, exitCode, runErr, timedOut := e.runPodmanCommand(ctx, backend, runArgs, containerName, timeout)
	return e.finishPodmanCommand(ctx, spec, command, ga, snap, cmd, stdout, stderr, exitCode, runErr, timedOut)
}

func (e *PodmanEngine) preparePodmanCommand(
	spec CommandBatchSpec,
	command CommandSpec,
) (time.Duration, GitAdapter, []string, string, ContainerBackend, SessionMountLayout, error) {
	if len(command.Command) == 0 || strings.TrimSpace(command.Command[0]) == "" {
		return 0, nil, nil, "", ContainerBackend{}, SessionMountLayout{}, fmt.Errorf("command %q command must not be empty", command.Name)
	}
	timeout, err := time.ParseDuration(command.Timeout)
	if err != nil || timeout <= 0 {
		return 0, nil, nil, "", ContainerBackend{}, SessionMountLayout{}, fmt.Errorf("command %q timeout %q must be a positive duration", command.Name, command.Timeout)
	}
	containerRoot, err := NormalizeContainerRoot(spec.ContainerRoot)
	if err != nil {
		return 0, nil, nil, "", ContainerBackend{}, SessionMountLayout{}, err
	}
	prefix, err := ResolveCommandContainerPrefix(spec.ContainerPrefix)
	if err != nil {
		return 0, nil, nil, "", ContainerBackend{}, SessionMountLayout{}, err
	}
	ga := e.gitAdapter()
	cmd := relocatePodmanCommandArgs(command.Command, spec, containerRoot)
	containerName := prefix + uuid.NewString()[:12]
	backend, err := e.backendForSandbox(spec.Sandbox)
	if err != nil {
		return 0, nil, nil, "", ContainerBackend{}, SessionMountLayout{}, err
	}
	layout := podmanCommandLayout(spec, command, containerName, cmd, containerRoot)
	return timeout, ga, cmd, containerName, backend, layout, nil
}

func relocatePodmanCommandArgs(command []string, spec CommandBatchSpec, containerRoot string) []string {
	bundleRoot := strings.TrimSpace(spec.ContainerBundleRoot)
	if bundleRoot == "" {
		bundleRoot = path.Join(containerRoot, "bundle")
	}
	out := RelocateBundleCommandArgsWithRoot(command, spec.BundleDir, spec.HostWorkspaceDir, bundleRoot)
	targets := containerCommandTargetsForRoot(containerRoot)
	if strings.TrimSpace(spec.ContainerName) != "" {
		targets = ContainerCommandTargets{}
	}
	return RelocateContainerCommandArgsWithTargets(out, ContainerCommandDirs{
		ImportsDir:   spec.ImportsDir,
		ArtifactsDir: spec.ArtifactsDir,
	}, ContainerCommandTargets{
		ImportsRoot:   targets.ImportsRoot,
		ArtifactsRoot: targets.ArtifactsRoot,
	}, spec.HostWorkspaceDir)
}

func podmanCommandLayout(
	spec CommandBatchSpec,
	command CommandSpec,
	containerName string,
	cmd []string,
	containerRoot string,
) SessionMountLayout {
	layout := SessionMountLayout{
		Sandbox:           spec.Sandbox,
		HostOS:            spec.HostOS,
		ContainerName:     containerName,
		Detached:          false,
		ForAgentSession:   false,
		ContainerRoot:     containerRoot,
		WorkingDir:        command.WorkingDir,
		HostWorkspaceDir:  spec.HostWorkspaceDir,
		ReadOnlyWorkspace: false,
		WritablePaths:     nil,
		BundleDir:         spec.BundleDir,
		ImportsDir:        spec.ImportsDir,
		ArtifactsDir:      spec.ArtifactsDir,
		ReadOnlyArtifacts: true,
		// A command always runs against a fresh engine: a persistent Work image store supplied
		// by the caller must never influence the gate.
		NestingStorageVolume: "",
		NestingEnv:           spec.NestingEnv,
		AllocatedDevices:     spec.AllocatedDevices,
	}
	layout.Entrypoint = cmd[0]
	layout.Args = cmd[1:]
	return layout
}

func joinCommandCleanupErr(err, cleanupErr error, name string) error {
	if cleanupErr == nil {
		return err
	}
	cleanupErr = fmt.Errorf("clean up nested sidecar for command %q: %w", name, cleanupErr)
	if err == nil {
		return cleanupErr
	}
	return errors.Join(err, cleanupErr)
}

func capturePodmanCommandSnapshot(
	ctx context.Context,
	ga GitAdapter,
	spec CommandBatchSpec,
	command CommandSpec,
) (*workspaceSnapshot, error) {
	if !command.RequireCleanWorktree {
		return nil, nil
	}
	snap, err := captureWorkspaceSnapshotWithEphemeral(
		ctx, ga, spec.HostWorkspaceDir, spec.EphemeralWritablePaths,
		ReservedControlDirNamesForRoot(spec.ContainerRoot),
	)
	if err != nil {
		return nil, fmt.Errorf("snapshot pre-command workspace for %q: %w", command.Name, err)
	}
	return snap, nil
}

func (e *PodmanEngine) runPodmanCommand(
	ctx context.Context,
	backend ContainerBackend,
	runArgs []string,
	containerName string,
	timeout time.Duration,
) (stdout, stderr string, exitCode int, runErr error, timedOut bool) {
	gkCtx, cancel := context.WithTimeout(ctx, timeout)
	stdout, stderr, exitCode, runErr = e.cmdRunner().Run(gkCtx, backend.CLIBin, runArgs, nil)
	timedOut = errors.Is(gkCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()
	if timedOut || (runErr != nil && exitCode < 0) {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = e.RemoveContainer(cleanupCtx, containerName)
		cleanupCancel()
	}
	return stdout, stderr, exitCode, runErr, timedOut
}

func (e *PodmanEngine) finishPodmanCommand(
	ctx context.Context,
	spec CommandBatchSpec,
	command CommandSpec,
	ga GitAdapter,
	snap *workspaceSnapshot,
	cmd []string,
	stdout, stderr string,
	exitCode int,
	runErr error,
	timedOut bool,
) (*CommandFailure, error) {
	if ctx.Err() != nil {
		discardHostCommandSnapshot(context.Background(), snap, ga)
		return nil, ctx.Err()
	}
	if isNonExitCommandFailure(runErr, timedOut, exitCode) {
		discardHostCommandSnapshot(ctx, snap, ga)
		return nil, fmt.Errorf("run command %q: %w", command.Name, runErr)
	}
	dirtyFiles, err := reconcileHostCommandSnapshot(ctx, snap, ga)
	if err != nil {
		return nil, fmt.Errorf("verify/restore clean worktree after command %q: %w", command.Name, err)
	}
	return hostCommandOutcome(spec, command, cmd, stdout, stderr, exitCode, timedOut, dirtyFiles), nil
}

// execCommand executes one command inside the already-running shared node container, so the
// gate reuses the epoch toolchain cache instead of paying for a fresh container. Container
// nesting, when enabled, is inherited from the node container's sidecar.
//
// The workspace clean-tree policy is deliberately not enforced here. The epoch container has exactly
// one writable workspace mount that healthy toolchains fill with caches and build output, so the
// runner - not the engine - owns container-mode workspace hygiene: it anchors the pre-command
// worktree, restores it host-side after every command and reports the reverted paths as a warning.
// Enforcing RequireCleanWorktree here would consume a command rework budget for a node that only wrote
// its own workspace. Exit-code, timeout and execution failures stay fatal.
func (e *PodmanEngine) execCommand(ctx context.Context, spec CommandBatchSpec, containerName string, command CommandSpec) (failure *CommandFailure, err error) {
	if len(command.Command) == 0 || strings.TrimSpace(command.Command[0]) == "" {
		return nil, fmt.Errorf("command %q command must not be empty", command.Name)
	}
	timeout, err := time.ParseDuration(command.Timeout)
	if err != nil || timeout <= 0 {
		return nil, fmt.Errorf("command %q timeout %q must be a positive duration", command.Name, command.Timeout)
	}
	containerRoot, err := NormalizeContainerRoot(spec.ContainerRoot)
	if err != nil {
		return nil, err
	}
	cmd := relocatePodmanCommandArgs(command.Command, spec, containerRoot)

	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	result, execErr := e.Exec(commandCtx, containerName, command.WorkingDir, cmd, nil, nil)
	timedOut := errors.Is(commandCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if execErr != nil && !timedOut {
		return nil, fmt.Errorf("run command %q: %w", command.Name, execErr)
	}

	if timedOut || result.ExitCode != command.ExpectExitCode {
		return newCommandFailure(CommandFailure{
			CommandName: command.Name,
			Command:     slices.Clone(cmd),
			ExitCode:    result.ExitCode,
			Expected:    command.ExpectExitCode,
			TimedOut:    timedOut,
			Stdout:      result.Stdout,
			Stderr:      result.Stderr,
		}), nil
	}
	if commandGoTestMatchedZeroTests(command, result.Stdout, result.Stderr) {
		return newGoTestRunZeroMatchFailure(command, cmd, result.ExitCode, result.Stdout, result.Stderr, nil), nil
	}

	appendCommandResult(spec, command.Name, result.ExitCode, result.Stdout, result.Stderr)
	return nil, nil
}

type capturedEntry struct {
	exists     bool
	isRegular  bool
	mode       os.FileMode
	sha256Hex  string
	backupFile string
}

type workspaceSnapshot struct {
	workspaceDir   string
	backupDir      string
	ephemeralPaths []string
	controlDirs    []string
	entries        map[string]capturedEntry
}

func captureWorkspaceSnapshot(ctx context.Context, ga GitAdapter, workspaceDir string) (*workspaceSnapshot, error) {
	return captureWorkspaceSnapshotWithEphemeral(ctx, ga, workspaceDir, nil, nil)
}

func captureWorkspaceSnapshotWithEphemeral(
	ctx context.Context,
	ga GitAdapter,
	workspaceDir string,
	ephemeralGlobs []string,
	controlDirs []string,
) (*workspaceSnapshot, error) {
	if len(controlDirs) == 0 {
		controlDirs = ReservedControlDirNames(brand.Config{})
	}
	if len(ephemeralGlobs) > 0 {
		if err := ValidateEphemeralRootsWithControlDirs(workspaceDir, ephemeralGlobs, controlDirs); err != nil {
			return nil, err
		}
	}
	changed, err := ga.StatusPaths(ctx, workspaceDir)
	if err != nil {
		return nil, err
	}
	changed = FilterChangedPathsExcludingEphemeralWithControlDirs(changed, ephemeralGlobs, controlDirs)

	backupDir, err := os.MkdirTemp("", "nib-cmd-snap-*")
	if err != nil {
		return nil, fmt.Errorf("create command snapshot directory: %w", err)
	}

	snap := &workspaceSnapshot{
		workspaceDir:   workspaceDir,
		backupDir:      backupDir,
		ephemeralPaths: append([]string(nil), ephemeralGlobs...),
		controlDirs:    append([]string(nil), controlDirs...),
		entries:        make(map[string]capturedEntry),
	}

	root, err := os.OpenRoot(workspaceDir)
	if err != nil {
		snap.cleanup()
		return nil, fmt.Errorf("open workspace root %q: %w", workspaceDir, err)
	}
	defer func() { _ = root.Close() }()

	capturePath := func(rel string) error {
		cleanRel := normalizeSlashPath(rel)
		if cleanRel == "" || cleanRel == ".git" || strings.HasPrefix(cleanRel, ".git/") {
			return nil
		}
		if _, seen := snap.entries[cleanRel]; seen {
			return nil
		}

		info, lerr := root.Lstat(cleanRel)
		if lerr != nil {
			if errors.Is(lerr, fs.ErrNotExist) {
				snap.entries[cleanRel] = capturedEntry{exists: false}
				return nil
			}
			return fmt.Errorf("stat pre-command path %q: %w", cleanRel, lerr)
		}

		entry := capturedEntry{
			exists:    true,
			isRegular: info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular(),
			mode:      info.Mode().Perm(),
		}
		if entry.isRegular {
			digest, backupPath, copyErr := backupRootFile(root, cleanRel, backupDir)
			if copyErr != nil {
				return copyErr
			}
			entry.sha256Hex = digest
			entry.backupFile = backupPath
		}
		snap.entries[cleanRel] = entry
		return nil
	}

	for _, c := range changed {
		if err := capturePath(c.Path); err != nil {
			snap.cleanup()
			return nil, err
		}
		if c.OldPath != "" {
			if err := capturePath(c.OldPath); err != nil {
				snap.cleanup()
				return nil, err
			}
		}
	}
	return snap, nil
}

func (s *workspaceSnapshot) cleanup() {
	if s != nil && s.backupDir != "" {
		_ = os.RemoveAll(s.backupDir)
	}
}

func (s *workspaceSnapshot) reconcileAndRestore(ctx context.Context, ga GitAdapter) ([]string, error) {
	postChanged, err := ga.StatusPaths(ctx, s.workspaceDir)
	if err != nil {
		return nil, err
	}
	postChanged = FilterChangedPathsExcludingEphemeralWithControlDirs(postChanged, s.ephemeralPaths, s.controlDirs)

	root, err := os.OpenRoot(s.workspaceDir)
	if err != nil {
		return nil, fmt.Errorf("open workspace root %q: %w", s.workspaceDir, err)
	}
	defer func() { _ = root.Close() }()

	dirtySet, preRestore, err := captureChangedSnapshotPaths(root, s.entries)
	if err != nil {
		return nil, err
	}
	newDirty := captureNewDirtyPaths(postChanged, s.entries, dirtySet)

	if len(dirtySet) == 0 {
		return nil, nil
	}

	// Close root before invoking git CLI RevertPaths, then reopen if pre-existing entries need byte restore.
	_ = root.Close()

	if err := revertNewDirtyPaths(ctx, ga, s.workspaceDir, newDirty); err != nil {
		return nil, err
	}
	if err := restoreCapturedPaths(s.workspaceDir, preRestore, s.entries); err != nil {
		return nil, err
	}
	return sortedDirtyPaths(dirtySet), nil
}

func captureChangedSnapshotPaths(
	root *os.Root,
	entries map[string]capturedEntry,
) (map[string]struct{}, []string, error) {
	dirtySet := make(map[string]struct{})
	var preRestore []string
	// 1. Check all pre-existing dirty/untracked/deleted paths against post-command disk state.
	rels := make([]string, 0, len(entries))
	for rel := range entries {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	for _, rel := range rels {
		pre := entries[rel]
		changed, err := hasPathStateChanged(root, rel, pre)
		if err != nil {
			return nil, nil, err
		}
		if changed {
			dirtySet[rel] = struct{}{}
			preRestore = append(preRestore, rel)
		}
	}
	return dirtySet, preRestore, nil
}

func captureNewDirtyPaths(
	postChanged []corespec.ChangedPath,
	entries map[string]capturedEntry,
	dirtySet map[string]struct{},
) []string {
	var newDirty []string
	// 2. Check any newly dirty paths reported by git status that were not in the pre-snapshot.
	for _, c := range postChanged {
		for _, candidate := range []string{c.Path, c.OldPath} {
			rel := normalizeSlashPath(candidate)
			if rel == "" || rel == ".git" || strings.HasPrefix(rel, ".git/") {
				continue
			}
			if _, existed := entries[rel]; existed {
				continue
			}
			if _, seen := dirtySet[rel]; seen {
				continue
			}
			dirtySet[rel] = struct{}{}
			newDirty = append(newDirty, rel)
		}
	}
	return newDirty
}

func revertNewDirtyPaths(ctx context.Context, ga GitAdapter, workspaceDir string, newDirty []string) error {
	if len(newDirty) == 0 {
		return nil
	}
	sort.Strings(newDirty)
	return ga.RevertPaths(ctx, workspaceDir, newDirty)
}

func restoreCapturedPaths(workspaceDir string, preRestore []string, entries map[string]capturedEntry) error {
	if len(preRestore) == 0 {
		return nil
	}
	sort.Strings(preRestore)
	restoreRoot, err := os.OpenRoot(workspaceDir)
	if err != nil {
		return fmt.Errorf("reopen workspace root %q: %w", workspaceDir, err)
	}
	defer func() { _ = restoreRoot.Close() }()
	for _, rel := range preRestore {
		if err := restoreCapturedEntry(restoreRoot, rel, entries[rel]); err != nil {
			return err
		}
	}
	return nil
}

func sortedDirtyPaths(dirtySet map[string]struct{}) []string {
	dirty := make([]string, 0, len(dirtySet))
	for rel := range dirtySet {
		dirty = append(dirty, rel)
	}
	sort.Strings(dirty)
	return dirty
}

func hasPathStateChanged(root *os.Root, rel string, pre capturedEntry) (bool, error) {
	info, err := root.Lstat(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return pre.exists, nil
		}
		return false, fmt.Errorf("inspect post-command path %q: %w", rel, err)
	}
	if !pre.exists {
		return true, nil
	}
	isReg := info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
	if isReg != pre.isRegular {
		return true, nil
	}
	if !pre.isRegular {
		return false, nil
	}
	digest, err := sha256RootFile(root, rel)
	if err != nil {
		return false, err
	}
	return digest != pre.sha256Hex, nil
}

func restoreCapturedEntry(root *os.Root, rel string, pre capturedEntry) error {
	if !pre.exists {
		if err := removePathInRoot(root, rel); err != nil {
			return fmt.Errorf("remove command-recreated path %q: %w", rel, err)
		}
		pruneEmptyParentsInRoot(root, path.Dir(rel))
		return nil
	}
	if !pre.isRegular {
		return nil
	}

	if err := removePathInRoot(root, rel); err != nil {
		return fmt.Errorf("clear mutated path %q before restore: %w", rel, err)
	}
	if parent := path.Dir(rel); parent != "." && parent != "" {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return fmt.Errorf("recreate parent directory %q: %w", parent, err)
		}
	}

	src, err := os.Open(pre.backupFile)
	if err != nil {
		return fmt.Errorf("open snapshot backup for %q: %w", rel, err)
	}
	defer func() { _ = src.Close() }()

	mode := pre.mode
	if mode == 0 {
		mode = 0o644
	}
	dst, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("recreate pre-command file %q: %w", rel, err)
	}
	_, copyErr := io.Copy(dst, src)
	closeErr := dst.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return fmt.Errorf("restore pre-command file %q: %w", rel, err)
	}
	_ = root.Chmod(rel, mode)
	return nil
}

func backupRootFile(root *os.Root, rel, backupDir string) (string, string, error) {
	src, err := root.Open(rel)
	if err != nil {
		return "", "", fmt.Errorf("open pre-command file %q: %w", rel, err)
	}
	defer func() { _ = src.Close() }()

	dstFile, err := os.CreateTemp(backupDir, "entry-*")
	if err != nil {
		return "", "", fmt.Errorf("create snapshot backup file: %w", err)
	}
	backupPath := dstFile.Name()

	h := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(dstFile, h), src)
	closeErr := dstFile.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = os.Remove(backupPath)
		return "", "", fmt.Errorf("backup pre-command file %q: %w", rel, err)
	}
	return hex.EncodeToString(h.Sum(nil)), backupPath, nil
}

func sha256RootFile(root *os.Root, rel string) (string, error) {
	f, err := root.Open(rel)
	if err != nil {
		return "", fmt.Errorf("open post-command file %q: %w", rel, err)
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hash post-command file %q: %w", rel, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func removePathInRoot(root *os.Root, rel string) error {
	info, err := root.Lstat(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		if err := root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	dirFile, err := root.Open(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	names, readErr := dirFile.Readdirnames(-1)
	closeErr := dirFile.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return err
	}
	for _, name := range names {
		if err := removePathInRoot(root, path.Join(rel, name)); err != nil {
			return err
		}
	}
	if err := root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func pruneEmptyParentsInRoot(root *os.Root, dir string) {
	for dir != "." && dir != "" && dir != ".git" && !strings.HasPrefix(dir, ".git/") {
		if err := root.Remove(dir); err != nil {
			return
		}
		dir = path.Dir(dir)
	}
}

func normalizeSlashPath(raw string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/")
	if cleaned == "" {
		return ""
	}
	cleaned = path.Clean(cleaned)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

// RoleHarnessInput pairs a node role with the host directory of the verified harness plugin
// cache that role uses.
type RoleHarnessInput struct {
	Role    string
	HostDir string
}

// DeduplicateHarnessMounts normalizes each non-empty harness HostDir, deduplicates identical
// host directories in input order, and assigns read-only container mount slots
// /.sofa/harness/h0 .. /.sofa/harness/h(K-1). It returns the ordered bind mounts plus the
// per-role container directory map. Empty HostDir entries are skipped; a non-empty HostDir
// without a role name is an error.
func DeduplicateHarnessMounts(roles []RoleHarnessInput) ([]BindMount, map[string]string, error) {
	mounts := make([]BindMount, 0, len(roles))
	byRole := make(map[string]string, len(roles))
	slotByHost := make(map[string]string, len(roles))
	for _, role := range roles {
		hostDir := strings.TrimSpace(role.HostDir)
		if hostDir == "" {
			continue
		}
		roleName := strings.TrimSpace(role.Role)
		if roleName == "" {
			return nil, nil, fmt.Errorf("role harness input for %q is missing its role name", hostDir)
		}
		absHostDir, err := filepath.Abs(hostDir)
		if err != nil {
			return nil, nil, fmt.Errorf("resolve harness host directory %q: %w", hostDir, err)
		}
		cleaned := filepath.Clean(absHostDir)
		target, ok := slotByHost[cleaned]
		if !ok {
			target = fmt.Sprintf("%s/h%d", ContainerHarnessDir, len(mounts))
			slotByHost[cleaned] = target
			mounts = append(mounts, BindMount{Source: cleaned, Target: target, ReadOnly: true})
		}
		byRole[roleName] = target
	}
	return mounts, byRole, nil
}

// ManagedContainerLayout renders the SessionMountLayout of one long-lived managed container.
func ManagedContainerLayout(spec ManagedContainerSpec) (SessionMountLayout, error) {
	containerRoot, err := NormalizeContainerRoot(spec.ContainerRoot)
	if err != nil {
		return SessionMountLayout{}, err
	}
	homeDir, err := normalizeHomeDir(spec.HomeDir)
	if err != nil {
		return SessionMountLayout{}, err
	}
	hostOS := strings.TrimSpace(spec.HostOS)
	if hostOS == "" {
		hostOS = goruntime.GOOS
	}
	entrypoint := strings.TrimSpace(spec.Entrypoint)
	if entrypoint == "" {
		entrypoint = "/bin/sh"
	}
	extraPorts, err := normalizeExtraPluginPorts(spec.ExtraPluginPorts)
	if err != nil {
		return SessionMountLayout{}, err
	}
	roleMounts, err := normalizeManagedRoleMounts(spec.RoleMounts)
	if err != nil {
		return SessionMountLayout{}, err
	}
	layout := SessionMountLayout{
		Brand:                  spec.Brand,
		Sandbox:                spec.Sandbox,
		HostOS:                 hostOS,
		ContainerName:          spec.ContainerName,
		Detached:               true,
		SharedNodeContainer:    true,
		Entrypoint:             entrypoint,
		WorkingDir:             spec.WorkingDir,
		Args:                   []string{"-c", NodeContainerBlockingScript},
		NestingEnv:             spec.NestingEnv,
		HostWorkspaceDir:       spec.HostWorkspaceDir,
		ReadOnlyWorkspace:      spec.ReadOnlyWorkspace,
		WritablePaths:          spec.WritablePaths,
		EphemeralWritablePaths: spec.EphemeralWritablePaths,
		ContainerRoot:          containerRoot,
		HomeDir:                homeDir,
		NestingStorageVolume:   spec.NestingStorageVolume,
		LLMProxySocketPath:     spec.LLMProxySocketPath,
		LLMProxyToken:          spec.LLMProxyToken,
		LLMProxyUpstreamHost:   spec.LLMProxyUpstreamHost,
		RoleMounts:             roleMounts,
		ExtraSymlinks:          spec.ExtraSymlinks,
		AllocatedDevices:       spec.AllocatedDevices,
	}
	if err := applyManagedSystemMounts(&layout, spec.SystemMounts, spec.DualRootLayout, spec.ExtraSymlinks, strings.TrimSpace(spec.ContainerRoot) == ""); err != nil {
		return SessionMountLayout{}, err
	}
	publishPort, err := validateManagedPluginChannel(spec, hostOS)
	if err != nil {
		return SessionMountLayout{}, err
	}
	layout.PublishPluginPort = publishPort
	layout.ForAgentSession = publishPort
	if publishPort {
		layout.ExtraPluginPorts = extraPorts
	} else if !layout.isDualRoot() && strings.TrimSpace(spec.PluginSocketDir) != "" {
		layout.PluginSocketDir = spec.PluginSocketDir
	}
	env, err := renderManagedContainerEnv(spec.Env)
	if err != nil {
		return SessionMountLayout{}, err
	}
	layout.Env = env
	return layout, nil
}

// StartManagedContainer starts one long-lived managed container. With container nesting enabled
// it first starts the (at most one) sidecar that owns the shared network namespace and the
// published plugin port.
func (e *PodmanEngine) StartManagedContainer(ctx context.Context, spec ManagedContainerSpec) (handle ManagedContainerHandle, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name, layout, backend, err := e.prepareManagedContainer(spec)
	if err != nil {
		return ManagedContainerHandle{}, err
	}
	unlockPort := lockNerdctlNodeStart(layout, backend)
	defer unlockPort()

	runArgs, cleanup, err := e.prepareNestingRunArgs(ctx, layout)
	if err != nil {
		return ManagedContainerHandle{}, fmt.Errorf("prepare managed container %q: %w", name, err)
	}
	// started records that `run` created the main container; committed records that the caller owns
	// it. A started-but-uncommitted container must be rolled back through the container engine,
	// because cleanup() only owns the nesting sidecar and its temporary volumes and is a no-op when
	// nesting is disabled.
	started := false
	committed := false
	defer func() {
		// Release the nerdctl port allocation lock before any rollback teardown.
		unlockPort()
		if committed {
			return
		}
		err = joinManagedContainerRollbackErr(err, e.rollbackManagedContainer(name, started, cleanup))
	}()

	if err := e.runManagedContainer(ctx, name, backend, runArgs); err != nil {
		return ManagedContainerHandle{}, err
	}
	started = true
	handle, err = e.populateManagedContainerHandle(ctx, name, layout)
	if err != nil {
		return ManagedContainerHandle{}, err
	}
	committed = true
	return handle, nil
}

func (e *PodmanEngine) prepareManagedContainer(spec ManagedContainerSpec) (string, SessionMountLayout, ContainerBackend, error) {
	name := strings.TrimSpace(spec.ContainerName)
	if name == "" {
		return "", SessionMountLayout{}, ContainerBackend{}, errors.New("managed container name is required")
	}
	if err := spec.Sandbox.Validate(); err != nil {
		return "", SessionMountLayout{}, ContainerBackend{}, err
	}
	layout, err := ManagedContainerLayout(spec)
	if err != nil {
		return "", SessionMountLayout{}, ContainerBackend{}, err
	}
	layout = e.resolveLayoutBrand(layout)

	backend, backendErr := e.backendForSandbox(spec.Sandbox)
	if backendErr != nil {
		return "", SessionMountLayout{}, ContainerBackend{}, backendErr
	}
	return name, layout, backend, nil
}

func lockNerdctlNodeStart(layout SessionMountLayout, backend ContainerBackend) func() {
	// Serialize nerdctl port-publishing starts until `Port()` confirms the host binding so two
	// concurrent nerdctl/katacontainer invocations never race on the same ephemeral port.
	if !layout.PublishPluginPort || backend.CLIBin != "nerdctl" {
		return func() {}
	}
	nerdctlPortAllocMu.Lock()
	var once sync.Once
	return func() { once.Do(nerdctlPortAllocMu.Unlock) }
}

func (e *PodmanEngine) runManagedContainer(
	ctx context.Context,
	name string,
	backend ContainerBackend,
	runArgs []string,
) error {
	if _, stderr, _, runErr := e.cmdRunner().Run(ctx, backend.CLIBin, runArgs, nil); runErr != nil {
		e.forgetContainer(name)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("start managed container %q: %w (%s)", name, runErr, strings.TrimSpace(stderr))
	}
	return nil
}

func (e *PodmanEngine) populateManagedContainerHandle(
	ctx context.Context,
	name string,
	layout SessionMountLayout,
) (ManagedContainerHandle, error) {
	handle := ManagedContainerHandle{ContainerName: name}
	if res, ok := e.lookupSidecar(name); ok {
		handle.SidecarContainerName = res.sidecarName
	}
	if !layout.PublishPluginPort {
		return handle, nil
	}
	addr, err := e.Port(ctx, name, ContainerPluginPort)
	if err != nil {
		return ManagedContainerHandle{}, err
	}
	_, port, err := NormalizePublishedLoopbackAddr(addr)
	if err != nil {
		return ManagedContainerHandle{}, err
	}
	if err := e.claimPluginPort(name, port); err != nil {
		return ManagedContainerHandle{}, err
	}
	handle.HostPluginPort = port
	extraPorts, err := e.managedContainerExtraPorts(ctx, name, layout.ExtraPluginPorts)
	if err != nil {
		return ManagedContainerHandle{}, err
	}
	handle.ExtraHostPluginPorts = extraPorts
	return handle, nil
}

func (e *PodmanEngine) managedContainerExtraPorts(
	ctx context.Context,
	name string,
	containerPorts []int,
) (map[int]int, error) {
	if len(containerPorts) == 0 {
		return nil, nil
	}
	extraPorts := make(map[int]int, len(containerPorts))
	for _, containerPort := range containerPorts {
		extraAddr, err := e.Port(ctx, name, containerPort)
		if err != nil {
			return nil, err
		}
		hostPort, err := parseHostPort(extraAddr)
		if err != nil {
			return nil, err
		}
		extraPorts[containerPort] = hostPort
	}
	return extraPorts, nil
}

func (e *PodmanEngine) rollbackManagedContainer(name string, started bool, cleanup func() error) error {
	var err error
	if started {
		cleanupCtx, cancel := e.cleanupContext()
		err = e.StopManagedContainer(cleanupCtx, name)
		cancel()
	} else {
		err = cleanup()
	}
	if err != nil {
		return fmt.Errorf("roll back managed container %q: %w", name, err)
	}
	return nil
}

func joinManagedContainerRollbackErr(err, rollbackErr error) error {
	if rollbackErr == nil {
		return err
	}
	if err == nil {
		return rollbackErr
	}
	return errors.Join(err, rollbackErr)
}

// StopManagedContainer removes the managed container together with its nesting sidecar and
// temporary volumes. Stopping an absent *named* container is not an error, so teardown is safe to
// retry; a blank target is rejected because it can only be a caller bug.
func (e *PodmanEngine) StopManagedContainer(ctx context.Context, containerName string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	name := strings.TrimSpace(containerName)
	if name == "" {
		return errors.New("managed container name is required to stop")
	}
	return e.RemoveContainer(ctx, name)
}

// nodeReapScript renders the POSIX sh reaper: it SIGKILLs every process under procRoot except
// PID 1 and the reaper itself (own PID plus its ancestor chain). The comm field of
// /proc/<pid>/stat is parenthesized and may itself contain spaces or parentheses, so parsing
// anchors on the last ") " prefix.
func nodeReapScript(procRoot, killCmd string) string {
	return strings.Join([]string{
		"proc_root=" + shellQuote(procRoot),
		"self=$$",
		"ancestors=\" $self \"",
		"pid=$self",
		"while :; do",
		"  stat_path=\"$proc_root/$pid/stat\"",
		"  [ -r \"$stat_path\" ] || break",
		"  IFS= read -r line < \"$stat_path\" || break",
		"  rest=${line##*) }",
		"  set -- $rest",
		"  [ $# -ge 2 ] || break",
		"  pid=$2",
		"  case \" $ancestors \" in *\" $pid \"*) break;; esac",
		"  ancestors=\"$ancestors $pid\"",
		"  [ \"$pid\" = \"1\" ] && break",
		"  [ \"$pid\" = \"0\" ] && break",
		"done",
		"for stat_path in \"$proc_root\"/[0-9]*/stat; do",
		"  [ -r \"$stat_path\" ] || continue",
		"  victim=${stat_path%/stat}",
		"  victim=${victim##*/}",
		"  [ \"$victim\" = \"1\" ] && continue",
		"  case \" $ancestors \" in *\" $victim \"*) continue;; esac",
		"  " + killCmd + " -9 \"$victim\" >/dev/null 2>&1 || true",
		"done",
		"exit 0",
	}, "\n")
}

// shellQuote wraps a value in single quotes so it can be embedded in a POSIX sh script.
func shellQuote(raw string) string {
	return "'" + strings.ReplaceAll(raw, "'", `'\''`) + "'"
}

// ReapProcesses SIGKILLs every orphan/daemon process left behind by a finished round inside the
// shared node container, so a stray background process can never keep the plugin port or the
// workspace busy for the next round. PID 1 and the reaper's own ancestor chain are never touched.
func (e *PodmanEngine) ReapProcesses(ctx context.Context, containerName string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	name := strings.TrimSpace(containerName)
	if name == "" {
		return errors.New("container name is required to reap processes")
	}
	script := nodeReapScript("/proc", "kill")
	_, stderr, _, runErr := e.cmdRunner().Run(ctx, e.containerBin(name), []string{"exec", name, "/bin/sh", "-c", script}, nil)
	if runErr == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return fmt.Errorf("reap processes in container %q: %w (%s)", name, runErr, strings.TrimSpace(stderr))
}
