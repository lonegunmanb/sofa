// Package source defines the source repository HCL schema.
package source

import (
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	specpkg "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/zclconf/go-cty/cty"
)

var environmentVariablePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var scpRepositoryPattern = regexp.MustCompile(`^[^@\s]+@[^:\s]+:[^\s]+$`)

type SourceConfig struct {
	URL       string
	Branch    string
	TokenRef  *string
	SSHKeyRef *string
}

func (c SourceConfig) Validate() error {
	if err := ValidateRepositoryURL(c.URL); err != nil {
		return err
	}
	if err := specpkg.ValidateBranchName(c.Branch); err != nil {
		return err
	}
	if c.TokenRef != nil {
		if err := ValidateEnvironmentVariableName(*c.TokenRef); err != nil {
			return fmt.Errorf("invalid token_ref: %w", err)
		}
	}
	if c.SSHKeyRef != nil {
		if err := ValidateEnvironmentVariableName(*c.SSHKeyRef); err != nil {
			return fmt.Errorf("invalid ssh_key_ref: %w", err)
		}
	}
	if c.TokenRef != nil && c.SSHKeyRef != nil {
		return fmt.Errorf("token_ref and ssh_key_ref are mutually exclusive")
	}
	return nil
}

func ValidateRepositoryURL(repositoryURL string) error {
	if repositoryURL == "" {
		return fmt.Errorf("repository url is required")
	}
	if strings.IndexFunc(repositoryURL, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return fmt.Errorf("repository url must not contain whitespace or control characters")
	}

	if strings.Contains(repositoryURL, "://") {
		parsed, err := url.Parse(repositoryURL)
		if err != nil {
			return fmt.Errorf("invalid repository url: %w", err)
		}
		switch parsed.Scheme {
		case "http", "https":
			if parsed.Host == "" {
				return fmt.Errorf("repository url %q must include a host", repositoryURL)
			}
			if parsed.User != nil {
				if _, hasPassword := parsed.User.Password(); hasPassword {
					return fmt.Errorf("repository url must not embed a password; use token_ref instead")
				}
			}
		case "ssh":
			if parsed.Host == "" {
				return fmt.Errorf("repository ssh url %q must include a host", repositoryURL)
			}
		case "file":
			if parsed.Path == "" {
				return fmt.Errorf("repository file url %q must include a path", repositoryURL)
			}
		default:
			return fmt.Errorf("unsupported repository url scheme %q", parsed.Scheme)
		}
		return nil
	}

	if scpRepositoryPattern.MatchString(repositoryURL) {
		return nil
	}
	if strings.HasPrefix(repositoryURL, "-") {
		return fmt.Errorf("local repository path must not start with '-'")
	}
	return nil
}

func ValidateEnvironmentVariableName(name string) error {
	if !environmentVariablePattern.MatchString(name) {
		return fmt.Errorf("environment variable name %q is invalid", name)
	}
	return nil
}

type SourceBlock struct {
	*golden.BaseBlock
	URL       string  `hcl:"url"`
	Branch    string  `hcl:"branch"`
	TokenRef  *string `hcl:"token_ref,optional"`
	SSHKeyRef *string `hcl:"ssh_key_ref,optional"`
	planned   cty.Value
}

func (s *SourceBlock) Type() string            { return "" }
func (s *SourceBlock) BlockType() string       { return "source" }
func (s *SourceBlock) AddressLength() int      { return 2 }
func (s *SourceBlock) CanExecutePrePlan() bool { return false }

func (s *SourceBlock) BaseDecode(block *golden.HclBlock, ctx *hcl.EvalContext) error {
	for _, attributeName := range []string{"url", "branch"} {
		attribute, exists := block.Body.Attributes[attributeName]
		if !exists {
			continue
		}
		value, diags := attribute.Expr.Value(ctx)
		if diags.HasErrors() {
			return diags
		}
		if !value.IsKnown() || value.IsNull() || !value.Type().Equals(cty.String) {
			return fmt.Errorf("source %q %s must be a known non-null string", s.Name(), attributeName)
		}
	}
	for _, attributeName := range []string{"token_ref", "ssh_key_ref"} {
		attribute, exists := block.Body.Attributes[attributeName]
		if !exists {
			continue
		}
		value, diags := attribute.Expr.Value(ctx)
		if diags.HasErrors() {
			return diags
		}
		if value.IsNull() {
			continue
		}
		if !value.IsKnown() || !value.Type().Equals(cty.String) {
			return fmt.Errorf("source %q %s must be a known string or null", s.Name(), attributeName)
		}
	}
	return nil
}

func (s *SourceBlock) ExecuteDuringPlan() error {
	config := s.SourceConfig()
	if err := config.Validate(); err != nil {
		return fmt.Errorf("source %q: %w", s.Name(), err)
	}
	s.planned = cty.ObjectVal(map[string]cty.Value{
		"address":    cty.StringVal(s.Address()),
		"kind":       cty.StringVal("source"),
		"name":       cty.StringVal(s.Name()),
		"url":        cty.StringVal(s.URL),
		"branch":     cty.StringVal(s.Branch),
		"commit_sha": cty.UnknownVal(cty.String),
	})
	return nil
}

func (s *SourceBlock) SourceConfig() SourceConfig {
	return SourceConfig{
		URL:       s.URL,
		Branch:    s.Branch,
		TokenRef:  s.TokenRef,
		SSHKeyRef: s.SSHKeyRef,
	}
}

func (s *SourceBlock) Value() cty.Value {
	if s.planned == cty.NilVal {
		return cty.DynamicVal
	}
	return s.planned
}

var _ golden.PlanBlock = (*SourceBlock)(nil)
var _ golden.SingleValueBlock = (*SourceBlock)(nil)
var _ golden.BaseDecode = (*SourceBlock)(nil)

type PreserveConfig struct {
	URL          string
	Branch       specpkg.BranchRef
	BranchExpr   string
	Upstream     cty.Value
	UpstreamExpr string
}

type PreserveBlock struct {
	*golden.BaseBlock
	URL          string
	Branch       specpkg.BranchRef
	Upstream     cty.Value
	UpstreamExpr string
	planned      cty.Value
}

func (p *PreserveBlock) Type() string            { return "" }
func (p *PreserveBlock) BlockType() string       { return "preserve" }
func (p *PreserveBlock) AddressLength() int      { return 2 }
func (p *PreserveBlock) CanExecutePrePlan() bool { return false }

func (p *PreserveBlock) Decode(block *golden.HclBlock, ctx *hcl.EvalContext) error {
	p.reset()

	if err := validatePreserveShape(block, p.Name()); err != nil {
		return err
	}
	branchAttribute, hasBranch := block.Attributes()["branch"]
	upstreamAttribute, hasUpstream := block.Attributes()["upstream"]
	if hasBranch && hasUpstream {
		return fmt.Errorf("preserve %q cannot set both branch and upstream", p.Name())
	}
	if !hasBranch && !hasUpstream {
		return fmt.Errorf("preserve %q MUST declare branch or upstream", p.Name())
	}

	resolvedUpstream, err := p.decodeUpstream(upstreamAttribute, hasUpstream, ctx)
	if err != nil {
		return err
	}
	urlAttribute, hasURL := block.Body.Attributes["url"]
	var urlExpr hcl.Expression
	if hasURL {
		urlExpr = urlAttribute.Expr
	}
	if err := p.decodeURL(urlExpr, hasURL, hasUpstream, resolvedUpstream, ctx); err != nil {
		return err
	}

	if hasUpstream {
		return p.applyUpstreamBranch(resolvedUpstream)
	}
	return p.applyDirectBranch(branchAttribute, hasURL, ctx)
}

func (p *PreserveBlock) reset() {
	p.URL = ""
	p.Branch = specpkg.BranchRef{}
	p.Upstream = cty.NilVal
	p.UpstreamExpr = ""
	p.planned = cty.NilVal
}

func validatePreserveShape(block *golden.HclBlock, name string) error {
	for _, attrName := range slices.Sorted(maps.Keys(block.Body.Attributes)) {
		if attrName != "url" && attrName != "branch" && attrName != "upstream" && !golden.MetaAttributeNames.Contains(attrName) {
			return fmt.Errorf("preserve %q contains unknown attribute %q", name, attrName)
		}
	}
	for _, nested := range block.NestedBlocks() {
		if !golden.MetaNestedBlockNames.Contains(nested.Type) {
			return fmt.Errorf("preserve %q contains unsupported nested block %q", name, nested.Type)
		}
	}
	return nil
}

func (p *PreserveBlock) decodeUpstream(attribute *golden.HclAttribute, hasUpstream bool, ctx *hcl.EvalContext) (specpkg.ResolvedUpstream, error) {
	if !hasUpstream {
		return specpkg.ResolvedUpstream{}, nil
	}
	upstreamValue, diags := attribute.Expr.Value(ctx)
	if diags.HasErrors() {
		return specpkg.ResolvedUpstream{}, diags
	}
	resolved, err := decodePreserveUpstream(upstreamValue, p.Name())
	if err != nil {
		return specpkg.ResolvedUpstream{}, err
	}
	p.Upstream = upstreamValue
	p.UpstreamExpr = attribute.ExprString()
	return resolved, nil
}

func (p *PreserveBlock) decodeURL(expr hcl.Expression, hasURL, hasUpstream bool, resolved specpkg.ResolvedUpstream, ctx *hcl.EvalContext) error {
	if !hasURL {
		return nil
	}
	urlValue, diags := expr.Value(ctx)
	if diags.HasErrors() {
		return diags
	}
	urlValue, _ = urlValue.UnmarkDeep()
	if !urlValue.IsKnown() || urlValue.IsNull() || !urlValue.Type().Equals(cty.String) {
		return fmt.Errorf("preserve %q url must be a known non-null string", p.Name())
	}
	p.URL = urlValue.AsString()
	if err := ValidateRepositoryURL(p.URL); err != nil {
		return fmt.Errorf("preserve %q url: %w", p.Name(), err)
	}
	if hasUpstream && resolved.URL != "" && p.URL != resolved.URL {
		return fmt.Errorf("preserve %q url %q must match upstream url %q", p.Name(), p.URL, resolved.URL)
	}
	return nil
}

func (p *PreserveBlock) applyUpstreamBranch(resolved specpkg.ResolvedUpstream) error {
	unmarked, _ := p.Upstream.UnmarkDeep()
	workBranch := unmarked.GetAttr("work_branch")
	branch, err := specpkg.NewBranchRef(workBranch, p.UpstreamExpr+".work_branch")
	if err != nil {
		return fmt.Errorf("preserve %q upstream work_branch: %w", p.Name(), err)
	}
	p.Branch = branch
	if p.URL != "" {
		return nil
	}
	if resolved.URL == "" {
		return fmt.Errorf("preserve %q omits url and its upstream does not expose a known repository url", p.Name())
	}
	p.URL = resolved.URL
	if err := ValidateRepositoryURL(p.URL); err != nil {
		return fmt.Errorf("preserve %q url: %w", p.Name(), err)
	}
	return nil
}

func (p *PreserveBlock) applyDirectBranch(attribute *golden.HclAttribute, hasURL bool, ctx *hcl.EvalContext) error {
	if !hasURL {
		return fmt.Errorf("preserve %q MUST declare url, upstream, or be bound to a single root source", p.Name())
	}
	branchValue, diags := attribute.Expr.Value(ctx)
	if diags.HasErrors() {
		return diags
	}
	branch, err := specpkg.NewBranchRef(branchValue, attribute.ExprString())
	if err != nil {
		return fmt.Errorf("preserve %q branch: %w", p.Name(), err)
	}
	p.Branch = branch
	return nil
}

// decodePreserveUpstream restricts the shorthand to code-producing block values
// whose branch is protected by the block itself (worker/merge/serialized_worker),
// never source blocks or { source, ref } fallback literals.
func decodePreserveUpstream(val cty.Value, name string) (specpkg.ResolvedUpstream, error) {
	scope := fmt.Sprintf("preserve %q upstream", name)
	if val == cty.NilVal {
		return specpkg.ResolvedUpstream{}, fmt.Errorf("%s must not be null", scope)
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return specpkg.ResolvedUpstream{}, fmt.Errorf("%s must not be null", scope)
	}
	if !unmarked.Type().IsObjectType() {
		return specpkg.ResolvedUpstream{}, fmt.Errorf("%s must reference a worker, merge, or serialized_worker block", scope)
	}
	attrTypes := unmarked.Type().AttributeTypes()
	kind := ""
	if attrTypes["kind"] != cty.NilType && attrTypes["kind"].Equals(cty.String) {
		kindVal := unmarked.GetAttr("kind")
		if kindVal.IsKnown() && !kindVal.IsNull() {
			kind = strings.TrimSpace(kindVal.AsString())
		}
	}
	switch kind {
	case "source":
		return specpkg.ResolvedUpstream{}, fmt.Errorf("%s must not reference a source block; source branches are protected by the source block itself", scope)
	case "dynamic_worker":
		return specpkg.ResolvedUpstream{}, fmt.Errorf("%s must reference a single worker, merge, or serialized_worker block, not a dynamic_worker block", scope)
	case "worker", "merge", "serialized_worker":
	case "":
		if _, hasSource := attrTypes["source"]; hasSource {
			return specpkg.ResolvedUpstream{}, fmt.Errorf("%s must not use a { source, ref } fallback literal; reference worker.<name>, merge.<name>, or serialized_worker.<name> directly", scope)
		}
		return specpkg.ResolvedUpstream{}, fmt.Errorf("%s must reference a worker, merge, or serialized_worker block", scope)
	default:
		return specpkg.ResolvedUpstream{}, fmt.Errorf("%s must reference a worker, merge, or serialized_worker block, got kind %q", scope, kind)
	}
	if _, ok := attrTypes["work_branch"]; !ok {
		return specpkg.ResolvedUpstream{}, fmt.Errorf("%s %s object is malformed; it must carry work_branch", scope, kind)
	}
	resolved, err := specpkg.ParseUpstreamValue(unmarked, scope)
	if err != nil {
		return specpkg.ResolvedUpstream{}, err
	}
	return resolved, nil
}

func (p *PreserveBlock) ExecuteDuringPlan() error {
	if p.URL == "" {
		return fmt.Errorf("preserve %q MUST declare url", p.Name())
	}
	if p.Branch.Value == cty.NilVal {
		return fmt.Errorf("preserve %q MUST declare branch", p.Name())
	}
	p.planned = cty.ObjectVal(map[string]cty.Value{
		"address":     cty.StringVal(p.Address()),
		"kind":        cty.StringVal("preserve"),
		"name":        cty.StringVal(p.Name()),
		"url":         cty.StringVal(p.URL),
		"branch":      p.Branch.Value,
		"branch_expr": cty.StringVal(p.Branch.Expression),
	})
	return nil
}

func (p *PreserveBlock) PreserveConfig() PreserveConfig {
	return PreserveConfig{
		URL:          p.URL,
		Branch:       p.Branch,
		BranchExpr:   p.Branch.Expression,
		Upstream:     p.Upstream,
		UpstreamExpr: p.UpstreamExpr,
	}
}

func (p *PreserveBlock) Value() cty.Value {
	if p.planned == cty.NilVal {
		return cty.DynamicVal
	}
	return p.planned
}

var _ golden.CustomDecode = (*PreserveBlock)(nil)
var _ golden.PlanBlock = (*PreserveBlock)(nil)
var _ golden.SingleValueBlock = (*PreserveBlock)(nil)
