// Package provider is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias, constant re-export or
// plain function forward to github.com/lonegunmanb/sofa/nib/provider. New code
// must import nib/provider directly; slice 191 deletes this package.
package provider

import (
	"github.com/lonegunmanb/sofa/nib/provider"

	"github.com/zclconf/go-cty/cty"
)

// Type is the model provider vendor.
type Type = provider.Type

// WireAPI selects the OpenAI-compatible wire protocol.
type WireAPI = provider.WireAPI

// Transport selects the model provider transport.
type Transport = provider.Transport

const (
	TypeOpenAI    = provider.TypeOpenAI
	TypeAzure     = provider.TypeAzure
	TypeAnthropic = provider.TypeAnthropic

	WireAPICompletions = provider.WireAPICompletions
	WireAPIResponses   = provider.WireAPIResponses

	TransportHTTP       = provider.TransportHTTP
	TransportWebSockets = provider.TransportWebSockets
)

// Config is the planned model_provider configuration.
type Config = provider.Config

// RetryBlock is the HCL retry block of a model_provider.
type RetryBlock = provider.RetryBlock

// RetryOverride is a partial retry policy supplied by HCL or callers.
type RetryOverride = provider.RetryOverride

// RetryPolicy is the merged retry policy used by harness clients.
type RetryPolicy = provider.RetryPolicy

// ModelProviderBlock represents a model_provider HCL block.
type ModelProviderBlock = provider.ModelProviderBlock

// DefaultRetryPolicy returns the built-in retry policy.
func DefaultRetryPolicy() RetryPolicy {
	return provider.DefaultRetryPolicy()
}

// MergeRetry validates override and merges it onto base.
func MergeRetry(base RetryPolicy, override RetryOverride) (RetryPolicy, error) {
	return provider.MergeRetry(base, override)
}

// ValidateHeaders validates a headers map(string).
func ValidateHeaders(headers cty.Value) error {
	return provider.ValidateHeaders(headers)
}

// NormalizeHeaders converts headers into map(string) preserving sensitivity marks.
func NormalizeHeaders(headers cty.Value) (cty.Value, error) {
	return provider.NormalizeHeaders(headers)
}

// HeadersSensitive reports whether headers carry sensitivity marks.
func HeadersSensitive(headers cty.Value) bool {
	return provider.HeadersSensitive(headers)
}
