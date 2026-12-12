// Package installer is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain constant /
// function forward to github.com/lonegunmanb/sofa/nib/harness/installer. New code
// must import the nib package directly; slice 191 deletes this package.
package installer

import (
	nibinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
)

const (
	DefaultMaxSingleFileBytes = nibinstaller.DefaultMaxSingleFileBytes
	DefaultMaxTotalBytes      = nibinstaller.DefaultMaxTotalBytes
	DefaultMaxEntries         = nibinstaller.DefaultMaxEntries
)

type (
	Installer      = nibinstaller.Installer
	Platform       = nibinstaller.Platform
	PreparedPlugin = nibinstaller.PreparedPlugin
	ResolveOptions = nibinstaller.ResolveOptions
)

func NewInstaller() *Installer { return nibinstaller.NewInstaller() }
