package harness

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/harness instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import harness "github.com/lonegunmanb/sofa/nib/harness"

type AttestationVerifier = harness.AttestationVerifier

var CanSatisfyHarnessLock = harness.CanSatisfyHarnessLock

var ErrAttestationNotFound = harness.ErrAttestationNotFound

const LockFileName = harness.LockFileName

const LockFormatVersion = harness.LockFormatVersion

type LockOptions = harness.LockOptions

var LockPlugins = harness.LockPlugins

var NewDefaultReleaseFetcher = harness.NewDefaultReleaseFetcher

type PluginAsset = harness.PluginAsset

type PluginLockEntry = harness.PluginLockEntry

type PluginLockFile = harness.PluginLockFile

var ReadLockFile = harness.ReadLockFile

type ReleaseFetcher = harness.ReleaseFetcher

var ResolveGitHubToken = harness.ResolveGitHubToken

var ValidateLockFile = harness.ValidateLockFile
