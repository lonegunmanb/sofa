// Package module is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain function
// forward to github.com/lonegunmanb/sofa/nib/module. New code must import
// nib/module directly; slice 191 deletes this package.
package module

import (
	"context"

	nibmodule "github.com/lonegunmanb/sofa/nib/module"
)

// FetchFunc downloads a remote configuration or module source into destination.
type FetchFunc = nibmodule.FetchFunc

// InitOptions configures recursive module installation.
type InitOptions = nibmodule.InitOptions

// Init scans directory for `module` blocks and recursively installs local and remote modules.
func Init(ctx context.Context, directory string, options InitOptions) error {
	return nibmodule.Init(ctx, directory, options)
}

// Directory returns the canonical on-disk path under modulesDirectory for a module address.
func Directory(modulesDirectory, canonicalAddress string) (string, error) {
	return nibmodule.Directory(modulesDirectory, canonicalAddress)
}

// CopyCleanDirectory safely copies regular files and directories from source to destination.
func CopyCleanDirectory(ctx context.Context, source, destination string) error {
	return nibmodule.CopyCleanDirectory(ctx, source, destination)
}

// SingleLabel extracts the block label from either a raw HCL block or a golden-wrapped HclBlock.
func SingleLabel(labels []string) (string, bool) {
	return nibmodule.SingleLabel(labels)
}

// IsLocalSource reports whether source refers to a local directory path.
func IsLocalSource(source string) bool {
	return nibmodule.IsLocalSource(source)
}

// Fetch downloads a remote module or configuration source using go-getter with symlinks disabled.
func Fetch(ctx context.Context, source, destination, workingDirectory string) error {
	return nibmodule.Fetch(ctx, source, destination, workingDirectory)
}

// RedactSource strips credentials, fragments, and non-ref query parameters from a remote source string.
func RedactSource(source string) string {
	return nibmodule.RedactSource(source)
}

// RedactSourceInError removes source and any embedded credentials from message.
func RedactSourceInError(message, source string) string {
	return nibmodule.RedactSourceInError(message, source)
}
