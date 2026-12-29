package specgen_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/mod/modfile"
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
	modPath := filepath.Join(root, "go.mod")
	raw, err := os.ReadFile(modPath)
	if err != nil {
		return err
	}
	mod, err := modfile.Parse(modPath, raw, nil)
	if err != nil {
		return fmt.Errorf("parse go.mod in %s: %w", root, err)
	}
	if mod.Module == nil || mod.Module.Mod.Path == "" {
		return fmt.Errorf("go.mod in %s has no module directive", root)
	}
	oldModule := mod.Module.Mod.Path
	if err := mod.AddModuleStmt("generatedtest"); err != nil {
		return err
	}
	type localReplace struct {
		oldPath, oldVersion, newPath string
	}
	localReplaces := make([]localReplace, 0, len(mod.Replace))
	for _, rep := range mod.Replace {
		if rep.New.Version != "" {
			continue
		}
		target := rep.New.Path
		if !filepath.IsAbs(target) {
			target = filepath.Join(root, filepath.FromSlash(target))
		}
		localReplaces = append(localReplaces, localReplace{
			oldPath: rep.Old.Path, oldVersion: rep.Old.Version, newPath: target,
		})
	}
	for _, rep := range localReplaces {
		if err := mod.AddReplace(rep.oldPath, rep.oldVersion, rep.newPath, ""); err != nil {
			return err
		}
	}
	if err := mod.AddRequire(oldModule, "v0.0.0"); err != nil {
		return err
	}
	if err := mod.AddReplace(oldModule, "", root, ""); err != nil {
		return err
	}
	mod.Cleanup()
	formatted, err := mod.Format()
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), formatted, 0o644); err != nil {
		return err
	}
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "go.sum"), sum, 0o644)
}

const (
	sofaModulePath = "github.com/lonegunmanb/sofa"
	nibModulePath  = "github.com/lonegunmanb/nib"
)

func findSofaRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		modPath := filepath.Join(dir, "go.mod")
		data, readErr := os.ReadFile(modPath)
		if readErr == nil {
			if mod, parseErr := modfile.ParseLax(modPath, data, nil); parseErr == nil && mod.Module != nil {
				if modulePath := mod.Module.Mod.Path; modulePath == sofaModulePath || modulePath == nibModulePath {
					return dir, nil
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("sofa/nib repository root not found from %s", dir)
		}
		dir = parent
	}
}

func TestInitTempGoModulePortability(t *testing.T) {
	cases := []struct {
		name       string
		dirName    string
		modulePath string
		sdkReplace string
		moduleLine string
	}{
		{
			name:       "spaced monorepo checkout",
			dirName:    "Sofa Checkout",
			modulePath: sofaModulePath,
			sdkReplace: "./nib/sdk/go",
			moduleLine: "module " + sofaModulePath,
		},
		{
			name:       "spaced standalone checkout",
			dirName:    "Nib Checkout",
			modulePath: nibModulePath,
			sdkReplace: "./sdk/go",
			moduleLine: "module " + nibModulePath,
		},
		{
			name:       "standalone module with inline comment",
			dirName:    "nib",
			modulePath: nibModulePath,
			sdkReplace: "./sdk/go",
			moduleLine: "module " + nibModulePath + " // standalone checkout",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), tc.dirName)
			specgenDir := filepath.Join(root, "specgen")
			if err := os.MkdirAll(specgenDir, 0o755); err != nil {
				t.Fatal(err)
			}
			goMod := tc.moduleLine + "\n\ngo 1.27.3\n\nreplace github.com/lonegunmanb/nib/sdk/go => " + tc.sdkReplace + "\n"
			if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(goMod), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "go.sum"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			t.Chdir(specgenDir)
			dst := t.TempDir()
			if err := initTempGoModule(dst); err != nil {
				t.Fatalf("initTempGoModule: %v", err)
			}
			generated, err := os.ReadFile(filepath.Join(dst, "go.mod"))
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := modfile.Parse(filepath.Join(dst, "go.mod"), generated, nil)
			if err != nil {
				t.Fatalf("generated go.mod is invalid: %v\n%s", err, generated)
			}
			if parsed.Module == nil || parsed.Module.Mod.Path != "generatedtest" {
				t.Fatalf("generated module = %v, want generatedtest", parsed.Module)
			}
			if !hasModRequire(parsed, tc.modulePath, "v0.0.0") {
				t.Fatalf("generated go.mod missing require %s v0.0.0:\n%s", tc.modulePath, generated)
			}
			if !hasModReplace(parsed, tc.modulePath, root) {
				t.Fatalf("generated go.mod missing replace %s => %s:\n%s", tc.modulePath, root, generated)
			}
			wantSDK := filepath.Join(root, filepath.FromSlash(tc.sdkReplace))
			if !hasModReplace(parsed, "github.com/lonegunmanb/nib/sdk/go", wantSDK) {
				t.Fatalf("generated go.mod missing replace sdk/go => %s:\n%s", wantSDK, generated)
			}
		})
	}
}

func hasModRequire(mod *modfile.File, modulePath, version string) bool {
	for _, req := range mod.Require {
		if req.Mod.Path == modulePath && req.Mod.Version == version {
			return true
		}
	}
	return false
}

func hasModReplace(mod *modfile.File, oldPath, newPath string) bool {
	for _, rep := range mod.Replace {
		if rep.Old.Path == oldPath && rep.Old.Version == "" && rep.New.Path == newPath && rep.New.Version == "" {
			return true
		}
	}
	return false
}
