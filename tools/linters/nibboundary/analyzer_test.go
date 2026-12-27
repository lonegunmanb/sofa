package nibboundary_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"

	"github.com/lonegunmanb/sofa/tools/linters/nibboundary"
)

// nib002MessageFormat freezes the [NIB002] diagnostic format from design doc
// Section 2.3. Tests compare the full rendered message, not a substring.
const nib002MessageFormat = "[NIB002] nib package must remain HCL/DAG-agnostic and must not import %q | FIX: move HCL/cty schema or evaluation logic to sofa/internal/ and pass pure Go DTOs or json.RawMessage into nib/."

type fakeImporter struct{}

func (fakeImporter) Import(path string) (*types.Package, error) {
	return types.NewPackage(path, "fake"), nil
}

func runOnSource(t *testing.T, pkgPath, src string) []string {
	t.Helper()
	return runOnNamedSource(t, "sample.go", pkgPath, src)
}

func runOnNamedSource(t *testing.T, filename, pkgPath, src string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse source: %v", err)
	}
	pkgName := file.Name.Name
	pkg := types.NewPackage(pkgPath, pkgName)
	info := &types.Info{
		Types: make(map[ast.Expr]types.TypeAndValue),
		Defs:  make(map[*ast.Ident]types.Object),
		Uses:  make(map[*ast.Ident]types.Object),
	}
	cfg := types.Config{Importer: fakeImporter{}}
	if _, err := cfg.Check(pkgPath, fset, []*ast.File{file}, info); err != nil {
		t.Fatalf("type-check %s: %v", pkgPath, err)
	}

	var diags []string
	pass := &analysis.Pass{
		Analyzer:  nibboundary.Analyzer,
		Fset:      fset,
		Files:     []*ast.File{file},
		Pkg:       pkg,
		TypesInfo: info,
		Report: func(d analysis.Diagnostic) {
			diags = append(diags, d.Message)
		},
	}
	if _, err := nibboundary.Analyzer.Run(pass); err != nil {
		t.Fatalf("analyzer run failed: %v", err)
	}
	return diags
}

const nib004MessageFormat = "[NIB004] nib/session must remain sofa-QC-domain agnostic: forbidden %s %q | FIX: move sofa QC/negotiation policy to internal/session and inject it through SessionPolicy, LockedPhasePolicy, HandoffPolicy, or ExemptProtocolTools."

func TestNibBoundary_RejectsForbiddenImports(t *testing.T) {
	cases := []struct {
		name       string
		pkgPath    string
		pkgName    string
		importPath string
	}{
		{
			name:       "root nib imports sofa internal",
			pkgPath:    "github.com/lonegunmanb/sofa/nib",
			pkgName:    "nib",
			importPath: "github.com/lonegunmanb/sofa/internal/git",
		},
		{
			name:       "subpackage imports sofa internal",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/actor/node",
			pkgName:    "node",
			importPath: "github.com/lonegunmanb/sofa/internal/actor/merge",
		},
		{
			name:       "external test package in nib imports sofa internal",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/actor/node_test",
			pkgName:    "node_test",
			importPath: "github.com/lonegunmanb/sofa/internal/worker/runner",
		},
		{
			name:       "root nib_test imports sofa internal",
			pkgPath:    "github.com/lonegunmanb/sofa/nib_test",
			pkgName:    "nib_test",
			importPath: "github.com/lonegunmanb/sofa/internal/plan",
		},
		{
			name:       "nib imports sofa cmd",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/server",
			pkgName:    "server",
			importPath: "github.com/lonegunmanb/sofa/cmd/sofa",
		},
		{
			name:       "nib imports sofa tools",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/actorrt",
			pkgName:    "actorrt",
			importPath: "github.com/lonegunmanb/sofa/tools/linters/hookspurity",
		},
		{
			name:       "nib/internal subpackage imports sofa internal",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/internal/helper",
			pkgName:    "helper",
			importPath: "github.com/lonegunmanb/sofa/internal/blob",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := fmt.Sprintf("package %s\n\nimport _ %q\n", tc.pkgName, tc.importPath)
			diags := runOnSource(t, tc.pkgPath, src)
			if len(diags) != 1 {
				t.Fatalf("expected 1 diagnostic, got %d: %v", len(diags), diags)
			}
			if !strings.Contains(diags[0], "[NIB001]") || !strings.Contains(diags[0], tc.importPath) {
				t.Fatalf("unexpected diagnostic: %s", diags[0])
			}
		})
	}
}

func TestNibBoundary_AllowsValidImportsAndIgnoresNonNibPackages(t *testing.T) {
	cases := []struct {
		name       string
		pkgPath    string
		pkgName    string
		importPath string
	}{
		{
			name:       "nib imports sibling nib package",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/actor/node",
			pkgName:    "node",
			importPath: "github.com/lonegunmanb/sofa/nib/blob",
		},
		{
			name:       "nib imports nib/internal package",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/actor/node",
			pkgName:    "node",
			importPath: "github.com/lonegunmanb/sofa/nib/internal/wire",
		},
		{
			name:       "nib imports relocated nib pkg package",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/harness",
			pkgName:    "harness",
			importPath: "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1",
		},
		{
			name:       "nib imports external nib sdk module",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/harness",
			pkgName:    "harness",
			importPath: "github.com/lonegunmanb/nib/sdk/go",
		},
		{
			name:       "nib imports stdlib",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/blob",
			pkgName:    "blob",
			importPath: "context",
		},
		{
			name:       "nib imports third-party module",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/daprhost",
			pkgName:    "daprhost",
			importPath: "github.com/dapr/go-sdk/actor",
		},
		{
			name:       "sofa internal package importing sofa internal is ignored",
			pkgPath:    "github.com/lonegunmanb/sofa/internal/actor/run",
			pkgName:    "run",
			importPath: "github.com/lonegunmanb/sofa/internal/git",
		},
		{
			name:       "sofa internal package named nib is not treated as top-level nib",
			pkgPath:    "github.com/lonegunmanb/sofa/internal/foo/nib",
			pkgName:    "nib",
			importPath: "github.com/lonegunmanb/sofa/internal/git",
		},
		{
			name:       "nib imports encoding json stdlib",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/blob",
			pkgName:    "blob",
			importPath: "encoding/json",
		},
		{
			name:       "prefix boundary does not flag hclog",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/daprhost",
			pkgName:    "daprhost",
			importPath: "github.com/hashicorp/hclog",
		},
		{
			name:       "prefix boundary does not flag golden pages module",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/daprhost",
			pkgName:    "daprhost",
			importPath: "github.com/lonegunmanb/goldenpages",
		},
		{
			name:       "sofa internal package may import hcl",
			pkgPath:    "github.com/lonegunmanb/sofa/internal/plan",
			pkgName:    "plan",
			importPath: "github.com/hashicorp/hcl/v2",
		},
		{
			name:       "sofa internal package may import golden",
			pkgPath:    "github.com/lonegunmanb/sofa/internal/plan",
			pkgName:    "plan",
			importPath: "github.com/lonegunmanb/golden",
		},
		{
			name:       "sofa internal package may import cty",
			pkgPath:    "github.com/lonegunmanb/sofa/internal/spec",
			pkgName:    "spec",
			importPath: "github.com/zclconf/go-cty/cty",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := fmt.Sprintf("package %s\n\nimport _ %q\n", tc.pkgName, tc.importPath)
			diags := runOnSource(t, tc.pkgPath, src)
			if len(diags) != 0 {
				t.Fatalf("expected 0 diagnostics, got %d: %v", len(diags), diags)
			}
		})
	}
}

const nib003MessageFormat = "[NIB003] nib package must be standalone and must not import non-nib sofa package %q | FIX: move shared types/helpers into nib/ (including nib/pkg/...); nib/ may only import packages under github.com/lonegunmanb/sofa/nib/."

func TestNibBoundary_RejectsNIB003OuterSofaImports(t *testing.T) {
	cases := []struct {
		name       string
		pkgPath    string
		pkgName    string
		importPath string
	}{
		{
			name:       "nib imports public sofa pkg package",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/harness/runtime",
			pkgName:    "runtime",
			importPath: "github.com/lonegunmanb/sofa/pkg/harnessplugin",
		},
		{
			name:       "external nib test package imports sofa pkg executor pb",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/worker/executor/process_test",
			pkgName:    "process_test",
			importPath: "github.com/lonegunmanb/sofa/pkg/nibexecutor/v1",
		},
		{
			name:       "nib imports bare sofa module root",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/blob",
			pkgName:    "blob",
			importPath: "github.com/lonegunmanb/sofa",
		},
		{
			name:       "nib imports sofa top-level non-nib package",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/blob",
			pkgName:    "blob",
			importPath: "github.com/lonegunmanb/sofa/examples",
		},
		{
			name:       "fixture prefix nib imports sofa pkg package",
			pkgPath:    "sofa/nib/blob",
			pkgName:    "blob",
			importPath: "sofa/pkg/grpcutf8",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := fmt.Sprintf("package %s\n\nimport _ %q\n", tc.pkgName, tc.importPath)
			diags := runOnSource(t, tc.pkgPath, src)
			if len(diags) != 1 {
				t.Fatalf("expected 1 diagnostic, got %d: %v", len(diags), diags)
			}
			if got, want := diags[0], fmt.Sprintf(nib003MessageFormat, tc.importPath); got != want {
				t.Fatalf("unexpected diagnostic:\n got: %s\nwant: %s", got, want)
			}
		})
	}
}

func TestNibBoundary_RejectsHCLDAGImports(t *testing.T) {
	cases := []struct {
		name       string
		pkgPath    string
		pkgName    string
		importPath string
	}{
		{
			name:       "nib imports golden",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/plan",
			pkgName:    "plan",
			importPath: "github.com/lonegunmanb/golden",
		},
		{
			name:       "nib imports hcl v2",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/config",
			pkgName:    "config",
			importPath: "github.com/hashicorp/hcl/v2",
		},
		{
			name:       "nib imports hcl parse subpackage",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/config",
			pkgName:    "config",
			importPath: "github.com/hashicorp/hcl/v2/hclparse",
		},
		{
			name:       "nib imports cty",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/spec",
			pkgName:    "spec",
			importPath: "github.com/zclconf/go-cty/cty",
		},
		{
			name:       "nib imports cty json subpackage",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/artifact",
			pkgName:    "artifact",
			importPath: "github.com/zclconf/go-cty/cty/json",
		},
		{
			name:       "external test package in nib imports cty",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/harness/runtime_test",
			pkgName:    "runtime_test",
			importPath: "github.com/zclconf/go-cty/cty",
		},
		{
			name:       "nib/internal subpackage imports golden",
			pkgPath:    "github.com/lonegunmanb/sofa/nib/internal/loader",
			pkgName:    "loader",
			importPath: "github.com/lonegunmanb/golden",
		},
		{
			name:       "root nib_test imports hcl",
			pkgPath:    "github.com/lonegunmanb/sofa/nib_test",
			pkgName:    "nib_test",
			importPath: "github.com/hashicorp/hcl/v2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := fmt.Sprintf("package %s\n\nimport _ %q\n", tc.pkgName, tc.importPath)
			diags := runOnSource(t, tc.pkgPath, src)
			want := fmt.Sprintf(nib002MessageFormat, tc.importPath)
			if len(diags) != 1 || diags[0] != want {
				t.Fatalf("expected exactly %q, got %v", want, diags)
			}
		})
	}
}

func TestNibBoundary_ReportsNIB001AndNIB002Independently(t *testing.T) {
	src := "package node\n\nimport (\n\t_ \"github.com/lonegunmanb/sofa/internal/plan\"\n\t_ \"github.com/hashicorp/hcl/v2\"\n)\n"
	diags := runOnSource(t, "github.com/lonegunmanb/sofa/nib/actor/node", src)
	if len(diags) != 2 {
		t.Fatalf("expected 2 diagnostics, got %d: %v", len(diags), diags)
	}
	if !strings.Contains(diags[0], "[NIB001]") {
		t.Fatalf("expected first diagnostic to be [NIB001], got %q", diags[0])
	}
	wantNIB002 := fmt.Sprintf(nib002MessageFormat, "github.com/hashicorp/hcl/v2")
	if diags[1] != wantNIB002 {
		t.Fatalf("expected second diagnostic %q, got %q", wantNIB002, diags[1])
	}
}

func TestNibBoundary_NIB002TestdataFixtures(t *testing.T) {
	cases := []struct {
		name      string
		pkgPath   string
		fixture   string
		wantDiags []string
	}{
		{
			name:      "fixture imports hcl directly",
			pkgPath:   "github.com/lonegunmanb/sofa/nib/fixture/hcldirect",
			fixture:   filepath.Join("testdata", "src", "nib_hcl_direct", "imports.go.txt"),
			wantDiags: []string{fmt.Sprintf(nib002MessageFormat, "github.com/hashicorp/hcl/v2")},
		},
		{
			name:      "fixture imports cty json subpackage",
			pkgPath:   "github.com/lonegunmanb/sofa/nib/fixture/ctyjson",
			fixture:   filepath.Join("testdata", "src", "nib_cty_json", "imports.go.txt"),
			wantDiags: []string{fmt.Sprintf(nib002MessageFormat, "github.com/zclconf/go-cty/cty/json")},
		},
		{
			name:      "fixture imports only allowed packages",
			pkgPath:   "github.com/lonegunmanb/sofa/nib/fixture/allowed",
			fixture:   filepath.Join("testdata", "src", "nib_allowed", "imports.go.txt"),
			wantDiags: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(tc.fixture)
			if err != nil {
				t.Fatalf("read fixture %s: %v", tc.fixture, err)
			}
			diags := runOnSource(t, tc.pkgPath, string(raw))
			if len(diags) != len(tc.wantDiags) {
				t.Fatalf("expected %d diagnostics, got %d: %v", len(tc.wantDiags), len(diags), diags)
			}
			for i, want := range tc.wantDiags {
				if diags[i] != want {
					t.Fatalf("diagnostic %d: expected %q, got %q", i, want, diags[i])
				}
			}
		})
	}
}

func TestNibBoundary_NIB004RejectsSofaQCDomainLeakageInNibSession(t *testing.T) {
	cases := []struct {
		name   string
		source string
		kind   string
		rule   string
	}{
		{
			name:   "hardcoded sofa_qc tool name",
			source: `package session; const tool = "sofa_qc_respond_review"`,
			kind:   "string literal",
			rule:   "sofa QC tool namespace",
		},
		{
			name:   "sofa arbitrator tool name",
			source: `package session; const tool = "sofa_arbitrator_submit_opinion"`,
			kind:   "string literal",
			rule:   "sofa arbitration tool namespace",
		},
		{
			name:   "expert1 role literal",
			source: `package session; const role = "expert1"`,
			kind:   "string literal",
			rule:   "expert role literal",
		},
		{
			name:   "expert2 role literal",
			source: `package session; const role = "expert2"`,
			kind:   "string literal",
			rule:   "expert role literal",
		},
		{
			name:   "negotiation denial reason identifier",
			source: `package session; func NegotiationToolLockDenialReason() string { return "" }`,
			kind:   "identifier",
			rule:   "negotiation domain identifier",
		},
		{
			name:   "host tool negotiation identifier",
			source: `package session; type Config struct { HostToolNegotiation bool }`,
			kind:   "identifier",
			rule:   "negotiation domain identifier",
		},
		{
			name:   "negotiation only config flag",
			source: `package session; type Config struct { NegotiationOnly bool }`,
			kind:   "identifier",
			rule:   "negotiation domain identifier",
		},
		{
			name:   "set negotiation only setter",
			source: `package session; func SetNegotiationOnly(bool) {}`,
			kind:   "identifier",
			rule:   "negotiation domain identifier",
		},
		{
			name:   "qc handoff identifier",
			source: `package session; func qcHandoffGraceExhausted() {}`,
			kind:   "identifier",
			rule:   "QC handoff symbol",
		},
		{
			name:   "qc list issues identifier",
			source: `package session; func SetQCListIssuesAvailable(string) {}`,
			kind:   "identifier",
			rule:   "QC list-issues symbol",
		},
		{
			name:   "qc completed literal",
			source: `package session; const status = "qc_completed"`,
			kind:   "string literal",
			rule:   "QC completed outcome",
		},
		{
			name:   "qc canonical target identifier",
			source: `package session; const QCCanonicalArtifactsTarget = ".sofa/artifacts"`,
			kind:   "identifier",
			rule:   "QC canonical path symbol",
		},
		{
			name:   "qc role helper identifier",
			source: `package session; func isReadOnlyQCSessionRole(string) bool { return false }`,
			kind:   "identifier",
			rule:   "QC role helper",
		},
		{
			name:   "qc comment",
			source: `package session; // QC handoff guidance`,
			kind:   "comment",
			rule:   "standalone QC token",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diags := runOnSource(t, "github.com/lonegunmanb/sofa/nib/session", tc.source)
			if len(diags) != 1 {
				t.Fatalf("expected 1 diagnostic, got %d: %v", len(diags), diags)
			}
			want := fmt.Sprintf(nib004MessageFormat, tc.kind, tc.rule)
			if diags[0] != want {
				t.Fatalf("unexpected diagnostic:\n got: %s\nwant: %s", diags[0], want)
			}
		})
	}
}

func TestNibBoundary_NIB004AllowsGenericSessionPolicyAndArbitratorWireContract(t *testing.T) {
	src := `package session

type SessionPolicy struct {
	ExemptProtocolTools []string
	LockedPhase         *LockedPhasePolicy
	Handoff             *HandoffPolicy
}

type LockedPhasePolicy struct {
	AllowedHostTools []string
	DenialReason     string
}

type HandoffPolicy struct {
	GraceExhaustedReason  string
	CheckpointReadyReason string
}

type ArbitratorOpinion struct {
	Verdict string
}

// protocol negotiation is a transport concern, not a sofa domain term.
const handshakePhase = "protocol negotiation"

const CanonicalArtifactsTarget = ".sofa/artifacts"

const (
	ArbitratorVerdictOverruleQC = "overrule_qc"
	ArbitratorVerdictUpholdQC   = "uphold_qc"
)
`
	diags := runOnSource(t, "github.com/lonegunmanb/sofa/nib/session", src)
	if len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics, got %d: %v", len(diags), diags)
	}
}

func TestNibBoundary_NIB004SkipsNibSessionTestFiles(t *testing.T) {
	src := `package session

const tool = "sofa_qc_respond_review"
`
	diags := runOnNamedSource(t, "domain_agnostic_test.go", "github.com/lonegunmanb/sofa/nib/session", src)
	if len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics for _test.go, got %d: %v", len(diags), diags)
	}
}
