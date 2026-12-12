package specgen_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/specgen"
)

// TestGenTLA_QualifiedRequestStruct proves the TLA+ backend resolves the field
// list of a request struct declared in another package. Slice 129d binds the
// generated ProcessRegistry actor to the frozen production protocol types, so
// the spec never re-declares those request structs and the backend has to read
// their fields from the imported package. Since slice 183 moved those types to
// nib/actor/registry, the fixture's `internal/actor/registry` binding also
// exercises the transitional real-type-alias hop that the resolver must follow.
func TestGenTLA_QualifiedRequestStruct(t *testing.T) {
	ir, issues, err := specgen.Check(filepath.Join("testdata", "qualifiedreq"))
	if err != nil {
		t.Fatalf("specgen.Check: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("the qualifiedreq fixture must be finding-free, got %v", issues)
	}
	module, _, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("GenerateTLA: %v", err)
	}
	body := actionBody(t, string(module), "ClaimSlot")
	if !strings.Contains(body, "claim_held") {
		t.Fatalf("the qualified request field must reach the rendered action:\n%s", body)
	}
}
