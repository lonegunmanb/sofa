// Command sofa-spec-gen is the model-driven Actor codegen frontend driver.
//
// Slice 124 ships the static contract checker:
//
//	go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --check
//
// The --go-out (slice 125) and --tla-out / --compose (slice 126+) backends are
// reserved here so the CLI surface is frozen before they land.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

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
	goOut := flags.String("go-out", "", "directory for generated *.gen.go files (reserved for slice 125)")
	tlaOut := flags.String("tla-out", "", "prefix for generated *.tla files (reserved for slice 126)")
	compose := flags.Bool("compose", false, "emit compose-mode verification artifacts (reserved for slice 129)")
	// Registered so the CLI surface is frozen ahead of slices 125/126/129. The
	// values are intentionally ignored: the guard keys on flag presence.
	var _ = []any{goOut, tlaOut, compose}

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
	case supplied["go-out"]:
		fmt.Fprintln(stderr, "sofa-spec-gen: --go-out is not implemented yet (slice 125)")
		return exitUsage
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

	if !*check {
		fmt.Fprintf(stderr, "sofa-spec-gen: no output backend requested; %s passed validation only\n", *spec)
	}
	fmt.Fprintf(stdout, "%s: %s OK (%d action(s), %d ctrl field(s), %d Domain method(s), %d Effects method(s))\n",
		ir.Name, ir.File, len(ir.Actions), len(ir.CtrlFields), len(ir.DomainMethods), len(ir.EffectsMethods))
	return exitOK
}
