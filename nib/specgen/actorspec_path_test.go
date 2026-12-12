package specgen_test

import (
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

// TestCheck_RecognizesNibActorspecMarker proves the extracted compiler accepts
// specs that import the new public marker package, not only the transitional
// internal/actorspec alias kept for existing contracts.
func TestCheck_RecognizesNibActorspecMarker(t *testing.T) {
	t.Parallel()

	ir, issues, err := specgen.Check(filepath.Join("testdata", "nibvalid"))
	if err != nil {
		t.Fatalf("specgen.Check: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("nib/actorspec fixture must be finding-free, got %v", issues)
	}
	if ir == nil || ir.ActorType != "MergeActor" {
		t.Fatalf("unexpected actor IR: %+v", ir)
	}
}
