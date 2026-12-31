// Package conformance defines reusable test fixtures and verifiers for nib
// executors and terminal notifiers.
package conformance

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

// ExecutorFactory constructs an isolated fixture and registers fallback cleanup
// with t.Cleanup. The verifier may construct a fresh fixture for each case.
type ExecutorFactory func(t *testing.T) ExecutorFixture

// ExecutorFixture adapts the public interaction and task execution boundaries
// to independently observed outputs. Register cleanup even for broken calls.
type ExecutorFixture struct {
	// InteractTask uses the supplied client as the ordinary caller client. The
	// stream must outlive its Timeout without discarding context cancellation.
	InteractTask func(context.Context, *http.Client, *worker.InteractTaskReq, func(executor.InteractEvent) error) (*worker.InteractTaskResp, error)
	// Interaction addresses an active task and emits a nonterminal frame before
	// waiting for FinishInteraction or context cancellation.
	Interaction worker.InteractTaskReq
	// FinishInteraction releases the backend to emit two ordered delta frames
	// (JSON strings "late one" and "late two") followed by a terminal frame
	// for the same interaction. It must be safe to call again during cleanup.
	FinishInteraction func()
	// Resources reports independently observed task-owned goroutines and handles.
	Resources func() Resources

	// ExecuteTask accepts raw requests at the validation boundary. TaskInput is
	// valid and exercises a child failure that produces logs, a receipt, and an
	// error. Drive sentinel values into those sinks through a trusted probe; the
	// actual child must not inherit NIB_CONFORMANCE_{TOKEN,API_KEY,SECRET}.
	ExecuteTask func(context.Context, json.RawMessage) (*task.TerminalReceipt, error)
	TaskInput   json.RawMessage
	// ChildLaunches reports the cumulative launch count. ChildEnvironment
	// reports the effective environment of the most recent child launch; the
	// suite reads it after each execution. Preserve NIB_CONFORMANCE_PLAIN,
	// which the suite sets as a nonsecret control. Logs returns combined log bytes.
	ChildLaunches    func() int
	ChildEnvironment func() []string
	Logs             func() []byte
}

// Resources counts work owned by an individual interaction.
type Resources struct {
	Goroutines int
	Handles    int
}

// NotifierFactory constructs an isolated fixture and registers any cleanup.
type NotifierFactory func(t *testing.T) NotifierFixture

// NotifierFixture adapts a terminal callback and an independent effects sink.
type NotifierFixture struct {
	// Notify matches the terminal hook on the generated TaskActor.
	Notify func(task.TerminalReceipt, model.OwnerRef)
	// Activate seeds a running task for the specified owner and generation.
	// A newer generation becomes current for that owner without requiring a
	// prior Notify call for the older task. IDs are derived with model.TaskID.
	Activate func(owner model.OwnerRef, taskID string, generation uint64)
	// Snapshot returns a detached view keyed by task ID, after all side effects
	// of the preceding notifications have settled for the given owner.
	Snapshot func(model.OwnerRef) map[string]TaskObservation
}

// TaskObservation reports the current generation and status along with the
// actual terminal side effect count for that generation.
type TaskObservation struct {
	Generation      uint64
	Status          model.TaskStatus
	TerminalEffects int
}

const conformanceDefaultTimeout = 10 * time.Second

type suiteOptions struct{ timeout time.Duration }

// Option configures a verifier.
type Option func(*suiteOptions)

// WithTimeout sets the bound for waiting for probe progress or cleanup.
func WithTimeout(timeout time.Duration) Option {
	return func(o *suiteOptions) { o.timeout = timeout }
}

func resolveOptions(opts []Option) suiteOptions {
	options := suiteOptions{timeout: conformanceDefaultTimeout}
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	if options.timeout <= 0 {
		options.timeout = conformanceDefaultTimeout
	}
	return options
}

// VerifyExecutor checks the streaming, cleanup, environment and failure contracts.
func VerifyExecutor(t *testing.T, factory ExecutorFactory, opts ...Option) {
	t.Helper()
	if factory == nil {
		t.Fatal("conformance: nil executor factory")
	}
	options := resolveOptions(opts)
	t.Run("streaming", func(t *testing.T) {
		verifyExecutorStreaming(t, factory(t), options)
	})
	t.Run("cancellation", func(t *testing.T) {
		verifyExecutorCancellation(t, factory(t), options)
	})
	t.Run("secrets", func(t *testing.T) {
		verifyExecutorSecrets(t, factory(t))
	})
	t.Run("invalid_input", func(t *testing.T) {
		verifyExecutorInvalidInput(t, factory(t))
	})
}

// VerifyTerminalNotifier checks terminal delivery and task fencing contracts.
func VerifyTerminalNotifier(t *testing.T, factory NotifierFactory, opts ...Option) {
	t.Helper()
	if factory == nil {
		t.Fatal("conformance: nil notifier factory")
	}
	options := resolveOptions(opts)
	t.Run("sequential_duplicates", func(t *testing.T) {
		verifyNotifierSequentialDuplicates(t, factory(t))
	})
	t.Run("concurrent_duplicates", func(t *testing.T) {
		verifyNotifierConcurrentDuplicates(t, factory(t), options)
	})
	t.Run("unknown_task", func(t *testing.T) {
		verifyNotifierUnknownTask(t, factory(t))
	})
	t.Run("stale_generation", func(t *testing.T) {
		verifyNotifierStaleGeneration(t, factory(t))
	})
}
