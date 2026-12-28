package executor

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// ExecutorRegistry is the worker-facing dispatcher boundary. BuiltinExecutor
// and external process executors both satisfy it; the worker advertises only
// the executors reported by live sources.
type ExecutorRegistry interface {
	SupportedExecutors() []string
	Lookup(name string) (TaskExecutor, bool)
	Execute(ctx context.Context, task AssignedTask, rt Runtime) (Outcome, error)
}

// ExecutorCloser is optionally implemented by executor registries that own
// external resources such as plugin subprocesses.
type ExecutorCloser interface {
	Close(ctx context.Context) error
}

// EmergencyCleaner is optionally implemented by executors that can force-kill
// lingering workload containers/process groups during Priority #2 E-Stop cleanup.
type EmergencyCleaner interface {
	EmergencyCleanup(ctx context.Context) int
}

// CompositeExecutor aggregates multiple executor sources in priority order.
type CompositeExecutor struct {
	mu      sync.RWMutex
	sources []ExecutorRegistry
}

// NewCompositeExecutor builds an ordered executor dispatcher from sources.
func NewCompositeExecutor(sources ...ExecutorRegistry) *CompositeExecutor {
	composite := &CompositeExecutor{}
	for _, source := range sources {
		if source == nil {
			continue
		}
		composite.sources = append(composite.sources, source)
	}
	return composite
}

func (c *CompositeExecutor) snapshot() []ExecutorRegistry {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]ExecutorRegistry(nil), c.sources...)
}

// SupportedExecutors returns the sorted, deduplicated union of live executors.
func (c *CompositeExecutor) SupportedExecutors() []string {
	seen := make(map[string]struct{})
	for _, source := range c.snapshot() {
		for _, name := range source.SupportedExecutors() {
			trimmed := strings.TrimSpace(name)
			if trimmed != "" {
				seen[trimmed] = struct{}{}
			}
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Lookup returns the first source that currently serves the named executor.
func (c *CompositeExecutor) Lookup(name string) (TaskExecutor, bool) {
	for _, source := range c.snapshot() {
		if exec, ok := source.Lookup(name); ok {
			return exec, true
		}
	}
	return nil, false
}

// ExecutorSchemas returns schemas for the first source that owns each
// executor name, matching Lookup and Execute precedence.
func (c *CompositeExecutor) ExecutorSchemas() []ExecutorSchema {
	if c == nil {
		return nil
	}
	sources := c.snapshot()
	ownerByExecutor := ownerIndexes(sources)
	seen := make(map[schemaKey]struct{})
	var out []ExecutorSchema
	for index, source := range sources {
		provider, ok := source.(SchemaProvider)
		if !ok || provider == nil {
			continue
		}
		for _, raw := range provider.ExecutorSchemas() {
			schema, key, valid := normalizeSchemaIdentity(raw)
			owner, owned := ownerByExecutor[key.executor]
			if !valid || !owned || owner != index {
				continue
			}
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, schema)
		}
	}
	sortExecutorSchemas(out)
	return out
}

func ownerIndexes(sources []ExecutorRegistry) map[string]int {
	owners := make(map[string]int)
	for index, source := range sources {
		for _, rawName := range source.SupportedExecutors() {
			name := strings.TrimSpace(rawName)
			if name == "" {
				continue
			}
			if _, exists := owners[name]; !exists {
				owners[name] = index
			}
		}
	}
	return owners
}

// Execute dispatches the task to the first source that claims the executor and
// falls through when a live plugin vanished before accepting the call.
func (c *CompositeExecutor) Execute(ctx context.Context, task AssignedTask, rt Runtime) (Outcome, error) {
	name := task.Spec.Executor
	var lastUnknown error
	for _, source := range c.snapshot() {
		if _, ok := source.Lookup(name); !ok {
			continue
		}
		outcome, err := source.Execute(ctx, task, rt)
		if err == nil || !errors.Is(err, ErrUnknownExecutor) {
			return outcome, err
		}
		lastUnknown = err
	}
	if lastUnknown != nil {
		return Outcome{}, lastUnknown
	}
	return Outcome{}, fmt.Errorf("%w: %q", ErrUnknownExecutor, name)
}

// Close closes every source that owns external resources.
// EmergencyCleanup forwards E-Stop workload cleanup to every source that supports it.
func (c *CompositeExecutor) EmergencyCleanup(ctx context.Context) int {
	killed := 0
	for _, source := range c.snapshot() {
		cleaner, ok := source.(EmergencyCleaner)
		if !ok {
			continue
		}
		killed += cleaner.EmergencyCleanup(ctx)
	}
	return killed
}

func (c *CompositeExecutor) Close(ctx context.Context) error {
	var errs []error
	for _, source := range c.snapshot() {
		closer, ok := source.(ExecutorCloser)
		if !ok {
			continue
		}
		if err := closer.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
