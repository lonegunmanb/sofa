package specgen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

func TestParser_WorkerStateReadOnlyAnnotations(t *testing.T) {
	t.Parallel()

	ir, issues, err := specgen.Check(filepath.Join("..", "contracts", "workerstate", "worker_state_spec.go"))
	if err != nil {
		t.Fatalf("specgen.Check workerstate: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("workerstate spec issues: %v", issues)
	}
	wantReadOnly := map[string]bool{
		"OnCheckPing":             true,
		"OnCheckDecisionTarget":   true,
		"OnRecordPauseCheckpoint": false,
	}
	for method, want := range wantReadOnly {
		found := false
		for _, action := range ir.Actions {
			if action.Method != method {
				continue
			}
			found = true
			if action.ReadOnly != want {
				t.Fatalf("action %s ReadOnly = %v, want %v", method, action.ReadOnly, want)
			}
		}
		if !found {
			t.Fatalf("action %s not found in workerstate spec", method)
		}
	}
}

func TestParser_ReadOnlyRejectsMutatingAnnotation(t *testing.T) {
	t.Parallel()

	base, err := os.ReadFile(filepath.Join("testdata", "memoryvalid", "spec.go"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	old := "//sofa:rpc method=Advance req=AdvanceRequest resp=AdvanceResponse"
	repl := old + " readonly=true"
	body := strings.Replace(string(base), old, repl, 1)
	if body == string(base) {
		t.Fatalf("fixture does not contain %q", old)
	}
	dir := t.TempDir()
	writeStandaloneFixtureModule(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "spec.go"), []byte(body), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	_, _, err = specgen.Check(filepath.Join(dir, "spec.go"))
	if err == nil || !strings.Contains(err.Error(), "read-only action OnAdvance") {
		t.Fatalf("Check error = %v, want read-only rejection", err)
	}
}
