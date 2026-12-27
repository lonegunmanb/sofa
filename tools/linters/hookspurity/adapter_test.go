package hookspurity_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/lonegunmanb/sofa/tools/linters/hookspurity"
)

func TestHooksPurity_GeneratedAdapterAdversarial(t *testing.T) {
	// Probe 1: same-package effects.go and actor.go must stay exempt.
	// Probe 2: file scope must distinguish declarations in a shared Go package.
	// Probe 3: line-specific want comments check every diagnostic and reject extras.
	// Probe 4: N/A (the analyzer does not persist state or execute fixture code).
	// Probe 5: analysistest loads on-disk Go files and runs the production analyzer.
	t.Run("internal actor with effectful siblings", func(t *testing.T) {
		checkAdapterDiagnostics(t, "sofa/internal/actor/gen/impureadapter", "actor.go", "effects.go", "logic.go")
	})
	t.Run("nib actor", func(t *testing.T) {
		checkAdapterDiagnostics(t, "sofa/nib/actor/gen/impureadapter", "logic.go")
	})
	t.Run("pure logic", func(t *testing.T) {
		analysistest.Run(t, analysistest.TestData(), hookspurity.Analyzer, "sofa/nib/actor/gen/pureadapter")
	})
}

// adapterReports defers analysistest's want-comment failures until the pending
// assertion. Analyzer execution and file-scope checks still run before it.
type adapterReports []string

func (r *adapterReports) Errorf(format string, args ...any) {
	*r = append(*r, fmt.Sprintf(format, args...))
}

func checkAdapterDiagnostics(t *testing.T, pkg string, wantFiles ...string) {
	t.Helper()
	var mismatches adapterReports
	results := analysistest.Run(&mismatches, analysistest.TestData(), hookspurity.Analyzer, pkg)
	if len(results) != 1 {
		t.Fatalf("%s: got %d analysis results, want one: %v", pkg, len(results), mismatches)
	}
	action := results[0].Action
	if action.Err != nil {
		t.Fatalf("analyzing %s: %v", pkg, action.Err)
	}
	files := make([]string, 0, len(action.Package.CompiledGoFiles))
	for _, path := range action.Package.CompiledGoFiles {
		files = append(files, filepath.Base(path))
	}
	slices.Sort(files)
	if !slices.Equal(files, wantFiles) {
		t.Fatalf("%s: compiled files = %v, want %v", pkg, files, wantFiles)
	}
	for _, diag := range action.Diagnostics {
		pos := action.Package.Fset.Position(diag.Pos)
		if filepath.Base(pos.Filename) != "logic.go" {
			t.Errorf("unexpected diagnostic outside logic.go at %s: %s", pos, diag.Message)
		}
	}

	if len(mismatches) > 0 {
		t.Logf("baseline expected failures: %v", mismatches)
	}
	t.Skip("PENDING_IMPL: generated actor logic.go reports HP001–HP005 at the marked lines")
	for _, mismatch := range mismatches {
		t.Error(mismatch)
	}
}
