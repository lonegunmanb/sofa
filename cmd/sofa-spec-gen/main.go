// Command sofa-spec-gen is the model-driven Actor codegen frontend driver.
//
// Slice 124 ships the static contract checker:
//
//	go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --check
//
// Slice 125 adds the Go backend:
//
//	go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --go-out internal/actor/merge
//
// Slice 126 adds the TLA+ backend and the containerised TLC gate. --spec is
// repeatable and the gate must see the complete actor set in one invocation:
// the shared proofs.lock.json is only self-consistent as a whole.
//
//	go run ./cmd/sofa-spec-gen --spec A_spec.go --spec B_spec.go --tla-out verification/tla/generated
//	go run ./cmd/sofa-spec-gen --spec A_spec.go --spec B_spec.go --verify --check-lock
//
// Slice 129 adds the cross-actor compose backend, which closes two actor specs
// into one joint state graph. --compose is repeatable and carries no --go-out:
//
//	go run ./cmd/sofa-spec-gen --compose contracts/actors/merge_registry_compose.go --tla-out verification/tla/generated
//	go run ./cmd/sofa-spec-gen --verify --check-lock
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lonegunmanb/sofa/internal/specgen"
	"github.com/lonegunmanb/sofa/internal/tlcrunner"
)

const (
	exitOK      = 0
	exitFinding = 1
	exitUsage   = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("sofa-spec-gen", flag.ContinueOnError)
	flags.SetOutput(stderr)

	specs := stringList{flag: "spec"}
	flags.Var(&specs, "spec", "path to the Go actor spec file (or the spec directory); repeatable, one per actor")
	composes := stringList{flag: "compose"}
	flags.Var(&composes, "compose", "path to a //sofa:compose cluster declaration; repeatable, one per cluster")
	check := flags.Bool("check", false, "parse and enforce [SPEC001]-[SPEC007] without writing any file")
	goOut := flags.String("go-out", "", "directory to write the generated *.gen.go files into")
	tlaOut := flags.String("tla-out", "", "directory to write <Module>.tla / <Module>.cfg into")
	verify := flags.Bool("verify", false, "run the containerised TLC gate over the generated models")
	updateLock := flags.Bool("update-lock", false, "refresh proofs.lock.json after a passing --verify run")
	checkLock := flags.Bool("check-lock", false, "refuse to continue when generated artifacts drifted from proofs.lock.json")
	baseRef := flags.String("base-ref", "", "git ref providing the baseline proofs.lock.json for incremental CI runs")
	force := flags.Bool("force", false, "re-verify every model regardless of the committed fingerprint")
	flags.Usage = func() {
		fmt.Fprintf(stderr, "usage: sofa-spec-gen [--spec <file>...] [--compose <file>...] [--check] [--go-out <dir>] [--tla-out <dir>] [--verify] [--update-lock] [--check-lock] [--base-ref <ref>] [--force]\n\n")
		flags.PrintDefaults()
	}

	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	supplied := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { supplied[f.Name] = true })
	if len(specs.values) == 0 && len(composes.values) == 0 {
		if !*verify {
			fmt.Fprintln(stderr, "sofa-spec-gen: --spec is required")
			flags.Usage()
			return exitUsage
		}
		// The verification gate is the one invocation that must cover the whole
		// actor set, so a bare --verify discovers every declaration instead of
		// silently verifying a subset.
		if err := discoverContracts(&specs, &composes); err != nil {
			fmt.Fprintf(stderr, "sofa-spec-gen: %v\n", err)
			return exitUsage
		}
	}

	// One --go-out directory holds one Go package, so an explicit directory only
	// makes sense for a single spec. --verify resolves each actor's own package
	// instead, which is why multi-spec invocations must not pass --go-out.
	if supplied["go-out"] && len(specs.values) > 1 {
		fmt.Fprintln(stderr, "sofa-spec-gen: --go-out requires a single --spec")
		return exitUsage
	}
	// A cluster has no Go backend: it composes the already generated packages, so
	// pairing --compose with --go-out would write nothing and mislead the caller.
	if supplied["go-out"] && len(composes.values) > 0 {
		fmt.Fprintln(stderr, "sofa-spec-gen: --go-out cannot be combined with --compose")
		return exitUsage
	}
	if supplied["compose"] && len(composes.values) == 0 {
		fmt.Fprintln(stderr, "sofa-spec-gen: --compose requires a non-empty path")
		return exitUsage
	}
	// The ledger flags only make sense together with a real TLC run.
	if (*updateLock || *checkLock || *baseRef != "" || *force) && !*verify {
		fmt.Fprintln(stderr, "sofa-spec-gen: --update-lock, --check-lock, --base-ref and --force require --verify")
		return exitUsage
	}
	if supplied["go-out"] && *goOut == "" {
		fmt.Fprintln(stderr, "sofa-spec-gen: --go-out requires a non-empty directory")
		return exitUsage
	}
	if supplied["tla-out"] && *tlaOut == "" {
		fmt.Fprintln(stderr, "sofa-spec-gen: --tla-out requires a non-empty directory")
		return exitUsage
	}

	units := make([]specUnit, 0, len(specs.values))
	for _, spec := range specs.values {
		ir, issues, err := specgen.Check(spec)
		if err != nil {
			var issue specgen.Issue
			if errors.As(err, &issue) {
				fmt.Fprintln(stderr, issue.String())
				return exitFinding
			}
			fmt.Fprintf(stderr, "sofa-spec-gen: %v\n", err)
			return exitFinding
		}
		for _, issue := range issues {
			fmt.Fprintln(stderr, issue.String())
		}
		if len(issues) > 0 {
			fmt.Fprintf(stderr, "sofa-spec-gen: %d violation(s) in %s\n", len(issues), spec)
			return exitFinding
		}
		units = append(units, specUnit{spec: spec, ir: ir})
	}

	composeUnits := make([]*specgen.ComposeUnit, 0, len(composes.values))
	for _, path := range composes.values {
		unit, err := specgen.ParseComposeFile(path)
		if err != nil {
			fmt.Fprintf(stderr, "sofa-spec-gen: %v\n", err)
			return exitFinding
		}
		composeUnits = append(composeUnits, unit)
	}

	tlaOptions := tlaOptions{
		verify:     *verify,
		updateLock: *updateLock,
		checkLock:  *checkLock,
		baseRef:    *baseRef,
		force:      *force,
		supplied:   supplied["tla-out"],
		outDir:     *tlaOut,
	}

	// Both backends are generated and compared in memory before the first byte
	// is written: a drift report must never leave a half-regenerated tree behind
	// with a ledger that describes the old one.
	needGo := !*check && (supplied["go-out"] || *verify)
	var goOutputs []goOutput
	if needGo {
		root, err := tlcrunner.FindRepoRoot()
		if err != nil {
			fmt.Fprintf(stderr, "sofa-spec-gen: %v\n", err)
			return exitUsage
		}
		goOutputs, err = buildGoBackends(root, units, *goOut, supplied["go-out"], *checkLock)
		if err != nil {
			fmt.Fprintf(stderr, "sofa-spec-gen: %v\n", err)
			return exitUsage
		}
	}

	tlaWritten, genErr := writeTLABackend(units, composeUnits, goOutputs, tlaOptions, *check, stdout)
	if genErr != nil {
		var usage *usageError
		if errors.As(genErr, &usage) {
			fmt.Fprintf(stderr, "sofa-spec-gen: %v\n", usage.err)
			return exitUsage
		}
		fmt.Fprintf(stderr, "sofa-spec-gen: %v\n", genErr)
		return exitFinding
	}
	written := tlaWritten
	if needGo && supplied["go-out"] && !*check {
		if err := writeGoFiles(goOutputs, stdout); err != nil {
			fmt.Fprintf(stderr, "sofa-spec-gen: %v\n", err)
			return exitUsage
		}
		written = true
	}
	if !*check && !written {
		fmt.Fprintf(stderr, "sofa-spec-gen: no output backend requested; %d spec(s) passed validation only\n", len(units))
	}
	for _, unit := range units {
		fmt.Fprintf(stdout, "%s: %s OK (%d action(s), %d ctrl field(s), %d Domain method(s), %d Effects method(s))\n",
			unit.ir.Name, unit.ir.File, len(unit.ir.Actions), len(unit.ir.CtrlFields), len(unit.ir.DomainMethods), len(unit.ir.EffectsMethods))
	}
	for _, unit := range composeUnits {
		fmt.Fprintf(stdout, "%s: %s OK (%d wire(s), %d outbox route(s), %d reply domain(s), %d participant(s))\n",
			unit.Name, unit.File, len(unit.Wires), len(unit.Outboxes), len(unit.ReplyDomains), len(unit.Participants))
	}
	return exitOK
}

// specUnit is one parsed spec file together with its IR.
type specUnit struct {
	spec string
	ir   *specgen.ActorSpecIR
}

// stringList is a repeatable string flag. flag carries the flag name so the
// rejection message names the flag the caller actually passed.
type stringList struct {
	flag   string
	values []string
}

func (l *stringList) String() string { return strings.Join(l.values, ",") }

func (l *stringList) Set(value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("--%s requires a non-empty path", l.flag)
	}
	l.values = append(l.values, value)
	return nil
}

// discoverContracts lists every actor spec and cluster declaration under
// contracts/actors. It backs the bare `--verify` invocation the CI gate and
// scripts/verify-tla.* run.
func discoverContracts(specs, composes *stringList) error {
	root, err := tlcrunner.FindRepoRoot()
	if err != nil {
		return err
	}
	dir := filepath.Join(root, "contracts", "actors")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("discover contracts: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		path := filepath.Join(dir, name)
		switch {
		case strings.HasSuffix(name, "_spec.go"):
			specs.values = append(specs.values, path)
		case strings.HasSuffix(name, "_compose.go"):
			composes.values = append(composes.values, path)
		}
	}
	if len(specs.values) == 0 && len(composes.values) == 0 {
		return fmt.Errorf("no actor spec or compose declaration found under %s", filepath.ToSlash(dir))
	}
	return nil
}

// goOutput is the generated Go backend of one spec unit.
type goOutput struct {
	// dir is the absolute package directory the generated files belong to. It is
	// empty when the actor does not ship a generated package yet.
	dir string
	// files maps the generated file name to its bytes.
	files map[string][]byte
	// rel is dir's generated files, repository-relative, recorded in the TLA+
	// ledger so a Go-only change still selects the model.
	rel []string
}

// buildGoBackends generates the Go backend of every spec unit in memory and,
// for the incremental gate, compares it against the package already on disk.
//
// Nothing is written here: --check-lock has to reject a hand-edited *.gen.go
// before the TLA+ backend overwrites its own artifacts, so the comparison must
// happen for every actor before the first write of the run.
func buildGoBackends(root string, units []specUnit, dir string, supplied, drift bool) ([]goOutput, error) {
	if supplied && dir == "" {
		return nil, errors.New("--go-out requires a non-empty directory")
	}
	outputs := make([]goOutput, 0, len(units))
	var problems []string
	for _, unit := range units {
		target := dir
		if !supplied {
			resolved, resolveErr := resolveActorGoPackage(root, unit.ir)
			if resolveErr != nil {
				return nil, resolveErr
			}
			target = resolved
		}
		// The target package decides which substrate tree the generated actor
		// imports: a nib/... package must never import the internal facades,
		// while every other package keeps the historical internal imports so
		// the existing generated files stay byte identical.
		files, err := specgen.GenerateGo(unit.ir, specgen.GoGenOptions{
			Package:          unit.ir.Package,
			SubstrateImports: substrateImportsFor(root, target),
		})
		if err != nil {
			return nil, err
		}
		if target != "" && drift {
			// An explicitly supplied directory may be a fresh package, so absent
			// files are tolerated there; a resolved package already ships the
			// generated files, so a missing one is drift like any hand edit.
			found, err := generatedFileDrift(target, files, !supplied)
			if err != nil {
				return nil, err
			}
			problems = append(problems, found...)
		}
		outputs = append(outputs, goOutput{dir: target, files: files, rel: repoRelativeFiles(root, target, files)})
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("generated Go drifted from the spec, regenerate and re-verify with --update-lock:\n  %s",
			strings.Join(problems, "\n  "))
	}
	return outputs, nil
}

// resolveActorGoPackage finds the package that already ships this actor's
// generated Go. Resolution is driven by the generated file names themselves, so
// the gate never guesses a directory from the actor name and never writes into a
// package that has not opted into code generation yet. An empty result means the
// actor has no generated package, which is the state of every actor until its
// slice lands the Go backend.
func resolveActorGoPackage(root string, ir *specgen.ActorSpecIR) (string, error) {
	names := specgen.GoGeneratedFileNames(ir)
	candidates, err := scanGeneratedPackages(root, names, generatedActorFileName(names), ir.Package)
	if err != nil {
		return "", err
	}
	switch len(candidates) {
	case 0:
		return "", nil
	case 1:
		if base := filepath.Base(candidates[0]); base != ir.Package {
			return "", fmt.Errorf("actor %s: generated package %q does not match the resolved directory %s; move the spec or fix its package directive",
				ir.Name, ir.Package, filepath.ToSlash(repoRelative(root, candidates[0])))
		}
		return candidates[0], nil
	default:
		sort.Strings(candidates)
		return "", fmt.Errorf("actor %s: generated Go exists in more than one package, so the drift gate is ambiguous:\n  %s",
			ir.Name, strings.Join(candidates, "\n  "))
	}
}

// substrateImportsFor returns the substrate import override for a generated
// package directory: a package under nib/ imports the nib substrate directly,
// every other package keeps the internal compatibility facades. An unresolved
// target (an actor with no generated package yet) returns nil, which keeps the
// historical import block and therefore writes nothing.
func substrateImportsFor(root, target string) map[string]string {
	if target == "" {
		return nil
	}
	rel := target
	if root != "" && filepath.IsAbs(target) {
		repoRelative, err := filepath.Rel(root, target)
		if err != nil {
			return nil
		}
		rel = repoRelative
	}
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "nib" || strings.HasPrefix(rel, "nib/") {
		return specgen.NibSubstrateImports()
	}
	return nil
}

// generatedActorFileName picks the file that identifies one actor's package: the
// <snake>_actor.gen.go emitted next to the shared domain_iface.gen.go. The
// interface file is written for every actor, so matching on it alone would make
// two actors' packages indistinguishable. An empty result falls back to a
// plain any-file match for a spec that generates no actor file.
func generatedActorFileName(names []string) string {
	for _, name := range names {
		if name != specgen.GoIfaceFileName {
			return name
		}
	}
	return ""
}

// scanGeneratedPackages lists every package directory that already holds one of
// the generated files. The production cutover moved the wire actors to
// internal/actor/gen/<name>, so the legacy internal/actor/<name> tree and the
// post-cutover tree are scanned alike; a name present in both stays ambiguous
// instead of silently preferring one.
//
// A directory named after the spec's package always counts, so a package holding
// only some generated files still fails the gate on the missing ones. A
// directory under any other name only counts when it holds the actor-specific
// generated file: domain_iface.gen.go is emitted for every actor, so matching on
// it alone would let one actor's package masquerade as another's.
func scanGeneratedPackages(root string, names []string, anchor, pkg string) ([]string, error) {
	roots := []string{
		filepath.Join(root, "internal", "actor"),
		filepath.Join(root, "internal", "actor", "gen"),
		// Stage 12 slices 183+ extract the actors into the nib substrate tree,
		// which nests the generated package one level deeper under
		// nib/actor/<name>/gen/<name>.
		filepath.Join(root, "nib", "actor"),
	}
	nibGenRoots, err := filepath.Glob(filepath.Join(root, "nib", "actor", "*", "gen"))
	if err != nil {
		return nil, err
	}
	roots = append(roots, nibGenRoots...)
	var candidates []string
	for _, actorRoot := range roots {
		entries, err := os.ReadDir(actorRoot)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			candidate := filepath.Join(actorRoot, entry.Name())
			seen, anchored := false, false
			for _, name := range names {
				info, statErr := os.Stat(filepath.Join(candidate, name))
				if statErr != nil || info.IsDir() {
					continue
				}
				seen = true
				if anchor != "" && name == anchor {
					anchored = true
				}
			}
			if seen && (anchored || entry.Name() == pkg) {
				candidates = append(candidates, candidate)
			}
		}
	}
	return candidates, nil
}

// repoRelativeFiles renders the generated file paths of one package for the
// ledger. Every generated name is recorded, including one that is not on disk
// yet, so adding a generated file also selects the model.
func repoRelativeFiles(root, dir string, files map[string][]byte) []string {
	if dir == "" {
		return nil
	}
	names := sortedKeys(files)
	rel := make([]string, 0, len(names))
	for _, name := range names {
		rel = append(rel, filepath.ToSlash(filepath.Join(repoRelative(root, dir), name)))
	}
	return rel
}

// writeGoFiles writes the generated packages resolved by buildGoBackends.
func writeGoFiles(outputs []goOutput, stdout io.Writer) error {
	for _, output := range outputs {
		if output.dir == "" {
			continue
		}
		if err := os.MkdirAll(output.dir, 0o755); err != nil {
			return err
		}
		for _, name := range sortedKeys(output.files) {
			path := filepath.Join(output.dir, name)
			if err := os.WriteFile(path, output.files[name], 0o644); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "wrote %s\n", path)
		}
	}
	return nil
}

func sortedKeys(files map[string][]byte) []string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// checkGeneratedFileDrift refuses to overwrite a generated *.gen.go that no
// longer matches what the spec would produce. Without it a hand edit could
// change runtime behaviour behind the back of the verified TLA+ model.
func checkGeneratedFileDrift(dir string, files map[string][]byte) error {
	problems, err := generatedFileDrift(dir, files, false)
	if err != nil {
		return err
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("hand-edited generated file(s) detected, regenerate and re-verify with --update-lock:\n  %s",
		strings.Join(problems, "\n  "))
}

// generatedFileDrift lists the generated files that are missing from dir or that
// no longer match the spec. A package that already ships some generated files
// must ship all of them: a deleted *.gen.go compiles differently, so it is drift
// exactly like a hand edit.
func generatedFileDrift(dir string, files map[string][]byte, strict bool) ([]string, error) {
	var problems []string
	for _, name := range sortedKeys(files) {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			if strict {
				problems = append(problems, filepath.ToSlash(filepath.Join(dir, name))+" (missing)")
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(
			bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n")),
			bytes.ReplaceAll(files[name], []byte("\r\n"), []byte("\n")),
		) {
			problems = append(problems, filepath.ToSlash(filepath.Join(dir, name)))
		}
	}
	return problems, nil
}
