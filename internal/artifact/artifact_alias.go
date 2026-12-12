package artifact

import (
	nibartifact "github.com/lonegunmanb/sofa/nib/artifact"
	nibblob "github.com/lonegunmanb/sofa/nib/blob"
)

// Deprecated: use nib/artifact constants instead.
const (
	DefaultMaxSingleFileBytes = nibartifact.DefaultMaxSingleFileBytes
	DefaultMaxTotalBytes      = nibartifact.DefaultMaxTotalBytes
	DefaultMaxEntries         = nibartifact.DefaultMaxEntries
)

// Deprecated: use nib/artifact.PublishedArtifact instead.
type PublishedArtifact = nibartifact.PublishedArtifact

// Deprecated: use nib/artifact.ImportSource instead.
type ImportSource = nibartifact.ImportSource

// Deprecated: use nib/artifact.ImportRequest instead.
type ImportRequest = nibartifact.ImportRequest

// Deprecated: use nib/artifact.ServiceOptions instead.
type ServiceOptions = nibartifact.ServiceOptions

// Deprecated: use nib/artifact.Service instead.
type Service = nibartifact.Service

// Deprecated: use nib/artifact.Issue instead.
type Issue = nibartifact.Issue

// NewService forwards to nib/artifact.NewService.
func NewService(store nibblob.Store, opts ServiceOptions) *Service {
	return nibartifact.NewService(store, opts)
}

// Validate forwards to nib/artifact.Validate.
func Validate(artifactsDir string, decls []nibartifact.Artifact) ([]nibartifact.Artifact, []Issue, error) {
	return nibartifact.Validate(artifactsDir, decls)
}
