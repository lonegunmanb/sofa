// Package arch pins repository-level architecture facts as executable tests.
package arch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

const (
	// sofaModule is the first-party module prefix recorded in the snapshot.
	sofaModule = "github.com/lonegunmanb/sofa"
	// snapshotFile is the committed baseline for the Stage 13 dependency audit.
	snapshotFile = "tests/arch/testdata/nib_dependency_snapshot.json"
	// goListTimeout bounds one full `go list -deps` invocation.
	goListTimeout = 10 * time.Minute
	// snapshotSchemaVersion bumps whenever the on-disk snapshot format changes.
	snapshotSchemaVersion = 1
)

// updateDependencySnapshot regenerates the baseline instead of comparing it:
//
//	go test ./tests/arch -run TestNibDependencyGraphSnapshot -update
var updateDependencySnapshot = flag.Bool("update", false, "rewrite the dependency graph snapshot")

// trackedTarget is one coupling Stage 13 tracks while unwinding nib back to a
// zero HCL/DAG/Git substrate.
type trackedTarget struct {
	label  string
	prefix string
}

// nib002Targets are the three import roots the fixed [NIB002] rule forbids inside nib/.
var nib002Targets = []trackedTarget{
	{label: "hcl", prefix: "github.com/hashicorp/hcl"},
	{label: "go_cty", prefix: "github.com/zclconf/go-cty"},
	{label: "golden", prefix: "github.com/lonegunmanb/golden"},
}

// gitCouplingTarget is tracked alongside [NIB002] as a Stage C architecture assertion: Slice 201
// also requires nib to reach zero Git coupling, but that requirement is not one of the three
// [NIB002] analyzer roots.
var gitCouplingTarget = trackedTarget{label: "git", prefix: "github.com/go-git/go-git"}

// externalCouplingTargets are all external modules the Stage C clean state must exclude. They are
// tracked both as direct imports and as transitively reachable targets.
var externalCouplingTargets = append([]trackedTarget{gitCouplingTarget}, nib002Targets...)

var trackedTargets = append(externalCouplingTargets,
	trackedTarget{label: "nib_plan", prefix: sofaModule + "/nib/plan"},
	trackedTarget{label: "nib_actor_config", prefix: sofaModule + "/nib/actor/config"},
	trackedTarget{label: "sofa_internal", prefix: sofaModule + "/internal"},
)

// listedPackage is the subset of `go list -json` the audit consumes.
type listedPackage struct {
	ImportPath string
	Imports    []string
}

// packageSnapshot pins the filtered direct imports of one package plus, for
// nib packages, the tracked targets reachable through the transitive graph.
type packageSnapshot struct {
	Imports []string `json:"imports"`
	Targets []string `json:"targets,omitempty"` //nolint:tmgocheck // checked-in dependency snapshot fixture omits targets when a package has no tracked reachable targets
}

// dependencySnapshot is the committed Stage 13 baseline.
type dependencySnapshot struct {
	SchemaVersion    int                        `json:"schema_version"`
	Module           string                     `json:"module"`
	TrackedTargets   map[string]string          `json:"tracked_targets"`
	NibPackages      map[string]packageSnapshot `json:"nib_packages"`
	InternalPackages map[string]packageSnapshot `json:"internal_packages"`
}

func TestNibDependencyGraphSnapshot(t *testing.T) {
	snapshot := stage13Snapshot(t)

	if *updateDependencySnapshot {
		writeSnapshot(t, snapshot)
		return
	}

	root, err := repoRoot()
	if err != nil {
		t.Fatalf("locate repository root: %v", err)
	}
	path := filepath.Join(root, snapshotFile)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing dependency snapshot %s; run: go test ./tests/arch -run TestNibDependencyGraphSnapshot -update", snapshotFile)
	}
	if err != nil {
		t.Fatalf("read dependency snapshot: %v", err)
	}
	var want dependencySnapshot
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("decode dependency snapshot: %v", err)
	}
	if diff := cmp.Diff(want, snapshot); diff != "" {
		t.Fatalf("nib/internal dependency graph changed (-want +got):\n%s\n"+
			"Review the coupling change; if intended, run: go test ./tests/arch -run TestNibDependencyGraphSnapshot -update", diff)
	}
}

// TestNibImportsNoSofaInternal enforces the [NIB001] direction at the graph
// level: nib must never depend on the legacy sofa/internal execution stack.
func TestNibImportsNoSofaInternal(t *testing.T) {
	snapshot := stage13Snapshot(t)

	for path, pkg := range snapshot.NibPackages {
		for _, importPath := range pkg.Imports {
			if importPath == sofaModule+"/internal" || strings.HasPrefix(importPath, sofaModule+"/internal/") {
				t.Errorf("%s imports %s; [NIB001] forbids nib -> sofa/internal", path, importPath)
			}
		}
		if len(pkg.Targets) > 0 && contains(pkg.Targets, "sofa_internal") {
			t.Errorf("%s transitively reaches sofa/internal; [NIB001] forbids nib -> sofa/internal", path)
		}
	}
}

// TestNibImportsNoHCLDAGOrGit enforces the [NIB002] direct-import rule at the
// graph level (golden, HCL, cty) plus the Stage C zero-Git architecture assertion.
func TestNibImportsNoHCLDAGOrGit(t *testing.T) {
	snapshot := stage13Snapshot(t)

	for path, pkg := range snapshot.NibPackages {
		for _, importPath := range pkg.Imports {
			for _, target := range nib002Targets {
				if under(importPath, target.prefix) {
					t.Errorf("%s imports %s; [NIB002] forbids nib -> %s", path, importPath, target.label)
				}
			}
			if under(importPath, gitCouplingTarget.prefix) {
				t.Errorf("%s imports %s; the Stage C architecture assertion forbids nib -> Git", path, importPath)
			}
		}
	}
}

// TestNibHasZeroHCLAndLegacyCoupling is the Slice 200/201 acceptance gate:
// after the business and legacy execution stack moved back to sofa/internal, no
// nib package may transitively reach golden, HCL, cty, Git, nib/plan,
// nib/actor/config, or sofa/internal.
func TestNibHasZeroHCLAndLegacyCoupling(t *testing.T) {
	snapshot := stage13Snapshot(t)

	for path, pkg := range snapshot.NibPackages {
		for _, target := range pkg.Targets {
			t.Errorf("%s still depends on %s after the Stage 13 relocation", path, target)
		}
	}
}

func buildSnapshot(graph map[string]listedPackage) dependencySnapshot {
	snapshot := dependencySnapshot{
		SchemaVersion:    snapshotSchemaVersion,
		Module:           sofaModule,
		TrackedTargets:   make(map[string]string, len(trackedTargets)),
		NibPackages:      make(map[string]packageSnapshot),
		InternalPackages: make(map[string]packageSnapshot),
	}
	for _, target := range trackedTargets {
		snapshot.TrackedTargets[target.label] = target.prefix
	}
	for path, pkg := range graph {
		switch {
		case under(path, sofaModule+"/nib"):
			snapshot.NibPackages[path] = packageSnapshot{
				Imports: filteredImports(pkg.Imports),
				Targets: reachedTargets(path, graph),
			}
		case under(path, sofaModule+"/internal"):
			snapshot.InternalPackages[path] = packageSnapshot{Imports: filteredImports(pkg.Imports)}
		}
	}
	return snapshot
}

func filteredImports(imports []string) []string {
	kept := make([]string, 0, len(imports))
	for _, importPath := range imports {
		if under(importPath, sofaModule) || isTrackedExternal(importPath) {
			kept = append(kept, importPath)
		}
	}
	sort.Strings(kept)
	return kept
}

func isTrackedExternal(importPath string) bool {
	for _, target := range trackedTargets {
		if under(importPath, target.prefix) {
			return true
		}
	}
	return false
}

func reachedTargets(start string, graph map[string]listedPackage) []string {
	seen := map[string]struct{}{start: {}}
	queue := []string{start}
	labels := map[string]struct{}{}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, importPath := range graph[current].Imports {
			for _, target := range trackedTargets {
				if under(importPath, target.prefix) {
					labels[target.label] = struct{}{}
				}
			}
			if _, ok := seen[importPath]; ok {
				continue
			}
			if _, known := graph[importPath]; !known {
				continue
			}
			seen[importPath] = struct{}{}
			queue = append(queue, importPath)
		}
	}
	if len(labels) == 0 {
		return nil
	}
	out := make([]string, 0, len(labels))
	for label := range labels {
		out = append(out, label)
	}
	sort.Strings(out)
	return out
}

var (
	snapshotOnce      sync.Once
	cachedSnapshot    dependencySnapshot
	cachedSnapshotErr error
)

// stage13Snapshot computes the dependency graph once per test binary: every
// audit test consumes the same `go list -deps` result.
func stage13Snapshot(t *testing.T) dependencySnapshot {
	t.Helper()
	snapshotOnce.Do(func() {
		root, err := repoRoot()
		if err != nil {
			cachedSnapshotErr = err
			return
		}
		graph, err := listPackages(root)
		if err != nil {
			cachedSnapshotErr = err
			return
		}
		cachedSnapshot = buildSnapshot(graph)
	})
	if cachedSnapshotErr != nil {
		t.Fatalf("load dependency graph: %v", cachedSnapshotErr)
	}
	return cachedSnapshot
}

func listPackages(root string) (map[string]listedPackage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), goListTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "list", "-json", "-deps", "./nib/...", "./internal/...")
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list -json -deps ./nib/... ./internal/...: %w\n%s", err, stderr.String())
	}
	return decodePackages(stdout)
}

func decodePackages(stdout []byte) (map[string]listedPackage, error) {
	graph := make(map[string]listedPackage)
	decoder := json.NewDecoder(bytes.NewReader(stdout))
	for {
		var pkg listedPackage
		if err := decoder.Decode(&pkg); errors.Is(err, io.EOF) {
			return graph, nil
		} else if err != nil {
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		graph[pkg.ImportPath] = pkg
	}
}

func writeSnapshot(t *testing.T, snapshot dependencySnapshot) {
	t.Helper()
	raw, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		t.Fatalf("encode dependency snapshot: %v", err)
	}
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("locate repository root: %v", err)
	}
	path := filepath.Join(root, snapshotFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create snapshot directory: %v", err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
		t.Fatalf("write dependency snapshot: %v", err)
	}
	t.Logf("wrote %s (%d nib packages, %d internal packages)",
		snapshotFile, len(snapshot.NibPackages), len(snapshot.InternalPackages))
}

func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get working directory: %w", err)
	}
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not locate go.mod above %s", dir)
		}
		dir = parent
	}
}

func under(importPath, prefix string) bool {
	return importPath == prefix || strings.HasPrefix(importPath, prefix+"/")
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
