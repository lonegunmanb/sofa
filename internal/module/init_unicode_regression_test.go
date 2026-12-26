package module_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/module"
	"github.com/stretchr/testify/require"
)

func setupLocalChildModule(t *testing.T, root string) {
	t.Helper()
	childDir := filepath.Join(root, "child")
	require.NoError(t, os.MkdirAll(childDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(childDir, "main.sofa.hcl"), []byte("# child\n"), 0o600))
}

func TestInitModuleLabelCollisionsUnicodeAndExactDuplicates(t *testing.T) {
	t.Parallel()

	t.Run("unicode simple-fold collision rejected before installation", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		setupLocalChildModule(t, root)
		hcl := "module \"Σ\" { source = \"./child\" }\nmodule \"ς\" { source = \"./child\" }\n"
		require.NoError(t, os.WriteFile(filepath.Join(root, "main.sofa.hcl"), []byte(hcl), 0o600))

		modsDir := filepath.Join(root, ".modules")
		err := module.Init(t.Context(), root, module.InitOptions{ModulesDirectory: modsDir})
		require.Error(t, err)
		require.Contains(t, err.Error(), "conflicts with module")
		entries, readErr := os.ReadDir(modsDir)
		if readErr == nil {
			require.Empty(t, entries, "collision must fail before installing any module into modules directory")
		}
	})

	t.Run("exact duplicate label rejected with duplicate error", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		setupLocalChildModule(t, root)
		hcl := "module \"alpha\" { source = \"./child\" }\nmodule \"alpha\" { source = \"./child\" }\n"
		require.NoError(t, os.WriteFile(filepath.Join(root, "main.sofa.hcl"), []byte(hcl), 0o600))

		err := module.Init(t.Context(), root, module.InitOptions{ModulesDirectory: filepath.Join(root, ".modules")})
		require.Error(t, err)
		require.Contains(t, err.Error(), "declared more than once")
	})

	t.Run("non-colliding sibling labels initialize cleanly", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		setupLocalChildModule(t, root)
		hcl := "module \"alpha\" { source = \"./child\" }\nmodule \"beta\" { source = \"./child\" }\n"
		require.NoError(t, os.WriteFile(filepath.Join(root, "main.sofa.hcl"), []byte(hcl), 0o600))

		err := module.Init(t.Context(), root, module.InitOptions{ModulesDirectory: filepath.Join(root, ".modules")})
		require.NoError(t, err)
	})
}
