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
// The --tla-out / --compose (slice 126+) backends are reserved here so the CLI
// surface is frozen before they land.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/lonegunmanb/sofa/internal/specgen"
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

	spec := flags.String("spec", "", "path to the Go actor spec file (or the spec directory)")
	check := flags.Bool("check", false, "parse and enforce [SPEC001]-[SPEC007] without writing any file")
	goOut := flags.String("go-out", "", "directory to write the generated *.gen.go files into")
	tlaOut := flags.String("tla-out", "", "prefix for generated *.tla files (reserved for slice 126)")
	compose := flags.Bool("compose", false, "emit compose-mode verification artifacts (reserved for slice 129)")
	// Registered so the CLI surface is frozen ahead of slices 126/129. Their
	// values are intentionally ignored: the guard keys on flag presence.
	var _ = []any{tlaOut, compose}

	flags.Usage = func() {
		fmt.Fprintf(stderr, "usage: sofa-spec-gen --spec <file> [--check] [--go-out <dir>] [--tla-out <prefix>] [--compose]\n\n")
		flags.PrintDefaults()
	}

	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	supplied := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { supplied[f.Name] = true })
	if *spec == "" {
		fmt.Fprintln(stderr, "sofa-spec-gen: --spec is required")
		flags.Usage()
		return exitUsage
	}

	// Reserved flags fail closed on presence, not on value: explicitly passing
	// --go-out= or --compose=false must never be silently accepted.
	switch {
	case supplied["tla-out"]:
		fmt.Fprintln(stderr, "sofa-spec-gen: --tla-out is not implemented yet (slice 126)")
		return exitUsage
	case supplied["compose"]:
		fmt.Fprintln(stderr, "sofa-spec-gen: --compose is not implemented yet (slice 129)")
		return exitUsage
	}

	ir, issues, err := specgen.Check(*spec)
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
		fmt.Fprintf(stderr, "sofa-spec-gen: %d violation(s) in %s\n", len(issues), *spec)
		return exitFinding
	}

	written, err := writeGoBackend(ir, *goOut, supplied["go-out"], *check, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "sofa-spec-gen: %v\n", err)
		return exitUsage
	}
	if !*check && !written {
		fmt.Fprintf(stderr, "sofa-spec-gen: no output backend requested; %s passed validation only\n", *spec)
	}
	fmt.Fprintf(stdout, "%s: %s OK (%d action(s), %d ctrl field(s), %d Domain method(s), %d Effects method(s))\n",
		ir.Name, ir.File, len(ir.Actions), len(ir.CtrlFields), len(ir.DomainMethods), len(ir.EffectsMethods))
	return exitOK
}

// writeGoBackend writes the generated *.gen.go files when --go-out is supplied.
// An empty directory is rejected on presence, not on output dispatch: a bare
// --go-out must never silently write into the current working directory, and
// --check must not mask the usage error either.
func writeGoBackend(ir *specgen.ActorSpecIR, dir string, supplied, check bool, stdout io.Writer) (bool, error) {
	if supplied && dir == "" {
		return false, errors.New("--go-out requires a non-empty directory")
	}
	if !supplied || check {
		return false, nil
	}
	files, err := specgen.GenerateGo(ir, specgen.GoGenOptions{Package: ir.Package})
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, files[name], 0o644); err != nil {
			return false, err
		}
		fmt.Fprintf(stdout, "wrote %s\n", path)
	}
	return true, nil
}
