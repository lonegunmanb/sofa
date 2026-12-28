package process

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	defaultHandshakeTimeout = 5 * time.Second
	defaultShutdownTimeout  = 5 * time.Second
)

var (
	// ErrClosed reports an operation attempted on a closed ProcessExecutor.
	ErrClosed = errors.New("process executor: closed")
	// ErrPluginExited reports that a plugin process vanished while a task was active.
	ErrPluginExited = errors.New("process executor: plugin exited")
)

// PluginConfig describes one locally launched executor plugin process.
type PluginConfig struct {
	Name             string
	Command          string
	Args             []string
	Env              map[string]string
	HandshakeTimeout time.Duration
}

// Config configures a ProcessExecutor and its local plugin transports.
type Config struct {
	Plugins          []PluginConfig
	SocketDir        string
	HandshakeTimeout time.Duration
	ShutdownTimeout  time.Duration
	HostName         string
	HostVersion      string
}

// ProcessExecutor launches local plugin processes over UDS (or loopback TCP),
// proves capabilities with Handshake, and exposes only live plugins.
type ProcessExecutor struct {
	mu      sync.RWMutex
	cfg     Config
	plugins []*pluginInstance
	closed  bool
}

// New validates config and prepares an unstarted ProcessExecutor.
func New(cfg Config) (*ProcessExecutor, error) {
	for index, plugin := range cfg.Plugins {
		if strings.TrimSpace(plugin.Command) == "" {
			return nil, fmt.Errorf("process executor: plugin %d command is required", index)
		}
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = defaultHandshakeTimeout
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = defaultShutdownTimeout
	}
	if strings.TrimSpace(cfg.HostName) == "" {
		cfg.HostName = "nib-worker"
	}
	if strings.TrimSpace(cfg.HostVersion) == "" {
		cfg.HostVersion = "stage13"
	}
	return &ProcessExecutor{cfg: cfg}, nil
}

// Start launches every configured plugin independently. Failure of one plugin
// is returned joined but never prevents surviving plugins from being served.
func (p *ProcessExecutor) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return ErrClosed
	}
	configs := append([]PluginConfig(nil), p.cfg.Plugins...)
	p.mu.Unlock()

	var errs []error
	for _, cfg := range configs {
		inst, err := startPlugin(ctx, cfg, p.optionsFor(cfg))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := p.attach(inst); err != nil {
			inst.terminate()
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (p *ProcessExecutor) optionsFor(cfg PluginConfig) pluginOptions {
	timeout := cfg.HandshakeTimeout
	if timeout <= 0 {
		timeout = p.cfg.HandshakeTimeout
	}
	return pluginOptions{
		socketDir:        p.cfg.SocketDir,
		handshakeTimeout: timeout,
		shutdownTimeout:  p.cfg.ShutdownTimeout,
		hostName:         p.cfg.HostName,
		hostVersion:      p.cfg.HostVersion,
		onDead:           p.removePlugin,
	}
}

func (p *ProcessExecutor) attach(inst *pluginInstance) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrClosed
	}
	if !inst.alive() {
		return fmt.Errorf("process executor: plugin %q exited immediately after handshake", inst.name())
	}
	p.plugins = append(p.plugins, inst)
	return nil
}

func (p *ProcessExecutor) removePlugin(target *pluginInstance) {
	p.mu.Lock()
	for index, inst := range p.plugins {
		if inst == target {
			p.plugins = append(p.plugins[:index], p.plugins[index+1:]...)
			break
		}
	}
	p.mu.Unlock()
}

func (p *ProcessExecutor) snapshotPlugins() []*pluginInstance {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]*pluginInstance(nil), p.plugins...)
}

// SupportedExecutors returns the sorted, deduplicated union of executors proven
// by live plugin handshakes.
func (p *ProcessExecutor) SupportedExecutors() []string {
	seen := make(map[string]struct{})
	for _, inst := range p.snapshotPlugins() {
		if !inst.alive() {
			continue
		}
		for _, name := range inst.executors {
			seen[name] = struct{}{}
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Lookup returns a live plugin that advertised name.
func (p *ProcessExecutor) Lookup(name string) (executor.TaskExecutor, bool) {
	for _, inst := range p.snapshotPlugins() {
		if inst.supports(name) {
			return inst, true
		}
	}
	return nil, false
}

// ExecutorSchemas returns normalized schemas from live plugins, honoring the
// same executor-owner precedence as Lookup and Execute.
func (p *ProcessExecutor) ExecutorSchemas() []executor.ExecutorSchema {
	if p == nil {
		return nil
	}
	alive := p.alivePlugins()
	owners := make(map[string]int)
	for index, inst := range alive {
		for _, name := range inst.executors {
			if _, exists := owners[name]; !exists {
				owners[name] = index
			}
		}
	}
	seen := make(map[schemaIdentity]struct{})
	var out []executor.ExecutorSchema
	for index, inst := range alive {
		for _, raw := range executor.CloneExecutorSchemas(inst.schemas) {
			service := strings.TrimSpace(raw.Service)
			execName := strings.TrimSpace(raw.Executor)
			if service == "" || execName == "" || strings.EqualFold(service, "nib") {
				continue
			}
			if owners[execName] != index {
				continue
			}
			key := schemaIdentity{service: service, executor: execName}
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}
			raw.Service = service
			raw.Executor = execName
			out = append(out, raw)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Service != out[j].Service {
			return out[i].Service < out[j].Service
		}
		return out[i].Executor < out[j].Executor
	})
	return out
}

type schemaIdentity struct {
	service  string
	executor string
}

func (p *ProcessExecutor) alivePlugins() []*pluginInstance {
	plugins := p.snapshotPlugins()
	alive := make([]*pluginInstance, 0, len(plugins))
	for _, inst := range plugins {
		if inst.alive() {
			alive = append(alive, inst)
		}
	}
	return alive
}

// Execute dispatches task to the live plugin advertising task.Spec.Executor.
func (p *ProcessExecutor) Execute(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	impl, ok := p.Lookup(task.Spec.Executor)
	if !ok {
		return executor.Outcome{}, fmt.Errorf("%w: %q", executor.ErrUnknownExecutor, task.Spec.Executor)
	}
	return impl.Execute(ctx, task, rt)
}

// Close stops and reaps every plugin process. It is safe to call repeatedly.
func (p *ProcessExecutor) Close(ctx context.Context) error {
	if p == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	p.closed = true
	plugins := append([]*pluginInstance(nil), p.plugins...)
	p.plugins = nil
	p.mu.Unlock()
	var errs []error
	for _, inst := range plugins {
		if err := inst.stop(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
