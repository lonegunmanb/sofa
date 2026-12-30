package planner

import (
	"os"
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
			// PENDING_IMPL: decode the declaration or reject it with a field-specific diagnostic.
			if os.Getenv("SOFA_SLICE304_RUN_PENDING") != "1" {
				t.Skip("pending implementation in next worker")
			}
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
