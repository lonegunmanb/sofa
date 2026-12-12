package config

import (
	"context"
	"testing"

	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/nib/brand"
	"github.com/stretchr/testify/require"
)

func TestNewBaseConfigUsesSofaDSLAndFunctions(t *testing.T) {
	cfg := NewBaseConfig(golden.NewBaseConfigArgs{
		Basedir:         t.TempDir(),
		Ctx:             context.Background(),
		DslFullName:     "sofa",
		DslAbbreviation: "sofa",
	})

	require.Equal(t, "sofa", cfg.DslFullName())
	require.Equal(t, "sofa", cfg.DslAbbreviation())

	ctx := cfg.EmptyEvalContext()
	require.NotNil(t, ctx)
	for _, name := range []string{
		"abspath",
		"cwd",
		"jsondecode",
		"jsondecodewithtype",
		"local_timestamp",
		"one",
	} {
		require.Contains(t, ctx.Functions, name)
	}
}

func TestNewBaseConfigWithBrandUsesBrandDSLAndEnvPrefix(t *testing.T) {
	cfg := NewBaseConfigWithBrand(golden.NewBaseConfigArgs{
		Basedir: t.TempDir(),
		Ctx:     context.Background(),
	}, brand.Config{
		AppName:      "r42",
		EnvVarPrefix: "R42_VAR_",
	})

	require.Equal(t, "r42", cfg.DslFullName())
	require.Equal(t, "r42", cfg.DslAbbreviation())

	ctx := cfg.EmptyEvalContext()
	require.NotNil(t, ctx)
	for _, name := range []string{
		"abspath",
		"cwd",
		"jsondecode",
		"jsondecodewithtype",
		"local_timestamp",
		"one",
	} {
		require.Contains(t, ctx.Functions, name)
	}
}

func TestNewBaseConfigWithBrandPreservesExplicitDSLNames(t *testing.T) {
	cfg := NewBaseConfigWithBrand(golden.NewBaseConfigArgs{
		Basedir:         t.TempDir(),
		Ctx:             context.Background(),
		DslFullName:     "custom",
		DslAbbreviation: "cust",
	}, brand.Config{
		AppName:      "r42",
		EnvVarPrefix: "R42_VAR_",
	})

	require.Equal(t, "custom", cfg.DslFullName())
	require.Equal(t, "cust", cfg.DslAbbreviation())
}

func TestBrandAbbreviationDerivesFromEnvPrefix(t *testing.T) {
	tests := []struct {
		name string
		cfg  brand.Config
		want string
	}{
		{
			name: "default sofa",
			cfg:  brand.DefaultSofa(),
			want: "sofa",
		},
		{
			name: "r42 prefix",
			cfg:  brand.Config{AppName: "r42", EnvVarPrefix: "R42_VAR_"},
			want: "r42",
		},
		{
			name: "custom short prefix",
			cfg:  brand.Config{AppName: "mini-research", EnvVarPrefix: "MINI_VAR_"},
			want: "mini",
		},
		{
			name: "falls back to app name",
			cfg:  brand.Config{AppName: "nib", EnvVarPrefix: "NIB"},
			want: "nib",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, brandAbbreviation(tt.cfg.WithDefaults()))
		})
	}
}
