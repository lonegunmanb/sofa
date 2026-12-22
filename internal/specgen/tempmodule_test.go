package specgen_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newTempGoModule creates an isolated temporary Go module that resolves the
// sofa module from the repository root, so generated packages compile without
// writing into the source tree.
func newTempGoModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := initTempGoModule(dir); err != nil {
		t.Fatalf("init temp go module: %v", err)
	}
	return dir
}

func initTempGoModule(dir string) error {
	root, err := findSofaRepoRoot()
	if err != nil {
		return err
	}
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return err
	}
	text := strings.Replace(string(mod), "module github.com/lonegunmanb/sofa", "module generatedtest", 1)
	slashRoot := filepath.ToSlash(root)
	text = strings.ReplaceAll(text, "=> ./", "=> "+slashRoot+"/")
	text += "\nrequire github.com/lonegunmanb/sofa v0.0.0\n\nreplace github.com/lonegunmanb/sofa => " + slashRoot + "\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(text), 0o644); err != nil {
		return err
	}
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "go.sum"), sum, 0o644)
}

func findSofaRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		data, readErr := os.ReadFile(filepath.Join(dir, "go.mod"))
		if readErr == nil && strings.Contains(string(data), "module github.com/lonegunmanb/sofa") {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("sofa repository root not found from %s", dir)
		}
		dir = parent
	}
}
