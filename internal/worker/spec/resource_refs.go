package spec

import (
	nibconfig "github.com/lonegunmanb/sofa/internal/actor/config"
)

// ResourceRefs projects the worker configuration onto the domain-neutral description of the plan
// resources it binds, so credential resolution can run without this package's schema types.
func (c *Config) ResourceRefs() nibconfig.WorkerResourceRefs {
	if c == nil {
		return nibconfig.WorkerResourceRefs{}
	}
	refs := nibconfig.WorkerResourceRefs{
		Sandbox:        c.Sandbox,
		Harness:        c.Harness,
		ModelProvider:  c.ModelProvider,
		ToolIDs:        c.ToolIDs,
		MCPToolIDs:     c.MCPToolIDs,
		MCPResourceIDs: c.MCPResourceIDs,
	}
	if c.QC != nil {
		refs.QC = &nibconfig.QCResourceRefs{
			Harness:       c.QC.Harness,
			ModelProvider: c.QC.ModelProvider,
			ToolIDs:       c.QC.ToolIDs,
		}
	}
	return refs
}
