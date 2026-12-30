package planner

import (
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/stretchr/testify/require"
)

const slice304ExecutorSource = "github.com/lonegunmanb/sofa-executor"

func TestSlice304ParseRequiredExecutors(t *testing.T) {
	t.Parallel()
	fixtures := []struct {
		name, declaration, badField string
		want                        map[string]executorRequirement
	}{
		{
			name:        "preserves source and floating semver",
			declaration: `sofa = { source = "github.com/lonegunmanb/sofa-executor", version = "~> 0.1.0" }`,
			want: map[string]executorRequirement{
				"sofa": {Source: slice304ExecutorSource, Version: "~> 0.1.0"},
			},
		},
		{"missing source", `sofa = { version = "~> 0.1.0" }`, "source", nil},
		{"missing version", `sofa = { source = "github.com/lonegunmanb/sofa-executor" }`, "version", nil},
		{"constraint is not a string", `sofa = { source = "github.com/lonegunmanb/sofa-executor", version = true }`, "version", nil},
		{"malformed constraint", `sofa = { source = "github.com/lonegunmanb/sofa-executor", version = "next" }`, "version", nil},
		{"invalid source", `sofa = { source = "https://github.com/lonegunmanb/sofa-executor", version = "0.1.0" }`, "source", nil},
	}
	for _, tc := range fixtures {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), "sofa {\n  required_executors {\n    "+tc.declaration+"\n  }\n}\n")
			loaded, diags, err := config.LoadDirectoryContext(t.Context(), dir)
			require.NoError(t, err)
			require.False(t, diags.HasErrors(), diags.Error())
			require.Len(t, loaded.Blocks, 1)
			require.Equal(t, "sofa", loaded.Blocks[0].Type)

			got, parseErr := parseRequiredExecutors(loaded.Blocks)
			if tc.badField != "" {
				require.ErrorContains(t, parseErr, tc.badField)
				require.Empty(t, got)
				return
			}
			require.NoError(t, parseErr)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestQC304ExecutorDeclarationRejectsMalformedShapes(t *testing.T) {
	t.Parallel()
	fixtures := []struct {
		name     string
		hcl      string
		contains []string
	}{
		{
			name: "singular block",
			hcl: `sofa {
  required_executor {
    sofa = { source = "github.com/lonegunmanb/sofa-executor", version = "~> 0.1.0" }
  }
}`,
			contains: []string{"required_executor", "unsupported block"},
		},
		{
			name: "unsupported sofa attribute",
			hcl: `sofa {
  required_executor = "github.com/lonegunmanb/sofa-executor"
}`,
			contains: []string{"sofa block", "unsupported attribute", "required_executor"},
		},
		{
			name: "labeled required_executors block",
			hcl: `sofa {
  required_executors "sofa" {
    sofa = { source = "github.com/lonegunmanb/sofa-executor", version = "~> 0.1.0" }
  }
}`,
			contains: []string{"required_executors", "labels"},
		},
		{
			name: "labeled executor block",
			hcl: `sofa {
  required_executors {
    sofa "executor" {
      source = "github.com/lonegunmanb/sofa-executor"
      version = "~> 0.1.0"
    }
  }
}`,
			contains: []string{"required_executors", "unsupported block", "sofa"},
		},
		{
			name: "unsupported requirement key",
			hcl: `sofa {
  required_executors {
    sofa = { source = "github.com/lonegunmanb/sofa-executor", version = "~> 0.1.0", channel = "stable" }
  }
}`,
			contains: []string{"required_executors.sofa", "unsupported attribute", "channel"},
		},
	}
	for _, tc := range fixtures {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writePlannerFile(t, filepath.Join(dir, "executors.sofa.hcl"), tc.hcl)
			loaded, diags, err := config.LoadDirectoryContext(t.Context(), dir)
			require.NoError(t, err)
			require.False(t, diags.HasErrors(), diags.Error())
			got, parseErr := parseRequiredExecutors(loaded.Blocks)
			require.Error(t, parseErr)
			for _, expected := range tc.contains {
				require.ErrorContains(t, parseErr, expected)
			}
			require.Empty(t, got)
		})
	}
	t.Run("empty sofa block remains valid", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writePlannerFile(t, filepath.Join(dir, "empty.sofa.hcl"), "sofa {}\n")
		loaded, diags, err := config.LoadDirectoryContext(t.Context(), dir)
		require.NoError(t, err)
		require.False(t, diags.HasErrors(), diags.Error())
		got, parseErr := parseRequiredExecutors(loaded.Blocks)
		require.NoError(t, parseErr)
		require.Empty(t, got)
	})
}
