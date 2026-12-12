package specgen_test

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

// loadNibValidIR parses the nib-local fixture once so every assertion below runs
// against the same, finding-free actor IR.
func loadNibValidIR(t *testing.T) *specgen.ActorSpecIR {
	t.Helper()

	ir, issues, err := specgen.Check(filepath.Join("testdata", "nibvalid"))
	if err != nil {
		t.Fatalf("specgen.Check: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("nib fixture must be finding-free, got %v", issues)
	}
	return ir
}

// TestNibSubstrateImports_CoversEveryRuntimeQualifier pins the contract the CLI
// relies on: the override map must name exactly the substrate qualifiers the Go
// backend emits, so a nib target can never fall back to an internal import.
func TestNibSubstrateImports_CoversEveryRuntimeQualifier(t *testing.T) {
	t.Parallel()

	got := specgen.NibSubstrateImports()
	want := map[string]string{
		"actorrt":  specgen.NibActorRTImportPath,
		"protocol": specgen.NibProtocolImportPath,
	}
	if len(got) != len(want) {
		t.Fatalf("NibSubstrateImports() = %v, want %v", got, want)
	}
	for qualifier, path := range want {
		if got[qualifier] != path {
			t.Fatalf("NibSubstrateImports()[%q] = %q, want %q", qualifier, got[qualifier], path)
		}
		if !strings.HasPrefix(path, "github.com/lonegunmanb/sofa/nib/") {
			t.Fatalf("substrate import %q must live under nib/", path)
		}
	}
}

// TestNibSubstrateImports_ReturnsIndependentCopy keeps the CLI from corrupting
// package state: cmd/sofa-spec-gen hands the map straight to GoGenOptions and
// nothing else, but a shared map would leak one unit's edits into the next.
func TestNibSubstrateImports_ReturnsIndependentCopy(t *testing.T) {
	t.Parallel()

	first := specgen.NibSubstrateImports()
	first["actorrt"] = "example.com/mutated"

	second := specgen.NibSubstrateImports()
	if second["actorrt"] != specgen.NibActorRTImportPath {
		t.Fatalf("NibSubstrateImports() is aliased: second call returned %q", second["actorrt"])
	}
}

// TestGenerateGo_SubstrateImportsSelectsNibTree proves a target under nib/
// renders nil-boundary-safe imports: the generated actor reaches the runtime
// through nib/actorrt and nib/protocol and never names an internal package.
func TestGenerateGo_SubstrateImportsSelectsNibTree(t *testing.T) {
	t.Parallel()

	ir := loadNibValidIR(t)
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{
		Package:          ir.Package,
		SubstrateImports: specgen.NibSubstrateImports(),
	})
	if err != nil {
		t.Fatalf("GenerateGo: %v", err)
	}
	source := string(files[goActorFileName(t, files)])
	for _, want := range []string{
		`"github.com/lonegunmanb/sofa/nib/actorrt"`,
		`"github.com/lonegunmanb/sofa/nib/protocol"`,
	} {
		if !strings.Contains(source, want) {
			t.Fatalf("generated actor must import %s:\n%s", want, source)
		}
	}
	for _, forbidden := range []string{"sofa/internal/actorrt", "sofa/internal/protocol"} {
		if strings.Contains(source, forbidden) {
			t.Fatalf("nib-generated actor must not import %s:\n%s", forbidden, source)
		}
	}

	// The override must only rewrite import paths: every rendered statement has
	// to stay byte identical, otherwise the extraction would change behaviour.
	internalFiles, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: ir.Package})
	if err != nil {
		t.Fatalf("GenerateGo (default): %v", err)
	}
	normalized := strings.NewReplacer(
		specgen.NibActorRTImportPath, "github.com/lonegunmanb/sofa/internal/actorrt",
		specgen.NibProtocolImportPath, "github.com/lonegunmanb/sofa/internal/protocol",
	).Replace(source)
	if normalized != string(internalFiles[goActorFileName(t, files)]) {
		t.Fatal("the nib substrate override must change import paths only")
	}
}

// TestGenerateGo_DefaultKeepsInternalRuntime pins the byte-identical guarantee
// for every actor that still generates into internal/...: an empty
// SubstrateImports map must reproduce the historical import block exactly.
func TestGenerateGo_DefaultKeepsInternalRuntime(t *testing.T) {
	t.Parallel()

	ir := loadNibValidIR(t)
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: ir.Package})
	if err != nil {
		t.Fatalf("GenerateGo: %v", err)
	}
	source := string(files[goActorFileName(t, files)])
	for _, want := range []string{
		`"github.com/lonegunmanb/sofa/internal/actorrt"`,
		`"github.com/lonegunmanb/sofa/internal/protocol"`,
	} {
		if !strings.Contains(source, want) {
			t.Fatalf("default generation must import %s:\n%s", want, source)
		}
	}
	if strings.Contains(source, "sofa/nib/actorrt") {
		t.Fatalf("default generation must not import the nib substrate:\n%s", source)
	}
}

// TestGoGeneratedFileNames_MatchesGenerateGoOutput keeps the CLI's
// resolve-before-generate step honest: the names it scans for must be exactly
// the files GenerateGo emits, or the drift gate would silently skip a package.
func TestGoGeneratedFileNames_MatchesGenerateGoOutput(t *testing.T) {
	t.Parallel()

	ir := loadNibValidIR(t)
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: ir.Package})
	if err != nil {
		t.Fatalf("GenerateGo: %v", err)
	}
	emitted := make([]string, 0, len(files))
	for name := range files {
		emitted = append(emitted, name)
	}
	sort.Strings(emitted)

	declared := specgen.GoGeneratedFileNames(ir)
	sort.Strings(declared)
	if strings.Join(declared, ",") != strings.Join(emitted, ",") {
		t.Fatalf("GoGeneratedFileNames = %v, GenerateGo emitted %v", declared, emitted)
	}
	if len(declared) == 0 {
		t.Fatal("GoGeneratedFileNames must never be empty for a valid IR")
	}
	if got := specgen.GoGeneratedFileNames(nil); got != nil {
		t.Fatalf("GoGeneratedFileNames(nil) = %v, want nil", got)
	}
}

// goActorFileName picks the actor-specific generated file, mirroring the rule
// cmd/sofa-spec-gen uses to identify a generated package.
func goActorFileName(t *testing.T, files map[string][]byte) string {
	t.Helper()

	for name := range files {
		if name != specgen.GoIfaceFileName {
			return name
		}
	}
	t.Fatalf("generated output holds only %s", specgen.GoIfaceFileName)
	return ""
}
