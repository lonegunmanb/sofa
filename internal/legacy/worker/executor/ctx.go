package executor

import "github.com/lonegunmanb/sofa/internal/worker/runner"

// WithSecretRedactor attaches the execution redactor to ctx.
var WithSecretRedactor = runner.WithSecretRedactor

// SecretRedactorFromContext returns the redactor attached by WithSecretRedactor, if any.
var SecretRedactorFromContext = runner.SecretRedactorFromContext

// WithTaskBlobStore attaches the per-task blob store to ctx.
var WithTaskBlobStore = runner.WithTaskBlobStore

// TaskBlobStoreFromContext returns the per-task blob store attached to ctx, if any.
var TaskBlobStoreFromContext = runner.TaskBlobStoreFromContext
