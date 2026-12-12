package checkpoint

import (
	"context"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
)

// SnapshotStore packages and restores the domain-neutral, non-Git checkpoint payload held in a
// staging directory. It deliberately knows nothing about branches, commit SHAs, or epochs.
type SnapshotStore struct {
	artifacts *artifact.Service
}

// NewSnapshotStore builds a SnapshotStore backed by store.
func NewSnapshotStore(store blob.Store, opts artifact.ServiceOptions) *SnapshotStore {
	return &SnapshotStore{artifacts: artifact.NewService(store, opts)}
}

// NewSnapshotStoreWithService reuses an existing artifact service.
func NewSnapshotStoreWithService(svc *artifact.Service) *SnapshotStore {
	return &SnapshotStore{artifacts: svc}
}

// Save uploads a deterministic snapshot of dir to blobKey. A missing or empty dir yields nil.
func (s *SnapshotStore) Save(ctx context.Context, blobKey, dir string) (*blob.ObjectMeta, error) {
	return s.artifacts.SnapshotStagingDir(ctx, blobKey, dir)
}

// Restore verifies and restores a snapshot into dir.
func (s *SnapshotStore) Restore(ctx context.Context, meta blob.ObjectMeta, dir string) error {
	return s.artifacts.RestoreStagingDir(ctx, meta, dir)
}
