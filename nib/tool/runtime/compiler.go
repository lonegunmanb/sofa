package runtime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/tool/gotool"
)

const containerToolsDir = "/.nib/tools"

// CompiledTool describes a host-compiled and cached static binary for a go_tool.
type CompiledTool struct {
	ToolID        string
	CacheKey      string
	BinaryPath    string
	ContainerPath string
	TargetOS      string
	TargetArch    string
}

// BuildFunc runs a Go toolchain command (such as `go get` or `go build`) inside dir.
type BuildFunc func(ctx context.Context, dir string, env []string, args ...string) error

// CompilerOptions configures Go tool wrapper compilation and caching.
type CompilerOptions struct {
	CacheDir   string
	TargetOS   string
	TargetArch string
	GoVersion  string
	BuildFunc  BuildFunc
}

// Compiler generates standalone Go wrappers and compiles cached static go_tool binaries.
type Compiler struct {
	cacheDir   string
	targetOS   string
	targetArch string
	goVersion  string
	buildFn    BuildFunc

	mu       sync.Mutex
	keyLocks map[string]*sync.Mutex
}

// NewCompiler constructs a Compiler with defaults for host OS/arch and Go version.
func NewCompiler(opts CompilerOptions) *Compiler {
	cacheDir := strings.TrimSpace(opts.CacheDir)
	if cacheDir == "" {
		cacheDir = defaultCompilerCacheDir()
	}
	targetOS := strings.TrimSpace(opts.TargetOS)
	if targetOS == "" {
		targetOS = goruntime.GOOS
	}
	targetArch := strings.TrimSpace(opts.TargetArch)
	if targetArch == "" {
		targetArch = goruntime.GOARCH
	}
	goVersion := normalizeGoVersion(opts.GoVersion)
	buildFn := opts.BuildFunc
	if buildFn == nil {
		buildFn = defaultGoBuildFunc
	}
	return &Compiler{
		cacheDir:   cacheDir,
		targetOS:   targetOS,
		targetArch: targetArch,
		goVersion:  goVersion,
		buildFn:    buildFn,
		keyLocks:   make(map[string]*sync.Mutex),
	}
}

const (
	compilerCacheRootMode   os.FileMode = 0o700
	compilerCacheKeyDirMode os.FileMode = 0o750
)

func defaultCompilerCacheDir() string {
	candidates := defaultCompilerCacheCandidates()
	last := candidates[len(candidates)-1]
	for _, candidate := range candidates {
		if strings.TrimSpace(candidate) == "" {
			continue
		}
		last = candidate
		root, _, err := openTrustedCacheRoot(candidate, compilerCacheRootMode)
		if err == nil {
			_ = root.Close()
			return candidate
		}
	}
	return last
}

func defaultCompilerCacheCandidates() []string {
	var candidates []string
	if base, err := os.UserCacheDir(); err == nil && strings.TrimSpace(base) != "" {
		candidates = append(candidates, filepath.Join(base, "nib", "tool-cache"))
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		candidates = append(candidates, filepath.Join(home, ".cache", "nib", "tool-cache"))
	}
	if accountID := os.Geteuid(); accountID >= 0 {
		candidates = append(candidates, tempCompilerCacheDir(accountID))
		candidates = append(candidates, tempCompilerCacheDirWithSuffix(accountID))
	} else {
		candidates = append(candidates,
			filepath.Join(os.TempDir(), fmt.Sprintf("nib-tool-cache-unknown-%d", os.Getpid())),
		)
	}
	return slices.Compact(candidates)
}

func tempCompilerCacheDir(accountID int) string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("nib-tool-cache-%d", accountID))
}

func tempCompilerCacheDirWithSuffix(accountID int) string {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return filepath.Join(os.TempDir(), fmt.Sprintf("nib-tool-cache-%d-%d", accountID, os.Getpid()))
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("nib-tool-cache-%d-%s", accountID, hex.EncodeToString(suffix[:])))
}

func normalizeGoVersion(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		v = goruntime.Version()
	}
	v = strings.TrimPrefix(v, "go")
	if v == "" {
		return "1.24"
	}
	return v
}

func defaultGoBuildFunc(ctx context.Context, dir string, env []string, args ...string) error {
	cmd := exec.CommandContext(ctx, "go", args...) //nolint:gosec // G204: launches the operator-path-selected Go toolchain with compiler-generated arguments
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("go %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// legacyGoToolImports lists the aliases the historical wrapper injected. Existing stored inline
// tools may still reference them without declaring an import, so each alias is re-injected only
// when the user source actually uses it.
var legacyGoToolImports = []struct {
	alias string
	path  string
}{
	{"_sofabytes", "bytes"},        // compat: legacy injected Go tool import alias
	{"_sofacontext", "context"},    // compat: legacy injected Go tool import alias
	{"_sofajson", "encoding/json"}, // compat: legacy injected Go tool import alias
	{"_sofafmt", "fmt"},            // compat: legacy injected Go tool import alias
	{"_sofaio", "io"},              // compat: legacy injected Go tool import alias
	{"_sofaos", "os"},              // compat: legacy injected Go tool import alias
	{"_sofapath", "path/filepath"}, // compat: legacy injected Go tool import alias
	{"_sofasignal", "os/signal"},   // compat: legacy injected Go tool import alias
	{"_sofastrings", "strings"},    // compat: legacy injected Go tool import alias
	{"_sofasyscall", "syscall"},    // compat: legacy injected Go tool import alias
}

// GenerateGoToolWrapper wraps an inline go_tool source snippet into a standalone package main program.
func GenerateGoToolWrapper(source string) string {
	var b strings.Builder
	b.WriteString(`package main

import (
	_nibbytes "bytes"
	_nibcontext "context"
	_nibjson "encoding/json"
	_nibfmt "fmt"
	_nibio "io"
	_nibos "os"
	_nibpath "path/filepath"
	_nibsignal "os/signal"
	_nibstrings "strings"
	_nibsyscall "syscall"
`)
	writeLegacyGoToolImports(&b, source)
	b.WriteString(")\n\n")
	b.WriteString(source)
	if !strings.HasSuffix(source, "\n") {
		b.WriteByte('\n')
	}
	appendGoToolWrapperEpilogue(&b)
	return b.String()
}

// writeLegacyGoToolImports re-injects the historical _sofa* aliases referenced by source without
// an explicit import declaration, preserving compatibility with previously stored inline tools.
func writeLegacyGoToolImports(b *strings.Builder, source string) {
	used := goSourceIdentifiers(source)
	declared := goSourceImportAliases(source)
	for _, imp := range legacyGoToolImports {
		if !used[imp.alias] || declared[imp.alias] {
			continue
		}
		b.WriteString("\t" + imp.alias + " \"" + imp.path + "\"\n")
	}
}

func goSourceIdentifiers(source string) map[string]bool {
	identifiers := make(map[string]bool)
	fset := token.NewFileSet()
	file := fset.AddFile("tool-source.go", fset.Base(), len(source))
	var s scanner.Scanner
	s.Init(file, []byte(source), nil, 0)
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			return identifiers
		}
		if tok == token.IDENT {
			identifiers[lit] = true
		}
	}
}

func goSourceImportAliases(source string) map[string]bool {
	aliases := make(map[string]bool)
	file, err := parser.ParseFile(token.NewFileSet(), "tool-source.go", "package main\n"+source, parser.ImportsOnly)
	if err != nil {
		return aliases
	}
	for _, imp := range file.Imports {
		if imp.Name != nil && imp.Name.Name != "" {
			aliases[imp.Name.Name] = true
		}
	}
	return aliases
}

func appendGoToolWrapperEpilogue(b *strings.Builder) {
	b.WriteString(`
type Issue struct {
	ID         string ` + "`json:\"id,omitempty\"`" + `
	Code       string ` + "`json:\"code\"`" + `
	Message    string ` + "`json:\"message\"`" + `
	Path       string ` + "`json:\"path,omitempty\"`" + `
	RepairHint string ` + "`json:\"repair_hint,omitempty\"`" + `
}

type ToolResponse[T any] struct {
	Accepted bool    ` + "`json:\"accepted\"`" + `
	Output   *T      ` + "`json:\"output,omitempty\"`" + `
	Issues   []Issue ` + "`json:\"issues,omitempty\"`" + `
}
`)
	appendGoToolWrapperMain(b)
	appendGoToolWrapperOutOfBandResult(b)
}

func appendGoToolWrapperMain(b *strings.Builder) {
	// compat: legacy tool result environment variable fallback
	b.WriteString(`
func main() {
	dec := _nibjson.NewDecoder(_nibos.Stdin)
	var raw _nibjson.RawMessage
	if err := dec.Decode(&raw); err != nil {
		_nibfmt.Fprintf(_nibos.Stderr, "invalid JSON input: %v\n", err)
		_nibos.Exit(1)
	}
	var extra any
	if err := dec.Decode(&extra); err != _nibio.EOF {
		_nibfmt.Fprintln(_nibos.Stderr, "unexpected trailing tokens after JSON input")
		_nibos.Exit(1)
	}
	trimmed := _nibbytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		_nibfmt.Fprintln(_nibos.Stderr, "stdin must contain a single JSON object")
		_nibos.Exit(1)
	}

	var input Input
	objDec := _nibjson.NewDecoder(_nibbytes.NewReader(trimmed))
	objDec.DisallowUnknownFields()
	if err := objDec.Decode(&input); err != nil {
		_nibfmt.Fprintf(_nibos.Stderr, "invalid input object: %v\n", err)
		_nibos.Exit(1)
	}

	ctx, stop := _nibsignal.NotifyContext(_nibcontext.Background(), _nibos.Interrupt, _nibsyscall.SIGTERM)
	defer stop()

	resp, err := Invoke(ctx, input)
	if err != nil {
		_nibfmt.Fprintf(_nibos.Stderr, "invoke error: %v\n", err)
		_nibos.Exit(1)
	}

	if resp.Accepted {
		if len(resp.Issues) != 0 {
			_nibfmt.Fprintln(_nibos.Stderr, "protocol error: accepted response must not contain issues")
			_nibos.Exit(1)
		}
		if resp.Output == nil {
			_nibfmt.Fprintln(_nibos.Stderr, "protocol error: accepted response must include non-nil output")
			_nibos.Exit(1)
		}
	} else {
		if resp.Output != nil {
			_nibfmt.Fprintln(_nibos.Stderr, "protocol error: rejected response must not contain output")
			_nibos.Exit(1)
		}
		if len(resp.Issues) == 0 {
			_nibfmt.Fprintln(_nibos.Stderr, "protocol error: rejected response must contain at least one issue")
			_nibos.Exit(1)
		}
		for _, issue := range resp.Issues {
			if _nibstrings.TrimSpace(issue.Code) == "" || _nibstrings.TrimSpace(issue.Message) == "" {
				_nibfmt.Fprintln(_nibos.Stderr, "protocol error: rejected issue code and message must be non-empty")
				_nibos.Exit(1)
			}
		}
	}

	resultPath := _nibstrings.TrimSpace(_nibos.Getenv("NIB_TOOL_RESULT_PATH"))
	if resultPath == "" {
		resultPath = _nibstrings.TrimSpace(_nibos.Getenv("SOFA_TOOL_RESULT_PATH"))
	}
	if resultPath != "" {
		writeOutOfBandResult(resultPath, resp)
		return
	}
	if err := _nibjson.NewEncoder(_nibos.Stdout).Encode(resp); err != nil {
		_nibfmt.Fprintf(_nibos.Stderr, "encode response: %v\n", err)
		_nibos.Exit(1)
	}
}
`)
}

func appendGoToolWrapperOutOfBandResult(b *strings.Builder) {
	b.WriteString(`
// writeOutOfBandResult publishes the response atomically inside the per-call directory: the
// payload never appears in stdout, and a same-directory rename guarantees the reader can never
// observe a partially written file.
func writeOutOfBandResult(resultPath string, resp any) {
	tmp, err := _nibos.CreateTemp(_nibpath.Dir(resultPath), "nib-result-*.json")
	if err != nil {
		_nibfmt.Fprintf(_nibos.Stderr, "create out-of-band result: %v\n", err)
		_nibos.Exit(1)
	}
	if err := _nibos.Chmod(tmp.Name(), 0o644); err != nil {
		_ = tmp.Close()
		_ = _nibos.Remove(tmp.Name())
		_nibfmt.Fprintf(_nibos.Stderr, "chmod out-of-band result: %v\n", err)
		_nibos.Exit(1)
	}
	if err := _nibjson.NewEncoder(tmp).Encode(resp); err != nil {
		_ = tmp.Close()
		_ = _nibos.Remove(tmp.Name())
		_nibfmt.Fprintf(_nibos.Stderr, "encode out-of-band result: %v\n", err)
		_nibos.Exit(1)
	}
	if err := tmp.Close(); err != nil {
		_ = _nibos.Remove(tmp.Name())
		_nibfmt.Fprintf(_nibos.Stderr, "close out-of-band result: %v\n", err)
		_nibos.Exit(1)
	}
	if err := _nibos.Rename(tmp.Name(), resultPath); err != nil {
		_ = _nibos.Remove(tmp.Name())
		_nibfmt.Fprintf(_nibos.Stderr, "publish out-of-band result: %v\n", err)
		_nibos.Exit(1)
	}
}
`)
}

// Compile compiles and caches a static executable for a go_tool specification.
func (c *Compiler) Compile(ctx context.Context, spec ToolSpecDTO) (CompiledTool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return CompiledTool{}, err
	}
	sortedDeps, err := validateGoToolCompileSpec(spec)
	if err != nil {
		return CompiledTool{}, err
	}
	if err := c.ensureCacheRoot(); err != nil {
		return CompiledTool{}, err
	}

	wrappedSource := GenerateGoToolWrapper(spec.Source)
	cacheKey := computeToolCacheKey(wrappedSource, sortedDeps, c.targetOS, c.targetArch, c.goVersion)

	keyMu := c.lockForKey(cacheKey)
	keyMu.Lock()
	defer keyMu.Unlock()

	binName := "tool" + executableSuffix(c.targetOS)
	keyDir := filepath.Join(c.cacheDir, cacheKey)
	finalBinPath := filepath.Join(keyDir, binName)
	containerPath := containerToolsDir + "/" + spec.ID + executableSuffix(c.targetOS)

	ready, err := cachedBinaryReady(c.cacheDir, cacheKey, binName)
	if err != nil {
		return CompiledTool{}, err
	}
	if ready {
		return c.compiledTool(spec, cacheKey, finalBinPath, containerPath), nil
	}
	if err := c.buildIntoCache(ctx, spec, cacheKey, wrappedSource, sortedDeps); err != nil {
		return CompiledTool{}, err
	}
	return c.compiledTool(spec, cacheKey, finalBinPath, containerPath), nil
}

func validateGoToolCompileSpec(spec ToolSpecDTO) ([]string, error) {
	if spec.Kind != "go" {
		return nil, fmt.Errorf("tool %q has kind %q, expected \"go\"", spec.ID, spec.Kind)
	}
	if strings.TrimSpace(spec.ID) == "" {
		return nil, errors.New("go_tool id is required")
	}
	if strings.TrimSpace(spec.Source) == "" {
		return nil, fmt.Errorf("go_tool %q source is required", spec.ID)
	}
	sortedDeps := slices.Clone(spec.Dependencies)
	slices.Sort(sortedDeps)
	for _, dep := range sortedDeps {
		if err := gotool.ValidateDependency(dep); err != nil {
			return nil, fmt.Errorf("go_tool %q dependency: %w", spec.ID, err)
		}
	}
	return sortedDeps, nil
}

func (c *Compiler) compiledTool(spec ToolSpecDTO, cacheKey, binaryPath, containerPath string) CompiledTool {
	return CompiledTool{
		ToolID:        spec.ID,
		CacheKey:      cacheKey,
		BinaryPath:    binaryPath,
		ContainerPath: containerPath,
		TargetOS:      c.targetOS,
		TargetArch:    c.targetArch,
	}
}

func (c *Compiler) ensureCacheRoot() error {
	root, _, err := openTrustedCacheRoot(c.cacheDir, compilerCacheRootMode)
	if err != nil {
		return err
	}
	return root.Close()
}

// openTrustedCacheRoot creates (if absent) and opens a pinned cache directory only after
// validating the entire resolved ancestor chain: every ancestor must be either owned and
// non-writable by other accounts, a protected administrator-owned directory, or a protected
// administrator-owned sticky directory (such as /tmp). The cache root itself must be owned and
// exclusively writable by the current account. The returned *os.Root pins the directory so later
// cache operations cannot be redirected by replacing a higher path component.
func openTrustedCacheRoot(path string, mode os.FileMode) (*os.Root, string, error) {
	if strings.TrimSpace(path) == "" {
		return nil, "", errors.New("compiler cache directory is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, "", fmt.Errorf("resolve cache directory %q: %w", path, err)
	}
	clean := filepath.Clean(abs)
	if err := createTrustedCacheDirIfMissing(clean, mode); err != nil {
		return nil, "", err
	}
	return openTrustedDedicatedDir(clean, "cache directory", "cache", mode)
}

func createTrustedCacheDirIfMissing(abs string, mode os.FileMode) error {
	info, err := os.Lstat(abs)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("cache path %q must not be a symlink", abs)
		}
		if !info.IsDir() {
			return fmt.Errorf("cache path %q is not a directory", abs)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect cache directory %q: %w", abs, err)
	}
	anchor := filepath.Dir(abs)
	for {
		parentInfo, parentErr := os.Stat(anchor)
		if parentErr == nil {
			if !parentInfo.IsDir() {
				return fmt.Errorf("cache parent %q is not a directory", anchor)
			}
			resolvedAnchor, resolveErr := filepath.EvalSymlinks(anchor)
			if resolveErr != nil {
				return fmt.Errorf("resolve cache parent directory %q: %w", anchor, resolveErr)
			}
			if err := validateTrustedAncestorDirectories(resolvedAnchor, "cache"); err != nil {
				return err
			}
			break
		}
		if !errors.Is(parentErr, os.ErrNotExist) {
			return fmt.Errorf("inspect cache parent directory %q: %w", anchor, parentErr)
		}
		next := filepath.Dir(anchor)
		if next == anchor {
			return fmt.Errorf("no existing ancestor for cache directory %q", abs)
		}
		anchor = next
	}
	if err := os.MkdirAll(abs, mode); err != nil {
		return fmt.Errorf("create cache directory %q: %w", abs, err)
	}
	_, leafInfo, err := resolveTrustedExistingPath(abs, "cache directory", "cache")
	if err != nil {
		return err
	}
	if !leafInfo.IsDir() {
		return fmt.Errorf("cache path %q is not a directory", abs)
	}
	if !pathOwnedAndControlled(abs, leafInfo) {
		return fmt.Errorf("cache directory %q is not owned and exclusively writable by the current account", abs)
	}
	if err := secureCachePath(abs, mode, true); err != nil {
		return fmt.Errorf("secure cache directory %q: %w", abs, err)
	}
	return nil
}

func resolveTrustedExistingPath(abs, leafLabel, parentLabel string) (string, os.FileInfo, error) {
	info, err := os.Lstat(abs)
	if err != nil {
		return "", nil, fmt.Errorf("inspect %s %q: %w", leafLabel, abs, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", nil, fmt.Errorf("%s %q must not be a symlink", leafLabel, abs)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", nil, fmt.Errorf("resolve %s %q: %w", leafLabel, abs, err)
	}
	resolvedInfo, err := os.Lstat(resolved)
	if err != nil {
		return "", nil, fmt.Errorf("inspect resolved %s %q: %w", leafLabel, resolved, err)
	}
	if resolvedInfo.Mode()&os.ModeSymlink != 0 {
		return "", nil, fmt.Errorf("%s %q must not be a symlink", leafLabel, abs)
	}
	if !os.SameFile(info, resolvedInfo) {
		return "", nil, fmt.Errorf("%s %q changed while validating", leafLabel, abs)
	}
	if err := validateTrustedAncestorDirectories(filepath.Dir(resolved), parentLabel); err != nil {
		return "", nil, err
	}
	return resolved, resolvedInfo, nil
}

func validateTrustedAncestorDirectories(dir, parentLabel string) error {
	chain := append(dirAncestors(dir), dir)
	seen := make(map[string]struct{}, len(chain))
	for _, ancestor := range chain {
		if _, ok := seen[ancestor]; ok {
			continue
		}
		seen[ancestor] = struct{}{}
		info, err := os.Lstat(ancestor)
		if err != nil {
			return fmt.Errorf("inspect %s parent directory %q: %w", parentLabel, ancestor, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s parent directory %q must not be a symlink", parentLabel, ancestor)
		}
		if !pathTrustedAncestor(ancestor, info) {
			return fmt.Errorf("%s parent directory %q is not trusted", parentLabel, ancestor)
		}
	}
	return nil
}

func dirAncestors(dir string) []string {
	clean := filepath.Clean(dir)
	var ancestors []string
	for {
		parent := filepath.Dir(clean)
		if parent == clean {
			return append(ancestors, parent)
		}
		ancestors = append(ancestors, parent)
		clean = parent
	}
}

func openTrustedDedicatedDir(abs, leafLabel, parentLabel string, mode os.FileMode) (*os.Root, string, error) {
	resolved, info, err := resolveTrustedExistingPath(abs, leafLabel, parentLabel)
	if err != nil {
		return nil, "", err
	}
	if !info.IsDir() {
		return nil, "", fmt.Errorf("%s %q is not a directory", leafLabel, abs)
	}
	if !pathOwnedAndControlled(resolved, info) {
		return nil, "", fmt.Errorf("%s %q is not owned and exclusively writable by the current account", leafLabel, abs)
	}
	root, err := os.OpenRoot(resolved)
	if err != nil {
		return nil, "", fmt.Errorf("open %s %q: %w", leafLabel, abs, err)
	}
	if err := verifyRootMatchesTrustedDir(root, resolved, info, leafLabel, parentLabel); err != nil {
		_ = root.Close()
		return nil, "", err
	}
	if mode != 0 {
		if err := secureCachePath(resolved, mode, true); err != nil {
			_ = root.Close()
			return nil, "", fmt.Errorf("secure %s %q: %w", leafLabel, abs, err)
		}
	}
	return root, resolved, nil
}

func verifyRootMatchesTrustedDir(root *os.Root, resolved string, expected os.FileInfo, leafLabel, parentLabel string) error {
	handle, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("open %s handle %q: %w", leafLabel, resolved, err)
	}
	defer func() { _ = handle.Close() }()
	info, err := handle.Stat()
	if err != nil {
		return fmt.Errorf("inspect %s handle %q: %w", leafLabel, resolved, err)
	}
	if !os.SameFile(expected, info) {
		return fmt.Errorf("%s %q changed while opening", leafLabel, resolved)
	}
	if !info.IsDir() || !pathOwnedAndControlledHandle(handle, info) {
		return fmt.Errorf("%s %q is not owned and exclusively writable by the current account", leafLabel, resolved)
	}
	if parentLabel != "" {
		if err := validateTrustedAncestorDirectories(filepath.Dir(resolved), parentLabel); err != nil {
			return err
		}
	}
	return nil
}

func openTrustedChildDir(
	parent *os.Root,
	parentResolved, name, leafLabel, parentLabel string,
	mode os.FileMode,
	create bool,
) (*os.Root, string, error) {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return nil, "", fmt.Errorf("invalid %s name %q", leafLabel, name)
	}
	info, err := parent.Lstat(name)
	if errors.Is(err, os.ErrNotExist) && create {
		if err := parent.Mkdir(name, mode); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, "", fmt.Errorf("create %s %q: %w", leafLabel, name, err)
		}
		info, err = parent.Lstat(name)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", os.ErrNotExist
	}
	if err != nil {
		return nil, "", fmt.Errorf("inspect %s %q: %w", leafLabel, name, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, "", fmt.Errorf("%s %q must not be a symlink", leafLabel, name)
	}
	if !info.IsDir() {
		return nil, "", fmt.Errorf("%s %q is not a directory", leafLabel, name)
	}
	childResolved := filepath.Join(parentResolved, name)
	if !pathOwnedAndControlled(childResolved, info) {
		return nil, "", fmt.Errorf("%s %q is not owned and exclusively writable by the current account", leafLabel, name)
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, "", fmt.Errorf("open %s %q: %w", leafLabel, name, err)
	}
	if err := verifyRootMatchesTrustedDir(child, childResolved, info, leafLabel, parentLabel); err != nil {
		_ = child.Close()
		return nil, "", err
	}
	if mode != 0 {
		if err := secureCachePath(childResolved, mode, true); err != nil {
			_ = child.Close()
			return nil, "", fmt.Errorf("secure %s %q: %w", leafLabel, name, err)
		}
	}
	return child, childResolved, nil
}

func openTrustedRegularFileInDir(root *os.Root, dirResolved, name, label string) (*os.File, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, fmt.Errorf("inspect %s %q: %w", label, name, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s %q must not be a symlink", label, name)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s %q is not a regular file", label, name)
	}
	path := filepath.Join(dirResolved, name)
	if !pathOwnedAndControlled(path, info) {
		return nil, fmt.Errorf("%s %q is not owned and exclusively writable by the current account", label, path)
	}
	file, err := openRegularNoFollow(root, name)
	if err != nil {
		return nil, err
	}
	handleInfo, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("inspect %s handle %q: %w", label, path, err)
	}
	if !os.SameFile(info, handleInfo) {
		_ = file.Close()
		return nil, fmt.Errorf("%s %q changed while opening", label, path)
	}
	if !handleInfo.Mode().IsRegular() || !pathOwnedAndControlledHandle(file, handleInfo) {
		_ = file.Close()
		return nil, fmt.Errorf("%s %q is not owned and exclusively writable by the current account", label, path)
	}
	return file, nil
}

func openTrustedSourceFile(path string) (*os.File, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve source file %q: %w", path, err)
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return nil, fmt.Errorf("inspect source file %q: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("source file %q must not be a symlink", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("source file %q is not a regular file", path)
	}
	parentResolved, parentInfo, err := resolveTrustedExistingPath(filepath.Dir(abs), "source directory", "source")
	if err != nil {
		return nil, err
	}
	if !pathOwnedAndControlled(parentResolved, parentInfo) {
		return nil, fmt.Errorf("source directory %q is not owned and exclusively writable by the current account", filepath.Dir(abs))
	}
	parentRoot, err := os.OpenRoot(parentResolved)
	if err != nil {
		return nil, fmt.Errorf("open source directory %q: %w", parentResolved, err)
	}
	defer func() { _ = parentRoot.Close() }()
	if err := verifyRootMatchesTrustedDir(parentRoot, parentResolved, parentInfo, "source directory", "source"); err != nil {
		return nil, err
	}
	file, err := openTrustedRegularFileInDir(parentRoot, parentResolved, filepath.Base(abs), "source file")
	if err != nil {
		return nil, err
	}
	return file, nil
}

func (c *Compiler) buildIntoCache(
	ctx context.Context,
	spec ToolSpecDTO,
	cacheKey string,
	wrappedSource string,
	sortedDeps []string,
) error {
	root, cacheResolved, err := openTrustedCacheRoot(c.cacheDir, compilerCacheRootMode)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	stagingName, err := mkdirTempInRoot(root, ".build-"+cacheKey[:12]+"-", compilerCacheRootMode)
	if err != nil {
		return fmt.Errorf("create staging dir: %w", err)
	}
	defer func() { _ = root.RemoveAll(stagingName) }()
	stagingRoot, stagingDir, err := openTrustedChildDir(root, cacheResolved, stagingName, "staging directory", "cache", compilerCacheRootMode, false)
	if err != nil {
		return fmt.Errorf("open staging dir: %w", err)
	}
	defer func() { _ = stagingRoot.Close() }()

	goMod := fmt.Sprintf("module nib.inline.tool\n\ngo %s\n", c.goVersion)
	if err := writeTrustedFileInDir(stagingRoot, stagingDir, "go.mod", []byte(goMod), 0o600); err != nil {
		return fmt.Errorf("write go.mod: %w", err)
	}
	if err := writeTrustedFileInDir(stagingRoot, stagingDir, "main.go", []byte(wrappedSource), 0o600); err != nil {
		return fmt.Errorf("write main.go: %w", err)
	}

	env := buildGoEnv(c.targetOS, c.targetArch)
	if len(sortedDeps) > 0 {
		getArgs := append([]string{"get"}, sortedDeps...)
		if err := c.buildFn(ctx, stagingDir, env, getArgs...); err != nil {
			return fmt.Errorf("go get dependencies for %q: %w", spec.ID, err)
		}
	}

	binName := "tool" + executableSuffix(c.targetOS)
	tmpBinPath := filepath.Join(stagingDir, binName)
	if err := c.buildFn(ctx, stagingDir, env, "build", "-trimpath", "-o", tmpBinPath, "main.go"); err != nil {
		return fmt.Errorf("compile go_tool %q: %w", spec.ID, err)
	}
	srcFile, err := openTrustedRegularFileInDir(stagingRoot, stagingDir, binName, "compiled binary")
	if err != nil {
		return fmt.Errorf("validate compiled binary %q: %w", tmpBinPath, err)
	}
	defer func() { _ = srcFile.Close() }()
	info, err := srcFile.Stat()
	if err != nil {
		return fmt.Errorf("inspect compiled binary %q: %w", tmpBinPath, err)
	}
	if info.Size() == 0 {
		return fmt.Errorf("compiled binary %q is empty", tmpBinPath)
	}

	keyRoot, keyResolved, err := openTrustedChildDir(root, cacheResolved, cacheKey, "cache directory", "cache", compilerCacheKeyDirMode, true)
	if err != nil {
		return err
	}
	defer func() { _ = keyRoot.Close() }()
	if err := installFileFromHandle(srcFile, keyRoot, keyResolved, binName, 0o755, true); err != nil {
		return fmt.Errorf("cache compiled binary %q: %w", filepath.Join(keyResolved, binName), err)
	}
	return nil
}

func writeTrustedFileInDir(root *os.Root, dirResolved, name string, data []byte, mode os.FileMode) error {
	if err := root.WriteFile(name, data, mode); err != nil {
		return err
	}
	path := filepath.Join(dirResolved, name)
	if err := secureCachePath(path, mode, false); err != nil {
		return err
	}
	file, err := openTrustedRegularFileInDir(root, dirResolved, name, "staging file")
	if err != nil {
		return err
	}
	return file.Close()
}

func randomCacheName(prefix string) (string, error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(suffix[:]), nil
}

func mkdirTempInRoot(root *os.Root, prefix string, mode os.FileMode) (string, error) {
	for range 16 {
		name, err := randomCacheName(prefix)
		if err != nil {
			return "", err
		}
		if err := root.Mkdir(name, mode); err == nil {
			return name, nil
		} else if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", errors.New("could not allocate unique temporary directory")
}

func createTempFileInRoot(root *os.Root, prefix string, mode os.FileMode) (string, *os.File, error) {
	for range 16 {
		name, err := randomCacheName(prefix)
		if err != nil {
			return "", nil, err
		}
		file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err == nil {
			return name, file, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", nil, err
		}
	}
	return "", nil, errors.New("could not allocate unique temporary file")
}

func installFileFromHandle(src *os.File, dstRoot *os.Root, dstDirResolved, dstName string, mode os.FileMode, secureCacheEntry bool) error {
	tmpName, tmpFile, err := createTempFileInRoot(dstRoot, ".tmp-", 0o600)
	if err != nil {
		return err
	}
	tmpPath := filepath.Join(dstDirResolved, tmpName)
	_, copyErr := io.Copy(tmpFile, src)
	chmodErr := tmpFile.Chmod(mode) // G302: executable tool and cached binaries require execute bits for sandbox users
	closeErr := tmpFile.Close()
	if err := errors.Join(copyErr, chmodErr, closeErr); err != nil {
		_ = dstRoot.Remove(tmpName)
		return err
	}
	if secureCacheEntry {
		if err := secureCachePath(tmpPath, mode, true); err != nil {
			_ = dstRoot.Remove(tmpName)
			return err
		}
	}
	if err := dstRoot.Rename(tmpName, dstName); err != nil {
		_ = dstRoot.Remove(tmpName)
		return err
	}
	return nil
}

// executableSuffix reports the platform binary suffix: ".exe" for windows targets only.
func executableSuffix(targetOS string) string {
	if strings.EqualFold(strings.TrimSpace(targetOS), "windows") {
		return ".exe"
	}
	return ""
}

// StageToolsDir materializes compiled binaries at <destToolsDir>/<toolID>[.exe] with 0755 permissions
// so the directory can be mounted read-only at /.nib/tools inside the container (or used directly when the
// sandbox runtime is host).
func StageToolsDir(ctx context.Context, destToolsDir string, compiled []CompiledTool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(destToolsDir) == "" {
		return errors.New("destination tools directory is required")
	}
	if err := os.MkdirAll(destToolsDir, 0o755); err != nil { //nolint:gosec // G301: staged tools directory is mounted read-only for the non-root container user
		return fmt.Errorf("create tools staging dir %q: %w", destToolsDir, err)
	}

	destRoot, err := os.OpenRoot(destToolsDir)
	if err != nil {
		return fmt.Errorf("open tools staging dir %q: %w", destToolsDir, err)
	}
	defer func() { _ = destRoot.Close() }()
	var destResolved string
	for _, ct := range compiled {
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.TrimSpace(ct.ToolID) == "" || strings.ContainsAny(ct.ToolID, `/\`) || ct.ToolID == "." || ct.ToolID == ".." {
			return fmt.Errorf("invalid compiled tool id %q", ct.ToolID)
		}
		src, err := openTrustedSourceFile(ct.BinaryPath)
		if err != nil {
			return fmt.Errorf("stage tool %q: %w", ct.ToolID, err)
		}
		info, statErr := src.Stat()
		if statErr != nil {
			_ = src.Close()
			return fmt.Errorf("stage tool %q: inspect source: %w", ct.ToolID, statErr)
		}
		if info.Size() == 0 {
			_ = src.Close()
			return fmt.Errorf("stage tool %q: source binary %q is empty", ct.ToolID, ct.BinaryPath)
		}
		if destResolved == "" {
			destResolved, err = filepath.EvalSymlinks(destToolsDir)
			if err != nil {
				_ = src.Close()
				return fmt.Errorf("resolve tools staging dir %q: %w", destToolsDir, err)
			}
		}
		destName := ct.ToolID + executableSuffix(ct.TargetOS)
		if err := destRoot.Rename(destName, ".old-"+destName); err == nil {
			_ = destRoot.Remove(".old-" + destName)
		}
		if err := installFileFromHandle(src, destRoot, destResolved, destName, 0o755, false); err != nil {
			_ = src.Close()
			return fmt.Errorf("stage tool %q: %w", ct.ToolID, err)
		}
		if err := src.Close(); err != nil {
			return fmt.Errorf("stage tool %q: close source: %w", ct.ToolID, err)
		}
	}
	return nil
}

func (c *Compiler) lockForKey(key string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.keyLocks[key]
	if !ok {
		m = &sync.Mutex{}
		c.keyLocks[key] = m
	}
	return m
}

func computeToolCacheKey(wrappedSource string, sortedDeps []string, targetOS, targetArch, goVersion string) string {
	h := sha256.New()
	_, _ = io.WriteString(h, "nib-go-tool-cache-v1\x00")
	_, _ = io.WriteString(h, targetOS)
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, targetArch)
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, goVersion)
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, wrappedSource)
	for _, dep := range sortedDeps {
		_, _ = io.WriteString(h, "\x00")
		_, _ = io.WriteString(h, dep)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func cachedBinaryReady(cacheDir, cacheKey, binName string) (bool, error) {
	root, cacheResolved, err := openTrustedCacheRoot(cacheDir, compilerCacheRootMode)
	if err != nil {
		return false, fmt.Errorf("inspect cached binary %q: %w", filepath.Join(cacheDir, cacheKey, binName), err)
	}
	defer func() { _ = root.Close() }()
	keyRoot, keyResolved, err := openTrustedChildDir(root, cacheResolved, cacheKey, "cache directory", "cache", 0, false)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect cached binary %q: %w", filepath.Join(cacheDir, cacheKey, binName), err)
	}
	defer func() { _ = keyRoot.Close() }()
	file, err := openTrustedRegularFileInDir(keyRoot, keyResolved, binName, "cached binary")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect cached binary %q: %w", filepath.Join(cacheDir, cacheKey, binName), err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return false, fmt.Errorf("inspect cached binary %q: %w", filepath.Join(cacheDir, cacheKey, binName), err)
	}
	if info.Size() == 0 {
		return false, nil
	}
	if err := secureCachePath(filepath.Join(keyResolved, binName), 0o755, false); err != nil { // G302: cached compiled tool binary must stay executable
		return false, fmt.Errorf("secure cached binary %q: %w", filepath.Join(cacheDir, cacheKey, binName), err)
	}
	return true, nil
}

func buildGoEnv(targetOS, targetArch string) []string {
	overrides := map[string]string{
		"CGO_ENABLED": "0",
		"GOOS":        targetOS,
		"GOARCH":      targetArch,
		"GO111MODULE": "on",
		"GOWORK":      "off",
	}
	base := os.Environ()
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, replaced := overrides[strings.ToUpper(k)]; replaced {
			continue
		}
		out = append(out, entry)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}
