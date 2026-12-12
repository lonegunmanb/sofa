// Package daprhost is the transitional compatibility facade kept for the gradual
// Stage 12 migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain function
// forward to github.com/lonegunmanb/sofa/nib/daprhost. New code must import
// nib/daprhost directly; slice 191 deletes this package.
package daprhost

import (
	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"

	nibdaprhost "github.com/lonegunmanb/sofa/nib/daprhost"
)

const (
	// SecretStoreComponentName is the Dapr secret store component name.
	SecretStoreComponentName = nibdaprhost.SecretStoreComponentName
	// StateStoreComponentName is the Dapr state store component name.
	StateStoreComponentName = nibdaprhost.StateStoreComponentName
	// PubSubComponentName is the Dapr pubsub component name.
	PubSubComponentName = nibdaprhost.PubSubComponentName
)

// Options configures a managed local Dapr runtime.
type Options = nibdaprhost.Options

// Manager supervises local Dapr scheduler and daprd processes.
type Manager = nibdaprhost.Manager

// EnsureMasterKey ensures the local master key exists with restricted permissions.
func EnsureMasterKey(stateDir string) (string, error) { return nibdaprhost.EnsureMasterKey(stateDir) }

// WriteComponents renders the local Dapr component manifests.
func WriteComponents(stateDir, keyFilePath string) (string, error) {
	return nibdaprhost.WriteComponents(stateDir, keyFilePath)
}

// WriteNameResolutionConfig renders the SQLite name-resolution Dapr config.
func WriteNameResolutionConfig(stateDir, dbPath string) (string, error) {
	return nibdaprhost.WriteNameResolutionConfig(stateDir, dbPath)
}

// NewActorStateManager binds an actor state manager to a specific Dapr client.
func NewActorStateManager(actorType, actorID string, client daprclient.Client) actor.StateManagerContext {
	return nibdaprhost.NewActorStateManager(actorType, actorID, client)
}

// NewManager validates options and prepares a managed local Dapr runtime.
func NewManager(opts Options) (*Manager, error) { return nibdaprhost.NewManager(opts) }
