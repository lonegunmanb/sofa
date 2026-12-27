//go:build formal

package tla

import (
	"strings"
	"testing"
)

const (
	issue185ArtifactScopeInvariant = "Inv_ForceAcceptedArtifactUsesProducerScope"
	issue185BaseAnchorInvariant    = "Inv_DivergedBaseAnchorSurvivesSourceDelete"
)

// The bounded model needs separate producer, published and consumer scope identities
// (including unequal producer/consumer attempts), plus independently owned source and
// child refs. The invariants must compare those identities. Each mutation changes only
// the named action's state update.
func TestFormal_Issue185ArtifactAndBaseAnchorNegativeControls(t *testing.T) {
	t.Parallel()
	root, tla, cfg := renderIssue165RunInterventionGit(t)
	if !t.Run("unmutated_model", func(t *testing.T) {
		// PENDING_IMPL: confirm the baseline before attempting to falsify the new invariants.
		if strings.TrimSpace(string(tla)) == "" || strings.TrimSpace(string(cfg)) == "" {
			t.Fatal("generated model artifacts must be non-empty")
		}
		t.Skip("pending implementation in next worker")
		requireStage13Prereqs(t)
		result := runStage13TLC(t, root, issue165ModelName, tla, cfg)
		if result.ExitCode != 0 || !strings.Contains(result.Stdout+result.Stderr, "No error has been found") {
			t.Fatalf("unmutated %s did not pass TLC (exit %d):\n%s%s", issue165ModelName, result.ExitCode, result.Stdout, result.Stderr)
		}
	}) {
		return
	}
	for _, tc := range []struct {
		name, action, original, replacement, invariant string
		trace                                          []string
	}{
		{
			name: "force_succeed_drops_producer_scope", action: "ForceSucceed",
			original:    `!.published_artifact_scope = state.producer_artifact_scope`,
			replacement: `!.published_artifact_scope = "UNSCOPED"`,
			invariant:   issue185ArtifactScopeInvariant, trace: []string{"ForceSucceed"},
		},
		{
			name: "diverge_records_base_as_work", action: "Diverge",
			original: `!.child_anchor_kind = "BASE_BRANCH"`, replacement: `!.child_anchor_kind = "WORK_BRANCH"`,
			invariant: issue185BaseAnchorInvariant, trace: []string{"ForceSucceed", "Diverge"},
		},
		{
			name: "delete_source_also_drops_child_base", action: "DeleteRun",
			original:    `!.source_base_anchored = FALSE`,
			replacement: `!.source_base_anchored = FALSE, !.child_base_anchored = FALSE`,
			invariant:   issue185BaseAnchorInvariant, trace: []string{"ForceSucceed", "Diverge", "DeleteRun"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// PENDING_IMPL: RunInterventionGit currently has neither artifact scope nor diverge/ref ownership.
			if strings.TrimSpace(tc.action) == "" || strings.TrimSpace(tc.invariant) == "" {
				t.Fatal("negative control fixture must name an action and invariant")
			}
			t.Skip("pending implementation in next worker")
			if !strings.Contains(string(tla), "\n"+tc.invariant+" ==") || !strings.Contains(string(cfg), "\n  "+tc.invariant+"\n") {
				t.Fatalf("%s must be defined and enabled in the generated model", tc.invariant)
			}
			mutant := mutateIssue165Action(t, tla, tc.action, func(body string) string {
				return strings.ReplaceAll(body, tc.original, tc.replacement)
			})
			runIssue165NegativeControl(t, root, mutant, cfg, tc.invariant, tc.trace...)
		})
	}
}
