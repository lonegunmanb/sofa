package registry_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func loadRegistryWithOverlay(t *testing.T, source string) []packages.Error {
	t.Helper()
	pkgDir := registryPackageDir(t)
	probePath := filepath.Join(pkgDir, "zz_claim_projection_probe.go")
	cfg := &packages.Config{
		Mode:    packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Dir:     pkgDir,
		Overlay: map[string][]byte{probePath: []byte(source)},
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	if len(pkgs) != 1 {
		t.Fatalf("expected one package, got %d", len(pkgs))
	}
	return pkgs[0].Errors
}

func registryPackageDir(t *testing.T) string {
	t.Helper()
	if _, file, _, ok := runtime.Caller(0); ok && filepath.IsAbs(file) {
		if _, err := os.Stat(file); err == nil {
			return filepath.Dir(file)
		}
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("resolve registry package directory: %v", err)
	}
	return dir
}

func TestRegistryPackageDirFallsBackWhenCallerPathIsTrimmed(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	if filepath.IsAbs(file) {
		if got := registryPackageDir(t); got != filepath.Dir(file) {
			t.Fatalf("registryPackageDir() = %q, want %q", got, filepath.Dir(file))
		}
		return
	}
	if got := registryPackageDir(t); got != wd {
		t.Fatalf("registryPackageDir() = %q, want fallback working directory %q", got, wd)
	}
}

func TestClaimProjection_RequiredGrantMappingCompileChecked(t *testing.T) {
	t.Parallel()
	t.Run("keyed literal with Outcome is rejected", func(t *testing.T) {
		t.Parallel()
		errs := loadRegistryWithOverlay(t, `package registry
var _ = ClaimProjection{Outcome: ClaimGranted}
`)
		if len(errs) == 0 {
			t.Fatal("expected ClaimProjection{Outcome: ClaimGranted} to fail compilation")
		}
		joined := joinPackageErrors(errs)
		if !strings.Contains(joined, "Outcome") {
			t.Fatalf("expected error mentioning Outcome, got %v", joined)
		}
	})

	t.Run("grant constructor requires owner generation mapping", func(t *testing.T) {
		t.Parallel()
		errs := loadRegistryWithOverlay(t, `package registry
var _ = NewClaimGrantedProjection("owner")
`)
		if len(errs) == 0 {
			t.Fatal("expected NewClaimGrantedProjection with omitted mapping args to fail compilation")
		}
		if !strings.Contains(joinPackageErrors(errs), "not enough arguments") {
			t.Fatalf("expected argument-count error, got %v", joinPackageErrors(errs))
		}
	})

	t.Run("complete grant constructions compile", func(t *testing.T) {
		t.Parallel()
		errs := loadRegistryWithOverlay(t, `package registry
var _ = NewClaimGrantedProjection("owner", 3, 3)
var _ = NewClaimGrantedDrainingProjection("owner", 3, 3, "holder", "owner2", 4)
func init() {
	if NewClaimGrantedProjection("owner", 3, 3).Outcome() != ClaimGranted {
		panic("outcome accessor mismatch")
	}
}
`)
		if len(errs) != 0 {
			t.Fatalf("expected complete grant projections to compile, got %v", joinPackageErrors(errs))
		}
	})
}

func joinPackageErrors(errs []packages.Error) string {
	parts := make([]string, 0, len(errs))
	for _, err := range errs {
		parts = append(parts, err.Error())
	}
	return strings.Join(parts, "\n")
}
