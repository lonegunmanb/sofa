package executor

import (
	"context"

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
