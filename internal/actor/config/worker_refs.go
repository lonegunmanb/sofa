package config

import (
	"sort"
	"strings"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

// WorkerConfigResourceAddresses lists every plan resource a materialized worker configuration
// binds: the sandbox, harness and model_provider it references, the tools and MCP servers it
// enables, and the same set again for its QC gate. These addresses own the credential references a
// dispatch needs, so a caller that recomputes credentials from an effective (possibly overridden)
// configuration can resolve them with ExtractNodeEnvRefs.
func WorkerConfigResourceAddresses(cfg *workerspec.Config) []string {
	if cfg == nil {
		return nil
	}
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
	addValue(cfg.Sandbox)
	addValue(cfg.Harness)
	addValue(cfg.ModelProvider)
	addList(cfg.ToolIDs)
	addList(cfg.MCPToolIDs)
	addList(cfg.MCPResourceIDs)
	if cfg.QC != nil {
		addValue(cfg.QC.Harness)
		addValue(cfg.QC.ModelProvider)
		addList(cfg.QC.ToolIDs)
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
