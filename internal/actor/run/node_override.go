package run

import (
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/plan"
	specpkg "github.com/lonegunmanb/sofa/internal/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/hcloverride"
	"github.com/zclconf/go-cty/cty"
)

// overrideNodeKinds are the plan kinds an operator overlay may target. Every other plan block is a
// module-scoped resource, or a coordinator sofa expands itself.
var overrideNodeKinds = map[string]struct{}{
	"worker":         {},
	"dynamic_worker": {},
	"merge":          {},
}

// validateNodeOverrides rejects an override set that cannot be applied to this Run. It runs before
// any NodeActor is seeded, so a rejected StartRun leaves no partial clone behind.
func validateNodeOverrides(st *persistedRunState, req *StartRunReq) error {
	if st == nil || req == nil || len(req.NodeOverrides) == 0 {
		return nil
	}
	reused := make(map[string]struct{}, len(req.SeededNodes))
	for addr := range req.SeededNodes {
		reused[strings.TrimSpace(addr)] = struct{}{}
	}
	addresses := make([]string, 0, len(req.NodeOverrides))
	for addr := range req.NodeOverrides {
		addresses = append(addresses, addr)
	}
	sort.Strings(addresses)
	for _, addr := range addresses {
		canon := strings.TrimSpace(addr)
		if canon == "" {
			return fmt.Errorf("node_overrides: node address must not be empty")
		}
		override := req.NodeOverrides[addr]
		if _, reusedNode := reused[canon]; reusedNode {
			return fmt.Errorf("node_overrides: %q is a reused node cloned from the parent run and cannot carry an override; only nodes in the diverged reset subgraph may be overridden", canon)
		}
		rec := st.Nodes[canon]
		if rec == nil {
			return fmt.Errorf("node_overrides: %q is not a node of this plan", canon)
		}
		if _, allowed := overrideNodeKinds[strings.TrimSpace(rec.Kind)]; !allowed {
			return fmt.Errorf("node_overrides: %q is a %s node and cannot be overridden", canon, rec.Kind)
		}
		if _, err := hcloverride.ParseOverrideMode(string(overrideModeOrDefault(override.Mode))); err != nil {
			return fmt.Errorf("node_overrides: %q: %w", canon, err)
		}
	}
	return nil
}

// overrideModeOrDefault normalizes an absent override mode to the merge mode the API documents.
func overrideModeOrDefault(mode hcloverride.OverrideMode) hcloverride.OverrideMode {
	if mode == "" {
		return hcloverride.OverrideModeMerge
	}
	return mode
}

// storeNodeOverrides persists the validated override set on the Run state, normalizing the mode so
// a reload never has to guess the default.
func storeNodeOverrides(st *persistedRunState, req *StartRunReq) {
	if st == nil || req == nil || len(req.NodeOverrides) == 0 {
		return
	}
	stored := make(map[string]PersistedNodeOverride, len(req.NodeOverrides))
	for addr, override := range req.NodeOverrides {
		stored[strings.TrimSpace(addr)] = PersistedNodeOverride{
			OverlayHCL: override.OverlayHCL,
			Mode:       overrideModeOrDefault(override.Mode),
			MergedHCL:  override.MergedHCL,
		}
	}
	st.NodeOverrides = stored
}

// nodeOverrideFor returns the persisted overlay of a canonical node address.
func nodeOverrideFor(st *persistedRunState, canon string) (PersistedNodeOverride, bool) {
	if st == nil || len(st.NodeOverrides) == 0 {
		return PersistedNodeOverride{}, false
	}
	override, ok := st.NodeOverrides[canon]
	if !ok || strings.TrimSpace(override.OverlayHCL) == "" {
		return PersistedNodeOverride{}, false
	}
	return override, true
}

// nodeOverrideForNode resolves the overlay that governs a dispatch record. A dynamic instance
// address (`parent["key"]`) wins over its parent declaration, so one shard can be diverged without
// redefining every sibling.
func nodeOverrideForNode(st *persistedRunState, rec *nodeStateRecord) (PersistedNodeOverride, bool) {
	if rec == nil {
		return PersistedNodeOverride{}, false
	}
	if override, ok := nodeOverrideFor(st, rec.CanonicalAddress); ok {
		return override, true
	}
	if rec.ParentDynamicAddr != "" {
		return nodeOverrideFor(st, rec.ParentDynamicAddr)
	}
	return PersistedNodeOverride{}, false
}

// persistMergedOverrideHCL records the effective source a dispatch actually derived from the
// operator overlay, so the audit trail and a cold reload can both reproduce the same config.
func persistMergedOverrideHCL(st *persistedRunState, canon, merged string, res *reconcilePlanResult) {
	if st == nil || merged == "" {
		return
	}
	override, ok := st.NodeOverrides[canon]
	if !ok || override.MergedHCL == merged {
		return
	}
	override.MergedHCL = merged
	st.NodeOverrides[canon] = override
	if res != nil {
		res.mutated = true
	}
}

// applyNodeOverrideDerivation runs the frozen diverge merger over the immutable planned origin
// source. The plan is never mutated: the returned typed configuration is the effective one for
// this dispatch only.
func (a *RunActor) applyNodeOverrideDerivation(
	plannedNode plan.NodeSpec,
	rec *nodeStateRecord,
	evalCtx *hcl.EvalContext,
	override PersistedNodeOverride,
) (NodeOverrideResult, error) {
	kind := strings.TrimSpace(plannedNode.Kind)
	if kind == "" && rec != nil {
		kind = strings.TrimSpace(rec.Kind)
	}
	return a.runHooks().ApplyNodeOverride(NodeOverrideRequest{
		NodeAddr:     nodeAddrFor(rec),
		Kind:         kind,
		ShortName:    overrideShortNameFor(rec),
		ModulePrefix: modulePrefixFor(rec),
		OriginalHCL:  plannedNode.Origin.Source,
		OverlayHCL:   override.OverlayHCL,
		Mode:         overrideModeOrDefault(override.Mode),
		EvalCtx:      evalCtx,
		// `self` is a purely plan-derived snapshot, rebuilt by the merger from the origin source,
		// which is the exact declaration the operator saw in the editor.
		Self:      cty.NilVal,
		Inherited: workerspec.ResolveInheritedWorkerDefaults(evalCtx),
	})
}

// overrideShortNameFor resolves the block-local name of an overridden node. A dynamic instance
// address is `parent["key"]`, so the short name is the parent declaration's name.
func overrideShortNameFor(rec *nodeStateRecord) string {
	if rec == nil {
		return ""
	}
	name := rec.CanonicalAddress
	if rec.ParentDynamicAddr != "" {
		name = rec.ParentDynamicAddr
	}
	if idx := strings.Index(name, "["); idx >= 0 {
		name = name[:idx]
	}
	if idx := strings.LastIndex(name, "."); idx >= 0 {
		name = name[idx+1:]
	}
	return name
}

func modulePrefixFor(rec *nodeStateRecord) string {
	if rec == nil {
		return ""
	}
	return rec.ModulePath
}

func nodeAddrFor(rec *nodeStateRecord) string {
	if rec == nil {
		return ""
	}
	return rec.CanonicalAddress
}

// overrideDiagnosticsError renders positional merger diagnostics as one dispatch error, so a bad
// overlay fails the node with a line:column instead of a generic message.
func overrideDiagnosticsError(nodeAddr string, diags []HclDiagnostic) error {
	if len(diags) == 0 {
		return nil
	}
	parts := make([]string, 0, len(diags))
	for _, diag := range diags {
		position := ""
		if diag.Line > 0 {
			position = fmt.Sprintf(" (%d:%d)", diag.Line, diag.Column)
		}
		detail := strings.TrimSpace(diag.Detail)
		if detail == "" {
			parts = append(parts, diag.Summary+position)
			continue
		}
		parts = append(parts, fmt.Sprintf("%s%s: %s", diag.Summary, position, detail))
	}
	return fmt.Errorf("node override for %s is invalid: %s", nodeAddr, strings.Join(parts, "; "))
}

// effectiveWorkerFromOverride selects the effective worker config an override produced. A dynamic
// (or serialized) instance is identified by its parent's worker key.
func effectiveWorkerFromOverride(result NodeOverrideResult, rec *nodeStateRecord) (*workerspec.Config, error) {
	if result.Worker != nil {
		worker, ok := result.Worker.(workerspec.Config)
		if !ok {
			return nil, fmt.Errorf("node override for %s produced an unsupported worker configuration %T", nodeAddrFor(rec), result.Worker)
		}
		return &worker, nil
	}
	if len(result.DynamicWorkers) == 0 {
		return nil, fmt.Errorf("node override for %s produced no worker configuration", nodeAddrFor(rec))
	}
	key := ""
	if rec != nil {
		key = rec.DynamicKey
	}
	for i := range result.DynamicWorkers {
		if result.DynamicWorkers[i].Name == key {
			worker, ok := result.DynamicWorkers[i].Config.(workerspec.Config)
			if !ok {
				return nil, fmt.Errorf("node override for %s produced an unsupported worker configuration %T", nodeAddrFor(rec), result.DynamicWorkers[i].Config)
			}
			return &worker, nil
		}
	}
	return nil, fmt.Errorf("node override for %s does not declare worker %q", nodeAddrFor(rec), key)
}

// overrideEffectiveEnvKeys recomputes the credential set a dispatch requires from the EFFECTIVE
// configuration instead of the immutable plan, so a switched harness / model_provider / tool pulls
// its own credentials and the credentials of the resource it replaced are dropped.
func overrideEffectiveEnvKeys(planned *plan.Plan, canon string, original, effective *workerspec.Config) []string {
	refs := make(map[string]struct{})
	if planned != nil && strings.TrimSpace(canon) != "" {
		if base, err := actorcfg.ExtractNodeEnvRefs(planned, canon); err == nil {
			for _, ref := range base {
				refs[ref] = struct{}{}
			}
		}
	}
	effectiveAddrs := actorcfg.WorkerConfigResourceAddresses(effective.ResourceRefs())
	effectiveSet := make(map[string]struct{}, len(effectiveAddrs))
	for _, addr := range effectiveAddrs {
		effectiveSet[addr] = struct{}{}
	}
	// A resource the overlay replaced may only contribute the credentials it uniquely owned, so its
	// refs are dropped before the effective refs are added back.
	for _, addr := range actorcfg.WorkerConfigResourceAddresses(original.ResourceRefs()) {
		if _, kept := effectiveSet[addr]; kept {
			continue
		}
		replaced, err := actorcfg.ExtractNodeEnvRefs(planned, addr)
		if err != nil {
			continue
		}
		for _, ref := range replaced {
			delete(refs, ref)
		}
	}
	for _, addr := range effectiveAddrs {
		effectiveRefs, err := actorcfg.ExtractNodeEnvRefs(planned, addr)
		if err != nil {
			continue
		}
		for _, ref := range effectiveRefs {
			refs[ref] = struct{}{}
		}
	}
	out := make([]string, 0, len(refs))
	for ref := range refs {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}

// overrideScrubValues collects the plaintext of every sensitive `var.*` / `local.*` value the
// overlay references, so the daemon's 068 scrubbing covers an override that pulls a secret the plan
// itself never mentioned.
func overrideScrubValues(evalCtx *hcl.EvalContext, overrides ...string) []string {
	if evalCtx == nil {
		return nil
	}
	seen := make(map[string]struct{})
	for _, override := range overrides {
		if strings.TrimSpace(override) == "" {
			continue
		}
		file, diags := hclsyntax.ParseConfig([]byte(override), "override.sofa.hcl", hcl.InitialPos)
		if diags.HasErrors() || file == nil {
			continue
		}
		body, ok := file.Body.(*hclsyntax.Body)
		if !ok {
			continue
		}
		for _, traversal := range overrideBodyTraversals(body) {
			value, ok := resolveOverrideTraversal(evalCtx, traversal)
			if !ok || !specpkg.IsSensitive(value) {
				continue
			}
			collectStringPlaintext(value, seen)
		}
	}
	out := make([]string, 0, len(seen))
	for value := range seen {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

// overrideBodyTraversals lists every variable reference an overlay body contains, including the
// references inside nested configuration blocks such as `qc {}`.
func overrideBodyTraversals(body *hclsyntax.Body) []hcl.Traversal {
	if body == nil {
		return nil
	}
	out := make([]hcl.Traversal, 0, len(body.Attributes))
	for _, attr := range body.Attributes {
		out = append(out, hclsyntax.Variables(attr.Expr)...)
	}
	for _, block := range body.Blocks {
		out = append(out, overrideBodyTraversals(block.Body)...)
	}
	return out
}

// resolveOverrideTraversal walks a `root.attr...` traversal through the evaluation context,
// treating each object-valued step as the next scope.
func resolveOverrideTraversal(evalCtx *hcl.EvalContext, traversal hcl.Traversal) (cty.Value, bool) {
	var current cty.Value
	for i, step := range traversal {
		var name string
		switch s := step.(type) {
		case hcl.TraverseRoot:
			name = s.Name
		case hcl.TraverseAttr:
			name = s.Name
		default:
			return cty.NilVal, false
		}
		if i == 0 {
			root, ok := evalCtx.Variables[name]
			if !ok {
				return cty.NilVal, false
			}
			current = root
		} else {
			unmarked, _ := current.UnmarkDeep()
			if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() ||
				!unmarked.Type().IsObjectType() || !unmarked.Type().HasAttribute(name) {
				return cty.NilVal, false
			}
			current = unmarked.GetAttr(name)
		}
		if i == len(traversal)-1 {
			return current, true
		}
	}
	return cty.NilVal, false
}

// collectStringPlaintext adds every known, non-empty string below value to dst.
func collectStringPlaintext(value cty.Value, dst map[string]struct{}) {
	unmarked, _ := value.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() {
		return
	}
	if unmarked.Type().Equals(cty.String) {
		if text := strings.TrimSpace(unmarked.AsString()); text != "" {
			dst[text] = struct{}{}
		}
		return
	}
	if !unmarked.CanIterateElements() {
		return
	}
	for it := unmarked.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		collectStringPlaintext(elem, dst)
	}
}
