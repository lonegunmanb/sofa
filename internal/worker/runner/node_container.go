package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	nibsandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
)

// Node container lifecycle seams. They are package variables so Tier-1 tests can observe the
// start/stop/reap call counts without a container runtime; production code always routes through
// the injected Engine.
var (
	startNodeContainerFn = func(ctx context.Context, engine sandboxruntime.Engine, spec sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
		return engine.StartManagedContainer(ctx, spec)
	}
	stopNodeContainerFn = func(ctx context.Context, engine sandboxruntime.Engine, containerName string) error {
		return engine.StopManagedContainer(ctx, containerName)
	}
	reapNodeProcessesFn = func(ctx context.Context, engine sandboxruntime.Engine, containerName string) error {
		return engine.ReapProcesses(ctx, containerName)
	}
	// prepareNodeHarnessDir resolves the host plugin directory of one harness role. Tests substitute
	// it because the real installer requires an installed (or downloadable) plugin bundle.
	prepareNodeHarnessDir = func(ctx context.Context, cfg harnessspec.HarnessConfig, platform harnessinstaller.Platform, opts harnessinstaller.ResolveOptions) (string, error) {
		prepared, err := prepareHarnessPlugin(ctx, harnessinstaller.NewInstaller(), cfg, platform, opts)
		if err != nil {
			return "", fmt.Errorf("prepare harness %q: %w", cfg.Name, err)
		}
		return prepared.HostDir, nil
	}
)

// nodeContainerStartParams collects everything the single per-epoch node container needs to mount
// both role trees. It is built once in Run, after the epoch workspace, imports and artifacts exist.
type nodeContainerStartParams struct {
	Req              NodeExecutionRequest
	Sandbox          sandboxspec.SandboxConfig
	Platform         harnessinstaller.Platform
	HostOS           string
	HostWorkspaceDir string
	WritablePaths    []string
	BundleDir        string
	ImportsDir       string
	ArtifactsDir     string
	WorkToolsDir     string
	QCToolsDir       string
	SkillsRootDir    string
	WorkStoreDir     string
	QCStoreDir       string
	WorkToolIPCDir   string
	QCToolIPCDir     string
	QCReprosDir      string
	// PluginSocketDir is the epoch-owned host directory bind-mounted at /.sofa/plugin.
	PluginSocketDir string
	// PluginSocketDialDir is the short host pathname the go-plugin client dials. It resolves to
	// PluginSocketDir but stays inside the Linux unix-socket pathname limit.
	PluginSocketDialDir string
	// PreviousEpochDir is the host root bind-mounted read-only at /.sofa/prev_epoch. Empty keeps the
	// container argv unchanged.
	PreviousEpochDir string
	WorkHarness      harnessspec.HarnessConfig
	// QCHarness is only prepared when a read-only QC session actually runs; otherwise the Work
	// harness tree is mounted for both roles.
	QCHarness *harnessspec.HarnessConfig
	// NestingStorageVolume is the caller-owned work image store handed to the nesting sidecar.
	NestingStorageVolume string
	// NestingEnv carries the dispatch-resolved container_nesting env_refs values for the
	// nesting sidecar only.
	NestingEnv map[string]string
	// Expert1Harness and Expert2Harness configure the optional duo_review arbitration reviewers.
	// They are nil unless the node runs an `arbitrator "duo_review"` block, and every Expert*Dir
	// below is only mounted when it is non-empty.
	Expert1Harness    *harnessspec.HarnessConfig
	Expert1SkillsDir  string
	Expert1ToolsDir   string
	Expert1StoreDir   string
	Expert1ToolIPCDir string
	Expert2Harness    *harnessspec.HarnessConfig
	Expert2SkillsDir  string
	Expert2ToolsDir   string
	Expert2StoreDir   string
	Expert2ToolIPCDir string
	// SofaRORootDir and SofaRWRootDir enable the dual security-domain root mount model when
	// both are non-empty. They are the host roots of <execRoot>/sofa-ro and <execRoot>/sofa-rw.
	SofaRORootDir string
	SofaRWRootDir string
}

// PluginPortForRole reports the container-side plugin listener of one harness role and the host
// port published for it. ok is false when the role has no published host port, which is normal for
// a Linux unix-socket container and fatal for a TCP-only host.
func (t *NodeContainerTarget) PluginPortForRole(role string) (containerPort int, hostPort int, ok bool) {
	if t == nil {
		return 0, 0, false
	}
	switch role {
	case NodeExpert1Role:
		containerPort = ContainerExpert1PluginPort
		hostPort = t.ExtraHostPluginPorts[containerPort]
	case NodeExpert2Role:
		containerPort = ContainerExpert2PluginPort
		hostPort = t.ExtraHostPluginPorts[containerPort]
	case NodeWorkRole, NodeQCRole:
		containerPort = sandboxruntime.ContainerPluginPort
		hostPort = t.HostPluginPort
	default:
		return 0, 0, false
	}
	return containerPort, hostPort, hostPort > 0
}

// nodeContainerTimeout bounds the container start so a wedged runtime cannot hang the node.
const nodeContainerTimeout = 10 * time.Minute

// nodeContainerTeardownTimeout bounds teardown, which must run even after cancellation.
const nodeContainerTeardownTimeout = 2 * time.Minute

// nodeReapTimeout bounds one orphan-process reap.
const nodeReapTimeout = 30 * time.Second

// startNodeContainerForEpoch starts the single long-lived container of this (node, epoch)
// execution and returns the target every later session appends to its launch request.
func (r *WorkerRunner) startNodeContainerForEpoch(ctx context.Context, p nodeContainerStartParams) (*NodeContainerTarget, error) {
	workHarnessDir, qcHarnessDir, err := prepareNodeHarnessDirs(ctx, p)
	if err != nil {
		return nil, err
	}
	// An isolated kernel (Kata MicroVM, gVisor Sentry) cannot forward a host AF_UNIX connect()
	// across its kernel boundary, so it publishes the loopback plugin port even on Linux.
	publishPluginPort := sandboxruntime.RequiresTCPPluginTransport(p.HostOS, p.Sandbox.Runtime)
	pluginSocketDir := ""
	if !publishPluginPort {
		pluginSocketDir = p.PluginSocketDir
	}
	backend, err := sandboxruntime.ResolveSandboxBackend(p.Sandbox, "")
	if err != nil {
		return nil, err
	}

	expert1HarnessDir, err := r.prepareExpertNodeRole(ctx, p, p.Expert1Harness, NodeExpert1Role,
		p.Expert1SkillsDir, p.Expert1ToolsDir, p.Expert1StoreDir, p.Expert1ToolIPCDir)
	if err != nil {
		return nil, err
	}
	expert2HarnessDir, err := r.prepareExpertNodeRole(ctx, p, p.Expert2Harness, NodeExpert2Role,
		p.Expert2SkillsDir, p.Expert2ToolsDir, p.Expert2StoreDir, p.Expert2ToolIPCDir)
	if err != nil {
		return nil, err
	}

	harnessMounts, harnessMountByRole, err := sandboxruntime.DeduplicateHarnessMounts([]sandboxruntime.RoleHarnessInput{
		{Role: NodeWorkRole, HostDir: workHarnessDir},
		{Role: NodeQCRole, HostDir: qcHarnessDir},
		{Role: NodeExpert1Role, HostDir: expert1HarnessDir},
		{Role: NodeExpert2Role, HostDir: expert2HarnessDir},
	})
	if err != nil {
		return nil, fmt.Errorf("worker runner: deduplicate harness mounts: %w", err)
	}
	engine := r.sandboxEngine()
	if err := validateNodeContainerMountBudget(p, engine, len(harnessMounts)); err != nil {
		return nil, err
	}

	spec := newNodeContainerSpec(p, workHarnessDir, qcHarnessDir, pluginSocketDir, publishPluginPort, expert1HarnessDir, expert2HarnessDir)
	applyLLMProxyToNodeContainer(&spec, nodeContainerProxyInfo(engine))
	descriptors, err := sandboxruntime.ManagedContainerMountDescriptors(spec, nodeContainerTLSRoot(engine))
	if err != nil {
		return nil, fmt.Errorf("worker runner: resolve shared node container mounts: %w", err)
	}
	if err := nibsandboxspec.ValidateRenderedNerdctlMountBudgetForDriver(p.Sandbox.Runtime, p.Sandbox.Driver, descriptors); err != nil {
		return nil, fmt.Errorf("worker runner: writable_paths exceed the shared node container mount budget: %w", err)
	}
	startCtx, cancel := context.WithTimeout(ctx, nodeContainerTimeout)
	defer cancel()
	handle, err := startNodeContainerFn(startCtx, engine, spec)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("worker runner: start shared node container: %w", err)
	}
	target := &NodeContainerTarget{
		ContainerName:   handle.ContainerName,
		HostOS:          p.HostOS,
		RuntimeBin:      backend.CLIBin,
		PluginSocketDir: nodeContainerDialSocketDir(p, publishPluginPort, pluginSocketDir),
		HostPluginPort:  handle.HostPluginPort,
		UseTCPPlugin:    publishPluginPort,

		ExtraHostPluginPorts: handle.ExtraHostPluginPorts,
	}
	if strings.TrimSpace(p.SofaRORootDir) != "" && strings.TrimSpace(p.SofaRWRootDir) != "" {
		target.HarnessMountByRole = harnessMountByRole
		target.ContainerPluginDir = sandboxruntime.ContainerRWPluginDir
		target.DualRoot = true
	} else {
		target.ContainerPluginDir = sandboxruntime.ContainerPluginDirForRoot("/.sofa")
	}
	return target, nil
}

func validateNodeContainerMountBudget(p nodeContainerStartParams, engine sandboxruntime.Engine, harnessMountCount int) error {
	if strings.TrimSpace(p.SofaRORootDir) != "" && strings.TrimSpace(p.SofaRWRootDir) != "" {
		budgetOpts := sandboxspec.DualRootMountBudgetOptions{
			DistinctHarnesses:   harnessMountCount,
			HasContainerNesting: p.Sandbox.ContainerNesting != nil,
			HasLLMProxy:         nodeContainerProxyInfo(engine) != nil,
		}
		if err := sandboxspec.ValidateDualRootNerdctlMountBudgetForDriver(p.Sandbox.Runtime, p.Sandbox.Driver, p.Sandbox.Mounts, p.WritablePaths, 0, budgetOpts); err != nil {
			return fmt.Errorf("worker runner: writable_paths exceed the shared node container mount budget: %w", err)
		}
		return nil
	}
	if err := nibsandboxspec.ValidateNerdctlMountBudgetForDriver(p.Sandbox.Runtime, p.Sandbox.Driver, p.Sandbox.Mounts, p.WritablePaths, 0, sofaNodeContainerMountOptions(p.QCReprosDir)); err != nil {
		return fmt.Errorf("worker runner: writable_paths exceed the shared node container mount budget: %w", err)
	}
	return nil
}

func nodeContainerProxyInfo(engine sandboxruntime.Engine) *llmProxyInfo {
	proxyEngine, ok := engine.(*llmProxySandboxEngine)
	if !ok {
		return nil
	}
	return proxyEngine.proxy
}

func nodeContainerTLSRoot(engine sandboxruntime.Engine) string {
	if proxyEngine, ok := engine.(*llmProxySandboxEngine); ok {
		engine = proxyEngine.Engine
	}
	if provider, ok := engine.(interface{ TLSTempRoot() string }); ok {
		return provider.TLSTempRoot()
	}
	return ""
}

func prepareNodeHarnessDirs(ctx context.Context, p nodeContainerStartParams) (string, string, error) {
	workHarnessDir, err := prepareNodeHarnessDir(ctx, p.WorkHarness, p.Platform, p.Req.PluginResolveOpts)
	if err != nil {
		return "", "", err
	}
	qcHarnessDir := workHarnessDir
	if p.QCHarness != nil {
		qcHarnessDir, err = prepareNodeHarnessDir(ctx, *p.QCHarness, p.Platform, p.Req.PluginResolveOpts)
		if err != nil {
			return "", "", err
		}
	}
	return workHarnessDir, qcHarnessDir, nil
}

func nodeContainerDialSocketDir(p nodeContainerStartParams, publishPluginPort bool, pluginSocketDir string) string {
	if publishPluginPort {
		return ""
	}
	dialSocketDir := pluginSocketDir
	if p.HostOS == "linux" {
		dialSocketDir = p.PluginSocketDialDir
		if strings.TrimSpace(dialSocketDir) == "" {
			dialSocketDir = pluginSocketDir
		}
	}
	return dialSocketDir
}

func newNodeContainerSpec(
	p nodeContainerStartParams,
	workHarnessDir, qcHarnessDir, pluginSocketDir string,
	publishPluginPort bool,
	expert1HarnessDir, expert2HarnessDir string,
) sandboxruntime.ManagedContainerSpec {
	sofaSpec := SofaNodeContainerSpec{
		Sandbox:              p.Sandbox,
		HostOS:               p.HostOS,
		ContainerName:        "sofa-node-" + uuid.NewString()[:12],
		HostWorkspaceDir:     p.HostWorkspaceDir,
		WritablePaths:        p.WritablePaths,
		BundleDir:            p.BundleDir,
		ImportsDir:           p.ImportsDir,
		ArtifactsDir:         p.ArtifactsDir,
		WorkToolsDir:         p.WorkToolsDir,
		QCToolsDir:           p.QCToolsDir,
		WorkSkillsDir:        dirJoin(p.SkillsRootDir, NodeWorkRole),
		QCSkillsDir:          dirJoin(p.SkillsRootDir, NodeQCRole),
		WorkSessionStoreDir:  p.WorkStoreDir,
		QCSessionStoreDir:    p.QCStoreDir,
		WorkToolIPCDir:       p.WorkToolIPCDir,
		QCToolIPCDir:         p.QCToolIPCDir,
		QCReprosDir:          p.QCReprosDir,
		WorkHarnessDir:       workHarnessDir,
		QCHarnessDir:         qcHarnessDir,
		PluginSocketDir:      pluginSocketDir,
		PreviousEpochDir:     p.PreviousEpochDir,
		PublishPluginPort:    publishPluginPort,
		NestingStorageVolume: p.NestingStorageVolume,
		NestingEnv:           p.NestingEnv,
		AllocatedDevices:     p.Req.AllocatedDevices,

		Expert1HarnessDir:      expert1HarnessDir,
		Expert1SkillsDir:       p.Expert1SkillsDir,
		Expert1ToolsDir:        p.Expert1ToolsDir,
		Expert1SessionStoreDir: p.Expert1StoreDir,
		Expert1ToolIPCDir:      p.Expert1ToolIPCDir,
		Expert2HarnessDir:      expert2HarnessDir,
		Expert2SkillsDir:       p.Expert2SkillsDir,
		Expert2ToolsDir:        p.Expert2ToolsDir,
		Expert2SessionStoreDir: p.Expert2StoreDir,
		Expert2ToolIPCDir:      p.Expert2ToolIPCDir,
		SofaRORootDir:          p.SofaRORootDir,
		SofaRWRootDir:          p.SofaRWRootDir,
	}
	if publishPluginPort && (p.Expert1Harness != nil || p.Expert2Harness != nil) {
		// The experts run concurrently with work/qc, so each needs its own loopback port.
		sofaSpec.ExtraPluginPorts = []int{
			ContainerExpert1PluginPort,
			ContainerExpert2PluginPort,
		}
	}
	return BuildManagedContainerSpec(sofaSpec)
}

// prepareExpertNodeRole prepares the optional harness of one duo_review expert and makes sure its
// role trees exist, because a read-only bind mount cannot be created by the container runtime. The
// tool-ipc root is widened to 0711 so a non-root container user can traverse it without being able
// to enumerate the other roles' results.
func (r *WorkerRunner) prepareExpertNodeRole(ctx context.Context, p nodeContainerStartParams, cfg *harnessspec.HarnessConfig, role string, skillsDir, toolsDir, storeDir, toolIPCDir string) (string, error) {
	if cfg == nil {
		return "", nil
	}
	harnessDir, err := prepareNodeHarnessDir(ctx, *cfg, p.Platform, p.Req.PluginResolveOpts)
	if err != nil {
		return "", err
	}
	for _, dir := range []string{skillsDir, toolsDir, storeDir, toolIPCDir} {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return "", fmt.Errorf("worker runner: create %s role dir %q: %w", role, dir, mkErr)
		}
	}
	if strings.TrimSpace(toolIPCDir) != "" {
		if chmodErr := os.Chmod(toolIPCDir, 0o711); chmodErr != nil { //nolint:gosec // G302: 0711 tool-ipc root lets non-root container users traverse without listing
			return "", fmt.Errorf("worker runner: prepare %s tool ipc dir %q: %w", role, toolIPCDir, chmodErr)
		}
	}
	return harnessDir, nil
}

// shortNodePluginSocketDir returns a short, private host pathname that resolves to the epoch-owned
// plugin socket directory. Linux caps a unix socket pathname at 108 bytes including the NUL, while
// the epoch directory is derived from TempRoot, the run id and the node segment, so dialing the
// epoch path directly can overflow that limit long before the socket file name is appended. The
// container keeps the epoch-owned mount (its `/.sofa/plugin/...` form is always short) and only the
// host dial path is shortened.
func shortNodePluginSocketDir(mountDir string) (string, error) {
	sum := sha256.Sum256([]byte(mountDir))
	name := "sofa-pl-" + hex.EncodeToString(sum[:])[:16]
	// A go-plugin unix socket file name is a short `plugin<digits>`; 64 bytes leaves ample room in
	// the 108-byte pathname budget.
	bases := []string{filepath.Clean(os.TempDir())}
	if bases[0] != "/tmp" {
		bases = append(bases, "/tmp")
	}
	for _, base := range bases {
		alias := filepath.Join(base, name)
		if len(alias) > 64 {
			continue
		}
		if err := os.Remove(alias); err != nil && !os.IsNotExist(err) {
			continue
		}
		if err := os.Symlink(mountDir, alias); err != nil {
			continue
		}
		return alias, nil
	}
	return "", fmt.Errorf("worker runner: no short plugin socket path available for %q", mountDir)
}

// stopNodeContainerForEpoch tears the node container down under its own timeout so a cancelled or
// paused node can never leak a running container. It is registered with defer immediately after a
// successful start.
func (r *WorkerRunner) stopNodeContainerForEpoch(target *NodeContainerTarget) error {
	if target == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), nodeContainerTeardownTimeout)
	defer cancel()
	err := stopNodeContainerFn(ctx, r.sandboxEngine(), target.ContainerName)
	if err == nil || isNodeContainerAbsent(err) {
		return nil
	}
	return fmt.Errorf("worker runner: stop shared node container %q: %w", target.ContainerName, err)
}

// isNodeContainerAbsent reports whether a stop failure is just an already-removed container, which
// keeps teardown idempotent across runtimes that report it as an error.
func isNodeContainerAbsent(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such container") || strings.Contains(msg, "not found")
}

// reapNodeContainerProcesses kills processes a closed session left behind inside the shared node
// container. Reap failures are session warnings: the container is destroyed at the end of the
// epoch, so a failed reap delays cleanup instead of invalidating the node.
func (r *WorkerRunner) reapNodeContainerProcesses(req NodeExecutionRequest) {
	target := req.NodeContainer
	if target == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), nodeReapTimeout)
	defer cancel()
	if err := reapNodeProcessesFn(ctx, r.sandboxEngine(), target.ContainerName); err != nil {
		emitNodeContainerWarning(req, fmt.Errorf("worker runner: reap node container %q: %w", target.ContainerName, err))
	}
}

// emitNodeContainerWarning surfaces a non-fatal node container lifecycle problem on the run event
// stream. The runner has no logger, so events are the only observability surface.
func emitNodeContainerWarning(req NodeExecutionRequest, err error) {
	if err == nil || req.OnEvent == nil {
		return
	}
	req.OnEvent(harnessruntime.Event{
		TimestampUnixNano: time.Now().UnixNano(),
		Kind:              harnessruntime.EventSessionWarning,
		ErrorMessage:      err.Error(),
	})
}

// dirJoin joins path segments, tolerating an empty base so callers never produce "/role".
func dirJoin(base string, parts ...string) string {
	joined := strings.TrimSpace(base)
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if joined == "" {
			joined = part
			continue
		}
		joined = strings.TrimRight(joined, "/") + "/" + strings.TrimLeft(part, "/")
	}
	return joined
}

// nodeQCHarnessForContainer resolves the harness tree the shared node container must mount for the
// QC role. Because the container is started once per epoch, an overridden QC harness has to be
// mounted up front; a QC phase without criteria never launches a QC session, so it reuses the Work
// tree and keeps the install/decode work at zero.
func nodeQCHarnessForContainer(req NodeExecutionRequest, qcCriteria map[string]string) (*harnessspec.HarnessConfig, error) {
	if req.Worker.QC == nil || len(qcCriteria) == 0 {
		return nil, nil
	}
	effective := workerspec.EffectiveQCSettings(req.Worker)
	if !effective.HarnessOverridden {
		return nil, nil
	}
	cfg, err := lookupHarness(req.Harnesses, req.Worker.QC.Harness, "qc harness")
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}

// nodeContainerName returns the shared container name, tolerating the absent target of host-runtime
// nodes so callers never have to branch.
func nodeContainerName(target *NodeContainerTarget) string {
	if target == nil {
		return ""
	}
	return target.ContainerName
}
