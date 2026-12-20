package spec

import (
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	"github.com/zclconf/go-cty/cty"
)

// workerObjectBlockMembers maps the object-form members of a `workers` element onto the
// nested HCL block types the top-level worker schema already declares. Every other member
// is emitted as an attribute and validated by the worker decoder itself.
var workerObjectBlockMembers = map[string]string{
	"artifacts": "artifact",
	"imports":   "import_artifact",
	"qc":        "qc",
	"fallbacks": "fallback",
	"tool_uses": "tool_use",
	"retry":     "retry",
}

const workerObjectLeafPrefix = "__sofa_leaf_"

// workerObjectBinder binds every leaf of a workers element to a generated eval-context
// variable. The synthesized block therefore references the original cty values, keeping
// unknown values and sensitivity marks intact while the real worker decoder runs.
type workerObjectBinder struct {
	ctx  *hcl.EvalContext
	next int
}

func newWorkerObjectBinder(parent *hcl.EvalContext) *workerObjectBinder {
	if parent == nil {
		parent = &hcl.EvalContext{}
	}
	child := parent.NewChild()
	child.Variables = map[string]cty.Value{}
	return &workerObjectBinder{ctx: child}
}

func (b *workerObjectBinder) bind(val cty.Value) string {
	name := fmt.Sprintf("%s%d", workerObjectLeafPrefix, b.next)
	b.next++
	b.ctx.Variables[name] = val
	return name
}

// buildWorkerObjectSource renders one workers element as the HCL source of the equivalent
// `worker "<name>" { ... }` block. rawExprs splices an attribute as verbatim HCL text
// instead of a bound leaf value; it is keyed by attribute name and only used for the
// serialized_worker upstream inheritance.
func buildWorkerObjectSource(name string, attrs map[string]cty.Value, binder *workerObjectBinder, rawExprs map[string]string) (string, error) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "worker %q {\n", name)
	for _, key := range workerObjectSourceKeys(attrs, rawExprs) {
		if key == "name" {
			continue
		}
		if raw, ok := rawExprs[key]; ok {
			if _, present := attrs[key]; !present {
				fmt.Fprintf(&sb, "  %s = %s\n", key, raw)
				continue
			}
		}
		val := attrs[key]
		if val == cty.NilVal {
			continue
		}
		if blockType, ok := workerObjectBlockMembers[key]; ok {
			if err := writeWorkerObjectMember(&sb, "  ", blockType, val, binder); err != nil {
				return "", err
			}
			continue
		}
		fmt.Fprintf(&sb, "  %s = %s\n", key, binder.bind(val))
	}
	sb.WriteString("}\n")
	return sb.String(), nil
}

func workerObjectSourceKeys(attrs map[string]cty.Value, rawExprs map[string]string) []string {
	keys := make([]string, 0, len(attrs)+len(rawExprs))
	for key := range attrs {
		keys = append(keys, key)
	}
	for key := range rawExprs {
		if _, present := attrs[key]; !present {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func writeWorkerObjectMember(sb *strings.Builder, indent, blockType string, val cty.Value, binder *workerObjectBinder) error {
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() {
		return nil
	}
	if !unmarked.IsKnown() {
		return fail("%s must be fully known when the workers list is known at plan time", blockType)
	}
	// Only the top-level mark is stripped; nested sensitivity marks must survive so the
	// synthesized worker block reproduces them when the real decoder evaluates it.
	shallow, _ := val.Unmark()
	switch blockType {
	case "artifact", "import_artifact":
		return writeNamedObjectBlocks(sb, indent, blockType, shallow, binder)
	case "fallback", "tool_use":
		return writeObjectListBlocks(sb, indent, blockType, shallow, binder)
	case "qc":
		return writeQCBlock(sb, indent, shallow, binder)
	case "retry":
		return writeAnonymousBlock(sb, indent, blockType, shallow, binder, nil)
	default:
		return fail("%s is not supported inside a workers element", blockType)
	}
}

func writeNamedObjectBlocks(sb *strings.Builder, indent, blockType string, val cty.Value, binder *workerObjectBinder) error {
	val, _ = val.Unmark()
	if !val.Type().IsObjectType() && !val.Type().IsMapType() {
		return fail("%s must be an object keyed by name", blockType)
	}
	bodyMap := val.AsValueMap()
	for _, name := range sortedValueKeys(bodyMap) {
		if err := writeAnonymousBlock(sb, indent, blockType, bodyMap[name], binder, &name); err != nil {
			return err
		}
	}
	return nil
}

func writeObjectListBlocks(sb *strings.Builder, indent, blockType string, val cty.Value, binder *workerObjectBinder) error {
	val, _ = val.Unmark()
	t := val.Type()
	if !t.IsListType() && !t.IsTupleType() && !t.IsSetType() {
		return fail("%s must be a list of objects", blockType)
	}
	idx := 0
	for it := val.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		body, _ := elem.UnmarkDeep()
		if body == cty.NilVal || body.IsNull() || !body.IsKnown() || !body.Type().IsObjectType() {
			return fail("%s element %d must be an object", blockType, idx)
		}
		label, err := namedObjectLabel(body, blockType, idx)
		if err != nil {
			return err
		}
		shallow, _ := elem.Unmark()
		if err := writeAnonymousBlock(sb, indent, blockType, shallow, binder, &label); err != nil {
			return err
		}
		idx++
	}
	return nil
}

func writeQCBlock(sb *strings.Builder, indent string, val cty.Value, binder *workerObjectBinder) error {
	val, _ = val.Unmark()
	if !val.Type().IsObjectType() && !val.Type().IsMapType() {
		return fail("qc must be an object")
	}
	nested := map[string]cty.Value{}
	attrs := map[string]cty.Value{}
	for name, attr := range val.AsValueMap() {
		switch name {
		case "gatekeepers", "retry", "revise_triage":
			nested[name] = attr
		default:
			attrs[name] = attr
		}
	}
	return writeAnonymousBlock(sb, indent, "qc", cty.ObjectVal(attrs), binder, nil, nested)
}

// writeAnonymousBlock writes `blockType "<label>" { ... }` where the optional nested map
// holds members rendered as nested blocks instead of attributes.
func writeAnonymousBlock(
	sb *strings.Builder,
	indent, blockType string,
	val cty.Value,
	binder *workerObjectBinder,
	label *string,
	nested ...map[string]cty.Value,
) error {
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() {
		return nil
	}
	if err := validateAnonymousBlockValue(unmarked, blockType, label); err != nil {
		return err
	}
	if label != nil {
		fmt.Fprintf(sb, "%s%s %q {\n", indent, blockType, *label)
	} else {
		fmt.Fprintf(sb, "%s%s {\n", indent, blockType)
	}
	inner := indent + "  "
	shallow, _ := val.Unmark()
	if err := writeAnonymousBlockAttributes(sb, inner, blockType, shallow, binder, label); err != nil {
		return err
	}
	if err := writeAnonymousNestedBlocks(sb, inner, nested, binder); err != nil {
		return err
	}
	fmt.Fprintf(sb, "%s}\n", indent)
	return nil
}

func validateAnonymousBlockValue(unmarked cty.Value, blockType string, label *string) error {
	if !unmarked.IsKnown() || !unmarked.Type().IsObjectType() {
		if label != nil {
			return fail("%s %q must be a fully known object", blockType, *label)
		}
		return fail("%s must be a fully known object", blockType)
	}
	return nil
}

func writeAnonymousBlockAttributes(
	sb *strings.Builder,
	inner, blockType string,
	val cty.Value,
	binder *workerObjectBinder,
	label *string,
) error {
	val, _ = val.Unmark()
	for _, key := range sortedValueKeys(val.AsValueMap()) {
		if key == "name" && label != nil {
			continue
		}
		attrVal := val.GetAttr(key)
		if blockType == "fallback" && key == "target" {
			address, ok := workerObjectReferenceAddress(attrVal)
			if !ok {
				return fail("fallback target must reference a worker block")
			}
			// The target must stay a traversal so the worker decoder can classify the
			// ancestor; the evaluated object only carries its address, so re-render it.
			fmt.Fprintf(sb, "%s%s = %s\n", inner, key, address)
			continue
		}
		fmt.Fprintf(sb, "%s%s = %s\n", inner, key, binder.bind(attrVal))
	}
	return nil
}

func writeAnonymousNestedBlocks(
	sb *strings.Builder,
	inner string,
	nested []map[string]cty.Value,
	binder *workerObjectBinder,
) error {
	if len(nested) == 0 {
		return nil
	}
	for _, key := range sortedValueKeys(nested[0]) {
		switch key {
		case "gatekeepers":
			if err := writeObjectListBlocks(sb, inner, "gatekeeper", nested[0][key], binder); err != nil {
				return err
			}
		case "retry":
			if err := writeAnonymousBlock(sb, inner, "retry", nested[0][key], binder, nil); err != nil {
				return err
			}
		case "revise_triage":
			if err := writeAnonymousBlock(sb, inner, "revise_triage", nested[0][key], binder, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// workerObjectReferenceAddress extracts the block address carried by an evaluated worker
// reference (e.g. "worker.other" or "worker.matrix[linux]") so it can be re-rendered as the
// traversal the fallback decoder expects. A plain string is accepted verbatim.
func workerObjectReferenceAddress(val cty.Value) (string, bool) {
	unmarked, _ := val.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() {
		return "", false
	}
	if unmarked.Type().Equals(cty.String) {
		address := strings.TrimSpace(unmarked.AsString())
		return address, address != ""
	}
	if !unmarked.Type().IsObjectType() && !unmarked.Type().IsMapType() {
		return "", false
	}
	address, ok := knownStringAttr(unmarked, "address")
	if !ok {
		return "", false
	}
	return address, true
}

func namedObjectLabel(body cty.Value, blockType string, idx int) (string, error) {
	if !body.Type().HasAttribute("name") {
		return "", fail("%s element %d must declare a name", blockType, idx)
	}
	nameVal, _ := body.GetAttr("name").UnmarkDeep()
	if nameVal == cty.NilVal || nameVal.IsNull() || !nameVal.IsKnown() || nameVal.Type() != cty.String {
		return "", fail("%s element %d name must be a known string", blockType, idx)
	}
	label := strings.TrimSpace(nameVal.AsString())
	if label == "" {
		return "", fail("%s element %d name must not be empty", blockType, idx)
	}
	return label, nil
}

func sortedValueKeys(vals map[string]cty.Value) []string {
	keys := make([]string, 0, len(vals))
	for key := range vals {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// parseWorkerObjectSource parses synthesized worker source into a golden block, mirroring
// how the plan loader wraps real blocks (labels carry the empty module prefix).
func parseWorkerObjectSource(source, name, blockType string) (*golden.HclBlock, error) {
	if blockType == "" {
		blockType = "dynamic_worker"
	}
	filename := fmt.Sprintf("%s.%s.sofa.hcl", blockType, name)
	syntaxFile, diags := hclsyntax.ParseConfig([]byte(source), filename, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, fail("%s worker %q: %w", blockType, name, diags)
	}
	writeFile, diags := hclwrite.ParseConfig([]byte(source), filename, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, fail("%s worker %q: %w", blockType, name, diags)
	}
	syntaxBody, ok := syntaxFile.Body.(*hclsyntax.Body)
	if !ok || len(syntaxBody.Blocks) != 1 {
		return nil, fail("%s worker %q: could not synthesize the worker block", blockType, name)
	}
	writeBlocks := writeFile.Body().Blocks()
	if len(writeBlocks) != 1 {
		return nil, fail("%s worker %q: could not synthesize the worker block", blockType, name)
	}
	sb := syntaxBody.Blocks[0]
	cloned := &hclsyntax.Block{
		Type:            sb.Type,
		Labels:          append([]string{""}, sb.Labels...),
		Body:            sb.Body,
		TypeRange:       sb.TypeRange,
		LabelRanges:     sb.LabelRanges,
		OpenBraceRange:  sb.OpenBraceRange,
		CloseBraceRange: sb.CloseBraceRange,
	}
	return golden.NewHclBlock(cloned, writeBlocks[0], nil), nil
}
