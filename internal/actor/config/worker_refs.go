package config

import (
	"sort"
	"strings"

	"github.com/zclconf/go-cty/cty"
)

// QCResourceRefs lists the plan resources a QC gate of a worker configuration binds.
type QCResourceRefs struct {
	Harness       cty.Value
	ModelProvider cty.Value
	ToolIDs       []string
}

// WorkerResourceRefs is the domain-neutral projection of a worker configuration's plan resource
// references. sofa fills it from its HCL worker spec, so this package never has to depend on any
// workflow schema.
type WorkerResourceRefs struct {
	Sandbox        cty.Value
	Harness        cty.Value
	ModelProvider  cty.Value
	ToolIDs        []string
	MCPToolIDs     []string
	MCPResourceIDs []string
	QC             *QCResourceRefs
}

// WorkerConfigResourceAddresses lists every plan resource a materialized worker configuration
// binds: the sandbox, harness and model_provider it references, the tools and MCP servers it
// enables, and the same set again for its QC gate. These addresses own the credential references a
// dispatch needs, so a caller that recomputes credentials from an effective (possibly overridden)
// configuration can resolve them with ExtractNodeEnvRefs.
func WorkerConfigResourceAddresses(refs WorkerResourceRefs) []string {
	seen := make(map[string]struct{})
	addValue := func(value cty.Value) {
		if addr := CtyResourceAddress(value); addr != "" {
			seen[addr] = struct{}{}
		}
	}
	addList := func(values []string) {
		for _, value := range values {
			if addr := strings.TrimSpace(value); addr != "" {
				seen[addr] = struct{}{}
			}
		}
	}
	addValue(refs.Sandbox)
	addValue(refs.Harness)
	addValue(refs.ModelProvider)
	addList(refs.ToolIDs)
	addList(refs.MCPToolIDs)
	addList(refs.MCPResourceIDs)
	if refs.QC != nil {
		addValue(refs.QC.Harness)
		addValue(refs.QC.ModelProvider)
		addList(refs.QC.ToolIDs)
	}
	out := make([]string, 0, len(seen))
	for addr := range seen {
		out = append(out, addr)
	}
	sort.Strings(out)
	return out
}

// CtyResourceAddress reads the `address` attribute of a plan resource reference value.
func CtyResourceAddress(value cty.Value) string {
	if value == cty.NilVal {
		return ""
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() {
		return ""
	}
	if !unmarked.Type().IsObjectType() || !unmarked.Type().HasAttribute("address") {
		return ""
	}
	address := unmarked.GetAttr("address")
	if address.IsNull() || !address.IsKnown() || !address.Type().Equals(cty.String) {
		return ""
	}
	return strings.TrimSpace(address.AsString())
}
