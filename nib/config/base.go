package config

import (
	"strings"
	"sync"

	"github.com/lonegunmanb/go-defaults"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/nib/brand"
)

var defaultsOnce sync.Once

// NewBaseConfig constructs a golden configuration configured for sofa.
func NewBaseConfig(args golden.NewBaseConfigArgs) *golden.BaseConfig {
	return NewBaseConfigWithBrand(args, brand.DefaultSofa())
}

// NewBaseConfigWithBrand constructs a golden configuration for the product
// described by cfg. The DSL names default to the brand's app name and variable
// prefix so golden reads <abbreviation>_VAR_* environment variables and the
// <full>.<abbreviation>vars var file for that product.
func NewBaseConfigWithBrand(args golden.NewBaseConfigArgs, cfg brand.Config) *golden.BaseConfig {
	cfg = cfg.WithDefaults()
	args = withBrandDefaults(args, cfg)

	defaultsOnce.Do(func() {
		defaults.SetDefaults(&struct{}{})
	})

	base := golden.NewBasicConfigFromArgs(args)
	base.OverrideFunctions = Functions(args.Basedir)
	return base
}

func withBrandDefaults(args golden.NewBaseConfigArgs, cfg brand.Config) golden.NewBaseConfigArgs {
	if strings.TrimSpace(args.DslFullName) == "" {
		args.DslFullName = cfg.AppName
	}
	if strings.TrimSpace(args.DslAbbreviation) == "" {
		args.DslAbbreviation = brandAbbreviation(cfg)
	}
	return args
}

// brandAbbreviation derives the golden DSL abbreviation from EnvVarPrefix.
//
// golden reads variables from <UPPER(abbreviation)>_VAR_<name>, so the frozen
// EnvVarPrefix is the single source of truth when it carries the canonical
// "<ABBREVIATION>_VAR_" shape. Otherwise the app name is used.
func brandAbbreviation(cfg brand.Config) string {
	const variablePrefixSuffix = "_VAR_"
	if strings.HasSuffix(cfg.EnvVarPrefix, variablePrefixSuffix) {
		if abbreviation := strings.TrimSuffix(cfg.EnvVarPrefix, variablePrefixSuffix); abbreviation != "" {
			return strings.ToLower(abbreviation)
		}
	}
	return cfg.AppName
}
