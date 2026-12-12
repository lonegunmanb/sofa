package spec

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/mcp/spec instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import spec "github.com/lonegunmanb/sofa/nib/mcp/spec"

type HTTPBlock = spec.HTTPBlock

type ServerBlock = spec.ServerBlock

type StdioBlock = spec.StdioBlock
