package worker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/lonegunmanb/sofa/nib/llmproxy"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const (
	sandboxCloseTimeout = 30 * time.Second
	sandboxDindTarget   = "/.nib/engine-tls"
	sandboxDindCertDir  = "/.nib/engine-tls"
)

type containerState uint8

const (
	containerCreated containerState = iota
	containerStarting
	containerStarted
)

type taskSandboxManager struct {
	engine      sandboxruntime.GenericSandboxEngine
	nsPolicy    ResolvedNamespacePolicy
	namedMounts map[string]NamedHostMountSpec
	scratchRoot string
	scratchDir  string
	secrets     *secrets.ResolvedSecrets
	proxy       *llmproxy.Attempt
	act         *activeTask

	ctx    context.Context
	cancel context.CancelFunc

	mu         sync.Mutex
	closed     bool
	inflight   int
	snapshot   *sandboxSnapshotCleanup
	inflightWG sync.WaitGroup
	sandboxes  map[string]*taskSandbox
	containers map[string]*taskContainer
	seq        uint64
	usedCLIBin string
	usedImage  string

	teardownMu     sync.Mutex
	cleanupMu      sync.Mutex
	scratchCleaned bool
	scratchErr     error

	execWG sync.WaitGroup
}

type sandboxSnapshotCleanup struct {
	once    sync.Once
	done    chan struct{}
	started bool
	count   int
	err     error
}

type nestedSandboxDraft struct {
	id          string
	req         executor.SandboxCreateRequest
	backend     sandboxruntime.ContainerBackend
	networkName string
	tlsSubpath  string
	exportDir   string
	scratchDir  string
	milliCPU    int64
	memoryBytes uint64
	devices     []model.AllocatedDevice
}

type taskSandbox struct {
	id               string
	runtime          string
	backend          sandboxruntime.ContainerBackend
	networkName      string
	createdNetwork   bool
	dockerNesting    bool
	dockerHost       string
	dockerTLSSubpath string
	clientExportDir  string
	dind             *sandboxruntime.GenericDinDHandle
	scratchDir       string
	allocatedDevices []model.AllocatedDevice
	milliCPU         int64
	memoryBytes      uint64
	labels           map[string]string
	destroyed        bool
	teardownSem      chan struct{}
}

type taskContainer struct {
	id               string
	name             string
	containerName    string
	sandboxID        string
	roleName         string
	image            string
	command          []string
	args             []string
	workingDir       string
	env              map[string]string
	mounts           []sandboxruntime.BindMount
	exposePorts      []uint32
	useLLMProxy      bool
	state            containerState
	forwardedPorts   map[uint32]uint32
	containerIP      string
	host             bool
	handleCtx        context.Context
	handleCancel     context.CancelFunc
	destroyRequested bool
	startDone        chan struct{}
	startCancel      context.CancelFunc
	removeSem        chan struct{}
}

var _ executor.SandboxManager = (*taskSandboxManager)(nil)

func (w *TaskWorker) prepareTaskSandbox(act *activeTask, resolved *secrets.ResolvedSecrets, proxy *llmproxy.Attempt) (*taskSandboxManager, error) {
	if w == nil || w.opts.SandboxEngine == nil {
		return nil, nil
	}
	if act == nil {
		return nil, fmt.Errorf("%w: active task is required", executor.ErrSandboxInvalidArgument)
	}
	scratchRoot := strings.TrimSpace(w.opts.SandboxPolicy.ScratchRoot)
	if scratchRoot == "" {
		scratchRoot = filepath.Join(os.TempDir(), "nib-scratch")
	}
	if err := os.MkdirAll(scratchRoot, 0o700); err != nil {
		return nil, fmt.Errorf("%w: create scratch root: %w", executor.ErrSandboxPermissionDenied, err)
	}
	owner := act.assign.Spec.Owner
	workerRuntimes := ExtractWorkerRuntimes(w.opts.Capacity.Attributes, w.opts.Capacity.AllowHostSandbox)
	namespace := owner.Namespace
	var nsPolicy ResolvedNamespacePolicy
	if strings.TrimSpace(namespace) == "" {
		namespace = "default"
		nsPolicy = ResolvedNamespacePolicy{
			AllowedRuntimes: normalizeSupportedRuntimes(workerRuntimes, w.opts.Capacity.AllowHostSandbox),
		}
	} else {
		var err error
		nsPolicy, err = w.opts.SandboxPolicy.ResolveNamespacePolicy(namespace, workerRuntimes, w.opts.Capacity.AllowHostSandbox)
		if err != nil {
			return nil, err
		}
	}
	scratchDir, err := AllocateScratchDir(scratchRoot, namespace, act.assign.TaskID, act.assign.Generation, act.assign.Attempt)
	if err != nil {
		return nil, err
	}
	baseCtx := act.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(baseCtx)
	named := make(map[string]NamedHostMountSpec, len(w.opts.SandboxPolicy.NamedHostMounts))
	for key, spec := range w.opts.SandboxPolicy.NamedHostMounts {
		named[key] = spec
	}
	return &taskSandboxManager{
		engine:      w.opts.SandboxEngine,
		nsPolicy:    nsPolicy,
		namedMounts: named,
		scratchRoot: scratchRoot,
		scratchDir:  scratchDir,
		secrets:     resolved,
		proxy:       proxy,
		act:         act,
		ctx:         ctx,
		cancel:      cancel,
		sandboxes:   make(map[string]*taskSandbox),
		containers:  make(map[string]*taskContainer),
	}, nil
}

func (a *activeTask) closeSandbox() {
	if a == nil || a.sandboxes == nil {
		return
	}
	closeSandboxManager(a.sandboxes)
}

func (a *activeTask) snapshotSandboxCleanup() func(context.Context) int {
	if a == nil || a.sandboxes == nil {
		return nil
	}
	return a.sandboxes.SnapshotCleanup()
}

func closeSandboxManager(m *taskSandboxManager) {
	if m == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sandboxCloseTimeout)
	defer cancel()
	_ = m.Close(ctx)
}

func (m *taskSandboxManager) Capabilities() executor.SandboxCapabilities {
	if m == nil {
		return executor.SandboxCapabilities{}
	}
	return executor.SandboxCapabilities{
		ScratchDir:           m.scratchDir,
		SupportedRuntimes:    append([]string(nil), m.nsPolicy.AllowedRuntimes...),
		DockerNestingAllowed: m.nsPolicy.AllowDockerNesting,
		NamedHostMounts:      append([]string(nil), m.nsPolicy.AllowedNamedHostMounts...),
	}
}

func (m *taskSandboxManager) CreateSandbox(ctx context.Context, req executor.SandboxCreateRequest) (executor.SandboxHandle, error) {
	if m == nil {
		return executor.SandboxHandle{}, executor.ErrSandboxNotFound
	}
	rt := strings.ToLower(strings.TrimSpace(req.Runtime))
	if rt == "" {
		return executor.SandboxHandle{}, fmt.Errorf("%w: runtime is required", executor.ErrSandboxInvalidArgument)
	}
	if !slices.Contains(m.nsPolicy.AllowedRuntimes, rt) {
		return executor.SandboxHandle{}, fmt.Errorf("%w: runtime %q is not allowed", executor.ErrSandboxPermissionDenied, rt)
	}
	milliCPU, memoryBytes, devices, err := resolveSandboxResources(req.Resources, m.act.assign.Spec.Resources, m.act.allocatedDevices)
	if err != nil {
		return executor.SandboxHandle{}, err
	}
	network, err := validateSandboxNetwork(rt, req.Network, req.DockerNesting, m.nsPolicy)
	if err != nil {
		return executor.SandboxHandle{}, err
	}
	if rt == "host" {
		return m.createHostSandbox(req, devices, milliCPU, memoryBytes)
	}
	backend, err := sandboxruntime.ResolveContainerBackend(rt, "")
	if err != nil {
		return executor.SandboxHandle{}, fmt.Errorf("%w: %w", executor.ErrSandboxInvalidArgument, err)
	}
	if req.DockerNesting {
		return m.createNestedSandbox(ctx, req, backend, network, milliCPU, memoryBytes, devices)
	}
	return m.createPlainContainerSandbox(req, backend, network, milliCPU, memoryBytes, devices)
}

func resolveSandboxResources(req executor.SandboxResources, spec model.ResourceRequest, allocated []model.AllocatedDevice) (int64, uint64, []model.AllocatedDevice, error) {
	if req.MilliCPU < 0 {
		return 0, 0, nil, fmt.Errorf("%w: milli_cpu must not be negative", executor.ErrSandboxInvalidArgument)
	}
	milliCPU := req.MilliCPU
	if spec.MilliCPU > 0 {
		if milliCPU == 0 {
			milliCPU = spec.MilliCPU
		} else if milliCPU > spec.MilliCPU {
			return 0, 0, nil, fmt.Errorf("%w: milli_cpu %d exceeds task limit %d", executor.ErrSandboxPermissionDenied, milliCPU, spec.MilliCPU)
		}
	}
	memory := req.MemoryBytes
	if spec.MemoryBytes > 0 {
		limit := uint64(spec.MemoryBytes)
		if memory == 0 {
			memory = limit
		} else if memory > limit {
			return 0, 0, nil, fmt.Errorf("%w: memory_bytes %d exceeds task limit %d", executor.ErrSandboxPermissionDenied, memory, limit)
		}
	}
	devices, err := resolveSandboxDevices(req.Devices, allocated)
	if err != nil {
		return 0, 0, nil, err
	}
	return milliCPU, memory, devices, nil
}

func resolveSandboxDevices(requested []string, allocated []model.AllocatedDevice) ([]model.AllocatedDevice, error) {
	if len(requested) == 0 {
		return append([]model.AllocatedDevice(nil), allocated...), nil
	}
	byID := make(map[string]model.AllocatedDevice, len(allocated))
	for _, device := range allocated {
		byID[device.ID] = device
	}
	seen := make(map[string]struct{}, len(requested))
	out := make([]model.AllocatedDevice, 0, len(requested))
	for _, id := range requested {
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("%w: device id must not be empty", executor.ErrSandboxInvalidArgument)
		}
		if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("%w: duplicate device id %q", executor.ErrSandboxInvalidArgument, id)
		}
		seen[id] = struct{}{}
		device, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("%w: device %q is not allocated to this task", executor.ErrSandboxPermissionDenied, id)
		}
		out = append(out, device)
	}
	return out, nil
}

func validateSandboxNetwork(rt, rawNetwork string, nesting bool, policy ResolvedNamespacePolicy) (string, error) {
	network := strings.ToLower(strings.TrimSpace(rawNetwork))
	if rt == "host" {
		if nesting {
			return "", fmt.Errorf("%w: docker_nesting is not supported for host runtime", executor.ErrSandboxPermissionDenied)
		}
		if network != "" && network != "host" {
			return "", fmt.Errorf("%w: host sandbox network %q is not allowed", executor.ErrSandboxInvalidArgument, rawNetwork)
		}
		return "host", nil
	}
	switch network {
	case "", "none", "bridge":
	default:
		return "", fmt.Errorf("%w: sandbox network %q is not allowed", executor.ErrSandboxPermissionDenied, rawNetwork)
	}
	if nesting {
		if !policy.AllowDockerNesting {
			return "", fmt.Errorf("%w: docker_nesting is not allowed for this namespace", executor.ErrSandboxPermissionDenied)
		}
		if network == "none" {
			return "", fmt.Errorf("%w: docker_nesting requires a bridge network", executor.ErrSandboxInvalidArgument)
		}
	}
	return network, nil
}

func (m *taskSandboxManager) createHostSandbox(req executor.SandboxCreateRequest, devices []model.AllocatedDevice, milliCPU int64, memoryBytes uint64) (executor.SandboxHandle, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.ctx.Err() != nil {
		return executor.SandboxHandle{}, context.Canceled
	}
	id := m.nextIDLocked("sbx")
	sb := newTaskSandbox(id, "host", sandboxruntime.ContainerBackend{})
	sb.networkName = "host"
	sb.scratchDir = m.scratchDir
	sb.allocatedDevices = append([]model.AllocatedDevice(nil), devices...)
	sb.milliCPU = milliCPU
	sb.memoryBytes = memoryBytes
	sb.labels = cloneEnvMap(req.Labels)
	m.sandboxes[id] = sb
	return executor.SandboxHandle{SandboxID: id, NetworkName: "host"}, nil
}

func (m *taskSandboxManager) createPlainContainerSandbox(req executor.SandboxCreateRequest, backend sandboxruntime.ContainerBackend, network string, milliCPU int64, memoryBytes uint64, devices []model.AllocatedDevice) (executor.SandboxHandle, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.ctx.Err() != nil {
		return executor.SandboxHandle{}, context.Canceled
	}
	id := m.nextIDLocked("sbx")
	sb := newTaskSandbox(id, backend.SandboxRuntime, backend)
	sb.networkName = network
	sb.scratchDir = m.scratchDir
	sb.allocatedDevices = append([]model.AllocatedDevice(nil), devices...)
	sb.milliCPU = milliCPU
	sb.memoryBytes = memoryBytes
	sb.labels = cloneEnvMap(req.Labels)
	m.sandboxes[id] = sb
	return executor.SandboxHandle{SandboxID: id, NetworkName: network}, nil
}

func (m *taskSandboxManager) createNestedSandbox(ctx context.Context, req executor.SandboxCreateRequest, backend sandboxruntime.ContainerBackend, network string, milliCPU int64, memoryBytes uint64, devices []model.AllocatedDevice) (executor.SandboxHandle, error) {
	id, ok := m.beginNestedSandbox()
	if !ok {
		return executor.SandboxHandle{}, context.Canceled
	}
	defer m.endInflight()
	draft := nestedSandboxDraft{
		id: id, req: req, backend: backend, networkName: "nib-sbx-" + id,
		tlsSubpath: ".nib-sandbox/" + id + "/engine-tls",
		scratchDir: m.scratchDir,
		milliCPU:   milliCPU, memoryBytes: memoryBytes, devices: devices,
	}
	var err error
	draft.exportDir, err = ResolveScratchSubpath(m.scratchDir, draft.tlsSubpath, true)
	if err != nil {
		return executor.SandboxHandle{}, err
	}
	ioCtx, ioCancel := m.linkedContext(ctx)
	defer ioCancel()
	if err := m.engine.CreateSandboxNetwork(ioCtx, backend, draft.networkName); err != nil {
		if cleanupErr := m.reconcileFailedNetwork(draft); cleanupErr != nil {
			return executor.SandboxHandle{}, errors.Join(err, cleanupErr)
		}
		return executor.SandboxHandle{}, err
	}
	handle, err := m.startNestedSidecar(ioCtx, draft)
	if err != nil {
		if cleanupErr := m.rollbackNestedAttempt(draft, nil); cleanupErr != nil {
			return executor.SandboxHandle{}, errors.Join(err, cleanupErr)
		}
		return executor.SandboxHandle{}, err
	}
	return m.finalizeNestedCreation(draft, handle)
}

func newTaskSandbox(id, runtimeName string, backend sandboxruntime.ContainerBackend) *taskSandbox {
	return &taskSandbox{
		id: id, runtime: runtimeName, backend: backend, teardownSem: newResourceSemaphore(),
	}
}

func newResourceSemaphore() chan struct{} {
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	return sem
}

func acquireResourceSem(ctx context.Context, sem chan struct{}) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-sem:
		return nil
	default:
	}
	select {
	case <-sem:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func releaseResourceSem(sem chan struct{}) {
	sem <- struct{}{}
}

func (m *taskSandboxManager) beginNestedSandbox() (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.ctx.Err() != nil {
		return "", false
	}
	m.inflight++
	m.inflightWG.Add(1)
	return m.nextIDLocked("sbx"), true
}

func (m *taskSandboxManager) startNestedSidecar(ctx context.Context, draft nestedSandboxDraft) (sandboxruntime.GenericDinDHandle, error) {
	spec := sandboxruntime.GenericDinDSpec{
		SidecarName:         "nib-dind-" + draft.id,
		Backend:             draft.backend,
		NetworkName:         draft.networkName,
		TLSTempRoot:         os.TempDir(),
		ClientExportHostDir: draft.exportDir,
	}
	return m.engine.StartSandboxDinDSidecar(ctx, spec)
}

func (m *taskSandboxManager) finalizeNestedCreation(draft nestedSandboxDraft, handle sandboxruntime.GenericDinDHandle) (executor.SandboxHandle, error) {
	m.mu.Lock()
	if m.closed || m.ctx.Err() != nil {
		m.mu.Unlock()
		if err := m.rollbackNestedAttempt(draft, &handle); err != nil {
			return executor.SandboxHandle{}, errors.Join(context.Canceled, err)
		}
		return executor.SandboxHandle{}, context.Canceled
	}
	sb := draft.taskSandbox(&handle, false)
	m.sandboxes[draft.id] = sb
	m.mu.Unlock()
	return executor.SandboxHandle{
		SandboxID:            draft.id,
		NetworkName:          draft.networkName,
		DockerHost:           handle.DockerHost,
		DockerTLSCertSubpath: draft.tlsSubpath,
	}, nil
}

func (d nestedSandboxDraft) taskSandbox(dind *sandboxruntime.GenericDinDHandle, destroyed bool) *taskSandbox {
	sb := newTaskSandbox(d.id, d.backend.SandboxRuntime, d.backend)
	sb.networkName = d.networkName
	sb.createdNetwork = true
	sb.dockerNesting = true
	sb.clientExportDir = d.exportDir
	if !destroyed {
		sb.dockerTLSSubpath = d.tlsSubpath
	}
	if dind != nil {
		sb.dind = dind
		sb.dockerHost = dind.DockerHost
	}
	sb.allocatedDevices = append([]model.AllocatedDevice(nil), d.devices...)
	sb.milliCPU = d.milliCPU
	sb.memoryBytes = d.memoryBytes
	sb.scratchDir = d.scratchDir
	sb.labels = cloneEnvMap(d.req.Labels)
	sb.destroyed = destroyed
	return sb
}

func (m *taskSandboxManager) nextIDLocked(prefix string) string {
	m.seq++
	return fmt.Sprintf("%s-%d-%s", prefix, m.seq, uuid.NewString()[:8])
}

func (m *taskSandboxManager) linkedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	linked, cancel := context.WithCancel(ctx)
	if m.ctx.Err() != nil {
		cancel()
		return linked, cancel
	}
	stop := context.AfterFunc(m.ctx, cancel)
	return linked, func() {
		stop()
		cancel()
	}
}

func (m *taskSandboxManager) reconcileFailedNetwork(draft nestedSandboxDraft) error {
	if draft.networkName == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), sandboxCloseTimeout)
	defer cancel()
	if err := m.engine.RemoveSandboxNetwork(ctx, draft.backend, draft.networkName); err != nil {
		m.retainPendingSandbox(draft, nil, true)
		return err
	}
	return nil
}

func (m *taskSandboxManager) rollbackNestedAttempt(draft nestedSandboxDraft, handle *sandboxruntime.GenericDinDHandle) error {
	ctx, cancel := context.WithTimeout(context.Background(), sandboxCloseTimeout)
	defer cancel()
	if handle != nil {
		if err := m.engine.StopSandboxDinDSidecar(ctx, *handle); err != nil {
			m.retainPendingSandbox(draft, handle, true)
			return err
		}
	}
	if draft.networkName == "" {
		return nil
	}
	if err := m.engine.RemoveSandboxNetwork(ctx, draft.backend, draft.networkName); err != nil {
		m.retainPendingSandbox(draft, nil, true)
		return err
	}
	return nil
}

func (m *taskSandboxManager) retainPendingSandbox(draft nestedSandboxDraft, handle *sandboxruntime.GenericDinDHandle, networkPending bool) {
	sb := draft.taskSandbox(handle, true)
	sb.createdNetwork = networkPending
	sb.dind = handle
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing := m.sandboxes[draft.id]; existing != nil {
		existing.destroyed = true
		existing.createdNetwork = networkPending
		existing.dind = handle
		return
	}
	m.sandboxes[draft.id] = sb
}

func (m *taskSandboxManager) endInflight() {
	m.mu.Lock()
	if m.inflight > 0 {
		m.inflight--
	}
	m.inflightWG.Done()
	snapshotPending := m.snapshot != nil && !m.snapshot.started
	idle := m.closed && m.inflight == 0 && !snapshotPending
	m.mu.Unlock()
	if !idle {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sandboxCloseTimeout)
	defer cancel()
	m.teardownMu.Lock()
	_, _ = m.cleanupOwned(ctx, true, true)
	m.teardownMu.Unlock()
}

func (m *taskSandboxManager) hasOwnedResources() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hasOwnedResourcesLocked()
}

func (m *taskSandboxManager) hasOwnedResourcesLocked() bool {
	return len(m.sandboxes) > 0 || len(m.containers) > 0
}

func (m *taskSandboxManager) operationsInProgress() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inflight > 0
}

func (m *taskSandboxManager) CreateContainer(ctx context.Context, req executor.ContainerCreateRequest) (executor.ContainerHandle, error) {
	if m == nil {
		return executor.ContainerHandle{}, executor.ErrSandboxNotFound
	}
	if err := validateSandboxEnv(req.Env); err != nil {
		return executor.ContainerHandle{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.ctx.Err() != nil {
		return executor.ContainerHandle{}, context.Canceled
	}
	sb := m.sandboxes[req.SandboxID]
	if sb == nil || sb.destroyed {
		return executor.ContainerHandle{}, fmt.Errorf("%w: sandbox %q", executor.ErrSandboxNotFound, req.SandboxID)
	}
	if sb.runtime == "host" {
		return m.createHostContainerLocked(sb, req)
	}
	return m.createContainerLocked(sb, req)
}

func (m *taskSandboxManager) createHostContainerLocked(sb *taskSandbox, req executor.ContainerCreateRequest) (executor.ContainerHandle, error) {
	if req.Image != "" || len(req.Mounts) > 0 || len(req.ExposePorts) > 0 || len(req.Command) > 0 || len(req.Args) > 0 || req.UseLLMProxy {
		return executor.ContainerHandle{}, fmt.Errorf("%w: host sandbox containers only support working_dir and env", executor.ErrSandboxInvalidArgument)
	}
	id := m.nextIDLocked("ctr")
	name := "nib-" + id
	handleCtx, handleCancel := m.newHandleExecContext()
	ctr := &taskContainer{
		id: id, name: name, containerName: name, sandboxID: sb.id, roleName: req.RoleName,
		workingDir: req.WorkingDir, env: cloneEnvMap(req.Env), state: containerCreated,
		host: true, handleCtx: handleCtx, handleCancel: handleCancel,
		removeSem: newResourceSemaphore(),
	}
	m.containers[id] = ctr
	return executor.ContainerHandle{ContainerID: id, ContainerName: name}, nil
}

func (m *taskSandboxManager) createContainerLocked(sb *taskSandbox, req executor.ContainerCreateRequest) (executor.ContainerHandle, error) {
	if strings.TrimSpace(req.Image) == "" {
		return executor.ContainerHandle{}, fmt.Errorf("%w: container image is required", executor.ErrSandboxInvalidArgument)
	}
	mounts, err := ValidateContainerMounts(req.Mounts, m.scratchDir, m.nsPolicy, m.namedMounts, sb.dockerNesting)
	if err != nil {
		return executor.ContainerHandle{}, err
	}
	env := cloneEnvMap(req.Env)
	if req.UseLLMProxy {
		proxyMount, proxyEnv, proxyErr := m.llmProxyMountAndEnv()
		if proxyErr != nil {
			return executor.ContainerHandle{}, proxyErr
		}
		mounts = append(mounts, proxyMount)
		env = mergeEnvMap(env, proxyEnv)
	}
	id := m.nextIDLocked("ctr")
	name := "nib-" + id
	handleCtx, handleCancel := m.newHandleExecContext()
	ctr := &taskContainer{
		id: id, name: name, containerName: name, sandboxID: sb.id, roleName: req.RoleName,
		image: strings.TrimSpace(req.Image), command: append([]string(nil), req.Command...),
		args: append([]string(nil), req.Args...), workingDir: req.WorkingDir,
		env: env, mounts: mounts, exposePorts: append([]uint32(nil), req.ExposePorts...),
		useLLMProxy: req.UseLLMProxy, state: containerCreated,
		handleCtx: handleCtx, handleCancel: handleCancel, removeSem: newResourceSemaphore(),
	}
	m.containers[id] = ctr
	return executor.ContainerHandle{ContainerID: id, ContainerName: name}, nil
}

func (m *taskSandboxManager) newHandleExecContext() (context.Context, context.CancelFunc) {
	base := m.ctx
	if base == nil {
		base = context.Background()
	}
	return context.WithCancel(base)
}

func (m *taskSandboxManager) llmProxyMountAndEnv() (sandboxruntime.BindMount, map[string]string, error) {
	proxy := m.proxy
	if proxy == nil || strings.TrimSpace(proxy.SocketPath()) == "" || strings.TrimSpace(proxy.VirtualToken()) == "" {
		return sandboxruntime.BindMount{}, nil, fmt.Errorf("%w: llm proxy is unavailable", executor.ErrSandboxPermissionDenied)
	}
	mount := sandboxruntime.BindMount{Source: proxy.SocketPath(), Target: proxy.ContainerSocketPath(), ReadOnly: true}
	env := make(map[string]string, 3)
	for _, entry := range proxy.ContainerEnv() {
		key, value, ok := strings.Cut(entry, "=")
		if ok && key != "" {
			env[key] = value
		}
	}
	return mount, env, nil
}

func (m *taskSandboxManager) StartContainer(ctx context.Context, containerID string) (executor.ContainerStartResult, error) {
	if m == nil {
		return executor.ContainerStartResult{}, executor.ErrSandboxNotFound
	}
	if strings.TrimSpace(containerID) == "" {
		return executor.ContainerStartResult{}, fmt.Errorf("%w: container_id is required", executor.ErrSandboxInvalidArgument)
	}
	ctr, sb, err := m.beginContainerStart(containerID)
	if err != nil {
		return executor.ContainerStartResult{}, err
	}
	startDone := ctr.startDone
	defer m.finishStartInflight(ctr, startDone)
	if sb.runtime == "host" {
		return m.finishHostContainerStart(ctr, sb)
	}
	spec := m.buildContainerStartSpec(ctr, sb)
	ioCtx, ioCancel := m.linkedContext(ctx)
	if !m.setStartCancel(ctr, startDone, ioCancel) {
		ioCancel()
		m.abortContainerStart(ctr, startDone)
		return executor.ContainerStartResult{}, context.Canceled
	}
	defer ioCancel()
	result, startErr := m.engine.StartGenericContainer(ioCtx, spec)
	if startErr != nil {
		m.abortContainerStart(ctr, startDone)
		return executor.ContainerStartResult{}, startErr
	}
	return m.finishContainerStart(ctr, sb, startDone, result)
}

func (m *taskSandboxManager) beginContainerStart(containerID string) (*taskContainer, *taskSandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.ctx.Err() != nil {
		return nil, nil, context.Canceled
	}
	ctr := m.containers[containerID]
	if ctr == nil {
		return nil, nil, fmt.Errorf("%w: container %q", executor.ErrSandboxNotFound, containerID)
	}
	if ctr.state != containerCreated {
		return nil, nil, fmt.Errorf("%w: container %q is already starting or started", executor.ErrSandboxInvalidArgument, containerID)
	}
	sb := m.sandboxes[ctr.sandboxID]
	if sb == nil || sb.destroyed {
		return nil, nil, fmt.Errorf("%w: sandbox %q", executor.ErrSandboxNotFound, ctr.sandboxID)
	}
	ctr.state = containerStarting
	ctr.destroyRequested = false
	ctr.startDone = make(chan struct{})
	m.inflight++
	m.inflightWG.Add(1)
	return ctr, sb, nil
}

func (m *taskSandboxManager) setStartCancel(ctr *taskContainer, startDone chan struct{}, cancel context.CancelFunc) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.containers[ctr.id] != ctr || ctr.startDone != startDone {
		return false
	}
	ctr.startCancel = cancel
	return !m.closed && m.ctx.Err() == nil && !ctr.destroyRequested
}

func (m *taskSandboxManager) finishStartInflight(ctr *taskContainer, startDone chan struct{}) {
	m.mu.Lock()
	if m.containers[ctr.id] == ctr && ctr.startDone == startDone {
		ctr.startDone = nil
		ctr.startCancel = nil
	}
	m.mu.Unlock()
	close(startDone)
	m.endInflight()
}

func (m *taskSandboxManager) abortContainerStart(ctr *taskContainer, startDone chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.containers[ctr.id] != ctr || ctr.startDone != startDone {
		return
	}
	ctr.state = containerCreated
}

func (m *taskSandboxManager) buildContainerStartSpec(ctr *taskContainer, sb *taskSandbox) sandboxruntime.GenericContainerSpec {
	env := cloneEnvMap(ctr.env)
	mounts := append([]sandboxruntime.BindMount(nil), ctr.mounts...)
	if sb.dockerNesting {
		mounts = append(mounts, sandboxruntime.BindMount{Source: sb.clientExportDir, Target: sandboxDindTarget, ReadOnly: true})
		env = applyDindEnv(env, sb.dockerHost)
	}
	return sandboxruntime.GenericContainerSpec{
		ContainerName:    ctr.name,
		Backend:          sb.backend,
		Image:            ctr.image,
		Command:          append([]string(nil), ctr.command...),
		Args:             append([]string(nil), ctr.args...),
		KeepAlive:        false,
		WorkingDir:       ctr.workingDir,
		Env:              env,
		Labels:           cloneEnvMap(sb.labels),
		Network:          sb.networkName,
		Mounts:           mounts,
		ExposePorts:      append([]uint32(nil), ctr.exposePorts...),
		MilliCPU:         sb.milliCPU,
		MemoryBytes:      sb.memoryBytes,
		AllocatedDevices: append([]model.AllocatedDevice(nil), sb.allocatedDevices...),
	}
}

func applyDindEnv(base map[string]string, dockerHost string) map[string]string {
	out := make(map[string]string, len(base)+3)
	for key, value := range base {
		switch strings.ToUpper(key) {
		case "DOCKER_HOST", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH":
			continue
		}
		out[key] = value
	}
	out["DOCKER_HOST"] = dockerHost
	out["DOCKER_TLS_VERIFY"] = "1"
	out["DOCKER_CERT_PATH"] = sandboxDindCertDir
	return out
}

func (m *taskSandboxManager) finishHostContainerStart(ctr *taskContainer, sb *taskSandbox) (executor.ContainerStartResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.ctx.Err() != nil || ctr.destroyRequested || sb.destroyed || m.containers[ctr.id] != ctr {
		ctr.state = containerCreated
		return executor.ContainerStartResult{}, context.Canceled
	}
	ctr.state = containerStarted
	return executor.ContainerStartResult{ContainerID: ctr.id}, nil
}

func (m *taskSandboxManager) finishContainerStart(ctr *taskContainer, sb *taskSandbox, startDone chan struct{}, result sandboxruntime.GenericContainerResult) (executor.ContainerStartResult, error) {
	name := strings.TrimSpace(result.ContainerName)
	if name == "" {
		name = ctr.containerName
	}
	m.mu.Lock()
	owned := m.containers[ctr.id] == ctr && ctr.startDone == startDone
	ctr.containerName = name
	ctr.state = containerStarted
	ctr.forwardedPorts = clonePortMap(result.ForwardedPorts)
	ctr.containerIP = result.ContainerIP
	m.usedCLIBin = sb.backend.CLIBin
	m.usedImage = ctr.image
	rollback := !owned || m.closed || m.ctx.Err() != nil || ctr.destroyRequested || sb.destroyed
	if rollback {
		ctr.destroyRequested = true
	}
	res := executor.ContainerStartResult{
		ContainerID:    ctr.id,
		ForwardedPorts: clonePortMap(ctr.forwardedPorts),
		ContainerIP:    ctr.containerIP,
	}
	m.mu.Unlock()
	if !owned {
		return executor.ContainerStartResult{}, context.Canceled
	}
	if !rollback {
		return res, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), sandboxCloseTimeout)
	defer cancel()
	if err := m.engine.RemoveContainer(ctx, name); err != nil {
		return executor.ContainerStartResult{}, errors.Join(context.Canceled, err)
	}
	m.mu.Lock()
	if m.containers[ctr.id] == ctr {
		delete(m.containers, ctr.id)
	}
	m.mu.Unlock()
	ctr.handleCancel()
	return executor.ContainerStartResult{}, context.Canceled
}

func (m *taskSandboxManager) RemoveContainer(ctx context.Context, containerID string) (bool, error) {
	if m == nil {
		return false, nil
	}
	if strings.TrimSpace(containerID) == "" {
		return false, fmt.Errorf("%w: container_id is required", executor.ErrSandboxInvalidArgument)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	ctr := m.containers[containerID]
	if ctr == nil {
		m.mu.Unlock()
		return false, nil
	}
	ctr.destroyRequested = true
	startCancel := ctr.startCancel
	handleCancel := ctr.handleCancel
	m.mu.Unlock()
	if startCancel != nil {
		startCancel()
	}
	if handleCancel != nil {
		handleCancel()
	}
	_, removed, err := m.removeContainerResource(ctx, ctr)
	if err != nil {
		return false, err
	}
	return removed, nil
}

func (m *taskSandboxManager) DestroySandbox(ctx context.Context, sandboxID string) (bool, error) {
	if m == nil {
		return false, nil
	}
	if strings.TrimSpace(sandboxID) == "" {
		return false, fmt.Errorf("%w: sandbox_id is required", executor.ErrSandboxInvalidArgument)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	sb := m.sandboxes[sandboxID]
	if sb == nil {
		m.mu.Unlock()
		return false, nil
	}
	sb.destroyed = true
	m.mu.Unlock()
	_, removed, err := m.teardownSandbox(ctx, sb)
	if err != nil {
		return false, err
	}
	return removed, nil
}

func (m *taskSandboxManager) Close(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.cancel()
	m.mu.Lock()
	m.closed = true
	snap := m.snapshot
	m.mu.Unlock()
	m.fenceAllContainers()
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(normalizeContext(ctx)), sandboxCloseTimeout)
	defer cancel()
	if snap != nil {
		if err := waitSnapshotCleanup(opCtx, snap); err != nil {
			return err
		}
	}
	m.teardownMu.Lock()
	defer m.teardownMu.Unlock()
	if m.operationsInProgress() {
		_, err := m.teardownAll(opCtx, false)
		return errors.Join(err, m.waitExec(opCtx))
	}
	_, err := m.cleanupOwned(opCtx, true, false)
	return err
}

func (m *taskSandboxManager) SnapshotCleanup() func(context.Context) int {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	snap := &sandboxSnapshotCleanup{done: make(chan struct{})}
	m.snapshot = snap
	m.mu.Unlock()
	return func(ctx context.Context) int {
		count, _ := m.runSnapshotCleanup(ctx, snap)
		return count
	}
}

func (m *taskSandboxManager) runSnapshotCleanup(ctx context.Context, snap *sandboxSnapshotCleanup) (int, error) {
	snap.once.Do(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(normalizeContext(ctx)), sandboxCloseTimeout)
		defer cancel()
		m.cancel()
		m.fenceAllContainers()
		m.teardownMu.Lock()
		m.mu.Lock()
		snap.started = true
		m.mu.Unlock()
		count, err := m.cleanupOwned(cleanupCtx, true, true)
		m.teardownMu.Unlock()
		if err == nil && m.scratchDir != "" {
			count++
		}
		snap.count, snap.err = count, err
		close(snap.done)
	})
	return snap.count, snap.err
}

func waitSnapshotCleanup(ctx context.Context, snap *sandboxSnapshotCleanup) error {
	select {
	case <-snap.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for snapshot cleanup: %w", ctx.Err())
	}
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (m *taskSandboxManager) fenceAllContainers() {
	m.mu.Lock()
	var cancels []context.CancelFunc
	for _, sb := range m.sandboxes {
		sb.destroyed = true
	}
	for _, ctr := range m.containers {
		ctr.destroyRequested = true
		if ctr.startCancel != nil {
			cancels = append(cancels, ctr.startCancel)
		}
		if ctr.handleCancel != nil {
			cancels = append(cancels, ctr.handleCancel)
		}
	}
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (m *taskSandboxManager) cleanupOwned(ctx context.Context, waitStarts, waitInflight bool) (int, error) {
	count, err := m.teardownAll(ctx, waitStarts)
	if waitInflight {
		if inflightErr := m.waitInflight(ctx); inflightErr != nil {
			err = errors.Join(err, inflightErr)
		} else {
			lateCount, lateErr := m.teardownAll(ctx, true)
			count += lateCount
			if lateErr != nil {
				err = errors.Join(err, lateErr)
			} else {
				err = nil
			}
		}
	}
	if execErr := m.waitExec(ctx); execErr != nil {
		err = errors.Join(err, execErr)
	}
	if err != nil {
		return count, err
	}
	if m.hasOwnedResources() {
		return count, fmt.Errorf("sandbox manager still owns unreclaimed resources")
	}
	if err := m.cleanupScratch(ctx); err != nil {
		return count, err
	}
	return count, nil
}

func (m *taskSandboxManager) teardownAll(ctx context.Context, waitStarts bool) (int, error) {
	m.mu.Lock()
	sandboxes := make([]*taskSandbox, 0, len(m.sandboxes))
	for _, sb := range m.sandboxes {
		sandboxes = append(sandboxes, sb)
	}
	m.mu.Unlock()
	var errs []error
	count := 0
	for _, sb := range sandboxes {
		if !waitStarts && m.sandboxHasStartingContainer(sb.id) {
			continue
		}
		n, _, err := m.teardownSandbox(ctx, sb)
		count += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	n, err := m.teardownOrphanContainers(ctx)
	count += n
	if err != nil {
		errs = append(errs, err)
	}
	return count, errors.Join(errs...)
}

func (m *taskSandboxManager) teardownSandbox(ctx context.Context, sb *taskSandbox) (int, bool, error) {
	if err := acquireResourceSem(ctx, sb.teardownSem); err != nil {
		return 0, false, err
	}
	defer releaseResourceSem(sb.teardownSem)
	m.mu.Lock()
	if m.sandboxes[sb.id] != sb {
		m.mu.Unlock()
		return 0, false, nil
	}
	sb.destroyed = true
	containers := m.sandboxContainersLocked(sb.id)
	cancels := fenceContainersLocked(containers)
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	count, err := m.removeSandboxContainers(ctx, sb, containers)
	if err != nil {
		return count, false, err
	}
	infraCount, err := m.teardownSandboxInfra(ctx, sb)
	count += infraCount
	if err != nil {
		return count, false, err
	}
	return count, true, nil
}

func fenceContainersLocked(containers []*taskContainer) []context.CancelFunc {
	var cancels []context.CancelFunc
	for _, ctr := range containers {
		ctr.destroyRequested = true
		if ctr.startCancel != nil {
			cancels = append(cancels, ctr.startCancel)
		}
		if ctr.handleCancel != nil {
			cancels = append(cancels, ctr.handleCancel)
		}
	}
	return cancels
}

func (m *taskSandboxManager) sandboxContainersLocked(sandboxID string) []*taskContainer {
	var containers []*taskContainer
	for _, ctr := range m.containers {
		if ctr.sandboxID == sandboxID {
			containers = append(containers, ctr)
		}
	}
	return containers
}

func (m *taskSandboxManager) sandboxHasStartingContainer(sandboxID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ctr := range m.containers {
		if ctr.sandboxID == sandboxID && (ctr.state == containerStarting || ctr.startDone != nil) {
			return true
		}
	}
	return false
}

func (m *taskSandboxManager) removeSandboxContainers(ctx context.Context, sb *taskSandbox, containers []*taskContainer) (int, error) {
	var errs []error
	count := 0
	for _, ctr := range containers {
		n, _, err := m.removeContainerResource(ctx, ctr)
		count += n
		if err != nil {
			errs = append(errs, fmt.Errorf("remove container %q: %w", ctr.id, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return count, err
	}
	m.mu.Lock()
	remaining := len(m.sandboxContainersLocked(sb.id))
	m.mu.Unlock()
	if remaining != 0 {
		return count, fmt.Errorf("sandbox %q still has %d unreclaimed container(s)", sb.id, remaining)
	}
	return count, nil
}

func (m *taskSandboxManager) teardownSandboxInfra(ctx context.Context, sb *taskSandbox) (int, error) {
	count := 0
	m.mu.Lock()
	dind := sb.dind
	m.mu.Unlock()
	if dind != nil {
		count++
		if err := m.engine.StopSandboxDinDSidecar(ctx, *dind); err != nil {
			return count, err
		}
		m.mu.Lock()
		if sb.dind == dind {
			sb.dind = nil
		}
		m.mu.Unlock()
	}
	m.mu.Lock()
	hasNetwork := sb.createdNetwork && sb.networkName != ""
	backend, name := sb.backend, sb.networkName
	m.mu.Unlock()
	if hasNetwork {
		count++
		if err := m.engine.RemoveSandboxNetwork(ctx, backend, name); err != nil {
			return count, err
		}
		m.mu.Lock()
		sb.createdNetwork = false
		m.mu.Unlock()
	}
	m.mu.Lock()
	if m.sandboxes[sb.id] == sb {
		delete(m.sandboxes, sb.id)
	}
	m.mu.Unlock()
	return count, nil
}

func (m *taskSandboxManager) teardownOrphanContainers(ctx context.Context) (int, error) {
	m.mu.Lock()
	var orphans []*taskContainer
	for _, ctr := range m.containers {
		if m.sandboxes[ctr.sandboxID] == nil {
			orphans = append(orphans, ctr)
		}
	}
	m.mu.Unlock()
	var errs []error
	count := 0
	for _, ctr := range orphans {
		n, _, err := m.removeContainerResource(ctx, ctr)
		count += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return count, errors.Join(errs...)
}

func (m *taskSandboxManager) waitContainerStart(ctx context.Context, ctr *taskContainer) error {
	m.mu.Lock()
	if m.containers[ctr.id] != ctr {
		m.mu.Unlock()
		return nil
	}
	done := ctr.startDone
	m.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *taskSandboxManager) removeContainerResource(ctx context.Context, ctr *taskContainer) (int, bool, error) {
	if err := m.waitContainerStart(ctx, ctr); err != nil {
		return 0, false, err
	}
	if err := acquireResourceSem(ctx, ctr.removeSem); err != nil {
		return 0, false, err
	}
	defer releaseResourceSem(ctr.removeSem)
	m.mu.Lock()
	if m.containers[ctr.id] != ctr {
		m.mu.Unlock()
		return 0, false, nil
	}
	state, host, name, handleCancel := ctr.state, ctr.host, ctr.containerName, ctr.handleCancel
	if host || state != containerStarted || name == "" {
		delete(m.containers, ctr.id)
		m.mu.Unlock()
		if handleCancel != nil {
			handleCancel()
		}
		return 0, true, nil
	}
	m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if err := m.engine.RemoveContainer(ctx, name); err != nil {
		return 1, false, err
	}
	m.mu.Lock()
	if m.containers[ctr.id] == ctr {
		delete(m.containers, ctr.id)
	}
	m.mu.Unlock()
	if handleCancel != nil {
		handleCancel()
	}
	return 1, true, nil
}

func (m *taskSandboxManager) waitInflight(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		m.inflightWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *taskSandboxManager) waitExec(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		m.execWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *taskSandboxManager) cleanupScratch(ctx context.Context) error {
	m.cleanupMu.Lock()
	defer m.cleanupMu.Unlock()
	if m.scratchCleaned {
		return m.scratchErr
	}
	m.mu.Lock()
	cliBin, image, scratch := m.usedCLIBin, m.usedImage, m.scratchDir
	m.mu.Unlock()
	if scratch == "" {
		m.scratchCleaned = true
		m.scratchErr = nil
		return nil
	}
	if err := CleanupScratchDir(ctx, cliBin, image, scratch); err != nil {
		m.scratchErr = err
		return err
	}
	m.scratchCleaned = true
	m.scratchErr = nil
	return nil
}

func rejectProxyEnv(env map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(env)) {
		if hasProxyEnvPrefix(key) {
			return fmt.Errorf("%w: reserved proxy environment key %q", executor.ErrSandboxPermissionDenied, key)
		}
	}
	return nil
}

func validateSandboxEnv(env map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(env)) {
		if err := validateSandboxEnvKey(key); err != nil {
			return fmt.Errorf("%w: %w", executor.ErrSandboxInvalidArgument, err)
		}
	}
	return rejectProxyEnv(env)
}

func validateSandboxEnvKey(key string) error {
	if key == "" {
		return errors.New("environment key must not be empty")
	}
	for _, r := range key {
		if r == '=' || r == 0 || unicode.IsControl(r) {
			return fmt.Errorf("environment key %q must not contain '=', NUL, or control characters", key)
		}
	}
	return nil
}

func hasProxyEnvPrefix(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	for _, vendor := range []string{"sofa", "nib"} {
		prefix := strings.Join([]string{vendor, "llm", "proxy"}, "_") + "_"
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func cloneEnvMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func mergeEnvMap(base, overlay map[string]string) map[string]string {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(overlay))
	for key, value := range base {
		out[key] = value
	}
	for key, value := range overlay {
		out[key] = value
	}
	return out
}

func mergeHostEnvMap(base, overlay map[string]string) map[string]string {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(overlay))
	apply := func(entries map[string]string) {
		for _, key := range slices.Sorted(maps.Keys(entries)) {
			for existing := range out {
				if existing != key && strings.EqualFold(existing, key) {
					delete(out, existing)
				}
			}
			out[key] = entries[key]
		}
	}
	apply(base)
	apply(overlay)
	return out
}

func clonePortMap(in map[uint32]uint32) map[uint32]uint32 {
	if len(in) == 0 {
		return nil
	}
	out := make(map[uint32]uint32, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}
