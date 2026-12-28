//go:build formal

package tla

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
	"github.com/lonegunmanb/sofa/nib/specgen"
)

const (
	issue190Model     = "RunMirrorMonotonicity"
	issue190Spec      = "contracts/actors/run_mirror_monotonicity_spec.go"
	issue190Invariant = "Inv_MirrorEpochMonotonicity"
	issue190Capture   = "CaptureMirrorWrite"
	issue190Cancel    = "Cancel"
	issue190Force     = "ForceSucceed"
	issue190Commit    = "CommitMirrorWrite"
)

func TestFormal_Issue190MissingDependenciesFailsClosed(t *testing.T) {
	t.Parallel()
	missingRuntime := func(name string) (string, error) {
		return "", fmt.Errorf("%s not found", name)
	}
	missingJar := filepath.Join(t.TempDir(), "tla2tools.jar")
	if err := issue190CheckDependencies(missingJar, missingRuntime); err == nil || !strings.Contains(err.Error(), "pinned TLC jar") {
		t.Fatalf("missing TLC jar must fail closed with a dependency diagnostic, got %v", err)
	}
	jar := filepath.Join(t.TempDir(), "tla2tools.jar")
	if err := os.WriteFile(jar, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := issue190CheckDependencies(jar, missingRuntime); err == nil || !strings.Contains(err.Error(), "executable TLC runtime") {
		t.Fatalf("missing TLC runtime must fail closed with a dependency diagnostic, got %v", err)
	}
}

// Capture and commit must be separate: the pending epoch must survive a
// rerun so removing the fence can overwrite the newer clear.
func TestFormal_Issue190UnfencedMirrorWriteNegativeControl(t *testing.T) {
	t.Parallel()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, filepath.FromSlash(issue190Spec))
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	ir, issues, err := specgen.Check(path)
	if err != nil || len(issues) != 0 {
		t.Fatalf("specgen.Check(%s): %v, %v", issue190Spec, err, issues)
	}
	if ir.Name != issue190Model {
		t.Fatalf("model name = %q, want %q", ir.Name, issue190Model)
	}
	model, cfg, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{issue190Cancel, issue190Force} {
		if !strings.Contains(string(model), "\n"+action+" ==") {
			t.Fatalf("%s must model the %s supersession transition", issue190Model, action)
		}
	}
	if !strings.Contains(string(model), "\n"+issue190Invariant+" ==") || !strings.Contains(string(cfg), "\n  "+issue190Invariant+"\n") {
		t.Fatalf("%s must be defined and enabled", issue190Invariant)
	}
	mutant := issue190RemoveFence(t, model)
	cancelMutant := issue190RemoveGuard(t, model, issue190Commit, `(state.run_status # "DELETED")`, "TRUE", "cancel/delete")
	forceMutant := issue190RemoveGuard(t, model, issue190Commit, `(state.pending_generation = state.current_generation)`, "TRUE", "ForceSucceed")
	requireIssue190TLC(t, root)
	baseline := runStage13TLC(t, root, issue190Model, model, cfg)
	if baseline.ExitCode != 0 || baseline.DistinctStates <= 0 || !strings.Contains(baseline.Stdout+baseline.Stderr, "No error has been found") {
		t.Fatalf("original model did not pass TLC (exit %d):\n%s%s", baseline.ExitCode, baseline.Stdout, baseline.Stderr)
	}
	result := runStage13TLC(t, root, issue190Model, mutant, cfg)
	trace := assertStage13Violated(t, result, "Invariant "+issue190Invariant+" is violated")
	for _, action := range []string{issue190Capture, "RerunNode", issue190Commit} {
		_, rest, ok := strings.Cut(trace, ": <"+action)
		if !ok {
			t.Fatalf("counterexample lacks ordered %s transition:\n%s%s", action, result.Stdout, result.Stderr)
		}
		trace = rest
	}
	for _, tc := range []struct {
		name, action string
		mutant       []byte
	}{
		{name: "cancel_delete", action: issue190Cancel, mutant: cancelMutant},
		{name: "same_epoch_force_succeed", action: issue190Force, mutant: forceMutant},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := runStage13TLC(t, root, issue190Model, tc.mutant, cfg)
			trace := assertStage13Violated(t, result, "Invariant "+issue190Invariant+" is violated")
			assertStage13TraceContains(t, trace, ": <"+issue190Capture)
			assertStage13TraceContains(t, trace, ": <"+tc.action)
			assertStage13TraceContains(t, trace, ": <"+issue190Commit)
		})
	}
}

// requireIssue190TLC fails closed instead of skipping: explicitly selecting the
// Issue190 formal check must never report success when TLC could not run.
func requireIssue190TLC(t *testing.T, root string) {
	t.Helper()
	if err := issue190DependencyError(root, nil); err != nil {
		t.Fatal(err)
	}
}

func issue190DependencyError(root string, look func(string) (string, error)) error {
	return issue190CheckDependencies(tlcrunner.ResolveJarPath(root), look)
}

func issue190CheckDependencies(jarPath string, look func(string) (string, error)) error {
	if _, err := os.Stat(jarPath); err != nil {
		return fmt.Errorf("pinned TLC jar is required for the Issue190 formal check (run scripts/fetch-tla2tools): %w", err)
	}
	if _, err := tlcrunner.DetectRuntime(look); err != nil {
		return fmt.Errorf("an executable TLC runtime is required for the Issue190 formal check: %w", err)
	}
	return nil
}

func issue190RemoveGuard(t *testing.T, model []byte, action, guard, replacement, label string) []byte {
	t.Helper()
	count := 0
	mutant := mutateIssue165Action(t, model, action, func(body string) string {
		return mutateIssue165Guards(body, func(guards, update string) string {
			count += strings.Count(guards, guard)
			return strings.ReplaceAll(guards, guard, replacement)
		})
	})
	if count != 1 {
		t.Fatalf("removed %d %s guard(s), want exactly one", count, label)
	}
	return mutant
}

func issue190RemoveFence(t *testing.T, model []byte) []byte {
	t.Helper()
	const guard = `(state.pending_epoch = state.current_epoch)`
	count := 0
	mutant := mutateIssue165Action(t, model, issue190Commit, func(body string) string {
		return mutateIssue165Guards(body, func(guards, update string) string {
			count += strings.Count(guards, guard)
			return strings.ReplaceAll(guards, guard, "TRUE")
		})
	})
	if count != 1 {
		t.Fatalf("removed %d commit guards, want exactly one", count)
	}
	return mutant
}
