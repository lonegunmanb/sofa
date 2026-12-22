package executor

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/model"
)

var (
	// ErrBlankExecutorName rejects an executor registration without a name.
	ErrBlankExecutorName = errors.New("executor: executor name is required")
	// ErrNilExecutor rejects a nil TaskExecutor registration.
	ErrNilExecutor = errors.New("executor: executor is nil")
	// ErrDuplicateExecutor rejects a second registration of the same name.
	ErrDuplicateExecutor = errors.New("executor: executor already registered")
	// ErrUnknownExecutor reports a task naming an executor this registry does not serve.
	ErrUnknownExecutor = errors.New("executor: unknown executor")
)

// BuiltinExecutor is the in-process executor registry. Its SupportedExecutors
// list is the single truthful source of worker advertising: only executors that
// completed Register appear there.
type BuiltinExecutor struct {
	mu        sync.RWMutex
	executors map[string]TaskExecutor
}

// NewBuiltinExecutor returns an empty executor registry.
func NewBuiltinExecutor() *BuiltinExecutor {
	return &BuiltinExecutor{executors: make(map[string]TaskExecutor)}
}

// Register adds one executor under its exact supported name.
func (b *BuiltinExecutor) Register(name string, exec TaskExecutor) error {
	if b == nil {
		return errors.New("executor: builtin executor registry is nil")
	}
	normalized := strings.TrimSpace(name)
	if normalized == "" {
		return ErrBlankExecutorName
	}
	if isNilTaskExecutor(exec) {
		return fmt.Errorf("%w: %s", ErrNilExecutor, normalized)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.executors[normalized]; exists {
		return fmt.Errorf("%w: %s", ErrDuplicateExecutor, normalized)
	}
	b.executors[normalized] = exec
	return nil
}

func isNilTaskExecutor(exec TaskExecutor) bool {
	if exec == nil {
		return true
	}
	value := reflect.ValueOf(exec)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	case reflect.UnsafePointer:
		return value.Pointer() == 0
	default:
		return false
	}
}

// SupportedExecutors returns the sorted names of executors that actually
// completed in-process registration.
func (b *BuiltinExecutor) SupportedExecutors() []string {
	if b == nil {
		return []string{}
	}
	b.mu.RLock()
	names := make([]string, 0, len(b.executors))
	for name := range b.executors {
		names = append(names, name)
	}
	b.mu.RUnlock()
	sort.Strings(names)
	return names
}

// Lookup returns the registered executor for name.
func (b *BuiltinExecutor) Lookup(name string) (TaskExecutor, bool) {
	if b == nil {
		return nil, false
	}
	b.mu.RLock()
	exec, ok := b.executors[name]
	b.mu.RUnlock()
	return exec, ok
}

// Execute dispatches task to the executor named by task.Spec.Executor.
func (b *BuiltinExecutor) Execute(ctx context.Context, task AssignedTask, rt Runtime) (Outcome, error) {
	exec, ok := b.Lookup(task.Spec.Executor)
	if !ok {
		return Outcome{}, fmt.Errorf("%w: %q", ErrUnknownExecutor, task.Spec.Executor)
	}
	return exec.Execute(ctx, task, rt)
}

// EmergencyCleanup forwards E-Stop workload cleanup to registered executors that support it.
func (b *BuiltinExecutor) EmergencyCleanup(ctx context.Context) int {
	if b == nil {
		return 0
	}
	b.mu.RLock()
	sources := make([]TaskExecutor, 0, len(b.executors))
	for _, exec := range b.executors {
		sources = append(sources, exec)
	}
	b.mu.RUnlock()
	killed := 0
	for _, source := range sources {
		if cleaner, ok := source.(EmergencyCleaner); ok {
			killed += cleaner.EmergencyCleanup(ctx)
		}
	}
	return killed
}

// ValidateOutcome checks that an executor produced a terminal outcome or the
// resumable WAITING_HUMAN handoff.
func ValidateOutcome(outcome Outcome) error {
	switch outcome.Status {
	case model.TaskStatusSucceeded, model.TaskStatusFailed, model.TaskStatusCanceled, model.TaskStatusWaitingHuman:
		return nil
	default:
		return fmt.Errorf("executor: outcome status %q is not a terminal or handoff status", outcome.Status)
	}
}
