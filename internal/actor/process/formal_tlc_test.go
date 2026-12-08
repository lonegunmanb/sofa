//go:build formal

package process_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/specgen"
	"github.com/lonegunmanb/sofa/internal/tlcrunner"
)

// formalTimeout bounds the single containerised TLC run for the registry model.
const formalTimeout = 10 * time.Minute

// registryModelDir is the committed model location, relative to this package.
var registryModelDir = filepath.FromSlash("../../../verification/tla/generated")

// registrySpec is the single source of truth for both the Go actor and the
// TLA+ model, relative to this package.
const registrySpec = "../../../contracts/actors/registry_spec.go"

// TestFormal_ProcessRegistryModelIsGeneratedFromSpec re-renders the model from
// contracts/actors/registry_spec.go and fails when the committed .tla/.cfg
// drifted from the spec, so a hand-edited generated file cannot pass the gate.
func TestFormal_ProcessRegistryModelIsGeneratedFromSpec(t *testing.T) {
	tlaBytes, cfgBytes := renderProcessRegistryModel(t)
	for _, tc := range []struct {
		file  string
		bytes []byte
	}{
		{"ProcessRegistry.tla", tlaBytes},
		{"ProcessRegistry.cfg", cfgBytes},
	} {
		onDisk, err := os.ReadFile(filepath.Join(registryModelDir, tc.file))
		if err != nil {
			t.Fatalf("read committed %s: %v", tc.file, err)
		}
		if !bytes.Equal(onDisk, tc.bytes) {
			t.Fatalf("%s drifted from contracts/actors/registry_spec.go; regenerate with `go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out internal/actor/process --tla-out verification/tla/generated`", tc.file)
		}
	}
}

// TestFormal_ProcessRegistryPassesSafetyAndDrainLiveness runs the real
// containerised TLC over ProcessRegistry.tla: every safety invariant must hold
// and Live_DrainEventuallyClears must not be violated.
func TestFormal_ProcessRegistryPassesSafetyAndDrainLiveness(t *testing.T) {
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		t.Fatalf("FindRepoRoot: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(tlcrunner.JarRelPath))); err != nil {
		t.Skipf("pinned TLC jar is missing; run scripts/fetch-tla2tools first: %v", err)
	}
	if _, err := tlcrunner.DetectRuntime(nil); err != nil {
		t.Skipf("no container runtime available for the formal TLC check: %v", err)
	}

	tlaBytes, cfgBytes := renderProcessRegistryModel(t)
	if !strings.Contains(string(cfgBytes), "Live_DrainEventuallyClears") {
		t.Fatalf("ProcessRegistry.cfg no longer checks the drain liveness property:\n%s", cfgBytes)
	}

	dir := t.TempDir()
	tlaPath := filepath.Join(dir, "ProcessRegistry.tla")
	cfgPath := filepath.Join(dir, "ProcessRegistry.cfg")
	if err := os.WriteFile(tlaPath, tlaBytes, 0o644); err != nil {
		t.Fatalf("write .tla: %v", err)
	}
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatalf("write .cfg: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), formalTimeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	result, err := runner.Verify(ctx, tlcrunner.ModelArtifact{
		Name:        "ProcessRegistry",
		Kind:        "single",
		Actors:      []string{"ProcessRegistryActor"},
		SourceSpecs: []string{filepath.ToSlash(strings.TrimPrefix(registrySpec, "../../../"))},
		Dir:         dir,
		TLAFile:     tlaPath,
		CFGFile:     cfgPath,
		TLA:         tlaBytes,
		CFG:         cfgBytes,
	})
	if err != nil {
		t.Fatalf("TLC runner: %v", err)
	}
	t.Logf("ProcessRegistry: exit=%d distinct_states=%d in %s", result.ExitCode, result.DistinctStates, result.Duration)
	if result.ExitCode != 0 {
		// A container runtime that cannot reach its registry never execs TLC at
		// all, so this is "the gate could not run here", not "the model is
		// wrong". Only a real TLC verdict may fail the test.
		if runtimeUnavailable(result) {
			t.Skipf("TLC could not run in this environment: the pinned image %s is unavailable (no states were explored, so this is not a model verdict):\n%s", tlcrunner.DefaultImage, result.Stderr)
		}
		t.Fatalf("TLC rejected ProcessRegistry (exit=%d):\n%s\n%s", result.ExitCode, result.Stdout, result.Stderr)
	}
	if result.DistinctStates == 0 {
		t.Fatalf("TLC reported success without exploring any state:\n%s", result.Stdout)
	}
}

// TestFormal_ProcessRegistryLedgerMatchesCommittedArtifacts proves the committed
// proofs.lock.json still fingerprints this model, so a hand-edited .tla/.cfg or
// an unrefreshed ledger fails the gate without booting a container.
func TestFormal_ProcessRegistryLedgerMatchesCommittedArtifacts(t *testing.T) {
	tlaBytes, cfgBytes := renderProcessRegistryModel(t)
	model := tlcrunner.ModelArtifact{
		Name:        "ProcessRegistry",
		Kind:        "single",
		Actors:      []string{"ProcessRegistryActor"},
		SourceSpecs: []string{"contracts/actors/registry_spec.go"},
		GoFiles:     []string{"internal/actor/process/domain_iface.gen.go", "internal/actor/process/process_registry_actor.gen.go"},
		TLAFile:     tlcrunner.GeneratedRelDir + "/ProcessRegistry.tla",
		CFGFile:     tlcrunner.GeneratedRelDir + "/ProcessRegistry.cfg",
		TLA:         tlaBytes,
		CFG:         cfgBytes,
	}
	lockPath := filepath.Join(registryModelDir, "proofs.lock.json")
	lock, err := tlcrunner.LoadLock(lockPath)
	if err != nil {
		t.Fatalf("load %s: %v", lockPath, err)
	}
	if err := tlcrunner.CheckDrift([]tlcrunner.ModelArtifact{model}, lock, lockPath); err != nil {
		t.Fatalf("proofs.lock.json is stale: %v", err)
	}
	if got := lock.Models["ProcessRegistry"].DistinctStates; got <= 0 {
		t.Fatalf("proofs.lock.json records %d distinct states; rerun TLC with UPDATE_LOCK=1", got)
	}
}

// runtimeUnavailableMarkers are emitted by the container runtime (never by
// TLC) when it cannot obtain the pinned image: an unreachable registry, a
// blocked network, missing short-name resolution or a broken local store.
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
// TLC. It is deliberately conservative: a run that explored states, or whose
// output matches no known infrastructure signature, is treated as a verdict.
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

// renderProcessRegistryModel regenerates the committed model pair from the spec.
func renderProcessRegistryModel(t *testing.T) (tlaBytes, cfgBytes []byte) {
	t.Helper()
	ir, issues, err := specgen.Check(registrySpec)
	if err != nil {
		t.Fatalf("specgen.Check(%q): %v", registrySpec, err)
	}
	for _, issue := range issues {
		t.Fatalf("unexpected spec issue: %s", issue.String())
	}
	tlaBytes, cfgBytes, err = specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("specgen.GenerateTLA: %v", err)
	}
	return tlaBytes, cfgBytes
}
