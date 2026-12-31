// Package conformance defines reusable test fixtures for nib executors and
// terminal notifiers. The verifiers are pending implementation.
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

type suiteOptions struct{ timeout time.Duration }

// Option configures a verifier.
type Option func(*suiteOptions)

// WithTimeout sets the bound for waiting for probe progress or cleanup.
func WithTimeout(timeout time.Duration) Option {
	return func(o *suiteOptions) { o.timeout = timeout }
}

// VerifyExecutor checks the streaming, cleanup, environment and failure contracts.
// Planned subtests: streaming, cancellation, secrets, and invalid_input.
func VerifyExecutor(t *testing.T, factory ExecutorFactory, opts ...Option) {
	t.Helper()
	_ = factory(t)
	// PENDING_IMPL: run the executor contract probes and report violations.
	t.Skip("pending implementation in next worker")
}

// VerifyTerminalNotifier checks terminal delivery and task fencing contracts.
// Planned subtests: sequential_duplicates, concurrent_duplicates, unknown_task,
// and stale_generation.
func VerifyTerminalNotifier(t *testing.T, factory NotifierFactory, opts ...Option) {
	t.Helper()
	_ = factory(t)
	// PENDING_IMPL: exercise sequential/concurrent duplicates, stale and unknown deliveries.
	t.Skip("pending implementation in next worker")
}
