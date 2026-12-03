package spec

import (
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// ResolvedUpstream is the normalized result of an `upstream` reference.
//
// URL is the repository URL the upstream work is pinned against. Ref is a
// branch or tag name. CommitSHA is non-empty only when the upstream object
// exposes a pinned commit SHA (source, worker, merge, or serialized_worker values). SourceAddr
// is the `source.<name>` address when the upstream (or its fallback source) is a
// source block, which is what credential resolution keys off.
type ResolvedUpstream struct {
	URL        string
	Ref        string
	CommitSHA  string
	SourceAddr string
}

// UpstreamSpec retains the raw upstream object plus the HCL expression text
// used for Apply-time re-evaluation. Expression is only populated for
// expressions whose value is not wholly known at plan time.
type UpstreamSpec struct {
	Value      cty.Value
	Expression string
	URL        string
}

var upstreamProducingKinds = map[string]struct{}{
	"source":            {},
	"worker":            {},
	"merge":             {},
	"serialized_worker": {},
}

var upstreamNonProducingKinds = map[string]struct{}{
	"sandbox":        {},
	"harness":        {},
	"model_provider": {},
	"preserve":       {},
	"tool":           {},
	"mcp_server":     {},
	"external_tool":  {},
}

// ParseUpstreamValue validates a fully-evaluated upstream value (Form A or
// Form B) and extracts the normalized reference.
func ParseUpstreamValue(val cty.Value, scope string) (ResolvedUpstream, error) {
	if val == cty.NilVal {
		return ResolvedUpstream{}, fmt.Errorf("%s upstream must not be null", scope)
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() {
		return ResolvedUpstream{}, fmt.Errorf("%s upstream must not be null", scope)
	}
	if !unmarked.IsKnown() {
		return ResolvedUpstream{}, fmt.Errorf("%s upstream must be known at this point; use a module or local expression when it is only known at apply time", scope)
	}
	if !unmarked.Type().IsObjectType() {
		if unmarked.Type().Equals(cty.String) {
			return ResolvedUpstream{}, fmt.Errorf("%s upstream must be a block reference (source, worker, merge, or serialized_worker), not a branch name; write upstream = source.<name> instead of upstream = source.<name>.branch", scope)
		}
		return ResolvedUpstream{}, fmt.Errorf("%s upstream must be a block reference (source, worker, merge, or serialized_worker), not %s", scope, unmarked.Type().FriendlyName())
	}

	attrTypes := unmarked.Type().AttributeTypes()
	hasKind := attrTypes["kind"] == cty.String
	if hasKind {
		kind := knownStringAttr(unmarked, "kind")
		if kind == "" {
			return ResolvedUpstream{}, fmt.Errorf("%s upstream reference kind must be a known non-empty string", scope)
		}
		if _, ok := upstreamProducingKinds[kind]; ok {
			return parseProducingObject(unmarked, kind, scope)
		}
		if kind == "dynamic_worker" {
			name := knownStringAttr(unmarked, "name")
			if name == "" {
				name = "<name>"
			}
			return ResolvedUpstream{}, fmt.Errorf("%s upstream must reference a single dynamic_worker instance; write upstream = dynamic_worker.%s.workers[\"<key>\"]", scope, name)
		}
		if _, ok := upstreamNonProducingKinds[kind]; ok {
			return ResolvedUpstream{}, fmt.Errorf("%s upstream must reference a code-producing block (source, worker, merge, or serialized_worker); a %q block does not produce upstream work", scope, kind)
		}
		return ResolvedUpstream{}, fmt.Errorf("%s upstream must reference a code-producing block (source, worker, merge, or serialized_worker), got kind %q", scope, kind)
	}

	if _, ok := attrTypes["work_branch"]; ok {
		if _, hasSHA := attrTypes["commit_sha"]; hasSHA {
			return parseProducingObject(unmarked, "worker", scope)
		}
	}
	if _, ok := attrTypes["source"]; ok {
		return parseFallbackObject(unmarked, scope)
	}
	if _, ok := attrTypes["ref"]; ok {
		return parseFallbackObject(unmarked, scope)
	}
	return ResolvedUpstream{}, fmt.Errorf("%s upstream must reference a code-producing block (source, worker, merge, or serialized_worker)", scope)
}

func parseProducingObject(val cty.Value, kind, scope string) (ResolvedUpstream, error) {
	attrTypes := val.Type().AttributeTypes()
	_, hasWorkBranch := attrTypes["work_branch"]
	_, hasCommitSHA := attrTypes["commit_sha"]

	if kind == "source" {
		url, err := requiredKnownStringAttr(val, "url", scope+" upstream source url")
		if err != nil {
			return ResolvedUpstream{}, err
		}
		branch, err := requiredKnownStringAttr(val, "branch", scope+" upstream source branch")
		if err != nil {
			return ResolvedUpstream{}, err
		}
		return ResolvedUpstream{
			URL:        url,
			Ref:        branch,
			CommitSHA:  knownStringAttr(val, "commit_sha"),
			SourceAddr: knownStringAttr(val, "address"),
		}, nil
	}

	if !hasWorkBranch || !hasCommitSHA {
		return ResolvedUpstream{}, fmt.Errorf("%s upstream %s object is malformed; it must carry work_branch and commit_sha", scope, kind)
	}
	return ResolvedUpstream{
		URL:        knownStringAttr(val, "url"),
		Ref:        knownStringAttr(val, "work_branch"),
		CommitSHA:  knownStringAttr(val, "commit_sha"),
		SourceAddr: knownStringAttr(val, "address"),
	}, nil
}

func parseFallbackObject(val cty.Value, scope string) (ResolvedUpstream, error) {
	keys := make([]string, 0, len(val.Type().AttributeTypes()))
	for name := range val.Type().AttributeTypes() {
		keys = append(keys, name)
	}
	sort.Strings(keys)

	for _, key := range keys {
		if key != "source" && key != "ref" {
			return ResolvedUpstream{}, fmt.Errorf("%s upstream fallback must contain exactly the keys \"source\" and \"ref\"; unexpected key %q", scope, key)
		}
	}
	for _, required := range []string{"source", "ref"} {
		if _, ok := val.Type().AttributeTypes()[required]; !ok {
			return ResolvedUpstream{}, fmt.Errorf("%s upstream fallback must contain exactly the keys \"source\" and \"ref\"; missing required key %q", scope, required)
		}
	}

	source := val.GetAttr("source")
	if err := ValidateBlockReference(source, "source", scope+" upstream fallback source"); err != nil {
		return ResolvedUpstream{}, fmt.Errorf("%s upstream fallback source must reference a source block: %w", scope, err)
	}
	unmarkedSource, _ := source.UnmarkDeep()
	url, err := requiredKnownStringAttr(unmarkedSource, "url", scope+" upstream fallback source url")
	if err != nil {
		return ResolvedUpstream{}, err
	}

	refVal := val.GetAttr("ref")
	if refVal.IsNull() || !refVal.IsKnown() || !refVal.Type().Equals(cty.String) || strings.TrimSpace(refVal.AsString()) == "" {
		return ResolvedUpstream{}, fmt.Errorf("%s upstream ref must be a known non-empty string", scope)
	}
	ref := refVal.AsString()
	if err := ValidateBranchName(ref); err != nil {
		return ResolvedUpstream{}, fmt.Errorf("%s upstream ref: %w", scope, err)
	}

	return ResolvedUpstream{
		URL:        url,
		Ref:        ref,
		SourceAddr: knownStringAttr(unmarkedSource, "address"),
	}, nil
}

// ParseUpstreamExpr evaluates and validates an `upstream` expression. Values
// whose shape is a known object are accepted even when some attributes are only
// known at apply time; deferred is true only when the value itself is unknown
// (Form C), in which case the expression is retained for Apply-time
// re-validation and only `module` / `local` roots are allowed.
func ParseUpstreamExpr(expr hcl.Expression, ctx *hcl.EvalContext, scope string) (UpstreamSpec, ResolvedUpstream, bool, error) {
	if expr == nil {
		return UpstreamSpec{}, ResolvedUpstream{}, false, fmt.Errorf("%s upstream is required", scope)
	}
	val, diags := expr.Value(ctx)
	if diags.HasErrors() {
		return UpstreamSpec{}, ResolvedUpstream{}, false, fmt.Errorf("%s upstream: %w", scope, diags)
	}
	spec := UpstreamSpec{Value: val}

	unmarked, _ := val.UnmarkDeep()
	if !unmarked.IsKnown() {
		if err := validateDeferredUpstreamRoots(expr, scope); err != nil {
			return UpstreamSpec{}, ResolvedUpstream{}, false, err
		}
		spec.Expression = expressionText(expr)
		return spec, ResolvedUpstream{}, true, nil
	}
	if fallbackRefDeferred(unmarked) {
		resolved, err := parseDeferredFallbackObject(unmarked, scope)
		if err != nil {
			return UpstreamSpec{}, ResolvedUpstream{}, false, err
		}
		spec.Expression = expressionText(expr)
		spec.URL = resolved.URL
		return spec, resolved, true, nil
	}

	resolved, err := ParseUpstreamValue(val, scope)
	if err != nil {
		return UpstreamSpec{}, ResolvedUpstream{}, false, err
	}
	spec.URL = resolved.URL
	return spec, resolved, false, nil
}

// fallbackRefDeferred reports whether val is an explicit `{ source, ref }` upstream
// object whose ref is only known at apply time (for example a module input fed from a
// worker block value). The fallback shape itself stays plan-time validated.
func fallbackRefDeferred(val cty.Value) bool {
	if !val.Type().IsObjectType() {
		return false
	}
	attrTypes := val.Type().AttributeTypes()
	if len(attrTypes) != 2 {
		return false
	}
	if _, ok := attrTypes["source"]; !ok {
		return false
	}
	if _, ok := attrTypes["ref"]; !ok {
		return false
	}
	return !val.GetAttr("ref").IsKnown()
}

// parseDeferredFallbackObject validates everything an explicit fallback object can
// prove at plan time and leaves the unknown ref for Apply-time re-validation.
func parseDeferredFallbackObject(val cty.Value, scope string) (ResolvedUpstream, error) {
	source := val.GetAttr("source")
	if err := ValidateBlockReference(source, "source", scope+" upstream fallback source"); err != nil {
		return ResolvedUpstream{}, fmt.Errorf("%s upstream fallback source must reference a source block: %w", scope, err)
	}
	unmarkedSource, _ := source.UnmarkDeep()
	url, err := requiredKnownStringAttr(unmarkedSource, "url", scope+" upstream fallback source url")
	if err != nil {
		return ResolvedUpstream{}, err
	}
	return ResolvedUpstream{URL: url, SourceAddr: knownStringAttr(unmarkedSource, "address")}, nil
}

func validateDeferredUpstreamRoots(expr hcl.Expression, scope string) error {
	roots := map[string]struct{}{}
	for _, traversal := range expr.Variables() {
		root := traversal.RootName()
		if root != "module" && root != "local" {
			roots[root] = struct{}{}
		}
	}
	if len(roots) == 0 {
		return nil
	}
	names := make([]string, 0, len(roots))
	for name := range roots {
		names = append(names, name)
	}
	sort.Strings(names)
	return fmt.Errorf("%s upstream may only be deferred through module or local references, got unknown root %q; write upstream = module.<name>.<output> or a local expression", scope, names[0])
}

func expressionText(expr hcl.Expression) string {
	if traversal, ok := expr.(*hclsyntax.ScopeTraversalExpr); ok {
		var b strings.Builder
		for i, step := range traversal.Traversal {
			switch s := step.(type) {
			case hcl.TraverseRoot:
				b.WriteString(s.Name)
			case hcl.TraverseAttr:
				if i > 0 {
					b.WriteString(".")
				}
				b.WriteString(s.Name)
			case hcl.TraverseIndex:
				b.WriteString("[")
				if s.Key.Type().Equals(cty.String) && s.Key.IsKnown() {
					fmt.Fprintf(&b, "%q", s.Key.AsString())
				} else if s.Key.Type().Equals(cty.Number) && s.Key.IsKnown() {
					b.WriteString(s.Key.AsBigFloat().Text('f', -1))
				}
				b.WriteString("]")
			}
		}
		return b.String()
	}
	return ""
}

func requiredKnownStringAttr(val cty.Value, name, scope string) (string, error) {
	value := knownStringAttr(val, name)
	if value == "" {
		return "", fmt.Errorf("%s must be a known non-empty string", scope)
	}
	return value, nil
}

func knownStringAttr(val cty.Value, name string) string {
	if val == cty.NilVal || val.IsNull() || !val.Type().IsObjectType() || !val.Type().HasAttribute(name) {
		return ""
	}
	attr := val.GetAttr(name)
	if attr == cty.NilVal || attr.IsNull() || !attr.IsKnown() || !attr.Type().Equals(cty.String) {
		return ""
	}
	return strings.TrimSpace(attr.AsString())
}

// ValidateBlockReference verifies that value is an object produced by the block
// kind named by expectedKind (address plus kind attributes).
func ValidateBlockReference(value cty.Value, expectedKind, scope string) error {
	if value == cty.NilVal {
		return fmt.Errorf("%s must not be null", scope)
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() {
		return fmt.Errorf("%s must not be null", scope)
	}
	if !unmarked.Type().IsObjectType() {
		return fmt.Errorf("%s must reference a %s object", scope, expectedKind)
	}
	if !unmarked.Type().HasAttribute("address") || !unmarked.Type().HasAttribute("kind") {
		return fmt.Errorf("%s must reference a %s block", scope, expectedKind)
	}
	addr := unmarked.GetAttr("address")
	if addr.IsNull() || !addr.IsKnown() || !addr.Type().Equals(cty.String) || strings.TrimSpace(addr.AsString()) == "" {
		return fmt.Errorf("%s reference address must be a non-empty string", scope)
	}
	kind := unmarked.GetAttr("kind")
	if kind.IsNull() || !kind.IsKnown() || !kind.Type().Equals(cty.String) {
		return fmt.Errorf("%s reference kind must be %q", scope, expectedKind)
	}
	if kind.AsString() != expectedKind {
		return fmt.Errorf("%s must reference a %s block (got %q)", scope, expectedKind, kind.AsString())
	}
	return nil
}
