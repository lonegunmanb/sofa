// Package spec is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias to
// github.com/lonegunmanb/sofa/nib/mcp/spec. New code must import nib/mcp/spec
// directly; slice 191 deletes this package.
package spec

import nibspec "github.com/lonegunmanb/sofa/nib/mcp/spec"

// HTTPBlock is the HCL http block of an mcp_server.
type HTTPBlock = nibspec.HTTPBlock

// StdioBlock is the HCL stdio block of an mcp_server.
type StdioBlock = nibspec.StdioBlock

// ServerBlock represents an mcp_server HCL block.
type ServerBlock = nibspec.ServerBlock
