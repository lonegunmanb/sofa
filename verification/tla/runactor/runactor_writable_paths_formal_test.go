//go:build formal

package runactor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
)

const (
	issue209ModelName = "RunActorWritablePaths"
	issue209ModelDir  = "verification/tla/runactor"
	issue209MaxStates = 250_000
	issue209Timeout   = 5 * time.Minute
)

var issue209Reentries = []struct {
	name     string
	disjunct string
}{
	{"MergeRework", `    \/ \E n \in Nodes : MergeRework(n)`},
	{"TrapRework", `    \/ \E n \in Nodes : TrapRework(n)`},
	{"Resume", `    \/ \E n \in Nodes : Resume(n)`},
	{"Diverge", `    \/ \E n \in Nodes : Diverge(n)`},
}

// TestFormal_Issue209WritablePathsPositive proves the committed model satisfies both
// granted_writable_paths obligations across every re-entry transition.
func TestFormal_Issue209WritablePathsPositive(t *testing.T) {
	t.Parallel()
	root, model, cfg := readIssue209Model(t)
	for _, invariant := range []string{
		"GrantedWritablePathsMonotonicAcrossEpochs",
		"GrantedWritablePathsNodeIsolated",
	} {
		if !strings.Contains(string(model), "\n"+invariant+" ==") {
			t.Fatalf("model does not define %s", invariant)
		}
		if !strings.Contains(string(cfg), "\n  "+invariant+"\n") {
			t.Fatalf("cfg does not enable %s", invariant)
		}
	}
	res, err := runIssue209TLC(t, root, model, cfg)
	if err != nil {
		t.Fatalf("TLC runner for unmutated %s: %v", issue209ModelName, err)
	}
	combined := res.Stdout + res.Stderr
	if res.ExitCode != 0 || !strings.Contains(combined, "No error has been found") {
		t.Fatalf("unmutated model did not pass TLC (exit %d):\n%s", res.ExitCode, combined)
	}
	if res.DistinctStates <= 0 || res.DistinctStates > issue209MaxStates {
		t.Fatalf("distinct states = %d, want 0 < states <= %d", res.DistinctStates, issue209MaxStates)
	}
}

// TestFormal_Issue209DropOnReentryNegativeControls mutates each re-entry transition to drop
// active grants the way Issue #208 did before the fix. Every mutant must be rejected by TLC while
// the runner itself reports no execution error (err == nil && res.ExitCode != 0).
func TestFormal_Issue209DropOnReentryNegativeControls(t *testing.T) {
	t.Parallel()
	root, model, cfg := readIssue209Model(t)
	cases := []struct {
		name     string
		keep     string
		actions  []string
		issue208 bool
	}{
		{
			name:     "merge_rework_issue208_drop",
			keep:     "keepMerge",
			actions:  []string{"Grant", "MergeRework", "Dispatch"},
			issue208: true,
		},
		{
			name:    "trap_rework_drop",
			keep:    "keepTrap",
			actions: []string{"Grant", "ParkTrap", "TrapRework", "Dispatch"},
		},
		{
			name:    "resume_drop",
			keep:    "keepResume",
			actions: []string{"Grant", "Fail", "Resume", "Dispatch"},
		},
		{
			name:    "diverge_drop",
			keep:    "keepDiverge",
			actions: []string{"Grant", "Diverge", "Dispatch"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutant := replaceIssue209Once(t, model,
				"IF "+tc.keep+" THEN grants[n] ELSE {}",
				"IF FALSE THEN grants[n] ELSE {}",
			)
			mutant = replaceIssue209Once(t, mutant,
				"IF "+tc.keep+" THEN nextEpoch ELSE 0",
				"IF FALSE THEN nextEpoch ELSE 0",
			)
			res, err := runIssue209TLC(t, root, mutant, cfg)
			combined := requireIssue209Counterexample(t, res, err,
				"Invariant GrantedWritablePathsMonotonicAcrossEpochs is violated")
			assertIssue209TraceContains(t, combined, append([]string{": <Grant"}, traceActions(tc.actions)...)...)
		})
	}
}

// TestFormal_Issue209NodeIsolationNegativeControl leaks a grant from one node's active set into
// every sibling's dispatched effective allowlist. The node-isolation invariant must reject it.
func TestFormal_Issue209NodeIsolationNegativeControl(t *testing.T) {
	t.Parallel()
	root, model, cfg := readIssue209Model(t)
	mutant := replaceIssue209Once(t, model,
		`[lastDispatched EXCEPT ![n] = Effective(n)]`,
		`[lastDispatched EXCEPT ![n] = Effective(n) \cup ActiveGrantedWritablePaths(1) \cup ActiveGrantedWritablePaths(2)]`,
	)
	res, err := runIssue209TLC(t, root, mutant, cfg)
	combined := requireIssue209Counterexample(t, res, err,
		"Invariant GrantedWritablePathsNodeIsolated is violated")
	assertIssue209TraceContains(t, combined, ": <Grant", ": <Dispatch")
}

// TestFormal_Issue209ReentryReachability proves every re-entry transition can actually carry a
// grant into a later epoch dispatch, and that the sibling-isolation witness is reachable.
func TestFormal_Issue209ReentryReachability(t *testing.T) {
	t.Parallel()
	root, model, cfg := readIssue209Model(t)
	for _, tc := range issue209Reentries {
		t.Run(tc.name, func(t *testing.T) {
			isolated := isolateIssue209Reentry(t, model, tc.name)
			witnessCfg := appendIssue209Config(t, cfg, "INVARIANT NoCrossEpochSingleNodeGrant")
			res, err := runIssue209TLC(t, root, isolated, witnessCfg)
			combined := requireIssue209Counterexample(t, res, err,
				"Invariant NoCrossEpochSingleNodeGrant is violated")
			assertIssue209TraceContains(t, combined, ": <Grant", ": <"+tc.name, ": <Dispatch")
		})
	}
	t.Run("sibling_isolation_witness", func(t *testing.T) {
		witnessCfg := appendIssue209Config(t, cfg, "INVARIANT NoSiblingIsolationWitness")
		res, err := runIssue209TLC(t, root, model, witnessCfg)
		combined := requireIssue209Counterexample(t, res, err,
			"Invariant NoSiblingIsolationWitness is violated")
		assertIssue209TraceContains(t, combined, ": <Grant", ": <Dispatch")
		if !strings.Contains(combined, ": <MergeRework") && !strings.Contains(combined, ": <TrapRework") &&
			!strings.Contains(combined, ": <Resume") && !strings.Contains(combined, ": <Diverge") {
			t.Fatalf("isolation witness trace lacks a re-entry transition:\n%s", combined)
		}
	})
}

func readIssue209Model(t *testing.T) (string, []byte, []byte) {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	explicitRunner := strings.TrimSpace(os.Getenv(tlcrunner.RuntimeEnv)) != ""
	if _, err := os.Stat(tlcrunner.ResolveJarPath(root)); err != nil {
		if explicitRunner {
			t.Fatalf("pinned TLC jar is missing while %s is set; run scripts/fetch-tla2tools first: %v",
				tlcrunner.RuntimeEnv, err)
		}
		t.Skipf("pinned TLC jar is missing; run scripts/fetch-tla2tools first: %v", err)
	}
	if _, err := tlcrunner.DetectRuntime(nil); err != nil {
		if explicitRunner {
			t.Fatalf("no TLC runtime available while %s is set: %v", tlcrunner.RuntimeEnv, err)
		}
		t.Skipf("no TLC runtime available for the formal check: %v", err)
	}
	model, err := os.ReadFile(filepath.Join(root, issue209ModelDir, issue209ModelName+".tla"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := os.ReadFile(filepath.Join(root, issue209ModelDir, issue209ModelName+".cfg"))
	if err != nil {
		t.Fatal(err)
	}
	return root, model, cfg
}

func runIssue209TLC(t *testing.T, root string, tla, cfg []byte) (tlcrunner.Result, error) {
	t.Helper()
	dir := t.TempDir()
	tlaPath := filepath.Join(dir, issue209ModelName+".tla")
	cfgPath := filepath.Join(dir, issue209ModelName+".cfg")
	if err := os.WriteFile(tlaPath, tla, 0o644); err != nil {
		t.Fatalf("write %s: %v", tlaPath, err)
	}
	if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
		t.Fatalf("write %s: %v", cfgPath, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), issue209Timeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	return runner.Verify(ctx, tlcrunner.ModelArtifact{
		Name: issue209ModelName, Dir: dir, TLAFile: tlaPath, CFGFile: cfgPath, TLA: tla, CFG: cfg,
	})
}

func replaceIssue209Once(t *testing.T, src []byte, old, replacement string) []byte {
	t.Helper()
	text := string(src)
	if n := strings.Count(text, old); n != 1 {
		t.Fatalf("expected exactly one occurrence of %q, found %d", old, n)
	}
	return []byte(strings.Replace(text, old, replacement, 1))
}

func appendIssue209Config(t *testing.T, cfg []byte, extra string) []byte {
	t.Helper()
	if !strings.HasSuffix(string(cfg), "\n") {
		cfg = append(cfg, '\n')
	}
	return append(append([]byte{}, cfg...), []byte(extra+"\n")...)
}

func requireIssue209Counterexample(t *testing.T, res tlcrunner.Result, err error, want string) string {
	t.Helper()
	if err != nil {
		t.Fatalf("expected a clean TLC verdict (err == nil) for the mutated model, got %v", err)
	}
	if res.ExitCode == 0 {
		t.Fatalf("mutated model exited 0; expected %q:\n%s%s", want, res.Stdout, res.Stderr)
	}
	combined := res.Stdout + res.Stderr
	if !strings.Contains(combined, want) {
		t.Fatalf("TLC output does not contain %q:\n%s", want, combined)
	}
	return combined
}

func assertIssue209TraceContains(t *testing.T, combined string, needles ...string) {
	t.Helper()
	for _, needle := range needles {
		if !strings.Contains(combined, needle) {
			t.Fatalf("counterexample trace does not contain %q:\n%s", needle, combined)
		}
	}
}

func isolateIssue209Reentry(t *testing.T, model []byte, keep string) []byte {
	t.Helper()
	for _, reentry := range issue209Reentries {
		if reentry.name == keep {
			continue
		}
		model = replaceIssue209Once(t, model, reentry.disjunct, `    \/ FALSE`)
	}
	return model
}

func traceActions(actions []string) []string {
	out := make([]string, 0, len(actions))
	for _, action := range actions {
		out = append(out, ": <"+action)
	}
	return out
}
