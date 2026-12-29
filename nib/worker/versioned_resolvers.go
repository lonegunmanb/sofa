package worker

import (
	"context"
	"errors"
	"time"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/plugin/installer"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

var errVersionedResolversPending = errors.New("nib worker: versioned plugin resolvers are not implemented")

// VersionedExecutorOptions configures the verified cache and process pool.
type VersionedExecutorOptions struct {
	Cache              *installer.CacheStore
	MaxPooledExecutors int
	IdleTTL            time.Duration
	Clock              func() time.Time
}

// VersionedExecutorResolver is the admission and lifecycle boundary for pooled executors.
type VersionedExecutorResolver struct{}

func NewVersionedExecutorResolver(VersionedExecutorOptions) *VersionedExecutorResolver {
	return &VersionedExecutorResolver{}
}

func (*VersionedExecutorResolver) CanAdmit(*model.PluginRef) error {
	return errVersionedResolversPending
}

func (*VersionedExecutorResolver) Acquire(context.Context, string, *model.PluginRef) (executor.TaskExecutor, func(), error) {
	return nil, nil, errVersionedResolversPending
}

func (*VersionedExecutorResolver) CloseAll()           {}
func (*VersionedExecutorResolver) EmergencyTerminate() {}

// VersionedHostHelperOptions configures per-helper source policy and the verified cache.
type VersionedHostHelperOptions struct {
	Cache          *installer.CacheStore
	AllowedSources map[string][]string
}

// VersionedHostHelperResolver resolves pinned helpers under a separate policy.
type VersionedHostHelperResolver struct{}

func NewVersionedHostHelperResolver(VersionedHostHelperOptions) *VersionedHostHelperResolver {
	return &VersionedHostHelperResolver{}
}

func (*VersionedHostHelperResolver) Resolve(context.Context, executor.AssignedTask, string) (HostHelperRegistration, bool, error) {
	return HostHelperRegistration{}, false, errVersionedResolversPending
}
