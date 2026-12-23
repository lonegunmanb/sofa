//go:build formal

package merge_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/tlcrunner"
	"github.com/lonegunmanb/sofa/nib/specgen"
)

// formalTimeout bounds one containerised TLC run. The Merge model has a much
// larger reachable state space than the registry model because it carries three
// independent single-flight program counters, so it gets a wider budget.
const formalTimeout = 30 * time.Minute

// mergeModelDir is the committed model location, relative to this package.
var mergeModelDir = filepath.FromSlash("../../../../verification/tla/generated")

// The specs and the cluster declaration are the single source of truth for both
// the Go actors and the TLA+ models, relative to this package.
const (
	mergeSpec          = "../../../../contracts/actors/merge_spec.go"
	registrySpec       = "../../../../contracts/actors/registry_spec.go"
	mergeComposeDecl   = "merge_registry_compose.go"
	mergeComposeSource = "../../../../contracts/actors/" + mergeComposeDecl
)

// TestFormal_MergeModelsAreGeneratedFromSpecs re-renders both models from their
// specs and fails when the committed .tla/.cfg drifted, so a hand-edited
// generated file cannot pass the gate.
func TestFormal_MergeModelsAreGeneratedFromSpecs(t *testing.T) {
	merge := renderMergeModel(t)
	cluster := renderMergeClusterModel(t)
	for _, artifact := range []struct {
		file  string
		bytes []byte
	}{
		{"Merge.tla", merge.tla},
		{"Merge.cfg", merge.cfg},
		{"MergeRegistryCluster.tla", cluster.tla},
		{"MergeRegistryCluster.cfg", cluster.cfg},
	} {
		onDisk, err := os.ReadFile(filepath.Join(mergeModelDir, artifact.file))
		if err != nil {
			t.Fatalf("read committed %s: %v", artifact.file, err)
		}
		if !bytes.Equal(onDisk, artifact.bytes) {
			t.Fatalf("%s drifted from contracts/actors; regenerate with `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --spec contracts/actors/registry_spec.go --compose contracts/actors/%s --tla-out verification/tla/generated`",
				artifact.file, mergeComposeDecl)
		}
	}
}

func mergeProofMatchesLock(root, name string, tla, cfg []byte) (int64, bool) {
	if os.Getenv("SOFA_TLA_FORCE") == "1" {
		return 0, false
	}
	lock, err := tlcrunner.LoadLock(filepath.Join(root, filepath.FromSlash(tlcrunner.LockRelPath)))
	if err != nil || lock == nil {
		return 0, false
	}
	jarSHA, err := tlcrunner.FileSHA256(filepath.Join(root, filepath.FromSlash(tlcrunner.JarRelPath)))
	if err != nil || jarSHA == "" || jarSHA != lock.TLA2ToolsSHA256 {
		return 0, false
	}
	rec, ok := lock.Models[name]
	if !ok || rec.DistinctStates <= 0 {
		return 0, false
	}
	if rec.ArtifactSHA256 != tlcrunner.ComputeModelArtifactSHA256(tla, cfg) {
		return 0, false
	}
	return rec.DistinctStates, true
}

// TestFormal_MergePassesSafetyAndLiveness runs the real containerised TLC over
// Merge.tla: every safety invariant must hold and the task-backed progress
// properties must not be violated.
func TestFormal_MergePassesSafetyAndLiveness(t *testing.T) {
	root, ok := requireMergeFormalRuntime(t)
	if !ok {
		return
	}
	model := renderMergeModel(t)
	for _, property := range []string{
		"Live_TryDispatchProgress",
		"Live_SubmitTaskProgress",
		"Live_TrackTaskProgress",
		"Live_AdoptTerminalProgress",
		"Live_AckTerminalProgress",
		"Live_CancelInFlightTaskProgress",
	} {
		if !strings.Contains(string(model.cfg), property) {
			t.Fatalf("Merge.cfg no longer checks the %s liveness property:\n%s", property, model.cfg)
		}
	}
	if states, matched := mergeProofMatchesLock(root, "Merge", model.tla, model.cfg); matched {
		t.Logf("Merge: SKIP redundant TLC (matched %s, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)", tlcrunner.LockRelPath, states)
		return
	}
	result := verifyMergeModel(t, root, "Merge", model)
	combined := result.Stdout + result.Stderr
	if result.ExitCode != 0 {
		if runtimeUnavailable(result) {
			t.Skipf("TLC could not run in this environment: the pinned image %s is unavailable (no states were explored, so this is not a model verdict):\n%s", tlcrunner.DefaultImage, result.Stderr)
		}
		t.Fatalf("TLC rejected Merge (exit=%d):\n%s", result.ExitCode, combined)
	}
	if result.DistinctStates == 0 {
		t.Fatalf("TLC reported success without exploring any state:\n%s", combined)
	}
	if strings.Contains(combined, "violated") {
		t.Fatalf("TLC reported a violation for Merge:\n%s", combined)
	}
	t.Logf("Merge: exit=%d distinct_states=%d in %s", result.ExitCode, result.DistinctStates, result.Duration)
}

// TestFormal_MergeClusterPassesSafetyAndLiveness proves the composed cluster
// still composes after MergeActor stopped being compose-only: the two-step claim
// handshake now crosses a real generated state machine.
func TestFormal_MergeClusterPassesSafetyAndLiveness(t *testing.T) {
	root, ok := requireMergeFormalRuntime(t)
	if !ok {
		return
	}
	model := renderMergeClusterModel(t)
	if states, matched := mergeProofMatchesLock(root, "MergeRegistryCluster", model.tla, model.cfg); matched {
		t.Logf("MergeRegistryCluster: SKIP redundant TLC (matched %s, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)", tlcrunner.LockRelPath, states)
		return
	}
	result := verifyMergeModel(t, root, "MergeRegistryCluster", model)
	combined := result.Stdout + result.Stderr
	if result.ExitCode != 0 {
		if runtimeUnavailable(result) {
			t.Skipf("TLC could not run in this environment: the pinned image %s is unavailable (no states were explored, so this is not a model verdict):\n%s", tlcrunner.DefaultImage, result.Stderr)
		}
		t.Fatalf("TLC rejected MergeRegistryCluster (exit=%d):\n%s", result.ExitCode, combined)
	}
	if result.DistinctStates == 0 {
		t.Fatalf("TLC reported success without exploring any cluster state:\n%s", combined)
	}
	if strings.Contains(combined, "violated") {
		t.Fatalf("TLC reported a violation for MergeRegistryCluster:\n%s", combined)
	}
}

// TestFormal_MergeLedgerMatchesCommittedArtifacts proves the committed
// proofs.lock.json still fingerprints both models, so a hand-edited .tla/.cfg or
// an unrefreshed ledger fails the gate without booting a container.
func TestFormal_MergeLedgerMatchesCommittedArtifacts(t *testing.T) {
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	merge := renderMergeModel(t)
	cluster := renderMergeClusterModel(t)
	models := []tlcrunner.ModelArtifact{
		{
			Name:        "Merge",
			Kind:        "single",
			Actors:      []string{"MergeActor"},
			SourceSpecs: []string{"contracts/actors/merge_spec.go"},
			GoFiles: []string{
				"internal/actor/gen/merge/domain_iface.gen.go",
				"internal/actor/gen/merge/merge_actor.gen.go",
			},
			TLAFile: tlcrunner.GeneratedRelDir + "/Merge.tla",
			CFGFile: tlcrunner.GeneratedRelDir + "/Merge.cfg",
			TLA:     merge.tla,
			CFG:     merge.cfg,
		},
		{
			Name:        "MergeRegistryCluster",
			Kind:        "compose",
			Actors:      []string{"MergeActor", "ProcessRegistryActor"},
			SourceSpecs: cluster.sourceSpecs,
			TLAFile:     tlcrunner.GeneratedRelDir + "/MergeRegistryCluster.tla",
			CFGFile:     tlcrunner.GeneratedRelDir + "/MergeRegistryCluster.cfg",
			TLA:         cluster.tla,
			CFG:         cluster.cfg,
		},
	}
	lockPath := filepath.Join(root, filepath.FromSlash(tlcrunner.GeneratedRelDir), "proofs.lock.json")
	lock, err := tlcrunner.LoadLock(lockPath)
	if err != nil {
		t.Fatalf("load %s: %v", lockPath, err)
	}
	if err := tlcrunner.CheckModelDrift(models, lock, lockPath); err != nil {
		t.Fatalf("proofs.lock.json is stale: %v", err)
	}
	if got := lock.Models["Merge"].DistinctStates; got <= 0 {
		t.Fatalf("proofs.lock.json records %d distinct states for Merge; rerun TLC with --update-lock", got)
	}
}

// mergeModel is one rendered model plus the metadata TLC needs to run it.
type mergeModel struct {
	tla         []byte
	cfg         []byte
	sourceSpecs []string
}

// renderMergeModel regenerates the single-actor model from merge_spec.go.
func renderMergeModel(t *testing.T) mergeModel {
	t.Helper()
	ir, issues, err := specgen.Check(mergeSpec)
	if err != nil {
		t.Fatalf("specgen.Check(%q): %v", mergeSpec, err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected spec issue: %s", issue.String())
	}
	if ir.ComposeOnly {
		t.Fatalf("merge_spec.go is still //sofa:compose_only, so no production model exists")
	}
	tlaBytes, cfgBytes, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA: %v", err)
	}
	return mergeModel{tla: tlaBytes, cfg: cfgBytes, sourceSpecs: []string{"contracts/actors/merge_spec.go"}}
}

// renderMergeClusterModel regenerates the composed cluster model from the
// declaration plus every participant spec it names.
func renderMergeClusterModel(t *testing.T) mergeModel {
	t.Helper()
	unit, err := specgen.ParseComposeFile(mergeComposeSource)
	if err != nil {
		t.Fatalf("specgen.ParseComposeFile(%q): %v", mergeComposeDecl, err)
	}
	tlaBytes, cfgBytes, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("specgen.GenerateCompose(%q): %v", mergeComposeDecl, err)
	}
	specs := []string{"contracts/actors/" + mergeComposeDecl}
	for _, participant := range unit.Participants {
		specs = append(specs, filepath.ToSlash(participant.Spec))
	}
	return mergeModel{tla: tlaBytes, cfg: cfgBytes, sourceSpecs: specs}
}

// requireMergeFormalRuntime resolves the repo root and skips when the pinned jar
// or a container runtime is missing.
func requireMergeFormalRuntime(t *testing.T) (string, bool) {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(tlcrunner.JarRelPath))); err != nil {
		t.Skipf("pinned TLC jar is missing; run scripts/fetch-tla2tools first: %v", err)
		return "", false
	}
	if _, err := tlcrunner.DetectRuntime(nil); err != nil {
		t.Skipf("no container runtime available for the formal TLC check: %v", err)
		return "", false
	}
	return root, true
}

// verifyMergeModel writes the rendered pair into a scratch directory and runs
// the containerised TLC over it.
func verifyMergeModel(t *testing.T, root, name string, model mergeModel) tlcrunner.Result {
	t.Helper()
	dir := t.TempDir()
	tlaPath := filepath.Join(dir, name+".tla")
	cfgPath := filepath.Join(dir, name+".cfg")
	if err := os.WriteFile(tlaPath, model.tla, 0o644); err != nil {
		t.Fatalf("write .tla: %v", err)
	}
	if err := os.WriteFile(cfgPath, model.cfg, 0o644); err != nil {
		t.Fatalf("write .cfg: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), formalTimeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	result, err := runner.Verify(ctx, tlcrunner.ModelArtifact{
		Name:        name,
		Kind:        "single",
		SourceSpecs: model.sourceSpecs,
		Dir:         dir,
		TLAFile:     tlaPath,
		CFGFile:     cfgPath,
		TLA:         model.tla,
		CFG:         model.cfg,
	})
	if err != nil {
		t.Fatalf("TLC runner: %v", err)
	}
	return result
}

// runtimeUnavailableMarkers are emitted by the container runtime (never by TLC)
// when it cannot obtain the pinned image.
var runtimeUnavailableMarkers = []string{
	"did not resolve to an alias",
	"unqualified-search registries",
	"short-name",
	"unable to pull",
	"no such image",
	"manifest unknown",
	"toomanyrequests",
	"dial tcp",
	"i/o timeout",
	"connection refused",
	"TLS handshake timeout",
	"cannot connect to the Docker daemon",
	"Cannot connect to Podman",
	"creating container storage",
}

// runtimeUnavailable reports whether a failed containerised run never reached
// TLC, so the failure is an environment problem rather than a model verdict.
func runtimeUnavailable(res tlcrunner.Result) bool {
	if res.DistinctStates > 0 {
		return false
	}
	out := res.Stdout + "\n" + res.Stderr
	for _, marker := range runtimeUnavailableMarkers {
		if strings.Contains(out, marker) {
			return true
		}
	}
	return false
}
