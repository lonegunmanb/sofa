//go:build ignore

// Command check-go-quality runs a portable gofmt check, go vet, golangci-lint,
// hookspurity (actor domain packages and generated gen/<actor>/logic.go
// adapters), deadcode reachability (diffed against scripts/deadcode-allowlist.txt),
// nibboundary (when nib/ is affected), and go test -count=1 across Windows,
// macOS, and Linux (both host and container sandboxes) without requiring POSIX
// sh or tripping on Windows core.autocrlf CRLF checkouts or .sofa* runtime
// directories.
//
// By default it computes the reverse-dependency closure of git-changed packages
// (via `go list`) so iterative checks only lint changed packages and run
// `go test -count=1` on affected packages and all their transitive dependents.
// Set SOFA_FULL_QUALITY=1 (or SOFA_NO_TEST_CACHE=1) to force a full-repo run.
//
// Set SOFA_ENFORCE_PENDING_IMPL=1 (or pass -enforce-pending-impl) to reject
// leftover PENDING_IMPL markers in *_test.go files and unexpected skip events
// in the go test -json streams, including the nested nib/sdk/go module. The
// gate is opt-in so test-authoring workers can leave PENDING_IMPL skips while
// implementation and CI enforce zero skips. The skip allowlist file
// (SOFA_SKIP_ALLOWLIST_FILE, default scripts/skip-allowlist.txt) accepts one
// exact "<package>" or "<package> <test>" key per line; blank lines and
// full-line "#" comments are ignored, and keys are kept verbatim so legal Go
// subtest names containing "#" or "," work. SOFA_SKIP_ALLOWLIST is a separate
// comma-separated inline list and cannot express keys containing commas.
//
// The module-source policy (see specs/096-quality-gate-module-proxy-fallback) is
// implemented in internal/gatequality so that it is covered by `go test ./...`;
// this file only wires it in. It affects which proxy the child `go` commands use
// and never their pass/fail verdict.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"go/build"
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
	"github.com/lonegunmanb/sofa/scripts/qualityscope"
)

// moduleWarmupTimeout bounds one module-download attempt. A reachable mirror
// needs a few seconds on a cold cache; an endpoint that blackholes connections
// fails after the dial timeout, well inside this bound.
const moduleWarmupTimeout = 60 * time.Second

const (
	deadcodeFallbackTool  = "golang.org/x/tools/cmd/deadcode@v0.54.0"
	deadcodeAllowlistPath = "scripts/deadcode-allowlist.txt"
)

// deadcodeArgs returns the executable and arguments for the reachability gate.
// A pre-installed `deadcode` on PATH is preferred; otherwise the pinned tool
// version is resolved through `go run`.
func deadcodeArgs() (string, []string) {
	if bin, err := exec.LookPath("deadcode"); err == nil {
		return bin, []string{"./cmd/sofa", "./nib/cmd/nib"}
	}
	return "go", []string{"run", deadcodeFallbackTool, "./cmd/sofa", "./nib/cmd/nib"}
}

// runDeadcodeCheck runs `deadcode ./cmd/sofa ./nib/cmd/nib` and fails when an
// unlisted unreachable function appears or an allowlist entry is stale.
func runDeadcodeCheck(env []string) error {
	bin, args := deadcodeArgs()
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("deadcode (%s): %w: %s", bin, err, strings.TrimSpace(stderr.String()))
	}
	findings, err := gatequality.ParseDeadcodeOutput(stdout.String())
	if err != nil {
		return fmt.Errorf("parse deadcode output: %w", err)
	}
	rawAllowlist, err := os.ReadFile(filepath.FromSlash(deadcodeAllowlistPath))
	if err != nil {
		return fmt.Errorf("read %s: %w", deadcodeAllowlistPath, err)
	}
	entries, err := gatequality.ParseDeadcodeAllowlist(string(rawAllowlist))
	if err != nil {
		return err
	}
	report := gatequality.DiffDeadcode(findings, entries)
	if !report.OK() {
		return fmt.Errorf("%s", report.Error())
	}
	fmt.Fprintf(os.Stderr, "check-go-quality: deadcode gate passed (%d allowlisted unreachable function(s))\n", len(findings))
	return nil
}

// runHookspurityCheck runs the actor domain and generated-adapter purity
// analyzer over every package in the root module, so generated logic.go files
// under any **/gen/<actor>/ tree are gated without a directory allowlist.
func runHookspurityCheck(out io.Writer, env []string) error {
	cmd := exec.Command("go", "run", "./cmd/hookspurity", "./...")
	cmd.Env = env
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("hookspurity: %w", err)
	}
	return nil
}

// shouldRunHookspurity selects the purity gate for full runs and for incremental
// changes that can affect actor domain packages or gen/<actor>/logic.go adapters.
func shouldRunHookspurity(scope qualityScope) bool {
	if scope.full || scope.lintAll {
		return true
	}
	return gatequality.HookspurityAffected(scope.changedFiles)
}

type qualityScope struct {
	full           bool
	lintAll        bool
	changedFiles   []string
	directDirs     []string
	testPkgs       []string
	lintRootPkgs   []string
	lintCodex      bool
	lintCopilot    bool
	lintHarnessSDK bool
	runNibBoundary bool
	vetExtraPkgs   []string
}

func main() {
	flag.BoolVar(&enforcePendingImpl, "enforce-pending-impl", isTruthyEnv("SOFA_ENFORCE_PENDING_IMPL"),
		"reject PENDING_IMPL markers in *_test.go and unexpected go test -json skip events")
	flag.Parse()
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "check-go-quality: %v\n", err)
		os.Exit(1)
	}
}

var enforcePendingImpl bool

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

func checkGofmtFile(path string) (bool, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return true, nil
		}
		return false, err
	}
	norm := bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
	formatted, err := format.Source(norm)
	if err != nil {
		return false, fmt.Errorf("parse %s: %w", path, err)
	}
	return bytes.Equal(norm, formatted), nil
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
		ok, err := checkGofmtFile(path)
		if err != nil {
			return err
		}
		if !ok {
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

func checkGofmtFiles(files []string) ([]string, error) {
	var unformatted []string
	for _, f := range files {
		if !strings.HasSuffix(f, ".go") {
			continue
		}
		ok, err := checkGofmtFile(filepath.FromSlash(f))
		if err != nil {
			return nil, err
		}
		if !ok {
			unformatted = append(unformatted, f)
		}
	}
	return unformatted, nil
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

// isBuildExcludedDir reports whether dir contains Go files that are all
// excluded by the current build constraints, such as a standalone
// //go:build ignore helper. Explicitly naming such a directory in go or
// golangci-lint invocations fails with "build constraints exclude all Go
// files", so incremental gate selection must skip it.
func isBuildExcludedDir(dir string) bool {
	ctx := build.Default
	ctx.CgoEnabled = false
	pkg, err := ctx.ImportDir(filepath.FromSlash(dir), 0)
	if err == nil {
		return len(pkg.GoFiles)+len(pkg.CgoFiles)+len(pkg.TestGoFiles)+len(pkg.XTestGoFiles) == 0
	}
	var noGo *build.NoGoError
	return errors.As(err, &noGo)
}

func isTruthyEnv(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	return v == "1" || strings.EqualFold(v, "true")
}

func gitOutput(args ...string) (string, error) {
	out, err := exec.Command("git", args...).Output()
	return strings.TrimSpace(string(out)), err
}

func gitBaseRef() string {
	head, err := gitOutput("rev-parse", "HEAD")
	if err != nil || head == "" {
		return ""
	}
	for _, ref := range []string{"main", "origin/main"} {
		if mb, mbErr := gitOutput("merge-base", "HEAD", ref); mbErr == nil && mb != "" && mb != head {
			return mb
		}
	}
	if prev, prevErr := gitOutput("rev-parse", "--verify", "HEAD~1"); prevErr == nil && prev != "" {
		return prev
	}
	return ""
}

func collectChangedFiles() ([]string, bool) {
	seen := make(map[string]struct{})
	addPath := func(p string) {
		p = strings.TrimSpace(strings.Trim(p, `"`))
		if p != "" {
			seen[filepath.ToSlash(p)] = struct{}{}
		}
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

	if base := gitBaseRef(); base != "" {
		if diffOut, diffErr := exec.Command("git", "diff", "--name-only", base+"..HEAD").Output(); diffErr == nil {
			for _, line := range strings.Split(string(diffOut), "\n") {
				addPath(line)
			}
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
		if dir == "" || dir == "." || dir == "plugins" || strings.HasPrefix(dir, "plugins/") ||
			dir == "nib/sdk/go" || strings.HasPrefix(dir, "nib/sdk/go/") {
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

func readModulePath() string {
	return readModulePathFrom("go.mod")
}

func readModulePathFrom(path string) string {
	data, err := os.ReadFile(filepath.FromSlash(path))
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

func reverseDepClosure(env []string, directDirs []string) ([]string, bool) {
	modPath := readModulePath()
	if modPath == "" {
		return nil, false
	}
	formatStr := `{{.ImportPath}}|{{join .Imports " "}}|{{join .TestImports " "}}|{{join .XTestImports " "}}`
	cmd := exec.Command("go", "list", "-f", formatStr, "./...")
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}

	revDeps := make(map[string][]string)
	allPkgs := make(map[string]struct{})
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.Split(line, "|")
		if len(parts) != 4 || parts[0] == "" {
			continue
		}
		pkg := parts[0]
		allPkgs[pkg] = struct{}{}
		for _, field := range parts[1:] {
			for _, imp := range strings.Fields(field) {
				if strings.HasPrefix(imp, modPath) {
					revDeps[imp] = append(revDeps[imp], pkg)
				}
			}
		}
	}

	visited := make(map[string]struct{})
	var queue []string
	for _, d := range directDirs {
		imp := modPath + "/" + d
		if _, exists := allPkgs[imp]; exists {
			if _, seen := visited[imp]; !seen {
				visited[imp] = struct{}{}
				queue = append(queue, imp)
			}
		}
	}
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		for _, dep := range revDeps[curr] {
			if _, seen := visited[dep]; !seen {
				visited[dep] = struct{}{}
				queue = append(queue, dep)
			}
		}
	}

	res := make([]string, 0, len(visited))
	for imp := range visited {
		rel := strings.TrimPrefix(imp, modPath+"/")
		res = append(res, "./"+rel)
	}
	sort.Strings(res)
	return res, true
}

func isLintedRootDir(dir string) bool {
	for _, prefix := range []string{"nib", "cmd", "internal", "pkg", "scripts", "tools", "verification"} {
		if dir == prefix || strings.HasPrefix(dir, prefix+"/") {
			return true
		}
	}
	return false
}

func computeScope(env []string) qualityScope {
	if isTruthyEnv("SOFA_FULL_QUALITY") || isTruthyEnv("SOFA_NO_TEST_CACHE") {
		return qualityScope{full: true}
	}
	changed, ok := collectChangedFiles()
	if !ok || len(changed) == 0 {
		return qualityScope{full: true}
	}

	sel := qualityscope.Select(changed)
	if sel.Full {
		return qualityScope{full: true}
	}
	scope := qualityScope{
		lintAll:        sel.LintAll,
		changedFiles:   changed,
		lintCodex:      sel.LintCodex,
		lintCopilot:    sel.LintCopilot,
		lintHarnessSDK: sel.LintHarnessSDK,
		runNibBoundary: sel.RunNibBoundary,
	}
	directSet := make(map[string]struct{})
	addDir := func(dir string) {
		if info, err := os.Stat(filepath.FromSlash(dir)); err == nil && info.IsDir() {
			directSet[dir] = struct{}{}
		}
	}
	for _, dir := range sel.AddDirs {
		addDir(dir)
	}
	for _, f := range changed {
		if dir, found := nearestGoPackageDir(f); found {
			directSet[dir] = struct{}{}
		}
	}

	for d := range directSet {
		scope.directDirs = append(scope.directDirs, d)
		if isBuildExcludedDir(d) {
			continue
		}
		if isLintedRootDir(d) {
			scope.lintRootPkgs = append(scope.lintRootPkgs, "./"+d)
		} else if d == "examples" || strings.HasPrefix(d, "examples/") || d == "tests" || strings.HasPrefix(d, "tests/") {
			scope.vetExtraPkgs = append(scope.vetExtraPkgs, "./"+d)
		}
	}
	sort.Strings(scope.directDirs)
	sort.Strings(scope.lintRootPkgs)
	sort.Strings(scope.vetExtraPkgs)

	if len(scope.directDirs) == 0 {
		if sel.NonDocChanged && !scope.lintCodex && !scope.lintCopilot && !scope.lintHarnessSDK {
			return qualityScope{full: true}
		}
		return scope
	}

	testPkgs, ok := reverseDepClosure(env, scope.directDirs)
	if !ok {
		return qualityScope{full: true}
	}
	scope.testPkgs = testPkgs
	return scope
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

type namedGate struct {
	name string
	fn   func(out io.Writer) error
}

func makeLintCheck(lintBin, dir string, args []string, env []string) namedGate {
	label := filepath.ToSlash(dir)
	if label == "." {
		label = "root"
	}
	return namedGate{
		name: "golangci-lint (" + label + ")",
		fn: func(out io.Writer) error {
			cmd := exec.Command(lintBin, args...)
			cmd.Dir = dir
			cmd.Env = env
			cmd.Stdout = out
			cmd.Stderr = out
			if runErr := cmd.Run(); runErr != nil {
				return fmt.Errorf("golangci-lint (%s): %w", dir, runErr)
			}
			return nil
		},
	}
}

func runGoInDir(out io.Writer, env []string, dir string, args ...string) error {
	cmd := exec.Command("go", args...)
	cmd.Dir = filepath.FromSlash(dir)
	cmd.Env = env
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go %s (%s): %w", strings.Join(args, " "), dir, err)
	}
	return nil
}

func captureGoTestJSON(env []string, dir string, args []string) ([]byte, []byte, error) {
	cmd := exec.Command("go", args...)
	if dir != "" {
		cmd.Dir = filepath.FromSlash(dir)
	}
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	return bytes.Clone(stdout.Bytes()), bytes.Clone(stderr.Bytes()), runErr
}

func writeGoTestFailure(out io.Writer, stderr []byte, failureOutput string) {
	if len(stderr) > 0 {
		_, _ = out.Write(stderr)
	}
	if failureOutput != "" {
		_, _ = io.WriteString(out, failureOutput)
	}
}

func runGoVet(out io.Writer, env []string, pkgs []string) error {
	if len(pkgs) == 0 {
		return nil
	}
	args := append([]string{"vet"}, pkgs...)
	vetCmd := exec.Command("go", args...)
	vetCmd.Env = env
	vetCmd.Stdout = out
	vetCmd.Stderr = out
	if err := vetCmd.Run(); err != nil {
		return fmt.Errorf("go vet %s: %w", strings.Join(pkgs, " "), err)
	}
	return nil
}

func vetUncoveredPackages() ([]string, error) {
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

// lptHeavyPackages orders known long-running test packages ahead of fast
// packages (Longest Processing Time first) so `go test -p N` starts them at
// t=0 instead of letting alphabetical `nib/*` and `scripts/*` packages form a
// late serial straggler tail.
var lptHeavyPackages = map[string]int{
	"./internal/specgen":            1,
	"./nib/harness/runtime":         2,
	"./cmd/sofa-spec-gen":           3,
	"./scripts/plugininstall":       4,
	"./examples":                    5,
	"./nib/specgen":                 6,
	"./nib/worker/executor/process": 7,
	"./nib/session":                 8,
	"./internal/sandbox/runtime":    9,
	"./internal/worker/runner":      10,
	"./internal/cli":                11,
	"./nib/harness/verify":          12,
	"./tests/arch":                  13,
	"./internal/server":             14,
	"./nib/actor/registry":          15,
	"./internal/actor/run":          16,
	"./internal/mcpserver":          17,
	"./tests/integration":           18,
	"./nib/daprhost":                19,
}

func orderPackagesLPT(env []string, pkgs []string) []string {
	expanded := pkgs
	if len(pkgs) == 1 && pkgs[0] == "./..." {
		modPath := readModulePath()
		if modPath != "" {
			cmd := exec.Command("go", "list", "./...")
			cmd.Env = env
			if out, err := cmd.Output(); err == nil {
				var list []string
				for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
					imp := strings.TrimSpace(line)
					if imp == "" {
						continue
					}
					if imp == modPath {
						list = append(list, ".")
					} else if strings.HasPrefix(imp, modPath+"/") {
						list = append(list, "./"+strings.TrimPrefix(imp, modPath+"/"))
					}
				}
				if len(list) > 0 {
					expanded = list
				}
			}
		}
	}
	ordered := append([]string(nil), expanded...)
	sort.SliceStable(ordered, func(i, j int) bool {
		ri, oki := lptHeavyPackages[ordered[i]]
		rj, okj := lptHeavyPackages[ordered[j]]
		if oki && okj {
			return ri < rj
		}
		if oki != okj {
			return oki
		}
		return ordered[i] < ordered[j]
	})
	return ordered
}

func buildStaticGates(env []string, scope qualityScope) ([]namedGate, error) {
	var gates []namedGate
	lintBin, hasLint := findGolangCILint()

	if scope.full || scope.lintAll {
		if hasLint {
			rootArgs := []string{"run", "--allow-parallel-runners", "./nib/...", "./cmd/...", "./internal/...", "./pkg/...", "./scripts/...", "./tools/...", "./verification/..."}
			gates = append(gates, makeLintCheck(lintBin, ".", rootArgs, env))
			for _, sub := range []string{filepath.Join("plugins", "sofa-harness-codex"), filepath.Join("plugins", "sofa-harness-copilot")} {
				if _, err := os.Stat(sub); err == nil {
					gates = append(gates, makeLintCheck(lintBin, sub, []string{"run", "--allow-parallel-runners", "-c", "../../.golangci.yml", "./..."}, env))
				}
			}
			vetPkgs, err := vetUncoveredPackages()
			if err != nil {
				return nil, err
			}
			if len(vetPkgs) > 0 {
				gates = append(gates, namedGate{name: "go vet (extra)", fn: func(out io.Writer) error { return runGoVet(out, env, vetPkgs) }})
			}
		} else {
			gates = append(gates, namedGate{name: "go vet (root)", fn: func(out io.Writer) error { return runGoVet(out, env, []string{"./..."}) }})
		}
	} else {
		if hasLint {
			if len(scope.lintRootPkgs) > 0 {
				args := append([]string{"run", "--allow-parallel-runners"}, scope.lintRootPkgs...)
				gates = append(gates, makeLintCheck(lintBin, ".", args, env))
			}
			if scope.lintCodex {
				sub := filepath.Join("plugins", "sofa-harness-codex")
				if _, err := os.Stat(sub); err == nil {
					gates = append(gates, makeLintCheck(lintBin, sub, []string{"run", "--allow-parallel-runners", "-c", "../../.golangci.yml", "./..."}, env))
				}
			}
			if scope.lintCopilot {
				sub := filepath.Join("plugins", "sofa-harness-copilot")
				if _, err := os.Stat(sub); err == nil {
					gates = append(gates, makeLintCheck(lintBin, sub, []string{"run", "--allow-parallel-runners", "-c", "../../.golangci.yml", "./..."}, env))
				}
			}
			if len(scope.vetExtraPkgs) > 0 {
				gates = append(gates, namedGate{name: "go vet (extra)", fn: func(out io.Writer) error { return runGoVet(out, env, scope.vetExtraPkgs) }})
			}
		} else if len(scope.testPkgs) > 0 {
			gates = append(gates, namedGate{name: "go vet (affected)", fn: func(out io.Writer) error { return runGoVet(out, env, scope.testPkgs) }})
		}
	}

	if scope.full || scope.lintAll || scope.lintHarnessSDK {
		if _, err := os.Stat(filepath.FromSlash("nib/sdk/go/go.mod")); err == nil {
			if hasLint {
				sub := filepath.Join("nib", "sdk", "go")
				gates = append(gates, makeLintCheck(lintBin, sub, []string{"run", "--allow-parallel-runners", "-c", "../../../.golangci.yml", "./..."}, env))
			}
			gates = append(gates, namedGate{name: "go vet (nib/sdk/go)", fn: func(out io.Writer) error { return runGoInDir(out, env, "nib/sdk/go", "vet", "./...") }})
		}
	}

	gates = append(gates, namedGate{
		name: "formallock",
		fn: func(io.Writer) error {
			violations, err := gatequality.CheckFormalLockGuard(".")
			if err != nil {
				return fmt.Errorf("formal proof-lock check: %w", err)
			}
			return gatequality.FormatFormalLockViolations(violations)
		},
	})

	if shouldRunHookspurity(scope) {
		gates = append(gates, namedGate{
			name: "hookspurity",
			fn: func(out io.Writer) error {
				return runHookspurityCheck(out, env)
			},
		})
	}

	if enforcePendingImpl {
		gates = append(gates, namedGate{
			name: "pending-impl guard",
			fn: func(io.Writer) error {
				return gatequality.RejectPendingImpl(".")
			},
		})
	}

	gates = append(gates, namedGate{
		name: "go build ./...",
		fn: func(out io.Writer) error {
			buildCmd := exec.Command("go", "build", "./...")
			buildCmd.Env = env
			buildCmd.Stdout = out
			buildCmd.Stderr = out
			if err := buildCmd.Run(); err != nil {
				return fmt.Errorf("CGO_ENABLED=0 go build ./...: %w", err)
			}
			return nil
		},
	})

	return gates, nil
}

// buildTestOverlapGates returns whole-program reachability and boundary checks
// that run concurrently alongside static gates and go test.
func buildTestOverlapGates(env, boundaryEnv []string, scope qualityScope) ([]namedGate, error) {
	hasNib, err := hasGoFiles("nib")
	if err != nil {
		return nil, fmt.Errorf("inspect nib directory: %w", err)
	}
	plan := qualityscope.PlanOverlapChecks(scope.full, scope.runNibBoundary, hasNib)
	var gates []namedGate
	if plan.NibBoundary {
		gates = append(gates, namedGate{
			name: "nibboundary",
			fn: func(out io.Writer) error {
				nibCmd := exec.Command("go", "run", "./cmd/nibboundary", "./nib/...")
				nibCmd.Env = boundaryEnv
				nibCmd.Stdout = out
				nibCmd.Stderr = out
				if err := nibCmd.Run(); err != nil {
					return fmt.Errorf("nibboundary ./nib/...: %w", err)
				}
				return nil
			},
		})
	}
	if plan.Deadcode {
		gates = append(gates, namedGate{
			name: "deadcode",
			fn:   func(io.Writer) error { return runDeadcodeCheck(env) },
		})
	}
	return gates, nil
}

func buildTestGates(env []string, scope qualityScope) []namedGate {
	var gates []namedGate
	pFlag := fmt.Sprintf("%d", testParallelism())
	pkgs := []string{"./..."}
	runRootTests := true
	if !scope.full {
		if len(scope.testPkgs) == 0 {
			runRootTests = false
			if !scope.lintHarnessSDK {
				fmt.Fprintf(os.Stderr, "check-go-quality: no Go packages affected by changed files; skipping go test\n")
			}
		} else {
			if len(scope.testPkgs) < 80 {
				pkgs = scope.testPkgs
			}
			fmt.Fprintf(os.Stderr, "check-go-quality: incremental mode (%d direct, %d affected package(s))\n",
				len(scope.directDirs), len(scope.testPkgs))
		}
	}
	if runRootTests {
		orderedPkgs := orderPackagesLPT(env, pkgs)
		gates = append(gates, namedGate{
			name: "go test (root)",
			fn: func(out io.Writer) error {
				return runRootGoTestWithBudget(out, env, pFlag, orderedPkgs)
			},
		})
	}
	if scope.full || scope.lintHarnessSDK {
		if _, err := os.Stat(filepath.FromSlash("nib/sdk/go/go.mod")); err == nil {
			gates = append(gates, namedGate{
				name: "go test (nib/sdk/go)",
				fn: func(out io.Writer) error {
					return runSDKGoTest(out, env)
				},
			})
		}
	}
	return gates
}

func runSDKGoTest(out io.Writer, env []string) error {
	if !enforcePendingImpl {
		return runGoInDir(out, env, "nib/sdk/go", "test", "-count=1", "./...")
	}
	args := []string{"test", "-json", "-count=1", "./..."}
	rawJSON, stderr, runErr := captureGoTestJSON(env, "nib/sdk/go", args)
	summary, parseErr := gatequality.ParseGoTestJSON(bytes.NewReader(rawJSON), readModulePathFrom("nib/sdk/go/go.mod"))
	if runErr != nil {
		writeGoTestFailure(out, stderr, summary.FailureOutput)
		return fmt.Errorf("go test %s (nib/sdk/go): %w", strings.Join(args, " "), runErr)
	}
	if parseErr != nil {
		return parseErr
	}
	skipAllowlist, loadErr := loadSkipAllowlist()
	if loadErr != nil {
		return loadErr
	}
	return gatequality.RejectUnexpectedSkips(bytes.NewReader(rawJSON), skipAllowlist)
}

func loadSlowTestAllowlist() ([]gatequality.SlowTestAllowlistEntry, error) {
	raw, err := os.ReadFile(filepath.FromSlash(gatequality.SlowTestAllowlistPath))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", gatequality.SlowTestAllowlistPath, err)
	}
	return gatequality.ParseSlowTestAllowlist(string(raw))
}

func loadSkipAllowlist() (map[string]struct{}, error) {
	allowlist := make(map[string]struct{})
	explicitPath := strings.TrimSpace(os.Getenv("SOFA_SKIP_ALLOWLIST_FILE"))
	filePath := explicitPath
	if filePath == "" {
		filePath = "scripts/skip-allowlist.txt"
	}
	//nolint:gosec // G304: the opt-in skip gate reads an operator-supplied allowlist path.
	raw, err := os.ReadFile(filepath.FromSlash(filePath))
	switch {
	case err == nil:
		for key := range gatequality.ParseSkipAllowlistFile(string(raw)) {
			allowlist[key] = struct{}{}
		}
	case os.IsNotExist(err) && explicitPath == "":
	default:
		return nil, fmt.Errorf("read skip allowlist %s: %w", filePath, err)
	}
	if inline := os.Getenv("SOFA_SKIP_ALLOWLIST"); strings.TrimSpace(inline) != "" {
		for key := range gatequality.ParseSkipAllowlistInline(inline) {
			allowlist[key] = struct{}{}
		}
	}
	return allowlist, nil
}

func runRootGoTestWithBudget(out io.Writer, env []string, pFlag string, orderedPkgs []string) error {
	budget, err := gatequality.ResolveSlowTestBudget(os.Getenv("SOFA_SLOW_TEST_BUDGET"), gatequality.DefaultSlowTestBudget)
	if err != nil {
		return err
	}
	allowlist, err := loadSlowTestAllowlist()
	if err != nil {
		return err
	}

	args := append([]string{"test", "-json", "-count=1", "-p", pFlag}, orderedPkgs...)
	rawJSON, stderr, runErr := captureGoTestJSON(env, "", args)
	summary, parseErr := gatequality.ParseGoTestJSON(bytes.NewReader(rawJSON), readModulePath())
	if runErr != nil {
		writeGoTestFailure(out, stderr, summary.FailureOutput)
		return fmt.Errorf("go test -count=1: %w", runErr)
	}
	if parseErr != nil {
		return parseErr
	}

	if enforcePendingImpl {
		skipAllowlist, loadErr := loadSkipAllowlist()
		if loadErr != nil {
			return loadErr
		}
		if skipErr := gatequality.RejectUnexpectedSkips(bytes.NewReader(rawJSON), skipAllowlist); skipErr != nil {
			return skipErr
		}
	}

	report := gatequality.CheckSlowTests(summary.Timings, budget, allowlist)
	if top := report.FormatTop(5); top != "" {
		fmt.Fprint(os.Stderr, top)
	}
	if !report.OK() {
		return fmt.Errorf("%s", report.Error())
	}
	return nil
}

func runParallelGates(gates []namedGate) error {
	errs := make([]error, len(gates))
	var printMu sync.Mutex
	var wg sync.WaitGroup
	for i, gate := range gates {
		wg.Add(1)
		go func(idx int, g namedGate) {
			defer wg.Done()
			start := time.Now()
			var buf bytes.Buffer
			err := g.fn(&buf)
			elapsed := time.Since(start).Round(10 * time.Millisecond)
			errs[idx] = err

			printMu.Lock()
			defer printMu.Unlock()
			status := "PASS"
			if err != nil {
				status = "FAIL"
			}
			fmt.Fprintf(os.Stderr, "check-go-quality: [%s] %s (%s)\n", status, g.name, elapsed)
			if err != nil && buf.Len() > 0 {
				_, _ = os.Stderr.Write(buf.Bytes())
				if !bytes.HasSuffix(buf.Bytes(), []byte("\n")) {
					_, _ = os.Stderr.WriteString("\n")
				}
			}
		}(i, gate)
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
	totalStart := time.Now()
	hostEnv := sanitizedEnv()
	baseEnv := qualityscope.PureGoEnv(hostEnv)
	scope := computeScope(baseEnv)
	env := baseEnv
	if scope.full {
		env = resolveModuleEnv(baseEnv)
	}
	boundaryEnv := qualityscope.BoundaryEnv(env, hostEnv)

	var (
		unformatted []string
		err         error
	)
	if scope.full {
		unformatted, err = checkGofmt(".")
	} else {
		unformatted, err = checkGofmtFiles(scope.changedFiles)
	}
	if err != nil {
		return fmt.Errorf("gofmt check: %w", err)
	}
	if len(unformatted) > 0 {
		fmt.Fprintf(os.Stderr, "unformatted files:\n%s\n", strings.Join(unformatted, "\n"))
		return fmt.Errorf("gofmt check failed")
	}

	staticGates, err := buildStaticGates(env, scope)
	if err != nil {
		return err
	}
	overlapGates, err := buildTestOverlapGates(env, boundaryEnv, scope)
	if err != nil {
		return err
	}
	testGates := buildTestGates(env, scope)

	allGates := make([]namedGate, 0, len(staticGates)+len(overlapGates)+len(testGates))
	allGates = append(allGates, testGates...)
	allGates = append(allGates, staticGates...)
	allGates = append(allGates, overlapGates...)
	if err := runParallelGates(allGates); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "check-go-quality: all %d gate(s) passed in %s\n",
		len(allGates), time.Since(totalStart).Round(10*time.Millisecond))
	return nil
}
