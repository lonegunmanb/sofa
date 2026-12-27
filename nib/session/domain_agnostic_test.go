package session

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type domainLeakageRule struct {
	name string
	re   *regexp.Regexp
}

var forbiddenDomainLeakageRules = []domainLeakageRule{
	{name: "sofa_qc_tool_namespace", re: regexp.MustCompile(`(?i)sofa_qc`)},
	{name: "sofa_arbitrator_tool_namespace", re: regexp.MustCompile(`(?i)sofa_arbitrator`)},
	{name: "expert_role_literal", re: regexp.MustCompile(`(?i)^expert[12]$`)},
	{name: "negotiation_domain", re: regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:negotiation[_-]?(?:tool|phase|round|state|gate|lock|policy|role|mode|budget|ledger|reason|only)|(?:hosttool|sofa|qc|worker)[_-]?negotiation|set[_-]?negotiation[_-]?only)`)},
	{name: "qc_handoff_symbol", re: regexp.MustCompile(`(?i)qchandoff`)},
	{name: "qc_list_issues_symbol", re: regexp.MustCompile(`(?i)qclist`)},
	{name: "qc_completed_outcome", re: regexp.MustCompile(`(?i)outcomeqccompleted`)},
	{name: "qc_canonical_path_symbol", re: regexp.MustCompile(`(?i)(qccanonical|canonicalqc|qcpath|resolveqcpath)`)},
	{name: "qc_role_helper", re: regexp.MustCompile(`(?i)(isreadonlyqc|isqchandoffrole|isqc)`)},
	{name: "qc_boolean_flag", re: regexp.MustCompile(`\bIsQC\b`)},
	{name: "qc_namespace_identifier", re: regexp.MustCompile(`(?i)sofa_qc_|/qc/|_qc_`)},
	{name: "qc_prefixed_identifier", re: regexp.MustCompile(`(?i)\bqc[a-z0-9_]`)},
	{name: "qc_standalone_token", re: regexp.MustCompile(`(?i)\bqc\b`)},
	{name: "qc_embedded_identifier", re: regexp.MustCompile(`(?i)[a-z0-9]qc[a-z0-9]`)},
}

type domainLeakageFinding struct {
	position string
	rule     string
	value    string
}

func (f domainLeakageFinding) String() string {
	return f.position + ": " + f.rule + ": " + f.value
}

func TestNibSessionProductionHasNoSofaQCDomainLeakage(t *testing.T) {
	findings, err := scanNibSessionDomainLeakage(".")
	if err != nil {
		t.Fatalf("scan nib/session domain leakage: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("nib/session production files contain sofa QC/negotiation domain leakage:\n%s", joinLeakageFindings(findings))
	}
}

func TestDomainLeakageGuardDetectsSofaQCLiteralsAndIdentifiers(t *testing.T) {
	cases := []struct {
		name   string
		source string
		want   string
	}{
		{name: "hardcoded_qc_tool", source: `package session; const tool = "sofa_qc_respond_review"`, want: "sofa_qc_tool_namespace"},
		{name: "sofa_arbitrator_tool", source: `package session; const tool = "sofa_arbitrator_submit_opinion"`, want: "sofa_arbitrator_tool_namespace"},
		{name: "expert1_role_literal", source: `package session; const role = "expert1"`, want: "expert_role_literal"},
		{name: "expert2_role_literal", source: `package session; const role = "expert2"`, want: "expert_role_literal"},
		{name: "negotiation_identifier", source: `package session; func NegotiationToolLockDenialReason() string { return "" }`, want: "negotiation_domain"},
		{name: "host_tool_negotiation_identifier", source: `package session; type Config struct { HostToolNegotiation bool }`, want: "negotiation_domain"},
		{name: "negotiation_only_flag", source: `package session; type Config struct { NegotiationOnly bool }`, want: "negotiation_domain"},
		{name: "set_negotiation_only_setter", source: `package session; func SetNegotiationOnly(bool) {}`, want: "negotiation_domain"},
		{name: "qc_handoff_identifier", source: `package session; func qcHandoffGraceExhausted() {}`, want: "qc_handoff_symbol"},
		{name: "qc_list_issues_identifier", source: `package session; func SetQCListIssuesAvailable(string) {}`, want: "qc_list_issues_symbol"},
		{name: "qc_status_constant", source: `package session; const OutcomeQCCompleted = "qc_completed"`, want: "qc_completed_outcome"},
		{name: "qc_canonical_target", source: `package session; const QCCanonicalArtifactsTarget = ".sofa/artifacts"`, want: "qc_canonical_path_symbol"},
		{name: "qc_boolean_field", source: `package session; type Config struct { IsQC bool }`, want: "qc_boolean_flag"},
		{name: "qc_role_helper", source: `package session; func isReadOnlyQCSessionRole(string) bool { return false }`, want: "qc_role_helper"},
		{name: "qc_comment", source: `package session; // qcHandoffGraceExhaustedReason is sofa QC state`, want: "qc_handoff_symbol"},
		{name: "qc_prefixed_path_helper", source: `package session; func qcRelativeUnderRoot(string, string) (string, bool) { return "", false }`, want: "qc_prefixed_identifier"},
		{name: "qc_standalone_role", source: `package session; const role = "qc"`, want: "qc_standalone_token"},
		{name: "qc_embedded_identifier", source: `package session; func isQCPathScope(string) bool { return false }`, want: "qc_embedded_identifier"},
		{name: "qc_completed_literal", source: `package session; const status = "qc_completed"`, want: "qc_prefixed_identifier"},
		{name: "qc_negotiation_role", source: `package session; const role = "qc-negotiation"`, want: "negotiation_domain"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings, err := scanDomainLeakageSource(tc.name+".go", []byte(tc.source))
			if err != nil {
				t.Fatalf("scan synthetic source: %v", err)
			}
			for _, finding := range findings {
				if finding.rule == tc.want {
					return
				}
			}
			t.Fatalf("expected rule %q, got findings: %s", tc.want, joinLeakageFindings(findings))
		})
	}
}

func TestDomainLeakageGuardAllowsGenericPolicySurface(t *testing.T) {
	source := `package session

const ToolCheckpoint = "sofa_checkpoint"

type SessionPolicy struct {
	ReadOnlyRoles []string
	Handoff       *HandoffPolicy
	LockedPhase   *LockedPhasePolicy
	ReviewOnly    bool
}

type HandoffPolicy struct {
	GraceExhaustedReason  string
	CheckpointReadyReason string
}

type LockedPhasePolicy struct {
	AllowedHostTools []string
	DenialReason     string
}

// protocol negotiation is a transport concern, not a sofa domain term.
const handshakePhase = "protocol negotiation"

func (p SessionPolicy) IsReadOnlyRole(role string) bool { return role == "reviewer" }
`
	findings, err := scanDomainLeakageSource("generic_policy.go", []byte(source))
	if err != nil {
		t.Fatalf("scan generic source: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("generic policy surface triggered domain leakage guard: %s", joinLeakageFindings(findings))
	}
}

func TestDomainLeakageGuardAllowsGenericArbitratorWireContract(t *testing.T) {
	source := `package session

type ArbitratorOpinion struct {
	Verdict string
}

const (
	ArbitratorVerdictOverruleQC = "overrule_qc"
	ArbitratorVerdictUpholdQC   = "uphold_qc"
)
`
	findings, err := scanDomainLeakageSource("arbitration_opinion.go", []byte(source))
	if err != nil {
		t.Fatalf("scan arbitrator wire contract: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("generic arbitrator wire contract triggered domain leakage guard: %s", joinLeakageFindings(findings))
	}
}

func scanNibSessionDomainLeakage(root string) ([]domainLeakageFinding, error) {
	var findings []domainLeakageFinding
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if entry.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			return nil
		}
		source, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		fileFindings, scanErr := scanDomainLeakageSource(path, source)
		if scanErr != nil {
			return scanErr
		}
		findings = append(findings, fileFindings...)
		return nil
	})
	return findings, err
}

func scanDomainLeakageSource(filename string, source []byte) ([]domainLeakageFinding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, source, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	var findings []domainLeakageFinding
	check := func(pos token.Pos, value string) {
		for _, rule := range forbiddenDomainLeakageRules {
			if rule.re.MatchString(value) {
				findings = append(findings, domainLeakageFinding{
					position: fset.Position(pos).String(),
					rule:     rule.name,
					value:    strings.TrimSpace(value),
				})
			}
		}
	}
	for _, group := range file.Comments {
		check(group.Pos(), group.Text())
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch typed := node.(type) {
		case *ast.Ident:
			check(typed.NamePos, typed.Name)
		case *ast.BasicLit:
			value := typed.Value
			if unquoted, unquoteErr := strconv.Unquote(typed.Value); unquoteErr == nil {
				value = unquoted
			}
			check(typed.ValuePos, value)
		}
		return true
	})
	return findings, nil
}

func joinLeakageFindings(findings []domainLeakageFinding) string {
	if len(findings) == 0 {
		return "(none)"
	}
	lines := make([]string, 0, len(findings))
	for _, finding := range findings {
		lines = append(lines, "  - "+finding.String())
	}
	return strings.Join(lines, "\n")
}
