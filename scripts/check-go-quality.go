//go:build ignore

// Command check-go-quality runs a portable gofmt check, go vet ./...,
// nibboundary (when nib/ contains Go files), and go test ./... -count=1 across
// Windows, macOS, and Linux (both host and container sandboxes) without
// requiring POSIX sh or tripping on Windows core.autocrlf CRLF checkouts or
// .sofa* runtime directories.
//
// The module-source policy (see specs/096-quality-gate-module-proxy-fallback) is
// implemented in internal/gatequality so that it is covered by `go test ./...`;
// this file only wires it in. It affects which proxy the child `go` commands use
// and never their pass/fail verdict.
package main

import (
	"bytes"
	"context"
	"fmt"
	"go/format"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/internal/gatequality"
)

// moduleWarmupTimeout bounds one module-download attempt. A reachable mirror
// needs a few seconds on a cold cache; an endpoint that blackholes connections
// fails after the dial timeout, well inside this bound.
const moduleWarmupTimeout = 60 * time.Second

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "check-go-quality: %v\n", err)
		os.Exit(1)
	}
}

func sanitizedEnv() []string {
	raw := os.Environ()
	dropProxy := false
	for _, kv := range raw {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(k, "HTTP_PROXY") || strings.EqualFold(k, "HTTPS_PROXY") {
			if strings.Contains(v, "_gateway") {
				dropProxy = true
				break
			}
		}
	}
	if !dropProxy {
		return raw
	}
	out := make([]string, 0, len(raw))
	for _, kv := range raw {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "HTTP_PROXY") || strings.EqualFold(k, "HTTPS_PROXY") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func checkGofmt(root string) ([]string, error) {
	var unformatted []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" || name == "node_modules" || name == "vendor" || name == ".venv" || strings.HasPrefix(name, ".sofa") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || !d.Type().IsRegular() {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		norm := bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
		formatted, err := format.Source(norm)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		if !bytes.Equal(norm, formatted) {
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				rel = path
			}
			unformatted = append(unformatted, filepath.ToSlash(rel))
		}
		return nil
	})
	return unformatted, err
}

// resolveModuleEnv picks the environment for the vet/test children by actually
// downloading the module graph with each candidate in turn. A probe alone cannot
// be trusted: an endpoint may answer a health request and still stall on module
// zips, which would otherwise resurface as a gate failure that looks like a code
// defect. When no candidate can download, the original env is returned so the
// real `go` error surfaces instead of being masked.
func resolveModuleEnv(env []string) []string {
	configured := gatequality.EffectiveProxy(env, func() (string, error) {
		cmd := exec.Command("go", "env", "GOPROXY")
		cmd.Env = env
		out, err := cmd.Output()
		return string(out), err
	})
	candidates := gatequality.Candidates(gatequality.Config{
		Configured: configured,
		Env:        env,
		Probe:      gatequality.HTTPProbe{}.Reachable,
	})
	for _, candidate := range candidates {
		if candidate.Note != "" {
			fmt.Fprintf(os.Stderr, "check-go-quality: %s\n", candidate.Note)
		}
		if err := warmModules(candidate.Env); err != nil {
			fmt.Fprintf(os.Stderr, "check-go-quality: module download failed with GOPROXY %q: %v\n",
				envOr(candidate.Env, "GOPROXY"), err)
			continue
		}
		return candidate.Env
	}
	return env
}

// warmModules downloads the module graph so that the following vet/test run only
// has to compile.
func warmModules(env []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), moduleWarmupTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "mod", "download")
	cmd.Env = env
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run()
}

func envOr(env []string, key string) string {
	if value, ok := gatequality.Value(env, key); ok {
		return value
	}
	return "<unset>"
}

func hasGoFiles(dir string) (bool, error) {
	info, err := os.Stat(dir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, nil
	}
	found := false
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".go") && d.Type().IsRegular() {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found, err
}

func runGolangCILint(env []string) error {
	if _, err := os.Stat(".golangci.yml"); err != nil {
		return nil
	}
	lintBin, err := exec.LookPath("golangci-lint")
	if err != nil {
		fmt.Fprintf(os.Stderr, "check-go-quality: golangci-lint not found on PATH; skipping lint check\n")
		return nil
	}
	targets := []struct {
		dir  string
		args []string
	}{
		{
			dir:  ".",
			args: []string{"run", "./nib/...", "./cmd/...", "./internal/...", "./pkg/...", "./scripts/...", "./tools/...", "./verification/..."},
		},
		{
			dir:  filepath.Join("plugins", "sofa-harness-codex"),
			args: []string{"run", "-c", "../../.golangci.yml", "./..."},
		},
		{
			dir:  filepath.Join("plugins", "sofa-harness-copilot"),
			args: []string{"run", "-c", "../../.golangci.yml", "./..."},
		},
	}
	for _, target := range targets {
		if target.dir != "." {
			if _, statErr := os.Stat(target.dir); statErr != nil {
				continue
			}
		}
		cmd := exec.Command(lintBin, target.args...)
		cmd.Dir = target.dir
		cmd.Env = env
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if runErr := cmd.Run(); runErr != nil {
			return fmt.Errorf("golangci-lint (%s): %w", target.dir, runErr)
		}
	}
	return nil
}

func testParallelism() int {
	n := runtime.GOMAXPROCS(0)
	if n < 1 {
		return 1
	}
	if n > 8 {
		return 8
	}
	return n
}

func runStaticChecks(env []string) error {
	type checkFn struct {
		name string
		fn   func() error
	}
	checks := []checkFn{
		{
			name: "go vet ./...",
			fn: func() error {
				vetCmd := exec.Command("go", "vet", "./...")
				vetCmd.Env = env
				vetCmd.Stdout = os.Stdout
				vetCmd.Stderr = os.Stderr
				if err := vetCmd.Run(); err != nil {
					return fmt.Errorf("go vet ./...: %w", err)
				}
				return nil
			},
		},
		{
			name: "golangci-lint",
			fn:   func() error { return runGolangCILint(env) },
		},
	}

	hasNib, err := hasGoFiles("nib")
	if err != nil {
		return fmt.Errorf("inspect nib directory: %w", err)
	}
	if hasNib {
		checks = append(checks, checkFn{
			name: "nibboundary",
			fn: func() error {
				nibCmd := exec.Command("go", "run", "./cmd/nibboundary", "./nib/...")
				nibCmd.Env = env
				nibCmd.Stdout = os.Stdout
				nibCmd.Stderr = os.Stderr
				if err := nibCmd.Run(); err != nil {
					return fmt.Errorf("nibboundary ./nib/...: %w", err)
				}
				return nil
			},
		})
	}

	errs := make([]error, len(checks))
	var wg sync.WaitGroup
	for i, c := range checks {
		wg.Add(1)
		go func(idx int, runCheck func() error) {
			defer wg.Done()
			errs[idx] = runCheck()
		}(i, c.fn)
	}
	wg.Wait()
	for _, checkErr := range errs {
		if checkErr != nil {
			return checkErr
		}
	}
	return nil
}

func run() error {
	env := resolveModuleEnv(sanitizedEnv())

	unformatted, err := checkGofmt(".")
	if err != nil {
		return fmt.Errorf("gofmt check: %w", err)
	}
	if len(unformatted) > 0 {
		fmt.Fprintf(os.Stderr, "unformatted files:\n%s\n", strings.Join(unformatted, "\n"))
		return fmt.Errorf("gofmt check failed")
	}

	if err := runStaticChecks(env); err != nil {
		return err
	}

	// Cap package parallelism to avoid starving container CPU budgets while still
	// compiling and executing the 120+ packages concurrently.
	testCmd := exec.Command("go", "test", "./...", "-count=1", "-p", fmt.Sprintf("%d", testParallelism()))
	testCmd.Env = env
	testCmd.Stdout = os.Stdout
	testCmd.Stderr = os.Stderr
	if err := testCmd.Run(); err != nil {
		return fmt.Errorf("go test ./... -count=1: %w", err)
	}
	return nil
}
