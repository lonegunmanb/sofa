// Package mcp is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias, constant re-export or
// plain function forward to github.com/lonegunmanb/sofa/nib/mcp. New code must
// import nib/mcp directly; slice 191 deletes this package.
package mcp

import nibmcp "github.com/lonegunmanb/sofa/nib/mcp"

const (
	// DefaultTimeout is the default MCP server timeout.
	DefaultTimeout = nibmcp.DefaultTimeout
	// MinTimeout is the minimum accepted MCP server timeout.
	MinTimeout = nibmcp.MinTimeout
	// MaxTimeout is the maximum accepted MCP server timeout.
	MaxTimeout = nibmcp.MaxTimeout
)

// Transport selects how an MCP server is reached.
type Transport = nibmcp.Transport

const (
	TransportHTTP  = nibmcp.TransportHTTP
	TransportStdio = nibmcp.TransportStdio
)

// Config is the planned mcp_server configuration.
type Config = nibmcp.Config

// HTTPConfig describes an HTTP MCP server endpoint.
type HTTPConfig = nibmcp.HTTPConfig

// StdioConfig describes a stdio MCP server process.
type StdioConfig = nibmcp.StdioConfig
