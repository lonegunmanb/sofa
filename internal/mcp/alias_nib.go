package mcp

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/mcp instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import mcp "github.com/lonegunmanb/sofa/nib/mcp"

type Config = mcp.Config

const DefaultTimeout = mcp.DefaultTimeout

type HTTPConfig = mcp.HTTPConfig

const MaxTimeout = mcp.MaxTimeout

const MinTimeout = mcp.MinTimeout

type StdioConfig = mcp.StdioConfig

type Transport = mcp.Transport

const TransportHTTP = mcp.TransportHTTP

const TransportStdio = mcp.TransportStdio
