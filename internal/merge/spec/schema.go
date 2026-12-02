package spec

import (
	"fmt"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

type SourceBranchInfo struct {
	URL    string
	Branch string
}

type PreservedBranchInfo struct {
	URL    string
	Branch string
}

type ModuleRegistry interface {
	LookupSourceURL(name string) (string, bool)
	SingleRootSourceURL() (string, int)
	LookupUpstreamSourceURLs(address string) ([]string, bool)
	LookupVariableSourceURLs(name string) ([]string, bool)
	LookupModuleOutputSourceURLs(moduleAddress, outputName string) ([]string, bool)
	ResolveLocalExpr(name string) (hcl.Expression, bool)
	SourceBranches() []SourceBranchInfo
	PreservedKnownBranches() []PreservedBranchInfo
}

var (
	mergeAttributes = map[string]struct{}{
		"upstream":       {},
		"target_branch":  {},
		"sources":        {},
		"strategy":       {},
		"max_reworks":    {},
		"human_approval": {},
		"sandbox":        {},
		"after":          {},
	}
	mergeNestedBlockTypes = map[string]struct{}{
		"gatekeeper": {},
	}
)

type Config struct {
	Name          string
	Upstream      cty.Value
	UpstreamExpr  string
	UpstreamURL   string
	UpstreamRef   string
	UpstreamSHA   string
	SourceURL     string
	TargetBranch  *string
	Sources       cty.Value
	SourcesExpr   string
	Strategy      string
	MaxReworks    int
	HumanApproval string
	Sandbox       cty.Value
	Gatekeepers   []workerspec.GatekeeperConfig
	After         cty.Value
}

func (c Config) Clone() Config {
	cloned := c
	if c.TargetBranch != nil {
		branch := *c.TargetBranch
		cloned.TargetBranch = &branch
	}
	if c.Gatekeepers != nil {
		cloned.Gatekeepers = make([]workerspec.GatekeeperConfig, len(c.Gatekeepers))
		for i, g := range c.Gatekeepers {
			cloned.Gatekeepers[i] = g.Clone()
		}
	}
	return cloned
}

type MergeBlock struct {
	*golden.BaseBlock
	planned      Config
	plannedValue cty.Value
}

func (m *MergeBlock) Type() string            { return "" }
func (m *MergeBlock) BlockType() string       { return "merge" }
func (m *MergeBlock) AddressLength() int      { return 2 }
func (m *MergeBlock) CanExecutePrePlan() bool { return false }

func (m *MergeBlock) MergeConfig() Config {
	return m.planned.Clone()
}

func (m *MergeBlock) Value() cty.Value {
	if m.plannedValue == cty.NilVal {
		return cty.DynamicVal
	}
	return m.plannedValue
}

func (m *MergeBlock) Decode(block *golden.HclBlock, baseCtx *hcl.EvalContext) error {
	m.planned = Config{}
	m.plannedValue = cty.NilVal

	if len(block.Labels) != 2 {
		return fmt.Errorf("merge block must have exactly one name")
	}
	if err := workerspec.ValidateSafeLabel(m.Name(), "merge", false); err != nil {
		return err
	}
	if err := validateMergeSchema(block); err != nil {
		return err
	}

	expanded := block
	if workerspec.HasDynamicBlocks(block) {
		var err error
		expanded, err = block.ExpandDynamicBlocks(baseCtx)
		if err != nil {
			return err
		}
		if err := validateMergeSchema(expanded); err != nil {
			return err
		}
	}

	scope := fmt.Sprintf("merge %q", m.Name())
	cfg := Config{
		Name:          m.Name(),
		Strategy:      "rebase",
		MaxReworks:    2,
		HumanApproval: "optional",
		Sandbox:       cty.NullVal(cty.EmptyObject),
	}

	upstreamAttr, ok := expanded.Attributes()["upstream"]
	if !ok {
		return fmt.Errorf("%s upstream is required", scope)
	}
	upstreamSpec, resolvedUpstream, _, err := corespec.ParseUpstreamExpr(upstreamAttr.Expr, baseCtx, scope)
	if err != nil {
		return err
	}
	cfg.Upstream = upstreamSpec.Value
	cfg.UpstreamExpr = upstreamAttr.ExprString()
	cfg.UpstreamURL = resolvedUpstream.URL
	cfg.UpstreamRef = resolvedUpstream.Ref
	cfg.UpstreamSHA = resolvedUpstream.CommitSHA

	if target, set, err := workerspec.OptionalKnownString(expanded, baseCtx, "target_branch", scope); err != nil {
		return err
	} else if set {
		if err := corespec.ValidateBranchName(target); err != nil {
			return fmt.Errorf("%s target_branch: %w", scope, err)
		}
		cfg.TargetBranch = &target
	}

	sourcesVal, sourcesExpr, err := decodeMergeSources(expanded, baseCtx, scope)
	if err != nil {
		return err
	}
	cfg.Sources = sourcesVal
	cfg.SourcesExpr = sourcesExpr

	if strategy, set, err := workerspec.OptionalKnownString(expanded, baseCtx, "strategy", scope); err != nil {
		return err
	} else if set {
		if strategy != "rebase" {
			return fmt.Errorf("%s strategy must be \"rebase\"", scope)
		}
		cfg.Strategy = strategy
	}

	maxReworks, err := workerspec.OptionalWholeInt(expanded, baseCtx, "max_reworks", 2, scope)
	if err != nil {
		return err
	}
	if maxReworks < 0 {
		return fmt.Errorf("%s max_reworks must be non-negative", scope)
	}
	cfg.MaxReworks = maxReworks

	if approval, set, err := workerspec.OptionalKnownString(expanded, baseCtx, "human_approval", scope); err != nil {
		return err
	} else if set {
		switch approval {
		case "optional", "required", "disabled":
			cfg.HumanApproval = approval
		default:
			return fmt.Errorf("%s human_approval must be optional, required, or disabled", scope)
		}
	}

	gatekeeperNames := map[string]struct{}{}
	for _, nested := range expanded.NestedBlocks() {
		if nested.Type != "gatekeeper" {
			continue
		}
		gk, err := workerspec.DecodeGatekeeper(nested, baseCtx)
		if err != nil {
			return err
		}
		if _, dup := gatekeeperNames[gk.Name]; dup {
			return fmt.Errorf("%s gatekeeper %q is declared more than once", scope, gk.Name)
		}
		gatekeeperNames[gk.Name] = struct{}{}
		cfg.Gatekeepers = append(cfg.Gatekeepers, gk)
	}

	if sandboxAttr, hasSandbox := expanded.Attributes()["sandbox"]; hasSandbox {
		sandboxVal, diags := sandboxAttr.Expr.Value(baseCtx)
		if diags.HasErrors() {
			return diags
		}
		unmarkedSandbox, _ := sandboxVal.UnmarkDeep()
		if !unmarkedSandbox.IsNull() {
			if err := workerspec.ValidateBlockReference(sandboxVal, "sandbox", scope+" sandbox"); err != nil {
				return err
			}
			cfg.Sandbox = sandboxVal
		}
	}
	if cfg.After, err = workerspec.OptionalAfterList(expanded, baseCtx, scope); err != nil {
		return err
	}
	if len(cfg.Gatekeepers) > 0 && cfg.Sandbox.IsNull() {
		return fmt.Errorf("%s with gatekeeper requires a sandbox", scope)
	}

	m.planned = cfg
	return nil
}

func (m *MergeBlock) ExecuteDuringPlan() error {
	if m.BaseBlock != nil && m.Config() != nil {
		if reg, ok := m.Config().(ModuleRegistry); ok {
			sourceURL, err := m.resolveUpstreamSourceURL(reg)
			if err != nil {
				return err
			}
			m.planned.SourceURL = sourceURL

			if m.planned.TargetBranch != nil {
				if err := m.validateTargetBranchNotUnpreservedSource(reg); err != nil {
					return err
				}
			}
		}
	}

	mergeURL := m.planned.SourceURL
	if mergeURL == "" {
		mergeURL = m.planned.UpstreamURL
	}
	m.plannedValue = cty.ObjectVal(map[string]cty.Value{
		"address":     cty.StringVal(m.Address()),
		"kind":        cty.StringVal("merge"),
		"name":        cty.StringVal(m.Name()),
		"url":         upstreamSourceURLValue(mergeURL),
		"work_branch": cty.UnknownVal(cty.String),
		"commit_sha":  cty.UnknownVal(cty.String),
	})
	return nil
}

func upstreamSourceURLValue(url string) cty.Value {
	if url == "" {
		return cty.UnknownVal(cty.String)
	}
	return cty.StringVal(url)
}

func (m *MergeBlock) resolveUpstreamSourceURL(reg ModuleRegistry) (string, error) {
	upstreamURLs := map[string]struct{}{}
	if m.planned.UpstreamURL != "" {
		upstreamURLs[m.planned.UpstreamURL] = struct{}{}
	}
	sourceURLs := map[string]struct{}{}

	collect := func(expr hcl.Expression, urls map[string]struct{}) {
		if expr == nil {
			return
		}
		visitedLocals := map[string]struct{}{}
		var inspectExpr func(hcl.Expression)
		inspectExpr = func(inner hcl.Expression) {
			if inner == nil {
				return
			}
			for _, traversal := range inner.Variables() {
				switch traversal.RootName() {
				case "local":
					if len(traversal) >= 2 {
						if localAttr, ok := traversal[1].(hcl.TraverseAttr); ok {
							if _, seen := visitedLocals[localAttr.Name]; seen {
								continue
							}
							visitedLocals[localAttr.Name] = struct{}{}
							if localExpr, exists := reg.ResolveLocalExpr(localAttr.Name); exists {
								inspectExpr(localExpr)
							}
						}
					}
				case "source":
					if len(traversal) >= 2 {
						if srcAttr, ok := traversal[1].(hcl.TraverseAttr); ok {
							if u, exists := reg.LookupSourceURL(srcAttr.Name); exists && u != "" {
								urls[u] = struct{}{}
							}
						}
					}
				case "worker", "dynamic_worker", "merge":
					if len(traversal) >= 2 {
						if wAttr, ok := traversal[1].(hcl.TraverseAttr); ok {
							addr := traversal.RootName() + "." + wAttr.Name
							if len(traversal) >= 3 {
								if idx, ok := traversal[2].(hcl.TraverseIndex); ok {
									k, _ := idx.Key.UnmarkDeep()
									if k.IsKnown() && !k.IsNull() && (k.Type().Equals(cty.String) || k.Type().Equals(cty.Number)) {
										addr = fmt.Sprintf("%s[%s]", addr, golden.CtyValueToString(k))
									}
								}
							}
							if found, exists := reg.LookupUpstreamSourceURLs(addr); exists {
								for _, u := range found {
									if u != "" {
										urls[u] = struct{}{}
									}
								}
							}
						}
					}
				case "var":
					if len(traversal) >= 2 {
						if vAttr, ok := traversal[1].(hcl.TraverseAttr); ok {
							if varURLs, exists := reg.LookupVariableSourceURLs(vAttr.Name); exists {
								for _, u := range varURLs {
									if u != "" {
										urls[u] = struct{}{}
									}
								}
							}
						}
					}
				case "module":
					if addr, outputName, ok := workerspec.ParseModuleOutputTraversal(traversal); ok {
						if modURLs, exists := reg.LookupModuleOutputSourceURLs(addr, outputName); exists {
							for _, u := range modURLs {
								if u != "" {
									urls[u] = struct{}{}
								}
							}
						}
					}
				}
			}
		}
		inspectExpr(expr)
	}

	if upstreamAttr, ok := m.HclBlock().Attributes()["upstream"]; ok {
		collect(upstreamAttr.Expr, upstreamURLs)
	}
	if sourcesAttr, ok := m.HclBlock().Attributes()["sources"]; ok {
		collect(sourcesAttr.Expr, sourceURLs)
	}

	if len(upstreamURLs) > 1 {
		return "", fmt.Errorf("merge %q upstream references multiple distinct source repositories", m.Name())
	}
	if len(sourceURLs) > 1 {
		return "", fmt.Errorf("merge %q references multiple distinct source repositories", m.Name())
	}

	urls := map[string]struct{}{}
	for u := range upstreamURLs {
		urls[u] = struct{}{}
	}
	for u := range sourceURLs {
		if len(upstreamURLs) > 0 {
			if _, ok := upstreamURLs[u]; !ok {
				return "", fmt.Errorf("merge %q references multiple distinct source repositories", m.Name())
			}
		}
		urls[u] = struct{}{}
	}

	if len(urls) > 1 {
		return "", fmt.Errorf("merge %q references multiple distinct source repositories", m.Name())
	}
	if len(urls) == 1 {
		for u := range urls {
			return u, nil
		}
	}

	singleURL, sourceCount := reg.SingleRootSourceURL()
	switch sourceCount {
	case 0:
		return "", nil
	case 1:
		return singleURL, nil
	default:
		return "", fmt.Errorf("merge %q upstream does not identify a source repository and %d source blocks exist; reference upstream = source.<name> or upstream = worker.<name>", m.Name(), sourceCount)
	}
}

func (m *MergeBlock) validateTargetBranchNotUnpreservedSource(reg ModuleRegistry) error {
	target := *m.planned.TargetBranch
	preserved := reg.PreservedKnownBranches()
	for _, src := range reg.SourceBranches() {
		if m.planned.SourceURL != "" && src.URL != "" && src.URL != m.planned.SourceURL {
			continue
		}
		if src.Branch != target {
			continue
		}
		protected := false
		for _, p := range preserved {
			if p.Branch == src.Branch && (p.URL == src.URL || p.URL == "" || src.URL == "") {
				protected = true
				break
			}
		}
		if !protected {
			return fmt.Errorf("merge %q target_branch %q targets a source branch without a matching preserve block", m.Name(), target)
		}
	}
	return nil
}

func validateMergeSchema(block *golden.HclBlock) error {
	for name := range block.Attributes() {
		if _, ok := mergeAttributes[name]; ok || golden.MetaAttributeNames.Contains(name) {
			continue
		}
		return fmt.Errorf("unsupported argument %q in merge block", name)
	}
	for _, nested := range block.NestedBlocks() {
		switch nested.Type {
		case "gatekeeper":
			if len(nested.Labels) != 1 {
				return fmt.Errorf("merge gatekeeper block must have exactly one name")
			}
		case "dynamic":
			if len(nested.Labels) != 1 {
				return fmt.Errorf("merge dynamic block must declare a single target block label")
			}
			if _, ok := mergeNestedBlockTypes[nested.Labels[0]]; !ok {
				return fmt.Errorf("unsupported dynamic block type %q in merge block", nested.Labels[0])
			}
		default:
			if golden.MetaNestedBlockNames.Contains(nested.Type) {
				continue
			}
			return fmt.Errorf("unsupported block type %q in merge block", nested.Type)
		}
	}
	return nil
}

func decodeMergeSources(block *golden.HclBlock, ctx *hcl.EvalContext, scope string) (cty.Value, string, error) {
	attr, ok := block.Attributes()["sources"]
	if !ok {
		return cty.NilVal, "", fmt.Errorf("%s sources is required", scope)
	}
	val, err := validateMergeSourceExpr(attr.Expr, ctx, scope)
	if err != nil {
		return cty.NilVal, "", err
	}
	return val, attr.ExprString(), nil
}

const mergeSourcesBlockRefMessage = "%s sources must reference worker, dynamic_worker, or merge blocks directly, not branch strings"

// rejectMergeBranchStringRefs fails fast on any `.work_branch` / `.work_branches`
// traversal so branch-string spellings report a single deterministic message even
// when the surrounding expression cannot be evaluated statically.
func rejectMergeBranchStringRefs(expr hcl.Expression, scope string) error {
	if expr == nil {
		return nil
	}
	for _, traversal := range expr.Variables() {
		for _, step := range traversal {
			attr, ok := step.(hcl.TraverseAttr)
			if !ok {
				continue
			}
			if attr.Name == "work_branch" || attr.Name == "work_branches" {
				return fmt.Errorf(mergeSourcesBlockRefMessage, scope)
			}
		}
	}
	return nil
}

func validateMergeSourceExpr(expr hcl.Expression, ctx *hcl.EvalContext, scope string) (cty.Value, error) {
	if err := rejectMergeBranchStringRefs(expr, scope); err != nil {
		return cty.NilVal, err
	}
	val, diags := expr.Value(ctx)
	if diags.HasErrors() {
		return cty.NilVal, diags
	}
	if err := validateMergeSourcesValue(val, scope); err != nil {
		return cty.NilVal, err
	}
	return val, nil
}

func validateMergeSourcesValue(val cty.Value, scope string) error {
	if val == cty.NilVal {
		return fmt.Errorf(mergeSourcesBlockRefMessage, scope)
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return fmt.Errorf(mergeSourcesBlockRefMessage, scope)
	}
	vt := unmarked.Type()
	switch {
	case vt == cty.String:
		return fmt.Errorf(mergeSourcesBlockRefMessage, scope)
	case vt == cty.DynamicPseudoType:
		// Apply-time unknown value (module output, values(worker.matrix), ...).
		return nil
	case vt.IsListType(), vt.IsSetType():
		if vt.ElementType().Equals(cty.String) {
			return fmt.Errorf(mergeSourcesBlockRefMessage, scope)
		}
		if !unmarked.IsKnown() {
			return nil
		}
		if unmarked.LengthInt() == 0 {
			return fmt.Errorf(mergeSourcesBlockRefMessage, scope)
		}
		return validateMergeSourceElements(unmarked, scope)
	case vt.IsTupleType():
		if unmarked.LengthInt() == 0 {
			return fmt.Errorf(mergeSourcesBlockRefMessage, scope)
		}
		return validateMergeSourceElements(unmarked, scope)
	case vt.IsObjectType():
		return validateMergeSourceElement(unmarked, scope)
	default:
		return fmt.Errorf("%s sources must reference worker, dynamic_worker, or merge blocks directly, not %s", scope, vt.FriendlyName())
	}
}

func validateMergeSourceElements(val cty.Value, scope string) error {
	for it := val.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		if err := validateMergeSourceElement(elem, scope); err != nil {
			return err
		}
	}
	return nil
}

func validateMergeSourceElement(elem cty.Value, scope string) error {
	if elem == cty.NilVal {
		return fmt.Errorf("%s sources must not contain null elements", scope)
	}
	unmarked, _ := elem.UnmarkDeep()
	if unmarked.IsNull() {
		return fmt.Errorf("%s sources must not contain null elements", scope)
	}
	vt := unmarked.Type()
	if vt == cty.String {
		return fmt.Errorf(mergeSourcesBlockRefMessage, scope)
	}
	if vt == cty.DynamicPseudoType {
		return nil
	}
	if !vt.IsObjectType() {
		return fmt.Errorf("%s sources elements must reference worker, dynamic_worker, or merge blocks directly, not %s", scope, vt.FriendlyName())
	}
	kind := mergeSourceKind(unmarked)
	switch kind {
	case "worker", "merge", "dynamic_worker":
		if err := corespec.ValidateBlockReference(unmarked, kind, scope+" sources element"); err != nil {
			return err
		}
		return nil
	case "source":
		return fmt.Errorf("%s sources must reference worker, dynamic_worker, or merge blocks directly; a source block cannot be merged", scope)
	case "":
		if _, hasSource := vt.AttributeTypes()["source"]; hasSource {
			return fmt.Errorf("%s sources must reference worker, dynamic_worker, or merge blocks directly; a { source, ref } fallback is not a merge candidate", scope)
		}
		if _, hasWorkBranch := vt.AttributeTypes()["work_branch"]; hasWorkBranch {
			if _, hasSHA := vt.AttributeTypes()["commit_sha"]; hasSHA {
				// Single dynamic_worker instance object.
				return nil
			}
		}
		return fmt.Errorf("%s sources elements must reference worker, dynamic_worker, or merge blocks directly", scope)
	default:
		return fmt.Errorf("%s sources must reference worker, dynamic_worker, or merge blocks directly, got kind %q", scope, kind)
	}
}

func mergeSourceKind(val cty.Value) string {
	if val == cty.NilVal || val.IsNull() || !val.Type().IsObjectType() || !val.Type().HasAttribute("kind") {
		return ""
	}
	kind := val.GetAttr("kind")
	if kind.IsNull() || !kind.IsKnown() || !kind.Type().Equals(cty.String) {
		return ""
	}
	return strings.TrimSpace(kind.AsString())
}

var _ golden.CustomDecode = (*MergeBlock)(nil)
var _ golden.PlanBlock = (*MergeBlock)(nil)
var _ golden.SingleValueBlock = (*MergeBlock)(nil)
