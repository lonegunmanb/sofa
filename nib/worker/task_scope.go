package worker

import "context"

// TaskAssignmentScope identifies the active task assignment a per-task blob
// store is bound to. Host adapters use it to reject stale generation/attempt
// object keys without changing the TaskBlobStore resolver signature.
type TaskAssignmentScope struct {
	Generation uint64
	Attempt    uint64
	LeaseID    string
}

type taskAssignmentScopeKey struct{}

func contextWithTaskAssignmentScope(ctx context.Context, generation, attempt uint64, leaseID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, taskAssignmentScopeKey{}, TaskAssignmentScope{
		Generation: generation,
		Attempt:    attempt,
		LeaseID:    leaseID,
	})
}

// TaskAssignmentScopeFromContext returns the active assignment scope attached
// by the task runtime when resolving a per-task blob store.
func TaskAssignmentScopeFromContext(ctx context.Context) (TaskAssignmentScope, bool) {
	if ctx == nil {
		return TaskAssignmentScope{}, false
	}
	scope, ok := ctx.Value(taskAssignmentScopeKey{}).(TaskAssignmentScope)
	return scope, ok
}
