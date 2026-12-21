package hookspurity_test

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"regexp"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/gcexportdata"

	"github.com/lonegunmanb/sofa/tools/linters/hookspurity"
)

// Frozen diagnostic templates from docs/stage9/122-hookspurity-domain-static-linter.md.
const (
	tmplHP001 = "[HP001] concurrency primitive (%s) is forbidden in actor domain logic | FIX: keep domain calculation single-threaded; declare async coordination via Outcome branches and s.Emit in contracts/actors/*_spec.go."
	tmplHP002 = "[HP002] forbidden I/O or runtime SDK import %q in actor domain package | FIX: strip direct Dapr/network/OS calls; return updated Domain state and Outcome enum so generated actor code executes persistence and messaging."
	tmplHP003 = "[HP003] package-level mutable variable %q creates unpersisted shadow state | FIX: move persistent business data into the Domain state struct, or declare static constants as const."
	tmplHP004 = "[HP004] non-deterministic call %s.%s breaks state-machine replayability | FIX: pass logical timestamps or epochs via request parameters rather than reading wall-clock time or random generators."
	tmplHP005 = "[HP005] mutating or holding mutable receiver field %q in domain service creates unpersisted state lost on Actor deactivation | FIX: keep service receiver fields strictly read-only scalars (or *slog.Logger); store all mutable maps/slices/pointers in the Domain state struct."
)

const scratchPkgPath = "github.com/lonegunmanb/sofa/internal/actor/scratch/domain"

func TestHooksPurity_ValidDomainPackageZeroDiagnostics(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), hookspurity.Analyzer, "sofa/internal/actor/valid/domain")
}

func TestHooksPurity_AllFiveRulesTriggered(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), hookspurity.Analyzer, "sofa/internal/actor/bad/domain")
}

func TestHooksPurity_IgnoresNonDomainPackages(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), hookspurity.Analyzer, "sofa/internal/actor/other")
}

type scratchDiagnostic struct {
	line int
	col  int
	msg  string
}

// fakeImporter resolves every import path to a synthetic package so the import
// matrices can cover non-stdlib paths (golang.org/x/sync, github.com/dapr, the
// sofa runtime packages) without adding stub packages under testdata.
type fakeImporter struct{}

func (fakeImporter) Import(path string) (*types.Package, error) {
	return types.NewPackage(path, "fake"), nil
}

// scratchOptions varies the synthetic analysis pass so the scope predicate can
// be exercised one condition at a time.
type scratchOptions struct {
	// fset is optional; a fresh FileSet is used when nil.
	fset *token.FileSet
	// pkgPath is optional; scratchPkgPath is used when empty.
	pkgPath string
	// imp is optional; importer.Default() is used when nil.
	imp types.Importer
	// hidePkg clears pass.Pkg to exercise the nil-package guard.
	hidePkg bool
}

// runScratch type-checks src as an actor domain package and returns the
// diagnostics produced by the analyzer. Sources live in memory so receiver
// spellings that gofmt would rewrite (parenthesized pointer receivers) stay
// testable.
func runScratch(t *testing.T, src string, imp types.Importer) []scratchDiagnostic {
	t.Helper()
	return runScratchAt(t, scratchOptions{imp: imp}, src)
}

// runScratchIn is runScratch with a caller-supplied FileSet, so tests that
// import a package reconstructed from export data share one position space
// with the scratch source (the analyzer compares positions across packages).
func runScratchIn(t *testing.T, fset *token.FileSet, src string, imp types.Importer) []scratchDiagnostic {
	t.Helper()
	return runScratchAt(t, scratchOptions{fset: fset, imp: imp}, src)
}

func runScratchAt(t *testing.T, opts scratchOptions, src string) []scratchDiagnostic {
	t.Helper()
	fset := opts.fset
	if fset == nil {
		fset = token.NewFileSet()
	}
	pkgPath := opts.pkgPath
	if pkgPath == "" {
		pkgPath = scratchPkgPath
	}
	imp := opts.imp
	if imp == nil {
		imp = importer.Default()
	}
	file, err := parser.ParseFile(fset, "scratch.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse scratch source: %v", err)
	}
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Implicits:  map[ast.Node]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
		Scopes:     map[ast.Node]*types.Scope{},
	}
	pkg, err := (&types.Config{Importer: imp}).Check(pkgPath, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("type-check scratch source: %v", err)
	}
	if opts.hidePkg {
		pkg = nil
	}
	var got []scratchDiagnostic
	pass := &analysis.Pass{
		Analyzer:  hookspurity.Analyzer,
		Fset:      fset,
		Files:     []*ast.File{file},
		Pkg:       pkg,
		TypesInfo: info,
		Report: func(d analysis.Diagnostic) {
			pos := fset.PositionFor(d.Pos, false)
			got = append(got, scratchDiagnostic{line: pos.Line, col: pos.Column, msg: d.Message})
		},
	}
	if _, err := hookspurity.Analyzer.Run(pass); err != nil {
		t.Fatalf("run analyzer: %v", err)
	}
	sort.SliceStable(got, func(i, j int) bool {
		if got[i].line != got[j].line {
			return got[i].line < got[j].line
		}
		return got[i].msg < got[j].msg
	})
	return got
}

var (
	hp001ImportRE = regexp.MustCompile(`^\[HP001\] concurrency primitive \(import "([^"]+)"\)`)
	hp002ImportRE = regexp.MustCompile(`^\[HP002\] forbidden I/O or runtime SDK import "([^"]+)"`)
	hp005FieldRE  = regexp.MustCompile(`^\[HP005\] mutating or holding mutable receiver field "([^"]+)"`)
)

// lineOf returns the 1-based line number of the first source line containing
// snippet, so assertions stay pinned to the exact declaration without repeating
// hand-counted line numbers.
func lineOf(t *testing.T, src, snippet string) int {
	t.Helper()
	for i, line := range strings.Split(src, "\n") {
		if strings.Contains(line, snippet) {
			return i + 1
		}
	}
	t.Fatalf("snippet %q not found in source", snippet)
	return 0
}

// columnOf returns the 1-based byte column of the first occurrence of name on
// the given 1-based line.
func columnOf(t *testing.T, src string, line int, name string) int {
	t.Helper()
	lines := strings.Split(src, "\n")
	if line < 1 || line > len(lines) {
		t.Fatalf("line %d out of range", line)
	}
	idx := strings.Index(lines[line-1], name)
	if idx < 0 {
		t.Fatalf("name %q not found on line %d", name, line)
	}
	return idx + 1
}

// TestHooksPurity_ImportMatrices pins the complete HP001/HP002 import contract,
// including the prefix boundary cases that a trailing-slash bug once broke.
func TestHooksPurity_ImportMatrices(t *testing.T) {
	const src = `package domain

import (
	_ "context"
	_ "database"
	_ "database/sql"
	_ "github.com/dapr/go-sdk/client"
	_ "github.com/lonegunmanb/sofa/internal/actor/relay"
	_ "github.com/lonegunmanb/sofa/internal/actorrelay"
	_ "github.com/lonegunmanb/sofa/internal/actorrt"
	_ "github.com/lonegunmanb/sofa/internal/daprhost"
	_ "github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
	_ "github.com/lonegunmanb/sofa/nib/actor/relay"
	_ "github.com/lonegunmanb/sofa/nib/actorrelay"
	_ "github.com/lonegunmanb/sofa/nib/actorrt"
	_ "github.com/lonegunmanb/sofa/nib/daprhost"
	_ "github.com/lonegunmanb/sofa/nib/sched"
	_ "github.com/lonegunmanb/sofa/nib/turnrt"
	_ "github.com/lonegunmanb/sofa/nib/turnrt/sub"
	_ "github.com/lonegunmanb/sofa/nib/turnrtx"
	_ "golang.org/x/sync"
	_ "golang.org/x/sync/errgroup"
	_ "golang.org/x/syncplus"
	_ "hash/maphash"
	_ "io/fs"
	_ "io/ioutil"
	_ "log"
	_ "log/slog"
	_ "net"
	_ "net/http"
	_ "net/netip"
	_ "net/url"
	_ "os"
	_ "os/exec"
	_ "osx/fake"
	_ "path/filepath"
	_ "plugin"
	_ "reflect"
	_ "runtime"
	_ "runtime/debug"
	_ "sync"
	_ "sync/atomic"
	_ "syscall"
	_ "time"
	_ "unsafe"
)
`
	got := runScratch(t, src, fakeImporter{})

	concurrency := "[HP001] concurrency primitive"
	forbidden := "[HP002] forbidden I/O or runtime SDK import"
	want := map[string]string{
		"golang.org/x/sync":             concurrency,
		"golang.org/x/sync/errgroup":    concurrency,
		"sync":                          concurrency,
		"sync/atomic":                   concurrency,
		"context":                       forbidden,
		"database":                      forbidden,
		"database/sql":                  forbidden,
		"github.com/dapr/go-sdk/client": forbidden,
		"github.com/lonegunmanb/sofa/internal/actor/relay": forbidden,
		"github.com/lonegunmanb/sofa/internal/actorrt":     forbidden,
		"github.com/lonegunmanb/sofa/internal/daprhost":    forbidden,
		"github.com/lonegunmanb/sofa/nib/actor/relay":      forbidden,
		"github.com/lonegunmanb/sofa/nib/actorrt":          forbidden,
		"github.com/lonegunmanb/sofa/nib/daprhost":         forbidden,
		"github.com/lonegunmanb/sofa/nib/turnrt":           forbidden,
		"github.com/lonegunmanb/sofa/nib/turnrt/sub":       forbidden,
		"hash/maphash":  forbidden,
		"io/fs":         forbidden,
		"io/ioutil":     forbidden,
		"log":           forbidden,
		"net":           forbidden,
		"net/http":      forbidden,
		"os":            forbidden,
		"os/exec":       forbidden,
		"path/filepath": forbidden,
		"plugin":        forbidden,
		"reflect":       forbidden,
		"runtime":       forbidden,
		"runtime/debug": forbidden,
		"syscall":       forbidden,
		"unsafe":        forbidden,
	}
	allowed := []string{
		"github.com/lonegunmanb/sofa/internal/actorrelay",
		"github.com/lonegunmanb/sofa/internal/third_party/wontonsched",
		"github.com/lonegunmanb/sofa/nib/actorrelay",
		"github.com/lonegunmanb/sofa/nib/sched",
		"github.com/lonegunmanb/sofa/nib/turnrtx",
		"golang.org/x/syncplus",
		"log/slog",
		"net/netip",
		"net/url",
		"osx/fake",
		"time",
	}

	seen := map[string]string{}
	for _, d := range got {
		path := ""
		switch {
		case hp001ImportRE.MatchString(d.msg):
			path = hp001ImportRE.FindStringSubmatch(d.msg)[1]
		case hp002ImportRE.MatchString(d.msg):
			path = hp002ImportRE.FindStringSubmatch(d.msg)[1]
		default:
			t.Fatalf("unexpected non-import diagnostic: %s", d.msg)
		}
		if _, dup := seen[path]; dup {
			t.Fatalf("duplicate diagnostic for import %q", path)
		}
		seen[path] = d.msg
	}

	for path, prefix := range want {
		msg, ok := seen[path]
		if !ok {
			t.Errorf("import %q: missing diagnostic, want %s", path, prefix)
			continue
		}
		if !strings.HasPrefix(msg, prefix) {
			t.Errorf("import %q: diagnostic %q does not start with %q", path, msg, prefix)
		}
	}
	for _, path := range allowed {
		if msg, ok := seen[path]; ok {
			t.Errorf("import %q must stay allowed, got %q", path, msg)
		}
	}
	if len(seen) != len(want) {
		t.Errorf("reported %d imports, want exactly %d", len(seen), len(want))
	}
}

// TestHooksPurity_TimeValueMethodsStayPure guards the distinction between the
// ambient time.After(d) channel factory and the deterministic time.Time.After
// value method.
func TestHooksPurity_TimeValueMethodsStayPure(t *testing.T) {
	const src = `package domain

import "time"

func classify(a, b time.Time) bool {
	_ = time.After(0)
	if a.After(b) {
		return true
	}
	if a.Before(b) || a.Equal(b) {
		return false
	}
	if b.Sub(a) > a.Add(time.Second).Sub(a) {
		return false
	}
	return b.After(a)
}
`
	got := runScratch(t, src, importer.Default())
	if len(got) != 1 {
		t.Fatalf("diagnostics = %v, want exactly one time.After violation", got)
	}
	if want := fmt.Sprintf(tmplHP004, "time", "After"); got[0].msg != want {
		t.Errorf("message = %q, want %q", got[0].msg, want)
	}
	if got[0].line != 6 {
		t.Errorf("diagnostic line = %d, want 6 (the time.After(0) call)", got[0].line)
	}
}

// TestHooksPurity_CryptoRandReaderCalls asserts that crypto/rand.Reader is
// recognised by object identity while unrelated io.Reader calls stay pure.
func TestHooksPurity_CryptoRandReaderCalls(t *testing.T) {
	const src = `package domain

import (
	"crypto/rand"
	"io"
	"strings"
)

func drain(r io.Reader, buf []byte) (int, error) {
	_, _ = rand.Read(buf)
	_, _ = rand.Reader.Read(buf)
	_, _ = strings.NewReader("x").Read(buf)
	_, err := r.Read(buf)
	return 0, err
}
`
	got := runScratch(t, src, importer.Default())
	if len(got) != 2 {
		t.Fatalf("diagnostics = %v, want exactly the two crypto/rand violations", got)
	}
	wantMessages := []string{
		fmt.Sprintf(tmplHP004, "crypto/rand", "Read"),
		fmt.Sprintf(tmplHP004, "crypto/rand.Reader", "Read"),
	}
	wantLines := []int{10, 11}
	for i := range wantMessages {
		if got[i].msg != wantMessages[i] {
			t.Errorf("diagnostic %d message = %q, want %q", i, got[i].msg, wantMessages[i])
		}
		if got[i].line != wantLines[i] {
			t.Errorf("diagnostic %d line = %d, want %d", i, got[i].line, wantLines[i])
		}
	}
}

// TestHooksPurity_ServiceTypeResolution covers service discovery through
// go/types: named underlying structs, grouped field declarations and a
// parenthesized pointer receiver that gofmt would otherwise rewrite.
func TestHooksPurity_ServiceTypeResolution(t *testing.T) {
	const src = `package domain

type Config struct {
	Cache map[string]int
}

type Service Config

func (s *Service) Eval() {
	s.Cache["a"] = 1
}

type Direct struct {
	Left, Right map[string]int
}

func (d *Direct) Eval() {}

type Paren struct {
	M     map[string]int
	Count int
}

func (p (*Paren)) Bump() {
	p.Count++
	p.M["k"] = 1
}
`
	got := runScratch(t, src, importer.Default())
	var names []string
	for _, d := range got {
		m := hp005FieldRE.FindStringSubmatch(d.msg)
		if m == nil {
			t.Fatalf("unexpected diagnostic: %s", d.msg)
		}
		if want := fmt.Sprintf(tmplHP005, m[1]); d.msg != want {
			t.Errorf("message = %q, want %q", d.msg, want)
		}
		names = append(names, m[1])
	}
	sort.Strings(names)
	want := []string{"Cache", "Cache", "Count", "Left", "M", "M", "Right"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("reported fields = %v, want %v", names, want)
	}
}

// TestHooksPurity_CryptoRandReaderCallSpellings pins FR-006's object-identity
// rule across every legal callee spelling: a parenthesized callee and a
// dot-imported Reader must both be rejected, while unrelated io.Reader calls
// stay pure.
func TestHooksPurity_CryptoRandReaderCallSpellings(t *testing.T) {
	const qualified = `package domain

import (
	"crypto/rand"
	"strings"
)

func drain(buf []byte) {
	_, _ = rand.Reader.Read(buf)
	_, _ = (rand.Reader).Read(buf)
	_, _ = (rand.Reader.Read)(buf)
	_, _ = strings.NewReader("x").Read(buf)
}
`
	const dotImported = `package domain

import (
	. "crypto/rand"
)

func drain(buf []byte) (int, error) {
	return Reader.Read(buf)
}
`
	wantRead := fmt.Sprintf(tmplHP004, "crypto/rand.Reader", "Read")

	t.Run("qualified", func(t *testing.T) {
		got := runScratch(t, qualified, importer.Default())
		wantLines := []int{
			lineOf(t, qualified, "_, _ = rand.Reader.Read(buf)"),
			lineOf(t, qualified, "_, _ = (rand.Reader).Read(buf)"),
			lineOf(t, qualified, "_, _ = (rand.Reader.Read)(buf)"),
		}
		if len(got) != len(wantLines) {
			t.Fatalf("diagnostics = %v, want %d crypto/rand.Reader violations", got, len(wantLines))
		}
		for i, want := range wantLines {
			if got[i].line != want {
				t.Errorf("diagnostic %d line = %d, want %d", i, got[i].line, want)
			}
			if got[i].msg != wantRead {
				t.Errorf("diagnostic %d message = %q, want %q", i, got[i].msg, wantRead)
			}
		}
	})

	t.Run("dot_import", func(t *testing.T) {
		got := runScratch(t, dotImported, importer.Default())
		if len(got) != 1 {
			t.Fatalf("diagnostics = %v, want exactly one dot-imported Reader violation", got)
		}
		if want := lineOf(t, dotImported, "return Reader.Read(buf)"); got[0].line != want {
			t.Errorf("diagnostic line = %d, want %d", got[0].line, want)
		}
		if got[0].msg != wantRead {
			t.Errorf("message = %q, want %q", got[0].msg, wantRead)
		}
	})
}

// TestHooksPurity_ServiceFieldDiagnosticIdentity pins two HP005 field
// guarantees that a name-only assertion cannot see: every grouped name is
// reported at its own identifier column, and a field declaration shared by
// several service types is reported exactly once.
func TestHooksPurity_ServiceFieldDiagnosticIdentity(t *testing.T) {
	const src = `package domain

type Config struct {
	Cache map[string]int
}

type ServiceA Config

func (s *ServiceA) Eval() {}

type ServiceB Config

func (s *ServiceB) Eval() {}

type Grouped struct {
	Left, Right map[string]int
}

func (g *Grouped) Eval() {}
`
	got := runScratch(t, src, importer.Default())
	if len(got) != 3 {
		t.Fatalf("diagnostics = %v, want Cache once plus Left and Right", got)
	}

	cacheLine := lineOf(t, src, "Cache map[string]int")
	groupedLine := lineOf(t, src, "Left, Right map[string]int")
	leftCol := columnOf(t, src, groupedLine, "Left")
	rightCol := columnOf(t, src, groupedLine, "Right")
	if leftCol == rightCol {
		t.Fatalf("grouped columns are not distinct: %d", leftCol)
	}

	type position struct{ line, col int }
	want := map[string]position{
		"Cache": {cacheLine, columnOf(t, src, cacheLine, "Cache")},
		"Left":  {groupedLine, leftCol},
		"Right": {groupedLine, rightCol},
	}
	seen := map[string]int{}
	for _, d := range got {
		m := hp005FieldRE.FindStringSubmatch(d.msg)
		if m == nil {
			t.Fatalf("unexpected diagnostic: %s", d.msg)
		}
		seen[m[1]]++
		if p := want[m[1]]; d.line != p.line || d.col != p.col {
			t.Errorf("%s reported at %d:%d, want %d:%d at the field identifier",
				m[1], d.line, d.col, p.line, p.col)
		}
	}
	for name := range want {
		if seen[name] != 1 {
			t.Errorf("%s reported %d times, want exactly once", name, seen[name])
		}
	}
}

// TestHooksPurity_ImportedGroupedFieldsAllReport reproduces the position
// lossiness of real compiler export data: a grouped struct declared in an
// imported package collapses both field identifiers onto one line-only
// position. Every offending field must still report, anchored at the local
// service type declaration where the reviewer can act on it rather than inside
// the dependency.
func TestHooksPurity_ImportedGroupedFieldsAllReport(t *testing.T) {
	const depSrc = `package dep

type Config struct {
	Left, Right map[string]int
}
`
	const domainSrc = `package domain

import "example.com/dep"

type Service dep.Config

func (*Service) Eval() {}
`
	fset := token.NewFileSet()
	depFile, err := parser.ParseFile(fset, "dep.go", depSrc, 0)
	if err != nil {
		t.Fatalf("parse dependency: %v", err)
	}
	depPkg, err := (&types.Config{}).Check("example.com/dep", fset, []*ast.File{depFile}, &types.Info{
		Defs: map[*ast.Ident]types.Object{},
		Uses: map[*ast.Ident]types.Object{},
	})
	if err != nil {
		t.Fatalf("type-check dependency: %v", err)
	}

	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	if err := gcexportdata.Write(w, fset, depPkg); err != nil {
		t.Fatalf("write export data: %v", err)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("flush export data: %v", err)
	}
	imported, err := gcexportdata.Read(bufio.NewReader(bytes.NewReader(buf.Bytes())), fset,
		map[string]*types.Package{}, "example.com/dep")
	if err != nil {
		t.Fatalf("read export data: %v", err)
	}

	// Guard the premise: export data really does collapse the grouped fields
	// onto one position, which is why token.Pos is the wrong dedupe key.
	exportedStruct, ok := imported.Scope().Lookup("Config").Type().Underlying().(*types.Struct)
	if !ok || exportedStruct.NumFields() != 2 {
		t.Fatalf("unexpected exported Config in %v", imported.Scope().Lookup("Config"))
	}
	if exportedStruct.Field(0).Pos() != exportedStruct.Field(1).Pos() {
		t.Fatalf("export data kept distinct field positions (%v vs %v); the collision premise no longer holds",
			exportedStruct.Field(0).Pos(), exportedStruct.Field(1).Pos())
	}

	got := runScratchIn(t, fset, domainSrc, fixedImporter{"example.com/dep": imported})
	if len(got) != 2 {
		t.Fatalf("diagnostics = %v, want one per offending imported field", got)
	}

	anchorLine := lineOf(t, domainSrc, "type Service dep.Config")
	anchorCol := columnOf(t, domainSrc, anchorLine, "Service")
	missing := map[string]bool{"Left": true, "Right": true}
	for _, d := range got {
		m := hp005FieldRE.FindStringSubmatch(d.msg)
		if m == nil {
			t.Fatalf("unexpected diagnostic: %s", d.msg)
		}
		if !missing[m[1]] {
			t.Errorf("unexpected or duplicate field %q", m[1])
			continue
		}
		delete(missing, m[1])
		if d.line != anchorLine || d.col != anchorCol {
			t.Errorf("%s reported at %d:%d, want %d:%d at the local service type declaration",
				m[1], d.line, d.col, anchorLine, anchorCol)
		}
	}
	for name := range missing {
		t.Errorf("%s was not reported", name)
	}
}

// fixedImporter resolves only the packages a test supplies by hand.
type fixedImporter map[string]*types.Package

func (f fixedImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := f[path]; ok {
		return pkg, nil
	}
	return nil, fmt.Errorf("no such package %q", path)
}

// TestHooksPurity_DiagnosticMessageTemplates pins one full diagnostic message
// per rule against the frozen contract text.
func TestHooksPurity_DiagnosticMessageTemplates(t *testing.T) {
	cases := []struct {
		rule string
		src  string
		imp  types.Importer
		want string
	}{
		{
			rule: "HP001",
			src:  "package domain\n\nimport _ \"sync\"\n",
			imp:  importer.Default(),
			want: fmt.Sprintf(tmplHP001, `import "sync"`),
		},
		{
			rule: "HP002",
			src:  "package domain\n\nimport _ \"os\"\n",
			imp:  importer.Default(),
			want: fmt.Sprintf(tmplHP002, "os"),
		},
		{
			rule: "HP003",
			src:  "package domain\n\nvar cache = 1\n",
			imp:  importer.Default(),
			want: fmt.Sprintf(tmplHP003, "cache"),
		},
		{
			rule: "HP004",
			src:  "package domain\n\nimport \"time\"\n\nfunc f() { _ = time.Now() }\n",
			imp:  importer.Default(),
			want: fmt.Sprintf(tmplHP004, "time", "Now"),
		},
		{
			rule: "HP005",
			src:  "package domain\n\ntype S struct {\n\tM map[string]int\n}\n\nfunc (s *S) F() {}\n",
			imp:  importer.Default(),
			want: fmt.Sprintf(tmplHP005, "M"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.rule, func(t *testing.T) {
			got := runScratch(t, tc.src, tc.imp)
			if len(got) != 1 {
				t.Fatalf("diagnostics = %v, want exactly one %s violation", got, tc.rule)
			}
			if got[0].msg != tc.want {
				t.Errorf("message = %q, want %q", got[0].msg, tc.want)
			}
		})
	}
}

func TestHooksPurity_RangeReceiverAssignment(t *testing.T) {
	const src = `package domain

type Counter struct {
	n int
}

func (c *Counter) KeyOnly() {
	for c.n = range []int{42} {
	}
}

func (c *Counter) Pair() {
	for _, c.n = range []int{42} {
	}
}

func (c *Counter) DeclarationForm() {
	for k, v := range map[int]int{1: 2} {
		_, _ = k, v
	}
	xs := []int{1}
	for i := range xs {
		_ = i
	}
}

type State struct {
	total int
}

func (s State) ValueReceiver() {
	for _, s.total = range []int{42} {
	}
}
`
	got := runScratch(t, src, importer.Default())
	wantLines := []int{
		lineOf(t, src, "for c.n = range"),
		lineOf(t, src, "for _, c.n = range"),
	}
	if len(got) != len(wantLines) {
		t.Fatalf("diagnostics = %v, want one per assignment-form range target", got)
	}
	for i, want := range wantLines {
		if got[i].line != want {
			t.Errorf("diagnostic %d line = %d, want %d (%s)", i, got[i].line, want, got[i].msg)
		}
		m := hp005FieldRE.FindStringSubmatch(got[i].msg)
		if m == nil || m[1] != "n" {
			t.Errorf("diagnostic %d msg = %q, want the ranged field %q", i, got[i].msg, "n")
		}
	}
}

func TestHooksPurity_DomainScopePredicates(t *testing.T) {
	// Otherwise-reportable body: importing sync always trips HP001, so a
	// selected package must report and an excluded one must stay silent.
	const body = `
import "sync"

func Eval() {
	var mu sync.Mutex
	_ = mu
}
`
	src := func(pkgName string) string { return "package " + pkgName + "\n" + body }

	const (
		actorDomain = "github.com/lonegunmanb/sofa/internal/actor/x/domain"
		noActorPath = "github.com/lonegunmanb/sofa/internal/actorx/domain"
		noDomain    = "github.com/lonegunmanb/sofa/internal/actor/x/domainish"
	)

	cases := []struct {
		name    string
		pkgPath string
		pkgName string
		hidePkg bool
		want    int
	}{
		{name: "selected package", pkgPath: actorDomain, pkgName: "domain", want: 1},
		{name: "package name is not domain", pkgPath: actorDomain, pkgName: "impl"},
		{name: "path has no internal/actor segment", pkgPath: noActorPath, pkgName: "domain"},
		{name: "path has no domain suffix", pkgPath: noDomain, pkgName: "domain"},
		{name: "nil package", pkgPath: actorDomain, pkgName: "domain", hidePkg: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runScratchAt(t, scratchOptions{
				pkgPath: tc.pkgPath,
				imp:     importer.Default(),
				hidePkg: tc.hidePkg,
			}, src(tc.pkgName))
			if len(got) != tc.want {
				t.Fatalf("diagnostics = %v, want %d", got, tc.want)
			}
			if tc.want > 0 && !strings.HasPrefix(got[0].msg, "[HP001]") {
				t.Fatalf("unexpected diagnostic %q", got[0].msg)
			}
		})
	}
}

// TestHooksPurity_CutoverGenDomainPackage proves the purity gate also covers the
// post-cutover domain package internal/actor/gen/<name>/domain that slices 129c
// and 129d generate, so the migrated pure cores stay under HP001-HP005.
func TestHooksPurity_CutoverGenDomainPackage(t *testing.T) {
	const body = `
import "sync"

func Eval() {
	var mu sync.Mutex
	_ = mu
}
`
	src := func(pkgName string) string { return "package " + pkgName + "\n" + body }

	const (
		genDomain    = "github.com/lonegunmanb/sofa/internal/actor/gen/merge/domain"
		genNotDomain = "github.com/lonegunmanb/sofa/internal/actor/gen/merge/domainish"
	)

	got := runScratchAt(t, scratchOptions{pkgPath: genDomain, imp: importer.Default()}, src("domain"))
	if len(got) != 1 {
		t.Fatalf("diagnostics = %v, want 1 HP001 for %s", got, genDomain)
	}
	if !strings.HasPrefix(got[0].msg, "[HP001]") {
		t.Fatalf("unexpected diagnostic %q", got[0].msg)
	}

	got = runScratchAt(t, scratchOptions{pkgPath: genNotDomain, imp: importer.Default()}, src("domainish"))
	if len(got) != 0 {
		t.Fatalf("diagnostics = %v, want none for %s", got, genNotDomain)
	}
}

// TestHooksPurity_NibDomainPackage proves the purity gate follows the domain
// packages extracted into nib/actor/<name>/domain by Stage 12, so a migrated pure
// core stays under HP001-HP005 exactly like its internal/ source.
func TestHooksPurity_NibDomainPackage(t *testing.T) {
	const body = `
import "sync"

func Eval() {
	var mu sync.Mutex
	_ = mu
}
`
	src := func(pkgName string) string { return "package " + pkgName + "\n" + body }

	const (
		nibDomain    = "github.com/lonegunmanb/sofa/nib/actor/registry/domain"
		nibNotDomain = "github.com/lonegunmanb/sofa/nib/actor/registry/domainish"
		nibNoActor   = "github.com/lonegunmanb/sofa/nib/actorx/domain"
	)

	for _, path := range []string{nibDomain} {
		got := runScratchAt(t, scratchOptions{pkgPath: path, imp: importer.Default()}, src("domain"))
		if len(got) != 1 {
			t.Fatalf("diagnostics = %v, want 1 HP001 for %s", got, path)
		}
		if !strings.HasPrefix(got[0].msg, "[HP001]") {
			t.Fatalf("unexpected diagnostic %q", got[0].msg)
		}
	}

	for _, path := range []string{nibNotDomain, nibNoActor} {
		got := runScratchAt(t, scratchOptions{pkgPath: path, imp: importer.Default()}, src("domain"))
		if len(got) != 0 {
			t.Fatalf("diagnostics = %v, want none for %s", got, path)
		}
	}
}

// TestHooksPurity_TurnGateDomainPackages proves Stage 14 extends the purity
// gate to the turn/harness domain packages under nib/session and nib/harness,
// while still rejecting near-miss paths and non-domain package names.
func TestHooksPurity_TurnGateDomainPackages(t *testing.T) {
	const body = `
import "sync"

func Eval() {
	var mu sync.Mutex
	_ = mu
}
`
	src := func(pkgName string) string { return "package " + pkgName + "\n" + body }

	positives := []string{
		"github.com/lonegunmanb/sofa/nib/session/domain",
		"github.com/lonegunmanb/sofa/nib/session/runner/domain",
		"github.com/lonegunmanb/sofa/nib/harness/domain",
		"github.com/lonegunmanb/sofa/nib/harness/codex/domain",
	}
	for _, path := range positives {
		got := runScratchAt(t, scratchOptions{pkgPath: path, imp: importer.Default()}, src("domain"))
		if len(got) != 1 {
			t.Fatalf("diagnostics = %v, want 1 HP001 for %s", got, path)
		}
		if !strings.HasPrefix(got[0].msg, "[HP001]") {
			t.Fatalf("unexpected diagnostic %q", got[0].msg)
		}
	}

	negatives := []string{
		"github.com/lonegunmanb/sofa/nib/sessionx/domain",
		"github.com/lonegunmanb/sofa/nib/session/domainish",
		"github.com/lonegunmanb/sofa/nib/session",
		"github.com/lonegunmanb/sofa/nib/harnessx/domain",
		"github.com/lonegunmanb/sofa/nib/harness/domainish",
		"github.com/lonegunmanb/sofa/nib/harness/internal/impl",
	}
	for _, path := range negatives {
		got := runScratchAt(t, scratchOptions{pkgPath: path, imp: importer.Default()}, src("domain"))
		if len(got) != 0 {
			t.Fatalf("diagnostics = %v, want none for %s", got, path)
		}
	}

	got := runScratchAt(t, scratchOptions{
		pkgPath: "github.com/lonegunmanb/sofa/nib/session/runner/domain",
		imp:     importer.Default(),
	}, src("impl"))
	if len(got) != 0 {
		t.Fatalf("diagnostics = %v, want none for non-domain package name", got)
	}
}

// TestHooksPurity_NibWorkerDomainPurePasses proves the Stage 15 purity scope
// accepts a deterministic nib/worker/gen/workerstate/domain package.
func TestHooksPurity_NibWorkerDomainPurePasses(t *testing.T) {
	const src = `package domain

import (
	"slices"
	"strings"
	"time"
)

type Entry struct {
	ID string
	At time.Time
}

func Normalize(entries []Entry, now time.Time) []Entry {
	for i := range entries {
		entries[i].ID = strings.TrimSpace(entries[i].ID)
		entries[i].At = now
	}
	return slices.Clone(entries)
}
`
	got := runScratchAt(t, scratchOptions{
		pkgPath: "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain",
		imp:     importer.Default(),
	}, src)
	if len(got) != 0 {
		t.Fatalf("diagnostics = %v, want none", got)
	}
}

// TestHooksPurity_NibWorkerDomainRejectsHP001ToHP005 pins HP001-HP005 coverage
// for nib/worker/*/domain packages, including the nib/turnrt import ban.
func TestHooksPurity_NibWorkerDomainRejectsHP001ToHP005(t *testing.T) {
	const pkgPath = "github.com/lonegunmanb/sofa/nib/worker/gen/bad/domain"
	cases := []struct {
		name   string
		imp    types.Importer
		src    string
		prefix string
	}{
		{
			name:   "HP001 sync import",
			imp:    importer.Default(),
			src:    "package domain\n\nimport \"sync\"\n\nvar _ sync.Mutex\n",
			prefix: "[HP001]",
		},
		{
			name:   "HP001 goroutine",
			imp:    importer.Default(),
			src:    "package domain\n\nfunc run() { go func() {}() }\n",
			prefix: "[HP001]",
		},
		{
			name:   "HP002 os import",
			imp:    importer.Default(),
			src:    "package domain\n\nimport _ \"os\"\n",
			prefix: "[HP002]",
		},
		{
			name:   "HP003 package var",
			imp:    importer.Default(),
			src:    "package domain\n\nvar cache = 1\n",
			prefix: "[HP003]",
		},
		{
			name:   "HP004 time.Now",
			imp:    importer.Default(),
			src:    "package domain\n\nimport \"time\"\n\nfunc f() time.Time { return time.Now() }\n",
			prefix: "[HP004]",
		},
		{
			name:   "HP004 crypto rand Reader",
			imp:    importer.Default(),
			src:    "package domain\n\nimport \"crypto/rand\"\n\nfunc f(b []byte) (int, error) { return rand.Reader.Read(b) }\n",
			prefix: "[HP004]",
		},
		{
			name:   "HP005 mutable service field",
			imp:    importer.Default(),
			src:    "package domain\n\ntype State struct {\n\tM map[string]int\n}\n\nfunc (s *State) F() {}\n",
			prefix: "[HP005]",
		},
		{
			name:   "HP002 turnrt import",
			imp:    fakeImporter{},
			src:    "package domain\n\nimport _ \"github.com/lonegunmanb/sofa/nib/turnrt\"\n",
			prefix: "[HP002]",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runScratchAt(t, scratchOptions{pkgPath: pkgPath, imp: tc.imp}, tc.src)
			if len(got) != 1 {
				t.Fatalf("diagnostics = %v, want exactly one %s violation", got, tc.prefix)
			}
			if !strings.HasPrefix(got[0].msg, tc.prefix) {
				t.Fatalf("diagnostic = %q, want prefix %s", got[0].msg, tc.prefix)
			}
		})
	}
}

// TestHooksPurity_NonDomainNibWorkerPackagesIgnored proves non-domain packages,
// near-miss paths, and non-domain package names stay outside the worker scope.
func TestHooksPurity_NonDomainNibWorkerPackagesIgnored(t *testing.T) {
	syncSrc := func(name string) string {
		return "package " + name + "\n\nimport \"sync\"\n\nvar _ sync.Mutex\n"
	}
	const turnrtSrc = "package workerstate\n\nimport _ \"github.com/lonegunmanb/sofa/nib/turnrt\"\n"
	cases := []struct {
		name    string
		pkgPath string
		imp     types.Importer
		src     string
	}{
		{
			name:    "nib/worker root",
			pkgPath: "github.com/lonegunmanb/sofa/nib/worker",
			imp:     importer.Default(),
			src:     syncSrc("worker"),
		},
		{
			name:    "nib/worker/gen/workerstate not domain",
			pkgPath: "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate",
			imp:     fakeImporter{},
			src:     turnrtSrc,
		},
		{
			name:    "near path workerx",
			pkgPath: "github.com/lonegunmanb/sofa/nib/workerx/domain",
			imp:     importer.Default(),
			src:     syncSrc("domain"),
		},
		{
			name:    "near suffix domainish",
			pkgPath: "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domainish",
			imp:     importer.Default(),
			src:     syncSrc("domainish"),
		},
		{
			name:    "matching path package impl",
			pkgPath: "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain",
			imp:     importer.Default(),
			src:     syncSrc("impl"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runScratchAt(t, scratchOptions{pkgPath: tc.pkgPath, imp: tc.imp}, tc.src)
			if len(got) != 0 {
				t.Fatalf("diagnostics = %v, want none for %s", got, tc.pkgPath)
			}
		})
	}
}

// TestHooksPurity_NibWorkerNestedDomainAndTurnrtSubpkg proves deeply nested
// worker domain packages stay in scope and turnrt subpackages stay blocked.
func TestHooksPurity_NibWorkerNestedDomainAndTurnrtSubpkg(t *testing.T) {
	const deep = "github.com/lonegunmanb/sofa/nib/worker/sub/deep/domain"
	got := runScratchAt(t, scratchOptions{pkgPath: deep, imp: importer.Default()},
		"package domain\n\nimport \"sync\"\n\nvar _ sync.Mutex\n")
	if len(got) != 1 || !strings.HasPrefix(got[0].msg, "[HP001]") {
		t.Fatalf("diagnostics = %v, want one HP001 for nested domain", got)
	}

	got = runScratchAt(t, scratchOptions{pkgPath: deep, imp: fakeImporter{}},
		"package domain\n\nimport _ \"github.com/lonegunmanb/sofa/nib/turnrt/sub\"\n")
	if len(got) != 1 || !strings.HasPrefix(got[0].msg, "[HP002]") {
		t.Fatalf("diagnostics = %v, want one HP002 for turnrt subpackage", got)
	}
}

// TestHooksPurity_NibWorkerDomainBlocksUnsafeReflectAndNet proves escape-hatch
// imports are blocked in worker domain packages.
func TestHooksPurity_NibWorkerDomainBlocksUnsafeReflectAndNet(t *testing.T) {
	const pkgPath = "github.com/lonegunmanb/sofa/nib/worker/gen/sec/domain"
	for _, imp := range []string{"unsafe", "reflect", "net/http", "os/exec"} {
		t.Run(imp, func(t *testing.T) {
			src := "package domain\n\nimport _ \"" + imp + "\"\n"
			got := runScratchAt(t, scratchOptions{pkgPath: pkgPath, imp: importer.Default()}, src)
			if len(got) != 1 {
				t.Fatalf("diagnostics = %v, want one HP002 for %s", got, imp)
			}
			want := fmt.Sprintf("[HP002] forbidden I/O or runtime SDK import %q", imp)
			if !strings.HasPrefix(got[0].msg, want) {
				t.Fatalf("diagnostic = %q, want prefix %q", got[0].msg, want)
			}
		})
	}
}
