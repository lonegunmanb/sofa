// Package s3 is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain function
// forward to github.com/lonegunmanb/sofa/nib/blob/s3. New code must import
// nib/blob/s3 directly; slice 191 deletes this package.
package s3

import (
	"context"

	nibs3 "github.com/lonegunmanb/sofa/nib/blob/s3"
)

// Config configures an S3 / MinIO / OSS compatible blob.Store.
type Config = nibs3.Config

// Store implements blob.Store backed by an S3-compatible object store.
type Store = nibs3.Store

// NewStore creates a streaming S3-compatible blob.Store from cfg.
func NewStore(ctx context.Context, cfg Config) (*Store, error) {
	return nibs3.NewStore(ctx, cfg)
}
