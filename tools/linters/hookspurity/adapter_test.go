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
	// Probe 2: matching filenames in different package paths have different scope.
	// Probe 3: exact missing wants prove the baseline; pure logic is a negative control.
	// Probe 4: N/A (the analyzer does not persist state or execute fixture code).
	// Probe 5: analysistest loads on-disk Go files and runs the production analyzer.
	actorWants := []adapterWant{
		{4, `\[HP002\].*"net/http"`},
		{5, `\[HP002\].*"os"`},
		{6, `\[HP001\].*import "sync"`},
		{10, `\[HP003\].*"generation"`},
		{22, `\[HP005\].*"cache"`},
		{27, `\[HP005\].*"count"`},
		{34, `\[HP001\].*channel type`},
		{35, `\[HP001\].*goroutine`},
		{36, `\[HP001\].*channel send`},
		{38, `\[HP001\].*channel receive`},
		{42, `\[HP004\].*time\.Now`},
	}
	clockWants := []adapterWant{{6, `\[HP004\].*time\.Now`}}
	for _, tc := range []struct {
		name  string
		pkg   string
		files []string
		wants []adapterWant
	}{
		{"internal actor with effectful siblings", "sofa/internal/actor/gen/impureadapter", []string{"actor.go", "effects.go", "logic.go"}, actorWants},
		{"nib actor", "sofa/nib/actor/gen/impureadapter", []string{"logic.go"}, actorWants},
		{"internal worker adapter outside domain roots", "sofa/internal/worker/gen/admission", []string{"effects.go", "logic.go"}, clockWants},
		{"nib worker", "sofa/nib/worker/gen/workerstate", []string{"logic.go"}, clockWants},
		{"nib session", "sofa/nib/session/gen/turngate", []string{"logic.go"}, clockWants},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkAdapterDiagnostics(t, tc.pkg, tc.wants, tc.files...)
		})
	}
	t.Run("pure logic", func(t *testing.T) {
		const pkg = "sofa/nib/actor/gen/pureadapter"
		reports := runAdapterFixture(t, pkg, "logic.go")
		if len(reports) != 0 {
			t.Fatalf("pure logic produced analysistest errors: %v", reports)
		}
		if matchesMissingAdapterWants(pkg, reports, actorWants) {
			t.Fatal("pure logic with no want comments reproduced the missing-diagnostic baseline")
		}
	})
	t.Run("effectful logic outside generated tree", func(t *testing.T) {
		analysistest.Run(t, analysistest.TestData(), hookspurity.Analyzer, "sofa/nib/worker/workerstate")
	})
}

func TestHooksPurity_HP005AdapterFieldOwnership(t *testing.T) {
	t.Run("effect-side field declared outside logic.go is exempt", func(t *testing.T) {
		const pkg = "sofa/internal/worker/gen/effectboundary"
		reports := runAdapterFixture(t, pkg, "effects.go", "logic.go")
		if len(reports) != 0 {
			t.Fatalf("expected zero diagnostics, got %v", reports)
		}
	})
	t.Run("logic-side mutable field is checked regardless of defined type location", func(t *testing.T) {
		const pkg = "sofa/internal/worker/gen/fieldboundary"
		reports := runAdapterFixture(t, pkg, "effects.go", "logic.go")
		if len(reports) != 0 {
			t.Fatalf("expected the single wanted HP005 diagnostic, got %v", reports)
		}
	})
}

type adapterWant struct {
	line    int
	pattern string
}

// adapterReports captures analysistest errors so the test can distinguish the
// exact missing wants from loading failures, malformed wants, or extra reports.
type adapterReports []string

func (r *adapterReports) Errorf(format string, args ...any) {
	*r = append(*r, fmt.Sprintf(format, args...))
}

func checkAdapterDiagnostics(t *testing.T, pkg string, wants []adapterWant, wantFiles ...string) {
	t.Helper()
	reports := runAdapterFixture(t, pkg, wantFiles...)
	for _, report := range reports {
		t.Error(report)
	}
}

func matchesMissingAdapterWants(pkg string, reports adapterReports, wants []adapterWant) bool {
	return len(wants) > 0 && slices.Equal(reports, missingAdapterReports(pkg, wants))
}

func missingAdapterReports(pkg string, wants []adapterWant) adapterReports {
	reports := make(adapterReports, 0, len(wants))
	for _, want := range wants {
		reports = append(reports, fmt.Sprintf("%s/logic.go:%d: no diagnostic was reported matching %#q", pkg, want.line, want.pattern))
	}
	slices.Sort(reports) // analysistest sorts unfulfilled wants before reporting.
	return reports
}

func runAdapterFixture(t *testing.T, pkg string, wantFiles ...string) adapterReports {
	t.Helper()
	var reports adapterReports
	results := analysistest.Run(&reports, analysistest.TestData(), hookspurity.Analyzer, pkg)
	if len(results) != 1 {
		t.Fatalf("%s: got %d analysis results, want one: %v", pkg, len(results), reports)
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
	return reports
}
