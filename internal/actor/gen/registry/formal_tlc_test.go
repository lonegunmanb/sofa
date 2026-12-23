//go:build formal

package registry_test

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

// formalTimeout bounds one containerised TLC run of the registry model.
const formalTimeout = 20 * time.Minute

// registryModelDir is the committed model location, relative to this package.
var registryModelDir = filepath.FromSlash("../../../../verification/tla/generated")

// registrySpec is the single source of truth for both the Go actor and its
// TLA+ model, relative to this package.
const registrySpec = "../../../../contracts/actors/registry_spec.go"

// TestFormal_RegistryModelIsGeneratedFromSpec re-renders the model from its spec
// and fails when the committed .tla/.cfg drifted, so a hand-edited generated file
// cannot pass the gate.
func TestFormal_RegistryModelIsGeneratedFromSpec(t *testing.T) {
	model := renderRegistryModel(t)
	for _, artifact := range []struct {
		file  string
		bytes []byte
	}{
		{"ProcessRegistry.tla", model.tla},
		{"ProcessRegistry.cfg", model.cfg},
	} {
		onDisk, err := os.ReadFile(filepath.Join(registryModelDir, artifact.file))
		if err != nil {
			t.Fatalf("read committed %s: %v", artifact.file, err)
		}
		if !bytes.Equal(onDisk, artifact.bytes) {
			t.Fatalf("%s drifted from contracts/actors/registry_spec.go; regenerate with `go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --tla-out verification/tla/generated`",
				artifact.file)
		}
	}
}

func registryProofMatchesLock(root, name string, tla, cfg []byte) (int64, bool) {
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

// TestFormal_RegistryPassesSafetyAndLiveness runs the real containerised TLC
// over ProcessRegistry.tla: every safety invariant must hold and the drain
// liveness property must not be violated.
func TestFormal_RegistryPassesSafetyAndLiveness(t *testing.T) {
	root, ok := requireRegistryFormalRuntime(t)
	if !ok {
		return
	}
	model := renderRegistryModel(t)
	for _, property := range []string{
		"Inv_NoOversubscription",
		"Inv_DeadWorkerZeroLoad",
		"Inv_ConsistentDrainState",
		"Live_DrainEventuallyClears",
	} {
		if !strings.Contains(string(model.cfg), property) {
			t.Fatalf("ProcessRegistry.cfg no longer checks %s:\n%s", property, model.cfg)
		}
	}
	if states, matched := registryProofMatchesLock(root, "ProcessRegistry", model.tla, model.cfg); matched {
		t.Logf("ProcessRegistry: SKIP redundant TLC (matched %s, distinct_states=%d; set SOFA_TLA_FORCE=1 to rerun)", tlcrunner.LockRelPath, states)
		return
	}
	result := verifyRegistryModel(t, root, "ProcessRegistry", model)
	combined := result.Stdout + result.Stderr
	if result.ExitCode != 0 {
		if runtimeUnavailable(result) {
			t.Skipf("TLC could not run in this environment: the pinned image %s is unavailable (no states were explored, so this is not a model verdict):\n%s", tlcrunner.DefaultImage, result.Stderr)
		}
		t.Fatalf("TLC rejected ProcessRegistry (exit=%d):\n%s", result.ExitCode, combined)
	}
	if result.DistinctStates == 0 {
		t.Fatalf("TLC reported success without exploring any state:\n%s", combined)
	}
	if strings.Contains(combined, "violated") {
		t.Fatalf("TLC reported a violation for ProcessRegistry:\n%s", combined)
	}
	t.Logf("ProcessRegistry: exit=%d distinct_states=%d in %s", result.ExitCode, result.DistinctStates, result.Duration)
}

// TestFormal_RegistryLedgerMatchesCommittedArtifacts proves the committed
// proofs.lock.json still fingerprints the model, so a hand-edited .tla/.cfg or
// an unrefreshed ledger fails the gate without booting a container.
func TestFormal_RegistryLedgerMatchesCommittedArtifacts(t *testing.T) {
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	model := renderRegistryModel(t)
	models := []tlcrunner.ModelArtifact{{
		Name:        "ProcessRegistry",
		Kind:        "single",
		Actors:      []string{"ProcessRegistryActor"},
		SourceSpecs: []string{"contracts/actors/registry_spec.go"},
		GoFiles: []string{
			"nib/actor/gen/registry/domain_iface.gen.go",
			"nib/actor/gen/registry/process_registry_actor.gen.go",
		},
		TLAFile: tlcrunner.GeneratedRelDir + "/ProcessRegistry.tla",
		CFGFile: tlcrunner.GeneratedRelDir + "/ProcessRegistry.cfg",
		TLA:     model.tla,
		CFG:     model.cfg,
	}}
	lockPath := filepath.Join(root, filepath.FromSlash(tlcrunner.GeneratedRelDir), "proofs.lock.json")
	lock, err := tlcrunner.LoadLock(lockPath)
	if err != nil {
		t.Fatalf("load %s: %v", lockPath, err)
	}
	// CheckModelDrift rather than CheckDrift: CheckNoStaleRecords would reject the
	// ledger rows owned by other actors whenever this package gates its own model.
	if err := tlcrunner.CheckModelDrift(models, lock, lockPath); err != nil {
		t.Fatalf("proofs.lock.json is stale: %v", err)
	}
}

// registryModel is the rendered model plus the metadata TLC needs to run it.
type registryModel struct {
	tla []byte
	cfg []byte
}

// renderRegistryModel regenerates the single-actor model from the spec.
func renderRegistryModel(t *testing.T) registryModel {
	t.Helper()
	ir, issues, err := specgen.Check(registrySpec)
	if err != nil {
		t.Fatalf("specgen.Check(%q): %v", registrySpec, err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected spec issue: %s", issue.String())
	}
	tlaBytes, cfgBytes, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA: %v", err)
	}
	return registryModel{tla: tlaBytes, cfg: cfgBytes}
}

// requireRegistryFormalRuntime resolves the repo root and skips when the pinned
// jar or a container runtime is missing.
func requireRegistryFormalRuntime(t *testing.T) (string, bool) {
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

// verifyRegistryModel writes the rendered pair into a scratch directory and runs
// the containerised TLC over it. The scratch directory is a t.TempDir, so no
// TLC state directory is ever created inside the workspace.
func verifyRegistryModel(t *testing.T, root, name string, model registryModel) tlcrunner.Result {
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
		SourceSpecs: []string{"contracts/actors/registry_spec.go"},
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
