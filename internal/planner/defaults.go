package planner

import (
	"fmt"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	trapspec "github.com/lonegunmanb/sofa/internal/trap/spec"
	"github.com/zclconf/go-cty/cty"
)

type SingletonStatus uint8

const (
	SingletonNone SingletonStatus = iota
	SingletonUnique
	SingletonAmbiguous
)

type InheritedSingleton struct {
	Status SingletonStatus
	Name   string
	Value  cty.Value
	Names  []string
	Origin string
}

type InheritedSingletons struct {
	Sandbox       InheritedSingleton
	Harness       InheritedSingleton
	ModelProvider InheritedSingleton
}

type RootDefaults struct {
	Sources        []string
	Sandboxes      []string
	Harnesses      []string
	ModelProviders []string
}

func InspectRootDefaults(blocks []*golden.HclBlock) RootDefaults {
	var defaults RootDefaults
	for _, block := range blocks {
		if block == nil || len(block.Labels) != 2 || block.Labels[0] != "" {
			continue
		}
		switch block.Type {
		case "source":
			defaults.Sources = append(defaults.Sources, block.Labels[1])
		case "sandbox":
			defaults.Sandboxes = append(defaults.Sandboxes, block.Labels[1])
		case "harness":
			defaults.Harnesses = append(defaults.Harnesses, block.Labels[1])
		case "model_provider":
			defaults.ModelProviders = append(defaults.ModelProviders, block.Labels[1])
		}
	}
	return defaults
}

func (d RootDefaults) ResolveDefaultSandbox(consumerAddr string) (string, error) {
	switch len(d.Sandboxes) {
	case 0:
		return "", fmt.Errorf("%s requires a sandbox, but the root module declares no sandbox block", consumerAddr)
	case 1:
		return d.Sandboxes[0], nil
	default:
		return "", fmt.Errorf(
			"%s encounters multiple sandbox blocks in the root module (%s); set sandbox explicitly",
			consumerAddr,
			strings.Join(d.Sandboxes, ", "),
		)
	}
}

func (d RootDefaults) ResolveDefaultHarness(consumerAddr string) (string, error) {
	switch len(d.Harnesses) {
	case 0:
		return "", fmt.Errorf("%s requires a harness, but the root module declares no harness block", consumerAddr)
	case 1:
		return d.Harnesses[0], nil
	default:
		return "", fmt.Errorf(
			"%s encounters multiple harness blocks in the root module (%s); set harness explicitly",
			consumerAddr,
			strings.Join(d.Harnesses, ", "),
		)
	}
}

func (d RootDefaults) ResolveDefaultModelProvider(consumerAddr string) (*string, error) {
	switch len(d.ModelProviders) {
	case 0:
		return nil, nil
	case 1:
		name := d.ModelProviders[0]
		return &name, nil
	default:
		return nil, fmt.Errorf(
			"%s encounters multiple model_provider blocks in the root module (%s); set model_provider explicitly",
			consumerAddr,
			strings.Join(d.ModelProviders, ", "),
		)
	}
}

type omittedPreserve struct {
	name         string
	blockIndex   int
	upstreamExpr hcl.Expression
}

func applyModuleDefaults(
	blocks []*golden.HclBlock,
	modulePrefix string,
	moduleLabel string,
	inherited InheritedSingletons,
) ([]*golden.HclBlock, InheritedSingletons, error) {
	defaults := InspectRootDefaults(blocks)
	usedInherited := resolveUsedInherited(defaults, inherited)

	result := append([]*golden.HclBlock(nil), blocks...)
	localSingletons, preserves := collectModuleDeclarations(blocks)
	if err := applyPreserveURLOmissions(result, preserves, defaults, moduleLabel); err != nil {
		return nil, InheritedSingletons{}, err
	}

	resolver := moduleDefaultResolver{
		modulePrefix: modulePrefix,
		moduleLabel:  moduleLabel,
		local:        defaults,
		inherited:    inherited,
	}
	for index, block := range result {
		if block == nil || len(block.Labels) != 2 {
			continue
		}
		updated, err := injectBlockModuleDefaults(block, resolver, defaults, localSingletons)
		if err != nil {
			return nil, InheritedSingletons{}, err
		}
		result[index] = updated
	}
	return result, usedInherited, nil
}

func resolveUsedInherited(defaults RootDefaults, inherited InheritedSingletons) InheritedSingletons {
	var usedInherited InheritedSingletons
	if len(defaults.Sandboxes) == 0 && inherited.Sandbox.Status == SingletonUnique {
		usedInherited.Sandbox = inherited.Sandbox
	}
	if len(defaults.Harnesses) == 0 && inherited.Harness.Status == SingletonUnique {
		usedInherited.Harness = inherited.Harness
	}
	if len(defaults.ModelProviders) == 0 && inherited.ModelProvider.Status == SingletonUnique {
		usedInherited.ModelProvider = inherited.ModelProvider
	}
	return usedInherited
}

func collectModuleDeclarations(blocks []*golden.HclBlock) (map[string]*golden.HclBlock, []omittedPreserve) {
	localSingletons := map[string]*golden.HclBlock{}
	var preserves []omittedPreserve
	for index, block := range blocks {
		if block == nil || len(block.Labels) != 2 || block.Labels[0] != "" {
			continue
		}
		switch block.Type {
		case "sandbox", "harness", "model_provider":
			localSingletons[block.Type+"."+block.Labels[1]] = block
		case "preserve":
			if _, explicitURL := block.Body.Attributes["url"]; explicitURL {
				continue
			}
			omitted := omittedPreserve{name: block.Labels[1], blockIndex: index}
			if upstreamAttr, hasUpstream := block.Body.Attributes["upstream"]; hasUpstream {
				omitted.upstreamExpr = upstreamAttr.Expr
			}
			preserves = append(preserves, omitted)
		}
	}
	return localSingletons, preserves
}

func applyPreserveURLOmissions(result []*golden.HclBlock, preserves []omittedPreserve, defaults RootDefaults, moduleLabel string) error {
	if len(preserves) == 0 {
		return nil
	}
	var branchOnly []omittedPreserve
	for _, preserve := range preserves {
		if preserve.upstreamExpr == nil {
			branchOnly = append(branchOnly, preserve)
			continue
		}
		original := result[preserve.blockIndex]
		if traversal, ok := upstreamURLTraversal(preserve.upstreamExpr, original.TypeRange); ok {
			result[preserve.blockIndex] = cloneBlockWithTraversalAttribute(original, "url", traversal)
		}
	}
	if len(branchOnly) == 0 {
		return nil
	}
	switch len(defaults.Sources) {
	case 0:
		return fmt.Errorf(
			"preserve %q omits url, but no source block is declared in %s",
			branchOnly[0].name,
			moduleLabel,
		)
	case 1:
	default:
		return fmt.Errorf(
			"preserve %q omits url, but multiple source blocks are declared in %s (%s); set url explicitly",
			branchOnly[0].name,
			moduleLabel,
			strings.Join(defaults.Sources, ", "),
		)
	}
	sourceName := defaults.Sources[0]
	for _, preserve := range branchOnly {
		original := result[preserve.blockIndex]
		traversal := hcl.Traversal{
			hcl.TraverseRoot{Name: "source", SrcRange: original.TypeRange},
			hcl.TraverseAttr{Name: sourceName, SrcRange: original.TypeRange},
			hcl.TraverseAttr{Name: "url", SrcRange: original.TypeRange},
		}
		result[preserve.blockIndex] = cloneBlockWithTraversalAttribute(original, "url", traversal)
	}
	return nil
}

func injectBlockModuleDefaults(
	block *golden.HclBlock,
	resolver moduleDefaultResolver,
	defaults RootDefaults,
	localSingletons map[string]*golden.HclBlock,
) (*golden.HclBlock, error) {
	switch block.Type {
	case "worker":
		return injectWorkerModuleDefaults(block, resolver)
	case "dynamic_worker", "serialized_worker":
		return injectDynamicWorkerModuleDefaults(block, resolver)
	case "merge":
		return injectMergeModuleDefaults(block, resolver)
	case "action":
		return injectToolActionModuleDefaults(block, resolver)
	case "trap":
		return injectTrapModuleDefaults(block, resolver)
	case "arbitrator":
		return injectArbitratorModuleDefaults(block, resolver)
	case "module":
		return injectModuleSingletonDeps(block, defaults, localSingletons), nil
	default:
		return block, nil
	}
}

type moduleDefaultResolver struct {
	modulePrefix string
	moduleLabel  string
	local        RootDefaults
	inherited    InheritedSingletons
}

// trapConsumerLabel names a trap in default-injection diagnostics as
// `trap "<type>" "<name>"`, falling back to the canonical address inside nested
// modules so the module path is never lost.
func (r moduleDefaultResolver) trapConsumerLabel(block *golden.HclBlock) string {
	quoted := fmt.Sprintf("trap %q %q", block.Labels[0], block.Labels[1])
	raw := "trap." + block.Labels[0] + "." + block.Labels[1]
	if canonical := r.canonicalAddr(raw); canonical != raw {
		return canonical
	}
	return quoted
}

func (r moduleDefaultResolver) canonicalAddr(localAddr string) string {
	if r.modulePrefix == "" {
		return localAddr
	}
	return r.modulePrefix + "." + localAddr
}

func resolveDimensionDefault(
	dimName string,
	localNames []string,
	inh InheritedSingleton,
	moduleLabel string,
	consumerCanonicalAddr string,
	required bool,
	allowNull bool,
) (string, error) {
	nullHint := ""
	if allowNull {
		nullHint = " or null"
	}
	switch len(localNames) {
	case 1:
		return localNames[0], nil
	case 0:
		switch inh.Status {
		case SingletonUnique:
			return inh.Name, nil
		case SingletonAmbiguous:
			return "", fmt.Errorf(
				"%s encounters multiple %s blocks inherited from %s (%s); set %s explicitly%s",
				consumerCanonicalAddr,
				dimName,
				inh.Origin,
				strings.Join(inh.Names, ", "),
				dimName,
				nullHint,
			)
		default:
			if !required {
				return "", nil
			}
			if moduleLabel == "root module" {
				return "", fmt.Errorf("%s requires a %s, but the root module declares no %s block", consumerCanonicalAddr, dimName, dimName)
			}
			return "", fmt.Errorf("%s requires a %s, but neither %s nor any ancestor module declares a %s block", consumerCanonicalAddr, dimName, moduleLabel, dimName)
		}
	default:
		return "", fmt.Errorf(
			"%s encounters multiple %s blocks in %s (%s); set %s explicitly%s",
			consumerCanonicalAddr,
			dimName,
			moduleLabel,
			strings.Join(localNames, ", "),
			dimName,
			nullHint,
		)
	}
}

func resolveMissingWorkerDefaultTraversals(
	attrs map[string]*hclsyntax.Attribute,
	consumerAddr string,
	posRange hcl.Range,
	resolver moduleDefaultResolver,
) (map[string]hcl.Traversal, error) {
	injections := map[string]hcl.Traversal{}
	canonical := resolver.canonicalAddr(consumerAddr)
	if _, explicit := attrs["sandbox"]; !explicit {
		name, err := resolveDimensionDefault("sandbox", resolver.local.Sandboxes, resolver.inherited.Sandbox, resolver.moduleLabel, canonical, true, false)
		if err != nil {
			return nil, err
		}
		injections["sandbox"] = hcl.Traversal{
			hcl.TraverseRoot{Name: "sandbox", SrcRange: posRange},
			hcl.TraverseAttr{Name: name, SrcRange: posRange},
		}
	}
	if _, explicit := attrs["harness"]; !explicit {
		name, err := resolveDimensionDefault("harness", resolver.local.Harnesses, resolver.inherited.Harness, resolver.moduleLabel, canonical, true, false)
		if err != nil {
			return nil, err
		}
		injections["harness"] = hcl.Traversal{
			hcl.TraverseRoot{Name: "harness", SrcRange: posRange},
			hcl.TraverseAttr{Name: name, SrcRange: posRange},
		}
	}
	if _, explicit := attrs["model_provider"]; !explicit {
		name, err := resolveDimensionDefault("model_provider", resolver.local.ModelProviders, resolver.inherited.ModelProvider, resolver.moduleLabel, canonical, false, true)
		if err != nil {
			return nil, err
		}
		if name != "" {
			injections["model_provider"] = hcl.Traversal{
				hcl.TraverseRoot{Name: "model_provider", SrcRange: posRange},
				hcl.TraverseAttr{Name: name, SrcRange: posRange},
			}
		}
	}
	return injections, nil
}

func injectWorkerModuleDefaults(block *golden.HclBlock, resolver moduleDefaultResolver) (*golden.HclBlock, error) {
	address := block.Labels[1]
	injections, err := resolveMissingWorkerDefaultTraversals(
		block.Body.Attributes,
		"worker."+address,
		block.TypeRange,
		resolver,
	)
	if err != nil {
		return nil, err
	}
	if len(injections) == 0 {
		return block, nil
	}
	return cloneBlockWithTraversalAttributes(block, injections), nil
}

func injectDynamicWorkerModuleDefaults(block *golden.HclBlock, resolver moduleDefaultResolver) (*golden.HclBlock, error) {
	// Workers elements are expression-generated objects, so the inherited singletons cannot
	// be rewritten into the block. Order the block after the module-unique singletons it
	// inherits from instead, so they are always ready before Apply-time list evaluation.
	// Only singletons declared in this module produce edges: inherited ones are evaluated by
	// an ancestor module and are therefore already available, and referring to them by their
	// local address would be an invalid `depends_on` entry.
	var candidates []hcl.Traversal
	addCandidate := func(kind string, localNames []string) {
		if len(localNames) != 1 {
			// Ambiguity and absence are reported per workers element by the decoder, which
			// keeps the exact `worker "<name>" ...` error texts.
			return
		}
		candidates = append(candidates, hcl.Traversal{
			hcl.TraverseRoot{Name: kind, SrcRange: block.TypeRange},
			hcl.TraverseAttr{Name: localNames[0], SrcRange: block.TypeRange},
		})
	}
	addCandidate("sandbox", resolver.local.Sandboxes)
	addCandidate("harness", resolver.local.Harnesses)
	addCandidate("model_provider", resolver.local.ModelProviders)
	if len(candidates) == 0 {
		return block, nil
	}
	return addDependsOnTraversals(block, candidates), nil
}

func injectMergeModuleDefaults(block *golden.HclBlock, resolver moduleDefaultResolver) (*golden.HclBlock, error) {
	if _, explicit := block.Body.Attributes["sandbox"]; explicit {
		return block, nil
	}
	hasGatekeeper := false
	for _, nested := range block.NestedBlocks() {
		if nested.Type == "gatekeeper" || (nested.Type == "dynamic" && len(nested.Labels) == 1 && nested.Labels[0] == "gatekeeper") {
			hasGatekeeper = true
			break
		}
	}
	if !hasGatekeeper {
		return block, nil
	}
	name, err := resolveDimensionDefault(
		"sandbox",
		resolver.local.Sandboxes,
		resolver.inherited.Sandbox,
		resolver.moduleLabel,
		resolver.canonicalAddr("merge."+block.Labels[1]),
		true,
		false,
	)
	if err != nil {
		return nil, err
	}
	return cloneBlockWithTraversalAttribute(block, "sandbox", hcl.Traversal{
		hcl.TraverseRoot{Name: "sandbox", SrcRange: block.TypeRange},
		hcl.TraverseAttr{Name: name, SrcRange: block.TypeRange},
	}), nil
}

// injectToolActionModuleDefaults binds the orthogonal sandbox singleton to
// `action "tool"` blocks. git_push and github_pr reject the sandbox argument, so they are
// left untouched.
func injectToolActionModuleDefaults(block *golden.HclBlock, resolver moduleDefaultResolver) (*golden.HclBlock, error) {
	if block.Labels[0] != actionspec.TypeTool {
		return block, nil
	}
	if _, explicit := block.Body.Attributes["sandbox"]; explicit {
		return block, nil
	}
	name, err := resolveDimensionDefault(
		"sandbox",
		resolver.local.Sandboxes,
		resolver.inherited.Sandbox,
		resolver.moduleLabel,
		resolver.canonicalAddr("action."+block.Labels[0]+"."+block.Labels[1]),
		true,
		false,
	)
	if err != nil {
		return nil, err
	}
	return cloneBlockWithTraversalAttribute(block, "sandbox", hcl.Traversal{
		hcl.TraverseRoot{Name: "sandbox", SrcRange: block.TypeRange},
		hcl.TraverseAttr{Name: name, SrcRange: block.TypeRange},
	}), nil
}

// injectTrapModuleDefaults binds the orthogonal sandbox singleton to
// `trap "probe"` blocks. Every other trap type rejects the sandbox argument, so they are
// left untouched.
func injectTrapModuleDefaults(block *golden.HclBlock, resolver moduleDefaultResolver) (*golden.HclBlock, error) {
	if block.Labels[0] != trapspec.TypeProbe {
		return block, nil
	}
	if _, explicit := block.Body.Attributes["sandbox"]; explicit {
		return block, nil
	}
	name, err := resolveDimensionDefault(
		"sandbox",
		resolver.local.Sandboxes,
		resolver.inherited.Sandbox,
		resolver.moduleLabel,
		resolver.trapConsumerLabel(block),
		true,
		false,
	)
	if err != nil {
		return nil, err
	}
	return cloneBlockWithTraversalAttribute(block, "sandbox", hcl.Traversal{
		hcl.TraverseRoot{Name: "sandbox", SrcRange: block.TypeRange},
		hcl.TraverseAttr{Name: name, SrcRange: block.TypeRange},
	}), nil
}

// injectArbitratorModuleDefaults binds the orthogonal harness and model_provider root
// singletons to `expert1` / `expert2` blocks that omit them. The references are injected at
// the AST level so Golden records a real topology edge and the experts can never be
// evaluated before the singletons they inherit.
func injectArbitratorModuleDefaults(block *golden.HclBlock, resolver moduleDefaultResolver) (*golden.HclBlock, error) {
	consumerPrefix := "arbitrator." + block.Labels[0] + "." + block.Labels[1]
	hasDynamicExpert := false
	type expertInjection struct {
		index      int
		injections map[string]hcl.Traversal
	}
	var injections []expertInjection
	for index, nested := range block.NestedBlocks() {
		if nested.Type == "dynamic" {
			if len(nested.Labels) == 1 && (nested.Labels[0] == "expert1" || nested.Labels[0] == "expert2") {
				hasDynamicExpert = true
			}
			continue
		}
		if nested.Type != "expert1" && nested.Type != "expert2" {
			continue
		}
		expertInjections, err := resolveMissingArbitratorExpertDefaultTraversals(
			nested,
			consumerPrefix+"."+nested.Type,
			resolver,
		)
		if err != nil {
			return nil, err
		}
		if len(expertInjections) > 0 {
			injections = append(injections, expertInjection{index: index, injections: expertInjections})
		}
	}
	if hasDynamicExpert {
		// `dynamic "expert1"` bodies are expression generated, so the singletons cannot be
		// rewritten into them. Order the arbitrator after the module-local singletons it may
		// inherit from instead, so they are always ready before Apply-time evaluation.
		return addArbitratorSingletonDeps(block, resolver), nil
	}
	if len(injections) == 0 {
		return block, nil
	}
	syntaxBlock := golden.CloneHclSyntaxBlock(block.Block)
	writeBlock := cloneWriteBlock(block)
	for _, injection := range injections {
		syntaxExpert := syntaxBlock.Body.Blocks[injection.index]
		writeExpert := writeBlock.Body().Blocks()[injection.index]
		for attributeName, traversal := range injection.injections {
			setSyntaxAndWriteTraversalAttr(syntaxExpert, writeExpert, attributeName, traversal)
		}
	}
	return golden.NewHclBlock(syntaxBlock, writeBlock, block.ForEach), nil
}

func resolveMissingArbitratorExpertDefaultTraversals(
	expert *golden.HclBlock,
	consumerAddr string,
	resolver moduleDefaultResolver,
) (map[string]hcl.Traversal, error) {
	injections := map[string]hcl.Traversal{}
	canonical := resolver.canonicalAddr(consumerAddr)
	if _, explicit := expert.Body.Attributes["harness"]; !explicit {
		name, err := resolveDimensionDefault(
			"harness",
			resolver.local.Harnesses,
			resolver.inherited.Harness,
			resolver.moduleLabel,
			canonical,
			true,
			false,
		)
		if err != nil {
			return nil, err
		}
		injections["harness"] = hcl.Traversal{
			hcl.TraverseRoot{Name: "harness", SrcRange: expert.TypeRange},
			hcl.TraverseAttr{Name: name, SrcRange: expert.TypeRange},
		}
	}
	if _, explicit := expert.Body.Attributes["model_provider"]; !explicit {
		name, err := resolveDimensionDefault(
			"model_provider",
			resolver.local.ModelProviders,
			resolver.inherited.ModelProvider,
			resolver.moduleLabel,
			canonical,
			false,
			true,
		)
		if err != nil {
			return nil, err
		}
		if name != "" {
			injections["model_provider"] = hcl.Traversal{
				hcl.TraverseRoot{Name: "model_provider", SrcRange: expert.TypeRange},
				hcl.TraverseAttr{Name: name, SrcRange: expert.TypeRange},
			}
		}
	}
	return injections, nil
}

func addArbitratorSingletonDeps(block *golden.HclBlock, resolver moduleDefaultResolver) *golden.HclBlock {
	candidates := make([]hcl.Traversal, 0, 2)
	for _, dimension := range []struct {
		kind  string
		names []string
	}{
		{kind: "harness", names: resolver.local.Harnesses},
		{kind: "model_provider", names: resolver.local.ModelProviders},
	} {
		if len(dimension.names) != 1 {
			// Absence and ambiguity are reported per expert by the decoder, which keeps the
			// exact `arbitrator "duo_review" "<name>" expertN ...` diagnostics.
			continue
		}
		candidates = append(candidates, hcl.Traversal{
			hcl.TraverseRoot{Name: dimension.kind, SrcRange: block.TypeRange},
			hcl.TraverseAttr{Name: dimension.names[0], SrcRange: block.TypeRange},
		})
	}
	if len(candidates) == 0 {
		return block
	}
	return addDependsOnTraversals(block, candidates)
}

func injectModuleSingletonDeps(
	block *golden.HclBlock,
	defaults RootDefaults,
	localSingletons map[string]*golden.HclBlock,
) *golden.HclBlock {
	var candidates []hcl.Traversal
	addCandidate := func(kind, name string) {
		addr := kind + "." + name
		if sb := localSingletons[addr]; sb != nil && blockReferencesModule(sb, block.Labels[1]) {
			return
		}
		candidates = append(candidates, hcl.Traversal{
			hcl.TraverseRoot{Name: kind, SrcRange: block.TypeRange},
			hcl.TraverseAttr{Name: name, SrcRange: block.TypeRange},
		})
	}
	if len(defaults.Sandboxes) == 1 {
		addCandidate("sandbox", defaults.Sandboxes[0])
	}
	if len(defaults.Harnesses) == 1 {
		addCandidate("harness", defaults.Harnesses[0])
	}
	if len(defaults.ModelProviders) == 1 {
		addCandidate("model_provider", defaults.ModelProviders[0])
	}
	if len(candidates) == 0 {
		return block
	}
	return addDependsOnTraversals(block, candidates)
}

// addDependsOnTraversals appends the given block traversals to the block's `depends_on`
// tuple, preserving any dependencies the operator already declared.
func addDependsOnTraversals(block *golden.HclBlock, candidates []hcl.Traversal) *golden.HclBlock {
	var existingExprs []hclsyntax.Expression
	existingNames := map[string]struct{}{}
	var existingTokens hclwrite.Tokens
	if depAttr, hasDep := block.Body.Attributes["depends_on"]; hasDep {
		tupleExpr, ok := depAttr.Expr.(*hclsyntax.TupleConsExpr)
		if !ok {
			return block
		}
		existingExprs = append(existingExprs, tupleExpr.Exprs...)
		for _, expr := range tupleExpr.Exprs {
			if st, ok := expr.(*hclsyntax.ScopeTraversalExpr); ok {
				existingNames[traversalAddr(st.Traversal)] = struct{}{}
			}
		}
		if wrapped, hasWrapped := block.Attributes()["depends_on"]; hasWrapped {
			existingTokens = trimTupleTokens(wrapped.ExprTokens())
		}
	}

	var toAdd []hcl.Traversal
	for _, tr := range candidates {
		addr := traversalAddr(tr)
		if _, exists := existingNames[addr]; !exists {
			toAdd = append(toAdd, tr)
			existingNames[addr] = struct{}{}
		}
	}
	if len(toAdd) == 0 {
		return block
	}

	allExprs := append([]hclsyntax.Expression(nil), existingExprs...)
	for _, tr := range toAdd {
		allExprs = append(allExprs, &hclsyntax.ScopeTraversalExpr{
			Traversal: tr,
			SrcRange:  block.TypeRange,
		})
	}

	tokens := hclwrite.Tokens{{Type: hclsyntax.TokenOBrack, Bytes: []byte("[")}}
	wroteAny := false
	if len(existingTokens) > 0 {
		tokens = append(tokens, existingTokens...)
		wroteAny = true
	}
	for _, tr := range toAdd {
		if wroteAny {
			tokens = append(tokens, &hclwrite.Token{Type: hclsyntax.TokenComma, Bytes: []byte(",")})
		}
		tokens = append(tokens, hclwrite.TokensForTraversal(tr)...)
		wroteAny = true
	}
	tokens = append(tokens, &hclwrite.Token{Type: hclsyntax.TokenCBrack, Bytes: []byte("]")})

	syntaxBlock := golden.CloneHclSyntaxBlock(block.Block)
	syntaxBlock.Body.Attributes["depends_on"] = &hclsyntax.Attribute{
		Name: "depends_on",
		Expr: &hclsyntax.TupleConsExpr{
			Exprs:     allExprs,
			SrcRange:  block.TypeRange,
			OpenRange: block.TypeRange,
		},
		SrcRange:    block.TypeRange,
		NameRange:   block.TypeRange,
		EqualsRange: block.TypeRange,
	}
	writeBlock := cloneWriteBlock(block)
	writeBlock.Body().SetAttributeRaw("depends_on", tokens)
	return golden.NewHclBlock(syntaxBlock, writeBlock, block.ForEach)
}

func blockReferencesModule(block *golden.HclBlock, moduleName string) bool {
	referenced := false
	walkPositiveBlockTraversals(block, false, func(traversal hcl.Traversal) {
		if len(traversal) >= 2 && traversal.RootName() == "module" {
			if attr, ok := traversal[1].(hcl.TraverseAttr); ok && attr.Name == moduleName {
				referenced = true
			}
		}
	})
	return referenced
}

func traversalAddr(tr hcl.Traversal) string {
	var parts []string
	for _, step := range tr {
		switch s := step.(type) {
		case hcl.TraverseRoot:
			parts = append(parts, s.Name)
		case hcl.TraverseAttr:
			parts = append(parts, s.Name)
		}
	}
	return strings.Join(parts, ".")
}

func trimTupleTokens(tokens hclwrite.Tokens) hclwrite.Tokens {
	start := -1
	end := -1
	for i, tok := range tokens {
		if tok.Type == hclsyntax.TokenOBrack {
			start = i + 1
			break
		}
	}
	for i := len(tokens) - 1; i >= 0; i-- {
		if tokens[i].Type == hclsyntax.TokenCBrack {
			end = i
			break
		}
	}
	if start < 0 || end < start {
		return nil
	}
	inner := tokens[start:end]
	hasNonTrivia := false
	for _, tok := range inner {
		if tok.Type != hclsyntax.TokenNewline && tok.Type != hclsyntax.TokenComment {
			hasNonTrivia = true
			break
		}
	}
	if !hasNonTrivia {
		return nil
	}
	return inner
}

func cloneBlockWithTraversalAttributes(
	block *golden.HclBlock,
	injections map[string]hcl.Traversal,
) *golden.HclBlock {
	syntaxBlock := golden.CloneHclSyntaxBlock(block.Block)
	writeBlock := cloneWriteBlock(block)
	for attrName, traversal := range injections {
		setSyntaxAndWriteTraversalAttr(syntaxBlock, writeBlock, attrName, traversal)
	}
	return golden.NewHclBlock(syntaxBlock, writeBlock, block.ForEach)
}

func setSyntaxAndWriteTraversalAttr(
	syntaxBlock *hclsyntax.Block,
	writeBlock *hclwrite.Block,
	attributeName string,
	traversal hcl.Traversal,
) {
	syntaxBlock.Body.Attributes[attributeName] = &hclsyntax.Attribute{
		Name: attributeName,
		Expr: &hclsyntax.ScopeTraversalExpr{
			Traversal: traversal,
			SrcRange:  syntaxBlock.TypeRange,
		},
		SrcRange:    syntaxBlock.TypeRange,
		NameRange:   syntaxBlock.TypeRange,
		EqualsRange: syntaxBlock.TypeRange,
	}
	writeBlock.Body().SetAttributeRaw(attributeName, hclwrite.TokensForTraversal(traversal))
}

func cloneBlockWithTraversalAttribute(
	block *golden.HclBlock,
	attributeName string,
	traversal hcl.Traversal,
) *golden.HclBlock {
	return cloneBlockWithTraversalAttributes(block, map[string]hcl.Traversal{attributeName: traversal})
}

// upstreamURLTraversal rebuilds `<upstream>.url` from the raw `upstream`
// expression so a preserve that omits `url` follows the referenced block
// instance instead of the module's single root source.
func upstreamURLTraversal(expr hcl.Expression, srcRange hcl.Range) (hcl.Traversal, bool) {
	if expr == nil {
		return nil, false
	}
	base, diags := hcl.AbsTraversalForExpr(expr)
	if diags.HasErrors() || len(base) == 0 {
		return nil, false
	}
	traversal := make(hcl.Traversal, 0, len(base)+1)
	traversal = append(traversal, base...)
	traversal = append(traversal, hcl.TraverseAttr{Name: "url", SrcRange: srcRange})
	return traversal, true
}

func cloneWriteBlock(block *golden.HclBlock) *hclwrite.Block {
	labels := append([]string(nil), block.Labels...)
	if len(labels) > 0 && labels[0] == "" {
		labels = labels[1:]
	}
	writeBlock := hclwrite.NewBlock(block.Type, labels)
	for name, attribute := range block.Attributes() {
		writeBlock.Body().SetAttributeRaw(name, attribute.ExprTokens())
	}
	for _, nested := range block.NestedBlocks() {
		writeBlock.Body().AppendBlock(cloneWriteBlock(nested))
	}
	return writeBlock
}
