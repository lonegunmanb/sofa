package applyeval

import (
	"fmt"
	"maps"
	"math"
	"math/big"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/lonegunmanb/golden"
	arbitratorspec "github.com/lonegunmanb/sofa/internal/arbitrator/spec"
	"github.com/lonegunmanb/sofa/internal/config"
	mergespec "github.com/lonegunmanb/sofa/internal/merge/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	nibbrand "github.com/lonegunmanb/sofa/nib/brand"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// MaterializedMerge holds a resolved merge node configuration ready for MergeActor execution.
type MaterializedMerge struct {
	Name             string
	Upstream         corespec.ResolvedUpstream
	SourceURL        string
	Sources          []string
	SourcesKnown     bool
	BranchCount      int
	BranchCountKnown bool
	Strategy         string
	MaxReworks       int
	MaxReworksSet    bool
	Sandbox          cty.Value
	Gatekeepers      []workerspec.GatekeeperConfig
	Tolerations      []string
}

// BoundModule captures a validated child module with runtime inputs materialized into its Plan.
type BoundModule struct {
	Plan      *plan.Plan
	Inputs    map[string]cty.Value
	VarObject cty.Value
}

// EvalReadyWorker materializes a planned worker node into a wholly-known workerspec.Config.
func EvalReadyWorker(ctx *hcl.EvalContext, node plan.NodeSpec, opts ...EvalOption) (workerspec.Config, error) {
	if node.Kind != "worker" {
		return workerspec.Config{}, fmt.Errorf("applyeval: expected worker node, got %q (%s)", node.Kind, node.Address)
	}
	if ctx == nil {
		return workerspec.Config{}, fmt.Errorf("applyeval: eval context is nil")
	}
	evalOpts := resolveEvalOptions(nil, opts)

	baseCfg, err := decodeWorkerConfigFromPlanVal(node.Config, node.Address)
	if err != nil {
		return workerspec.Config{}, err
	}

	deferredExpr := strings.TrimSpace(baseCfg.DeferredExpression)
	if deferredExpr == "" {
		if err := validateMaterializedWorker(&baseCfg, node.Address, ctx); err != nil {
			return workerspec.Config{}, err
		}
		if baseCfg.SourceURL == "" {
			baseCfg.SourceURL = resolveApplySourceURL(ctx, evalOpts, node, "")
		}
		return baseCfg, nil
	}

	evalCtx := withNodeEachContext(ctx, node)
	hostSandbox := workerspec.SandboxRuntimeIsHost(baseCfg.Sandbox)
	workerCtx := attachWorkerLocals(evalCtx, node.Address, baseCfg.Artifacts, baseCfg.Imports, hostSandbox)
	evaluated, err := evalHCLObjectExpression(deferredExpr, workerCtx, node.Address)
	if err != nil {
		return workerspec.Config{}, err
	}

	mat, err := decodeWorkerConfigFromDeferredObject(evaluated, baseCfg, node.Address)
	if err != nil {
		return workerspec.Config{}, err
	}
	if err := validateMaterializedWorker(&mat, node.Address, ctx); err != nil {
		return workerspec.Config{}, err
	}
	if mat.SourceURL == "" {
		mat.SourceURL = resolveApplySourceURL(ctx, evalOpts, node, "")
	}
	return mat, nil
}

// EvalDynamicWorkerList evaluates a dynamic_worker workers list and returns the decoded
// elements in list index order. An empty list yields zero items and no error.
func EvalDynamicWorkerList(
	ctx *hcl.EvalContext,
	node plan.NodeSpec,
	defaults workerspec.InheritedWorkerDefaults,
	opts ...EvalOption,
) ([]workerspec.NamedWorkerItem, error) {
	if node.Kind != "dynamic_worker" {
		return nil, fmt.Errorf("applyeval: expected dynamic_worker node, got %q (%s)", node.Kind, node.Address)
	}
	if ctx == nil {
		return nil, fmt.Errorf("applyeval: eval context is nil")
	}
	evalOpts := resolveEvalOptions(nil, opts)
	expr, err := dynamicWorkerListExpr(node)
	if err != nil {
		return nil, err
	}
	if defaults.Ctx == nil {
		defaults = defaults.WithContext(ctx)
	}
	items, _, err := workerspec.EvalWorkerList(ctx, expr, defaults, node.Address)
	if err != nil {
		return nil, err
	}
	for i := range items {
		mat, mErr := materializeDynamicWorkerItem(ctx, node, items[i], evalOpts)
		if mErr != nil {
			return nil, mErr
		}
		items[i].Config = mat
	}
	return items, nil
}

// workerObjectValueIsKnown reports whether a workers element was fully evaluated, which
// makes its decoded config authoritative at apply time.
func workerObjectValueIsKnown(val cty.Value) bool {
	if val == cty.NilVal {
		return false
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() {
		return false
	}
	return unmarked.IsWhollyKnown()
}

// staticValueExpr exposes an already-evaluated cty value as an hcl.Expression so a plan
// archive that stored the workers value can be re-decoded without re-parsing source.
type staticValueExpr struct {
	val cty.Value
	rng hcl.Range
}

func (e staticValueExpr) Value(*hcl.EvalContext) (cty.Value, hcl.Diagnostics) { return e.val, nil }
func (e staticValueExpr) Range() hcl.Range                                    { return e.rng }
func (e staticValueExpr) StartRange() hcl.Range                               { return e.rng }
func (e staticValueExpr) Variables() []hcl.Traversal                          { return nil }

func dynamicWorkerListExpr(node plan.NodeSpec) (hcl.Expression, error) {
	if raw := strings.TrimSpace(readStringAttr(node.Config, "workers_expr")); raw != "" {
		expr, diags := hclsyntax.ParseExpression([]byte(raw), node.Address+".workers", hcl.InitialPos)
		if diags.HasErrors() {
			return nil, fmt.Errorf("%s workers: %w", node.Address, diags)
		}
		return expr, nil
	}
	if !hasAttr(node.Config, "workers") {
		return nil, fmt.Errorf("%s dynamic_worker missing workers", node.Address)
	}
	return staticValueExpr{
		val: node.Config.GetAttr("workers"),
		rng: hcl.Range{Filename: node.Address},
	}, nil
}

func materializeDynamicWorkerItem(
	ctx *hcl.EvalContext,
	node plan.NodeSpec,
	item workerspec.NamedWorkerItem,
	evalOpts evalOptions,
) (workerspec.Config, error) {
	scope := fmt.Sprintf("%s[%s]", node.Address, item.Name)
	cfg := item.Config
	// A wholly known element object was already decoded by the same value-based worker
	// decoder that re-binds every leaf, so it keeps sensitivity marks and all object-form
	// members. Re-decoding the deferred template would drop those marks.
	var deferredExpr string
	if !workerObjectValueIsKnown(item.Value) {
		deferredExpr = strings.TrimSpace(cfg.DeferredExpression)
	}

	if deferredExpr == "" {
		if err := validateMaterializedWorker(&cfg, scope, ctx); err != nil {
			return workerspec.Config{}, err
		}
		if cfg.SourceURL == "" {
			cfg.SourceURL = resolveApplySourceURL(ctx, evalOpts, node, "")
		}
		return cfg, nil
	}

	hostSandbox := workerspec.SandboxRuntimeIsHost(cfg.Sandbox)
	workerCtx := attachWorkerLocals(withNodeEachContext(ctx, node), scope, cfg.Artifacts, cfg.Imports, hostSandbox)
	evaluated, err := evalHCLObjectExpression(deferredExpr, workerCtx, scope)
	if err != nil {
		return workerspec.Config{}, err
	}
	mat, err := decodeWorkerConfigFromDeferredObject(evaluated, cfg, scope)
	if err != nil {
		return workerspec.Config{}, err
	}
	if err := validateMaterializedWorker(&mat, scope, ctx); err != nil {
		return workerspec.Config{}, err
	}
	if mat.SourceURL == "" {
		mat.SourceURL = resolveApplySourceURL(ctx, evalOpts, node, "")
	}
	return mat, nil
}

// NamedWorkerEval pairs a serialized_worker slice name with its materialized config.
type NamedWorkerEval struct {
	Name   string
	Config workerspec.Config
}

// SerializedWorkerEval is the apply-time materialization of a serialized_worker block:
// the initial upstream triple plus every slice in declaration order.
//
// Unknown reports that the `workers` list itself is still deferred (a `for` over an artifact
// dependent local, an unknown module output, ...). An unknown list is NOT an empty chain: the
// caller must keep the chain pending and re-evaluate on a later pass instead of publishing a
// pass-through result for a chain it could not read (Stage 5 §3.2).
type SerializedWorkerEval struct {
	Address   string
	Name      string
	URL       string
	Ref       string
	CommitSHA string
	Unknown   bool
	Workers   []NamedWorkerEval
}

// serializedWorkerDecoded is the ordered (name, item) decode of a workers expression before any
// slice config is materialized. Freezing the names here keeps dispatch-time evaluation of a
// single slice independent of the whole list.
type serializedWorkerDecoded struct {
	head  SerializedWorkerEval
	items []workerspec.NamedWorkerItem
}

// EvalSerializedWorker materializes a planned serialized_worker node into its initial
// upstream triple and the ordered slice configs. Slices always inherit the parent
// `upstream`; declaration order is preserved verbatim because the runtime dispatches
// them strictly one at a time.
func EvalSerializedWorker(
	ctx *hcl.EvalContext,
	node plan.NodeSpec,
	defaults workerspec.InheritedWorkerDefaults,
	opts ...EvalOption,
) (SerializedWorkerEval, error) {
	evalOpts := resolveEvalOptions(nil, opts)
	dec, err := decodeSerializedWorkerList(ctx, node, defaults)
	if err != nil || dec.head.Unknown {
		return dec.head, err
	}
	out := dec.head
	out.Workers, err = materializeSerializedWorkerSlices(withNodeEachContext(ctx, node), node, dec.items, evalOpts, nil)
	if err != nil {
		return SerializedWorkerEval{}, err
	}
	return out, nil
}

// EvalSerializedWorkerSlice materializes one slice by name and reports whether the workers list
// is currently readable at all. A deferred list is not an error: the caller parks the chain and
// retries instead of failing a resumable run or evaluating a later slice early (§3.2).
func EvalSerializedWorkerSlice(
	ctx *hcl.EvalContext,
	node plan.NodeSpec,
	name string,
	defaults workerspec.InheritedWorkerDefaults,
	opts ...EvalOption,
) (workerspec.Config, bool, error) {
	evalOpts := resolveEvalOptions(nil, opts)
	dec, err := decodeSerializedWorkerList(ctx, node, defaults)
	if err != nil {
		return workerspec.Config{}, false, err
	}
	if dec.head.Unknown {
		return workerspec.Config{}, true, nil
	}
	materialized, err := materializeSerializedWorkerSlices(withNodeEachContext(ctx, node), node, dec.items, evalOpts, []string{name})
	if err != nil {
		return workerspec.Config{}, false, err
	}
	if len(materialized) == 0 {
		return workerspec.Config{}, false, fmt.Errorf("%s serialized_worker has no slice named %q", node.Address, name)
	}
	return materialized[0].Config, false, nil
}

// decodeSerializedWorkerList resolves the workers expression into the frozen ordered
// (name, item) list without materializing any slice config.
func decodeSerializedWorkerList(
	ctx *hcl.EvalContext,
	node plan.NodeSpec,
	defaults workerspec.InheritedWorkerDefaults,
) (serializedWorkerDecoded, error) {
	var dec serializedWorkerDecoded
	if node.Kind != "serialized_worker" {
		return dec, fmt.Errorf("applyeval: expected serialized_worker node, got %q (%s)", node.Kind, node.Address)
	}
	if ctx == nil {
		return dec, fmt.Errorf("applyeval: eval context is nil")
	}
	evalCtx := withNodeEachContext(ctx, node)

	upstream, err := evalApplyUpstream(evalCtx, node.Config, node.Address)
	if err != nil {
		return dec, err
	}
	expr, err := serializedWorkerListExpr(node)
	if err != nil {
		return dec, err
	}
	items, _, err := workerspec.EvalSerializedWorkerList(
		evalCtx,
		expr,
		defaults.WithContext(evalCtx),
		node.Address,
		readStringAttr(node.Config, "upstream_expr"),
	)
	if err != nil {
		return dec, err
	}
	dec.head = SerializedWorkerEval{
		Address:   node.Address,
		Name:      nodeSimpleName(node, readStringAttr(node.Config, "name")),
		URL:       upstream.URL,
		Ref:       upstream.Ref,
		CommitSHA: upstream.CommitSHA,
		// A nil item slice is exactly the deferred-list signal of the frozen
		// EvalSerializedWorkerList contract; a known empty list decodes to an empty slice.
		Unknown: items == nil,
	}
	dec.items = items
	return dec, nil
}

// materializeSerializedWorkerSlices materializes the requested slices in declaration order; a
// nil/empty `only` set materializes every slice.
func materializeSerializedWorkerSlices(
	evalCtx *hcl.EvalContext,
	node plan.NodeSpec,
	items []workerspec.NamedWorkerItem,
	evalOpts evalOptions,
	only []string,
) ([]NamedWorkerEval, error) {
	want := make(map[string]struct{}, len(only))
	for _, name := range only {
		want[name] = struct{}{}
	}
	out := make([]NamedWorkerEval, 0, len(items))
	for _, item := range items {
		if len(want) > 0 {
			if _, ok := want[item.Name]; !ok {
				continue
			}
		}
		mat, err := materializeDynamicWorkerItem(evalCtx, node, item, evalOpts)
		if err != nil {
			return nil, err
		}
		out = append(out, NamedWorkerEval{Name: item.Name, Config: mat})
	}
	return out, nil
}

func serializedWorkerListExpr(node plan.NodeSpec) (hcl.Expression, error) {
	if raw := strings.TrimSpace(readStringAttr(node.Config, "workers_expr")); raw != "" {
		expr, diags := hclsyntax.ParseExpression([]byte(raw), node.Address+".workers", hcl.InitialPos)
		if diags.HasErrors() {
			return nil, fmt.Errorf("%s workers: %w", node.Address, diags)
		}
		return expr, nil
	}
	if !hasAttr(node.Config, "workers") {
		return nil, fmt.Errorf("%s serialized_worker missing workers", node.Address)
	}
	return staticValueExpr{
		val: node.Config.GetAttr("workers"),
		rng: hcl.Range{Filename: node.Address},
	}, nil
}

// EvalMergeBase evaluates a planned merge node's upstream, metadata, and sources.
// When upstream is wholly known while sources still contains Apply-time unknowns (such as
// pending sibling dynamic_worker instances), it returns SourcesKnown = false and Sources = nil
// without error so streaming RunActor dispatch can enqueue completed candidates immediately.
func EvalMergeBase(ctx *hcl.EvalContext, node plan.NodeSpec, opts ...EvalOption) (MaterializedMerge, error) {
	if node.Kind != "merge" {
		return MaterializedMerge{}, fmt.Errorf("applyeval: expected merge node, got %q (%s)", node.Kind, node.Address)
	}
	if ctx == nil {
		return MaterializedMerge{}, fmt.Errorf("applyeval: eval context is nil")
	}
	evalOpts := resolveEvalOptions(nil, opts)
	evalCtx := withNodeEachContext(ctx, node)

	name := nodeSimpleName(node, readStringAttr(node.Config, "name"))

	upstream, err := evalApplyUpstream(evalCtx, node.Config, node.Address)
	if err != nil {
		return MaterializedMerge{}, err
	}

	sourcesVal, err := evalAttrOrFallback(
		evalCtx,
		readStringAttr(node.Config, "sources_expr"),
		attrOrNil(node.Config, "sources"),
		node.Address+".sources",
	)
	if err != nil {
		return MaterializedMerge{}, err
	}
	sources, sourcesKnown, err := extractMergeSourcesSlice(sourcesVal, node.Address)
	if err != nil {
		return MaterializedMerge{}, err
	}

	strategy := readStringAttr(node.Config, "strategy")
	if strategy == "" {
		strategy = "rebase"
	}
	branchCount, branchCountKnown := mergeBranchCount(sourcesVal, node.Config, sources, sourcesKnown)
	maxReworks, maxReworksSet, maxErr := resolveMergeMaxReworks(node.Config, branchCount, branchCountKnown, node.Address)
	if maxErr != nil {
		return MaterializedMerge{}, maxErr
	}
	sandboxVal := attrOrNil(node.Config, "sandbox")
	if sandboxVal == cty.NilVal {
		sandboxVal = cty.NullVal(cty.EmptyObject)
	}
	gatekeepers, err := decodeGatekeepersFromPlanVal(attrOrNil(node.Config, "gatekeepers"), node.Address)
	if err != nil {
		return MaterializedMerge{}, err
	}

	// Plans archived before this slice carry no tolerations attributes at all.
	var tolerations []string
	if tolExpr, tolFallback := readStringAttr(node.Config, "tolerations_expr"), attrOrNil(node.Config, "tolerations"); tolExpr != "" || tolFallback != cty.NilVal {
		tolerationsVal, tErr := evalAttrOrFallback(evalCtx, tolExpr, tolFallback, node.Address+".tolerations")
		if tErr != nil {
			return MaterializedMerge{}, tErr
		}
		tolerations, _, tErr = corespec.EvalTolerationsValue(tolerationsVal, node.Address+" tolerations", false)
		if tErr != nil {
			return MaterializedMerge{}, tErr
		}
	}

	sourceURL := readStringAttr(node.Config, "source_url")
	if sourceURL == "" {
		sourceURL = resolveApplySourceURL(ctx, evalOpts, node, readStringAttr(node.Config, "sources_expr"))
	}

	return MaterializedMerge{
		Name:             name,
		Upstream:         upstream,
		SourceURL:        sourceURL,
		Sources:          sources,
		SourcesKnown:     sourcesKnown,
		BranchCount:      branchCount,
		BranchCountKnown: branchCountKnown,
		Strategy:         strategy,
		MaxReworks:       maxReworks,
		MaxReworksSet:    maxReworksSet,
		Sandbox:          sandboxVal,
		Gatekeepers:      gatekeepers,
		Tolerations:      tolerations,
	}, nil
}

// resolveMergeMaxReworks resolves the effective merge rework budget. Explicit values
// (including 0 and 1) always win. When max_reworks was omitted, the budget defaults to
// the known upstream branch cardinality even while branch names are still streaming;
// it falls back to 2 only when cardinality cannot be determined yet. Legacy archived
// plans without max_reworks_set keep their serialized numeric value as authoritative.
func resolveMergeMaxReworks(config cty.Value, branchCount int, branchCountKnown bool, scope string) (int, bool, error) {
	if hasAttr(config, "max_reworks_set") {
		set := readBoolAttr(config, "max_reworks_set", false)
		if set {
			n, ok := readOptionalIntAttr(config, "max_reworks")
			if !ok {
				return 0, false, fmt.Errorf("%s max_reworks_set is true but max_reworks is missing", scope)
			}
			if n < 0 {
				return 0, false, fmt.Errorf("%s max_reworks must be non-negative", scope)
			}
			return n, true, nil
		}
		if branchCountKnown {
			return branchCount, false, nil
		}
		return 2, false, nil
	}
	if n, ok := readOptionalIntAttr(config, "max_reworks"); ok {
		if n < 0 {
			return 0, false, fmt.Errorf("%s max_reworks must be non-negative", scope)
		}
		return n, true, nil
	}
	if branchCountKnown {
		return branchCount, false, nil
	}
	return 2, false, nil
}

func mergeBranchCount(sourcesVal, config cty.Value, sources []string, sourcesKnown bool) (int, bool) {
	if sourcesKnown {
		return len(sources), true
	}
	if count, ok := mergespec.SourceBranchCount(sourcesVal); ok {
		return count, true
	}
	if staticSources := attrOrNil(config, "sources"); staticSources != cty.NilVal {
		if count, ok := mergespec.SourceBranchCount(staticSources); ok {
			return count, true
		}
	}
	return 0, false
}

func extractMergeSourcesSlice(val cty.Value, scope string) ([]string, bool, error) {
	if val == cty.NilVal {
		return nil, false, fmt.Errorf("%s sources must not be null", scope)
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return nil, false, fmt.Errorf("%s sources must not be null", scope)
	}
	branches, known, err := collectMergeSourceBranches(nil, unmarked, scope)
	if err != nil {
		return nil, false, err
	}
	if !known {
		return nil, false, nil
	}
	for _, branch := range branches {
		if err := corespec.ValidateBranchName(branch); err != nil {
			return nil, false, fmt.Errorf("%s sources: %w", scope, err)
		}
	}
	return branches, true, nil
}

// collectMergeSourceBranches flattens one `sources` value into the ordered list of
// candidate branch names, walking collections, block references, and dynamic_worker
// expansions. known=false means the value still carries Apply-time unknown data.
func collectMergeSourceBranches(out []string, val cty.Value, scope string) ([]string, bool, error) {
	unmarked, _ := val.UnmarkDeep()
	vt := unmarked.Type()
	switch {
	case vt == cty.DynamicPseudoType:
		return out, false, nil
	case vt.IsObjectType() || vt.IsMapType():
		return collectMergeSourceElement(out, unmarked, scope)
	case vt.IsListType(), vt.IsSetType(), vt.IsTupleType():
		// Element-level knownness decides whether the branches are known: a dynamic_worker
		// reference carries Apply-time unknowns (such as per-instance URLs) that do not
		// affect the branch list once that block has completed.
		if !unmarked.IsKnown() {
			return out, false, nil
		}
		start := len(out)
		for it := unmarked.ElementIterator(); it.Next(); {
			_, elem := it.Element()
			var (
				known bool
				err   error
			)
			out, known, err = collectMergeSourceElement(out, elem, scope)
			if err != nil || !known {
				return out, known, err
			}
		}
		if vt.IsSetType() {
			out = dedupeBranches(out, start)
		}
		return out, true, nil
	default:
		return out, false, fmt.Errorf(
			"%s sources must reference worker, dynamic_worker, or merge blocks, got %s",
			scope,
			vt.FriendlyName(),
		)
	}
}

func dedupeBranches(branches []string, start int) []string {
	if start >= len(branches) {
		return branches
	}
	seen := make(map[string]struct{}, len(branches)-start)
	deduped := branches[:start]
	for _, branch := range branches[start:] {
		if _, dup := seen[branch]; dup {
			continue
		}
		seen[branch] = struct{}{}
		deduped = append(deduped, branch)
	}
	return deduped
}

func collectMergeSourceElement(out []string, val cty.Value, scope string) ([]string, bool, error) {
	unmarked, _ := val.UnmarkDeep()
	vt := unmarked.Type()
	if vt == cty.DynamicPseudoType || !unmarked.IsKnown() {
		return out, false, nil
	}
	if !vt.IsObjectType() && !vt.IsMapType() {
		return out, false, fmt.Errorf(
			"%s sources elements must be worker, dynamic_worker, or merge blocks, got %s",
			scope,
			vt.FriendlyName(),
		)
	}
	if kind, ok := mergeSourceStringAttr(unmarked, "kind"); ok && kind == "dynamic_worker" {
		return appendDynamicWorkerSourceBranches(out, unmarked, scope)
	}
	branch, known, err := mergeSourceWorkBranch(unmarked, scope)
	if err != nil || !known {
		return out, known, err
	}
	return append(out, branch), true, nil
}

func appendDynamicWorkerSourceBranches(out []string, val cty.Value, scope string) ([]string, bool, error) {
	if branchesVal, ok := mergeSourceAttr(val, "work_branches"); ok {
		branches, _ := branchesVal.UnmarkDeep()
		if branches.Type().IsListType() || branches.Type().IsSetType() || branches.Type().IsTupleType() {
			if !branches.IsWhollyKnown() {
				return out, false, nil
			}
			result := out
			for it := branches.ElementIterator(); it.Next(); {
				_, elem := it.Element()
				elem, _ = elem.UnmarkDeep()
				if elem.IsNull() || !elem.IsKnown() || !elem.Type().Equals(cty.String) {
					return out, false, nil
				}
				result = append(result, elem.AsString())
			}
			return result, true, nil
		}
	}

	workersVal, ok := mergeSourceAttr(val, "workers")
	if !ok {
		return out, false, fmt.Errorf("%s sources dynamic_worker element must expose workers or work_branches", scope)
	}
	workers, _ := workersVal.UnmarkDeep()
	if workers.IsNull() || !workers.IsKnown() || workers.Type() == cty.DynamicPseudoType {
		return out, false, nil
	}
	if !workers.Type().IsObjectType() && !workers.Type().IsMapType() {
		return out, false, fmt.Errorf(
			"%s sources dynamic_worker workers must be a map of instances, got %s",
			scope,
			workers.Type().FriendlyName(),
		)
	}
	result := out
	for it := workers.ElementIterator(); it.Next(); {
		_, instance := it.Element()
		branch, known, err := mergeSourceWorkBranch(instance, scope)
		if err != nil || !known {
			return out, known, err
		}
		result = append(result, branch)
	}
	return result, true, nil
}

func mergeSourceWorkBranch(val cty.Value, scope string) (string, bool, error) {
	unmarked, _ := val.UnmarkDeep()
	vt := unmarked.Type()
	if vt == cty.DynamicPseudoType || !unmarked.IsKnown() {
		return "", false, nil
	}
	if !vt.IsObjectType() && !vt.IsMapType() {
		return "", false, fmt.Errorf(
			"%s sources elements must be worker, dynamic_worker, or merge blocks, got %s",
			scope,
			vt.FriendlyName(),
		)
	}
	branchVal, ok := mergeSourceAttr(unmarked, "work_branch")
	if !ok {
		return "", false, fmt.Errorf(
			"%s sources elements must be worker, dynamic_worker, or merge blocks exposing work_branch, got kind %q",
			scope,
			mergeSourceKindLabel(unmarked),
		)
	}
	branchVal, _ = branchVal.UnmarkDeep()
	if branchVal.IsNull() || !branchVal.IsKnown() || branchVal.Type() == cty.DynamicPseudoType {
		return "", false, nil
	}
	if !branchVal.Type().Equals(cty.String) {
		return "", false, fmt.Errorf(
			"%s sources work_branch must be a string, got %s",
			scope,
			branchVal.Type().FriendlyName(),
		)
	}
	return branchVal.AsString(), true, nil
}

func mergeSourceAttr(val cty.Value, name string) (cty.Value, bool) {
	if !val.Type().IsObjectType() && !val.Type().IsMapType() {
		return cty.NilVal, false
	}
	if !val.Type().HasAttribute(name) {
		return cty.NilVal, false
	}
	attr := val.GetAttr(name)
	if attr == cty.NilVal {
		return cty.NilVal, false
	}
	return attr, true
}

func mergeSourceStringAttr(val cty.Value, name string) (string, bool) {
	attr, ok := mergeSourceAttr(val, name)
	if !ok {
		return "", false
	}
	attr, _ = attr.UnmarkDeep()
	if attr.IsNull() || !attr.IsKnown() || !attr.Type().Equals(cty.String) {
		return "", false
	}
	return attr.AsString(), true
}

func mergeSourceKindLabel(val cty.Value) string {
	if kind, ok := mergeSourceStringAttr(val, "kind"); ok {
		return kind
	}
	return ""
}

// EvalModuleInputsAndValidate evaluates deferred ModuleSpec.InputExprs against parentCtx,
// binds them into the child Plan's var context (preserving defaults & sensitivity marks),
// executes all deferred variable validations, and returns an updated immutable child Plan.
func EvalModuleInputsAndValidate(
	parentCtx *hcl.EvalContext,
	node plan.NodeSpec,
	opts ...EvalOption,
) (BoundModule, error) {
	if node.Kind != "module" || node.Module == nil || node.Module.Plan == nil {
		return BoundModule{}, fmt.Errorf("applyeval: node %q is not a valid module node", node.Address)
	}
	if parentCtx == nil {
		return BoundModule{}, fmt.Errorf("applyeval: parent eval context is nil")
	}

	mod := node.Module
	childPlan := mod.Plan
	evalOpts := resolveEvalOptions(childPlan, opts)
	evalCtx := withNodeEachContext(parentCtx, node)
	varMap := initialModuleVarMap(childPlan)
	inputNames := moduleInputNames(mod)

	boundInputs, varMap, err := bindModuleInputs(inputNames, node, mod, evalCtx, varMap)
	if err != nil {
		return BoundModule{}, err
	}
	varObject := cty.EmptyObjectVal
	if len(varMap) > 0 {
		varObject = cty.ObjectVal(varMap)
	}

	validations := mergeValidationMaps(mod.DeferredValidations, childPlan.DeferredValidations())
	if err := validateDeferredModuleInputs(parentCtx, evalOpts, node, validations, varObject); err != nil {
		return BoundModule{}, err
	}

	updatedCtx := childPlan.Context()
	if updatedCtx == nil {
		updatedCtx = make(map[string]cty.Value, 1)
	}
	updatedCtx["var"] = varObject
	updatedPlan, err := rebuildBoundPlan(childPlan, updatedCtx, node.Address)
	if err != nil {
		return BoundModule{}, err
	}
	return BoundModule{Plan: updatedPlan, Inputs: boundInputs, VarObject: varObject}, nil
}

func initialModuleVarMap(childPlan *plan.Plan) map[string]cty.Value {
	existingVar, ok := childPlan.Context()["var"]
	if !ok || existingVar == cty.NilVal {
		return map[string]cty.Value{}
	}
	unmarked, _ := existingVar.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || (!unmarked.Type().IsObjectType() && !unmarked.Type().IsMapType()) {
		return map[string]cty.Value{}
	}
	return existingVar.AsValueMap()
}

func moduleInputNames(mod *plan.ModuleSpec) []string {
	inputNames := make([]string, 0, len(mod.InputExprs)+len(mod.Inputs))
	seenInput := make(map[string]struct{}, len(mod.InputExprs)+len(mod.Inputs))
	for name := range mod.InputExprs {
		seenInput[name] = struct{}{}
		inputNames = append(inputNames, name)
	}
	for name := range mod.Inputs {
		if _, ok := seenInput[name]; !ok {
			seenInput[name] = struct{}{}
			inputNames = append(inputNames, name)
		}
	}
	sort.Strings(inputNames)
	return inputNames
}

func bindModuleInputs(
	inputNames []string,
	node plan.NodeSpec,
	mod *plan.ModuleSpec,
	evalCtx *hcl.EvalContext,
	varMap map[string]cty.Value,
) (map[string]cty.Value, map[string]cty.Value, error) {
	boundInputs := make(map[string]cty.Value, len(inputNames))
	for _, name := range inputNames {
		evaluated, keep, err := evaluateModuleInput(name, node, mod, evalCtx, varMap)
		if err != nil {
			return nil, nil, err
		}
		if !keep {
			continue
		}
		boundInputs[name] = evaluated
		varMap[name] = evaluated
	}
	return boundInputs, varMap, nil
}

func evaluateModuleInput(name string, node plan.NodeSpec, mod *plan.ModuleSpec, evalCtx *hcl.EvalContext, varMap map[string]cty.Value) (cty.Value, bool, error) {
	planVal, hasPlanVal := mod.Inputs[name]
	childVar, hasChildVar := varMap[name]
	childWasSensitive := (hasChildVar && corespec.IsSensitive(childVar)) ||
		(hasPlanVal && corespec.IsSensitive(planVal))

	evaluated, keep, err := evaluateModuleInputRaw(name, node, mod, evalCtx, planVal, hasPlanVal)
	if err != nil || !keep {
		return cty.NilVal, keep, err
	}
	if hasChildVar && childVar != cty.NilVal {
		converted, convErr := convertPreservingMarks(evaluated, childVar.Type())
		if convErr != nil {
			return cty.NilVal, false, fmt.Errorf("module %s input %q: %w", node.Address, name, convErr)
		}
		evaluated = converted
	}
	if childWasSensitive {
		evaluated = corespec.MarkSensitive(evaluated)
	}
	return evaluated, true, nil
}

func evaluateModuleInputRaw(name string, node plan.NodeSpec, mod *plan.ModuleSpec, evalCtx *hcl.EvalContext, planVal cty.Value, hasPlanVal bool) (cty.Value, bool, error) {
	if hasPlanVal && planVal != cty.NilVal && planVal.IsWhollyKnown() {
		return planVal, true, nil
	}
	if exprStr, hasExpr := mod.InputExprs[name]; hasExpr && strings.TrimSpace(exprStr) != "" {
		expr, diags := hclsyntax.ParseExpression([]byte(exprStr), node.Address+"."+name, hcl.InitialPos)
		if diags.HasErrors() {
			return cty.NilVal, false, fmt.Errorf("module %s input %q: %w", node.Address, name, diags)
		}
		val, evalDiags := expr.Value(evalCtx)
		if evalDiags.HasErrors() {
			return cty.NilVal, false, fmt.Errorf("module %s input %q: %w", node.Address, name, evalDiags)
		}
		return val, true, nil
	}
	if hasPlanVal {
		return planVal, true, nil
	}
	return cty.NilVal, false, nil
}

func validateDeferredModuleInputs(parentCtx *hcl.EvalContext, evalOpts evalOptions, node plan.NodeSpec, validations map[string][]corespec.Condition, varObject cty.Value) error {
	if len(validations) == 0 {
		return nil
	}
	fns := parentCtx.Functions
	if len(fns) == 0 {
		fns = config.Functions(evalOpts.baseDir)
	}
	varNames := make([]string, 0, len(validations))
	for varName := range validations {
		varNames = append(varNames, varName)
	}
	sort.Strings(varNames)
	evalVars := map[string]cty.Value{"var": varObject}
	canonicalAddr := nodeCanonicalOrAddress(node)
	for _, varName := range varNames {
		for _, cond := range validations[varName] {
			ok, err := cond.Evaluate(evalVars, fns)
			if err != nil {
				return fmt.Errorf("invalid value for variable %s in %s: %w", varName, canonicalAddr, err)
			}
			if !ok {
				return fmt.Errorf("deferred validation for variable %s in %s did not resolve to a known boolean", varName, canonicalAddr)
			}
		}
	}
	return nil
}

func rebuildBoundPlan(childPlan *plan.Plan, updatedCtx map[string]cty.Value, nodeAddr string) (*plan.Plan, error) {
	updatedPlan, err := plan.New(plan.Args{
		Directory:           childPlan.Directory(),
		BundlePath:          childPlan.BundlePath(),
		Nodes:               childPlan.Nodes(),
		Outputs:             childPlan.Outputs(),
		Context:             updatedCtx,
		LocalExpressions:    childPlan.LocalExpressions(),
		DeferredValidations: childPlan.DeferredValidations(),
		Tools:               childPlan.Tools(),
		PluginLock:          childPlan.PluginLock(),
	})
	if err != nil {
		return nil, fmt.Errorf("rebuild bound child plan for %s: %w", nodeAddr, err)
	}
	return updatedPlan, nil
}

func mergeValidationMaps(a, b map[string][]corespec.Condition) map[string][]corespec.Condition {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := make(map[string][]corespec.Condition, len(a)+len(b))
	seen := make(map[string]map[corespec.Condition]struct{})
	addFrom := func(src map[string][]corespec.Condition) {
		for k, list := range src {
			if seen[k] == nil {
				seen[k] = make(map[corespec.Condition]struct{})
			}
			for _, cond := range list {
				if _, dup := seen[k][cond]; !dup {
					seen[k][cond] = struct{}{}
					out[k] = append(out[k], cond)
				}
			}
		}
	}
	addFrom(a)
	addFrom(b)
	return out
}

// EvalPlanOutputs evaluates all planned outputs against ctx, keeping already wholly-known
// Plan outputs and evaluating deferred Expression strings while preserving sensitivity marks.
func EvalPlanOutputs(planned *plan.Plan, ctx *hcl.EvalContext) (map[string]cty.Value, error) {
	if planned == nil {
		return nil, fmt.Errorf("applyeval: plan is nil")
	}
	if ctx == nil {
		return nil, fmt.Errorf("applyeval: eval context is nil")
	}

	plannedOutputs := planned.Outputs()
	names := make([]string, 0, len(plannedOutputs))
	for name := range plannedOutputs {
		names = append(names, name)
	}
	sort.Strings(names)

	results := make(map[string]cty.Value, len(names))
	for _, name := range names {
		spec := plannedOutputs[name]
		var val cty.Value
		if spec.Value != cty.NilVal && spec.Value.IsWhollyKnown() {
			val = spec.Value
		} else {
			if strings.TrimSpace(spec.Expression) == "" {
				return nil, fmt.Errorf("output %q is unknown and has no saved expression", name)
			}
			expr, diags := hclsyntax.ParseExpression([]byte(spec.Expression), "output."+name, hcl.InitialPos)
			if diags.HasErrors() {
				return nil, fmt.Errorf("parse output.%s: %w", name, diags)
			}
			evaluated, evalDiags := expr.Value(ctx)
			if evalDiags.HasErrors() {
				return nil, fmt.Errorf("evaluate output.%s: %w", name, evalDiags)
			}
			val = evaluated
		}
		if spec.Sensitive && (spec.Value == cty.NilVal || spec.Value.HasMark(golden.SensitiveMark) || !corespec.IsSensitive(val)) {
			val = corespec.MarkSensitive(val)
		}
		results[name] = val
	}
	return results, nil
}

func withNodeEachContext(ctx *hcl.EvalContext, node plan.NodeSpec) *hcl.EvalContext {
	if ctx == nil || !hasAttr(node.Config, "each") {
		return ctx
	}
	eachVal := node.Config.GetAttr("each")
	unmarked, _ := eachVal.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() {
		return ctx
	}
	child := ctx.NewChild()
	child.Variables = map[string]cty.Value{
		"each": eachVal,
	}
	return child
}

func attachWorkerLocals(
	ctx *hcl.EvalContext,
	scope string,
	artifacts map[string]workerspec.Artifact,
	imports map[string]workerspec.ImportArtifact,
	hostSandbox bool,
) *hcl.EvalContext {
	child := ctx.NewChild()
	child.Functions = maps.Clone(ctx.Functions)
	if child.Functions == nil {
		child.Functions = make(map[string]function.Function)
	}
	child.Functions["artifact"] = function.New(&function.Spec{
		Params: []function.Parameter{{Name: "name", Type: cty.String}},
		Type:   function.StaticReturnType(artifactValueType),
		Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
			arg, _ := args[0].UnmarkDeep()
			if arg.IsNull() {
				return cty.NilVal, function.NewArgError(0, fmt.Errorf("artifact name must not be null"))
			}
			if !arg.IsKnown() {
				return cty.UnknownVal(artifactValueType), nil
			}
			name := strings.TrimSpace(arg.AsString())
			if name == "" {
				return cty.NilVal, function.NewArgError(0, fmt.Errorf("artifact name must not be empty"))
			}
			art, ok := artifacts[name]
			if !ok {
				return cty.NilVal, function.NewArgError(0, fmt.Errorf("artifact %q is not declared in %s", name, scope))
			}
			return cty.ObjectVal(map[string]cty.Value{
				"id":          cty.UnknownVal(cty.String),
				"name":        cty.StringVal(art.Name),
				"kind":        cty.StringVal("artifact"),
				"type":        cty.StringVal(art.Type),
				"path":        cty.StringVal(art.ArtifactPathFor(nibbrand.DefaultSofa(), hostSandbox)),
				"rel_path":    cty.StringVal(art.Path),
				"description": cty.StringVal(art.Description),
				"required":    cty.BoolVal(art.Required),
				"non_empty":   cty.BoolVal(art.NonEmpty),
			}), nil
		},
	})

	importVars := make(map[string]cty.Value, len(imports))
	for name, imp := range imports {
		importVars[name] = cty.ObjectVal(map[string]cty.Value{
			"path": cty.StringVal(imp.ImportPath(hostSandbox)),
			"desc": cty.StringVal(imp.Desc),
		})
	}
	if len(importVars) == 0 {
		child.Variables = map[string]cty.Value{"import_artifact": cty.EmptyObjectVal}
	} else {
		child.Variables = map[string]cty.Value{"import_artifact": cty.ObjectVal(importVars)}
	}
	return child
}

func evalHCLObjectExpression(raw string, ctx *hcl.EvalContext, scope string) (cty.Value, error) {
	expr, diags := hclsyntax.ParseExpression([]byte(raw), scope+".deferred", hcl.InitialPos)
	if diags.HasErrors() {
		return cty.NilVal, fmt.Errorf("parse deferred expression for %s: %w", scope, diags)
	}
	val, evalDiags := expr.Value(ctx)
	if evalDiags.HasErrors() {
		return cty.NilVal, fmt.Errorf("evaluate deferred expression for %s: %w", scope, evalDiags)
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || (!unmarked.Type().IsObjectType() && !unmarked.Type().IsMapType()) {
		return cty.NilVal, fmt.Errorf("deferred expression for %s must evaluate to a known object", scope)
	}
	return val, nil
}

func evalAttrOrFallback(ctx *hcl.EvalContext, rawExpr string, fallback cty.Value, scope string) (cty.Value, error) {
	if strings.TrimSpace(rawExpr) != "" {
		expr, diags := hclsyntax.ParseExpression([]byte(rawExpr), scope, hcl.InitialPos)
		if diags.HasErrors() {
			return cty.NilVal, fmt.Errorf("parse %s: %w", scope, diags)
		}
		val, evalDiags := expr.Value(ctx)
		if evalDiags.HasErrors() {
			return cty.NilVal, fmt.Errorf("evaluate %s: %w", scope, evalDiags)
		}
		return val, nil
	}
	if fallback != cty.NilVal {
		return fallback, nil
	}
	return cty.NilVal, fmt.Errorf("%s is missing", scope)
}

// DecodeWorkerConfigFromPlanVal decodes the statically known fields of a planned worker node. It is
// the exported entry point for read-only projections (the control plane's PENDING-node config
// summary); execution paths keep using the internal decoder.
func DecodeWorkerConfigFromPlanVal(val cty.Value, scope string) (workerspec.Config, error) {
	return decodeWorkerConfigFromPlanVal(val, scope)
}

func decodeWorkerConfigFromPlanVal(val cty.Value, scope string) (workerspec.Config, error) {
	if !hasAttr(val, "upstream") && !hasAttr(val, "model") {
		return workerspec.Config{}, fmt.Errorf("%s worker config is missing or invalid", scope)
	}
	cfg := workerspec.Config{
		Upstream:            attrOrNil(val, "upstream"),
		UpstreamExpr:        readStringAttr(val, "upstream_expr"),
		UpstreamURL:         readStringAttr(val, "upstream_url"),
		UpstreamRef:         readStringAttr(val, "upstream_ref"),
		UpstreamSHA:         readStringAttr(val, "upstream_commit_sha"),
		SourceURL:           readStringAttr(val, "source_url"),
		Sandbox:             defaultNullObject(attrOrNil(val, "sandbox")),
		Harness:             defaultNullObject(attrOrNil(val, "harness")),
		ModelProvider:       defaultNullObject(attrOrNil(val, "model_provider")),
		Model:               readStringAttr(val, "model"),
		Profile:             readStringAttr(val, "profile"),
		ReasoningEffort:     readStringAttr(val, "reasoning_effort"),
		SystemPrompt:        attrOrNil(val, "system_prompt"),
		Prompt:              optionalPromptValue(attrOrNil(val, "prompt")),
		WritablePaths:       readOptionalStringSlice(attrOrNil(val, "writable_paths")),
		Tolerations:         readStringSliceAttr(val, "tolerations"),
		CheckpointRounds:    workerspec.DefaultCheckpointRounds,
		CheckpointToolCalls: workerspec.DefaultCheckpointToolCalls,
		CheckpointInterval:  workerspec.DefaultCheckpointInterval,
		Permission:          defaultNonEmpty(readStringAttr(val, "permission"), workerspec.DefaultPermission),
		MaxProtocolAttempts: workerspec.DefaultMaxProtocolAttempts,
		TimeoutRaw:          readStringAttr(val, "timeout_raw"),
		Retry:               decodeRetryOverrideFromPlanConfig(attrOrNil(val, "retry")),
		ToolIDs:             readStringSliceAttr(val, "tool_ids"),
		MCPToolIDs:          readStringSliceAttr(val, "mcp_tool_ids"),
		MCPResourceIDs:      readStringSliceAttr(val, "mcp_resource_ids"),
		TerminateToolID:     readStringAttr(val, "terminate_tool_id"),
		ToolCallQuota:       readOptionalIntMap(attrOrNil(val, "tool_call_quota")),
		AllowedTools:        readOptionalStringSlice(attrOrNil(val, "allowed_tools")),
		DisallowedTools:     readOptionalStringSlice(attrOrNil(val, "disallowed_tools")),
		SkillDirectories:    readStringSliceAttr(val, "skill_directories"),
		Skills:              readStringSliceAttr(val, "skills"),
		DisabledSkills:      readStringSliceAttr(val, "disabled_skills"),
		Artifacts:           extractPlannedArtifacts(val),
		DeferredExpression:  readStringAttr(val, "deferred_expression"),
	}
	if n, ok := readOptionalIntAttr(val, "checkpoint_every_rounds"); ok {
		cfg.CheckpointRounds = n
	}
	if n, ok := readOptionalIntAttr(val, "checkpoint_every_tool_calls"); ok {
		cfg.CheckpointToolCalls = n
	}
	if ns, ok := readOptionalInt64Attr(val, "checkpoint_interval_nanoseconds"); ok {
		cfg.CheckpointInterval = time.Duration(ns)
	}
	if n, ok := readOptionalIntAttr(val, "max_protocol_attempts"); ok {
		cfg.MaxProtocolAttempts = n
	}
	if ns, ok := readOptionalInt64Attr(val, "timeout_nanoseconds"); ok && ns > 0 {
		d := time.Duration(ns)
		cfg.Timeout = &d
	}

	var err error
	if cfg.ToolUses, err = decodeToolUsesFromPlanList(attrOrNil(val, "tool_uses")); err != nil {
		return workerspec.Config{}, fmt.Errorf("%s: %w", scope, err)
	}
	if cfg.Imports, err = decodeImportsFromPlanMap(attrOrNil(val, "imports"), false); err != nil {
		return workerspec.Config{}, fmt.Errorf("%s: %w", scope, err)
	}
	allowUnknownTriage := strings.TrimSpace(cfg.DeferredExpression) != ""
	if cfg.QC, err = decodeQCFromPlanValMode(attrOrNil(val, "qc"), nil, scope, allowUnknownTriage); err != nil {
		return workerspec.Config{}, err
	}
	if cfg.Fallbacks, err = decodeFallbacksFromPlanList(attrOrNil(val, "fallbacks")); err != nil {
		return workerspec.Config{}, fmt.Errorf("%s: %w", scope, err)
	}
	if err := applyPlanContextAndReadQuota(&cfg, val, scope); err != nil {
		return workerspec.Config{}, err
	}
	return cfg, nil
}

func decodeWorkerConfigFromDeferredObject(val cty.Value, planned workerspec.Config, scope string) (workerspec.Config, error) {
	cfg := planned.Clone()
	applyDeferredUpstream(&cfg, val, scope)
	cfg.Sandbox = defaultNullObject(attrOrNil(val, "sandbox"))
	cfg.Harness = defaultNullObject(attrOrNil(val, "harness"))
	cfg.ModelProvider = defaultNullObject(attrOrNil(val, "model_provider"))
	cfg.SystemPrompt = attrOrNil(val, "system_prompt")
	cfg.Prompt = optionalPromptValue(attrOrNil(val, "prompt"))

	if err := applyDeferredWorkerStrings(&cfg, val, scope); err != nil {
		return workerspec.Config{}, err
	}
	if err := applyDeferredCheckpointSettings(&cfg, val, scope); err != nil {
		return workerspec.Config{}, err
	}
	if err := applyDeferredContextAndReadQuota(&cfg, val, scope); err != nil {
		return workerspec.Config{}, err
	}
	if err := applyDeferredToolConfig(&cfg, val, planned, scope); err != nil {
		return workerspec.Config{}, err
	}
	if err := applyDeferredRetryArtifacts(&cfg, val, planned, scope); err != nil {
		return workerspec.Config{}, err
	}
	if err := applyDeferredQCAndFallbacks(&cfg, val, planned, scope); err != nil {
		return workerspec.Config{}, err
	}
	return cfg, nil
}

func applyDeferredUpstream(cfg *workerspec.Config, val cty.Value, scope string) {
	if !hasAttr(val, "upstream") {
		return
	}
	cfg.Upstream = attrOrNil(val, "upstream")
	cfg.UpstreamExpr = readStringAttr(val, "upstream_expr")
	if resolved, err := corespec.ParseUpstreamValue(cfg.Upstream, scope+" upstream"); err == nil {
		cfg.UpstreamURL = resolved.URL
		cfg.UpstreamRef = resolved.Ref
		cfg.UpstreamSHA = resolved.CommitSHA
		if resolved.URL != "" && cfg.SourceURL == "" {
			cfg.SourceURL = resolved.URL
		}
	}
}

func applyDeferredWorkerStrings(cfg *workerspec.Config, val cty.Value, scope string) error {
	if m, set, err := optionalKnownStringVal(attrOrNil(val, "model"), scope+" model"); err != nil {
		return err
	} else if set {
		cfg.Model = m
	}
	if p, set, err := optionalKnownStringVal(attrOrNil(val, "profile"), scope+" profile"); err != nil {
		return err
	} else if set {
		cfg.Profile = p
	}
	if e, set, err := optionalKnownStringVal(attrOrNil(val, "reasoning_effort"), scope+" reasoning_effort"); err != nil {
		return err
	} else if set {
		cfg.ReasoningEffort = e
	}
	if hasAttr(val, "writable_paths") {
		wp, err := decodeOptionalStringSliceVal(attrOrNil(val, "writable_paths"), scope+" writable_paths")
		if err != nil {
			return err
		}
		cfg.WritablePaths = wp
	}
	if hasAttr(val, "tolerations") {
		tokens, _, err := corespec.EvalTolerationsValue(val.GetAttr("tolerations"), scope+" tolerations", false)
		if err != nil {
			return err
		}
		cfg.Tolerations = tokens
	}
	return nil
}

func applyDeferredCheckpointSettings(cfg *workerspec.Config, val cty.Value, scope string) error {
	if cr, set, err := optionalWholeIntVal(attrOrNil(val, "checkpoint_every_rounds"), scope+" checkpoint_every_rounds"); err != nil {
		return err
	} else if set {
		cfg.CheckpointRounds = cr
	}
	if calls, set, err := optionalWholeIntVal(attrOrNil(val, "checkpoint_every_tool_calls"), scope+" checkpoint_every_tool_calls"); err != nil {
		return err
	} else if set {
		if calls <= 0 {
			return fmt.Errorf("%s checkpoint_every_tool_calls must be positive", scope)
		}
		cfg.CheckpointToolCalls = calls
	}
	if rawInterval, set, err := optionalKnownStringVal(attrOrNil(val, "checkpoint_interval"), scope+" checkpoint_interval"); err != nil {
		return err
	} else if set {
		interval, parseErr := time.ParseDuration(rawInterval)
		if parseErr != nil || interval <= 0 {
			return fmt.Errorf("%s checkpoint_interval must be a positive duration", scope)
		}
		cfg.CheckpointInterval = interval
	}
	if perm, set, err := optionalKnownStringVal(attrOrNil(val, "permission"), scope+" permission"); err != nil {
		return err
	} else if set {
		cfg.Permission = perm
	}
	if mpa, set, err := optionalWholeIntVal(attrOrNil(val, "max_protocol_attempts"), scope+" max_protocol_attempts"); err != nil {
		return err
	} else if set {
		cfg.MaxProtocolAttempts = mpa
	}
	if rawTimeout, set, err := optionalKnownStringVal(attrOrNil(val, "timeout"), scope+" timeout"); err != nil {
		return err
	} else if set {
		d, parseErr := time.ParseDuration(rawTimeout)
		if parseErr != nil || d <= 0 {
			return fmt.Errorf("%s timeout must be a positive duration", scope)
		}
		cfg.Timeout = &d
		cfg.TimeoutRaw = rawTimeout
	}
	return nil
}

func applyDeferredToolConfig(cfg *workerspec.Config, val cty.Value, planned workerspec.Config, scope string) error {
	for _, pair := range []struct {
		attr string
		dst  *[]string
	}{
		{"tool_ids", &cfg.ToolIDs},
		{"mcp_tool_ids", &cfg.MCPToolIDs},
		{"mcp_resource_ids", &cfg.MCPResourceIDs},
		{"skill_directories", &cfg.SkillDirectories},
		{"skills", &cfg.Skills},
		{"disabled_skills", &cfg.DisabledSkills},
	} {
		if pair.attr == "skill_directories" && len(planned.SkillDirectories) > 0 {
			continue
		}
		if s, err := decodeOptionalStringSliceVal(attrOrNil(val, pair.attr), scope+" "+pair.attr); err != nil {
			return err
		} else if s != nil {
			*pair.dst = s
		}
	}
	if term, set, err := optionalKnownStringVal(attrOrNil(val, "terminate_tool_id"), scope+" terminate_tool_id"); err != nil {
		return err
	} else if set {
		cfg.TerminateToolID = term
	}
	if hasAttr(val, "tool_call_quota") {
		if quota, err := decodeIntMapVal(val.GetAttr("tool_call_quota"), scope+" tool_call_quota"); err != nil {
			return err
		} else if quota != nil {
			cfg.ToolCallQuota = quota
		}
	}
	if hasAttr(val, "allowed_tools") {
		s, err := decodeOptionalStringSliceVal(val.GetAttr("allowed_tools"), scope+" allowed_tools")
		if err != nil {
			return err
		}
		cfg.AllowedTools = s
	}
	if hasAttr(val, "disallowed_tools") {
		s, err := decodeOptionalStringSliceVal(val.GetAttr("disallowed_tools"), scope+" disallowed_tools")
		if err != nil {
			return err
		}
		cfg.DisallowedTools = s
	}
	return nil
}

func applyDeferredRetryArtifacts(cfg *workerspec.Config, val cty.Value, planned workerspec.Config, scope string) error {
	if hasAttr(val, "retry") {
		retryVal := val.GetAttr("retry")
		unmarkedRetry, _ := retryVal.UnmarkDeep()
		if !unmarkedRetry.IsNull() {
			cfg.Retry = decodeRetryOverrideFromPlanConfig(retryVal)
		}
	}
	if hasAttr(val, "artifact") {
		if arts := extractPlannedArtifacts(cty.ObjectVal(map[string]cty.Value{"artifacts": val.GetAttr("artifact")})); len(arts) > 0 {
			cfg.Artifacts = arts
		}
	}
	if hasAttr(val, "import_artifact") {
		imports, err := decodeImportsFromPlanMap(val.GetAttr("import_artifact"), true)
		if err != nil {
			return fmt.Errorf("%s: %w", scope, err)
		}
		for name, imp := range imports {
			if plannedImp, ok := planned.Imports[name]; ok && plannedImp.Path != "" {
				imp.Path = plannedImp.Path
			}
			imports[name] = imp
		}
		cfg.Imports = imports
	}
	if hasAttr(val, "tool_use") {
		uses, err := decodeToolUsesFromDeferredMap(val.GetAttr("tool_use"), planned.ToolUses)
		if err != nil {
			return fmt.Errorf("%s: %w", scope, err)
		}
		cfg.ToolUses = uses
	}
	return nil
}

func applyDeferredQCAndFallbacks(cfg *workerspec.Config, val cty.Value, planned workerspec.Config, scope string) error {
	if hasAttr(val, "qc") {
		qcVal := val.GetAttr("qc")
		unmarkedQC, _ := qcVal.UnmarkDeep()
		if unmarkedQC.IsNull() {
			cfg.QC = nil
		} else {
			qc, err := decodeQCFromPlanValMode(qcVal, planned.QC, scope, false)
			if err != nil {
				return err
			}
			cfg.QC = qc
		}
	}
	if hasAttr(val, "fallback") {
		fbs, err := decodeFallbacksFromDeferredMap(val.GetAttr("fallback"), planned.Fallbacks)
		if err != nil {
			return fmt.Errorf("%s: %w", scope, err)
		}
		cfg.Fallbacks = fbs
	}
	return nil
}

func validateMaterializedWorker(cfg *workerspec.Config, scope string, ctx *hcl.EvalContext) error {
	if err := validateWorkerUpstream(cfg, scope); err != nil {
		return err
	}
	if err := validateWorkerBlockRefs(cfg, scope); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return fmt.Errorf("%s model must not be empty", scope)
	}
	fillWorkerArbitratorSnapshot(cfg, ctx)
	if err := workerspec.ValidateWorkerQCArbitrator(*cfg, nil); err != nil {
		return err
	}
	if _, err := requireKnownNonBlankStringVal(cfg.SystemPrompt, scope+" system_prompt"); err != nil {
		return err
	}
	if err := validateWorkerPrompt(cfg, scope); err != nil {
		return err
	}
	normalized, err := corespec.NormalizeTaintSet(cfg.Tolerations)
	if err != nil {
		return fmt.Errorf("%s tolerations: %w", scope, err)
	}
	cfg.Tolerations = normalized
	if err := validateWorkerImports(cfg, scope); err != nil {
		return err
	}
	return validateWorkerQC(cfg, scope)
}

func validateWorkerUpstream(cfg *workerspec.Config, scope string) error {
	if cfg.Upstream == cty.NilVal && strings.TrimSpace(cfg.UpstreamExpr) == "" {
		return fmt.Errorf("%s upstream is required", scope)
	}
	if cfg.Upstream == cty.NilVal {
		return nil
	}
	resolved, err := corespec.ParseUpstreamValue(cfg.Upstream, scope+" upstream")
	if err != nil {
		return err
	}
	if resolved.CommitSHA == "" {
		if err := corespec.ValidateBranchName(resolved.Ref); err != nil {
			return fmt.Errorf("%s upstream: %w", scope, err)
		}
	}
	return nil
}

func validateWorkerBlockRefs(cfg *workerspec.Config, scope string) error {
	if err := validateKnownBlockRef(cfg.Sandbox, "sandbox", scope+" sandbox"); err != nil {
		return err
	}
	if err := validateKnownBlockRef(cfg.Harness, "harness", scope+" harness"); err != nil {
		return err
	}
	unmarkedMP, _ := cfg.ModelProvider.UnmarkDeep()
	if cfg.ModelProvider != cty.NilVal && !unmarkedMP.IsNull() {
		if err := validateKnownBlockRef(cfg.ModelProvider, "model_provider", scope+" model_provider"); err != nil {
			return err
		}
	}
	return nil
}

func fillWorkerArbitratorSnapshot(cfg *workerspec.Config, ctx *hcl.EvalContext) {
	if cfg.QC == nil || cfg.QC.ArbitratorAddr == "" {
		return
	}
	if cfg.QC.ArbitratorConfig != nil && cfg.QC.ArbitratorConfig.DuoReview != nil {
		return
	}
	if snapshot, ok := workerspec.LookupArbitratorConfig(ctx, cfg.QC.ArbitratorAddr); ok {
		cfg.QC.ArbitratorConfig = snapshot
	}
}

func validateWorkerPrompt(cfg *workerspec.Config, scope string) error {
	if cfg.Prompt == cty.NilVal {
		return nil
	}
	unmarkedPrompt, _ := cfg.Prompt.UnmarkDeep()
	if unmarkedPrompt.IsNull() {
		return nil
	}
	if !unmarkedPrompt.IsWhollyKnown() || !unmarkedPrompt.Type().Equals(cty.String) {
		return fmt.Errorf("%s prompt must be a known string", scope)
	}
	return nil
}

func validateWorkerImports(cfg *workerspec.Config, scope string) error {
	for _, name := range slices.Sorted(maps.Keys(cfg.Imports)) {
		imp := cfg.Imports[name]
		if imp.Sources == cty.NilVal {
			return fmt.Errorf("%s import_artifact %q sources must not be null", scope, name)
		}
		unmarkedSrc, _ := imp.Sources.UnmarkDeep()
		if unmarkedSrc.IsNull() || !unmarkedSrc.IsWhollyKnown() || (!unmarkedSrc.Type().IsListType() && !unmarkedSrc.Type().IsTupleType()) {
			return fmt.Errorf("%s import_artifact %q sources must be a wholly known list of artifact objects", scope, name)
		}
		for it := unmarkedSrc.ElementIterator(); it.Next(); {
			_, elem := it.Element()
			if elem.IsNull() || !elem.Type().IsObjectType() || readStringAttr(elem, "kind") != "artifact" {
				return fmt.Errorf("%s import_artifact %q sources must contain artifact objects", scope, name)
			}
		}
	}
	return nil
}

func validateWorkerQC(cfg *workerspec.Config, scope string) error {
	if cfg.QC == nil {
		return nil
	}
	if cfg.QC.MaxGatekeeperReworks < 0 {
		return fmt.Errorf("%s qc max_gatekeeper_reworks must be non-negative", scope)
	}
	for _, gk := range cfg.QC.Gatekeepers {
		if err := workerspec.ValidateGatekeeper(gk); err != nil {
			return fmt.Errorf("%s qc: %w", scope, err)
		}
	}
	hasCriteria, err := validateWorkerQCCriteria(cfg.QC.Criteria, scope)
	if err != nil {
		return err
	}
	if !hasCriteria && len(cfg.QC.Gatekeepers) == 0 {
		return fmt.Errorf("%s qc must declare at least one gatekeeper or non-empty criteria", scope)
	}
	if cfg.QC.ReviseTriage != nil {
		if _, err := workerspec.EffectiveReviseTriageSettings(*cfg); err != nil {
			return fmt.Errorf("%s: %w", scope, err)
		}
	}
	return nil
}

func validateWorkerQCCriteria(criteria cty.Value, scope string) (bool, error) {
	if criteria == cty.NilVal {
		return false, nil
	}
	unmarked, _ := criteria.UnmarkDeep()
	if unmarked.IsNull() {
		return false, nil
	}
	if !unmarked.IsWhollyKnown() || (!unmarked.Type().IsMapType() && !unmarked.Type().IsObjectType()) {
		return false, fmt.Errorf("%s qc criteria must be a known map(string)", scope)
	}
	if unmarked.LengthInt() == 0 {
		return false, nil
	}
	for it := unmarked.ElementIterator(); it.Next(); {
		k, v := it.Element()
		if strings.TrimSpace(k.AsString()) == "" || v.IsNull() || !v.Type().Equals(cty.String) || strings.TrimSpace(v.AsString()) == "" {
			return false, fmt.Errorf("%s qc criteria keys and values must be non-empty strings", scope)
		}
	}
	return true, nil
}

func validateKnownBlockRef(val cty.Value, expectedKind, scope string) error {
	if val == cty.NilVal {
		return fmt.Errorf("%s is required", scope)
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return fmt.Errorf("%s must not be null", scope)
	}
	if !unmarked.IsWhollyKnown() || !unmarked.Type().IsObjectType() {
		return fmt.Errorf("%s must be a wholly known %s block reference", scope, expectedKind)
	}
	if readStringAttr(unmarked, "kind") != expectedKind || strings.TrimSpace(readStringAttr(unmarked, "address")) == "" {
		return fmt.Errorf("%s must reference a %s block", scope, expectedKind)
	}
	return nil
}

func decodeToolUsesFromPlanList(val cty.Value) ([]workerspec.ToolUse, error) {
	if val == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() {
		return nil, nil
	}
	out := make([]workerspec.ToolUse, 0, unmarked.LengthInt())
	for it := val.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		input := attrOrNil(elem, "input")
		if input == cty.NilVal {
			input = cty.EmptyObjectVal
		}
		out = append(out, workerspec.ToolUse{
			Name:      readStringAttr(elem, "name"),
			ToolID:    readStringAttr(elem, "tool_id"),
			Terminate: readBoolAttr(elem, "terminate", false),
			Input:     input,
		})
	}
	return out, nil
}

func decodeToolUsesFromDeferredMap(val cty.Value, plannedOrder []workerspec.ToolUse) ([]workerspec.ToolUse, error) {
	if val == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || (!unmarked.Type().IsObjectType() && !unmarked.Type().IsMapType()) {
		return nil, nil
	}
	byName := make(map[string]workerspec.ToolUse, unmarked.LengthInt())
	for name := range unmarked.AsValueMap() {
		elem := getMapOrAttr(val, name)
		input := attrOrNil(elem, "input")
		if input == cty.NilVal {
			input = cty.EmptyObjectVal
		}
		byName[name] = workerspec.ToolUse{
			Name:      name,
			ToolID:    readStringAttr(elem, "tool_id"),
			Terminate: readBoolAttr(elem, "terminate", false),
			Input:     input,
		}
	}
	return orderByPlannedNames(byName, plannedOrder, func(u workerspec.ToolUse) string { return u.Name }), nil
}

func decodeImportsFromPlanMap(val cty.Value, stripContainerPrefix bool) (map[string]workerspec.ImportArtifact, error) {
	if val == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || (!unmarked.Type().IsObjectType() && !unmarked.Type().IsMapType()) {
		return nil, nil
	}
	if unmarked.LengthInt() == 0 {
		return nil, nil
	}
	out := make(map[string]workerspec.ImportArtifact, unmarked.LengthInt())
	for name := range unmarked.AsValueMap() {
		elem := getMapOrAttr(val, name)
		relPath := readStringAttr(elem, "path")
		if stripContainerPrefix {
			prefix := workerspec.ContainerImportsRoot + "/"
			relPath = strings.TrimPrefix(relPath, prefix)
			if relPath == "" {
				relPath = name
			}
		} else if relPath == "" {
			relPath = name
		}
		impName := readStringAttr(elem, "name")
		if impName == "" {
			impName = name
		}
		srcs := attrOrNil(elem, "sources")
		if srcs == cty.NilVal {
			srcs = cty.EmptyTupleVal
		}
		out[name] = workerspec.ImportArtifact{
			Name:    impName,
			Desc:    readStringAttr(elem, "desc"),
			Path:    path.Clean(relPath),
			Sources: srcs,
		}
	}
	return out, nil
}

func decodeGatekeepersFromPlanVal(val cty.Value, scope string) ([]workerspec.GatekeeperConfig, error) {
	if val == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() {
		return nil, nil
	}
	decodeOne := func(name string, elem cty.Value) (workerspec.GatekeeperConfig, error) {
		if n := readStringAttr(elem, "name"); n != "" {
			name = n
		}
		cmd, err := decodeOptionalStringSliceVal(attrOrNil(elem, "command"), scope+" gatekeeper "+name+" command")
		if err != nil {
			return workerspec.GatekeeperConfig{}, err
		}
		expectCode := 0
		if code, ok := readOptionalIntAttr(elem, "expect_exit_code"); ok {
			expectCode = code
		}
		return workerspec.GatekeeperConfig{
			Name:             name,
			Command:          cmd,
			WorkingDir:       defaultNonEmpty(readStringAttr(elem, "working_dir"), "."),
			Timeout:          defaultNonEmpty(readStringAttr(elem, "timeout"), "10m"),
			ExpectExitCode:   expectCode,
			RequireCleanTree: readBoolAttr(elem, "require_clean_worktree", true),
		}, nil
	}
	switch {
	case unmarked.Type().IsListType() || unmarked.Type().IsTupleType():
		if unmarked.LengthInt() == 0 {
			return nil, nil
		}
		out := make([]workerspec.GatekeeperConfig, 0, unmarked.LengthInt())
		for it := val.ElementIterator(); it.Next(); {
			_, elem := it.Element()
			gk, err := decodeOne("", elem)
			if err != nil {
				return nil, err
			}
			out = append(out, gk)
		}
		return out, nil
	case unmarked.Type().IsObjectType() || unmarked.Type().IsMapType():
		names := make([]string, 0, unmarked.LengthInt())
		for name := range unmarked.AsValueMap() {
			names = append(names, name)
		}
		sort.Strings(names)
		out := make([]workerspec.GatekeeperConfig, 0, len(names))
		for _, name := range names {
			gk, err := decodeOne(name, getMapOrAttr(val, name))
			if err != nil {
				return nil, err
			}
			out = append(out, gk)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%s gatekeepers must be a list or object", scope)
	}
}

func decodeQCFromPlanValMode(val cty.Value, plannedQC *workerspec.QCConfig, scope string, allowUnknownTriage bool) (*workerspec.QCConfig, error) {
	if val == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || (!unmarked.Type().IsObjectType() && !unmarked.Type().IsMapType()) {
		return nil, nil
	}
	maxRounds := workerspec.DefaultMaxQCRounds
	if n, ok := readOptionalIntAttr(val, "max_qc_rounds"); ok {
		maxRounds = n
	}
	maxNegotiationRounds, err := decodeQCNegotiationRounds(val, scope)
	if err != nil {
		return nil, err
	}
	contextWindow, contextWindowSet, autoCompact, autoCompactSet, err := decodeQCContextWindowAttrs(val, scope)
	if err != nil {
		return nil, err
	}
	maxGKReworks, maxGKReworksSet, err := decodeQCGatekeeperReworks(val, scope)
	if err != nil {
		return nil, err
	}
	gatekeepers, err := decodeQCGatekeepers(val, plannedQC, scope)
	if err != nil {
		return nil, err
	}
	criteria := attrOrNil(val, "criteria")
	if criteria == cty.NilVal || criteria.IsNull() {
		criteria = cty.MapValEmpty(cty.String)
	}
	mp := defaultNullObject(attrOrNil(val, "model_provider"))
	mpSet := readBoolAttr(val, "model_provider_set", hasAttr(val, "model_provider"))
	skillDirs := readStringSliceAttr(val, "skill_directories")
	if plannedQC != nil && len(plannedQC.SkillDirectories) > 0 {
		skillDirs = slices.Clone(plannedQC.SkillDirectories)
	}
	negotiationSet := resolveQCNegotiationSet(val, maxNegotiationRounds)
	arbitratorVal, arbitratorAddr, arbitratorCfg, err := decodeQCArbitratorFields(val, scope)
	if err != nil {
		return nil, err
	}
	reviseTriage, err := decodeQCReviseTriageFromPlanValMode(val, scope, allowUnknownTriage)
	if err != nil {
		return nil, err
	}
	return &workerspec.QCConfig{
		Criteria:                  criteria,
		Harness:                   defaultNullObject(attrOrNil(val, "harness")),
		ModelProvider:             mp,
		ModelProviderSet:          mpSet,
		Model:                     readStringAttr(val, "model"),
		Profile:                   readStringAttr(val, "profile"),
		ReasoningEffort:           readStringAttr(val, "reasoning_effort"),
		Permission:                readStringAttr(val, "permission"),
		ContextWindow:             contextWindow,
		ContextWindowSet:          contextWindowSet,
		AutoCompactTokenLimit:     autoCompact,
		AutoCompactTokenLimitSet:  autoCompactSet,
		MaxQCRounds:               maxRounds,
		MaxQCNegotiationRounds:    maxNegotiationRounds,
		MaxQCNegotiationRoundsSet: negotiationSet,
		MaxGatekeeperReworks:      maxGKReworks,
		MaxGatekeeperReworksSet:   maxGKReworksSet,
		Arbitrator:                arbitratorVal,
		ArbitratorAddr:            arbitratorAddr,
		ArbitratorConfig:          arbitratorCfg,
		ReviseTriage:              reviseTriage,
		Gatekeepers:               gatekeepers,
		ToolIDs:                   readStringSliceAttr(val, "tool_ids"),
		ToolCallQuota:             readOptionalIntMap(attrOrNil(val, "tool_call_quota")),
		AllowedTools:              readOptionalStringSlice(attrOrNil(val, "allowed_tools")),
		DisallowedTools:           readOptionalStringSlice(attrOrNil(val, "disallowed_tools")),
		SkillDirectories:          skillDirs,
		Skills:                    readStringSliceAttr(val, "skills"),
		DisabledSkills:            readStringSliceAttr(val, "disabled_skills"),
		Retry:                     decodeRetryOverrideFromPlanConfig(attrOrNil(val, "retry")),
	}, nil
}

func decodeQCReviseTriageFromPlanValMode(val cty.Value, scope string, allowUnknown bool) (*workerspec.QCReviseTriageSpec, error) {
	raw := attrOrNil(val, "revise_triage")
	if raw == cty.NilVal {
		return nil, nil
	}
	return decodeQCReviseTriageValue(raw, scope, allowUnknown)
}

func decodeQCReviseTriageValue(raw cty.Value, scope string, allowUnknown bool) (*workerspec.QCReviseTriageSpec, error) {
	unmarked, _ := raw.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() {
		return nil, nil
	}
	switch {
	case unmarked.Type().IsListType() || unmarked.Type().IsTupleType():
		if !unmarked.IsKnown() || !unmarked.CanIterateElements() {
			if allowUnknown {
				return workerspec.DefaultQCReviseTriageSpec(), nil
			}
			return nil, fmt.Errorf("%s qc revise_triage must be a known object", scope)
		}
		count := unmarked.LengthInt()
		if count == 0 {
			return nil, nil
		}
		if count > 1 {
			return nil, fmt.Errorf("%s qc supports at most one revise_triage block", scope)
		}
		return decodeQCReviseTriageValue(raw.Index(cty.NumberIntVal(0)), scope, allowUnknown)
	case unmarked.Type().IsObjectType() || unmarked.Type().IsMapType():
		return decodeQCReviseTriageObject(unmarked, raw, scope, allowUnknown)
	default:
		if !unmarked.IsKnown() && allowUnknown {
			return workerspec.DefaultQCReviseTriageSpec(), nil
		}
		return nil, fmt.Errorf("%s qc revise_triage must be a known object", scope)
	}
}

func decodeQCReviseTriageObject(unmarked, raw cty.Value, scope string, allowUnknown bool) (*workerspec.QCReviseTriageSpec, error) {
	spec := workerspec.DefaultQCReviseTriageSpec()
	if unmarked.IsKnown() {
		spec.ModelProvider = defaultNullObject(attrOrNil(raw, "model_provider"))
		spec.ModelProviderSet = readBoolAttr(raw, "model_provider_set", hasAttr(raw, "model_provider"))
		if err := applyQCReviseTriageFields(raw, spec, scope); err != nil {
			return nil, err
		}
	}
	if !unmarked.IsWhollyKnown() {
		if !allowUnknown {
			return nil, fmt.Errorf("%s qc revise_triage must be a known object", scope)
		}
		if err := workerspec.ValidateQCReviseTriageSpec(spec); err != nil {
			return nil, fmt.Errorf("%s qc revise_triage: %w", scope, err)
		}
		return spec, nil
	}
	if spec.ModelProviderSet {
		provider, _ := spec.ModelProvider.UnmarkDeep()
		if provider != cty.NilVal && !provider.IsNull() {
			if err := validateKnownBlockRef(spec.ModelProvider, "model_provider", scope+" qc revise_triage model_provider"); err != nil {
				return nil, err
			}
		}
	}
	if err := workerspec.ValidateQCReviseTriageSpec(spec); err != nil {
		return nil, fmt.Errorf("%s qc revise_triage: %w", scope, err)
	}
	return spec, nil
}

// applyQCReviseTriageFields mirrors the Plan-time strict decoders so deferred Apply cannot
// silently default a wrong-typed timeout or truncate a non-integral token budget.
func applyQCReviseTriageFields(raw cty.Value, spec *workerspec.QCReviseTriageSpec, scope string) error {
	if model, ok, err := optionalQCReviseTriageString(raw, "model", scope); err != nil {
		return err
	} else if ok {
		spec.Model = model
	}
	if effort, ok, err := optionalQCReviseTriageString(raw, "reasoning_effort", scope); err != nil {
		return err
	} else if ok {
		spec.ReasoningEffort = effort
	}
	if timeout, ok, err := optionalQCReviseTriageString(raw, "timeout", scope); err != nil {
		return err
	} else if ok && timeout != "" {
		spec.Timeout = timeout
	}
	if tokens, ok, err := optionalQCReviseTriageTokens(raw, "max_output_tokens", scope); err != nil {
		return err
	} else if ok {
		spec.MaxOutputTokens = tokens
	}
	if rounds, ok, err := optionalQCReviseTriageTokens(raw, "max_consecutive_pedantic_rounds", scope); err != nil {
		return err
	} else if ok {
		spec.MaxConsecutivePedanticRounds = rounds
		spec.MaxConsecutivePedanticRoundsSet = true
	}
	if guidance, ok, err := optionalQCReviseTriageString(raw, "guidance", scope); err != nil {
		return err
	} else if ok {
		spec.Guidance = guidance
		spec.GuidanceSensitive = raw.GetAttr("guidance").HasMarkDeep(golden.SensitiveMark)
	}
	return nil
}

func optionalQCReviseTriageString(raw cty.Value, attr, scope string) (string, bool, error) {
	if !hasAttr(raw, attr) {
		return "", false, nil
	}
	value, _ := raw.GetAttr(attr).UnmarkDeep()
	if value == cty.NilVal || value.IsNull() || !value.IsKnown() {
		return "", false, nil
	}
	if !value.Type().Equals(cty.String) {
		return "", false, fmt.Errorf("%s qc revise_triage %s must be a string", scope, attr)
	}
	return strings.TrimSpace(value.AsString()), true, nil
}

func optionalQCReviseTriageTokens(raw cty.Value, attr, scope string) (int, bool, error) {
	if !hasAttr(raw, attr) {
		return 0, false, nil
	}
	value, _ := raw.GetAttr(attr).UnmarkDeep()
	if value == cty.NilVal || value.IsNull() || !value.IsKnown() {
		return 0, false, nil
	}
	if !value.Type().Equals(cty.Number) {
		return 0, false, fmt.Errorf("%s qc revise_triage %s must be an integer", scope, attr)
	}
	bf := value.AsBigFloat()
	if bf.IsInf() || !bf.IsInt() {
		return 0, false, fmt.Errorf("%s qc revise_triage %s must be a finite whole integer", scope, attr)
	}
	i64, acc := bf.Int64()
	if acc != big.Exact || i64 < math.MinInt || i64 > math.MaxInt {
		return 0, false, fmt.Errorf("%s qc revise_triage %s integer value is out of range", scope, attr)
	}
	return int(i64), true, nil
}

func applyPlanContextAndReadQuota(cfg *workerspec.Config, val cty.Value, scope string) error {
	if n, ok := readOptionalInt64Attr(val, "context_window"); ok && n > 0 {
		cfg.ContextWindow = n
	}
	if n, ok := readOptionalInt64Attr(val, "auto_compact_token_limit"); ok && n > 0 {
		cfg.AutoCompactTokenLimit = n
	}
	if n, ok := readOptionalIntAttr(val, "read_only_call_cap"); ok && n > 0 {
		cfg.ReadOnlyCallCap = n
	}
	return validateContextWindowConfig(cfg.ContextWindow, cfg.AutoCompactTokenLimit, scope)
}

func applyDeferredContextAndReadQuota(cfg *workerspec.Config, val cty.Value, scope string) error {
	contextWindow, contextSet, err := optionalPositiveInt64Val(attrOrNil(val, "context_window"), scope+" context_window")
	if err != nil {
		return err
	}
	autoCompact, autoSet, err := optionalPositiveInt64Val(attrOrNil(val, "auto_compact_token_limit"), scope+" auto_compact_token_limit")
	if err != nil {
		return err
	}
	readOnly, readOnlySet, err := optionalPositiveIntVal(attrOrNil(val, "read_only_call_cap"), scope+" read_only_call_cap")
	if err != nil {
		return err
	}
	if contextSet {
		cfg.ContextWindow = contextWindow
	}
	if autoSet {
		cfg.AutoCompactTokenLimit = autoCompact
	}
	if readOnlySet {
		cfg.ReadOnlyCallCap = readOnly
	}
	return validateContextWindowConfig(cfg.ContextWindow, cfg.AutoCompactTokenLimit, scope)
}

func validateContextWindowConfig(contextWindow, autoCompact int64, scope string) error {
	if contextWindow > 0 && autoCompact > 0 && autoCompact > contextWindow {
		return fmt.Errorf("%s auto_compact_token_limit (%d) must not exceed context_window (%d)", scope, autoCompact, contextWindow)
	}
	return nil
}

func optionalPositiveInt64Val(val cty.Value, scope string) (int64, bool, error) {
	if val == cty.NilVal {
		return 0, false, nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return 0, false, nil
	}
	if !unmarked.IsWhollyKnown() || !unmarked.Type().Equals(cty.Number) {
		return 0, false, fmt.Errorf("%s must be a positive integer", scope)
	}
	bf := unmarked.AsBigFloat()
	if bf.IsInf() || !bf.IsInt() {
		return 0, false, fmt.Errorf("%s must be a positive integer", scope)
	}
	i64, acc := bf.Int64()
	if acc != big.Exact || i64 <= 0 {
		return 0, false, fmt.Errorf("%s must be a positive integer", scope)
	}
	return i64, true, nil
}

func optionalPositiveIntVal(val cty.Value, scope string) (int, bool, error) {
	i64, set, err := optionalPositiveInt64Val(val, scope)
	if err != nil || !set {
		return 0, set, err
	}
	if i64 > int64(math.MaxInt) {
		return 0, false, fmt.Errorf("%s must be a positive integer", scope)
	}
	return int(i64), true, nil
}

func decodeQCContextWindowAttrs(val cty.Value, scope string) (int64, bool, int64, bool, error) {
	contextWindow, contextSet, err := decodeOptionalPositiveInt64Attr(val, "context_window", "context_window_set", scope+" qc context_window")
	if err != nil {
		return 0, false, 0, false, err
	}
	autoCompact, autoSet, err := decodeOptionalPositiveInt64Attr(val, "auto_compact_token_limit", "auto_compact_token_limit_set", scope+" qc auto_compact_token_limit")
	if err != nil {
		return 0, false, 0, false, err
	}
	if err := validateContextWindowConfig(contextWindow, autoCompact, scope+" qc"); err != nil {
		return 0, false, 0, false, err
	}
	return contextWindow, contextSet, autoCompact, autoSet, nil
}

func decodeOptionalPositiveInt64Attr(val cty.Value, attr, setAttr, scope string) (int64, bool, error) {
	if hasAttr(val, setAttr) && !readBoolAttr(val, setAttr, false) {
		return 0, false, nil
	}
	return optionalPositiveInt64Val(attrOrNil(val, attr), scope)
}

func decodeQCNegotiationRounds(val cty.Value, scope string) (int, error) {
	maxNegotiationRounds := workerspec.DefaultMaxQCNegotiationRounds
	if !hasAttr(val, "max_qc_negotiation_rounds") {
		return maxNegotiationRounds, nil
	}
	n, set, err := optionalWholeIntVal(val.GetAttr("max_qc_negotiation_rounds"), scope+" qc max_qc_negotiation_rounds")
	if err != nil {
		return 0, err
	}
	if !set {
		return maxNegotiationRounds, nil
	}
	if n < 0 {
		return 0, fmt.Errorf("%s qc max_qc_negotiation_rounds must be non-negative", scope)
	}
	return n, nil
}

func decodeQCGatekeeperReworks(val cty.Value, scope string) (int, bool, error) {
	maxGKReworks := workerspec.DefaultMaxGatekeeperReworks
	if !hasAttr(val, "max_gatekeeper_reworks") {
		return maxGKReworks, false, nil
	}
	n, set, err := optionalWholeIntVal(val.GetAttr("max_gatekeeper_reworks"), scope+" qc max_gatekeeper_reworks")
	if err != nil {
		return 0, false, err
	}
	if !set {
		return maxGKReworks, false, nil
	}
	if n < 0 {
		return 0, false, fmt.Errorf("%s qc max_gatekeeper_reworks must be non-negative", scope)
	}
	return n, readBoolAttr(val, "max_gatekeeper_reworks_set", true), nil
}

func decodeQCGatekeepers(val cty.Value, plannedQC *workerspec.QCConfig, scope string) ([]workerspec.GatekeeperConfig, error) {
	if hasAttr(val, "gatekeepers") {
		return decodeGatekeepersFromPlanVal(val.GetAttr("gatekeepers"), scope+" qc")
	}
	if !hasAttr(val, "gatekeeper") {
		return nil, nil
	}
	gatekeepers, err := decodeGatekeepersFromPlanVal(val.GetAttr("gatekeeper"), scope+" qc")
	if err != nil {
		return nil, err
	}
	if plannedQC == nil || len(plannedQC.Gatekeepers) == 0 || len(gatekeepers) == 0 {
		return gatekeepers, nil
	}
	byName := make(map[string]workerspec.GatekeeperConfig, len(gatekeepers))
	for _, gk := range gatekeepers {
		byName[gk.Name] = gk
	}
	return orderByPlannedNames(byName, plannedQC.Gatekeepers, func(g workerspec.GatekeeperConfig) string { return g.Name }), nil
}

func resolveQCNegotiationSet(val cty.Value, maxNegotiationRounds int) bool {
	if hasAttr(val, "max_qc_negotiation_rounds_set") {
		return readBoolAttr(val, "max_qc_negotiation_rounds_set", false)
	}
	if hasAttr(val, "max_qc_negotiation_rounds") {
		return maxNegotiationRounds != workerspec.DefaultMaxQCNegotiationRounds
	}
	return false
}

func decodeQCArbitratorFields(val cty.Value, scope string) (cty.Value, string, *arbitratorspec.ArbitratorConfig, error) {
	arbitratorVal := cty.NullVal(cty.EmptyObject)
	arbitratorAddr := ""
	if raw := attrOrNil(val, "arbitrator"); raw != cty.NilVal {
		unmarkedArbitrator, _ := raw.UnmarkDeep()
		if !unmarkedArbitrator.IsNull() {
			addr, err := workerspec.ArbitratorReferenceAddress(raw)
			if err != nil {
				return cty.NilVal, "", nil, fmt.Errorf("%s: %w", scope, err)
			}
			arbitratorVal = raw
			arbitratorAddr = addr
		}
	}
	var arbitratorCfg *arbitratorspec.ArbitratorConfig
	if raw := attrOrNil(val, "arbitrator_config"); raw != cty.NilVal {
		unmarkedSnapshot, _ := raw.UnmarkDeep()
		if !unmarkedSnapshot.IsNull() {
			decoded, err := workerspec.DecodeArbitratorConfigValue(scope+" qc arbitrator", raw)
			if err != nil {
				return cty.NilVal, "", nil, err
			}
			arbitratorCfg = decoded
		}
	}
	return arbitratorVal, arbitratorAddr, arbitratorCfg, nil
}

func decodeFallbacksFromPlanList(val cty.Value) ([]workerspec.FallbackConfig, error) {
	if val == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.CanIterateElements() || unmarked.LengthInt() == 0 {
		return nil, nil
	}
	out := make([]workerspec.FallbackConfig, 0, unmarked.LengthInt())
	for it := val.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		maxReworks := 2
		if n, ok := readOptionalIntAttr(elem, "max_reworks"); ok {
			maxReworks = n
		}
		out = append(out, workerspec.FallbackConfig{
			Name:       readStringAttr(elem, "name"),
			On:         readStringSliceAttr(elem, "on"),
			Target:     readStringAttr(elem, "target"),
			MaxReworks: maxReworks,
			Artifacts:  readStringSliceAttr(elem, "artifacts"),
		})
	}
	return out, nil
}

func decodeFallbacksFromDeferredMap(val cty.Value, plannedOrder []workerspec.FallbackConfig) ([]workerspec.FallbackConfig, error) {
	if val == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || (!unmarked.Type().IsObjectType() && !unmarked.Type().IsMapType()) {
		return nil, nil
	}
	byName := make(map[string]workerspec.FallbackConfig, unmarked.LengthInt())
	for name := range unmarked.AsValueMap() {
		elem := getMapOrAttr(val, name)
		maxReworks := 2
		if n, ok := readOptionalIntAttr(elem, "max_reworks"); ok {
			maxReworks = n
		}
		var artNames []string
		if artsVal := attrOrNil(elem, "artifacts"); artsVal != cty.NilVal {
			unmarkedArts, _ := artsVal.UnmarkDeep()
			if !unmarkedArts.IsNull() && unmarkedArts.IsKnown() && unmarkedArts.CanIterateElements() {
				for it := unmarkedArts.ElementIterator(); it.Next(); {
					_, artElem := it.Element()
					if artElem.Type().Equals(cty.String) {
						artNames = append(artNames, artElem.AsString())
					} else if artName := readStringAttr(artElem, "name"); artName != "" {
						artNames = append(artNames, artName)
					}
				}
			}
		}
		byName[name] = workerspec.FallbackConfig{
			Name:       name,
			On:         readStringSliceAttr(elem, "on"),
			Target:     readStringAttr(elem, "target"),
			MaxReworks: maxReworks,
			Artifacts:  artNames,
		}
	}
	return orderByPlannedNames(byName, plannedOrder, func(f workerspec.FallbackConfig) string { return f.Name }), nil
}

func orderByPlannedNames[T any](byName map[string]T, planned []T, keyOf func(T) string) []T {
	if len(byName) == 0 {
		return nil
	}
	out := make([]T, 0, len(byName))
	used := make(map[string]bool, len(byName))
	for _, item := range planned {
		k := keyOf(item)
		if updated, ok := byName[k]; ok {
			out = append(out, updated)
			used[k] = true
		}
	}
	var extra []string
	for k := range byName {
		if !used[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		out = append(out, byName[k])
	}
	return out
}

// evalApplyUpstream re-validates a planned node's upstream during apply. A plan-time
// deferred expression (Form C) is re-parsed with the same rules as plan time, so the
// resolved ref/commit SHA always satisfies the shared UpstreamRef contract.
func evalApplyUpstream(ctx *hcl.EvalContext, cfg cty.Value, scope string) (corespec.ResolvedUpstream, error) {
	upstreamVal, err := evalAttrOrFallback(
		ctx,
		readStringAttr(cfg, "upstream_expr"),
		attrOrNil(cfg, "upstream"),
		scope+".upstream",
	)
	if err != nil {
		return corespec.ResolvedUpstream{}, err
	}
	unmarked, _ := upstreamVal.UnmarkDeep()
	if !unmarked.IsKnown() {
		return corespec.ResolvedUpstream{}, fmt.Errorf("%s upstream must be wholly known during apply", scope)
	}
	resolved, err := corespec.ParseUpstreamValue(upstreamVal, scope+" upstream")
	if err != nil {
		return corespec.ResolvedUpstream{}, err
	}
	if resolved.Ref == "" && resolved.CommitSHA == "" {
		return corespec.ResolvedUpstream{}, fmt.Errorf("%s upstream must expose a branch/tag ref or a commit SHA", scope)
	}
	if resolved.CommitSHA == "" {
		if err := corespec.ValidateBranchName(resolved.Ref); err != nil {
			return corespec.ResolvedUpstream{}, fmt.Errorf("%s upstream: %w", scope, err)
		}
	}
	return resolved, nil
}

func resolveApplySourceURL(ctx *hcl.EvalContext, opts evalOptions, node plan.NodeSpec, extraExpr string) string {
	plansToSearch := sourceURLPlans(opts)
	exprs := sourceURLExprs(node, extraExpr)
	if opts.plan != nil && len(exprs) > 0 {
		if u := resolveSourceURLFromExprs(opts.plan, exprs); u != "" {
			return u
		}
	}
	if opts.plan != nil {
		if u := dependencySourceURL(node, opts.plan); u != "" {
			return u
		}
	}
	for _, p := range plansToSearch {
		u, ambiguous := singlePlanSourceURL(p)
		if u != "" {
			return u
		}
		if ambiguous {
			break
		}
	}
	return contextSourceURL(ctx)
}

func sourceURLPlans(opts evalOptions) []*plan.Plan {
	plansToSearch := make([]*plan.Plan, 0, 1+len(opts.parentPlans))
	if opts.plan != nil {
		plansToSearch = append(plansToSearch, opts.plan)
	}
	for i := len(opts.parentPlans) - 1; i >= 0; i-- {
		plansToSearch = append(plansToSearch, opts.parentPlans[i])
	}
	return plansToSearch
}

func sourceURLExprs(node plan.NodeSpec, extraExpr string) []string {
	var exprs []string
	if upstreamExpr := readStringAttr(node.Config, "upstream_expr"); upstreamExpr != "" {
		exprs = append(exprs, upstreamExpr)
	}
	if extraExpr != "" {
		exprs = append(exprs, extraExpr)
	}
	return exprs
}

func dependencySourceURL(node plan.NodeSpec, planned *plan.Plan) string {
	byAddr := make(map[string]plan.NodeSpec, len(planned.Nodes()))
	for _, n := range planned.Nodes() {
		byAddr[n.Address] = n
	}
	for _, dep := range node.Dependencies {
		depNode, ok := byAddr[dep]
		if !ok {
			continue
		}
		if u := dependencyNodeSourceURL(depNode); u != "" {
			return u
		}
	}
	return ""
}

func dependencyNodeSourceURL(node plan.NodeSpec) string {
	switch node.Kind {
	case "source":
		return readStringAttr(node.Config, "url")
	case "worker", "merge":
		return readStringAttr(node.Config, "source_url")
	case "dynamic_worker":
		if hasAttr(node.Config, "content") {
			return readStringAttr(node.Config.GetAttr("content"), "source_url")
		}
	}
	return ""
}

func singlePlanSourceURL(planned *plan.Plan) (string, bool) {
	var sourceURLs []string
	for _, n := range planned.Nodes() {
		if n.Kind != "source" {
			continue
		}
		if u := readStringAttr(n.Config, "url"); u != "" {
			sourceURLs = append(sourceURLs, u)
		}
	}
	if len(sourceURLs) == 1 {
		return sourceURLs[0], false
	}
	return "", len(sourceURLs) > 1
}

func contextSourceURL(ctx *hcl.EvalContext) string {
	if ctx == nil || ctx.Variables == nil {
		return ""
	}
	srcObj, ok := ctx.Variables["source"]
	if !ok || srcObj == cty.NilVal {
		return ""
	}
	unmarked, _ := srcObj.UnmarkDeep()
	if !unmarked.IsKnown() || unmarked.IsNull() || !unmarked.Type().IsObjectType() || unmarked.LengthInt() != 1 {
		return ""
	}
	entries := unmarked.AsValueMap()
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		if u := readStringAttr(entries[name], "url"); u != "" {
			return u
		}
	}
	return ""
}

func resolveSourceURLFromExprs(planned *plan.Plan, exprs []string) string {
	byAddr := make(map[string]plan.NodeSpec, len(planned.Nodes()))
	for _, n := range planned.Nodes() {
		byAddr[n.Address] = n
	}
	localExprs := planned.LocalExpressions()
	visitedLocals := make(map[string]bool)
	urls := make(map[string]struct{})
	for _, raw := range exprs {
		parsed, diags := hclsyntax.ParseExpression([]byte(raw), "source-url", hcl.InitialPos)
		if diags.HasErrors() {
			continue
		}
		inspectSourceURLPlanExpr(parsed, byAddr, localExprs, visitedLocals, urls)
	}
	for u := range urls {
		if len(urls) == 1 {
			return u
		}
	}
	return ""
}

func inspectSourceURLPlanExpr(expr hcl.Expression, byAddr map[string]plan.NodeSpec, localExprs map[string]string, visitedLocals map[string]bool, urls map[string]struct{}) {
	if expr == nil {
		return
	}
	for _, tr := range expr.Variables() {
		collectSourceURLPlanTraversal(tr, byAddr, localExprs, visitedLocals, urls)
	}
}

func collectSourceURLPlanTraversal(tr hcl.Traversal, byAddr map[string]plan.NodeSpec, localExprs map[string]string, visitedLocals map[string]bool, urls map[string]struct{}) {
	switch tr.RootName() {
	case "local":
		collectLocalPlanSourceURL(tr, byAddr, localExprs, visitedLocals, urls)
	case "source":
		collectSourceBlockPlanURL(tr, byAddr, urls)
	case "worker", "dynamic_worker", "serialized_worker", "merge":
		collectWorkerPlanSourceURL(tr, byAddr, urls)
	}
}

func collectLocalPlanSourceURL(tr hcl.Traversal, byAddr map[string]plan.NodeSpec, localExprs map[string]string, visitedLocals map[string]bool, urls map[string]struct{}) {
	if len(tr) < 2 {
		return
	}
	attr, ok := tr[1].(hcl.TraverseAttr)
	if !ok || visitedLocals[attr.Name] {
		return
	}
	visitedLocals[attr.Name] = true
	raw, ok := localExprs[attr.Name]
	if !ok {
		return
	}
	parsed, diags := hclsyntax.ParseExpression([]byte(raw), "local."+attr.Name, hcl.InitialPos)
	if diags.HasErrors() {
		return
	}
	inspectSourceURLPlanExpr(parsed, byAddr, localExprs, visitedLocals, urls)
}

func collectSourceBlockPlanURL(tr hcl.Traversal, byAddr map[string]plan.NodeSpec, urls map[string]struct{}) {
	if len(tr) < 2 {
		return
	}
	attr, ok := tr[1].(hcl.TraverseAttr)
	if !ok {
		return
	}
	if n, exists := byAddr["source."+attr.Name]; exists {
		if u := readStringAttr(n.Config, "url"); u != "" {
			urls[u] = struct{}{}
		}
	}
}

func collectWorkerPlanSourceURL(tr hcl.Traversal, byAddr map[string]plan.NodeSpec, urls map[string]struct{}) {
	if len(tr) < 2 {
		return
	}
	attr, ok := tr[1].(hcl.TraverseAttr)
	if !ok {
		return
	}
	n, exists := byAddr[tr.RootName()+"."+attr.Name]
	if !exists {
		return
	}
	if u := workerPlanNodeSourceURL(n); u != "" {
		urls[u] = struct{}{}
	}
}

func workerPlanNodeSourceURL(node plan.NodeSpec) string {
	if u := readStringAttr(node.Config, "source_url"); u != "" {
		return u
	}
	if node.Kind == "dynamic_worker" && hasAttr(node.Config, "content") {
		return readStringAttr(node.Config.GetAttr("content"), "source_url")
	}
	if node.Kind == "serialized_worker" && hasAttr(node.Config, "upstream") {
		return readStringAttr(node.Config.GetAttr("upstream"), "url")
	}
	return ""
}

func attrOrNil(obj cty.Value, attr string) cty.Value {
	if !hasAttr(obj, attr) {
		return cty.NilVal
	}
	return obj.GetAttr(attr)
}

func getMapOrAttr(obj cty.Value, key string) cty.Value {
	unmarked, _ := obj.UnmarkDeep()
	if unmarked.Type().IsObjectType() {
		return obj.GetAttr(key)
	}
	return obj.Index(cty.StringVal(key))
}

func defaultNullObject(v cty.Value) cty.Value {
	if v == cty.NilVal {
		return cty.NullVal(cty.EmptyObject)
	}
	return v
}

func optionalPromptValue(v cty.Value) cty.Value {
	if v == cty.NilVal {
		return cty.NilVal
	}
	unmarked, _ := v.UnmarkDeep()
	if unmarked.IsNull() {
		return cty.NilVal
	}
	return v
}

func defaultNonEmpty(val, fallback string) string {
	if strings.TrimSpace(val) == "" {
		return fallback
	}
	return val
}

func requireKnownNonBlankStringVal(val cty.Value, scope string) (string, error) {
	if val == cty.NilVal {
		return "", fmt.Errorf("%s is required", scope)
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return "", fmt.Errorf("%s must not be null", scope)
	}
	if !unmarked.IsWhollyKnown() || !unmarked.Type().Equals(cty.String) {
		return "", fmt.Errorf("%s must be a wholly known string", scope)
	}
	s := unmarked.AsString()
	if strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("%s must not be empty", scope)
	}
	return s, nil
}

func optionalKnownStringVal(val cty.Value, scope string) (string, bool, error) {
	if val == cty.NilVal {
		return "", false, nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return "", false, nil
	}
	if !unmarked.IsWhollyKnown() || !unmarked.Type().Equals(cty.String) {
		return "", false, fmt.Errorf("%s must be a known string", scope)
	}
	return unmarked.AsString(), true, nil
}

func optionalWholeIntVal(val cty.Value, scope string) (int, bool, error) {
	if val == cty.NilVal {
		return 0, false, nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return 0, false, nil
	}
	if !unmarked.IsWhollyKnown() || !unmarked.Type().Equals(cty.Number) {
		return 0, false, fmt.Errorf("%s must be an integer", scope)
	}
	bf := unmarked.AsBigFloat()
	if bf.IsInf() || !bf.IsInt() {
		return 0, false, fmt.Errorf("%s must be a finite whole integer", scope)
	}
	i64, acc := bf.Int64()
	if acc != big.Exact || i64 < math.MinInt || i64 > math.MaxInt {
		return 0, false, fmt.Errorf("%s integer out of range", scope)
	}
	return int(i64), true, nil
}

func decodeOptionalStringSliceVal(val cty.Value, scope string) ([]string, error) {
	if val == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return nil, nil
	}
	if !unmarked.IsWhollyKnown() || (!unmarked.Type().IsListType() && !unmarked.Type().IsTupleType() && !unmarked.Type().IsSetType()) {
		return nil, fmt.Errorf("%s must be a list of strings", scope)
	}
	out := make([]string, 0, unmarked.LengthInt())
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		if elem.IsNull() || !elem.Type().Equals(cty.String) {
			return nil, fmt.Errorf("%s must contain non-null strings", scope)
		}
		out = append(out, elem.AsString())
	}
	return out, nil
}

func decodeIntMapVal(val cty.Value, scope string) (map[string]int, error) {
	if val == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return nil, nil
	}
	if !unmarked.IsWhollyKnown() || (!unmarked.Type().IsMapType() && !unmarked.Type().IsObjectType()) {
		return nil, fmt.Errorf("%s must be a map of integers", scope)
	}
	out := make(map[string]int, unmarked.LengthInt())
	for it := unmarked.ElementIterator(); it.Next(); {
		k, elem := it.Element()
		n, set, err := optionalWholeIntVal(elem, fmt.Sprintf("%s[%q]", scope, k.AsString()))
		if err != nil {
			return nil, err
		}
		if !set {
			return nil, fmt.Errorf("%s[%q] must not be null", scope, k.AsString())
		}
		out[k.AsString()] = n
	}
	return out, nil
}

func readOptionalIntMap(val cty.Value) map[string]int {
	m, err := decodeIntMapVal(val, "tool_call_quota")
	if err != nil {
		return nil
	}
	return m
}

func readOptionalStringSlice(val cty.Value) []string {
	s, err := decodeOptionalStringSliceVal(val, "list")
	if err != nil {
		return nil
	}
	return s
}
