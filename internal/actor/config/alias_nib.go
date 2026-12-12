// Package config re-exports the domain-neutral configuration and secrets actors that now live in
// nib/actor/config. The aliases keep existing sofa call sites compiling unchanged.
package config

import (
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/zclconf/go-cty/cty"

	nibconfig "github.com/lonegunmanb/sofa/nib/actor/config"
	"github.com/lonegunmanb/sofa/nib/plan"
)

const (
	// ActorType is the Dapr Actor type name for the configuration and secrets center.
	ActorType = nibconfig.ActorType
	// GlobalActorID is the singleton actor ID for ConfigActor.
	GlobalActorID = nibconfig.GlobalActorID
	// DefaultNamespace is the normalized namespace used when Namespace is empty.
	DefaultNamespace = nibconfig.DefaultNamespace
)

var (
	// ErrInvalidKeyName indicates a key name failed identifier validation.
	ErrInvalidKeyName = nibconfig.ErrInvalidKeyName
	// ErrInvalidScope indicates an invalid scope or missing scope qualifier.
	ErrInvalidScope = nibconfig.ErrInvalidScope
	// ErrKindConflict indicates a same-scope collision between Env and Secret for the same key.
	ErrKindConflict = nibconfig.ErrKindConflict
	// ErrInvalidVarValue indicates an input variable value was not valid JSON.
	ErrInvalidVarValue = nibconfig.ErrInvalidVarValue
)

// Scope identifies one of the three configuration inheritance tiers.
type Scope = nibconfig.Scope

const (
	ScopeGlobal    = nibconfig.ScopeGlobal
	ScopeNamespace = nibconfig.ScopeNamespace
	ScopeRun       = nibconfig.ScopeRun
)

// ConfigActor is the configuration and secrets center actor.
type ConfigActor = nibconfig.ConfigActor

// ClientStub is the Dapr client facade for ConfigActor.
type ClientStub = nibconfig.ClientStub

// EntryInput describes one Env or Secret upsert item.
type EntryInput = nibconfig.EntryInput

// EnvEntry represents a readable non-secret environment variable in a scope.
type EnvEntry = nibconfig.EnvEntry

// SecretMeta represents write-only metadata for a secret entry.
type SecretMeta = nibconfig.SecretMeta

// UpsertEntriesReq is the Env/Secret upsert request.
type UpsertEntriesReq = nibconfig.UpsertEntriesReq

// UpsertEntriesResp is the Env/Secret upsert reply.
type UpsertEntriesResp = nibconfig.UpsertEntriesResp

// DeleteEntryReq is the single entry delete request.
type DeleteEntryReq = nibconfig.DeleteEntryReq

// DeleteEntryResp is the single entry delete reply.
type DeleteEntryResp = nibconfig.DeleteEntryResp

// DeleteRunScopeReq deletes every entry of one run scope.
type DeleteRunScopeReq = nibconfig.DeleteRunScopeReq

// DeleteRunScopeResp reports how many entries a run-scope delete removed.
type DeleteRunScopeResp = nibconfig.DeleteRunScopeResp

// ListMetadataReq lists env/secret metadata for a scope.
type ListMetadataReq = nibconfig.ListMetadataReq

// ListMetadataResp is the metadata listing reply.
type ListMetadataResp = nibconfig.ListMetadataResp

// PreflightCheckReq asks whether the required keys resolve.
type PreflightCheckReq = nibconfig.PreflightCheckReq

// PreflightCheckResp reports missing keys.
type PreflightCheckResp = nibconfig.PreflightCheckResp

// ResolveForNodeReq resolves key values for one node dispatch.
type ResolveForNodeReq = nibconfig.ResolveForNodeReq

// ResolveForNodeResp is the resolved key/value reply.
type ResolveForNodeResp = nibconfig.ResolveForNodeResp

// VarInput describes one variable upsert item.
type VarInput = nibconfig.VarInput

// VarEntryView is a listed variable entry.
type VarEntryView = nibconfig.VarEntryView

// UpsertVarsReq is the variable upsert request.
type UpsertVarsReq = nibconfig.UpsertVarsReq

// UpsertVarsResp is the variable upsert reply.
type UpsertVarsResp = nibconfig.UpsertVarsResp

// DeleteVarReq deletes one variable.
type DeleteVarReq = nibconfig.DeleteVarReq

// DeleteVarResp is the variable delete reply.
type DeleteVarResp = nibconfig.DeleteVarResp

// ListVarsReq lists variables for a scope.
type ListVarsReq = nibconfig.ListVarsReq

// ListVarsResp is the variable listing reply.
type ListVarsResp = nibconfig.ListVarsResp

// ResolveVarsForPlanReq resolves variables for a plan application.
type ResolveVarsForPlanReq = nibconfig.ResolveVarsForPlanReq

// ResolveVarsForPlanResp is the resolved variable reply.
type ResolveVarsForPlanResp = nibconfig.ResolveVarsForPlanResp

// QCResourceRefs lists the plan resources a QC gate of a worker configuration binds.
type QCResourceRefs = nibconfig.QCResourceRefs

// WorkerResourceRefs is the domain-neutral projection of a worker configuration's plan resources.
type WorkerResourceRefs = nibconfig.WorkerResourceRefs

// NewConfigActor constructs the configuration actor.
func NewConfigActor(clientProvider func() daprclient.Client) *ConfigActor {
	return nibconfig.NewConfigActor(clientProvider)
}

// NewClientStub returns the Dapr client facade for ConfigActor.
func NewClientStub(client daprclient.Client) *ClientStub { return nibconfig.NewClientStub(client) }

// NormalizeNamespace trims whitespace and maps an empty namespace to DefaultNamespace.
func NormalizeNamespace(ns string) string { return nibconfig.NormalizeNamespace(ns) }

// ValidateKeyName enforces POSIX-style environment variable identifier syntax.
func ValidateKeyName(name string) error { return nibconfig.ValidateKeyName(name) }

// ExtractPlanEnvRefs lists every configuration key the plan references.
func ExtractPlanEnvRefs(p *plan.Plan) []string { return nibconfig.ExtractPlanEnvRefs(p) }

// ExtractNodeEnvRefs lists every configuration key one node address references.
func ExtractNodeEnvRefs(p *plan.Plan, nodeAddr string) ([]string, error) {
	return nibconfig.ExtractNodeEnvRefs(p, nodeAddr)
}

// WorkerConfigResourceAddresses lists every plan resource a materialized worker configuration binds.
func WorkerConfigResourceAddresses(refs WorkerResourceRefs) []string {
	return nibconfig.WorkerConfigResourceAddresses(refs)
}

// CtyResourceAddress reads the `address` attribute of a plan resource reference value.
func CtyResourceAddress(value cty.Value) string { return nibconfig.CtyResourceAddress(value) }
