package provider

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/provider instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import provider "github.com/lonegunmanb/sofa/nib/provider"

type Config = provider.Config

var DefaultRetryPolicy = provider.DefaultRetryPolicy

var HeadersSensitive = provider.HeadersSensitive

var MergeRetry = provider.MergeRetry

type ModelProviderBlock = provider.ModelProviderBlock

var NormalizeHeaders = provider.NormalizeHeaders

type RetryBlock = provider.RetryBlock

type RetryOverride = provider.RetryOverride

type RetryPolicy = provider.RetryPolicy

type Transport = provider.Transport

const TransportHTTP = provider.TransportHTTP

const TransportWebSockets = provider.TransportWebSockets

type Type = provider.Type

const TypeAnthropic = provider.TypeAnthropic

const TypeAzure = provider.TypeAzure

const TypeOpenAI = provider.TypeOpenAI

var ValidateHeaders = provider.ValidateHeaders

type WireAPI = provider.WireAPI

const WireAPICompletions = provider.WireAPICompletions

const WireAPIResponses = provider.WireAPIResponses
