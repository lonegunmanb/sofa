// Package harness is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain constant /
// variable / function forward to github.com/lonegunmanb/sofa/nib/harness. New code
// must import the nib package directly; slice 191 deletes this package.
package harness

import (
	"context"

	nibharness "github.com/lonegunmanb/sofa/nib/harness"
	nibspec "github.com/lonegunmanb/sofa/nib/harness/spec"
)

const (
	LockFileName      = nibharness.LockFileName
	LockFormatVersion = nibharness.LockFormatVersion
)

var ErrAttestationNotFound = nibharness.ErrAttestationNotFound

type (
	AttestationVerifier = nibharness.AttestationVerifier
	LockOptions         = nibharness.LockOptions
	PluginAsset         = nibharness.PluginAsset
	PluginLockEntry     = nibharness.PluginLockEntry
	PluginLockFile      = nibharness.PluginLockFile
	ReleaseFetcher      = nibharness.ReleaseFetcher
)

func CanSatisfyHarnessLock(cfg nibspec.HarnessConfig, lockFile PluginLockFile) error {
	return nibharness.CanSatisfyHarnessLock(cfg, lockFile)
}

func LockPlugins(ctx context.Context, stateDir string, opts LockOptions) (PluginLockFile, error) {
	return nibharness.LockPlugins(ctx, stateDir, opts)
}

func NewDefaultReleaseFetcher() ReleaseFetcher { return nibharness.NewDefaultReleaseFetcher() }

func ReadLockFile(stateDir string) (PluginLockFile, error) { return nibharness.ReadLockFile(stateDir) }

func ResolveGitHubToken(host string, lookupEnv func(string) (string, bool)) string {
	return nibharness.ResolveGitHubToken(host, lookupEnv)
}

func ValidateLockFile(lockFile PluginLockFile) error { return nibharness.ValidateLockFile(lockFile) }
