package daemon_test

import (
	"context"
	"fmt"

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/blob"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func daemonGPUDevice(id string) sandboxspec.AllocatedDevice {
	return sandboxspec.AllocatedDevice{Vendor: "nvidia", Type: "gpu", ID: id}
}

// leaseRegistry is a registry client that also exposes the live slot leases, mirroring the
// ListProcesses capability ProcessRegistryActor implements. Tests use it as the single source of
// truth for a granted allocation so a one-shot resolves the same grant on every worker.
type leaseRegistry struct {
	fakeRegistryClient
	mu     sync.Mutex
	leases []registry.SlotLease
}

func (r *leaseRegistry) setLeases(leases ...registry.SlotLease) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.leases = append([]registry.SlotLease(nil), leases...)
}

func (r *leaseRegistry) ListProcesses(_ context.Context, _ *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return &registry.ListProcessesResp{Leases: append([]registry.SlotLease(nil), r.leases...)}, nil
}

// grantedLease builds the registry record a NodeActor leaves behind after claiming devices. The
// key mirrors NodeActor's own lease key so these tests exercise the production lookup, not a
// private convention.
func grantedLease(runID, nodeAddr string, epoch uint64, devices ...sandboxspec.AllocatedDevice) registry.SlotLease {
	return registry.SlotLease{
		LeaseID:          fmt.Sprintf("lease-%s-%s-%d", runID, nodeAddr, epoch),
		LeaseKey:         fmt.Sprintf("%s/%s/e%d", runID, nodeAddr, epoch),
		AllocatedDevices: devices,
	}
}

// signallingReporter reports node outcomes and closes done once the first outcome is delivered.
// The daemon calls ReportNodeOutcome only after pipeline.FlushAndClose, so the signal marks the
// point where the log archive under the temporary BlobStore is complete and teardown is safe.
type signallingReporter struct {
	fakeNodeReporter
	once sync.Once
	done chan struct{}
}

func newSignallingReporter() *signallingReporter {
	return &signallingReporter{done: make(chan struct{})}
}

func (r *signallingReporter) ReportNodeOutcome(ctx context.Context, report daemon.NodeOutcomeReport) error {
	err := r.fakeNodeReporter.ReportNodeOutcome(ctx, report)
	r.once.Do(func() { close(r.done) })
	return err
}

// waitForArchiveFlush blocks until the node task has flushed its log archive so that t.TempDir
// cleanup can never race the asynchronous write.
func (r *signallingReporter) waitForArchiveFlush(t *testing.T) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the node task to flush its log archive")
	}
}

// newDeviceDaemon starts a daemon whose node executor records the request it was handed.
func newDeviceDaemon(t *testing.T, captured chan<- daemon.NodeExecutionRequest, reporter *signallingReporter) *daemon.WorkerDaemon {
	t.Helper()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	d, err := daemon.New(withDefaultExecutors(daemon.Options{
		ProcessID:      "proc-dev-1",
		AppID:          "sofa-worker-proc-dev-1",
		MaxConcurrency: registry.DefaultWorkerMaxConcurrency,
		Arch:           "linux/amd64",
		Registry:       &fakeRegistryClient{},
		PubSub:         &fakePubSub{},
		BlobStore:      store,
		NodeReporter:   reporter,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			captured <- req
			return nibexecutor.NodeOutcome{
				Status:     nibexecutor.StatusSucceeded,
				WorkBranch: "sofa/work/run-1/node",
				CommitSHA:  "abc",
			}, nil
		}),
	}))
	require.NoError(t, err)
	return d
}

// newDeviceDaemonWithOptions starts a device-aware daemon with extra options and a custom node
// executor, so tests can observe both the executor request and the one-shot container runners.
func newDeviceDaemonWithOptions(t *testing.T, reporter *signallingReporter, exec func(context.Context, daemon.NodeExecutionRequest, daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error), extra daemon.Options) *daemon.WorkerDaemon {
	t.Helper()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	opts := extra
	opts.ProcessID = "proc-dev-1"
	opts.AppID = "sofa-worker-proc-dev-1"
	opts.MaxConcurrency = registry.DefaultWorkerMaxConcurrency
	opts.Arch = "linux/amd64"
	if opts.Registry == nil {
		opts.Registry = &fakeRegistryClient{}
	}
	opts.PubSub = &fakePubSub{}
	opts.BlobStore = store
	opts.NodeReporter = reporter
	opts.NodeExecutor = funcNodeExecutor(exec)

	d, err := daemon.New(withDefaultExecutors(opts))
	require.NoError(t, err)
	return d
}

// TestStartNodeForwardsAllocatedDevices pins slice 065's worker-daemon boundary: the device
// allocation carried by the StartNodeRequest must reach the node executor so per-device CDI flags
// and host CUDA_VISIBLE_DEVICES isolation are derived from real lease data.
func TestStartNodeForwardsAllocatedDevices(t *testing.T) {
	captured := make(chan daemon.NodeExecutionRequest, 1)
	reporter := newSignallingReporter()
	d := newDeviceDaemon(t, captured, reporter)
	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	devices := []sandboxspec.AllocatedDevice{daemonGPUDevice("0"), daemonGPUDevice("1")}
	resp, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:        "proc-dev-1",
		LeaseID:          "lease-dev-1",
		RunID:            "run-1",
		NodeAddr:         "node-1",
		Epoch:            1,
		RepoURL:          "https://example.com/repo.git",
		AllocatedDevices: devices,
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	req := <-captured
	assert.Equal(t, devices, req.AllocatedDevices)

	reporter.waitForArchiveFlush(t)
}

// TestStartNodeWithoutAllocationStaysNil keeps the additive contract: a request that carries no
// allocation must reach the executor with no allocation, so pre-065 behaviour is preserved.
func TestStartNodeWithoutAllocationStaysNil(t *testing.T) {
	captured := make(chan daemon.NodeExecutionRequest, 1)
	reporter := newSignallingReporter()
	d := newDeviceDaemon(t, captured, reporter)
	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	resp, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID: "proc-dev-1",
		LeaseID:   "lease-dev-2",
		RunID:     "run-1",
		NodeAddr:  "node-2",
		Epoch:     1,
		RepoURL:   "https://example.com/repo.git",
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	req := <-captured
	assert.Nil(t, req.AllocatedDevices)

	reporter.waitForArchiveFlush(t)
}

// TestOneShotContainerRunnerEmitsLeaseDeviceFlags pins the final argv of an ephemeral one-shot
// container: every leased NVIDIA GPU becomes one --device flag, and no allocation emits none.
func TestOneShotContainerRunnerEmitsLeaseDeviceFlags(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".git"), 0o755))

	for _, tc := range []struct {
		name    string
		devices []sandboxspec.AllocatedDevice
		want    []string
	}{
		{name: "allocated lease", devices: []sandboxspec.AllocatedDevice{daemonGPUDevice("0"), daemonGPUDevice("1")},
			want: []string{"nvidia.com/gpu=0", "nvidia.com/gpu=1"}},
		{name: "no allocation", devices: nil, want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var captured []string
			r := daemon.NewOneShotContainerRunner(tc.devices)
			r.Exec = func(_ context.Context, _ string, args []string, _ []string, _ []byte) (string, string, int, error) {
				captured = append([]string(nil), args...)
				return "", "", 0, nil
			}

			_, err := r.RunOnce(context.Background(), nibexecutor.ContainerRunRequest{
				Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
				HostWorkspaceDir: ws,
				Command:          []string{"true"},
				WorkingDir:       ".",
			})
			require.NoError(t, err)

			var got []string
			for i, arg := range captured {
				if arg == "--device" && i+1 < len(captured) {
					got = append(got, captured[i+1])
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestOneShotContainerRunnerRejectsUnsafeLeaseDeviceID proves the one-shot path reuses the same
// CDI validation as the node container rather than emitting an unvalidated selector.
func TestOneShotContainerRunnerRejectsUnsafeLeaseDeviceID(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".git"), 0o755))

	r := daemon.NewOneShotContainerRunner([]sandboxspec.AllocatedDevice{daemonGPUDevice("0;id")})
	r.Exec = func(_ context.Context, _ string, _ []string, _ []string, _ []byte) (string, string, int, error) {
		t.Fatal("an invalid device id must never reach the runtime")
		return "", "", 0, nil
	}

	_, err := r.RunOnce(context.Background(), nibexecutor.ContainerRunRequest{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		HostWorkspaceDir: ws,
		Command:          []string{"true"},
		WorkingDir:       ".",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "device")
}

// stubContainerRunner stands in for the real one-shot container so the daemon's allocation
// plumbing can be observed without a container runtime.
type stubContainerRunner struct{}

func (stubContainerRunner) RunOnce(_ context.Context, _ nibexecutor.ContainerRunRequest) (nibexecutor.ContainerRunResult, error) {
	return nibexecutor.ContainerRunResult{Stdout: `{"echo":"hello"}`}, nil
}

// TestActionOneShotResolvesAuthoritativeLease closes the action-tool path: the request carries no
// lease, so the daemon must resolve the grant from the control plane's live slot lease. The
// resolved allocation is what the one-shot runner renders as per-device CDI flags.
func TestActionOneShotResolvesAuthoritativeLease(t *testing.T) {
	reporter := newSignallingReporter()
	deviceCalls := make(chan []sandboxspec.AllocatedDevice, 4)
	reg := &leaseRegistry{}
	devices := []sandboxspec.AllocatedDevice{daemonGPUDevice("0"), daemonGPUDevice("1")}
	reg.setLeases(grantedLease("run-1", "build.step", 1, devices...))

	d := newDeviceDaemonWithOptions(t, reporter, func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
		return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
	}, daemon.Options{
		Registry: reg,
		ActionContainerRunnerFactory: func(devices []sandboxspec.AllocatedDevice) nibexecutor.ContainerRunner {
			deviceCalls <- devices
			return stubContainerRunner{}
		},
	})
	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
		RunID:          "run-1",
		HostNodeAddr:   "build.step",
		Epoch:          1,
		Action:         daemon.ActionNodeAddress{Type: "tool", Name: "greet"},
		ToolID:         "greet",
		Tool:           containerGreetTool(t),
		SandboxAddress: "tools",
		Sandbox:        sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		BundleDir:      t.TempDir(),
		WorkspaceDir:   t.TempDir(),
	})
	require.NoError(t, err)

	select {
	case got := <-deviceCalls:
		assert.Equal(t, devices, got, "the action one-shot must run with the granted lease")
	case <-time.After(30 * time.Second):
		t.Fatal("the action one-shot runner was never constructed")
	}
}

// TestActionOneShotHasNoDevicesWithoutAuthoritativeLease proves the fail-closed half: with no live
// lease for the execution the one-shot receives nothing, so a one-shot can never borrow a device.
func TestActionOneShotHasNoDevicesWithoutAuthoritativeLease(t *testing.T) {
	for _, tc := range []struct {
		name   string
		leases []registry.SlotLease
		epoch  uint64
	}{
		{name: "no leases at all"},
		{name: "successor epoch is unleased", leases: []registry.SlotLease{grantedLease("run-1", "build.step", 1, daemonGPUDevice("0"))}, epoch: 2},
		{name: "another node holds the grant", leases: []registry.SlotLease{grantedLease("run-1", "other.step", 1, daemonGPUDevice("0"))}, epoch: 1},
		{name: "another run holds the grant", leases: []registry.SlotLease{grantedLease("run-2", "build.step", 1, daemonGPUDevice("0"))}, epoch: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reporter := newSignallingReporter()
			deviceCalls := make(chan []sandboxspec.AllocatedDevice, 4)
			reg := &leaseRegistry{}
			reg.setLeases(tc.leases...)

			d := newDeviceDaemonWithOptions(t, reporter, func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
				return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
			}, daemon.Options{
				Registry: reg,
				ActionContainerRunnerFactory: func(devices []sandboxspec.AllocatedDevice) nibexecutor.ContainerRunner {
					deviceCalls <- devices
					return stubContainerRunner{}
				},
			})
			svc := &fakeService{}
			require.NoError(t, d.RegisterHandlers(svc))

			epoch := tc.epoch
			if epoch == 0 {
				epoch = 1
			}
			_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
				RunID:          "run-1",
				HostNodeAddr:   "build.step",
				Epoch:          epoch,
				Action:         daemon.ActionNodeAddress{Type: "tool", Name: "greet"},
				ToolID:         "greet",
				Tool:           containerGreetTool(t),
				SandboxAddress: "tools",
				Sandbox:        sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
				BundleDir:      t.TempDir(),
				WorkspaceDir:   t.TempDir(),
			})
			require.NoError(t, err)

			select {
			case got := <-deviceCalls:
				assert.Empty(t, got, "a one-shot must never receive a device that was not granted to its execution")
			case <-time.After(30 * time.Second):
				t.Fatal("the action one-shot runner was never constructed")
			}
		})
	}
}

// TestActionOneShotResolvesLeaseOnNonOwningWorker pins QC-009's cross-worker property: a worker
// that never observed start_node for this run still resolves the control plane's grant, so a
// dispatch that picks another healthy worker cannot lose the allocation.
func TestActionOneShotResolvesLeaseOnNonOwningWorker(t *testing.T) {
	reg := &leaseRegistry{}
	devices := []sandboxspec.AllocatedDevice{daemonGPUDevice("5")}
	reg.setLeases(grantedLease("run-1", "build.step", 1, devices...))

	owner := newSignallingReporter()
	ownerDeviceCalls := make(chan []sandboxspec.AllocatedDevice, 4)
	ownerDaemon := newDeviceDaemonWithOptions(t, owner, func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
		return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
	}, daemon.Options{
		Registry: reg,
		ActionContainerRunnerFactory: func(devices []sandboxspec.AllocatedDevice) nibexecutor.ContainerRunner {
			ownerDeviceCalls <- devices
			return stubContainerRunner{}
		},
	})
	ownerSvc := &fakeService{}
	require.NoError(t, ownerDaemon.RegisterHandlers(ownerSvc))

	// The lease-owning worker claims the node, which is the only place the grant is produced.
	_, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, ownerSvc, "start_node", daemon.StartNodeRequest{
		ProcessID:        "proc-dev-1",
		LeaseID:          "lease-cross",
		RunID:            "run-1",
		NodeAddr:         "build.step",
		Epoch:            1,
		RepoURL:          "https://example.com/repo.git",
		AllocatedDevices: devices,
	})
	require.NoError(t, err)
	owner.waitForArchiveFlush(t)

	// A different worker handles the action and has no local history for this run.
	other := newSignallingReporter()
	otherDeviceCalls := make(chan []sandboxspec.AllocatedDevice, 4)
	otherDaemon := newDeviceDaemonWithOptions(t, other, func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
		return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
	}, daemon.Options{
		Registry: reg,
		ActionContainerRunnerFactory: func(devices []sandboxspec.AllocatedDevice) nibexecutor.ContainerRunner {
			otherDeviceCalls <- devices
			return stubContainerRunner{}
		},
	})
	otherSvc := &fakeService{}
	require.NoError(t, otherDaemon.RegisterHandlers(otherSvc))

	_, err = invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, otherSvc, "execute_action", daemon.ExecuteActionRequest{
		RunID:          "run-1",
		HostNodeAddr:   "build.step",
		Epoch:          1,
		Action:         daemon.ActionNodeAddress{Type: "tool", Name: "greet"},
		ToolID:         "greet",
		Tool:           containerGreetTool(t),
		SandboxAddress: "tools",
		Sandbox:        sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		BundleDir:      t.TempDir(),
		WorkspaceDir:   t.TempDir(),
	})
	require.NoError(t, err)

	select {
	case got := <-otherDeviceCalls:
		assert.Equal(t, devices, got, "the grant must reach a one-shot dispatched to a non-owning worker")
	case <-time.After(30 * time.Second):
		t.Fatal("the action one-shot runner was never constructed")
	}
}

// containerGreetTool is the container-runtime variant of the tool fixture: the program runs inside
// the ephemeral container rather than through a host sh.
func containerGreetTool(t *testing.T) plan.ToolSpec {
	t.Helper()
	tool := hostGreetTool(t)
	tool.Program = []string{"/usr/local/bin/greet"}
	return tool
}

// probeContainerRunner returns a probe-shaped payload so the trap handler accepts the output.
type probeContainerRunner struct{}

func (probeContainerRunner) RunOnce(_ context.Context, _ nibexecutor.ContainerRunRequest) (nibexecutor.ContainerRunResult, error) {
	return nibexecutor.ContainerRunResult{Stdout: `{"status":"pending","summary":"waiting on CI"}`}, nil
}

// TestProbeOneShotResolvesAuthoritativeLease covers the trap-probe branch of the one-shot runner:
// a probe tool bound to a container sandbox must run with the node's granted allocation, resolved
// from the live lease rather than from anything cached by this daemon.
func TestProbeOneShotResolvesAuthoritativeLease(t *testing.T) {
	reporter := newSignallingReporter()
	deviceCalls := make(chan []sandboxspec.AllocatedDevice, 4)
	devices := []sandboxspec.AllocatedDevice{daemonGPUDevice("4")}
	reg := &leaseRegistry{}
	// probeTrapRequest runs as run-1/worker.build at epoch 7.
	reg.setLeases(grantedLease("run-1", "worker.build", 7, devices...))

	d := newDeviceDaemonWithOptions(t, reporter, func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
		return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
	}, daemon.Options{
		Registry: reg,
		ActionContainerRunnerFactory: func(devices []sandboxspec.AllocatedDevice) nibexecutor.ContainerRunner {
			deviceCalls <- devices
			return probeContainerRunner{}
		},
	})
	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	req := probeTrapRequest(t, containerProbeTool(t), "")
	req.Sandbox = sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"}
	req.BundleDir = t.TempDir()
	req.WorkspaceDir = t.TempDir()
	_, err := d.PollTrap(context.Background(), req)
	require.NoError(t, err)

	select {
	case got := <-deviceCalls:
		assert.Equal(t, devices, got, "the probe one-shot must run with the granted lease")
	case <-time.After(30 * time.Second):
		t.Fatal("the probe one-shot runner was never constructed")
	}
}

// TestProbeOneShotHasNoDevicesForEarlierEpoch proves the epoch fence applies to probes too: a lease
// from a previous epoch of the same node must never be reused.
func TestProbeOneShotHasNoDevicesForEarlierEpoch(t *testing.T) {
	reporter := newSignallingReporter()
	deviceCalls := make(chan []sandboxspec.AllocatedDevice, 4)
	reg := &leaseRegistry{}
	reg.setLeases(grantedLease("run-1", "worker.build", 6, daemonGPUDevice("4")))

	d := newDeviceDaemonWithOptions(t, reporter, func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
		return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
	}, daemon.Options{
		Registry: reg,
		ActionContainerRunnerFactory: func(devices []sandboxspec.AllocatedDevice) nibexecutor.ContainerRunner {
			deviceCalls <- devices
			return probeContainerRunner{}
		},
	})
	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	req := probeTrapRequest(t, containerProbeTool(t), "")
	req.Sandbox = sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"}
	req.BundleDir = t.TempDir()
	req.WorkspaceDir = t.TempDir()
	_, err := d.PollTrap(context.Background(), req)
	require.NoError(t, err)

	select {
	case got := <-deviceCalls:
		assert.Empty(t, got, "a released epoch must never lend its devices to a later epoch")
	case <-time.After(30 * time.Second):
		t.Fatal("the probe one-shot runner was never constructed")
	}
}

// containerProbeTool is the container-runtime variant of the probe fixture.
func containerProbeTool(t *testing.T) plan.ToolSpec {
	t.Helper()
	tool := hostProbeTool(t, `printf '{"status":"pending","summary":"waiting on CI"}'`)
	tool.Program = []string{"/usr/local/bin/probe"}
	return tool
}

// TestMergeCandidateUsesOnlyItsOwnClaim proves the merge one-shot never consults the node lease:
// a merge whose claim granted nothing must emit no devices even though the same run/node has a
// live GPU lease, while a merge that was granted devices forwards exactly those.
func TestMergeCandidateUsesOnlyItsOwnClaim(t *testing.T) {
	for _, tc := range []struct {
		name  string
		merge []sandboxspec.AllocatedDevice
		want  []sandboxspec.AllocatedDevice
	}{
		{name: "empty claim stays empty despite a node lease"},
		{name: "granted claim is forwarded", merge: []sandboxspec.AllocatedDevice{daemonGPUDevice("2")},
			want: []sandboxspec.AllocatedDevice{daemonGPUDevice("2")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := &leaseRegistry{}
			reg.setLeases(grantedLease("run-merge-dev", "merge.int", 1, daemonGPUDevice("0")))
			mergeRep := &fakeMergeReporter{}
			captured := make(chan []sandboxspec.AllocatedDevice, 1)

			d, err := daemon.New(daemon.Options{
				ProcessID:     "proc-merge-dev",
				AppID:         "sofa-worker-proc-merge-dev",
				Registry:      reg,
				MergeReporter: mergeRep,
				MergeExecutor: funcMergeExecutor(func(_ context.Context, req daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
					captured <- req.AllocatedDevices
					return daemon.MergeCandidateResult{
						Status:          nibexecutor.MergeStatusSucceeded,
						LatestTargetSHA: strings.Repeat("c", 40),
						MergedCommitSHA: strings.Repeat("c", 40),
					}, nil
				}),
			})
			require.NoError(t, err)
			svc := &fakeService{}
			require.NoError(t, d.RegisterHandlers(svc))

			resp, err := invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", daemon.RunMergeCandidateRequest{
				ProcessID:        "proc-merge-dev",
				RequestID:        "mreq-dev-1",
				LeaseID:          "lease-merge-dev",
				RunID:            "run-merge-dev",
				MergeNodeAddr:    "merge.int",
				Epoch:            1,
				RepoURL:          "https://example.com/repo.git",
				CandidateBranch:  "sofa/work/run-merge-dev/w1",
				AllocatedDevices: tc.merge,
			})
			require.NoError(t, err)
			assert.True(t, resp.Accepted)

			select {
			case got := <-captured:
				assert.Equal(t, tc.want, got)
			case <-time.After(30 * time.Second):
				t.Fatal("the merge candidate was never executed")
			}
		})
	}
}

// hostDeviceEnvTool reports the CUDA_VISIBLE_DEVICES the child actually observed, so the host
// action path is asserted at the subprocess boundary rather than at argv.
func hostDeviceEnvTool(t *testing.T) plan.ToolSpec {
	t.Helper()
	return plan.ToolSpec{
		ID:         "greet",
		Kind:       "external",
		Program:    []string{"/bin/sh", "-c", `printf '{"echo":"%s"}' "$CUDA_VISIBLE_DEVICES"`},
		InputType:  mustMarshalType(t, cty.EmptyObject),
		OutputType: mustMarshalType(t, cty.Object(map[string]cty.Type{"echo": cty.String})),
	}
}

// TestHostActionChildSeesLeaseDeviceEnv pins AC2.7 for Linux host actions: the child started by the
// host engine observes exactly the leased ids, and an unleased action observes an explicitly empty
// value even though the parent process advertises GPUs.
func TestHostActionChildSeesLeaseDeviceEnv(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host CUDA_VISIBLE_DEVICES isolation is Linux-only")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("host shell not available")
	}
	t.Setenv("CUDA_VISIBLE_DEVICES", "7,8,9")

	for _, tc := range []struct {
		name   string
		leases []registry.SlotLease
		want   string
	}{
		{name: "allocated", leases: []registry.SlotLease{grantedLease("run-1", "build.step", 1, daemonGPUDevice("0"), daemonGPUDevice("1"))}, want: "0,1"},
		{name: "cpu only", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CUDA_VISIBLE_DEVICES", "7,8,9")

			reporter := newSignallingReporter()
			d := newDeviceDaemonWithOptions(t, reporter, func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
				return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
			}, daemon.Options{
				Registry: productionRegistryAdapter(tc.leases...),
				DevMode:  true,
			})
			svc := &fakeService{}
			require.NoError(t, d.RegisterHandlers(svc))

			resp, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
				RunID:          "run-1",
				HostNodeAddr:   "build.step",
				Epoch:          1,
				Action:         daemon.ActionNodeAddress{Type: "tool", Name: "greet"},
				ToolID:         "greet",
				Tool:           hostDeviceEnvTool(t),
				SandboxAddress: "tools",
				Sandbox:        sandboxspec.SandboxConfig{Runtime: "host", Network: "host"},
				BundleDir:      t.TempDir(),
				WorkspaceDir:   t.TempDir(),
			})
			require.NoError(t, err)
			require.True(t, resp.Accepted)

			out := decodeActionWire(t, resp.Output)
			assert.Equal(t, tc.want, out.GetAttr("echo").AsString(),
				"the host action child must see exactly the leased devices")
		})
	}
}

// TestHostProbeChildSeesLeaseDeviceEnv pins the same boundary for trap probes, which reuse the
// action tool handler: the child reports what it observed so the assertion is made on the value the
// subprocess actually received, not on the env map the daemon built.
func TestHostProbeChildSeesLeaseDeviceEnv(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host CUDA_VISIBLE_DEVICES isolation is Linux-only")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("host shell not available")
	}

	for _, tc := range []struct {
		name   string
		leases []registry.SlotLease
		want   string
	}{
		{name: "allocated", leases: []registry.SlotLease{grantedLease("run-1", "worker.build", 7, daemonGPUDevice("4"))}, want: "4"},
		{name: "no allocation", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CUDA_VISIBLE_DEVICES", "7,8,9")

			reporter := newSignallingReporter()
			d := newDeviceDaemonWithOptions(t, reporter, func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
				return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
			}, daemon.Options{Registry: productionRegistryAdapter(tc.leases...), DevMode: true})
			svc := &fakeService{}
			require.NoError(t, d.RegisterHandlers(svc))

			tool := hostProbeTool(t, `printf '{"status":"observed","summary":"%s"}' "${CUDA_VISIBLE_DEVICES-UNSET}"`)
			req := probeTrapRequest(t, tool, "")
			req.PassOn = []string{"observed"}
			req.BundleDir = t.TempDir()
			req.WorkspaceDir = t.TempDir()

			resp, err := d.PollTrap(context.Background(), req)
			require.NoError(t, err)
			require.True(t, resp.Accepted)
			require.Equal(t, "PASS", resp.State)

			out := decodeActionWire(t, resp.Output)
			assert.Equal(t, tc.want, out.GetAttr("summary").AsString(),
				"the host probe child must see exactly the leased devices")
		})
	}
}

// TestActionOneShotFinalArgvForEpochFence asserts the final argv rather than the plumbing: an
// action whose node lease belongs to a previous epoch emits no CDI flags on its one-shot container.
func TestActionOneShotFinalArgvForEpochFence(t *testing.T) {
	reg := &leaseRegistry{}
	reg.setLeases(grantedLease("run-1", "build.step", 1, daemonGPUDevice("0"), daemonGPUDevice("1")))

	var (
		mu  sync.Mutex
		got []string
	)
	reporter := newSignallingReporter()
	d := newDeviceDaemonWithOptions(t, reporter, func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
		return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
	}, daemon.Options{
		Registry: reg,
		ActionContainerRunnerFactory: func(devices []sandboxspec.AllocatedDevice) nibexecutor.ContainerRunner {
			real := daemon.NewOneShotContainerRunner(devices)
			real.Exec = func(_ context.Context, _ string, args []string, _ []string, _ []byte) (string, string, int, error) {
				mu.Lock()
				defer mu.Unlock()
				got = append([]string(nil), args...)
				return `{"echo":"ok"}`, "", 0, nil
			}
			return real
		},
	})
	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
		RunID:          "run-1",
		HostNodeAddr:   "build.step",
		Epoch:          2,
		Action:         daemon.ActionNodeAddress{Type: "tool", Name: "greet"},
		ToolID:         "greet",
		Tool:           containerGreetTool(t),
		SandboxAddress: "tools",
		Sandbox:        sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		BundleDir:      t.TempDir(),
		WorkspaceDir:   t.TempDir(),
	})
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, got, "the one-shot container must have been launched")
	for _, arg := range got {
		assert.NotContains(t, arg, "nvidia.com/gpu=", "a released epoch must not emit CDI device flags")
	}
}

// productionRegistryAdapter is the exact adapter type the CLI wiring installs:
// NewDaprRegistryClient delegates to NewStubRegistryClient, so exercising this value exercises the
// shipped method set rather than a test-only fake.
func productionRegistryAdapter(leases ...registry.SlotLease) daemon.RegistryClient {
	return daemon.NewStubRegistryClient(&registry.ClientStub{
		ListProcesses: func(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
			return &registry.ListProcessesResp{Leases: append([]registry.SlotLease(nil), leases...)}, nil
		},
	})
}

// oneShotArgvDaemon builds a daemon whose one-shot container runs through the real
// OneShotContainerRunner with a captured argv, so assertions land on what would be executed rather
// than on an intermediate field.
func oneShotArgvDaemon(t *testing.T, reg daemon.RegistryClient, stdout string) (*daemon.WorkerDaemon, *fakeService, func() []string) {
	t.Helper()
	var (
		mu  sync.Mutex
		got []string
	)
	reporter := newSignallingReporter()
	d := newDeviceDaemonWithOptions(t, reporter, func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
		return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
	}, daemon.Options{
		Registry: reg,
		ActionContainerRunnerFactory: func(devices []sandboxspec.AllocatedDevice) nibexecutor.ContainerRunner {
			real := daemon.NewOneShotContainerRunner(devices)
			real.Exec = func(_ context.Context, _ string, args []string, _ []string, _ []byte) (string, string, int, error) {
				mu.Lock()
				defer mu.Unlock()
				got = append([]string(nil), args...)
				return stdout, "", 0, nil
			}
			return real
		},
	})
	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))
	return d, svc, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

func gpuDeviceFlags(argv []string) []string {
	var flags []string
	for _, arg := range argv {
		if strings.Contains(arg, "nvidia.com/gpu=") {
			flags = append(flags, arg)
		}
	}
	return flags
}

// TestProductionRegistryAdapterEmitsActionLeaseDeviceFlags drives the shipped registry adapter —
// not leaseRegistry — through the production one-shot path and asserts the final argv carries one
// --device flag per granted device, and none for an execution without a grant.
func TestProductionRegistryAdapterEmitsActionLeaseDeviceFlags(t *testing.T) {
	for _, tc := range []struct {
		name      string
		leases    []registry.SlotLease
		wantFlags []string
	}{
		{
			name:      "leased",
			leases:    []registry.SlotLease{grantedLease("run-1", "build.step", 1, daemonGPUDevice("0"), daemonGPUDevice("1"))},
			wantFlags: []string{"nvidia.com/gpu=0", "nvidia.com/gpu=1"},
		},
		{
			name:      "unleased",
			leases:    nil,
			wantFlags: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, svc, argv := oneShotArgvDaemon(t, productionRegistryAdapter(tc.leases...), `{"echo":"ok"}`)

			_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
				RunID:          "run-1",
				HostNodeAddr:   "build.step",
				Epoch:          1,
				Action:         daemon.ActionNodeAddress{Type: "tool", Name: "greet"},
				ToolID:         "greet",
				Tool:           containerGreetTool(t),
				SandboxAddress: "tools",
				Sandbox:        sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
				BundleDir:      t.TempDir(),
				WorkspaceDir:   t.TempDir(),
			})
			require.NoError(t, err)

			got := argv()
			require.NotEmpty(t, got, "the one-shot container must have been launched")
			assert.Equal(t, tc.wantFlags, gpuDeviceFlags(got),
				"the shipped registry adapter must deliver the granted allocation to the final argv")
		})
	}
}

// TestProductionRegistryAdapterEmitsProbeLeaseDeviceFlags is the trap-probe half of the same
// requirement: the probe runs through the handler that forwards HostEngine and Container verbatim,
// so its final argv must show the same per-device flags.
func TestProductionRegistryAdapterEmitsProbeLeaseDeviceFlags(t *testing.T) {
	for _, tc := range []struct {
		name      string
		leases    []registry.SlotLease
		wantFlags []string
	}{
		{
			name:      "leased",
			leases:    []registry.SlotLease{grantedLease("run-1", "worker.build", 7, daemonGPUDevice("4"))},
			wantFlags: []string{"nvidia.com/gpu=4"},
		},
		{
			name:      "unleased",
			leases:    nil,
			wantFlags: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _, argv := oneShotArgvDaemon(t, productionRegistryAdapter(tc.leases...),
				`{"status":"pending","summary":"waiting on CI"}`)

			req := probeTrapRequest(t, containerProbeTool(t), "")
			req.Sandbox = sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"}
			req.BundleDir = t.TempDir()
			req.WorkspaceDir = t.TempDir()
			_, err := d.PollTrap(context.Background(), req)
			require.NoError(t, err)

			got := argv()
			require.NotEmpty(t, got, "the probe one-shot container must have been launched")
			assert.Equal(t, tc.wantFlags, gpuDeviceFlags(got),
				"the shipped registry adapter must deliver the granted allocation to the probe argv")
		})
	}
}

// TestProductionRegistryAdapterWithoutListerCapabilityFailsClosed proves the adapter degrades
// safely when the underlying stub has no ListProcesses implementation (for example a nil Dapr
// client): the one-shot receives no devices, rather than panicking or inheriting an allocation.
func TestProductionRegistryAdapterWithoutListerCapabilityFailsClosed(t *testing.T) {
	reg := daemon.NewDaprRegistryClient(nil)
	_, svc, argv := oneShotArgvDaemon(t, reg, `{"echo":"ok"}`)

	_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
		RunID:          "run-1",
		HostNodeAddr:   "build.step",
		Epoch:          1,
		Action:         daemon.ActionNodeAddress{Type: "tool", Name: "greet"},
		ToolID:         "greet",
		Tool:           containerGreetTool(t),
		SandboxAddress: "tools",
		Sandbox:        sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		BundleDir:      t.TempDir(),
		WorkspaceDir:   t.TempDir(),
	})
	require.NoError(t, err)

	got := argv()
	require.NotEmpty(t, got, "the one-shot container must have been launched")
	assert.Empty(t, gpuDeviceFlags(got), "a registry without the lease view must grant nothing")
}

// TestOneShotWithoutLeaseViewWarnsOncePerRun proves the degradation is reported rather than
// silent: a registry adapter that cannot serve ListProcesses must warn, so an operator can see
// that one-shots are running without device isolation instead of assuming the lease was empty.
func TestOneShotWithoutLeaseViewWarnsOncePerRun(t *testing.T) {
	var (
		mu       sync.Mutex
		warnings []string
	)
	reporter := newSignallingReporter()
	d := newDeviceDaemonWithOptions(t, reporter, func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
		return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
	}, daemon.Options{
		Registry: daemon.NewDaprRegistryClient(nil),
		Warnf: func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			warnings = append(warnings, fmt.Sprintf(format, args...))
		},
		ActionContainerRunnerFactory: func([]sandboxspec.AllocatedDevice) nibexecutor.ContainerRunner {
			return stubContainerRunner{}
		},
	})
	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
		RunID:          "run-1",
		HostNodeAddr:   "build.step",
		Epoch:          3,
		Action:         daemon.ActionNodeAddress{Type: "tool", Name: "greet"},
		ToolID:         "greet",
		Tool:           containerGreetTool(t),
		SandboxAddress: "tools",
		Sandbox:        sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		BundleDir:      t.TempDir(),
		WorkspaceDir:   t.TempDir(),
	})
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, warnings, "a missing lease view must be reported")
	assert.Contains(t, strings.Join(warnings, "\n"), "ListProcesses",
		"the warning must name the missing capability")
	assert.Contains(t, strings.Join(warnings, "\n"), "run-1/build.step",
		"the warning must identify the affected execution")
}

// TestListSlotLeasesFailsClosedWithoutClient pins the shared reader both production adapters call:
// no Dapr client must be an explicit error, never a panic and never an empty lease table.
func TestListSlotLeasesFailsClosedWithoutClient(t *testing.T) {
	resp, err := daemon.ListSlotLeases(context.Background(), nil, &registry.ListProcessesReq{})
	require.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "ListProcesses")
}
