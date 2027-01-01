//go:build ignore

package main

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	standaloneModule            = "github.com/lonegunmanb/nib"
	standaloneSDKModule         = "github.com/lonegunmanb/nib/sdk/go"
	monorepoSDKModule           = "github.com/lonegunmanb/sofa/nib/sdk/go"
	relayPackagePath            = standaloneModule + "/actor/relay"
	registryPackagePath         = standaloneModule + "/actor/registry"
	cmdNibPackagePath           = standaloneModule + "/cmd/nib"
	monorepoModule              = "github.com/lonegunmanb/sofa"
	monorepoNibPrefix           = "github.com/lonegunmanb/sofa/nib"
	standaloneNibPrefix         = "github.com/lonegunmanb/nib"
	standaloneHarnessGoPackage  = "github.com/lonegunmanb/nib/sdk/go/harnessv2;harnessv2"
	monorepoHarnessGoPackage    = "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2;harnessv2"
	standaloneExecutorGoPackage = "github.com/lonegunmanb/nib/pkg/nibexecutor/v1;nibexecutorv1"
	monorepoExecutorGoPackage   = "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1;nibexecutorv1"
	sdkReplaceLine              = "replace " + standaloneSDKModule + " => ./sdk/go"
	typeScriptNodeModulesEnv    = "NIB_TYPESCRIPT_NODE_MODULES"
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
	if err := rewriteStandaloneProtoFiles(tmpDir); err != nil {
		return err
	}
	if err := verifyStandaloneProtoFiles(tmpDir); err != nil {
		return err
	}
	if err := writeStandaloneModuleFiles(repoRoot, tmpDir); err != nil {
		return err
	}
	if err := verifyStandaloneIsolation(repoRoot, tmpDir); err != nil {
		return err
	}
	if err := verifyStandaloneGo(tmpDir); err != nil {
		return err
	}
	if skipWeb {
		fmt.Println("verify-nib-standalone: skipped web verification (-skip-web)")
		printExtractionReleaseChecklist(os.Stdout, false)
		return nil
	}
	if err := verifyStandaloneWeb(repoRoot, tmpDir, workspace); err != nil {
		return err
	}
	printExtractionReleaseChecklist(os.Stdout, true)
	return nil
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

func rewriteStandaloneProtoFiles(root string) error {
	rewrites := []struct {
		rel      string
		monorepo string
		expected string
	}{
		{
			rel:      "proto/nib/executor/v1/executor.proto",
			monorepo: monorepoExecutorGoPackage,
			expected: standaloneExecutorGoPackage,
		},
		{
			rel:      "proto/nib/harness/v2/harness.proto",
			monorepo: monorepoHarnessGoPackage,
			expected: standaloneHarnessGoPackage,
		},
		{
			rel:      "sdk/typescript/proto/nib/harness/v2/harness.proto",
			monorepo: monorepoHarnessGoPackage,
			expected: standaloneHarnessGoPackage,
		},
	}
	for _, rw := range rewrites {
		path := filepath.Join(root, filepath.FromSlash(rw.rel))
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read standalone %s: %w", rw.rel, err)
		}
		rewritten := bytes.ReplaceAll(raw, []byte(rw.monorepo), []byte(rw.expected))
		if !bytes.Contains(rewritten, []byte(rw.expected)) {
			return fmt.Errorf("standalone %s missing go_package %q", rw.rel, rw.expected)
		}
		if bytes.Equal(raw, rewritten) {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if err := os.WriteFile(path, rewritten, info.Mode().Perm()); err != nil {
			return fmt.Errorf("rewrite standalone %s: %w", rw.rel, err)
		}
	}
	return nil
}

func verifyStandaloneProtoFiles(root string) error {
	known := map[string]string{
		"proto/nib/executor/v1/executor.proto":              standaloneExecutorGoPackage,
		"proto/nib/harness/v2/harness.proto":                standaloneHarnessGoPackage,
		"sdk/typescript/proto/nib/harness/v2/harness.proto": standaloneHarnessGoPackage,
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".proto") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		goPackage, err := verifyProtoDirectives(slashRel, raw)
		if err != nil {
			return err
		}
		if expected, ok := known[slashRel]; ok && goPackage != expected {
			return fmt.Errorf("standalone proto %s go_package = %q, want %q", slashRel, goPackage, expected)
		}
		return nil
	})
}

type protoTokenKind int

const (
	protoTokenEOF protoTokenKind = iota
	protoTokenIdent
	protoTokenString
	protoTokenPunct
)

type protoToken struct {
	kind protoTokenKind
	text string
	line int
}

func verifyProtoDirectives(rel string, raw []byte) (string, error) {
	tokens, err := tokenizeProto(raw)
	if err != nil {
		return "", fmt.Errorf("standalone proto %s: %w", rel, err)
	}
	goPackage := ""
	braceDepth := 0
	statementStart := true
	for i := 0; i < len(tokens); {
		tok := tokens[i]
		if braceDepth == 0 && statementStart && tok.kind == protoTokenIdent {
			switch tok.text {
			case "import":
				value, next, err := readProtoImport(rel, tokens, i)
				if err != nil {
					return "", err
				}
				if err := validateProtoLiteral(rel, tok.line, "import", value); err != nil {
					return "", err
				}
				i = next
				statementStart = true
				continue
			case "option":
				value, next, ok, err := readProtoGoPackageOption(rel, tokens, i)
				if err != nil {
					return "", err
				}
				if ok {
					goPackage = value
					i = next
					statementStart = true
					continue
				}
			}
		}
		switch {
		case tok.kind == protoTokenPunct && tok.text == "{":
			braceDepth++
			statementStart = false
		case tok.kind == protoTokenPunct && tok.text == "}":
			if braceDepth > 0 {
				braceDepth--
				statementStart = braceDepth == 0
			} else {
				statementStart = false
			}
		case tok.kind == protoTokenPunct && tok.text == ";":
			if braceDepth == 0 {
				statementStart = true
			}
		default:
			statementStart = false
		}
		i++
	}
	return goPackage, nil
}

func readProtoGoPackageOption(rel string, tokens []protoToken, start int) (string, int, bool, error) {
	if start+2 >= len(tokens) ||
		tokens[start+1].kind != protoTokenIdent || tokens[start+1].text != "go_package" ||
		tokens[start+2].kind != protoTokenPunct || tokens[start+2].text != "=" {
		return "", start, false, nil
	}
	value, next, err := readProtoStringLiterals(rel, tokens, start+3, "go_package", tokens[start].line)
	if err != nil {
		return "", start, true, err
	}
	if err := validateProtoLiteral(rel, tokens[start].line, "go_package", value); err != nil {
		return "", start, true, err
	}
	return value, next, true, nil
}

func readProtoImport(rel string, tokens []protoToken, start int) (string, int, error) {
	i := start + 1
	if i < len(tokens) && tokens[i].kind == protoTokenIdent && (tokens[i].text == "public" || tokens[i].text == "weak") {
		i++
	}
	return readProtoStringLiterals(rel, tokens, i, "import", tokens[start].line)
}

func readProtoStringLiterals(rel string, tokens []protoToken, start int, directive string, line int) (string, int, error) {
	var builder strings.Builder
	i := start
	for i < len(tokens) && tokens[i].kind == protoTokenString {
		builder.WriteString(tokens[i].text)
		i++
	}
	if i == start {
		return "", i, fmt.Errorf("standalone proto %s:%d %s missing string literal", rel, line, directive)
	}
	return builder.String(), skipProtoStatement(tokens, i), nil
}

func skipProtoStatement(tokens []protoToken, start int) int {
	for i := start; i < len(tokens); i++ {
		if tokens[i].kind == protoTokenPunct && tokens[i].text == ";" {
			return i + 1
		}
	}
	return len(tokens)
}

func validateProtoLiteral(rel string, line int, directive, value string) error {
	if strings.Contains(value, "sofa/") || value == monorepoModule || strings.Contains(value, monorepoModule+"/") {
		return fmt.Errorf("standalone proto %s:%d %s references a sofa/ path: %q", rel, line, directive, value)
	}
	return nil
}

func tokenizeProto(raw []byte) ([]protoToken, error) {
	tokens := make([]protoToken, 0, len(raw)/8)
	line := 1
	for i := 0; i < len(raw); {
		switch {
		case raw[i] == '\n':
			line++
			i++
		case raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\r' || raw[i] == '\f' || raw[i] == '\v':
			i++
		case bytes.HasPrefix(raw[i:], []byte("//")):
			i += 2
			for i < len(raw) && raw[i] != '\n' {
				i++
			}
		case bytes.HasPrefix(raw[i:], []byte("/*")):
			startLine := line
			i += 2
			closed := false
			for i+1 < len(raw) {
				if raw[i] == '*' && raw[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				if raw[i] == '\n' {
					line++
				}
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated block comment at line %d", startLine)
			}
		case raw[i] == '"' || raw[i] == '\'':
			tok, next, err := readProtoString(raw, i, line)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, tok)
			i = next
		case isProtoIdentByte(raw[i]):
			start := i
			for i < len(raw) && isProtoIdentByte(raw[i]) {
				i++
			}
			tokens = append(tokens, protoToken{kind: protoTokenIdent, text: string(raw[start:i]), line: line})
		default:
			tokens = append(tokens, protoToken{kind: protoTokenPunct, text: string(raw[i]), line: line})
			i++
		}
	}
	return tokens, nil
}

func isProtoIdentByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '.'
}

func readProtoString(raw []byte, start, line int) (protoToken, int, error) {
	quote := raw[start]
	var builder strings.Builder
	for i := start + 1; i < len(raw); i++ {
		c := raw[i]
		if c == quote {
			return protoToken{kind: protoTokenString, text: builder.String(), line: line}, i + 1, nil
		}
		if c == '\n' {
			return protoToken{}, i, fmt.Errorf("unterminated string literal at line %d", line)
		}
		if c != '\\' {
			builder.WriteByte(c)
			continue
		}
		i++
		if i >= len(raw) {
			break
		}
		switch raw[i] {
		case 'n':
			builder.WriteByte('\n')
		case 'r':
			builder.WriteByte('\r')
		case 't':
			builder.WriteByte('\t')
		default:
			builder.WriteByte(raw[i])
		}
	}
	return protoToken{}, len(raw), fmt.Errorf("unterminated string literal at line %d", line)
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
	sdkModPath := filepath.Join(tmpDir, "sdk", "go", "go.mod")
	if sdkRaw, err := os.ReadFile(sdkModPath); err == nil {
		rewrittenSDK := bytes.ReplaceAll(sdkRaw,
			[]byte("module "+monorepoSDKModule),
			[]byte("module "+standaloneSDKModule))
		if !bytes.Equal(sdkRaw, rewrittenSDK) {
			if err := os.WriteFile(sdkModPath, rewrittenSDK, 0o644); err != nil {
				return fmt.Errorf("rewrite standalone sdk/go/go.mod: %w", err)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read standalone sdk/go/go.mod: %w", err)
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
				} else if module == monorepoSDKModule {
					line = strings.Replace(line, monorepoSDKModule, standaloneSDKModule, 1)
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
				} else if fields[1] == monorepoSDKModule {
					line = strings.Replace(line, monorepoSDKModule, standaloneSDKModule, 1)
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
	if oldPath == standaloneSDKModule || oldPath == monorepoSDKModule {
		return sdkReplaceLine, true, true
	}
	if isSofaOnlyModule(oldPath) {
		return "", false, false
	}
	return line, true, false
}

func verifyStandaloneGo(tmpDir string) error {
	env := offlineEnv()
	if err := prepareStandaloneTypeScriptDeps(tmpDir, env); err != nil {
		return err
	}
	if err := checkStandaloneDependencies(tmpDir, env); err != nil {
		return err
	}
	packages, err := listStandalonePackages(tmpDir, env)
	if err != nil {
		return err
	}
	if !slices.Contains(packages, cmdNibPackagePath) {
		return fmt.Errorf("standalone package list missing %s", cmdNibPackagePath)
	}
	if err := buildStandaloneNibBinary(tmpDir, env); err != nil {
		return err
	}
	if err := runStandalonePackages(tmpDir, env, packages); err != nil {
		return err
	}
	sdkDir := filepath.Join(tmpDir, "sdk", "go")
	if err := runCommand(sdkDir, env, "go", standaloneGoTestArgs("./...")...); err != nil {
		return err
	}
	return nil
}

func buildStandaloneNibBinary(tmpDir string, env []string) error {
	if err := runCaptured(tmpDir, env, "go", "build", "./cmd/nib"); err != nil {
		return fmt.Errorf("build standalone cmd/nib: %w", err)
	}
	binaryName := "nib"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	info, err := os.Stat(filepath.Join(tmpDir, binaryName))
	if err != nil {
		return fmt.Errorf("standalone cmd/nib build produced no %s binary: %w", binaryName, err)
	}
	if info.IsDir() || info.Size() == 0 {
		return fmt.Errorf("standalone cmd/nib build produced invalid %s binary", binaryName)
	}
	return nil
}

func printExtractionReleaseChecklist(w io.Writer, webVerified bool) {
	webStatus := "WebUI verification: PASS"
	if !webVerified {
		webStatus = "WebUI verification: SKIPPED via -skip-web"
	}
	_, _ = fmt.Fprintf(w, `verify-nib-standalone: PASS — one-click extraction release checklist
  [x] Standalone module %s built with GOPROXY=off, GOWORK=off, GOTOOLCHAIN=local
  [x] Zero skips: every standalone Go package tested with go test -race and no -skip/-run filters
  [x] go build ./cmd/nib produced the standalone nib executable
  [x] All standalone .proto files use exact github.com/lonegunmanb/nib/... go_package values with zero sofa/ import or go_package paths
  [x] Go test verification: PASS (go test -race)
  [x] TypeScript SDK verification: PASS
  [x] %s
  [ ] 1. Prepare the standalone source tree: run this gate with -keep-temp and use the emitted "kept temporary directory <baseDir> (standalone module <tmpDir>)" path; copy its prepared github.com/lonegunmanb/nib tree (root go.mod/go.sum with module renamed and sofa-only dependencies removed, Go import rewrites github.com/lonegunmanb/sofa/nib/... -> github.com/lonegunmanb/nib/..., and executor.proto go_package rewrite; keep sdk/go/go.mod as a nested module); regenerate those rewrites manually only if you are not copying the retained prepared tree
  [ ] 2. Publish the nested Go SDK tag FIRST: git tag sdk/go/vX.Y.Z && git push origin sdk/go/vX.Y.Z
  [ ] 3. Pin the root module's SDK requirement to the published nested tag BEFORE tagging the root: go mod edit -require=github.com/lonegunmanb/nib/sdk/go@vX.Y.Z (a local replace github.com/lonegunmanb/nib/sdk/go => ./sdk/go may remain for local builds; downstream consumers ignore replace directives and resolve vX.Y.Z)
  [ ] 4. Publish the root module tag SECOND: git tag vX.Y.Z && git push origin vX.Y.Z
  [ ] 5. Optionally publish matching nib-harness-sdk (Python) and @nib/harness-sdk (npm) packages at vX.Y.Z
  [ ] 6. In sofa and r42 go.mod: require github.com/lonegunmanb/nib vX.Y.Z (and github.com/lonegunmanb/nib/sdk/go vX.Y.Z where needed) and rewrite github.com/lonegunmanb/sofa/nib/... imports to github.com/lonegunmanb/nib/...
`, standaloneModule, webStatus)
}

// standaloneGoTestArgs keeps standalone test execution deterministic: one P per
// test binary, a bounded number of package binaries, and no test-cache reuse.
// Packages with tight wall-clock bounds or process-spawning tests are split out
// by planStandalonePackages and run with -p 1 -parallel=1 so unrelated builds
// and test binaries cannot starve them.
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
	if plan.cmdNib != "" {
		fmt.Fprintf(os.Stderr, "verify-nib-standalone: running process-spawning package %s with isolated scheduling\n", plan.cmdNib)
		if err := runStandaloneIsolatedPackage(dir, env, plan.cmdNib); err != nil {
			return fmt.Errorf("isolated cmd/nib package %s: %w", plan.cmdNib, err)
		}
	}
	if plan.relay != "" {
		fmt.Fprintf(os.Stderr, "verify-nib-standalone: running scheduled relay package %s with isolated scheduling\n", plan.relay)
		if err := runStandaloneRelayPackage(dir, env, plan.relay); err != nil {
			return err
		}
	}
	if plan.registry != "" {
		fmt.Fprintf(os.Stderr, "verify-nib-standalone: running latency-sensitive registry package %s with isolated scheduling\n", plan.registry)
		if err := runStandaloneRegistryPackage(dir, env, plan.registry); err != nil {
			return err
		}
	}
	return nil
}

type standaloneTestPlan struct {
	bulk     []string
	cmdNib   string
	relay    string
	registry string
}

func planStandalonePackages(packages []string) standaloneTestPlan {
	plan := standaloneTestPlan{}
	for _, pkg := range packages {
		switch pkg {
		case relayPackagePath:
			plan.relay = pkg
		case registryPackagePath:
			plan.registry = pkg
		case cmdNibPackagePath:
			plan.cmdNib = pkg
		default:
			plan.bulk = append(plan.bulk, pkg)
		}
	}
	return plan
}

func runStandaloneBulkTests(dir string, env []string, packages []string) error {
	return runCapturedGoTest(dir, env, standaloneGoTestArgs(packages...)...)
}

func runStandaloneRelayPackage(dir string, env []string, pkg string) error {
	if err := runStandaloneIsolatedPackage(dir, env, pkg); err != nil {
		return fmt.Errorf("isolated relay package %s: %w", pkg, err)
	}
	return nil
}

func runStandaloneRegistryPackage(dir string, env []string, pkg string) error {
	if err := runStandaloneIsolatedPackage(dir, env, pkg); err != nil {
		return fmt.Errorf("isolated registry package %s: %w", pkg, err)
	}
	return nil
}

func runStandaloneIsolatedPackage(dir string, env []string, pkg string) error {
	args := []string{"test", "-race", "-cpu=1", "-parallel=1", "-p", "1", "-count=1", pkg}
	return runCapturedGoTest(dir, env, args...)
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
	env = withEnv(env, "GOFLAGS", "")
	env = withEnv(env, "GOENV", "off")
	return withoutEnv(env, "SOFA_TLC_MAX_HEAP", "SOFA_TLC_WORKERS")
}

func withoutEnv(base []string, keys ...string) []string {
	result := make([]string, 0, len(base))
	for _, entry := range base {
		entryKey, _, ok := strings.Cut(entry, "=")
		drop := false
		for _, key := range keys {
			if ok && strings.EqualFold(entryKey, key) {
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
	for _, entry := range base {
		entryKey, _, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(entryKey, key) {
			continue
		}
		result = append(result, entry)
	}
	return append(result, key+"="+value)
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

func prepareStandaloneTypeScriptDeps(tmpDir string, env []string) error {
	sdkDir := filepath.Join(tmpDir, "sdk", "typescript")
	modulesDir := filepath.Join(sdkDir, "node_modules")
	if info, err := os.Stat(modulesDir); err == nil && info.IsDir() {
		return nil
	}
	if preprovisioned := strings.TrimSpace(envValue(env, typeScriptNodeModulesEnv)); preprovisioned != "" {
		info, err := os.Stat(preprovisioned)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("echo-harness prerequisite unavailable: %s=%s is not a directory: %v", typeScriptNodeModulesEnv, preprovisioned, err)
		}
		if err := copyDirectory(preprovisioned, modulesDir); err != nil {
			_ = os.RemoveAll(modulesDir)
			return fmt.Errorf("echo-harness prerequisite unavailable: copy %s=%s: %w", typeScriptNodeModulesEnv, preprovisioned, err)
		}
		return nil
	}
	if info, err := os.Stat(sdkDir); err != nil || !info.IsDir() {
		return fmt.Errorf("echo-harness prerequisite missing: TypeScript SDK directory %s not found", sdkDir)
	}
	if _, err := exec.LookPath("node"); err != nil {
		return fmt.Errorf("echo-harness prerequisite unavailable: node is not installed: %w", err)
	}
	npm := npmExecutableFor(runtime.GOOS)
	if _, err := exec.LookPath(npm); err != nil {
		return fmt.Errorf("echo-harness prerequisite unavailable: npm is not installed (set %s to a preprovisioned node_modules directory): %w", typeScriptNodeModulesEnv, err)
	}
	offlineErr := runStandaloneTypeScriptNPMCI(sdkDir, modulesDir, env, true)
	if offlineErr == nil {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(envValue(env, "NIB_TYPESCRIPT_NPM_ONLINE")), "true") {
		return fmt.Errorf("echo-harness prerequisite unavailable: offline npm ci for TypeScript SDK runtime deps failed (populate the npm cache, set %s to a preprovisioned node_modules directory, or set NIB_TYPESCRIPT_NPM_ONLINE=true to allow network access): %w", typeScriptNodeModulesEnv, offlineErr)
	}
	if onlineErr := runStandaloneTypeScriptNPMCI(sdkDir, modulesDir, env, false); onlineErr != nil {
		return fmt.Errorf("echo-harness prerequisite unavailable: npm ci for TypeScript SDK runtime deps failed (populate the npm cache, set %s to a preprovisioned node_modules directory, or disable NIB_TYPESCRIPT_NPM_ONLINE): offline: %v; online: %w", typeScriptNodeModulesEnv, offlineErr, onlineErr)
	}
	return nil
}

func runStandaloneTypeScriptNPMCI(sdkDir, modulesDir string, env []string, offline bool) error {
	args := []string{"ci", "--omit=dev", "--ignore-scripts", "--no-audit", "--no-fund"}
	if offline {
		args = append(args, "--offline")
	} else {
		args = append(args, "--prefer-offline")
	}
	name, fullArgs := npmInvocation(runtime.GOOS, npmExecutableFor(runtime.GOOS), args...)
	cmdEnv := withEnv(env, "npm_config_audit", "false")
	cmdEnv = withEnv(cmdEnv, "npm_config_fund", "false")
	cmdEnv = withEnv(cmdEnv, "npm_config_ignore_scripts", "true")
	if offline {
		cmdEnv = withEnv(cmdEnv, "npm_config_offline", "true")
	} else {
		cmdEnv = withoutEnv(cmdEnv, "npm_config_offline", "NPM_CONFIG_OFFLINE")
	}
	cmd := newExecCommand(name, fullArgs...)
	cmd.Dir = sdkDir
	cmd.Env = cmdEnv
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(modulesDir)
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func copyDirectory(source, target string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		destination := target
		if rel != "." {
			destination = filepath.Join(target, rel)
		}
		if entry.IsDir() {
			return os.MkdirAll(destination, 0o755)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		return copyFile(path, destination, info.Mode().Perm())
	})
}

func envValue(base []string, key string) string {
	for _, entry := range base {
		entryKey, value, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(entryKey, key) {
			return value
		}
	}
	return ""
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
	return append(standaloneGoTestArgs(), "./webui/...", "./server/...")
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
		{"zero-skip full-package execution", selfTestStandaloneZeroSkipExecution},
		{"proto go_package rewrite and zero sofa paths", selfTestProtoRewriteAndZeroSofa},
		{"standalone cmd/nib build", selfTestStandaloneBuildBinary},
		{"file proxy URL helper usage", selfTestFileProxyURLHelperUsage},
		{"file proxy URL", selfTestFileProxyURLAdversarial},
		{"extraction release checklist", selfTestExtractionReleaseChecklist},
		{"shared cluster README contract", selfTestSharedClusterGuideContract},
		{"TypeScript SDK offline deps", selfTestTypeScriptDepsOffline},
		{"TypeScript SDK deps stay offline by default", selfTestTypeScriptDepsOfflineDefault},
		{"offline env ignores ambient test filters", selfTestOfflineEnvNoTestFilters},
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
	if err := selfTestRacePath(base, "relay", func(env []string) error {
		return runStandaloneRelayPackage(base, env, relayPackagePath)
	}); err != nil {
		return err
	}
	return selfTestRacePath(base, "registry", func(env []string) error {
		return runStandaloneRegistryPackage(base, env, registryPackagePath)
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

func selfTestStandaloneZeroSkipExecution() error {
	for _, args := range [][]string{standaloneGoTestArgs(), standaloneWebTestArgs()} {
		if !hasArg(args, "-race") {
			return fmt.Errorf("standalone test args %v missing -race", args)
		}
		if hasArg(args, "-skip") || hasArgPrefix(args, "-skip=") {
			return fmt.Errorf("standalone test args %v must not skip tests", args)
		}
		if hasArg(args, "-run") || hasArgPrefix(args, "-run=") {
			return fmt.Errorf("standalone test args %v must not filter tests with -run", args)
		}
	}
	if got := envValue(offlineEnv(), "GOFLAGS"); got != "" {
		return fmt.Errorf("offline env GOFLAGS = %q, want empty", got)
	}
	webArgs := standaloneWebTestArgs()
	if !hasArg(webArgs, "./webui/...") || !hasArg(webArgs, "./server/...") {
		return fmt.Errorf("web test args = %v, want webui/server patterns", webArgs)
	}
	packages := []string{
		registryPackagePath,
		relayPackagePath,
		standaloneModule + "/cmd/nib",
		standaloneModule + "/server",
	}
	plan := planStandalonePackages(packages)
	wantBulk := []string{
		standaloneModule + "/server",
	}
	if plan.relay != relayPackagePath {
		return fmt.Errorf("relay package = %q, want %q", plan.relay, relayPackagePath)
	}
	if plan.registry != registryPackagePath {
		return fmt.Errorf("registry package = %q, want %q", plan.registry, registryPackagePath)
	}
	if plan.cmdNib != cmdNibPackagePath {
		return fmt.Errorf("cmd/nib package = %q, want %q", plan.cmdNib, cmdNibPackagePath)
	}
	if !slices.Equal(plan.bulk, wantBulk) {
		return fmt.Errorf("bulk packages = %v, want %v", plan.bulk, wantBulk)
	}
	if len(plan.bulk)+3 != len(packages) {
		return fmt.Errorf("planned %d packages, want all %d executed without skips", len(plan.bulk)+3, len(packages))
	}
	var calls [][]string
	oldCommand := newExecCommand
	newExecCommand = func(name string, args ...string) *exec.Cmd {
		calls = append(calls, append([]string{name}, args...))
		return exec.Command(os.Args[0])
	}
	defer func() { newExecCommand = oldCommand }()
	oldStdout, oldStderr := capturedStdout, capturedStderr
	capturedStdout, capturedStderr = io.Discard, io.Discard
	defer func() { capturedStdout, capturedStderr = oldStdout, oldStderr }()
	env := withEnv(offlineEnv(), "VERIFY_STANDALONE_HELPER", "ok")
	if err := runStandalonePackages(".", env, packages); err != nil {
		return err
	}
	if len(calls) != 4 {
		return fmt.Errorf("standalone go test invocations = %d, want 4 (bulk + cmd/nib + relay + registry)", len(calls))
	}
	for _, call := range calls {
		if call[0] != "go" {
			return fmt.Errorf("standalone command = %q, want go", call[0])
		}
		args := call[1:]
		if len(args) < 2 || args[0] != "test" || !hasArg(args, "-race") || !hasArg(args, "-cpu=1") || !hasArg(args, "-count=1") {
			return fmt.Errorf("standalone go args = %v, want test -race -cpu=1 -count=1", args)
		}
		if hasArg(args, "-skip") || hasArgPrefix(args, "-skip=") {
			return fmt.Errorf("standalone go args = %v must not skip tests", args)
		}
		if hasArg(args, "-run") || hasArgPrefix(args, "-run=") {
			return fmt.Errorf("standalone go args = %v must not filter tests with -run", args)
		}
	}
	for _, pkg := range wantBulk {
		if !hasArg(calls[0][1:], pkg) {
			return fmt.Errorf("bulk go args = %v missing package %s", calls[0][1:], pkg)
		}
	}
	if !hasArg(calls[1][1:], cmdNibPackagePath) {
		return fmt.Errorf("cmd/nib go args = %v missing package %s", calls[1][1:], cmdNibPackagePath)
	}
	if !hasArg(calls[1][1:], "-p") || !hasArg(calls[1][1:], "1") || !hasArg(calls[1][1:], "-parallel=1") {
		return fmt.Errorf("cmd/nib go args = %v must isolate process-spawning tests with -p 1 -parallel=1", calls[1][1:])
	}
	if !hasArg(calls[2][1:], relayPackagePath) {
		return fmt.Errorf("relay go args = %v missing package %s", calls[2][1:], relayPackagePath)
	}
	if !hasArg(calls[2][1:], "-p") || !hasArg(calls[2][1:], "1") || !hasArg(calls[2][1:], "-parallel=1") {
		return fmt.Errorf("relay go args = %v must isolate scheduled tests with -p 1 -parallel=1", calls[2][1:])
	}
	if !hasArg(calls[3][1:], registryPackagePath) {
		return fmt.Errorf("registry go args = %v missing package %s", calls[3][1:], registryPackagePath)
	}
	if !hasArg(calls[3][1:], "-p") || !hasArg(calls[3][1:], "1") || !hasArg(calls[3][1:], "-parallel=1") {
		return fmt.Errorf("registry go args = %v must isolate latency-sensitive tests with -p 1 -parallel=1", calls[3][1:])
	}
	return nil
}

func selfTestProtoRewriteAndZeroSofa() error {
	base, err := os.MkdirTemp("", "nib-selftest-proto-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(base) }()
	if err := writeSelfTestFiles(base, map[string]string{
		"proto/nib/executor/v1/executor.proto":              "syntax = \"proto3\";\n\npackage nib.executor.v1;\n\noption go_package = \"" + monorepoExecutorGoPackage + "\";\n",
		"proto/nib/harness/v2/harness.proto":                "syntax = \"proto3\";\n\npackage nib.harness.v2;\n\noption go_package = \"" + standaloneHarnessGoPackage + "\";\n// Container session store directory (typically \"/.sofa/session-store\")\n",
		"sdk/typescript/proto/nib/harness/v2/harness.proto": "syntax = \"proto3\";\n\npackage nib.harness.v2;\n\noption go_package = \"" + standaloneHarnessGoPackage + "\";\n",
	}); err != nil {
		return err
	}
	if err := rewriteStandaloneProtoFiles(base); err != nil {
		return err
	}
	executorProto, err := os.ReadFile(filepath.Join(base, "proto", "nib", "executor", "v1", "executor.proto"))
	if err != nil {
		return err
	}
	if !bytes.Contains(executorProto, []byte(standaloneExecutorGoPackage)) || bytes.Contains(executorProto, []byte(monorepoExecutorGoPackage)) {
		return fmt.Errorf("executor.proto was not rewritten to %q: %s", standaloneExecutorGoPackage, executorProto)
	}
	if err := verifyStandaloneProtoFiles(base); err != nil {
		return fmt.Errorf("clean standalone proto tree rejected: %w", err)
	}
	if err := selfTestProtoRejectsForbiddenDirectives(base); err != nil {
		return err
	}
	if err := selfTestProtoRequiresExactGoPackage(base); err != nil {
		return err
	}
	if err := selfTestProtoTopLevelDirectivesOnly(base); err != nil {
		return err
	}
	missingDir := filepath.Join(base, "missing", "proto", "nib", "executor", "v1")
	if err := os.MkdirAll(missingDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(missingDir, "executor.proto"), []byte("option go_package = \"example.com/other;other\";\n"), 0o644); err != nil {
		return err
	}
	if err := rewriteStandaloneProtoFiles(filepath.Join(base, "missing")); err == nil {
		return errors.New("executor.proto without the standalone go_package was accepted")
	}
	return nil
}

func selfTestProtoRejectsForbiddenDirectives(base string) error {
	cases := []struct {
		name    string
		content string
	}{
		{"bad_module.proto", "option go_package = \"github.com/lonegunmanb/sofa/nib/foo;foo\";\n"},
		{"bad_path.proto", "option go_package = \"example.com/sofa/foo;foo\";\n"},
		{"bad_import.proto", "syntax = \"proto3\";\npackage nib.fixture;\nimport \"sofa/shared/v1/common.proto\";\n"},
		{"bad_public_import.proto", "syntax = \"proto3\";\npackage nib.fixture;\nimport public \"sofa/shared/v1/common.proto\";\n"},
		{"bad_multiline_go_package.proto", "syntax = \"proto3\";\npackage nib.fixture;\noption go_package =\n  \"example.com/sofa/shared/v1;sharedv1\";\n"},
	}
	for _, tc := range cases {
		path := filepath.Join(base, tc.name)
		if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
			return err
		}
		if err := verifyStandaloneProtoFiles(base); err == nil {
			return fmt.Errorf("standalone proto fixture %s was accepted", tc.name)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

func selfTestProtoRequiresExactGoPackage(base string) error {
	path := filepath.Join(base, "sdk", "typescript", "proto", "nib", "harness", "v2", "harness.proto")
	original, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	wrongWithComment := "syntax = \"proto3\";\n\npackage nib.harness.v2;\n\n" +
		"// option go_package = \"" + standaloneHarnessGoPackage + "\";\n" +
		"option go_package =\n  \"example.com/wrong;wrong\";\n"
	if err := os.WriteFile(path, []byte(wrongWithComment), 0o644); err != nil {
		return err
	}
	if err := verifyStandaloneProtoFiles(base); err == nil {
		return errors.New("wrong go_package with expected value only in a comment was accepted")
	}
	substringGoPackage := "syntax = \"proto3\";\n\npackage nib.harness.v2;\n\n" +
		"option go_package = \"prefix " + standaloneHarnessGoPackage + "\";\n"
	if err := os.WriteFile(path, []byte(substringGoPackage), 0o644); err != nil {
		return err
	}
	if err := verifyStandaloneProtoFiles(base); err == nil {
		return errors.New("go_package containing the expected value as a substring was accepted")
	}
	multilineCorrect := "syntax = \"proto3\";\n\npackage nib.harness.v2;\n\n" +
		"// Container session store directory (typically \"/.sofa/session-store\")\n" +
		"option go_package =\n  \"" + standaloneHarnessGoPackage + "\";\n"
	if err := os.WriteFile(path, []byte(multilineCorrect), 0o644); err != nil {
		return err
	}
	if err := verifyStandaloneProtoFiles(base); err != nil {
		return fmt.Errorf("multiline exact go_package with sofa comment rejected: %w", err)
	}
	return os.WriteFile(path, original, 0o644)
}

func selfTestProtoTopLevelDirectivesOnly(base string) error {
	const rel = "proto/nib/fixture/transfer.proto"
	path := filepath.Join(base, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	valid := "syntax = \"proto3\";\n\npackage nib.fixture;\n\n" +
		"option go_package = \"example.com/nib/fixture;fixture\";\n\n" +
		"message TransferOptions {\n  bool import = 1;\n}\n"
	if err := os.WriteFile(path, []byte(valid), 0o644); err != nil {
		return err
	}
	got, err := verifyProtoDirectives(rel, []byte(valid))
	if err != nil {
		return fmt.Errorf("nested import field rejected: %w", err)
	}
	if got != "example.com/nib/fixture;fixture" {
		return fmt.Errorf("nested import field go_package = %q, want example.com/nib/fixture;fixture", got)
	}
	if err := verifyStandaloneProtoFiles(base); err != nil {
		return fmt.Errorf("standalone tree with nested import field rejected: %w", err)
	}
	bad := "syntax = \"proto3\";\n\npackage nib.fixture;\n\n" +
		"option go_package = \"example.com/nib/fixture;fixture\";\n" +
		"import \"sofa/shared/v1/common.proto\";\n\n" +
		"message TransferOptions {\n  bool import = 1;\n}\n"
	if err := os.WriteFile(path, []byte(bad), 0o644); err != nil {
		return err
	}
	if _, err := verifyProtoDirectives(rel, []byte(bad)); err == nil {
		return errors.New("top-level forbidden import alongside nested import field was accepted")
	}
	if err := verifyStandaloneProtoFiles(base); err == nil {
		return errors.New("standalone tree with top-level forbidden import was accepted")
	}
	return os.Remove(path)
}

func selfTestStandaloneBuildBinary() error {
	base, err := os.MkdirTemp("", "nib-selftest-build-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(base) }()
	binaryName := "nib"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	binaryPath := filepath.Join(base, binaryName)
	if err := os.WriteFile(binaryPath, []byte("standalone binary"), 0o755); err != nil {
		return err
	}
	var calls [][]string
	oldCommand := newExecCommand
	newExecCommand = func(name string, args ...string) *exec.Cmd {
		calls = append(calls, append([]string{name}, args...))
		return exec.Command(os.Args[0])
	}
	defer func() { newExecCommand = oldCommand }()
	env := withEnv(offlineEnv(), "VERIFY_STANDALONE_HELPER", "ok")
	if err := buildStandaloneNibBinary(base, env); err != nil {
		return err
	}
	if len(calls) != 1 || !slices.Equal(calls[0], []string{"go", "build", "./cmd/nib"}) {
		return fmt.Errorf("standalone build command = %v, want go build ./cmd/nib", calls)
	}
	if err := os.Remove(binaryPath); err != nil {
		return err
	}
	if err := buildStandaloneNibBinary(base, env); err == nil {
		return errors.New("standalone build without an output binary was accepted")
	}
	return nil
}

func selfTestExtractionReleaseChecklist() error {
	var full bytes.Buffer
	printExtractionReleaseChecklist(&full, true)
	text := full.String()
	if err := assertReleaseChecklistOrder("printed checklist", text); err != nil {
		return err
	}
	for _, want := range []string{
		"Zero skips", "go build ./cmd/nib", ".proto", "sofa/", "r42",
		"-keep-temp", "kept temporary directory",
		"Go test verification: PASS (go test -race)",
		"TypeScript SDK verification: PASS",
		"WebUI verification: PASS",
	} {
		if !strings.Contains(text, want) {
			return fmt.Errorf("checklist missing %q:\n%s", want, text)
		}
	}
	var skipWeb bytes.Buffer
	printExtractionReleaseChecklist(&skipWeb, false)
	if !strings.Contains(skipWeb.String(), "WebUI verification: SKIPPED via -skip-web") {
		return fmt.Errorf("skip-web checklist missing skip notice:\n%s", skipWeb.String())
	}
	repoRoot, err := locateRepoRoot()
	if err != nil {
		return err
	}
	readme, err := os.ReadFile(filepath.Join(repoRoot, "nib", "README.md"))
	if err != nil {
		return fmt.Errorf("read nib/README.md: %w", err)
	}
	if err := assertReleaseChecklistOrder("nib/README.md checklist", string(readme)); err != nil {
		return err
	}
	for _, want := range []string{"-keep-temp", "kept temporary directory"} {
		if !strings.Contains(string(readme), want) {
			return fmt.Errorf("nib/README.md release checklist missing %q", want)
		}
	}
	return selfTestPinnedSDKReleaseResolution()
}

func selfTestSharedClusterGuideContract() error {
	repoRoot, err := locateRepoRoot()
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot, "nib", "README.md"))
	if err != nil {
		return fmt.Errorf("read nib/README.md: %w", err)
	}
	readme := string(raw)
	clusterStart := strings.Index(readme, "## Shared `nib` cluster")
	minimalStart := strings.Index(readme, "## Minimal assembly")
	if clusterStart < 0 || minimalStart <= clusterStart {
		return errors.New("nib/README.md missing shared cluster section before minimal assembly")
	}
	cluster := readme[clusterStart:minimalStart]
	clusterText := normalizeGuideWhitespace(cluster)
	for _, want := range []string{
		"--external-scheduler",
		"--name-resolution-db",
		"--blob-dir",
		"--state-dir \"$PWD/.nib-cluster/server\"",
		"--state-dir \"$PWD/.nib-cluster/worker-1\"",
		"--external-scheduler \"$NIB_SCHEDULER_ADDR\"",
		"--name-resolution-db \"$NIB_NR_DB\"",
		"--blob-dir \"$NIB_BLOB_DIR\"",
		"--allow-host-sandbox",
		"--nib-endpoint",
		"NIB_API_TOKEN",
		"--auth-principals-file",
		"sofa-controller",
		"r42-controller",
		"export NIB_API_TOKEN=\"sofa-nib-token\"",
		"--nib-endpoint http://127.0.0.1:8080",
		"Owner: model.OwnerRef{Namespace: \"r42\"",
		"Executor: \"r42.demo.v1\"",
		"`--executor-plugin`",
		"`--host-helper-plugin`",
		"`--host-helper-legacy-git-scope`",
		"TokenRef",
		"SSHKeyRef",
		"dispatches a task by its `TaskSpec.Executor` name",
		"does not create a separate process per tenant namespace",
	} {
		if !strings.Contains(clusterText, want) {
			return fmt.Errorf("shared cluster guide missing %q", want)
		}
	}
	startupBlocks, err := fencedBashBlocks(cluster)
	if err != nil {
		return err
	}
	if len(startupBlocks) < 4 {
		return fmt.Errorf("shared cluster guide must show shared setup, separate server and worker shells, and client setup; got %d bash blocks", len(startupBlocks))
	}
	startupRecipe := strings.Join(startupBlocks, "\n")
	for _, want := range []string{
		`export NIB_SCHEDULER_ADDR="${NIB_SCHEDULER_ADDR:-127.0.0.1:50001}"`,
		`export R42_NIB_TOKEN="r42-nib-token"`,
		"Shell A — shared control plane",
		"Shell B — domain-agnostic worker",
	} {
		if !strings.Contains(clusterText, want) {
			return fmt.Errorf("shared cluster guide missing %q", want)
		}
	}
	if strings.Contains(startupRecipe, "<scheduler-port>") {
		return errors.New("shared cluster startup recipe contains an unsafe <scheduler-port> placeholder")
	}
	for _, want := range []string{"--external-scheduler", "--name-resolution-db", "--blob-dir", "--state-dir"} {
		if !strings.Contains(startupRecipe, want) {
			return fmt.Errorf("shared cluster startup recipe missing %q", want)
		}
	}
	for _, want := range []string{"--allow-host-sandbox", "--host-helper-legacy-git-scope"} {
		if !strings.Contains(startupRecipe, want) {
			return fmt.Errorf("shared cluster worker recipe missing %q", want)
		}
	}
	if got := strings.Count(startupRecipe, "--executor-plugin"); got < 2 {
		return fmt.Errorf("shared cluster worker recipe must launch both namespace executors, got %d --executor-plugin flags", got)
	}
	for _, banned := range []string{"--server-url", "--server-token"} {
		if strings.Contains(startupRecipe, banned) {
			return fmt.Errorf("shared cluster startup recipe misuses %s for cluster discovery", banned)
		}
	}
	pluginStart := strings.Index(cluster, "### 4. Versioned plugin selection")
	if pluginStart < 0 {
		return errors.New("shared cluster guide missing versioned plugin selection section")
	}
	pluginGuide := normalizeGuideWhitespace(cluster[pluginStart:])
	for _, want := range []string{
		"does **not** yet consume `TaskSpec.ExecutorRef` or `TaskSpec.HostHelperRefs`",
		"does not spawn one plugin process per `(tenant namespace, executor)`",
		"deferred to Stage 18 Track B",
		"dynamic activation of `HostHelperRefs`",
		"per-namespace plugin process pools",
		"two local fixture executors advertising distinct names",
	} {
		if !strings.Contains(pluginGuide, want) {
			return fmt.Errorf("shared cluster plugin contract missing %q", want)
		}
	}
	return nil
}

func fencedBashBlocks(markdown string) ([]string, error) {
	var blocks []string
	rest := markdown
	for {
		start := strings.Index(rest, "```bash")
		if start < 0 {
			return blocks, nil
		}
		rest = rest[start+len("```bash"):]
		end := strings.Index(rest, "```")
		if end < 0 {
			return nil, errors.New("shared cluster startup recipe missing closing fence")
		}
		blocks = append(blocks, rest[:end])
		rest = rest[end+len("```"):]
	}
}

func normalizeGuideWhitespace(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

func assertReleaseChecklistOrder(source, text string) error {
	steps := []string{
		"Prepare the standalone source tree",
		"sdk/go/vX.Y.Z",
		"Pin the root module's SDK requirement",
		"git tag vX.Y.Z",
	}
	offset := 0
	for _, step := range steps {
		idx := strings.Index(text[offset:], step)
		if idx < 0 {
			return fmt.Errorf("%s missing ordered step %q", source, step)
		}
		offset += idx + len(step)
	}
	return nil
}

func fileProxyURL(dir string) string {
	slashPath := strings.ReplaceAll(dir, `\`, "/")
	if !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	return (&url.URL{Scheme: "file", Path: slashPath}).String()
}

func selfTestFileProxyURLAdversarial() error {
	// Probe 1: N/A (the helper has no shared state or sibling operations).
	// Probe 2: N/A (the helper owns no storage or quota).
	// Probe 3: Exact URL literals provide an independent oracle.
	// Probe 4: The Windows rows exercise equivalent inputs with either path separator.
	// Probe 5: The source check and pinned release fixture cover helper wiring and GOPROXY.
	cases := []struct {
		name, dir, want string
	}{
		{"Windows backslashes", `C:\Users\alice\proxy`, "file:///C:/Users/alice/proxy"},
		{"Windows forward slashes", "C:/Users/alice/proxy", "file:///C:/Users/alice/proxy"},
		{"POSIX", "/tmp/proxy", "file:///tmp/proxy"},
		{"Windows escaping", `C:\Users\alice\proxy #100%`, "file:///C:/Users/alice/proxy%20%23100%25"},
		{"POSIX escaping", "/tmp/café #100%?", "file:///tmp/caf%C3%A9%20%23100%25%3F"},
	}
	var mismatches []error
	for _, tc := range cases {
		if got := fileProxyURL(tc.dir); got != tc.want {
			mismatches = append(mismatches, fmt.Errorf("%s: fileProxyURL(%q) = %q, want %q", tc.name, tc.dir, got, tc.want))
		}
	}
	return errors.Join(mismatches...)
}

func selfTestFileProxyURLHelperUsage() error {
	repoRoot, err := locateRepoRoot()
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	path := filepath.Join(repoRoot, "scripts", "verify-nib-standalone.go")
	source, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		return fmt.Errorf("parse file proxy URL call sites: %w", err)
	}
	for _, decl := range source.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "fileProxyURL" {
			continue
		}
		for node := range ast.Preorder(decl) {
			concat, ok := node.(*ast.BinaryExpr)
			if !ok || concat.Op != token.ADD {
				continue
			}
			literal, ok := ast.Unparen(concat.X).(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING {
				continue
			}
			if prefix, err := strconv.Unquote(literal.Value); err == nil && strings.HasPrefix(prefix, "file://") {
				return fmt.Errorf("%s: raw file URL concatenation; use fileProxyURL", fset.Position(concat.Pos()))
			}
		}
	}
	return nil
}

func selfTestPinnedSDKReleaseResolution() error {
	scratch, err := os.MkdirTemp("", "nib-selftest-release-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	sdkDir := filepath.Join(scratch, "sdk")
	rootDir := filepath.Join(scratch, "root")
	consumerDir := filepath.Join(scratch, "consumer")
	proxyDir := filepath.Join(scratch, "proxy")
	if err := writeSelfTestFiles(sdkDir, map[string]string{
		"go.mod":               "module " + standaloneSDKModule + "\n\ngo 1.24\n",
		"harnessv2/harness.go": "package harnessv2\n",
	}); err != nil {
		return err
	}
	if err := writeSelfTestFiles(rootDir, map[string]string{
		"go.mod": "module " + standaloneModule + "\n\ngo 1.24\n\nrequire " + standaloneSDKModule + " v0.1.0\n",
		"nib.go": "package nib\n\nimport _ \"" + standaloneSDKModule + "/harnessv2\"\n",
	}); err != nil {
		return err
	}
	if err := writeSelfTestGoProxyModule(proxyDir, standaloneSDKModule, "v0.1.0", sdkDir); err != nil {
		return err
	}
	if err := writeSelfTestGoProxyModule(proxyDir, standaloneModule, "v0.1.0", rootDir); err != nil {
		return err
	}
	if err := writeSelfTestFiles(consumerDir, map[string]string{
		"go.mod":      "module example.com/consumer\n\ngo 1.24\n\nrequire " + standaloneModule + " v0.1.0\n",
		"consumer.go": "package consumer\n\nimport _ \"" + standaloneModule + "\"\n",
	}); err != nil {
		return err
	}
	env := withEnvPairs(os.Environ(),
		"GOENV", "off",
		"GOFLAGS", "",
		"GOWORK", "off",
		"GOSUMDB", "off",
		"GONOPROXY", "none",
		"GOTOOLCHAIN", "local",
		"GOPROXY", fileProxyURL(proxyDir),
		"GOMODCACHE", filepath.Join(scratch, "modcache"),
	)
	cmd := exec.Command("go", "test", "-mod=mod", "./...")
	cmd.Dir = consumerDir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("fresh consumer failed to build pinned root release: %w\n%s", err, out)
	}
	return nil
}

func withEnvPairs(base []string, pairs ...string) []string {
	env := base
	for i := 0; i+1 < len(pairs); i += 2 {
		env = withEnv(env, pairs[i], pairs[i+1])
	}
	return env
}

func writeSelfTestGoProxyModule(proxyRoot, modulePath, version, srcDir string) error {
	versionDir := filepath.Join(proxyRoot, filepath.FromSlash(modulePath), "@v")
	if err := os.MkdirAll(versionDir, 0o755); err != nil {
		return err
	}
	modRaw, err := os.ReadFile(filepath.Join(srcDir, "go.mod"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(versionDir, version+".mod"), modRaw, 0o644); err != nil {
		return err
	}
	info := fmt.Sprintf(`{"Version":%q,"Time":"2026-01-01T00:00:00Z"}`, version)
	if err := os.WriteFile(filepath.Join(versionDir, version+".info"), []byte(info), 0o644); err != nil {
		return err
	}
	zipFile, err := os.Create(filepath.Join(versionDir, version+".zip"))
	if err != nil {
		return err
	}
	defer func() { _ = zipFile.Close() }()
	zw := zip.NewWriter(zipFile)
	prefix := modulePath + "@" + version + "/"
	walkErr := filepath.WalkDir(srcDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		writer, err := zw.Create(prefix + filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		_, err = writer.Write(raw)
		return err
	})
	closeErr := zw.Close()
	if walkErr != nil {
		return walkErr
	}
	if closeErr != nil {
		return closeErr
	}
	return nil
}

func selfTestTypeScriptDepsOffline() error {
	preprovisioned, err := os.MkdirTemp("", "nib-selftest-ts-deps-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(preprovisioned) }()
	if err := writeSelfTestFiles(preprovisioned, map[string]string{
		"@grpc/grpc-js/package.json": `{"name":"@grpc/grpc-js"}`,
	}); err != nil {
		return err
	}
	workBase, err := os.MkdirTemp("", "nib-selftest-ts-work-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(workBase) }()
	tmpDir := filepath.Join(workBase, "repo")
	sdkDir := filepath.Join(tmpDir, "sdk", "typescript")
	if err := writeSelfTestFiles(sdkDir, map[string]string{
		"package.json":      `{"name":"@nib/harness-sdk"}`,
		"package-lock.json": `{"name":"@nib/harness-sdk","lockfileVersion":3,"packages":{"":{"name":"@nib/harness-sdk"}}}`,
	}); err != nil {
		return err
	}
	env := withEnv(offlineEnv(), typeScriptNodeModulesEnv, preprovisioned)
	if err := prepareStandaloneTypeScriptDeps(tmpDir, env); err != nil {
		return fmt.Errorf("preprovisioned offline deps rejected: %w", err)
	}
	got, err := os.ReadFile(filepath.Join(sdkDir, "node_modules", "@grpc", "grpc-js", "package.json"))
	if err != nil {
		return fmt.Errorf("preprovisioned deps not installed: %w", err)
	}
	if string(got) != `{"name":"@grpc/grpc-js"}` {
		return fmt.Errorf("installed dependency marker = %q", got)
	}
	missingBase, err := os.MkdirTemp("", "nib-selftest-ts-missing-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(missingBase) }()
	missingTmp := filepath.Join(missingBase, "repo")
	missingSDK := filepath.Join(missingTmp, "sdk", "typescript")
	if err := writeSelfTestFiles(missingSDK, map[string]string{
		"package.json":      `{"name":"@nib/harness-sdk","dependencies":{"@grpc/grpc-js":"^1.12.6"}}`,
		"package-lock.json": `{"name":"@nib/harness-sdk","lockfileVersion":3,"requires":true,"packages":{"":{"name":"@nib/harness-sdk","dependencies":{"@grpc/grpc-js":"^1.12.6"}},"node_modules/@grpc/grpc-js":{"version":"1.12.6","resolved":"https://registry.npmjs.org/@grpc/grpc-js/-/grpc-js-1.12.6.tgz","integrity":"sha512-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=="}}}`,
	}); err != nil {
		return err
	}
	emptyCache := filepath.Join(missingBase, "npm-cache")
	if err := os.MkdirAll(emptyCache, 0o755); err != nil {
		return err
	}
	userConfig := filepath.Join(missingBase, "empty.npmrc")
	globalConfig := filepath.Join(missingBase, "empty-global.npmrc")
	for _, path := range []string{userConfig, globalConfig} {
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			return err
		}
	}
	missingEnv := isolatedNPMEnv(offlineEnv(), emptyCache, userConfig, globalConfig)
	err = prepareStandaloneTypeScriptDeps(missingTmp, missingEnv)
	if err == nil {
		return errors.New("missing offline TypeScript deps were accepted")
	}
	lower := strings.ToLower(err.Error())
	for _, want := range []string{"echo-harness", "unavailable"} {
		if !strings.Contains(lower, want) {
			return fmt.Errorf("missing deps error %q missing %q", err, want)
		}
	}
	if _, statErr := os.Stat(filepath.Join(missingSDK, "node_modules")); !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("missing deps left node_modules behind: %v", statErr)
	}
	return nil
}

func selfTestTypeScriptDepsOfflineDefault() error {
	base, err := os.MkdirTemp("", "nib-selftest-ts-offline-default-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(base) }()

	tarball, integrity, err := makeSelfTestNPMTarball("qc-dep", "1.0.0")
	if err != nil {
		return err
	}
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(tarball)
	}))
	defer server.Close()

	manifest := map[string]any{
		"name":         "qc-sdk",
		"version":      "1.0.0",
		"dependencies": map[string]string{"qc-dep": "1.0.0"},
	}
	lock := map[string]any{
		"name":            "qc-sdk",
		"version":         "1.0.0",
		"lockfileVersion": 3,
		"requires":        true,
		"packages": map[string]any{
			"": map[string]any{
				"name":         "qc-sdk",
				"version":      "1.0.0",
				"dependencies": map[string]string{"qc-dep": "1.0.0"},
			},
			"node_modules/qc-dep": map[string]any{
				"version":   "1.0.0",
				"resolved":  server.URL + "/qc-dep-1.0.0.tgz",
				"integrity": integrity,
			},
		},
	}
	manifestRaw, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	lockRaw, err := json.Marshal(lock)
	if err != nil {
		return err
	}
	tmpDir := filepath.Join(base, "repo")
	sdkDir := filepath.Join(tmpDir, "sdk", "typescript")
	if err := writeSelfTestFiles(sdkDir, map[string]string{
		"package.json":      string(manifestRaw),
		"package-lock.json": string(lockRaw),
	}); err != nil {
		return err
	}
	userConfig := filepath.Join(base, "empty.npmrc")
	globalConfig := filepath.Join(base, "empty-global.npmrc")
	for _, path := range []string{userConfig, globalConfig} {
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			return err
		}
	}
	emptyCache := filepath.Join(base, "empty-cache")
	if err := os.MkdirAll(emptyCache, 0o755); err != nil {
		return err
	}
	err = prepareStandaloneTypeScriptDeps(tmpDir, isolatedNPMEnv(offlineEnv(), emptyCache, userConfig, globalConfig))
	if err == nil {
		return errors.New("offline preparation succeeded with an empty cache")
	}
	lower := strings.ToLower(err.Error())
	for _, want := range []string{"echo-harness", "unavailable"} {
		if !strings.Contains(lower, want) {
			return fmt.Errorf("offline preparation error %q missing %q", err, want)
		}
	}
	if hits.Load() != 0 {
		return fmt.Errorf("offline preparation made %d HTTP request(s)", hits.Load())
	}
	if _, statErr := os.Stat(filepath.Join(sdkDir, "node_modules")); !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("failed offline preparation left node_modules behind: %v", statErr)
	}
	if _, nodeErr := exec.LookPath("node"); nodeErr != nil {
		return nil
	}
	if !strings.Contains(err.Error(), typeScriptNodeModulesEnv) {
		return fmt.Errorf("offline preparation error %q missing actionable %s guidance", err, typeScriptNodeModulesEnv)
	}
	npm := npmExecutableFor(runtime.GOOS)
	if _, npmErr := exec.LookPath(npm); npmErr != nil {
		return nil
	}
	if !strings.Contains(lower, "offline") || !strings.Contains(err.Error(), "NIB_TYPESCRIPT_NPM_ONLINE") {
		return fmt.Errorf("offline preparation error %q missing offline/online opt-in guidance", err)
	}
	cacheDir := filepath.Join(base, "populated-cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return err
	}
	populateDir := filepath.Join(base, "populate")
	if err := writeSelfTestFiles(populateDir, map[string]string{
		"package.json":      string(manifestRaw),
		"package-lock.json": string(lockRaw),
	}); err != nil {
		return err
	}
	populateEnv := withEnv(isolatedNPMEnv(offlineEnv(), cacheDir, userConfig, globalConfig), "npm_config_offline", "false")
	name, fullArgs := npmInvocation(runtime.GOOS, npm, "ci", "--omit=dev", "--ignore-scripts", "--no-audit", "--no-fund", "--prefer-offline")
	populateCmd := newExecCommand(name, fullArgs...)
	populateCmd.Dir = populateDir
	populateCmd.Env = populateEnv
	if out, populateErr := populateCmd.CombinedOutput(); populateErr != nil {
		return fmt.Errorf("populate npm cache from local registry: %w\n%s", populateErr, out)
	}
	hitsBefore := hits.Load()
	if hitsBefore == 0 {
		return errors.New("cache population did not contact the local registry")
	}
	if err := prepareStandaloneTypeScriptDeps(tmpDir, isolatedNPMEnv(offlineEnv(), cacheDir, userConfig, globalConfig)); err != nil {
		return fmt.Errorf("cached offline TypeScript deps rejected: %w", err)
	}
	if hits.Load() != hitsBefore {
		return fmt.Errorf("cached offline preparation made %d HTTP request(s)", hits.Load()-hitsBefore)
	}
	if _, err := os.Stat(filepath.Join(sdkDir, "node_modules", "qc-dep", "package.json")); err != nil {
		return fmt.Errorf("cached offline preparation did not install qc-dep: %w", err)
	}
	return nil
}

func isolatedNPMEnv(base []string, cacheDir, userConfig, globalConfig string) []string {
	env := make([]string, 0, len(base)+6)
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		lowerKey := strings.ToLower(key)
		if ok && (strings.HasPrefix(lowerKey, "npm_config_") || strings.HasPrefix(lowerKey, "nib_typescript_")) {
			continue
		}
		env = append(env, entry)
	}
	env = withEnv(env, "npm_config_cache", cacheDir)
	env = withEnv(env, "npm_config_userconfig", userConfig)
	env = withEnv(env, "npm_config_globalconfig", globalConfig)
	env = withEnv(env, "npm_config_fetch_retries", "0")
	env = withEnv(env, "npm_config_update_notifier", "false")
	env = withEnv(env, "NO_PROXY", "127.0.0.1,localhost")
	return env
}

func makeSelfTestNPMTarball(name, version string) ([]byte, string, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := []struct {
		path    string
		content string
	}{
		{"package/package.json", fmt.Sprintf(`{"name":%q,"version":%q,"main":"index.js"}`, name, version)},
		{"package/index.js", "module.exports = {};\n"},
	}
	for _, file := range files {
		if err := tw.WriteHeader(&tar.Header{Name: file.path, Mode: 0o644, Size: int64(len(file.content))}); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return nil, "", err
		}
		if _, err := tw.Write([]byte(file.content)); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return nil, "", err
		}
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return nil, "", err
	}
	if err := gz.Close(); err != nil {
		return nil, "", err
	}
	sum := sha512.Sum512(buf.Bytes())
	return buf.Bytes(), "sha512-" + base64.StdEncoding.EncodeToString(sum[:]), nil
}

func selfTestOfflineEnvNoTestFilters() error {
	base, err := os.MkdirTemp("", "nib-selftest-goflags-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(base) }()
	moduleDir := filepath.Join(base, "module")
	if err := writeSelfTestFiles(moduleDir, map[string]string{
		"go.mod": "module example.com/goflags\n\ngo 1.27.3\n",
		"coverage_test.go": `package goflags
import "testing"
func TestRequiredCoverage(t *testing.T) { t.Log("QC_REQUIRED_TEST_EXECUTED") }
`,
	}); err != nil {
		return err
	}
	for _, tc := range []struct {
		name   string
		filter string
	}{
		{"inherited skip", "-skip=^TestRequiredCoverage$"},
		{"inherited run no match", "-run=^NoSuchTest$"},
	} {
		if err := withProcessEnv("GOFLAGS", tc.filter, func() error {
			return runFilteredGoSentinel(moduleDir, offlineEnv(), tc.name)
		}); err != nil {
			return err
		}
	}
	goEnvFile := filepath.Join(base, "go.env")
	if err := withProcessEnv("GOENV", goEnvFile, func() error {
		writeCmd := newExecCommand("go", "env", "-w", "GOFLAGS=-skip=^TestRequiredCoverage$")
		writeCmd.Env = withEnv(offlineEnv(), "GOENV", goEnvFile)
		if out, err := writeCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("go env -w GOFLAGS: %w\n%s", err, out)
		}
		return runFilteredGoSentinel(moduleDir, offlineEnv(), "go env -w skip")
	}); err != nil {
		return err
	}
	return nil
}

func runFilteredGoSentinel(moduleDir string, env []string, name string) error {
	cmd := newExecCommand("go", "test", "-v", "-count=1", ".")
	cmd.Dir = moduleDir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: go test failed: %w\n%s", name, err, out)
	}
	if !strings.Contains(string(out), "QC_REQUIRED_TEST_EXECUTED") || strings.Contains(string(out), "no tests to run") {
		return fmt.Errorf("%s: sentinel test did not execute:\n%s", name, out)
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
