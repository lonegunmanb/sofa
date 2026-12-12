package executor

import (
	"context"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/redact"
)

// secretRedactorKey scopes the per-execution secret redactor on the execution context, so the
// single trusted checkpoint writer can scrub agent-authored diary text before it is persisted.
type secretRedactorKey struct{}

// WithSecretRedactor attaches the execution redactor to ctx. A nil redactor leaves ctx untouched.
func WithSecretRedactor(ctx context.Context, r *redact.Redactor) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, secretRedactorKey{}, r)
}

// SecretRedactorFromContext returns the redactor attached by WithSecretRedactor, if any.
func SecretRedactorFromContext(ctx context.Context) *redact.Redactor {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(secretRedactorKey{}).(*redact.Redactor)
	return r
}

// taskBlobStoreKey scopes the per-task blob store on the execution context so the node executor
// and artifact service resolve the compute-plane store instead of a process-global one.
type taskBlobStoreKey struct{}

// WithTaskBlobStore attaches the per-task blob store to ctx. A nil store leaves ctx untouched.
func WithTaskBlobStore(ctx context.Context, store blob.Store) context.Context {
	if store == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, taskBlobStoreKey{}, store)
}

// TaskBlobStoreFromContext returns the per-task blob store attached to ctx, if any.
func TaskBlobStoreFromContext(ctx context.Context) (blob.Store, bool) {
	if ctx == nil {
		return nil, false
	}
	store, ok := ctx.Value(taskBlobStoreKey{}).(blob.Store)
	if !ok || store == nil {
		return nil, false
	}
	return store, true
}
