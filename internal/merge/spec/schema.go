// Package spec defines the merge action HCL schema.
package spec

import (
	"fmt"
	"slices"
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
		"upstream":    {},
		"sources":     {},
		"strategy":    {},
		"max_reworks": {},
		"sandbox":     {},
		"after":       {},
		"tolerations": {},
	}
	mergeNestedBlockTypes = map[string]struct{}{
		"gatekeeper": {},
	}
)

type Config struct {
	Name         string
	Upstream     cty.Value
	UpstreamExpr string
	UpstreamURL  string
	UpstreamRef  string
	UpstreamSHA  string
	SourceURL    string
	Sources      cty.Value
	SourcesExpr  string
	// Tolerations is the plan-time resolved set; TolerationsVal retains the raw value
	// and TolerationsExpr the source expression for Apply-time re-evaluation.
	Tolerations     []string
	TolerationsVal  cty.Value
	TolerationsExpr string
	Strategy        string
	MaxReworks      int
	MaxReworksSet   bool
	Sandbox         cty.Value
	Gatekeepers     []workerspec.GatekeeperConfig
	After           cty.Value
}

func (c Config) Clone() Config {
	cloned := c
	cloned.Tolerations = slices.Clone(c.Tolerations)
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
	expanded, err := expandMergeBlock(block, baseCtx)
	if err != nil {
		return err
	}

	scope := fmt.Sprintf("merge %q", m.Name())
	cfg := Config{
		Name:       m.Name(),
		Strategy:   "rebase",
		MaxReworks: 2,
		Sandbox:    cty.NullVal(cty.EmptyObject),
	}

	if err := decodeMergeUpstream(expanded, baseCtx, scope, &cfg); err != nil {
		return err
	}
	if err := decodeMergeSourcesIntoConfig(&cfg, expanded, baseCtx, scope); err != nil {
		return err
	}
	if err := decodeMergeTolerations(&cfg, expanded, baseCtx, scope); err != nil {
		return err
	}
	if err := decodeMergeStrategy(&cfg, expanded, baseCtx, scope); err != nil {
		return err
	}
	if err := decodeMergeMaxReworks(&cfg, expanded, baseCtx, scope); err != nil {
		return err
	}
	if err := decodeMergeGatekeepers(&cfg, expanded, baseCtx, scope); err != nil {
		return err
	}
	if err := decodeMergeSandbox(&cfg, expanded, baseCtx, scope); err != nil {
		return err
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

func expandMergeBlock(block *golden.HclBlock, baseCtx *hcl.EvalContext) (*golden.HclBlock, error) {
	if !workerspec.HasDynamicBlocks(block) {
		return block, nil
	}
	expanded, err := block.ExpandDynamicBlocks(baseCtx)
	if err != nil {
		return nil, err
	}
	if err := validateMergeSchema(expanded); err != nil {
		return nil, err
	}
	return expanded, nil
}

func decodeMergeUpstream(block *golden.HclBlock, ctx *hcl.EvalContext, scope string, cfg *Config) error {
	upstreamAttr, ok := block.Attributes()["upstream"]
	if !ok {
		return fmt.Errorf("%s upstream is required", scope)
	}
	upstreamSpec, resolvedUpstream, _, err := corespec.ParseUpstreamExpr(upstreamAttr.Expr, ctx, scope)
	if err != nil {
		return err
	}
	cfg.Upstream = upstreamSpec.Value
	cfg.UpstreamExpr = upstreamAttr.ExprString()
	cfg.UpstreamURL = resolvedUpstream.URL
	cfg.UpstreamRef = resolvedUpstream.Ref
	cfg.UpstreamSHA = resolvedUpstream.CommitSHA
	return nil
}

func decodeMergeSourcesIntoConfig(cfg *Config, block *golden.HclBlock, ctx *hcl.EvalContext, scope string) error {
	sourcesVal, sourcesExpr, err := decodeMergeSources(block, ctx, scope)
	if err != nil {
		return err
	}
	cfg.Sources = sourcesVal
	cfg.SourcesExpr = sourcesExpr
	return nil
}

func decodeMergeTolerations(cfg *Config, block *golden.HclBlock, ctx *hcl.EvalContext, scope string) error {
	tolAttr, ok := block.Attributes()["tolerations"]
	if !ok {
		return nil
	}
	tolVal, diags := tolAttr.Expr.Value(ctx)
	if diags.HasErrors() {
		return diags
	}
	tokens, known, err := corespec.EvalTolerationsValue(tolVal, scope, true)
	if err != nil {
		return err
	}
	cfg.TolerationsVal = tolVal
	cfg.TolerationsExpr = tolAttr.ExprString()
	if known {
		cfg.Tolerations = tokens
	}
	return nil
}

func decodeMergeStrategy(cfg *Config, block *golden.HclBlock, ctx *hcl.EvalContext, scope string) error {
	strategy, set, err := workerspec.OptionalKnownString(block, ctx, "strategy", scope)
	if err != nil {
		return err
	}
	if !set {
		return nil
	}
	switch strategy {
	case "rebase", "merge", "squash":
		cfg.Strategy = strategy
	default:
		return fmt.Errorf("%s strategy must be one of \"rebase\", \"merge\", or \"squash\"", scope)
	}
	return nil
}

func decodeMergeMaxReworks(cfg *Config, block *golden.HclBlock, ctx *hcl.EvalContext, scope string) error {
	maxReworks, err := workerspec.OptionalWholeInt(block, ctx, "max_reworks", 2, scope)
	if err != nil {
		return err
	}
	if maxReworks < 0 {
		return fmt.Errorf("%s max_reworks must be non-negative", scope)
	}
	set := false
	if attr, ok := block.Attributes()["max_reworks"]; ok {
		val, diags := attr.Expr.Value(ctx)
		if diags.HasErrors() {
			return diags
		}
		unmarked, _ := val.UnmarkDeep()
		set = !unmarked.IsNull()
	}
	cfg.MaxReworksSet = set
	if set {
		cfg.MaxReworks = maxReworks
		return nil
	}
	if count, ok := StaticSourceBranchCount(cfg.Sources); ok {
		cfg.MaxReworks = count
		return nil
	}
	// Dynamic/apply-time sources keep the omitted marker; apply-time materialization
	// derives the default from the resolved branch count.
	cfg.MaxReworks = 2
	return nil
}

// StaticSourceBranchCount returns the number of upstream branches referenced by a
// plan-time known merge sources value. It reports ok=false when the value is unknown,
// contains a dynamic_worker expansion, or otherwise cannot be counted statically.
func StaticSourceBranchCount(val cty.Value) (int, bool) {
	return sourceBranchCount(val, false)
}

// SourceBranchCount returns the upstream branch cardinality of a merge sources value.
// Unlike StaticSourceBranchCount it also accepts an already-expanded dynamic_worker
// value whose workers map or work_branches list is known even while individual branch
// names are still unpublished.
func SourceBranchCount(val cty.Value) (int, bool) {
	return sourceBranchCount(val, true)
}

func sourceBranchCount(val cty.Value, expandedDynamic bool) (int, bool) {
	if val == cty.NilVal {
		return 0, false
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() {
		return 0, false
	}
	vt := unmarked.Type()
	switch {
	case vt.IsObjectType() || vt.IsMapType():
		return sourceElementBranchCount(unmarked, expandedDynamic)
	case vt.IsTupleType(), vt.IsListType(), vt.IsSetType():
		if vt.IsSetType() && !unmarked.Length().IsKnown() {
			// A set containing unknown elements may still coalesce with known
			// duplicates. Static block-reference elements still have known
			// stable identities, so count distinct identities; anything else
			// keeps unknown cardinality until publication resolves it.
			return staticSetSourceBranchCount(unmarked)
		}
		total := 0
		for it := unmarked.ElementIterator(); it.Next(); {
			_, elem := it.Element()
			n, ok := sourceElementBranchCount(elem, expandedDynamic)
			if !ok {
				return 0, false
			}
			total += n
		}
		return total, true
	default:
		return 0, false
	}
}

func staticSetSourceBranchCount(val cty.Value) (int, bool) {
	identities := make(map[string]struct{})
	for it := val.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		identity, ok := canonicalSingletonSourceIdentity(elem)
		if !ok {
			return 0, false
		}
		identities[identity] = struct{}{}
	}
	return len(identities), true
}

func canonicalSingletonSourceIdentity(elem cty.Value) (string, bool) {
	if elem == cty.NilVal {
		return "", false
	}
	unmarked, _ := elem.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().IsObjectType() {
		return "", false
	}
	kind := mergeSourceKind(unmarked)
	switch kind {
	case "worker", "merge", "serialized_worker":
	default:
		return "", false
	}
	if identity, ok := knownIdentityAttr(unmarked, "address"); ok {
		return kind + "|address:" + identity, true
	}
	if identity, ok := knownIdentityAttr(unmarked, "name"); ok {
		return kind + "|name:" + identity, true
	}
	return "", false
}

func knownIdentityAttr(val cty.Value, name string) (string, bool) {
	if !val.Type().HasAttribute(name) {
		return "", false
	}
	attr := val.GetAttr(name)
	unmarked, _ := attr.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.String) {
		return "", false
	}
	identity := strings.TrimSpace(unmarked.AsString())
	return identity, identity != ""
}

func sourceElementBranchCount(elem cty.Value, expandedDynamic bool) (int, bool) {
	if elem == cty.NilVal {
		return 0, false
	}
	unmarked, _ := elem.UnmarkDeep()
	if unmarked.IsNull() || unmarked.Type() == cty.DynamicPseudoType {
		return 0, false
	}
	if !unmarked.Type().IsObjectType() {
		return 0, false
	}
	if !unmarked.IsKnown() {
		// An already-expanded dynamic_worker item keeps its concrete item object
		// type while the element value itself stays unknown until publication.
		// The branch-item shape (work_branch/commit_sha without a source kind)
		// identifies exactly one upstream branch.
		if unmarked.Type().HasAttribute("work_branch") && unmarked.Type().HasAttribute("commit_sha") &&
			!unmarked.Type().HasAttribute("kind") {
			return 1, true
		}
		return 0, false
	}
	switch mergeSourceKind(unmarked) {
	case "worker", "merge", "serialized_worker":
		return 1, true
	case "dynamic_worker":
		if !expandedDynamic {
			return 0, false
		}
		return expandedDynamicWorkerBranchCount(unmarked)
	case "":
		if unmarked.Type().HasAttribute("work_branch") && unmarked.Type().HasAttribute("commit_sha") {
			return 1, true
		}
	}
	return 0, false
}

func expandedDynamicWorkerBranchCount(val cty.Value) (int, bool) {
	if val.Type().HasAttribute("work_branches") {
		branches := val.GetAttr("work_branches")
		unmarked, _ := branches.UnmarkDeep()
		if !unmarked.IsNull() && unmarked.IsKnown() &&
			(unmarked.Type().IsListType() || unmarked.Type().IsSetType() || unmarked.Type().IsTupleType()) {
			if unmarked.Type().IsSetType() && !unmarked.Length().IsKnown() {
				return 0, false
			}
			return collectionLength(unmarked), true
		}
	}
	if val.Type().HasAttribute("workers") {
		workers := val.GetAttr("workers")
		unmarked, _ := workers.UnmarkDeep()
		if !unmarked.IsNull() && unmarked.IsKnown() &&
			(unmarked.Type().IsMapType() || unmarked.Type().IsObjectType()) {
			return collectionLength(unmarked), true
		}
	}
	return 0, false
}

func collectionLength(val cty.Value) int {
	it := val.ElementIterator()
	count := 0
	for it.Next() {
		count++
	}
	return count
}

func decodeMergeGatekeepers(cfg *Config, block *golden.HclBlock, ctx *hcl.EvalContext, scope string) error {
	gatekeeperNames := map[string]struct{}{}
	for _, nested := range block.NestedBlocks() {
		if nested.Type != "gatekeeper" {
			continue
		}
		gk, err := workerspec.DecodeGatekeeper(nested, ctx)
		if err != nil {
			return err
		}
		if _, dup := gatekeeperNames[gk.Name]; dup {
			return fmt.Errorf("%s gatekeeper %q is declared more than once", scope, gk.Name)
		}
		gatekeeperNames[gk.Name] = struct{}{}
		cfg.Gatekeepers = append(cfg.Gatekeepers, gk)
	}
	return nil
}

func decodeMergeSandbox(cfg *Config, block *golden.HclBlock, ctx *hcl.EvalContext, scope string) error {
	sandboxAttr, hasSandbox := block.Attributes()["sandbox"]
	if !hasSandbox {
		return nil
	}
	sandboxVal, diags := sandboxAttr.Expr.Value(ctx)
	if diags.HasErrors() {
		return diags
	}
	unmarked, _ := sandboxVal.UnmarkDeep()
	if unmarked.IsNull() {
		return nil
	}
	if err := workerspec.ValidateBlockReference(sandboxVal, "sandbox", scope+" sandbox"); err != nil {
		return err
	}
	cfg.Sandbox = sandboxVal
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
	upstreamURLs, sourceURLs := m.collectSourceURLs(reg)
	url, found, err := mergeUniqueSourceURL(m.Name(), upstreamURLs, sourceURLs)
	if err != nil {
		return "", err
	}
	if found {
		return url, nil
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

func (m *MergeBlock) collectSourceURLs(reg ModuleRegistry) (map[string]struct{}, map[string]struct{}) {
	upstreamURLs := map[string]struct{}{}
	if m.planned.UpstreamURL != "" {
		upstreamURLs[m.planned.UpstreamURL] = struct{}{}
	}
	sourceURLs := map[string]struct{}{}
	if attr, ok := m.HclBlock().Attributes()["upstream"]; ok {
		collectMergeExprURLs(reg, attr.Expr, upstreamURLs, map[string]struct{}{})
	}
	if attr, ok := m.HclBlock().Attributes()["sources"]; ok {
		collectMergeExprURLs(reg, attr.Expr, sourceURLs, map[string]struct{}{})
	}
	return upstreamURLs, sourceURLs
}

func collectMergeExprURLs(reg ModuleRegistry, expr hcl.Expression, urls map[string]struct{}, visitedLocals map[string]struct{}) {
	if expr == nil {
		return
	}
	for _, traversal := range expr.Variables() {
		collectMergeTraversalURLs(reg, traversal, urls, visitedLocals)
	}
}

func collectMergeTraversalURLs(reg ModuleRegistry, traversal hcl.Traversal, urls map[string]struct{}, visitedLocals map[string]struct{}) {
	switch traversal.RootName() {
	case "local":
		collectMergeLocalURLs(reg, traversal, urls, visitedLocals)
	case "source":
		collectMergeSourceURLs(reg, traversal, urls)
	case "worker", "dynamic_worker", "merge", "serialized_worker":
		collectMergeWorkerURLs(reg, traversal, urls)
	case "var":
		collectMergeVariableURLs(reg, traversal, urls)
	case "module":
		collectMergeModuleURLs(reg, traversal, urls)
	}
}

func collectMergeLocalURLs(reg ModuleRegistry, traversal hcl.Traversal, urls map[string]struct{}, visitedLocals map[string]struct{}) {
	if len(traversal) < 2 {
		return
	}
	localAttr, ok := traversal[1].(hcl.TraverseAttr)
	if !ok {
		return
	}
	if _, seen := visitedLocals[localAttr.Name]; seen {
		return
	}
	visitedLocals[localAttr.Name] = struct{}{}
	if localExpr, exists := reg.ResolveLocalExpr(localAttr.Name); exists {
		collectMergeExprURLs(reg, localExpr, urls, visitedLocals)
	}
}

func collectMergeSourceURLs(reg ModuleRegistry, traversal hcl.Traversal, urls map[string]struct{}) {
	if len(traversal) < 2 {
		return
	}
	srcAttr, ok := traversal[1].(hcl.TraverseAttr)
	if !ok {
		return
	}
	if u, exists := reg.LookupSourceURL(srcAttr.Name); exists && u != "" {
		urls[u] = struct{}{}
	}
}

func collectMergeWorkerURLs(reg ModuleRegistry, traversal hcl.Traversal, urls map[string]struct{}) {
	if len(traversal) < 2 {
		return
	}
	wAttr, ok := traversal[1].(hcl.TraverseAttr)
	if !ok {
		return
	}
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
		addMergeURLs(urls, found)
	}
}

func collectMergeVariableURLs(reg ModuleRegistry, traversal hcl.Traversal, urls map[string]struct{}) {
	if len(traversal) < 2 {
		return
	}
	vAttr, ok := traversal[1].(hcl.TraverseAttr)
	if !ok {
		return
	}
	if varURLs, exists := reg.LookupVariableSourceURLs(vAttr.Name); exists {
		addMergeURLs(urls, varURLs)
	}
}

func collectMergeModuleURLs(reg ModuleRegistry, traversal hcl.Traversal, urls map[string]struct{}) {
	addr, outputName, ok := workerspec.ParseModuleOutputTraversal(traversal)
	if !ok {
		return
	}
	if modURLs, exists := reg.LookupModuleOutputSourceURLs(addr, outputName); exists {
		addMergeURLs(urls, modURLs)
	}
}

func addMergeURLs(urls map[string]struct{}, candidates []string) {
	for _, u := range candidates {
		if u != "" {
			urls[u] = struct{}{}
		}
	}
}

func mergeUniqueSourceURL(name string, upstreamURLs, sourceURLs map[string]struct{}) (string, bool, error) {
	if len(upstreamURLs) > 1 {
		return "", false, fmt.Errorf("merge %q upstream references multiple distinct source repositories", name)
	}
	if len(sourceURLs) > 1 {
		return "", false, fmt.Errorf("merge %q references multiple distinct source repositories", name)
	}

	urls := map[string]struct{}{}
	for u := range upstreamURLs {
		urls[u] = struct{}{}
	}
	for u := range sourceURLs {
		if len(upstreamURLs) > 0 {
			if _, ok := upstreamURLs[u]; !ok {
				return "", false, fmt.Errorf("merge %q references multiple distinct source repositories", name)
			}
		}
		urls[u] = struct{}{}
	}
	if len(urls) > 1 {
		return "", false, fmt.Errorf("merge %q references multiple distinct source repositories", name)
	}
	for u := range urls {
		return u, true, nil
	}
	return "", false, nil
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

const mergeSourcesBlockRefMessage = "%s sources must reference worker, dynamic_worker, merge, or serialized_worker blocks directly, not branch strings"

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
		return fmt.Errorf("%s sources must reference worker, dynamic_worker, merge, or serialized_worker blocks directly, not %s", scope, vt.FriendlyName())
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
		return fmt.Errorf("%s sources elements must reference worker, dynamic_worker, merge, or serialized_worker blocks directly, not %s", scope, vt.FriendlyName())
	}
	kind := mergeSourceKind(unmarked)
	switch kind {
	case "worker", "merge", "dynamic_worker", "serialized_worker":
		if err := corespec.ValidateBlockReference(unmarked, kind, scope+" sources element"); err != nil {
			return err
		}
		return nil
	case "source":
		return fmt.Errorf("%s sources must reference worker, dynamic_worker, merge, or serialized_worker blocks directly; a source block cannot be merged", scope)
	case "":
		if _, hasSource := vt.AttributeTypes()["source"]; hasSource {
			return fmt.Errorf("%s sources must reference worker, dynamic_worker, merge, or serialized_worker blocks directly; a { source, ref } fallback is not a merge candidate", scope)
		}
		if _, hasWorkBranch := vt.AttributeTypes()["work_branch"]; hasWorkBranch {
			if _, hasSHA := vt.AttributeTypes()["commit_sha"]; hasSHA {
				// Single dynamic_worker instance object.
				return nil
			}
		}
		return fmt.Errorf("%s sources elements must reference worker, dynamic_worker, merge, or serialized_worker blocks directly", scope)
	default:
		return fmt.Errorf("%s sources must reference worker, dynamic_worker, merge, or serialized_worker blocks directly, got kind %q", scope, kind)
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
