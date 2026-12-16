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
	"sort"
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

func setEnvVar(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, key) {
			if !replaced {
				out = append(out, key+"="+value)
				replaced = true
			}
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, key+"="+value)
	}
	return out
}

// resolveModuleEnv picks the environment for the vet/test children by actually
// downloading the module graph with each candidate in turn. When GOMODCACHE
// already satisfies the module graph offline, we skip network probes entirely.
func resolveModuleEnv(env []string) []string {
	if err := warmModules(setEnvVar(env, "GOPROXY", "off")); err == nil {
		return env
	}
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

func findGolangCILint() (string, bool) {
	if _, err := os.Stat(".golangci.yml"); err != nil {
		return "", false
	}
	lintBin, err := exec.LookPath("golangci-lint")
	if err != nil {
		fmt.Fprintf(os.Stderr, "check-go-quality: golangci-lint not found on PATH; skipping lint check\n")
		return "", false
	}
	return lintBin, true
}

func golangCILintChecks(lintBin string, env []string) []func() error {
	targets := []struct {
		dir  string
		args []string
	}{
		{
			dir:  ".",
			args: []string{"run", "--allow-parallel-runners", "./nib/...", "./cmd/...", "./internal/...", "./pkg/...", "./scripts/...", "./tools/...", "./verification/..."},
		},
		{
			dir:  filepath.Join("plugins", "sofa-harness-codex"),
			args: []string{"run", "--allow-parallel-runners", "-c", "../../.golangci.yml", "./..."},
		},
		{
			dir:  filepath.Join("plugins", "sofa-harness-copilot"),
			args: []string{"run", "--allow-parallel-runners", "-c", "../../.golangci.yml", "./..."},
		},
	}
	var checks []func() error
	for _, target := range targets {
		if target.dir != "." {
			if _, statErr := os.Stat(target.dir); statErr != nil {
				continue
			}
		}
		dir := target.dir
		args := target.args
		checks = append(checks, func() error {
			cmd := exec.Command(lintBin, args...)
			cmd.Dir = dir
			cmd.Env = env
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			if runErr := cmd.Run(); runErr != nil {
				return fmt.Errorf("golangci-lint (%s): %w", dir, runErr)
			}
			return nil
		})
	}
	return checks
}

func runGoVet(env []string, pkgs []string) error {
	if len(pkgs) == 0 {
		return nil
	}
	args := append([]string{"vet"}, pkgs...)
	vetCmd := exec.Command("go", args...)
	vetCmd.Env = env
	vetCmd.Stdout = os.Stdout
	vetCmd.Stderr = os.Stderr
	if err := vetCmd.Run(); err != nil {
		return fmt.Errorf("go vet %s: %w", strings.Join(pkgs, " "), err)
	}
	return nil
}

func vetUncoveredPackages() ([]string, error) {
	// .golangci.yml enables default: standard (which includes govet) on
	// ./nib/..., ./cmd/..., ./internal/..., ./pkg/..., ./scripts/..., ./tools/...,
	// and ./verification/...; only vet the remaining top-level Go trees.
	var pkgs []string
	for _, dir := range []string{"examples", "tests"} {
		ok, err := hasGoFiles(dir)
		if err != nil {
			return nil, fmt.Errorf("inspect %s directory: %w", dir, err)
		}
		if ok {
			pkgs = append(pkgs, "./"+dir+"/...")
		}
	}
	return pkgs, nil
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
	var checks []func() error
	if lintBin, ok := findGolangCILint(); ok {
		checks = append(checks, golangCILintChecks(lintBin, env)...)
		vetPkgs, err := vetUncoveredPackages()
		if err != nil {
			return err
		}
		if len(vetPkgs) > 0 {
			checks = append(checks, func() error { return runGoVet(env, vetPkgs) })
		}
	} else {
		checks = append(checks, func() error { return runGoVet(env, []string{"./..."}) })
	}

	hasNib, err := hasGoFiles("nib")
	if err != nil {
		return fmt.Errorf("inspect nib directory: %w", err)
	}
	if hasNib {
		checks = append(checks, func() error {
			nibCmd := exec.Command("go", "run", "./cmd/nibboundary", "./nib/...")
			nibCmd.Env = env
			nibCmd.Stdout = os.Stdout
			nibCmd.Stderr = os.Stderr
			if err := nibCmd.Run(); err != nil {
				return fmt.Errorf("nibboundary ./nib/...: %w", err)
			}
			return nil
		})
	}

	errs := make([]error, len(checks))
	var wg sync.WaitGroup
	for i, runCheck := range checks {
		wg.Add(1)
		go func(idx int, fn func() error) {
			defer wg.Done()
			errs[idx] = fn()
		}(i, runCheck)
	}
	wg.Wait()
	for _, checkErr := range errs {
		if checkErr != nil {
			return checkErr
		}
	}
	return nil
}

func readModulePath() string {
	data, err := os.ReadFile("go.mod")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "module" {
			return fields[1]
		}
	}
	return ""
}

func collectChangedFiles() ([]string, bool) {
	seen := make(map[string]struct{})
	addPath := func(p string) {
		p = strings.TrimSpace(strings.Trim(p, `"`))
		if p == "" {
			return
		}
		seen[filepath.ToSlash(p)] = struct{}{}
	}

	statusOut, err := exec.Command("git", "status", "--porcelain").Output()
	if err != nil {
		return nil, false
	}
	for _, line := range strings.Split(string(statusOut), "\n") {
		if len(line) < 4 {
			continue
		}
		entry := strings.TrimSpace(line[3:])
		if _, after, ok := strings.Cut(entry, " -> "); ok {
			addPath(after)
			continue
		}
		addPath(entry)
	}

	if diffOut, diffErr := exec.Command("git", "diff", "--name-only", "HEAD~1..HEAD").Output(); diffErr == nil {
		for _, line := range strings.Split(string(diffOut), "\n") {
			addPath(line)
		}
	}

	files := make([]string, 0, len(seen))
	for p := range seen {
		files = append(files, p)
	}
	sort.Strings(files)
	return files, true
}

func nearestGoPackageDir(relPath string) (string, bool) {
	dir := filepath.ToSlash(filepath.Dir(relPath))
	for {
		if dir == "" || dir == "." {
			return "", false
		}
		if strings.HasPrefix(dir, "plugins/") || dir == "plugins" {
			return "", false
		}
		entries, err := os.ReadDir(filepath.FromSlash(dir))
		if err == nil {
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") {
					return dir, true
				}
			}
		}
		parent := filepath.ToSlash(filepath.Dir(dir))
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func affectedUncachedPackages(changedFiles []string) (pkgs []string, fullUncached bool) {
	pkgSet := make(map[string]struct{})
	addDir := func(dir string) {
		if info, err := os.Stat(filepath.FromSlash(dir)); err == nil && info.IsDir() {
			pkgSet[dir] = struct{}{}
		}
	}
	for _, f := range changedFiles {
		switch {
		case f == "go.mod" || f == "go.sum":
			return nil, true
		case strings.HasPrefix(f, "plugins/") || strings.HasPrefix(f, "scripts/"):
			addDir("examples")
			addDir("scripts")
		case strings.HasPrefix(f, "contracts/"):
			addDir("internal/specgen")
			addDir("cmd/sofa-spec-gen")
			addDir("nib/specgen")
		}
		if dir, ok := nearestGoPackageDir(f); ok {
			pkgSet[dir] = struct{}{}
		}
	}
	pkgs = make([]string, 0, len(pkgSet))
	for d := range pkgSet {
		pkgs = append(pkgs, d)
	}
	sort.Strings(pkgs)
	return pkgs, false
}

func parseCachedPackages(testOutput string) map[string]struct{} {
	cached := make(map[string]struct{})
	for _, line := range strings.Split(testOutput, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == "ok" && fields[2] == "(cached)" {
			cached[fields[1]] = struct{}{}
		}
	}
	return cached
}

func runGoTests(env []string) error {
	pFlag := fmt.Sprintf("%d", testParallelism())
	forceFull := os.Getenv("SOFA_NO_TEST_CACHE") == "1" || strings.EqualFold(os.Getenv("SOFA_NO_TEST_CACHE"), "true")

	var uncachedDirs []string
	if !forceFull {
		if changed, ok := collectChangedFiles(); ok {
			var full bool
			uncachedDirs, full = affectedUncachedPackages(changed)
			forceFull = full
		} else {
			forceFull = true
		}
	}

	if forceFull {
		cmd := exec.Command("go", "test", "./...", "-count=1", "-p", pFlag)
		cmd.Env = env
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("go test ./... -count=1: %w", err)
		}
		return nil
	}

	// Phase 1: run the full suite with Go's content-addressed test cache so
	// modified packages and all transitive dependents re-run while untouched
	// packages reuse cached results.
	var outBuf bytes.Buffer
	cmd := exec.Command("go", "test", "./...", "-p", pFlag)
	cmd.Env = env
	cmd.Stdout = io.MultiWriter(os.Stdout, &outBuf)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go test ./...: %w", err)
	}

	// Phase 2: force -count=1 only on changed/cross-module packages that Phase 1
	// served from cache (catching subprocess blind spots and flaky tests without
	// double-running packages that Phase 1 already executed fresh).
	modPath := readModulePath()
	cachedSet := parseCachedPackages(outBuf.String())
	var needFresh []string
	for _, dir := range uncachedDirs {
		importPath := dir
		if modPath != "" {
			importPath = modPath + "/" + dir
		}
		if _, wasCached := cachedSet[importPath]; wasCached {
			needFresh = append(needFresh, "./"+dir)
		}
	}
	if len(needFresh) == 0 {
		return nil
	}
	fmt.Fprintf(os.Stderr, "check-go-quality: forcing uncached re-run (-count=1) for changed packages: %s\n", strings.Join(needFresh, " "))
	freshArgs := append([]string{"test", "-count=1", "-p", pFlag}, needFresh...)
	freshCmd := exec.Command("go", freshArgs...)
	freshCmd.Env = env
	freshCmd.Stdout = os.Stdout
	freshCmd.Stderr = os.Stderr
	if err := freshCmd.Run(); err != nil {
		return fmt.Errorf("go test -count=1 %s: %w", strings.Join(needFresh, " "), err)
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

	return runGoTests(env)
}
