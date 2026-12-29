//go:build ignore

package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	standaloneModule    = "github.com/lonegunmanb/nib"
	standaloneSDKModule = "github.com/lonegunmanb/nib/sdk/go"
	relayPackagePath    = standaloneModule + "/actor/relay"
	monorepoModule      = "github.com/lonegunmanb/sofa"
	monorepoNibPrefix   = "github.com/lonegunmanb/sofa/nib"
	standaloneNibPrefix = "github.com/lonegunmanb/nib"
	sdkReplaceLine      = "replace " + standaloneSDKModule + " => ./sdk/go"
)

var sofaOnlyModules = []string{
	"github.com/hashicorp/hcl",
	"github.com/hashicorp/hcl/v2",
	"github.com/hashicorp/go-cty-funcs",
	"github.com/zclconf/go-cty",
	"github.com/zclconf/go-cty-yaml",
	"github.com/lonegunmanb/golden",
	"github.com/lonegunmanb/hclfuncs",
	"github.com/heimdalr/dag",
	"github.com/go-git/go-git",
	"github.com/modelcontextprotocol/go-sdk",
}

var newExecCommand = exec.Command

var capturedStdout io.Writer = os.Stdout
var capturedStderr io.Writer = os.Stderr

func main() {
	keepTemp := flag.Bool("keep-temp", false, "keep the temporary standalone module directory")
	skipWeb := flag.Bool("skip-web", false, "skip web typecheck/tests/build and webui/server tests")
	selfTest := flag.Bool("self-test", false, "run standalone gate regression self-tests and exit")
	flag.Parse()
	if mode := os.Getenv("VERIFY_STANDALONE_HELPER"); mode != "" {
		os.Exit(runSelfTestHelper(mode))
	}
	if *selfTest {
		if err := runSelfTests(); err != nil {
			fmt.Fprintf(os.Stderr, "verify-nib-standalone: self-tests: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("verify-nib-standalone: self-tests passed")
		return
	}
	if err := run(*keepTemp, *skipWeb); err != nil {
		fmt.Fprintf(os.Stderr, "verify-nib-standalone: %v\n", err)
		os.Exit(1)
	}
}

func run(keepTemp, skipWeb bool) (retErr error) {
	repoRoot, err := locateRepoRoot()
	if err != nil {
		return err
	}
	if err := ensureRaceSupported(); err != nil {
		return err
	}
	if err := runSelfTests(); err != nil {
		return fmt.Errorf("standalone gate self-tests: %w", err)
	}
	baseDir, err := os.MkdirTemp("", "nib-standalone-*")
	if err != nil {
		return fmt.Errorf("create temporary standalone module: %w", err)
	}
	tmpDir := filepath.Join(baseDir, "repo")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		_ = os.RemoveAll(baseDir)
		return fmt.Errorf("create standalone module directory: %w", err)
	}
	workspace := newStandaloneWorkspace(baseDir, tmpDir, keepTemp)
	defer func() {
		if cleanupErr := workspace.cleanup(); cleanupErr != nil {
			retErr = errors.Join(retErr, cleanupErr)
		}
	}()
	if err := copyNibTree(repoRoot, tmpDir); err != nil {
		return err
	}
	if err := rewriteStandaloneGoFiles(tmpDir); err != nil {
		return err
	}
	if err := writeStandaloneModuleFiles(repoRoot, tmpDir); err != nil {
		return err
	}
	if err := verifyStandaloneIsolation(repoRoot, tmpDir); err != nil {
		return err
	}
	if err := verifyStandaloneGo(repoRoot, tmpDir); err != nil {
		return err
	}
	if skipWeb {
		fmt.Println("verify-nib-standalone: skipped web verification (-skip-web)")
		return nil
	}
	return verifyStandaloneWeb(repoRoot, tmpDir, workspace)
}

type standaloneWorkspace struct {
	baseDir            string
	tmpDir             string
	keepTemp           bool
	nodeModulesMounted bool
	mountedLinks       []string
	remove             func(string) error
	removeAll          func(string) error
	lstat              func(string) (os.FileInfo, error)
}

func newStandaloneWorkspace(baseDir, tmpDir string, keepTemp bool) *standaloneWorkspace {
	return &standaloneWorkspace{
		baseDir: baseDir, tmpDir: tmpDir, keepTemp: keepTemp,
		remove: os.Remove, removeAll: os.RemoveAll, lstat: os.Lstat,
	}
}

func (w *standaloneWorkspace) cleanup() error {
	if w.nodeModulesMounted {
		if err := w.detachNodeModules(); err != nil {
			return err
		}
	}
	if w.keepTemp {
		fmt.Printf("verify-nib-standalone: kept temporary directory %s (standalone module %s)\n", w.baseDir, w.tmpDir)
		return nil
	}
	if err := w.removeAll(w.tmpDir); err != nil {
		return fmt.Errorf("remove temporary directory %s: %w", w.tmpDir, err)
	}
	if err := w.removeAll(w.baseDir); err != nil {
		return fmt.Errorf("remove workspace directory %s: %w", w.baseDir, err)
	}
	return nil
}

func (w *standaloneWorkspace) detachNodeModules() error {
	for _, link := range w.mountedLinks {
		if err := w.remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("detach mounted dependency %s: %w (retaining temp tree)", link, err)
		}
		if _, err := w.lstat(link); err == nil {
			return fmt.Errorf("detach mounted dependency %s: entry still present (retaining temp tree)", link)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("verify detach of %s: %w (retaining temp tree)", link, err)
		}
	}
	target := filepath.Join(w.tmpDir, "web", "node_modules")
	if err := w.removeAll(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove temporary node_modules directory %s: %w", target, err)
	}
	w.nodeModulesMounted = false
	w.mountedLinks = nil
	return nil
}

func locateRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve working directory: %w", err)
	}
	for {
		if pathExists(filepath.Join(dir, "nib", "web", "package.json")) &&
			pathExists(filepath.Join(dir, "go.mod")) {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not find a sofa repository root (go.mod + nib/web/package.json) above %s", dir)
		}
		dir = parent
	}
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func verifyStandaloneIsolation(repoRoot, tmpDir string) error {
	rel, err := filepath.Rel(repoRoot, tmpDir)
	if err != nil {
		return fmt.Errorf("resolve standalone module relative to repository: %w", err)
	}
	if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("temporary standalone module %s must be outside sofa repository %s", tmpDir, repoRoot)
	}
	raw, err := os.ReadFile(filepath.Join(tmpDir, "go.mod"))
	if err != nil {
		return fmt.Errorf("read standalone go.mod: %w", err)
	}
	if !goModHasModule(string(raw), standaloneModule) {
		return fmt.Errorf("standalone go.mod does not declare module %s", standaloneModule)
	}
	for dir := filepath.Dir(tmpDir); ; dir = filepath.Dir(dir) {
		if markers := sofaParentMarkers(dir); len(markers) > 0 {
			return fmt.Errorf("standalone module %s has a sofa parent at %s (%s)", tmpDir, dir, strings.Join(markers, ", "))
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
	}
}

func goModHasModule(raw, modulePath string) bool {
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "module" {
			return fields[1] == modulePath
		}
	}
	return false
}

func sofaParentMarkers(dir string) []string {
	var markers []string
	if raw, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil && goModHasModule(string(raw), monorepoModule) {
		markers = append(markers, "sofa go.mod")
	}
	if pathExists(filepath.Join(dir, "cmd", "nib")) {
		markers = append(markers, "cmd/nib")
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, "plugins", "sofa-harness-*")); len(matches) > 0 {
		markers = append(markers, "plugins/sofa-harness-*")
	}
	return markers
}

func ensureRaceSupported() error {
	if raw, ok := os.LookupEnv("CGO_ENABLED"); ok && strings.TrimSpace(raw) == "0" {
		return errors.New("CGO_ENABLED=0 cannot run `go test -race`; set CGO_ENABLED=1 with a C toolchain")
	}
	cmd := newExecCommand("go", "env", "CGO_ENABLED")
	cmd.Env = offlineEnv()
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("check go env CGO_ENABLED: %w", err)
	}
	if value := strings.TrimSpace(string(out)); value != "1" {
		return fmt.Errorf("go env CGO_ENABLED=%q; `go test -race` requires CGO_ENABLED=1", value)
	}
	return nil
}

func copyNibTree(repoRoot, tmpDir string) error {
	srcRoot := filepath.Join(repoRoot, "nib")
	return filepath.WalkDir(srcRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		if entry.Name() == ".git" || slashRel == "web/node_modules" || slashRel == "web/dist" {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return os.MkdirAll(filepath.Join(tmpDir, rel), 0o755)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		return copyFile(path, filepath.Join(tmpDir, rel), info.Mode().Perm())
	})
}

func copyFile(source, destination string, mode fs.FileMode) error {
	input, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("open %s: %w", source, err)
	}
	defer func() { _ = input.Close() }()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("create %s: %w", destination, err)
	}
	if _, err := io.Copy(output, input); err != nil {
		_ = output.Close()
		return fmt.Errorf("copy %s -> %s: %w", source, destination, err)
	}
	if err := output.Close(); err != nil {
		return fmt.Errorf("close %s: %w", destination, err)
	}
	return nil
}

func rewriteStandaloneGoFiles(root string) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		rewritten := bytes.ReplaceAll(raw,
			[]byte(`"`+monorepoNibPrefix),
			[]byte(`"`+standaloneNibPrefix))
		if bytes.Equal(raw, rewritten) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if err := os.WriteFile(path, rewritten, info.Mode().Perm()); err != nil {
			return fmt.Errorf("rewrite %s: %w", path, err)
		}
		return nil
	})
}

func writeStandaloneModuleFiles(repoRoot, tmpDir string) error {
	rootMod, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		return fmt.Errorf("read root go.mod: %w", err)
	}
	standaloneMod, err := buildStandaloneGoMod(string(rootMod))
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte(standaloneMod), 0o644); err != nil {
		return fmt.Errorf("write standalone go.mod: %w", err)
	}
	rootSum, err := os.ReadFile(filepath.Join(repoRoot, "go.sum"))
	if err != nil {
		return fmt.Errorf("read root go.sum: %w", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "go.sum"), rootSum, 0o644); err != nil {
		return fmt.Errorf("write standalone go.sum: %w", err)
	}
	return nil
}

func buildStandaloneGoMod(rootMod string) (string, error) {
	lines := strings.Split(rootMod, "\n")
	out := make([]string, 0, len(lines))
	inRequire := false
	sdkRequired := false
	sdkReplaced := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "module ") {
			out = append(out, "module "+standaloneModule)
			if strings.Contains(line, "\r") {
				out[len(out)-1] += "\r"
			}
			continue
		}
		if strings.HasPrefix(trimmed, "require (") {
			inRequire = true
			out = append(out, line)
			continue
		}
		if inRequire && trimmed == ")" {
			inRequire = false
			out = append(out, line)
			continue
		}
		if inRequire {
			if module, ok := firstGoModModule(trimmed); ok {
				if isSofaOnlyModule(module) {
					continue
				}
				if module == standaloneSDKModule {
					sdkRequired = true
				}
			}
			out = append(out, line)
			continue
		}
		if strings.HasPrefix(trimmed, "require ") {
			if fields := strings.Fields(trimmed); len(fields) >= 2 {
				if isSofaOnlyModule(fields[1]) {
					continue
				}
				if fields[1] == standaloneSDKModule {
					sdkRequired = true
				}
			}
			out = append(out, line)
			continue
		}
		if strings.HasPrefix(trimmed, "replace ") {
			rewritten, keep, isSDK := rewriteStandaloneReplace(trimmed)
			if keep {
				out = append(out, rewritten)
			}
			sdkReplaced = sdkReplaced || isSDK
			continue
		}
		out = append(out, line)
	}
	if !sdkRequired {
		out = append(out, "", "require "+standaloneSDKModule+" v0.0.0")
	}
	if !sdkReplaced {
		out = append(out, "", sdkReplaceLine)
	}
	return strings.Join(out, "\n"), nil
}

func firstGoModModule(line string) (string, bool) {
	fields := strings.Fields(line)
	if len(fields) < 2 || strings.HasPrefix(line, "//") {
		return "", false
	}
	return fields[0], true
}

func isSofaOnlyModule(path string) bool {
	for _, banned := range sofaOnlyModules {
		if path == banned || strings.HasPrefix(path, banned+"/") {
			return true
		}
	}
	return false
}

func rewriteStandaloneReplace(line string) (rewritten string, keep, isSDK bool) {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return line, true, false
	}
	oldPath := fields[1]
	if oldPath == standaloneSDKModule {
		return sdkReplaceLine, true, true
	}
	if isSofaOnlyModule(oldPath) {
		return "", false, false
	}
	return line, true, false
}

// monorepoOnlyTests lists the exact pre-existing integration tests that need the
// parent sofa checkout (its module root, plugins tree, cmd/nib, or TLA proofs).
// The standalone run skips only these exact names and executes every other test
// in the same packages, so a new implicit parent dependency still fails.
var monorepoOnlyTests = map[string][]string{
	standaloneModule + "/actor/registry": {
		"TestClaimProjection_RequiredGrantMappingCompileChecked",
	},
	standaloneModule + "/harness/verify": {
		"TestAllPluginsVerify",
	},
	standaloneModule + "/server": {
		"TestNibServerCLIRejectsLegacyBlobPrefixFlags",
	},
	standaloneModule + "/specgen": {
		"TestGenerateGo_MemorySingleFlightWakeBehavior",
		"TestGenerateGo_MemoryCrossActionEmptyRequestWake",
		"TestGenerateGo_MemoryCrossActionEmptyPointerRequestWake",
		"TestGenerateGo_MemoryMapDeleteInRange",
		"TestGenerateGo_MemoryMapReset",
		"TestGenerateGo_ImplicitQueryReadsCommittedControl",
		"TestGenerateGo_DomainCloneErrorFailsClosed",
		"TestGenerateGo_ReadOnlyQueryResponseDetached",
		"TestGenerateGo_MemoryWakeAliasAndInvalidTarget",
		"TestGenerateGo_MemoryWakeReasonLocalCompiles",
		"TestGenerateTLA_TypedEffectProjectionBindsDistinctOutputs",
		"TestParser_RuntimeDirective",
		"TestGenerateTLA_SingleFlightPinArgumentLimitCovers64And65Boundary",
	},
}

func verifyStandaloneGo(repoRoot, tmpDir string) error {
	env := offlineEnv()
	if err := checkStandaloneDependencies(tmpDir, env); err != nil {
		return err
	}
	packages, err := listStandalonePackages(tmpDir, env)
	if err != nil {
		return err
	}
	if err := runStandalonePackages(tmpDir, env, packages); err != nil {
		return err
	}
	sdkDir := filepath.Join(tmpDir, "sdk", "go")
	if err := runCommand(sdkDir, env, "go", standaloneGoTestArgs("./...")...); err != nil {
		return err
	}
	return runMonorepoOnlyChecks(repoRoot, env)
}

// standaloneGoTestArgs keeps standalone test execution deterministic: one P per
// test binary, a bounded number of package binaries, and no test-cache reuse.
// Several nib suites read registration state immediately after a channel send
// or assert short wall-clock bounds, which flake when packages run 8 Ps at
// once under -race.
func standaloneGoTestArgs(patterns ...string) []string {
	packageParallelism := runtime.NumCPU()
	if packageParallelism > 4 {
		packageParallelism = 4
	}
	if packageParallelism < 1 {
		packageParallelism = 1
	}
	args := []string{
		"test", "-race", "-cpu=1", "-p", strconv.Itoa(packageParallelism), "-count=1",
	}
	return append(args, patterns...)
}

func listStandalonePackages(dir string, env []string) ([]string, error) {
	cmd := newExecCommand("go", "list", "./...")
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("go list ./... in standalone module: %w\n%s", err, out)
	}
	return strings.Fields(string(out)), nil
}

func runStandalonePackages(dir string, env []string, packages []string) error {
	plan := planStandalonePackages(packages)
	if len(plan.bulk) > 0 {
		if err := runStandaloneBulkTests(dir, env, plan.bulk); err != nil {
			return err
		}
	}
	for _, pkg := range plan.skippedPackages {
		skip := standaloneSkipPattern(pkg)
		fmt.Fprintf(os.Stderr, "verify-nib-standalone: running %s standalone with exact monorepo-only skips: %s\n", pkg, skip)
		if err := runCapturedGoTest(dir, env, standaloneSkippedTestArgs(skip, pkg)...); err != nil {
			return fmt.Errorf("standalone package %s: %w", pkg, err)
		}
	}
	if plan.relay != "" {
		fmt.Fprintf(os.Stderr, "verify-nib-standalone: running scheduled relay package %s with isolated scheduling\n", plan.relay)
		return runStandaloneRelayPackage(dir, env, plan.relay)
	}
	return nil
}

type standaloneTestPlan struct {
	bulk            []string
	skippedPackages []string
	relay           string
}

func planStandalonePackages(packages []string) standaloneTestPlan {
	plan := standaloneTestPlan{}
	for _, pkg := range packages {
		switch {
		case pkg == relayPackagePath:
			plan.relay = pkg
		case len(monorepoOnlyTests[pkg]) > 0:
			plan.skippedPackages = append(plan.skippedPackages, pkg)
		default:
			plan.bulk = append(plan.bulk, pkg)
		}
	}
	sort.Strings(plan.skippedPackages)
	return plan
}

func standaloneSkipPattern(pkg string) string {
	names := monorepoOnlyTests[pkg]
	if len(names) == 0 {
		return ""
	}
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = regexp.QuoteMeta(name)
	}
	return "^(" + strings.Join(quoted, "|") + ")$"
}

func standaloneSkippedTestArgs(skip string, patterns ...string) []string {
	args := standaloneGoTestArgs()
	args = append(args, "-skip", skip)
	return append(args, patterns...)
}

func runMonorepoOnlyChecks(repoRoot string, env []string) error {
	return runMonorepoOnlyChecksWith(repoRoot, env, runCommand)
}

func runMonorepoOnlyChecksWith(repoRoot string, env []string, run commandFunc) error {
	packages := make([]string, 0, len(monorepoOnlyTests))
	for pkg := range monorepoOnlyTests {
		packages = append(packages, pkg)
	}
	sort.Strings(packages)
	for _, pkg := range packages {
		fmt.Fprintf(os.Stderr, "verify-nib-standalone: running monorepo-only integration checks %s: %s\n", pkg, strings.Join(monorepoOnlyTests[pkg], ", "))
		if err := run(repoRoot, env, "go", monorepoOnlyTestArgs(pkg)...); err != nil {
			return fmt.Errorf("monorepo-only integration checks %s: %w", pkg, err)
		}
	}
	return nil
}

func monorepoOnlyTestArgs(pkg string) []string {
	pattern := "./nib/" + strings.TrimPrefix(pkg, standaloneModule+"/")
	return []string{
		"test", "-race", "-cpu=1", "-parallel=1", "-p", "1", "-count=1",
		"-run", standaloneSkipPattern(pkg), pattern,
	}
}

func runStandaloneBulkTests(dir string, env []string, packages []string) error {
	return runCapturedGoTest(dir, env, standaloneGoTestArgs(packages...)...)
}

func runStandaloneRelayPackage(dir string, env []string, pkg string) error {
	args := []string{"test", "-race", "-cpu=1", "-parallel=1", "-p", "1", "-count=1", pkg}
	if err := runCapturedGoTest(dir, env, args...); err != nil {
		return fmt.Errorf("isolated relay package %s: %w", pkg, err)
	}
	return nil
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func runCapturedGoTest(dir string, env []string, args ...string) error {
	return runCaptured(dir, env, "go", args...)
}

func runCaptured(dir string, env []string, name string, args ...string) error {
	return runCapturedTee(dir, env, capturedStdout, capturedStderr, name, args...)
}

func runCapturedTee(dir string, env []string, stdout, stderr io.Writer, name string, args ...string) error {
	cmd := newExecCommand(name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = os.Stdin
	capture := &lockedBuffer{}
	cmd.Stdout = io.MultiWriter(stdout, capture)
	cmd.Stderr = io.MultiWriter(stderr, capture)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s (in %s): %w\n%s", name, strings.Join(args, " "), dir, err, capture.String())
	}
	return nil
}

func offlineEnv() []string {
	env := withEnv(os.Environ(), "GOPROXY", "off")
	env = withEnv(env, "GOWORK", "off")
	env = withEnv(env, "GOTOOLCHAIN", "local")
	return withoutEnv(env, "SOFA_TLC_MAX_HEAP", "SOFA_TLC_WORKERS")
}

func withoutEnv(base []string, keys ...string) []string {
	result := make([]string, 0, len(base))
	for _, entry := range base {
		drop := false
		for _, key := range keys {
			if strings.HasPrefix(entry, key+"=") {
				drop = true
				break
			}
		}
		if !drop {
			result = append(result, entry)
		}
	}
	return result
}

func withEnv(base []string, key, value string) []string {
	result := make([]string, 0, len(base)+1)
	prefix := key + "="
	for _, entry := range base {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		result = append(result, entry)
	}
	return append(result, prefix+value)
}

func checkStandaloneDependencies(tmpDir string, env []string) error {
	cmd := newExecCommand("go", "list", "-deps", "./...")
	cmd.Dir = tmpDir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("go list -deps ./... in standalone module: %w\n%s", err, out)
	}
	var forbidden []string
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if reason := forbiddenDependencyReason(line); reason != "" {
			forbidden = append(forbidden, fmt.Sprintf("%s (%s)", line, reason))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if len(forbidden) > 0 {
		return fmt.Errorf("standalone nib module has forbidden transitive dependencies:\n%s", strings.Join(forbidden, "\n"))
	}
	return nil
}

func forbiddenDependencyReason(line string) string {
	if line == monorepoModule || strings.HasPrefix(line, monorepoModule+"/") {
		return "sofa"
	}
	if strings.Contains(line, "github.com/lonegunmanb/sofa") {
		return "sofa"
	}
	if line == "github.com/hashicorp/hcl" || strings.HasPrefix(line, "github.com/hashicorp/hcl/") {
		return "hcl"
	}
	if line == "github.com/hashicorp/go-cty-funcs" || strings.HasPrefix(line, "github.com/hashicorp/go-cty-funcs/") {
		return "go-cty"
	}
	if line == "github.com/zclconf/go-cty" || strings.HasPrefix(line, "github.com/zclconf/go-cty/") ||
		line == "github.com/zclconf/go-cty-yaml" || strings.HasPrefix(line, "github.com/zclconf/go-cty-yaml/") {
		return "go-cty"
	}
	if line == "github.com/lonegunmanb/golden" || strings.HasPrefix(line, "github.com/lonegunmanb/golden/") {
		return "golden"
	}
	if line == "github.com/lonegunmanb/hclfuncs" || strings.HasPrefix(line, "github.com/lonegunmanb/hclfuncs/") {
		return "hcl"
	}
	if line == "github.com/heimdalr/dag" || strings.HasPrefix(line, "github.com/heimdalr/dag/") {
		return "dag"
	}
	if line == "github.com/go-git/go-git" || strings.HasPrefix(line, "github.com/go-git/go-git/") {
		return "go-git"
	}
	if line == "github.com/modelcontextprotocol/go-sdk" || strings.HasPrefix(line, "github.com/modelcontextprotocol/go-sdk/") {
		return "mcp-go-sdk"
	}
	return ""
}

func runCommand(dir string, env []string, name string, args ...string) error {
	cmd := newExecCommand(name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s (in %s): %w", name, strings.Join(args, " "), dir, err)
	}
	return nil
}

func verifyStandaloneWeb(repoRoot, tmpDir string, workspace *standaloneWorkspace) error {
	return verifyStandaloneWebWith(repoRoot, tmpDir, workspace, runCommand)
}

type commandFunc func(dir string, env []string, name string, args ...string) error

func verifyStandaloneWebWith(repoRoot, tmpDir string, workspace *standaloneWorkspace, run commandFunc) (retErr error) {
	webDir := filepath.Join(tmpDir, "web")
	sourceModules := filepath.Join(repoRoot, "nib", "web", "node_modules")
	targetModules := filepath.Join(webDir, "node_modules")
	env := offlineEnv()
	if info, err := os.Stat(sourceModules); err == nil && info.IsDir() {
		snapshot, snapErr := snapshotSourceModules(sourceModules)
		if snapErr != nil {
			return snapErr
		}
		links, mountErr := prepareNodeModules(sourceModules, targetModules)
		if len(links) > 0 || mountErr == nil {
			workspace.nodeModulesMounted = true
			workspace.mountedLinks = links
		}
		if mountErr != nil {
			return mountErr
		}
		defer func() {
			if verifyErr := verifySourceModulesUnchanged(sourceModules, snapshot); verifyErr != nil {
				retErr = errors.Join(retErr, verifyErr)
			}
		}()
	} else if err := runNPM(webDir, env, run, "ci"); err != nil {
		return fmt.Errorf("nib/web/node_modules absent and npm ci failed: %w", err)
	}
	if err := runNPM(webDir, env, run, "run", "typecheck"); err != nil {
		return err
	}
	if err := runNPM(webDir, env, run, "test"); err != nil {
		return err
	}
	if err := run(tmpDir, env, "go", "run", "./scripts/build-webui.go"); err != nil {
		return err
	}
	return run(tmpDir, env, "go", standaloneWebTestArgs()...)
}

func standaloneWebTestArgs() []string {
	args := standaloneGoTestArgs()
	skips := make(map[string]struct{})
	for pkg, names := range monorepoOnlyTests {
		rel := strings.TrimPrefix(pkg, standaloneModule+"/")
		if rel == "server" || strings.HasPrefix(rel, "server/") || rel == "webui" || strings.HasPrefix(rel, "webui/") {
			for _, name := range names {
				skips[regexp.QuoteMeta(name)] = struct{}{}
			}
		}
	}
	if len(skips) > 0 {
		ordered := make([]string, 0, len(skips))
		for name := range skips {
			ordered = append(ordered, name)
		}
		sort.Strings(ordered)
		args = append(args, "-skip", "^("+strings.Join(ordered, "|")+")$")
	}
	return append(args, "./webui/...", "./server/...")
}

type sourceTreeEntry struct {
	size    int64
	mode    fs.FileMode
	modTime int64
}

func snapshotSourceModules(root string) (map[string]sourceTreeEntry, error) {
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	snapshot := make(map[string]sourceTreeEntry)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		snapshot[rel] = sourceTreeEntry{size: info.Size(), mode: info.Mode(), modTime: info.ModTime().UnixNano()}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("snapshot source node_modules %s: %w", root, err)
	}
	return snapshot, nil
}

func verifySourceModulesUnchanged(root string, before map[string]sourceTreeEntry) error {
	after, err := snapshotSourceModules(root)
	if err != nil {
		return err
	}
	for path, entry := range before {
		got, ok := after[path]
		if !ok {
			return fmt.Errorf("source node_modules mutated: %s removed", path)
		}
		if got != entry {
			return fmt.Errorf("source node_modules mutated: %s changed", path)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			return fmt.Errorf("source node_modules mutated: %s created", path)
		}
	}
	return nil
}

func npmExecutableFor(goos string) string {
	if goos == "windows" {
		return "npm.cmd"
	}
	return "npm"
}

func npmInvocation(goos, npm string, args ...string) (string, []string) {
	if goos != "windows" {
		return npm, append([]string(nil), args...)
	}
	interpreter := os.Getenv("ComSpec")
	if interpreter == "" {
		interpreter = "cmd.exe"
	}
	return interpreter, append([]string{"/d", "/c", npm}, args...)
}

func runNPM(dir string, env []string, run commandFunc, args ...string) error {
	name, fullArgs := npmInvocation(runtime.GOOS, npmExecutableFor(runtime.GOOS), args...)
	return run(dir, env, name, fullArgs...)
}

func standaloneNodeModulesSkipped(name string) bool {
	if name == ".bin" {
		return false
	}
	return strings.HasPrefix(name, ".")
}

func prepareNodeModules(source, target string) ([]string, error) {
	entries, err := os.ReadDir(source)
	if err != nil {
		return nil, fmt.Errorf("read source node_modules %s: %w", source, err)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return nil, fmt.Errorf("create temporary node_modules %s: %w", target, err)
	}
	links := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if standaloneNodeModulesSkipped(name) {
			continue
		}
		src := filepath.Join(source, name)
		dst := filepath.Join(target, name)
		info, statErr := os.Stat(src)
		if statErr != nil {
			return links, fmt.Errorf("stat dependency %s: %w", src, statErr)
		}
		if info.IsDir() {
			if linkErr := linkDirectory(src, dst); linkErr != nil {
				if _, lstatErr := os.Lstat(dst); lstatErr == nil {
					links = append(links, dst)
				}
				return links, linkErr
			}
			links = append(links, dst)
			continue
		}
		if copyErr := copyFile(src, dst, info.Mode().Perm()); copyErr != nil {
			return links, copyErr
		}
	}
	return links, nil
}

func linkDirectory(source, target string) error {
	absSource, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		cmd := newExecCommand("cmd", "/d", "/c", "mklink", "/J", absTarget, absSource)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("create Windows junction %s -> %s: %w: %s", absTarget, absSource, err, out)
		}
		return nil
	}
	if err := os.Symlink(absSource, absTarget); err != nil {
		return fmt.Errorf("symlink %s -> %s: %w", absTarget, absSource, err)
	}
	return nil
}

func runSelfTests() error {
	tests := []struct {
		name string
		fn   func() error
	}{
		{"stream capture", selfTestStreamCapture},
		{"race failure no retry", selfTestRaceFailureNoRetry},
		{"cleanup detach failure", selfTestCleanupDetachFailure},
		{"partial mount cleanup", selfTestPartialMountCleanup},
		{"cleanup npm ci", selfTestCleanupNPMCI},
		{"copy excludes linked dependencies", selfTestCopyExcludesDependencies},
		{"web step keeps source node_modules intact", selfTestWebStepSourceIntact},
		{"npm invocation", selfTestNPMInvocation},
		{"monorepo-only classification", selfTestMonorepoOnlyClassification},
		{"standalone parent isolation", selfTestStandaloneParentIsolation},
		{"offline env ignores ambient workspace", selfTestOfflineEnvGOWORK},
	}
	for _, tc := range tests {
		if err := tc.fn(); err != nil {
			return fmt.Errorf("%s: %w", tc.name, err)
		}
	}
	return nil
}

func runSelfTestHelper(mode string) int {
	switch mode {
	case "streams":
		return selfTestHelperStreams()
	case "race":
		return selfTestHelperRace()
	case "ok":
		return 0
	default:
		fmt.Fprintf(os.Stderr, "verify-nib-standalone: unknown self-test helper mode %q\n", mode)
		return 2
	}
}

func selfTestHelperStreams() int {
	lines := 200
	if raw := os.Getenv("VERIFY_STANDALONE_LINES"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			lines = parsed
		}
	}
	for i := 0; i < lines; i++ {
		_, _ = fmt.Fprintf(os.Stdout, "stdout-%03d\n", i)
		_, _ = fmt.Fprintf(os.Stderr, "stderr-%03d\n", i)
	}
	return 1
}

func selfTestHelperRace() int {
	state := os.Getenv("VERIFY_STANDALONE_STATE")
	if state == "" {
		_, _ = fmt.Fprintln(os.Stderr, "missing VERIFY_STANDALONE_STATE")
		return 2
	}
	prior, _ := os.ReadFile(state)
	calls := strings.Count(string(prior), "call\n")
	file, err := os.OpenFile(state, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "open race state: %v\n", err)
		return 3
	}
	_, _ = fmt.Fprintln(file, "call")
	_ = file.Close()
	if calls > 0 {
		return 0
	}
	_, _ = fmt.Fprintln(os.Stderr, "WARNING: DATA RACE")
	return 1
}

func selfTestStreamCapture() error {
	const lines = 200
	env := withEnv(withEnv(os.Environ(),
		"VERIFY_STANDALONE_HELPER", "streams"),
		"VERIFY_STANDALONE_LINES", strconv.Itoa(lines))
	oldCommand := newExecCommand
	newExecCommand = func(string, ...string) *exec.Cmd { return exec.Command(os.Args[0]) }
	defer func() { newExecCommand = oldCommand }()
	err := runCapturedTee("", env, io.Discard, io.Discard, "self-test-helper")
	if err == nil {
		return errors.New("stream helper unexpectedly succeeded")
	}
	capture := err.Error()
	for i := 0; i < lines; i++ {
		for _, label := range []string{fmt.Sprintf("stdout-%03d", i), fmt.Sprintf("stderr-%03d", i)} {
			if !strings.Contains(capture, label) {
				return fmt.Errorf("captured output missing %s", label)
			}
		}
	}
	return nil
}

func selfTestRaceFailureNoRetry() error {
	base, err := os.MkdirTemp("", "nib-selftest-race-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(base) }()
	oldCommand := newExecCommand
	newExecCommand = func(string, ...string) *exec.Cmd { return exec.Command(os.Args[0]) }
	defer func() { newExecCommand = oldCommand }()
	oldStdout, oldStderr := capturedStdout, capturedStderr
	capturedStdout, capturedStderr = io.Discard, io.Discard
	defer func() { capturedStdout, capturedStderr = oldStdout, oldStderr }()
	if err := selfTestRacePath(base, "bulk", func(env []string) error {
		return runStandaloneBulkTests(base, env, []string{"example.com/fake/pkg"})
	}); err != nil {
		return err
	}
	return selfTestRacePath(base, "relay", func(env []string) error {
		return runStandaloneRelayPackage(base, env, relayPackagePath)
	})
}

func selfTestRacePath(base, name string, run func([]string) error) error {
	state := filepath.Join(base, name+".state")
	env := withEnv(withEnv(os.Environ(),
		"VERIFY_STANDALONE_HELPER", "race"),
		"VERIFY_STANDALONE_STATE", state)
	err := run(env)
	if err == nil {
		return fmt.Errorf("%s: race failure was converted to success", name)
	}
	if !strings.Contains(err.Error(), "WARNING: DATA RACE") {
		return fmt.Errorf("%s: first diagnostic lost: %v", name, err)
	}
	if calls := countHelperCalls(state); calls != 1 {
		return fmt.Errorf("%s: helper invoked %d times, want 1 authoritative invocation", name, calls)
	}
	if err := run(env); err != nil {
		return fmt.Errorf("%s: controlled replay did not pass: %w", name, err)
	}
	return nil
}

func countHelperCalls(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), "call\n")
}

func selfTestCleanupDetachFailure() error {
	base, err := os.MkdirTemp("", "nib-selftest-cleanup-fail-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(base) }()
	tmpDir := filepath.Join(base, "repo")
	mounted := filepath.Join(tmpDir, "web", "node_modules", "dep")
	sentinel := filepath.Join(mounted, "sentinel")
	if err := writeSelfTestFiles(mounted, map[string]string{"sentinel": "keep"}); err != nil {
		return err
	}
	workspace := newStandaloneWorkspace(base, tmpDir, false)
	workspace.nodeModulesMounted = true
	workspace.mountedLinks = []string{mounted}
	workspace.remove = func(string) error { return errors.New("sharing violation") }
	removed := []string{}
	workspace.removeAll = func(path string) error {
		removed = append(removed, path)
		return os.RemoveAll(path)
	}
	err = workspace.cleanup()
	if err == nil || !strings.Contains(err.Error(), "sharing violation") {
		return fmt.Errorf("cleanup error = %v, want sharing violation", err)
	}
	if len(removed) != 0 {
		return fmt.Errorf("cleanup removed paths after failed detach: %v", removed)
	}
	if _, err := os.Stat(sentinel); err != nil {
		return fmt.Errorf("sentinel lost after failed detach: %w", err)
	}
	return nil
}

func selfTestPartialMountCleanup() error {
	if err := selfTestPartialMount(true); err != nil {
		return fmt.Errorf("forced unlink failure: %w", err)
	}
	return selfTestPartialMount(false)
}

func selfTestPartialMount(forceUnlinkFailure bool) error {
	sourceBase, err := os.MkdirTemp("", "nib-selftest-partial-source-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(sourceBase) }()
	workBase, err := os.MkdirTemp("", "nib-selftest-partial-work-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(workBase) }()
	repoRoot := filepath.Join(sourceBase, "sofa")
	sourceModules := filepath.Join(repoRoot, "nib", "web", "node_modules")
	sentinel := filepath.Join(sourceModules, "a-good", "sentinel")
	if err := writeSelfTestFiles(sourceModules, map[string]string{"a-good/sentinel": "keep"}); err != nil {
		return err
	}
	movedTarget := filepath.Join(sourceBase, "moved-workspace")
	if err := os.MkdirAll(movedTarget, 0o755); err != nil {
		return err
	}
	if err := linkDirectory(movedTarget, filepath.Join(sourceModules, "z-missing")); err != nil {
		return err
	}
	if err := os.RemoveAll(movedTarget); err != nil {
		return err
	}
	tmpDir := filepath.Join(workBase, "repo")
	workspace := newStandaloneWorkspace(workBase, tmpDir, false)
	mounted := filepath.Join(tmpDir, "web", "node_modules", "a-good")
	err = verifyStandaloneWebWith(repoRoot, tmpDir, workspace, func(string, []string, string, ...string) error {
		return errors.New("unexpected web command")
	})
	if err == nil {
		return errors.New("expected partial dependency setup failure")
	}
	if _, lstatErr := workspace.lstat(mounted); lstatErr != nil {
		return fmt.Errorf("partially mounted dependency not retained: %w", lstatErr)
	}
	if forceUnlinkFailure {
		workspace.remove = func(path string) error {
			if path == mounted {
				return errors.New("sharing violation")
			}
			return os.Remove(path)
		}
	}
	removed := []string{}
	workspace.removeAll = func(path string) error {
		removed = append(removed, path)
		return os.RemoveAll(path)
	}
	cleanupErr := workspace.cleanup()
	if forceUnlinkFailure {
		if cleanupErr == nil || !strings.Contains(cleanupErr.Error(), "sharing violation") {
			return fmt.Errorf("cleanup error = %v, want sharing violation", cleanupErr)
		}
		if len(removed) != 0 {
			return fmt.Errorf("cleanup removed paths after failed detach: %v", removed)
		}
		if _, statErr := os.Stat(mounted); statErr != nil {
			return fmt.Errorf("mounted entry lost after failed detach: %w", statErr)
		}
		if err := os.Remove(mounted); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		if cleanupErr != nil {
			return fmt.Errorf("cleanup after successful detach failed: %w", cleanupErr)
		}
		targetModules := filepath.Join(tmpDir, "web", "node_modules")
		want := []string{targetModules, tmpDir, workBase}
		if !slices.Equal(removed, want) {
			return fmt.Errorf("cleanup order = %v, want %v", removed, want)
		}
		if _, statErr := os.Stat(workBase); !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("temporary tree retained after successful detach: %v", statErr)
		}
	}
	got, readErr := os.ReadFile(sentinel)
	if readErr != nil || string(got) != "keep" {
		return fmt.Errorf("source sentinel changed: %v %q", readErr, got)
	}
	return nil
}

func selfTestCleanupNPMCI() error {
	base, err := os.MkdirTemp("", "nib-selftest-cleanup-ok-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(base) }()
	tmpDir := filepath.Join(base, "repo")
	modules := filepath.Join(tmpDir, "web", "node_modules", "dep")
	if err := writeSelfTestFiles(modules, map[string]string{"index.js": "x"}); err != nil {
		return err
	}
	workspace := newStandaloneWorkspace(base, tmpDir, false)
	removed := []string{}
	workspace.removeAll = func(path string) error {
		removed = append(removed, path)
		return os.RemoveAll(path)
	}
	if err := workspace.cleanup(); err != nil {
		return err
	}
	if len(removed) != 2 || removed[0] != tmpDir || removed[1] != base {
		return fmt.Errorf("npm ci cleanup order = %v, want [%s %s]", removed, tmpDir, base)
	}
	if _, err := os.Stat(base); !os.IsNotExist(err) {
		return fmt.Errorf("npm ci workspace retained: %v", err)
	}
	return selfTestCleanupMountedLink()
}

func selfTestCleanupMountedLink() error {
	target, err := os.MkdirTemp("", "nib-selftest-link-target-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(target) }()
	if err := writeSelfTestFiles(target, map[string]string{"sentinel": "keep"}); err != nil {
		return err
	}
	base, err := os.MkdirTemp("", "nib-selftest-link-tree-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(base) }()
	tmpDir := filepath.Join(base, "repo")
	modules := filepath.Join(tmpDir, "web", "node_modules")
	if err := os.MkdirAll(modules, 0o755); err != nil {
		return err
	}
	mounted := filepath.Join(modules, "dep")
	if err := linkDirectory(target, mounted); err != nil {
		return err
	}
	workspace := newStandaloneWorkspace(base, tmpDir, false)
	workspace.nodeModulesMounted = true
	workspace.mountedLinks = []string{mounted}
	if err := workspace.cleanup(); err != nil {
		return err
	}
	if _, err := os.Stat(base); !os.IsNotExist(err) {
		return fmt.Errorf("temporary tree retained after successful detach: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "sentinel")); err != nil {
		return fmt.Errorf("mounted target damaged after detach: %w", err)
	}
	return nil
}

func selfTestCopyExcludesDependencies() error {
	if err := selfTestCopyCase(false); err != nil {
		return err
	}
	return selfTestCopyCase(true)
}

func selfTestCopyCase(linked bool) error {
	base, err := os.MkdirTemp("", "nib-selftest-copy-*")
	if err != nil {
		return err
	}
	var target string
	defer func() {
		if linked {
			_ = os.Remove(filepath.Join(base, "sofa", "nib", "web", "node_modules"))
		}
		_ = os.RemoveAll(base)
		if target != "" {
			_ = os.RemoveAll(target)
		}
	}()
	if linked {
		target, err = os.MkdirTemp("", "nib-selftest-nm-*")
		if err != nil {
			return err
		}
		if err := writeSelfTestFiles(target, map[string]string{
			"pkg/index.js":              "linked-package",
			".vite/vitest/results.json": "linked-sentinel",
		}); err != nil {
			return err
		}
	}
	repoRoot, err := makeFakeNibRepo(base, target)
	if err != nil {
		return err
	}
	tmpDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return err
	}
	if err := copyNibTree(repoRoot, tmpDir); err != nil {
		return err
	}
	for _, rel := range []string{"web/node_modules", "web/dist", ".git"} {
		if _, err := os.Lstat(filepath.Join(tmpDir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			return fmt.Errorf("copyNibTree copied excluded %s (lstat err=%v)", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "app.go")); err != nil {
		return fmt.Errorf("copyNibTree missing app.go: %w", err)
	}
	if !linked {
		return nil
	}
	before, err := snapshotFileContents(target)
	if err != nil {
		return err
	}
	workspace := newStandaloneWorkspace(base, tmpDir, false)
	recorder := &selfTestWebRecorder{}
	if err := verifyStandaloneWebWith(repoRoot, tmpDir, workspace, recorder.run); err != nil {
		return fmt.Errorf("linked dependency setup failed: %w", err)
	}
	if err := workspace.cleanup(); err != nil {
		return err
	}
	if err := verifyFileContents(target, before); err != nil {
		return fmt.Errorf("linked dependency target changed: %w", err)
	}
	return nil
}

func makeFakeNibRepo(base, linkTarget string) (string, error) {
	repoRoot := filepath.Join(base, "sofa")
	nibDir := filepath.Join(repoRoot, "nib")
	if err := writeSelfTestFiles(nibDir, map[string]string{
		"app.go":              "package app\n",
		"web/package.json":    "{}\n",
		"web/dist/index.html": "dist\n",
		".git/config":         "git\n",
	}); err != nil {
		return "", err
	}
	modules := filepath.Join(nibDir, "web", "node_modules")
	if linkTarget == "" {
		return repoRoot, writeSelfTestFiles(modules, map[string]string{"pkg/index.js": "real"})
	}
	if err := linkDirectory(linkTarget, modules); err != nil {
		return "", err
	}
	return repoRoot, nil
}

func selfTestWebStepSourceIntact() error {
	sourceBase, err := os.MkdirTemp("", "nib-selftest-web-source-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(sourceBase) }()
	workBase, err := os.MkdirTemp("", "nib-selftest-web-work-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(workBase) }()
	repoRoot := filepath.Join(sourceBase, "sofa")
	sourceModules := filepath.Join(repoRoot, "nib", "web", "node_modules")
	if err := writeSelfTestFiles(sourceModules, map[string]string{
		"pkg/index.js":              "package",
		".vite/vitest/results.json": "source-results",
		".vite-temp/config.mjs":     "source-temp",
		".vue-global-types/a.d.ts":  "source-vue-types",
		".cache/data.txt":           "source-cache",
	}); err != nil {
		return err
	}
	tmpDir := filepath.Join(workBase, "repo")
	if err := os.MkdirAll(filepath.Join(tmpDir, "web"), 0o755); err != nil {
		return err
	}
	before, err := snapshotFileContents(sourceModules)
	if err != nil {
		return err
	}
	recorder := &selfTestWebRecorder{}
	workspace := newStandaloneWorkspace(workBase, tmpDir, false)
	if err := verifyStandaloneWebWith(repoRoot, tmpDir, workspace, recorder.run); err != nil {
		return err
	}
	if err := selfTestAssertWebCalls(recorder.calls, filepath.Join(tmpDir, "web"), tmpDir); err != nil {
		return err
	}
	if len(recorder.cacheWrites) == 0 {
		return errors.New("web step did not exercise temporary cache writes")
	}
	prefix := filepath.Join(tmpDir, "web", "node_modules") + string(filepath.Separator)
	for _, path := range recorder.cacheWrites {
		if !strings.HasPrefix(path, prefix) {
			return fmt.Errorf("cache write escaped temporary node_modules: %s", path)
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil || string(raw) != "temp-cache" {
			return fmt.Errorf("temporary cache %s missing or wrong: %v %q", path, readErr, raw)
		}
	}
	if err := workspace.cleanup(); err != nil {
		return err
	}
	if _, err := os.Stat(workBase); !os.IsNotExist(err) {
		return fmt.Errorf("temporary web workspace retained: %v", err)
	}
	return verifyFileContents(sourceModules, before)
}

type webRunCall struct {
	dir  string
	name string
	args []string
}

type selfTestWebRecorder struct {
	calls       []webRunCall
	cacheWrites []string
}

func (r *selfTestWebRecorder) run(dir string, env []string, name string, args ...string) error {
	r.calls = append(r.calls, webRunCall{dir: dir, name: name, args: append([]string(nil), args...)})
	if name == "go" {
		return nil
	}
	for _, rel := range []string{".vite/vitest/results.json", ".vite-temp/config.mjs"} {
		path := filepath.Join(dir, "node_modules", filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte("temp-cache"), 0o644); err != nil {
			return err
		}
		r.cacheWrites = append(r.cacheWrites, path)
	}
	return nil
}

func selfTestAssertWebCalls(calls []webRunCall, webDir, tmpDir string) error {
	wantNPM := []string{"typecheck", "test"}
	npmIndex := 0
	goRunSeen, goTestSeen := false, false
	for _, call := range calls {
		if call.name == "go" {
			if hasArg(call.args, "run") && hasArg(call.args, "./scripts/build-webui.go") {
				if call.dir != tmpDir {
					return fmt.Errorf("build-webui ran in %s, want %s", call.dir, tmpDir)
				}
				goRunSeen = true
				continue
			}
			if hasArg(call.args, "test") && hasArg(call.args, "./webui/...") && hasArg(call.args, "./server/...") {
				if call.dir != tmpDir {
					return fmt.Errorf("webui/server tests ran in %s, want %s", call.dir, tmpDir)
				}
				goTestSeen = true
				continue
			}
			return fmt.Errorf("unexpected go command in web step: %v", call.args)
		}
		if npmIndex >= len(wantNPM) || !hasArg(call.args, wantNPM[npmIndex]) {
			return fmt.Errorf("unexpected npm command #%d: %s %v", npmIndex, call.name, call.args)
		}
		if call.dir != webDir {
			return fmt.Errorf("npm %s ran in %s, want %s", wantNPM[npmIndex], call.dir, webDir)
		}
		npmIndex++
	}
	if npmIndex != len(wantNPM) || !goRunSeen || !goTestSeen {
		return fmt.Errorf("web step calls incomplete: npm=%d build=%v tests=%v", npmIndex, goRunSeen, goTestSeen)
	}
	return nil
}

func selfTestNPMInvocation() error {
	if got := npmExecutableFor("windows"); got != "npm.cmd" {
		return fmt.Errorf("windows npm executable = %q, want npm.cmd", got)
	}
	if got := npmExecutableFor("linux"); got != "npm" {
		return fmt.Errorf("linux npm executable = %q, want npm", got)
	}
	wantInterpreter := os.Getenv("ComSpec")
	if wantInterpreter == "" {
		wantInterpreter = "cmd.exe"
	}
	name, args := npmInvocation("windows", "npm.cmd", "run", "typecheck")
	if name != wantInterpreter || !slices.Equal(args, []string{"/d", "/c", "npm.cmd", "run", "typecheck"}) {
		return fmt.Errorf("windows npm invocation = %q %v", name, args)
	}
	name, args = npmInvocation("linux", "npm", "ci")
	if name != "npm" || !slices.Equal(args, []string{"ci"}) {
		return fmt.Errorf("posix npm invocation = %q %v", name, args)
	}
	for _, commandArgs := range [][]string{{"ci"}, {"run", "typecheck"}, {"test"}} {
		if err := selfTestNPMCommand(commandArgs...); err != nil {
			return err
		}
	}
	return nil
}

func selfTestNPMCommand(args ...string) error {
	base, err := os.MkdirTemp("", "nib-selftest-npm-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(base) }()
	binDir := filepath.Join(base, "bin dir")
	workDir := filepath.Join(base, "work dir")
	logPath := filepath.Join(base, "npm log.txt")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return err
	}
	if err := writeSelfTestNPMFixture(binDir); err != nil {
		return err
	}
	path := binDir + string(os.PathListSeparator) + os.Getenv("PATH")
	env := withEnv(withEnv(os.Environ(), "PATH", path), "VERIFY_NPM_LOG", logPath)
	return withProcessEnv("PATH", path, func() error {
		if err := runNPM(workDir, env, runCommand, args...); err != nil {
			return fmt.Errorf("run npm %v: %w", args, err)
		}
		if err := selfTestCheckNPMLog(logPath, workDir, args); err != nil {
			return err
		}
		if err := runNPM(workDir, env, runCommand, "fail"); err == nil {
			return errors.New("npm nonzero exit was ignored")
		}
		return nil
	})
}

func writeSelfTestNPMFixture(binDir string) error {
	if runtime.GOOS == "windows" {
		script := "@echo off\r\n" +
			"echo CD=%CD%>>\"%VERIFY_NPM_LOG%\"\r\n" +
			"echo ARGS=%*>>\"%VERIFY_NPM_LOG%\"\r\n" +
			"if \"%1\"==\"fail\" exit /b 7\r\n" +
			"exit /b 0\r\n"
		return os.WriteFile(filepath.Join(binDir, "npm.cmd"), []byte(script), 0o644)
	}
	script := "#!/bin/sh\n" +
		"printf 'CD=%s\\n' \"$PWD\" >> \"$VERIFY_NPM_LOG\"\n" +
		"printf 'ARGS=%s\\n' \"$*\" >> \"$VERIFY_NPM_LOG\"\n" +
		"if [ \"$1\" = fail ]; then exit 7; fi\n" +
		"exit 0\n"
	return os.WriteFile(filepath.Join(binDir, "npm"), []byte(script), 0o755)
}

func selfTestCheckNPMLog(logPath, workDir string, args []string) error {
	raw, err := os.ReadFile(logPath)
	if err != nil {
		return err
	}
	text := string(raw)
	wantCD := "CD=" + workDir
	wantArgs := "ARGS=" + strings.Join(args, " ")
	if runtime.GOOS == "windows" {
		text = strings.ToLower(text)
		wantCD = strings.ToLower(wantCD)
		wantArgs = strings.ToLower(wantArgs)
	}
	if !strings.Contains(text, wantCD) || !strings.Contains(text, wantArgs) {
		return fmt.Errorf("npm log = %q, want %q and %q", text, wantCD, wantArgs)
	}
	return nil
}

func selfTestMonorepoOnlyClassification() error {
	want := map[string][]string{
		standaloneModule + "/actor/registry": {"TestClaimProjection_RequiredGrantMappingCompileChecked"},
		standaloneModule + "/harness/verify": {"TestAllPluginsVerify"},
		standaloneModule + "/server":         {"TestNibServerCLIRejectsLegacyBlobPrefixFlags"},
		standaloneModule + "/specgen": {
			"TestGenerateGo_MemorySingleFlightWakeBehavior",
			"TestGenerateGo_MemoryCrossActionEmptyRequestWake",
			"TestGenerateGo_MemoryCrossActionEmptyPointerRequestWake",
			"TestGenerateGo_MemoryMapDeleteInRange",
			"TestGenerateGo_MemoryMapReset",
			"TestGenerateGo_ImplicitQueryReadsCommittedControl",
			"TestGenerateGo_DomainCloneErrorFailsClosed",
			"TestGenerateGo_ReadOnlyQueryResponseDetached",
			"TestGenerateGo_MemoryWakeAliasAndInvalidTarget",
			"TestGenerateGo_MemoryWakeReasonLocalCompiles",
			"TestGenerateTLA_TypedEffectProjectionBindsDistinctOutputs",
			"TestParser_RuntimeDirective",
			"TestGenerateTLA_SingleFlightPinArgumentLimitCovers64And65Boundary",
		},
	}
	if len(monorepoOnlyTests) != len(want) {
		return fmt.Errorf("monorepo-only package count = %d, want %d", len(monorepoOnlyTests), len(want))
	}
	for pkg, names := range want {
		if !slices.Equal(monorepoOnlyTests[pkg], names) {
			return fmt.Errorf("monorepo-only %s = %v, want %v", pkg, monorepoOnlyTests[pkg], names)
		}
	}
	serverSkip := regexp.MustCompile(standaloneSkipPattern(standaloneModule + "/server"))
	if !serverSkip.MatchString("TestNibServerCLIRejectsLegacyBlobPrefixFlags") {
		return errors.New("server skip pattern does not match the named monorepo-only test")
	}
	if serverSkip.MatchString("TestNewImplicitParentDependency") {
		return errors.New("a new implicit parent dependency would be silently skipped")
	}
	if got := standaloneSkipPattern(standaloneModule + "/other"); got != "" {
		return fmt.Errorf("unclassified package skip pattern = %q, want empty", got)
	}
	webArgs := standaloneWebTestArgs()
	if !hasArg(webArgs, "./webui/...") || !hasArg(webArgs, "./server/...") ||
		!hasArg(webArgs, standaloneSkipPattern(standaloneModule+"/server")) {
		return fmt.Errorf("web test args = %v, want webui/server patterns and exact server skip", webArgs)
	}
	plan := planStandalonePackages([]string{
		standaloneModule + "/actor/registry",
		standaloneModule + "/actor/relay",
		standaloneModule + "/other",
	})
	if !slices.Equal(plan.bulk, []string{standaloneModule + "/other"}) ||
		!slices.Equal(plan.skippedPackages, []string{standaloneModule + "/actor/registry"}) ||
		plan.relay != relayPackagePath {
		return fmt.Errorf("standalone package plan = %+v", plan)
	}
	return selfTestMonorepoOnlyExecution()
}

func selfTestMonorepoOnlyExecution() error {
	root := filepath.Join(os.TempDir(), "nib-monorepo-only-self-test")
	var calls []webRunCall
	run := func(dir string, env []string, name string, args ...string) error {
		calls = append(calls, webRunCall{dir: dir, name: name, args: append([]string(nil), args...)})
		return nil
	}
	if err := runMonorepoOnlyChecksWith(root, offlineEnv(), run); err != nil {
		return err
	}
	if len(calls) != len(monorepoOnlyTests) {
		return fmt.Errorf("monorepo-only commands = %d, want %d", len(calls), len(monorepoOnlyTests))
	}
	for _, call := range calls {
		if call.dir != root || call.name != "go" {
			return fmt.Errorf("monorepo-only command = %s in %s, want go in %s", call.name, call.dir, root)
		}
		if !hasArg(call.args, "-run") || !hasArgPrefix(call.args, "./nib/") {
			return fmt.Errorf("monorepo-only args = %v, want -run and ./nib/...", call.args)
		}
	}
	return nil
}

func selfTestStandaloneParentIsolation() error {
	base, err := os.MkdirTemp("", "nib-selftest-isolation-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(base) }()
	cleanRepo := filepath.Join(base, "clean-sofa")
	cleanTmp := filepath.Join(base, "clean-tmp", "repo")
	if err := writeSelfTestModule(cleanTmp, standaloneModule); err != nil {
		return err
	}
	if err := verifyStandaloneIsolation(cleanRepo, cleanTmp); err != nil {
		return fmt.Errorf("clean standalone tree rejected: %w", err)
	}
	insideTmp := filepath.Join(cleanRepo, "nested", "repo")
	if err := writeSelfTestModule(insideTmp, standaloneModule); err != nil {
		return err
	}
	if err := verifyStandaloneIsolation(cleanRepo, insideTmp); err == nil || !strings.Contains(err.Error(), "outside sofa repository") {
		return fmt.Errorf("inside-checkout temp module error = %v", err)
	}
	for _, tc := range []struct{ name, marker string }{
		{"sofa go.mod", "gomod"},
		{"plugins tree", "plugins"},
		{"cmd/nib tree", "cmd"},
	} {
		if err := selfTestRejectParentMarker(base, tc.name, tc.marker); err != nil {
			return err
		}
	}
	badTmp := filepath.Join(base, "bad-module", "repo")
	if err := writeSelfTestModule(badTmp, monorepoModule); err != nil {
		return err
	}
	if err := verifyStandaloneIsolation(filepath.Join(base, "unrelated"), badTmp); err == nil {
		return errors.New("standalone go.mod declaring sofa module was accepted")
	}
	return nil
}

func selfTestRejectParentMarker(base, name, marker string) error {
	parent := filepath.Join(base, "hostile-"+strings.ReplaceAll(name, " ", "-"))
	tmpDir := filepath.Join(parent, "child", "repo")
	if err := writeSelfTestModule(tmpDir, standaloneModule); err != nil {
		return err
	}
	switch marker {
	case "gomod":
		if err := os.WriteFile(filepath.Join(parent, "go.mod"), []byte("module github.com/lonegunmanb/sofa\n"), 0o644); err != nil {
			return err
		}
	case "plugins":
		if err := writeSelfTestFiles(filepath.Join(parent, "plugins", "sofa-harness-codex"), map[string]string{"go.mod": "module example.com/plugin\n"}); err != nil {
			return err
		}
	case "cmd":
		if err := writeSelfTestFiles(filepath.Join(parent, "cmd", "nib"), map[string]string{"main.go": "package main\n"}); err != nil {
			return err
		}
	}
	if err := verifyStandaloneIsolation(filepath.Join(base, "elsewhere"), tmpDir); err == nil {
		return fmt.Errorf("%s parent marker was accepted", name)
	}
	return nil
}

func selfTestOfflineEnvGOWORK() error {
	base, err := os.MkdirTemp("", "nib-selftest-gowork-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(base) }()
	if err := writeSelfTestModule(filepath.Join(base, "other"), "example.com/other"); err != nil {
		return err
	}
	workFile := filepath.Join(base, "go.work")
	if err := os.WriteFile(workFile, []byte("go 1.27\n\nuse ./other\n"), 0o644); err != nil {
		return err
	}
	fixture := filepath.Join(base, "extracted")
	if err := writeSelfTestModule(fixture, standaloneModule); err != nil {
		return err
	}
	ambient := withEnv(os.Environ(), "GOWORK", workFile)
	if ambientOut, ambientErr := runGoListModule(fixture, ambient); ambientErr == nil && strings.TrimSpace(ambientOut) == standaloneModule {
		return errors.New("ambient go.work resolved the standalone module instead of the active workspace")
	}
	return withProcessEnv("GOWORK", workFile, func() error {
		env := offlineEnv()
		for _, want := range []string{"GOWORK=off", "GOPROXY=off", "GOTOOLCHAIN=local"} {
			if !hasEnvEntry(env, want) {
				return fmt.Errorf("offline env missing %s", want)
			}
		}
		out, listErr := runGoListModule(fixture, env)
		if listErr != nil {
			return listErr
		}
		if got := strings.TrimSpace(out); got != standaloneModule {
			return fmt.Errorf("go list -m = %q, want %s", got, standaloneModule)
		}
		return nil
	})
}

func writeSelfTestFiles(root string, files map[string]string) error {
	paths := make([]string, 0, len(files))
	for rel := range files {
		paths = append(paths, rel)
	}
	sort.Strings(paths)
	for _, rel := range paths {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(files[rel]), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func snapshotFileContents(root string) (map[string]string, error) {
	files := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = string(raw)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("snapshot contents %s: %w", root, err)
	}
	return files, nil
}

func verifyFileContents(root string, want map[string]string) error {
	got, err := snapshotFileContents(root)
	if err != nil {
		return err
	}
	if len(got) != len(want) {
		return fmt.Errorf("file count in %s = %d, want %d", root, len(got), len(want))
	}
	for path, content := range want {
		if got[path] != content {
			return fmt.Errorf("%s:%s content changed", root, path)
		}
	}
	return nil
}

func writeSelfTestModule(dir, modulePath string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+modulePath+"\n\ngo 1.27\n"), 0o644)
}

func runGoListModule(dir string, env []string) (string, error) {
	cmd := newExecCommand("go", "list", "-m")
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("go list -m in %s: %w: %s", dir, err, out)
	}
	return string(out), nil
}

func withProcessEnv(key, value string, fn func() error) error {
	old, had := os.LookupEnv(key)
	if err := os.Setenv(key, value); err != nil {
		return err
	}
	defer func() {
		if had {
			_ = os.Setenv(key, old)
		} else {
			_ = os.Unsetenv(key)
		}
	}()
	return fn()
}

func hasArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func hasArgPrefix(args []string, prefix string) bool {
	for _, arg := range args {
		if strings.HasPrefix(arg, prefix) {
			return true
		}
	}
	return false
}

func hasEnvEntry(env []string, want string) bool {
	for _, entry := range env {
		if entry == want {
			return true
		}
	}
	return false
}
