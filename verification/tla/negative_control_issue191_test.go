//go:build formal

package tla

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
	"github.com/lonegunmanb/sofa/nib/specgen"
)

const (
	issue191ModelName         = "RunDispatchLiveness"
	issue191SpecPath          = "contracts/actors/run_dispatch_liveness_spec.go"
	issue191ReadyNodeDispatch = "Live_ReadyNodeDispatch"
	issue191DropAction        = "DropInitialDispatch"
	issue191MaxStates         = 1_000
)

// The production model must check liveness after DropInitialDispatch while the
// run remains eligible, w1 stays SUCCEEDED, and w2 stays PENDING. The mutant
// disables only the reminder's fresh w2 dispatch. It retains the loss transition,
// reminder fairness, invariant checks, and liveness obligation.
func TestFormal_Issue191DroppedInitialDispatchNegativeControl(t *testing.T) {
	t.Parallel()
	root, model, cfg := renderIssue191RunDispatchLiveness(t)
	mutant := issue191OmitReadyDispatch(t, model)
	for _, retained := range []string{"Reconcile ==", "WF_vars(Reconcile)"} {
		if !strings.Contains(string(mutant), retained) {
			t.Fatalf("mutant must retain %q", retained)
		}
	}

	requireIssue191TLC(t, root)
	baseline := runStage13TLC(t, root, issue191ModelName, model, cfg)
	if baseline.ExitCode != 0 || !strings.Contains(baseline.Stdout+baseline.Stderr, "No error has been found") {
		t.Fatalf("unmutated model did not satisfy %s (exit %d):\n%s%s", issue191ReadyNodeDispatch, baseline.ExitCode, baseline.Stdout, baseline.Stderr)
	}
	if baseline.DistinctStates <= 0 || baseline.DistinctStates > issue191MaxStates {
		t.Fatalf("distinct states = %d, want 0 < states <= %d", baseline.DistinctStates, issue191MaxStates)
	}
	result := runStage13TLC(t, root, issue191ModelName, mutant, cfg)
	trace := assertStage13Violated(t, result, "Temporal properties were violated")
	assertStage13TraceContains(t, trace, ": <"+issue191DropAction)
	if !strings.Contains(trace, "Stuttering") && !strings.Contains(trace, "Back to state") {
		t.Fatalf("missing infinite starvation suffix in TLC trace:\n%s", trace)
	}
}

// requireIssue191TLC skips only when no pinned TLC jar or runtime can be
// resolved. ResolveJarPath honors TLA2TOOLS_JAR in environments that pre-bake
// the jar outside tools/tla.
func requireIssue191TLC(t *testing.T, root string) {
	t.Helper()
	explicitRunner := strings.TrimSpace(os.Getenv(tlcrunner.RuntimeEnv)) != ""
	if _, err := os.Stat(tlcrunner.ResolveJarPath(root)); err != nil {
		if explicitRunner {
			t.Fatalf("pinned TLC jar is missing while %s is set: %v", tlcrunner.RuntimeEnv, err)
		}
		t.Skipf("pinned TLC jar is missing; run scripts/fetch-tla2tools first: %v", err)
	}
	if _, err := tlcrunner.DetectRuntime(nil); err != nil {
		if explicitRunner {
			t.Fatalf("no TLC runtime available while %s is set: %v", tlcrunner.RuntimeEnv, err)
		}
		t.Skipf("no TLC runtime available for the formal check: %v", err)
	}
}

func renderIssue191RunDispatchLiveness(t *testing.T) (string, []byte, []byte) {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	specPath := filepath.Join(root, filepath.FromSlash(issue191SpecPath))
	ir, issues, err := specgen.Check(specPath)
	if err != nil {
		t.Fatalf("specgen.Check(%s): %v", specPath, err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected %s spec issue: %s", issue191ModelName, issue.String())
	}
	if ir.Name != issue191ModelName {
		t.Fatalf("actor model = %q, want %q", ir.Name, issue191ModelName)
	}
	tla, cfg, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA(%s): %v", issue191ModelName, err)
	}
	for _, name := range []string{issue191DropAction, issue191ReadyNodeDispatch} {
		if !strings.Contains(string(tla), "\n"+name+" ==") {
			t.Fatalf("generated %s module is missing %s", issue191ModelName, name)
		}
	}
	if !strings.Contains(string(cfg), "\n  "+issue191ReadyNodeDispatch+"\n") {
		t.Fatalf("generated %s.cfg is missing %s", issue191ModelName, issue191ReadyNodeDispatch)
	}
	assertIssue191CommittedArtifacts(t, root, tla, cfg)
	return root, tla, cfg
}

func assertIssue191CommittedArtifacts(t *testing.T, root string, tla, cfg []byte) {
	t.Helper()
	generatedDir := filepath.Join(root, filepath.FromSlash(tlcrunner.GeneratedRelDir))
	for _, item := range []struct {
		name string
		data []byte
	}{
		{issue191ModelName + ".tla", tla},
		{issue191ModelName + ".cfg", cfg},
	} {
		committed, err := os.ReadFile(filepath.Join(generatedDir, item.name))
		if err != nil {
			t.Fatalf("read committed generated artifact %s: %v", item.name, err)
		}
		if !bytes.Equal(bytes.ReplaceAll(committed, []byte("\r\n"), []byte("\n")), bytes.ReplaceAll(item.data, []byte("\r\n"), []byte("\n"))) {
			t.Fatalf("committed %s drifted from generator output; regenerate with sofa-spec-gen", item.name)
		}
	}
}

// Suppress fresh ready-node admission while retaining the reminder fairness and
// the initial-loss transition.
func issue191OmitReadyDispatch(t *testing.T, model []byte) []byte {
	t.Helper()
	return replaceStage13Once(t, model,
		`!.ready_status = "RUNNING"`,
		`!.ready_status = "PENDING"`,
	)
}
