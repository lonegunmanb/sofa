package specgen_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

// TestGenerateGo_ModuleImportOverrides proves a generated package can be placed
// under nib/ without importing internal/: the runtime qualifiers the generated
// actor references then resolve to the nib counterparts, while omitting the
// override keeps the legacy internal/ paths every existing package emits.
func TestGenerateGo_ModuleImportOverrides(t *testing.T) {
	t.Parallel()

	ir, issues, err := specgen.Check(filepath.Join("testdata", "nibvalid"))
	if err != nil {
		t.Fatalf("specgen.Check: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("fixture must be finding-free, got %v", issues)
	}

	actorFile := func(files map[string][]byte) string {
		t.Helper()
		for name, body := range files {
			if name == specgen.GoIfaceFileName {
				continue
			}
			return string(body)
		}
		t.Fatalf("no actor file generated")
		return ""
	}

	legacy, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: ir.Package})
	if err != nil {
		t.Fatalf("GenerateGo: %v", err)
	}
	legacyBody := actorFile(legacy)
	for _, want := range []string{
		`"github.com/lonegunmanb/sofa/internal/actorrt"`,
		`"github.com/lonegunmanb/sofa/internal/protocol"`,
	} {
		if !strings.Contains(legacyBody, want) {
			t.Fatalf("default generation must keep the legacy import %s:\n%s", want, legacyBody)
		}
	}

	extracted, err := specgen.GenerateGo(ir, specgen.GoGenOptions{
		Package: ir.Package,
		ModuleImports: map[string]string{
			"actorrt":  "github.com/lonegunmanb/sofa/nib/actorrt",
			"protocol": "github.com/lonegunmanb/sofa/nib/protocol",
		},
	})
	if err != nil {
		t.Fatalf("GenerateGo with overrides: %v", err)
	}
	extractedBody := actorFile(extracted)
	for _, want := range []string{
		`"github.com/lonegunmanb/sofa/nib/actorrt"`,
		`"github.com/lonegunmanb/sofa/nib/protocol"`,
	} {
		if !strings.Contains(extractedBody, want) {
			t.Fatalf("overridden generation must import %s:\n%s", want, extractedBody)
		}
	}
	if strings.Contains(extractedBody, "internal/") {
		t.Fatalf("a generated package under nib/ must never import internal/:\n%s", extractedBody)
	}
}
