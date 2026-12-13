package executor_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/redact"
)

// fakeStore only needs to be a distinct non-nil blob.Store value; the embedded nil interface
// satisfies the method set and no method is ever called.
type fakeStore struct {
	blob.Store
	tag string
}

var _ blob.Store = fakeStore{}

func TestSecretRedactorContextRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	assert.Nil(t, executor.SecretRedactorFromContext(ctx), "an unset context yields no redactor")

	redactor := redact.New([]string{"supersecret"})
	ctx = executor.WithSecretRedactor(ctx, redactor)
	require.Same(t, redactor, executor.SecretRedactorFromContext(ctx))

	assert.Nil(t, executor.SecretRedactorFromContext(nil), "a nil context is safe") //nolint:staticcheck // nil context is the contract under test
}

func TestWithSecretRedactorNilLeavesContextUntouched(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	assert.Equal(t, ctx, executor.WithSecretRedactor(ctx, nil))
	assert.Nil(t, executor.SecretRedactorFromContext(executor.WithSecretRedactor(ctx, nil)))
}

func TestTaskBlobStoreContextRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, ok := executor.TaskBlobStoreFromContext(ctx)
	assert.False(t, ok)
	assert.Nil(t, store)

	want := fakeStore{tag: "per-task"}
	ctx = executor.WithTaskBlobStore(ctx, want)
	got, ok := executor.TaskBlobStoreFromContext(ctx)
	require.True(t, ok)
	require.NotNil(t, got)
	assert.Equal(t, "per-task", got.(fakeStore).tag, "the exact per-task store is returned")
}

func TestTaskBlobStoreHelpersHandleNil(t *testing.T) {
	t.Parallel()

	// A nil store is never attached, so a process-global store can never be shadowed by nil.
	ctx := executor.WithTaskBlobStore(context.Background(), nil)
	_, ok := executor.TaskBlobStoreFromContext(ctx)
	assert.False(t, ok)

	// A nil context is normalized instead of panicking.
	ctx = executor.WithTaskBlobStore(nil, fakeStore{tag: "x"}) //nolint:staticcheck // nil ctx is an explicitly supported input
	got, ok := executor.TaskBlobStoreFromContext(ctx)
	require.True(t, ok)
	assert.Equal(t, "x", got.(fakeStore).tag)

	store, ok := executor.TaskBlobStoreFromContext(nil) //nolint:staticcheck // nil context is the contract under test
	assert.False(t, ok)
	assert.Nil(t, store)
}
