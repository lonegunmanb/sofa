package installer

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/harness/installer instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import installer "github.com/lonegunmanb/sofa/nib/harness/installer"

const DefaultMaxEntries = installer.DefaultMaxEntries

const DefaultMaxSingleFileBytes = installer.DefaultMaxSingleFileBytes

const DefaultMaxTotalBytes = installer.DefaultMaxTotalBytes

type Installer = installer.Installer

var NewInstaller = installer.NewInstaller

type Platform = installer.Platform

type PreparedPlugin = installer.PreparedPlugin

type ResolveOptions = installer.ResolveOptions
