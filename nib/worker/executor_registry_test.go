package worker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type dynamicExecutorRegistry struct {
	mu       sync.RWMutex
	names    []string
	closed   int
	closeErr error
}

func (r *dynamicExecutorRegistry) set(names []string) {
	r.mu.Lock()
	r.names = append([]string(nil), names...)
	r.mu.Unlock()
}

func (r *dynamicExecutorRegistry) SupportedExecutors() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.names...)
}

func (r *dynamicExecutorRegistry) Lookup(name string) (executor.TaskExecutor, bool) {
	for _, candidate := range r.SupportedExecutors() {
		if candidate == name {
			return r, true
		}
	}
	return nil, false
}

func (r *dynamicExecutorRegistry) Execute(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
	return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
}

func (r *dynamicExecutorRegistry) Close(context.Context) error {
	r.mu.Lock()
	r.closed++
	err := r.closeErr
	r.mu.Unlock()
	return err
}

func (r *dynamicExecutorRegistry) closeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

type trackingWorkerRegistry struct {
	mu          sync.Mutex
	interval    time.Duration
	registerErr error
	regCh       chan []string
	registries  [][]string
}

func (r *trackingWorkerRegistry) RegisterProcess(_ context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	names := append([]string(nil), req.SupportedExecutors...)
	r.mu.Lock()
	r.registries = append(r.registries, names)
	ch := r.regCh
	err := r.registerErr
	interval := r.interval
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if ch != nil {
		ch <- names
	}
	return &registry.RegisterProcessResp{
		Registered:          true,
		Status:              registry.StatusHealthy,
		HeartbeatIntervalMs: interval.Milliseconds(),
	}, nil
}

func (r *trackingWorkerRegistry) Heartbeat(context.Context, *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return &registry.HeartbeatResp{Status: registry.StatusHealthy}, nil
}

func (r *trackingWorkerRegistry) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{Status: registry.StatusSuspect}, nil
}

func TestTaskWorkerReregistersWhenExecutorSetChangesAndClosesOnStop(t *testing.T) {
	registryClient := &trackingWorkerRegistry{
		interval: 10 * time.Millisecond,
		regCh:    make(chan []string, 8),
	}
	execRegistry := &dynamicExecutorRegistry{names: []string{"a.exec"}}
	w, err := NewTaskWorker(Options{
		ProcessID:         "proc-1",
		AppID:             "app-1",
		Executors:         execRegistry,
		HeartbeatInterval: 10 * time.Millisecond,
		Registry:          registryClient,
		Tasks:             &fakeTasks{},
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.Start(ctx) }()

	assert.Equal(t, []string{"a.exec"}, receiveExecutorRegistration(t, registryClient.regCh))

	execRegistry.set([]string{"a.exec", "b.exec"})
	assert.Equal(t, []string{"a.exec", "b.exec"}, receiveExecutorRegistration(t, registryClient.regCh))

	execRegistry.set([]string{"a.exec"})
	assert.Equal(t, []string{"a.exec"}, receiveExecutorRegistration(t, registryClient.regCh))

	w.Stop()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not stop")
	}
	assert.Equal(t, 1, execRegistry.closeCount())
	w.Stop()
	assert.Equal(t, 1, execRegistry.closeCount(), "Stop must be idempotent")
}

func TestTaskWorkerStartRegistrationFailureClosesExecutors(t *testing.T) {
	registryClient := &trackingWorkerRegistry{registerErr: errors.New("registry unavailable")}
	execRegistry := &dynamicExecutorRegistry{names: []string{"a.exec"}}
	w, err := NewTaskWorker(Options{
		ProcessID: "proc-1",
		AppID:     "app-1",
		Executors: execRegistry,
		Registry:  registryClient,
		Tasks:     &fakeTasks{},
	})
	require.NoError(t, err)

	err = w.Start(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "registry unavailable")
	assert.Equal(t, 1, execRegistry.closeCount())
}

func TestHeartbeatProbesLivenessBeforeExecutorRefresh(t *testing.T) {
	cases := []struct {
		name             string
		initialExecutors []string
		initialRegister  bool
		nextExecutors    []string
	}{
		{
			name:             "retired identity",
			initialExecutors: []string{"a.exec", "plugin.exec"},
			initialRegister:  true,
			nextExecutors:    []string{"a.exec"},
		},
		{
			name:          "unknown identity",
			nextExecutors: []string{"a.exec"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := &fakeRegistry{}
			heartbeatCalls := 0
			reg.heartbeat = func(int, *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
				heartbeatCalls++
				return &registry.HeartbeatResp{Status: registry.StatusDead, FenceRequired: true}, nil
			}
			execRegistry := &dynamicExecutorRegistry{names: append([]string(nil), tc.initialExecutors...)}
			w, err := NewTaskWorker(Options{
				ProcessID: "proc-1",
				AppID:     "app-1",
				Executors: execRegistry,
				Registry:  reg,
				Tasks:     &fakeTasks{},
			})
			require.NoError(t, err)
			if tc.initialRegister {
				_, err = w.RegisterOnce(context.Background())
				require.NoError(t, err)
			}

			execRegistry.set(tc.nextExecutors)
			require.NoError(t, w.heartbeatOnce(context.Background()))

			assert.Equal(t, 1, heartbeatCalls, "liveness must be probed before refreshing executors")
			assert.NotEqual(t, "proc-1", w.ProcessID(), "a fenced identity must rotate")
			reg.mu.Lock()
			defer reg.mu.Unlock()
			require.NotEmpty(t, reg.regs)
			last := reg.regs[len(reg.regs)-1]
			assert.Equal(t, w.ProcessID(), last.ProcessID)
			assert.Equal(t, tc.nextExecutors, last.SupportedExecutors)
			if tc.initialRegister {
				require.Len(t, reg.regs, 2)
				assert.Equal(t, "proc-1", reg.regs[0].ProcessID)
			} else {
				require.Len(t, reg.regs, 1)
			}
		})
	}
}

func receiveExecutorRegistration(t *testing.T, ch <-chan []string) []string {
	t.Helper()
	select {
	case names := <-ch:
		return names
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for worker registration")
		return nil
	}
}
