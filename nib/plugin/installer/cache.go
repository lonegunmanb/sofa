package installer

import (
	"context"
	"errors"

	"github.com/lonegunmanb/sofa/nib/model"
)

// ErrPluginNotCachedOffline means that offline mode prevented fetching a missing artifact.
var ErrPluginNotCachedOffline = errors.New("plugin is not cached and installer is offline")

var errInstallerPending = errors.New("plugin installation is not implemented")

// CacheStore holds the configuration for the verified plugin cache.
type CacheStore struct {
	CacheDir string
	Policy   TrustPolicy
	Fetcher  PluginFetcher

	// afterDownloadSubscribe observes the caller context and flight key after
	// DoChan registers the caller and returns its result channel, before Ensure
	// waits on that channel. Cache hits and context preflight do not invoke it.
	afterDownloadSubscribe func(caller context.Context, key string)
}

// Ensure returns the path to a verified plugin binary for the requested platform.
func (*CacheStore) Ensure(context.Context, model.PluginRef, string, string) (string, error) {
	return "", errInstallerPending
}
