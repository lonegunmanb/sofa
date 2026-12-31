package nibboundary_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"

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
	return runOnNamedSourceWithAnalyzer(t, nibboundary.Analyzer, filename, pkgPath, src)
}

func runOnNamedSourceWithAnalyzer(t *testing.T, analyzer *analysis.Analyzer, filename, pkgPath, src string) []string {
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
		Analyzer:  analyzer,
		Fset:      fset,
		Files:     []*ast.File{file},
		Pkg:       pkg,
		TypesInfo: info,
		Report: func(d analysis.Diagnostic) {
			diags = append(diags, d.Message)
		},
	}
	if _, err := analyzer.Run(pass); err != nil {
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
			source: `package session; const tool = "` + "sofa_" + "arbi" + "trator_submit_opinion" + `"`,
			kind:   "string literal",
			rule:   "sofa arbitration tool namespace",
		},
		{
			name:   "expert1 role literal",
			source: `package session; const role = "` + "expert" + "1" + `"`,
			kind:   "string literal",
			rule:   "expert role literal",
		},
		{
			name:   "expert2 role literal",
			source: `package session; const role = "` + "expert" + "2" + `"`,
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

// TestNibBoundary_NIB004RetiredArbitratorDetectors covers the frozen negative
// purity rules after the live duo-review feature was removed: the retired tool
// namespace and expert roles stay rejected while generic reviewer roles pass.
func TestNibBoundary_NIB004RetiredArbitratorDetectors(t *testing.T) {
	const pkgPath = "github.com/lonegunmanb/sofa/nib/session"
	retiredCases := []struct {
		name   string
		source string
		rule   string
	}{
		{
			name:   "sofa arbitrator tool namespace",
			source: `package session; const tool = "` + "sofa_" + "arbi" + "trator_submit_opinion" + `"`,
			rule:   "sofa arbitration tool namespace",
		},
		{
			name:   "expert1 role literal",
			source: `package session; const role = "` + "expert" + "1" + `"`,
			rule:   "expert role literal",
		},
		{
			name:   "expert2 role literal",
			source: `package session; const role = "` + "expert" + "2" + `"`,
			rule:   "expert role literal",
		},
	}
	for _, tc := range retiredCases {
		t.Run(tc.name, func(t *testing.T) {
			diags := runOnSource(t, pkgPath, tc.source)
			if len(diags) != 1 {
				t.Fatalf("expected 1 diagnostic, got %d: %v", len(diags), diags)
			}
			want := fmt.Sprintf(nib004MessageFormat, "string literal", tc.rule)
			if diags[0] != want {
				t.Fatalf("unexpected diagnostic:\n got: %s\nwant: %s", diags[0], want)
			}
		})
	}
	generic := `package session
const reviewer = "reviewer"
const reviewerOne = "reviewer1"
const reviewerTwo = "reviewer2"
const peerReviewer = "peer_reviewer"
type ReviewerRole struct {
	Primary   string
	Secondary string
}
`
	if diags := runOnSource(t, pkgPath, generic); len(diags) != 0 {
		t.Fatalf("generic reviewer roles must pass, got %d: %v", len(diags), diags)
	}
}

func TestNibBoundary_NIB004AllowsGenericSessionPolicyAndWireContract(t *testing.T) {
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

// protocol negotiation is a transport concern, not a sofa domain term.
const handshakePhase = "protocol negotiation"

const CanonicalArtifactsTarget = ".sofa/artifacts"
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

const (
	nib004DomainStringFormat = "[NIB004] nib package must remain sofa-domain agnostic: forbidden sofa-specific string literal %q (%s) | FIX: use nib-neutral naming or inject domain prefixes/branding via configuration."
	nib004DomainIdentFormat  = "[NIB004] nib package must remain sofa-domain agnostic: forbidden sofa-branded exported %s %q | FIX: rename it to a nib-neutral name or inject domain prefixes via configuration."
)

func TestNibBoundary_NIB004DomainStringRules(t *testing.T) {
	type wantDiag struct {
		token string
		rule  string
	}
	const (
		envRule   = "SOFA_ environment variable prefix"
		dotRule   = "sofa. PubSub/event/topic prefix"
		slashRule = "sofa/ Git ref prefix"
		mountRule = "/.sofa/ container mount/IPC path prefix"
	)
	cases := []struct {
		name string
		src  string
		want []wantDiag
	}{
		{
			name: "SOFA underscore env prefix",
			src:  "package foo\n\nconst token = \"SOFA_API_TOKEN\"\n",
			want: []wantDiag{{"SOFA_API_TOKEN", envRule}},
		},
		{
			name: "SOFA underscore prefix after space",
			src:  "package foo\n\nconst token = \"prefix SOFA_FOO\"\n",
			want: []wantDiag{{"SOFA_FOO", envRule}},
		},
		{
			name: "SOFA underscore bare prefix",
			src:  "package foo\n\nconst token = \"SOFA_\"\n",
			want: []wantDiag{{"SOFA_", envRule}},
		},
		{
			name: "SOFA underscore embedded in identifier is ignored",
			src:  "package foo\n\nconst token = \"XSOFA_API_TOKEN\"\n",
			want: nil,
		},
		{
			name: "sofa dot topic prefix",
			src:  "package foo\n\nconst topic = \"sofa.worker.events\"\n",
			want: []wantDiag{{"sofa.worker.events", dotRule}},
		},
		{
			name: "sofa dot prefix after colon",
			src:  "package foo\n\nconst topic = \"dapr:sofa.node.sidecar\"\n",
			want: []wantDiag{{"sofa.node.sidecar", dotRule}},
		},
		{
			name: "sofa dot bare prefix",
			src:  "package foo\n\nconst topic = \"sofa.\"\n",
			want: []wantDiag{{"sofa.", dotRule}},
		},
		{
			name: "sofa slash base ref",
			src:  "package foo\n\nconst ref = \"sofa/base\"\n",
			want: []wantDiag{{"sofa/base", slashRule}},
		},
		{
			name: "sofa slash ref after refs heads",
			src:  "package foo\n\nconst ref = \"refs/heads/sofa/feature-x\"\n",
			want: []wantDiag{{"sofa/feature-x", slashRule}},
		},
		{
			name: "sofa slash bare prefix",
			src:  "package foo\n\nconst ref = \"sofa/\"\n",
			want: []wantDiag{{"sofa/", slashRule}},
		},
		{
			name: "sofa slash import module path excluded",
			src:  "package foo\n\nconst mod = \"github.com/lonegunmanb/sofa/nib/blob\"\n",
			want: nil,
		},
		{
			name: "sofa package root bare path excluded",
			src:  "package foo\n\nconst mod = \"sofa/nib\"\n",
			want: nil,
		},
		{
			name: "sofa package root with subpath excluded",
			src:  "package foo\n\nconst mod = \"sofa/pkg/foo\"\n",
			want: nil,
		},
		{
			name: "sofa internal package path excluded",
			src:  "package foo\n\nconst mod = \"sofa/internal/plan\"\n",
			want: nil,
		},
		{
			name: "sofa cmd package path excluded",
			src:  "package foo\n\nconst mod = \"sofa/cmd/sofa\"\n",
			want: nil,
		},
		{
			name: "sofa tools package path excluded",
			src:  "package foo\n\nconst mod = \"sofa/tools/linter\"\n",
			want: nil,
		},
		{
			name: "sofa slash mixed import and ref flags only ref",
			src:  "package foo\n\nconst mixed = \"github.com/lonegunmanb/sofa/nib/blob sofa/feature-x\"\n",
			want: []wantDiag{{"sofa/feature-x", slashRule}},
		},
		{
			name: "sofa slash https module url excluded",
			src:  "package foo\n\nconst mod = \"https://github.com/lonegunmanb/sofa/nib/blob\"\n",
			want: nil,
		},
		{
			name: "sofa slash nested module path excluded",
			src:  "package foo\n\nconst mod = \"github.com/example/org/sofa/base\"\n",
			want: nil,
		},
		{
			name: "sofa slash example domain path excluded",
			src:  "package foo\n\nconst mod = \"example.com/org/sofa/base\"\n",
			want: nil,
		},
		{
			name: "sofa package fragment excluded",
			src:  "package foo\n\nconst mod = \"unmanb/sofa/nib/pkg/nibexecutor/\"\n",
			want: nil,
		},
		{
			name: "sofa slash after underscore boundary ignored",
			src:  "package foo\n\nconst ref = \"my_sofa/base\"\n",
			want: nil,
		},
		{
			name: "sofa slash after hyphen boundary ignored",
			src:  "package foo\n\nconst ref = \"my-sofa/base\"\n",
			want: nil,
		},
		{
			name: "sofa dot inside domain ignored",
			src:  "package foo\n\nconst host = \"foo.sofa.bar\"\n",
			want: nil,
		},
		{
			name: "double slash dot sofa mount path",
			src:  "package foo\n\nconst mount = \"/.sofa/artifacts\"\n",
			want: []wantDiag{{"/.sofa/artifacts", mountRule}},
		},
		{
			name: "double slash dot sofa raw literal",
			src:  "package foo\n\nconst mount = `/.sofa/rw`\n",
			want: []wantDiag{{"/.sofa/rw", mountRule}},
		},
		{
			name: "double slash dot sofa bare prefix",
			src:  "package foo\n\nconst mount = \"/.sofa/\"\n",
			want: []wantDiag{{"/.sofa/", mountRule}},
		},
		{
			name: "escaped string literal is unquoted before matching",
			src:  "package foo\n\nconst token = \"\\x53OFA_ESCAPED_TOKEN\"\n",
			want: []wantDiag{{"SOFA_ESCAPED_TOKEN", envRule}},
		},
		{
			name: "multiple tokens in one literal",
			src:  "package foo\n\nconst mixed = \"SOFA_A sofa.b /.sofa/c\"\n",
			want: []wantDiag{{"SOFA_A", envRule}, {"sofa.b", dotRule}, {"/.sofa/c", mountRule}},
		},
		{
			name: "neutral nib and unspecified prefix strings",
			src: "package foo\n\nconst (\n" +
				"\tmodulePath = \"github.com/lonegunmanb/sofa/nib/blob\"\n" +
				"\tmoduleRoot = \"github.com/lonegunmanb/sofa/nib\"\n" +
				"\touterModulePath = \"github.com/lonegunmanb/sofa/pkg/foo\"\n" +
				"\tmoduleURL = \"https://github.com/lonegunmanb/sofa/nib/blob\"\n" +
				"\tpackageRoot = \"sofa/nib\"\n" +
				"\tnestedModulePath = \"github.com/example/org/sofa/base\"\n" +
				"\texampleModulePath = \"example.com/org/sofa/base\"\n" +
				"\tprotoFragment = \"unmanb/sofa/nib/pkg/nibexecutor/\"\n" +
				"\tnibTopic = \"nib.worker.events\"\n" +
				"\tnibRef = \"nib/base\"\n" +
				"\tnibMount = \"/.nib/artifacts\"\n" +
				"\tlowercaseEnv = \"sofa_api_token\"\n" +
				"\tboundaryUnderscore = \"my_sofa/base\"\n" +
				"\tboundaryHyphen = \"my-sofa/base\"\n" +
				"\tdomainLike = \"foo.sofa.bar\"\n" +
				"\tbareSofa = \"sofa\"\n" +
				")\n",
			want: nil,
		},
		{
			name: "import spec is excluded",
			src:  "package foo\n\nimport _ \"sofa/nib/neutral\"\n",
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diags := runOnSource(t, "github.com/lonegunmanb/sofa/nib/foo", tc.src)
			if len(diags) != len(tc.want) {
				t.Fatalf("expected %d diagnostics, got %d: %v", len(tc.want), len(diags), diags)
			}
			for i, want := range tc.want {
				msg := fmt.Sprintf(nib004DomainStringFormat, want.token, want.rule)
				if diags[i] != msg {
					t.Fatalf("diagnostic %d:\n got: %s\nwant: %s", i, diags[i], msg)
				}
			}
		})
	}
}

func TestNibBoundary_NIB004DomainExportedIdentifiers(t *testing.T) {
	type wantDiag struct {
		kind string
		name string
	}
	cases := []struct {
		name string
		src  string
		want []wantDiag
	}{
		{
			name: "exported type prefix",
			src:  "package foo\n\ntype SofaConfig struct{}\n",
			want: []wantDiag{{"type", "SofaConfig"}},
		},
		{
			name: "exported type suffix",
			src:  "package foo\n\ntype FooSofa struct{}\n",
			want: []wantDiag{{"type", "FooSofa"}},
		},
		{
			name: "exported const all caps",
			src:  "package foo\n\nconst SOFAEnv = \"x\"\n",
			want: []wantDiag{{"const", "SOFAEnv"}},
		},
		{
			name: "exported const suffixed symbol",
			src:  "package foo\n\nconst ToolSofaCheckpoint = \"sofa_checkpoint\"\n",
			want: []wantDiag{{"const", "ToolSofaCheckpoint"}},
		},
		{
			name: "exported var camel case",
			src:  "package foo\n\nvar DefaultSofaDir = \"/tmp\"\n",
			want: []wantDiag{{"var", "DefaultSofaDir"}},
		},
		{
			name: "exported func prefix",
			src:  "package foo\n\nfunc SofaHelper() {}\n",
			want: []wantDiag{{"func", "SofaHelper"}},
		},
		{
			name: "exported method",
			src:  "package foo\n\ntype Holder struct{}\n\nfunc (Holder) SofaMethod() {}\n",
			want: []wantDiag{{"method", "SofaMethod"}},
		},
		{
			name: "exported struct fields",
			src:  "package foo\n\ntype Holder struct {\n\tSofaField string\n\tFooSofa int\n}\n",
			want: []wantDiag{{"field", "SofaField"}, {"field", "FooSofa"}},
		},
		{
			name: "exported interface methods",
			src:  "package foo\n\ntype Service interface {\n\tSofaCall()\n\tNibCall()\n}\n",
			want: []wantDiag{{"method", "SofaCall"}},
		},
		{
			name: "embedded exported struct fields",
			src:  "package foo\n\ntype SofaEmbedded struct{}\n\ntype Holder struct {\n\tSofaEmbedded\n}\n\ntype PtrHolder struct {\n\t*SofaEmbedded\n}\n",
			want: []wantDiag{{"type", "SofaEmbedded"}, {"field", "SofaEmbedded"}, {"field", "SofaEmbedded"}},
		},
		{
			name: "exported all caps type",
			src:  "package foo\n\ntype SOFA struct{}\n",
			want: []wantDiag{{"type", "SOFA"}},
		},
		{
			name: "word boundary and unexported identifiers allowed",
			src: "package foo\n\n" +
				"type Sofas struct{}\n\n" +
				"type sofaInternal struct {\n\tsofaField string\n}\n\n" +
				"func sofaHelper() {}\n\n" +
				"const sofaConst = 1\n\n" +
				"var sofaVar = 1\n",
			want: nil,
		},
		{
			name: "function-local declarations are not exported",
			src: "package foo\n\n" +
				"func holder() {\n" +
				"\ttype SofaLocal struct{}\n" +
				"\tconst SOFAConst = 1\n" +
				"\tvar SOFAVar = 1\n" +
				"\t_ = SofaLocal{}\n" +
				"\t_ = SOFAConst\n" +
				"\t_ = SOFAVar\n" +
				"}\n",
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diags := runOnSource(t, "github.com/lonegunmanb/sofa/nib/foo", tc.src)
			if len(diags) != len(tc.want) {
				t.Fatalf("expected %d diagnostics, got %d: %v", len(tc.want), len(diags), diags)
			}
			for i, want := range tc.want {
				msg := fmt.Sprintf(nib004DomainIdentFormat, want.kind, want.name)
				if diags[i] != msg {
					t.Fatalf("diagnostic %d:\n got: %s\nwant: %s", i, diags[i], msg)
				}
			}
		})
	}
}

func TestNibBoundary_NIB004DomainScopeAndTestSkipping(t *testing.T) {
	const violatingSrc = "package foo\n\nconst token = \"SOFA_API_TOKEN\"\n"

	t.Run("non-nib package ignored", func(t *testing.T) {
		diags := runOnSource(t, "github.com/lonegunmanb/sofa/internal/foo", violatingSrc)
		if len(diags) != 0 {
			t.Fatalf("expected 0 diagnostics, got %d: %v", len(diags), diags)
		}
	})
	t.Run("nib production file flagged", func(t *testing.T) {
		diags := runOnSource(t, "github.com/lonegunmanb/sofa/nib/foo", violatingSrc)
		if len(diags) != 1 {
			t.Fatalf("expected 1 diagnostic, got %d: %v", len(diags), diags)
		}
	})
	t.Run("nib test file skipped", func(t *testing.T) {
		diags := runOnNamedSource(t, "foo_test.go", "github.com/lonegunmanb/sofa/nib/foo", violatingSrc)
		if len(diags) != 0 {
			t.Fatalf("expected 0 diagnostics, got %d: %v", len(diags), diags)
		}
	})
	t.Run("nib _test package skipped", func(t *testing.T) {
		src := "package foo_test\n\nconst token = \"SOFA_API_TOKEN\"\n"
		diags := runOnNamedSource(t, "compat.go", "github.com/lonegunmanb/sofa/nib/foo_test", src)
		if len(diags) != 0 {
			t.Fatalf("expected 0 diagnostics, got %d: %v", len(diags), diags)
		}
	})
	t.Run("nib _test package name skipped", func(t *testing.T) {
		src := "package foo_test\n\nconst token = \"SOFA_API_TOKEN\"\n"
		diags := runOnNamedSource(t, "compat.go", "github.com/lonegunmanb/sofa/nib/foo", src)
		if len(diags) != 0 {
			t.Fatalf("expected 0 diagnostics, got %d: %v", len(diags), diags)
		}
	})
	t.Run("nib001 still reports on test files", func(t *testing.T) {
		src := "package foo\n\nimport _ \"github.com/lonegunmanb/sofa/internal/plan\"\n\nconst token = \"SOFA_API_TOKEN\"\n"
		diags := runOnNamedSource(t, "foo_test.go", "github.com/lonegunmanb/sofa/nib/foo", src)
		if len(diags) != 1 || !strings.Contains(diags[0], "[NIB001]") {
			t.Fatalf("expected one NIB001 diagnostic, got %d: %v", len(diags), diags)
		}
	})
	t.Run("nib004 runs alongside existing import rules", func(t *testing.T) {
		src := "package foo\n\nimport _ \"github.com/lonegunmanb/sofa/internal/plan\"\n\nconst token = \"SOFA_API_TOKEN\"\n"
		diags := runOnSource(t, "github.com/lonegunmanb/sofa/nib/foo", src)
		if len(diags) != 2 {
			t.Fatalf("expected 2 diagnostics, got %d: %v", len(diags), diags)
		}
		if !strings.Contains(diags[0], "[NIB001]") {
			t.Fatalf("expected first diagnostic to be NIB001, got %q", diags[0])
		}
		want := fmt.Sprintf(nib004DomainStringFormat, "SOFA_API_TOKEN", "SOFA_ environment variable prefix")
		if diags[1] != want {
			t.Fatalf("expected second diagnostic %q, got %q", want, diags[1])
		}
	})
	t.Run("import specs excluded from nib004", func(t *testing.T) {
		src := "package foo\n\nimport _ \"sofa/nib/neutral\"\n"
		diags := runOnSource(t, "github.com/lonegunmanb/sofa/nib/foo", src)
		if len(diags) != 0 {
			t.Fatalf("expected 0 diagnostics, got %d: %v", len(diags), diags)
		}
	})
}

func TestNibBoundary_NIB004DomainAllowlistBehavior(t *testing.T) {
	const (
		pkgPath = "github.com/lonegunmanb/sofa/nib/foo"
		src     = "package foo\n\nconst token = \"SOFA_API_TOKEN\"\n"
	)
	runWithAllowlist := func(t *testing.T, entries, source string) []string {
		t.Helper()
		return runOnNamedSourceWithAnalyzer(t, nibboundary.WithAllowlist(entries), "sample.go", pkgPath, source)
	}

	t.Run("exact key suppresses", func(t *testing.T) {
		diags := runWithAllowlist(t, "nib/foo/sample.go|string|SOFA_API_TOKEN", src)
		if len(diags) != 0 {
			t.Fatalf("expected 0 diagnostics, got %d: %v", len(diags), diags)
		}
	})
	t.Run("comments, blank lines, and whitespace tolerated", func(t *testing.T) {
		entries := "# comment\n\n  nib/foo/sample.go|string|SOFA_API_TOKEN  \n"
		diags := runWithAllowlist(t, entries, src)
		if len(diags) != 0 {
			t.Fatalf("expected 0 diagnostics, got %d: %v", len(diags), diags)
		}
	})
	t.Run("stale entries are permissive but do not suppress new violations", func(t *testing.T) {
		entries := "nib/gone/gone.go|string|SOFA_OLD\nnib/foo/other.go|type|SofaGone"
		diags := runWithAllowlist(t, entries, src)
		if len(diags) != 1 {
			t.Fatalf("expected 1 diagnostic, got %d: %v", len(diags), diags)
		}
	})
	t.Run("stale entries on clean source do not error", func(t *testing.T) {
		entries := "nib/gone/gone.go|string|SOFA_OLD\nnib/foo/other.go|type|SofaGone"
		diags := runWithAllowlist(t, entries, "package foo\n\nconst neutral = \"nib/base\"\n")
		if len(diags) != 0 {
			t.Fatalf("expected 0 diagnostics, got %d: %v", len(diags), diags)
		}
	})
	t.Run("wrong kind does not suppress", func(t *testing.T) {
		diags := runWithAllowlist(t, "nib/foo/sample.go|const|SOFA_API_TOKEN", src)
		if len(diags) != 1 {
			t.Fatalf("expected 1 diagnostic, got %d: %v", len(diags), diags)
		}
	})
	t.Run("wrong file does not suppress", func(t *testing.T) {
		diags := runWithAllowlist(t, "nib/bar/sample.go|string|SOFA_API_TOKEN", src)
		if len(diags) != 1 {
			t.Fatalf("expected 1 diagnostic, got %d: %v", len(diags), diags)
		}
	})
	t.Run("wrong token does not suppress", func(t *testing.T) {
		diags := runWithAllowlist(t, "nib/foo/sample.go|string|SOFA_OTHER", src)
		if len(diags) != 1 {
			t.Fatalf("expected 1 diagnostic, got %d: %v", len(diags), diags)
		}
	})
	t.Run("empty allowlist reports", func(t *testing.T) {
		diags := runWithAllowlist(t, "", src)
		if len(diags) != 1 {
			t.Fatalf("expected 1 diagnostic, got %d: %v", len(diags), diags)
		}
	})
	t.Run("identifier keys suppress all exported kinds", func(t *testing.T) {
		source := "package foo\n\n" +
			"type SofaThing struct {\n\tSofaField string\n}\n\n" +
			"const SOFAConst = 1\n\n" +
			"var SOFAVar = 1\n\n" +
			"func SofaFunc() {}\n\n" +
			"func (SofaThing) SofaMethod() {}\n"
		entries := strings.Join([]string{
			"nib/foo/sample.go|type|SofaThing",
			"nib/foo/sample.go|field|SofaField",
			"nib/foo/sample.go|const|SOFAConst",
			"nib/foo/sample.go|var|SOFAVar",
			"nib/foo/sample.go|func|SofaFunc",
			"nib/foo/sample.go|method|SofaMethod",
		}, "\n")
		diags := runWithAllowlist(t, entries, source)
		if len(diags) != 0 {
			t.Fatalf("expected 0 diagnostics, got %d: %v", len(diags), diags)
		}
	})
	t.Run("with allowlist does not mutate global analyzer", func(t *testing.T) {
		_ = runWithAllowlist(t, "nib/foo/sample.go|string|SOFA_API_TOKEN", src)
		diags := runOnNamedSource(t, "sample.go", pkgPath, src)
		if len(diags) != 1 {
			t.Fatalf("expected global analyzer to still report 1 diagnostic, got %d: %v", len(diags), diags)
		}
	})
}

func TestNibBoundary_NIB004DomainAnalysistestFixtures(t *testing.T) {
	testdata := analysistest.TestData()
	t.Run("detects domain leakage", func(t *testing.T) {
		analysistest.Run(t, testdata, nibboundary.Analyzer, "sofa/nib/domainleak")
	})
	t.Run("allows neutral code and module paths", func(t *testing.T) {
		analysistest.Run(t, testdata, nibboundary.Analyzer, "sofa/nib/neutral", "sofa/nib/importsafe")
	})
	t.Run("skips test files and external test packages", func(t *testing.T) {
		analysistest.Run(t, testdata, nibboundary.Analyzer, "sofa/nib/testskip")
	})
	t.Run("suppresses allowlisted violations with stale entries present", func(t *testing.T) {
		entries := strings.Join([]string{
			"# allowlist fixture with a deliberately stale entry",
			"nib/suppressed/suppressed.go|string|SOFA_SUPPRESSED_TOKEN",
			"nib/suppressed/suppressed.go|type|SofaSuppressed",
			"nib/suppressed/suppressed.go|field|SofaSuppressedField",
			"nib/gone/gone.go|string|SOFA_STALE_ENTRY",
		}, "\n")
		analysistest.Run(t, testdata, nibboundary.WithAllowlist(entries), "sofa/nib/suppressed")
	})
	t.Run("stale and near-miss entries leave new violations reported", func(t *testing.T) {
		entries := strings.Join([]string{
			"nib/gone/gone.go|string|SOFA_STALE_ENTRY",
			"nib/staleentry/staleentry.go|string|SOFA_OTHER",
		}, "\n")
		analysistest.Run(t, testdata, nibboundary.WithAllowlist(entries), "sofa/nib/staleentry")
	})
}

func TestNibBoundary_NIB004DomainAllowlistFileSortedAndValid(t *testing.T) {
	raw, err := os.ReadFile("nib004_allowlist.txt")
	if err != nil {
		t.Fatalf("read nib004_allowlist.txt: %v", err)
	}
	validKinds := map[string]bool{
		"string": true,
		"type":   true,
		"func":   true,
		"method": true,
		"const":  true,
		"var":    true,
		"field":  true,
	}
	seen := make(map[string]struct{})
	var entries []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if _, dup := seen[line]; dup {
			t.Fatalf("duplicate allowlist entry %q", line)
		}
		seen[line] = struct{}{}
		entries = append(entries, line)
		parts := strings.Split(line, "|")
		if len(parts) != 3 {
			t.Fatalf("invalid allowlist entry %q: want <relpath>|<kind>|<token>", line)
		}
		if !strings.HasPrefix(parts[0], "nib/") || !strings.HasSuffix(parts[0], ".go") {
			t.Fatalf("invalid allowlist path %q in %q", parts[0], line)
		}
		if !validKinds[parts[1]] {
			t.Fatalf("invalid allowlist kind %q in %q", parts[1], line)
		}
		if parts[2] == "" {
			t.Fatalf("empty allowlist token in %q", line)
		}
	}
	if len(entries) == 0 {
		t.Fatal("expected embedded NIB004 allowlist entries")
	}
	if !sort.StringsAreSorted(entries) {
		t.Fatal("NIB004 allowlist entries must be sorted alphabetically")
	}
}

func TestNibBoundary_NIB004DomainAnalyzerDoc(t *testing.T) {
	if !strings.Contains(nibboundary.Analyzer.Doc, "NIB004") {
		t.Fatalf("Analyzer.Doc must document NIB004: %q", nibboundary.Analyzer.Doc)
	}
}
