// Package config is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain function
// forward to github.com/lonegunmanb/sofa/nib/config. New code must import
// nib/config directly; slice 191 deletes this package.
package config

import (
	"context"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/nib/brand"
	nibconfig "github.com/lonegunmanb/sofa/nib/config"
	"github.com/zclconf/go-cty/cty/function"
)

// SourceFile is one parsed configuration file.
type SourceFile = nibconfig.SourceFile

// Loaded is the deterministic result of loading a configuration directory.
type Loaded = nibconfig.Loaded

// NewBaseConfig constructs a golden configuration configured for sofa.
func NewBaseConfig(args golden.NewBaseConfigArgs) *golden.BaseConfig {
	return nibconfig.NewBaseConfig(args)
}

// NewBaseConfigWithBrand constructs a golden configuration for the product
// described by cfg.
func NewBaseConfigWithBrand(args golden.NewBaseConfigArgs, cfg brand.Config) *golden.BaseConfig {
	return nibconfig.NewBaseConfigWithBrand(args, cfg)
}

// Functions returns the standard planning function set with sofa's additions.
func Functions(basedir string) map[string]function.Function {
	return nibconfig.Functions(basedir)
}

// LoadDirectoryContext loads all direct *.sofa.hcl files in deterministic
// order and converts valid declarations to golden blocks.
func LoadDirectoryContext(ctx context.Context, directory string) (Loaded, hcl.Diagnostics, error) {
	return nibconfig.LoadDirectoryContext(ctx, directory)
}

// LoadDirectoryContextWithBrand loads all direct *.<app-name>.hcl files for the
// product described by cfg.
func LoadDirectoryContextWithBrand(ctx context.Context, directory string, cfg brand.Config) (Loaded, hcl.Diagnostics, error) {
	return nibconfig.LoadDirectoryContextWithBrand(ctx, directory, cfg)
}
