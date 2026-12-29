package planner

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/lonegunmanb/golden"
	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	arbitratorspec "github.com/lonegunmanb/sofa/internal/arbitrator/spec"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	mcpspec "github.com/lonegunmanb/sofa/internal/mcp/spec"
	mergespec "github.com/lonegunmanb/sofa/internal/merge/spec"
	modulespec "github.com/lonegunmanb/sofa/internal/module/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	providerspec "github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	sourcespec "github.com/lonegunmanb/sofa/internal/source"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	toolspec "github.com/lonegunmanb/sofa/internal/tool/spec"
	trapspec "github.com/lonegunmanb/sofa/internal/trap/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	nibbrand "github.com/lonegunmanb/sofa/nib/brand"
	"github.com/lonegunmanb/sofa/nib/harness"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// trapPlannedBlock is the only trait the planner needs from a planned trap
// block. It stays local so the frozen trap spec package does not depend on the
// planner's export contract.
type trapPlannedBlock interface {
	golden.Block
	TrapConfig() trapspec.TrapConfig
}

// arbitratorPlannedBlock is the only trait the planner needs from a planned arbitrator
// block, keeping the arbitrator spec package free of planner export concerns.
type arbitratorPlannedBlock interface {
	golden.Block
	ArbitratorConfig() arbitratorspec.ArbitratorConfig
}

// ExportOptions configures conversion of a planned *SofaConfig into an immutable *plan.Plan.
type ExportOptions struct {
	PluginLock        *harness.PluginLockFile
	RequirePluginLock bool
}

// ExportPlan converts a planned root SofaConfig (and recursively all child modules)
// into an immutable *plan.Plan preserving topology, sensitivity marks, unknowns,
// tool metadata, and plugin lockfile verification.
func (c *SofaConfig) ExportPlan(opts ExportOptions) (*plan.Plan, error) {
	if c == nil {
		return nil, fmt.Errorf("sofa config is nil")
	}
	return c.exportPlan(opts, nil)
}

func (c *SofaConfig) exportPlan(opts ExportOptions, deferredValidations map[string][]corespec.Condition) (*plan.Plan, error) {
	lockFile := exportLockFile(opts)
	vertices := c.GetVertices()
	exportedAddrs, nodeBlocks, tools, err := c.collectExportNodes(vertices, opts, lockFile)
	if err != nil {
		return nil, err
	}
	depsByAddr, err := c.exportDependencyMap(exportedAddrs)
	if err != nil {
		return nil, err
	}
	nodes, err := c.exportNodes(nodeBlocks, depsByAddr, opts, tools)
	if err != nil {
		return nil, err
	}
	outputs := c.exportOutputs()

	contextValues := make(map[string]cty.Value)
	if evalCtx := c.EvalContext(); evalCtx != nil {
		for _, key := range []string{"var", "local", "path"} {
			if val, ok := evalCtx.Variables[key]; ok && val != cty.NilVal {
				contextValues[key] = val
			}
		}
	}
	localExprs := make(map[string]string)
	for _, lb := range golden.Blocks[*golden.LocalBlock](c) {
		if attr, ok := lb.HclBlock().Attributes()["value"]; ok {
			localExprs[lb.Name()] = savedExpressionSource(attr)
		}
	}

	var rootLock *harness.PluginLockFile
	if !c.isChildModule && opts.PluginLock != nil {
		rootLock = opts.PluginLock
	}

	return plan.New(plan.Args{
		Directory:           c.directory,
		BundlePath:          c.bundlePath,
		Nodes:               nodes,
		Outputs:             outputs,
		Context:             contextValues,
		LocalExpressions:    localExprs,
		DeferredValidations: deferredValidations,
		Tools:               tools,
		PluginLock:          rootLock,
	})
}

func exportLockFile(opts ExportOptions) harness.PluginLockFile {
	if opts.PluginLock != nil {
		return *opts.PluginLock
	}
	return harness.PluginLockFile{FormatVersion: harness.LockFormatVersion}
}

func (c *SofaConfig) collectExportNodes(
	vertices map[string]any,
	opts ExportOptions,
	lockFile harness.PluginLockFile,
) (map[string]struct{}, []golden.Block, map[string]plan.ToolSpec, error) {
	exportedAddrs := make(map[string]struct{})
	nodeBlocks := make([]golden.Block, 0, len(vertices))
	tools := make(map[string]plan.ToolSpec)
	for _, addr := range slices.Sorted(maps.Keys(vertices)) {
		vertex := vertices[addr]
		switch b := vertex.(type) {
		case *sourcespec.SourceBlock,
			*sourcespec.PreserveBlock,
			*sandboxspec.SandboxBlock,
			*providerspec.ModelProviderBlock,
			*mcpspec.ServerBlock,
			*workerspec.WorkerBlock,
			*workerspec.DynamicWorkerBlock,
			*workerspec.SerializedWorkerBlock,
			*mergespec.MergeBlock,
			*modulespec.ModuleBlock:
			exportedAddrs[addr] = struct{}{}
			nodeBlocks = append(nodeBlocks, b.(golden.Block))
		case *harnessspec.HarnessBlock:
			if err := checkHarnessLock(opts, b, lockFile); err != nil {
				return nil, nil, nil, err
			}
			exportedAddrs[addr] = struct{}{}
			nodeBlocks = append(nodeBlocks, b)
		case *toolspec.GoToolBlock:
			exportedAddrs[addr] = struct{}{}
			nodeBlocks = append(nodeBlocks, b)
			ts, err := encodeGoToolSpec(b, c.directory)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("export %s: %w", addr, err)
			}
			tools[ts.ID] = ts
		case *toolspec.ExternalToolBlock:
			exportedAddrs[addr] = struct{}{}
			nodeBlocks = append(nodeBlocks, b)
			ts, err := encodeExternalToolSpec(b, c.directory)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("export %s: %w", addr, err)
			}
			tools[ts.ID] = ts
		case actionspec.PlannedBlock:
			exportedAddrs[addr] = struct{}{}
			nodeBlocks = append(nodeBlocks, b)
		case trapPlannedBlock:
			exportedAddrs[addr] = struct{}{}
			nodeBlocks = append(nodeBlocks, b)
		case arbitratorPlannedBlock:
			exportedAddrs[addr] = struct{}{}
			nodeBlocks = append(nodeBlocks, b)
		}
	}
	return exportedAddrs, nodeBlocks, tools, nil
}

func checkHarnessLock(opts ExportOptions, b *harnessspec.HarnessBlock, lockFile harness.PluginLockFile) error {
	if !opts.RequirePluginLock {
		return nil
	}
	return harness.CanSatisfyHarnessLock(b.HarnessConfig().Pure(), lockFile)
}

func (c *SofaConfig) exportDependencyMap(exportedAddrs map[string]struct{}) (map[string][]string, error) {
	depsByAddr := make(map[string][]string, len(exportedAddrs))
	for _, addr := range slices.Sorted(maps.Keys(exportedAddrs)) {
		ancestors, err := c.GetAncestors(addr)
		if err != nil {
			return nil, fmt.Errorf("read ancestors for %s: %w", addr, err)
		}
		deps := make([]string, 0)
		for anc := range ancestors {
			if anc == addr {
				continue
			}
			if _, ok := exportedAddrs[anc]; ok {
				deps = append(deps, anc)
			}
		}
		sort.Strings(deps)
		depsByAddr[addr] = deps
	}
	return depsByAddr, nil
}

func (c *SofaConfig) exportNodes(
	nodeBlocks []golden.Block,
	depsByAddr map[string][]string,
	opts ExportOptions,
	tools map[string]plan.ToolSpec,
) ([]plan.NodeSpec, error) {
	nodes := make([]plan.NodeSpec, 0, len(nodeBlocks))
	for _, block := range nodeBlocks {
		addr := block.Address()
		node, err := c.exportNode(block, depsByAddr[addr], opts, tools)
		if err != nil {
			return nil, fmt.Errorf("export node %s: %w", addr, err)
		}
		nodes = append(nodes, node)
	}
	depths := computeTopologicalDepths(nodes)
	sort.Slice(nodes, func(i, j int) bool {
		di, dj := depths[nodes[i].Address], depths[nodes[j].Address]
		if di != dj {
			return di < dj
		}
		return nodes[i].Address < nodes[j].Address
	})
	return nodes, nil
}

func (c *SofaConfig) exportOutputs() map[string]plan.OutputSpec {
	outputsList := c.Outputs()
	outputs := make(map[string]plan.OutputSpec, len(outputsList))
	outputBlocks := make(map[string]*golden.OutputBlock)
	for _, ob := range golden.Blocks[*golden.OutputBlock](c) {
		outputBlocks[ob.Name()] = ob
	}
	for _, out := range outputsList {
		var sourceURLs []string
		if ob := outputBlocks[out.Name]; ob != nil {
			if valAttr, ok := ob.HclBlock().Attributes()["value"]; ok {
				sourceURLs = c.resolveExpressionSourceURLs(valAttr.Expr, nil)
			}
		}
		outputs[out.Name] = plan.OutputSpec{
			Value:       out.Value,
			Description: out.Description,
			Sensitive:   out.Sensitive,
			Expression:  out.Expression,
			SourceURLs:  sourceURLs,
		}
	}
	return outputs
}

func (c *SofaConfig) exportNode(
	block golden.Block,
	deps []string,
	opts ExportOptions,
	tools map[string]plan.ToolSpec,
) (plan.NodeSpec, error) {
	addr := block.Address()
	canonical := c.CanonicalAddress(addr)
	origin := blockOrigin(block.HclBlock(), c.directory)

	switch b := block.(type) {
	case *sourcespec.SourceBlock:
		return newPlanNode(addr, canonical, "source", deps, encodeSourceConfig(b.SourceConfig()), origin), nil
	case *sourcespec.PreserveBlock:
		return newPlanNode(addr, canonical, "preserve", deps, encodePreserveConfig(b.PreserveConfig()), origin), nil
	case *sandboxspec.SandboxBlock:
		return newPlanNode(addr, canonical, "sandbox", deps, encodeSandboxConfig(b.SandboxConfig()), origin), nil
	case *harnessspec.HarnessBlock:
		return newPlanNode(addr, canonical, "harness", deps, encodeHarnessConfig(b), origin), nil
	case *providerspec.ModelProviderBlock:
		return newPlanNode(addr, canonical, "model_provider", deps, encodeModelProviderConfig(b), origin), nil
	case *mcpspec.ServerBlock:
		return newPlanNode(addr, canonical, "mcp_server", deps, encodeMCPServerConfig(b), origin), nil
	case *toolspec.GoToolBlock:
		return newPlanNode(addr, canonical, "go_tool", deps, encodeGoToolConfig(b.GoToolConfig()), origin), nil
	case *toolspec.ExternalToolBlock:
		return newPlanNode(addr, canonical, "external_tool", deps, encodeExternalToolConfig(b.ExternalToolConfig()), origin), nil
	case *workerspec.WorkerBlock:
		return newPlanNode(addr, canonical, "worker", deps, encodeWorkerConfig(b.WorkerConfig(), blockEachValue(b)), origin), nil
	case *workerspec.DynamicWorkerBlock:
		return newPlanNode(addr, canonical, "dynamic_worker", deps, encodeDynamicWorkerConfig(b.DynamicWorkerConfig()), origin), nil
	case *workerspec.SerializedWorkerBlock:
		return newPlanNode(addr, canonical, "serialized_worker", deps, encodeSerializedWorkerConfig(b.SerializedWorkerConfig()), origin), nil
	case *mergespec.MergeBlock:
		return newPlanNode(addr, canonical, "merge", deps, encodeMergeConfig(b.MergeConfig(), blockEachValue(b)), origin), nil
	case *modulespec.ModuleBlock:
		return c.exportModuleNode(b, addr, canonical, deps, opts, tools, origin)
	case actionspec.PlannedBlock:
		return newPlanNode(addr, canonical, "action", deps, encodeActionConfig(b.ActionConfig(), blockEachValue(b)), origin), nil
	case trapPlannedBlock:
		return newPlanNode(addr, canonical, "trap", deps, encodeTrapConfig(b.TrapConfig(), blockEachValue(b)), origin), nil
	case arbitratorPlannedBlock:
		return newPlanNode(addr, canonical, "arbitrator", deps, encodeArbitratorConfig(b.ArbitratorConfig(), blockEachValue(b)), origin), nil
	default:
		return plan.NodeSpec{}, fmt.Errorf("unsupported block type %T", block)
	}
}

func newPlanNode(addr, canonical, kind string, deps []string, config cty.Value, origin plan.Origin) plan.NodeSpec {
	return plan.NodeSpec{
		Address:          addr,
		CanonicalAddress: canonical,
		Kind:             kind,
		Dependencies:     deps,
		Config:           config,
		Origin:           origin,
	}
}

func (c *SofaConfig) exportModuleNode(
	b *modulespec.ModuleBlock,
	addr, canonical string,
	deps []string,
	opts ExportOptions,
	tools map[string]plan.ToolSpec,
	origin plan.Origin,
) (plan.NodeSpec, error) {
	mp := b.PlannedModule()
	childCfg, ok := mp.ChildConfig.(*SofaConfig)
	if !ok || childCfg == nil {
		return plan.NodeSpec{}, fmt.Errorf("module %s has no planned SofaConfig", addr)
	}
	childPlan, err := childCfg.exportPlan(opts, mp.DeferredValidations)
	if err != nil {
		return plan.NodeSpec{}, err
	}
	for id, ts := range childPlan.Tools() {
		tools[id] = ts
	}
	return plan.NodeSpec{
		Address:          addr,
		CanonicalAddress: canonical,
		Kind:             "module",
		Dependencies:     deps,
		Config:           encodeModuleNodeConfig(mp, blockEachValue(b)),
		Module: &plan.ModuleSpec{
			Plan:                childPlan,
			Source:              mp.Source,
			CanonicalAddress:    mp.CanonicalAddress,
			BundlePath:          mp.BundlePath,
			Parallelism:         mp.Parallelism,
			Timeout:             mp.Timeout,
			TimeoutRaw:          mp.TimeoutRaw,
			Inputs:              maps.Clone(mp.Inputs),
			InputExprs:          maps.Clone(mp.InputExprs),
			DeferredValidations: mp.DeferredValidations,
		},
		Origin: origin,
	}, nil
}

func computeTopologicalDepths(nodes []plan.NodeSpec) map[string]int {
	deps := make(map[string][]string, len(nodes))
	for _, n := range nodes {
		deps[n.Address] = n.Dependencies
	}
	depths := make(map[string]int, len(nodes))
	var visit func(string) int
	visit = func(addr string) int {
		if d, ok := depths[addr]; ok {
			return d
		}
		maxDep := -1
		for _, dep := range deps[addr] {
			if d := visit(dep); d > maxDep {
				maxDep = d
			}
		}
		d := maxDep + 1
		depths[addr] = d
		return d
	}
	for _, n := range nodes {
		visit(n.Address)
	}
	return depths
}

func encodeGoToolSpec(b *toolspec.GoToolBlock, moduleDir string) (plan.ToolSpec, error) {
	cfg := b.GoToolConfig()
	schemaMap, err := cfg.InputConstraint.JSONSchema()
	if err != nil {
		return plan.ToolSpec{}, err
	}
	schemaBytes, err := json.Marshal(schemaMap)
	if err != nil {
		return plan.ToolSpec{}, err
	}
	inputType, err := ctyjson.MarshalType(cfg.InputConstraint.Type())
	if err != nil {
		return plan.ToolSpec{}, err
	}
	outputType, err := ctyjson.MarshalType(cfg.OutputConstraint.Type())
	if err != nil {
		return plan.ToolSpec{}, err
	}
	return plan.ToolSpec{
		ID:               cfg.ID,
		Name:             cfg.Name,
		Address:          cfg.Address,
		CanonicalAddress: cfg.CanonicalAddress,
		Kind:             "go",
		Description:      cfg.Description,
		Source:           cfg.Source,
		Dependencies:     slices.Clone(cfg.Dependencies),
		InputSchema:      schemaBytes,
		InputType:        inputType,
		OutputType:       outputType,
		QuotePaths:       cfg.QuotePaths,
		Postconditions:   slices.Clone(cfg.Postconditions),
		Origin:           blockOrigin(b.HclBlock(), moduleDir),
	}, nil
}

func encodeExternalToolSpec(b *toolspec.ExternalToolBlock, moduleDir string) (plan.ToolSpec, error) {
	cfg := b.ExternalToolConfig()
	schemaMap, err := cfg.InputConstraint.JSONSchema()
	if err != nil {
		return plan.ToolSpec{}, err
	}
	schemaBytes, err := json.Marshal(schemaMap)
	if err != nil {
		return plan.ToolSpec{}, err
	}
	inputType, err := ctyjson.MarshalType(cfg.InputConstraint.Type())
	if err != nil {
		return plan.ToolSpec{}, err
	}
	outputType, err := ctyjson.MarshalType(cfg.OutputConstraint.Type())
	if err != nil {
		return plan.ToolSpec{}, err
	}
	return plan.ToolSpec{
		ID:               cfg.ID,
		Name:             cfg.Name,
		Address:          cfg.Address,
		CanonicalAddress: cfg.CanonicalAddress,
		Kind:             "external",
		Description:      cfg.Description,
		Program:          slices.Clone(cfg.Program),
		WorkingDir:       cfg.WorkingDir,
		InputSchema:      schemaBytes,
		InputType:        inputType,
		OutputType:       outputType,
		Postconditions:   slices.Clone(cfg.Postconditions),
		Origin:           blockOrigin(b.HclBlock(), moduleDir),
	}, nil
}

func encodeSourceConfig(cfg sourcespec.SourceConfig) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"url":         cty.StringVal(cfg.URL),
		"branch":      cty.StringVal(cfg.Branch),
		"token_ref":   optionalStringPtrVal(cfg.TokenRef),
		"ssh_key_ref": optionalStringPtrVal(cfg.SSHKeyRef),
	})
}

func encodePreserveConfig(cfg sourcespec.PreserveConfig) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"url":         cty.StringVal(cfg.URL),
		"branch":      cfg.Branch.Value,
		"branch_expr": cty.StringVal(cfg.BranchExpr),
	})
}

func encodeSandboxConfig(cfg sandboxspec.SandboxConfig) cty.Value {
	mounts := make([]cty.Value, len(cfg.Mounts))
	for i, m := range cfg.Mounts {
		mounts[i] = cty.ObjectVal(map[string]cty.Value{
			"source":    cty.StringVal(m.Source),
			"target":    cty.StringVal(m.Target),
			"read_only": cty.BoolVal(m.ReadOnly),
		})
	}
	mountsVal := cty.ListValEmpty(cty.Object(map[string]cty.Type{
		"source": cty.String, "target": cty.String, "read_only": cty.Bool,
	}))
	if len(mounts) > 0 {
		mountsVal = cty.ListVal(mounts)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"runtime":           cty.StringVal(cfg.Runtime),
		"image":             cty.StringVal(cfg.Image),
		"network":           cty.StringVal(cfg.Network),
		"driver":            cty.StringVal(cfg.Driver),
		"mounts":            mountsVal,
		"resources":         encodeResourcesSpec(cfg.Resources),
		"constraints":       encodeConstraintSpecs(cfg.Constraints),
		"affinities":        encodeAffinitySpecs(cfg.Affinities),
		"container_nesting": encodeContainerNesting(cfg.ContainerNesting),
	})
}

// constraintPlanType, affinityPlanType, devicePlanType and sandboxResourcesType
// mirror the sandbox scheduling HCL surface inside the .sofaplan payload. The
// nested engine resources stay limited to cpus/memory via nestedResourcesType,
// because container_nesting never declares devices.
var (
	constraintPlanType = cty.Object(map[string]cty.Type{
		"attribute": cty.String,
		"operator":  cty.String,
		"value":     cty.String,
	})
	affinityPlanType = cty.Object(map[string]cty.Type{
		"attribute": cty.String,
		"operator":  cty.String,
		"value":     cty.String,
		"weight":    cty.Number,
	})
	devicePlanType = cty.Object(map[string]cty.Type{
		"name":        cty.String,
		"count":       cty.Number,
		"constraints": cty.List(constraintPlanType),
		"affinities":  cty.List(affinityPlanType),
	})
	sandboxResourcesType = cty.Object(map[string]cty.Type{
		"cpus":    cty.String,
		"memory":  cty.String,
		"devices": cty.List(devicePlanType),
	})
	nestedResourcesType = cty.Object(map[string]cty.Type{
		"cpus":   cty.String,
		"memory": cty.String,
	})
	containerNestingPlanType = cty.Object(map[string]cty.Type{
		"runtime":         cty.String,
		"image":           cty.String,
		"privileged":      cty.Bool,
		"startup_timeout": cty.String,
		"registry_mirror": cty.String,
		"env":             cty.Map(cty.String),
		"env_refs":        cty.Map(cty.String),
		"resources":       nestedResourcesType,
	})
)

func encodeConstraintSpecs(specs []sandboxspec.ConstraintSpec) cty.Value {
	if len(specs) == 0 {
		return cty.ListValEmpty(constraintPlanType)
	}
	values := make([]cty.Value, len(specs))
	for i, spec := range specs {
		values[i] = cty.ObjectVal(map[string]cty.Value{
			"attribute": cty.StringVal(spec.Attribute),
			"operator":  cty.StringVal(spec.Operator),
			"value":     cty.StringVal(spec.Value),
		})
	}
	return cty.ListVal(values)
}

func encodeAffinitySpecs(specs []sandboxspec.AffinitySpec) cty.Value {
	if len(specs) == 0 {
		return cty.ListValEmpty(affinityPlanType)
	}
	values := make([]cty.Value, len(specs))
	for i, spec := range specs {
		values[i] = cty.ObjectVal(map[string]cty.Value{
			"attribute": cty.StringVal(spec.Attribute),
			"operator":  cty.StringVal(spec.Operator),
			"value":     cty.StringVal(spec.Value),
			"weight":    cty.NumberIntVal(int64(spec.Weight)),
		})
	}
	return cty.ListVal(values)
}

func encodeDeviceSpecs(specs []sandboxspec.DeviceSpec) cty.Value {
	if len(specs) == 0 {
		return cty.ListValEmpty(devicePlanType)
	}
	values := make([]cty.Value, len(specs))
	for i, spec := range specs {
		values[i] = cty.ObjectVal(map[string]cty.Value{
			"name":        cty.StringVal(spec.Name),
			"count":       cty.NumberIntVal(int64(spec.Count)),
			"constraints": encodeConstraintSpecs(spec.Constraints),
			"affinities":  encodeAffinitySpecs(spec.Affinities),
		})
	}
	return cty.ListVal(values)
}

// encodeResourcesSpec renders an optional resource block as a cty object or a
// typed null so the plan schema stays stable whether resources are declared.
func encodeResourcesSpec(resources *sandboxspec.ResourcesSpec) cty.Value {
	if resources == nil {
		return cty.NullVal(sandboxResourcesType)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"cpus":    cty.StringVal(resources.CPUs),
		"memory":  cty.StringVal(resources.Memory),
		"devices": encodeDeviceSpecs(resources.Devices),
	})
}

// encodeContainerNesting serialises the resolved nested-engine contract into the
// .sofaplan node config; a nil contract becomes a typed null.
func encodeContainerNesting(nesting *sandboxspec.ContainerNestingSpec) cty.Value {
	if nesting == nil {
		return cty.NullVal(containerNestingPlanType)
	}
	resourcesVal := cty.NullVal(nestedResourcesType)
	if nesting.Resources != nil {
		resourcesVal = cty.ObjectVal(map[string]cty.Value{
			"cpus":   cty.StringVal(nesting.Resources.CPUs),
			"memory": cty.StringVal(nesting.Resources.Memory),
		})
	}
	return cty.ObjectVal(map[string]cty.Value{
		"runtime":         cty.StringVal(nesting.Runtime),
		"image":           cty.StringVal(nesting.Image),
		"privileged":      cty.BoolVal(nesting.Privileged),
		"startup_timeout": cty.StringVal(nesting.StartupTimeout),
		"registry_mirror": cty.StringVal(nesting.RegistryMirror),
		"env":             stringMapVal(nesting.Env),
		"env_refs":        stringMapVal(nesting.EnvRefs),
		"resources":       resourcesVal,
	})
}

func encodeHarnessConfig(b *harnessspec.HarnessBlock) cty.Value {
	cfg := b.HarnessConfig()
	optionsVal := cfg.Options
	if optionsVal == cty.NilVal {
		optionsVal = cty.NullVal(cty.EmptyObject)
	}
	val := b.Value()
	sourceVal := cty.NullVal(cty.String)
	versionVal := cty.NullVal(cty.String)
	if val != cty.NilVal && val.IsKnown() && !val.IsNull() && val.Type().IsObjectType() {
		if val.Type().HasAttribute("source") {
			sourceVal = val.GetAttr("source")
		}
		if val.Type().HasAttribute("version") {
			versionVal = val.GetAttr("version")
		}
	}
	return cty.ObjectVal(map[string]cty.Value{
		"name":         cty.StringVal(cfg.Name),
		"source":       sourceVal,
		"source_host":  cty.StringVal(cfg.SourceHost),
		"source_owner": cty.StringVal(cfg.SourceOwner),
		"source_repo":  cty.StringVal(cfg.SourceRepo),
		"version":      versionVal,
		"signature":    cty.StringVal(string(cfg.Signature)),
		"signing_key":  b.SigningKeyValue(),
		"env_refs":     stringMapVal(cfg.EnvRefs),
		"options":      optionsVal,
	})
}

func encodeModelProviderConfig(b *providerspec.ModelProviderBlock) cty.Value {
	cfg := b.ProviderConfig()
	headers := cfg.Headers
	if headers == cty.NilVal {
		headers = cty.NullVal(cty.Map(cty.String))
	}
	apiKey := b.APIKeyValue()
	if apiKey == cty.NilVal {
		apiKey = cty.NullVal(cty.String)
	}
	bearer := b.BearerTokenValue()
	if bearer == cty.NilVal {
		bearer = cty.NullVal(cty.String)
	}
	var wireAPI *string
	if cfg.WireAPI != nil {
		s := string(*cfg.WireAPI)
		wireAPI = &s
	}
	var transport *string
	if cfg.Transport != nil {
		s := string(*cfg.Transport)
		transport = &s
	}
	return cty.ObjectVal(map[string]cty.Value{
		"type":             cty.StringVal(string(cfg.Type)),
		"endpoint":         cty.StringVal(cfg.Endpoint),
		"wire_api":         optionalStringPtrVal(wireAPI),
		"transport":        optionalStringPtrVal(transport),
		"headers":          headers,
		"api_key":          apiKey,
		"api_key_ref":      optionalStringPtrVal(cfg.APIKeyRef),
		"bearer_token":     bearer,
		"bearer_token_ref": optionalStringPtrVal(cfg.BearerTokenRef),
		"retry":            encodeRetryOverride(cfg.Retry),
	})
}

func encodeMCPServerConfig(b *mcpspec.ServerBlock) cty.Value {
	cfg := b.ServerConfig()
	httpType := cty.Object(map[string]cty.Type{
		"url":              cty.String,
		"headers":          cty.Map(cty.String),
		"bearer_token":     cty.String,
		"bearer_token_ref": cty.String,
	})
	stdioType := cty.Object(map[string]cty.Type{
		"command":           cty.String,
		"args":              cty.List(cty.String),
		"env":               cty.Map(cty.String),
		"env_refs":          cty.Map(cty.String),
		"working_directory": cty.String,
	})
	httpVal := cty.NullVal(httpType)
	if cfg.HTTP != nil {
		bearer := cty.NullVal(cty.String)
		if cfg.HTTP.BearerToken != nil {
			bearer = corespec.MarkSensitive(cty.StringVal(*cfg.HTTP.BearerToken))
		}
		httpVal = cty.ObjectVal(map[string]cty.Value{
			"url":              cty.StringVal(cfg.HTTP.URL),
			"headers":          b.HTTPHeadersValue(),
			"bearer_token":     bearer,
			"bearer_token_ref": optionalStringPtrVal(cfg.HTTP.BearerTokenRef),
		})
	}
	stdioVal := cty.NullVal(stdioType)
	if cfg.Stdio != nil {
		stdioVal = cty.ObjectVal(map[string]cty.Value{
			"command":           cty.StringVal(cfg.Stdio.Command),
			"args":              stringListVal(cfg.Stdio.Args),
			"env":               b.StdioEnvValue(),
			"env_refs":          stringMapVal(cfg.Stdio.EnvRefs),
			"working_directory": cty.StringVal(cfg.Stdio.WorkingDirectory),
		})
	}
	return cty.ObjectVal(map[string]cty.Value{
		"name":                cty.StringVal(cfg.Name),
		"runtime_name":        cty.StringVal(cfg.RuntimeName),
		"transport":           cty.StringVal(string(cfg.Transport)),
		"tools":               stringListVal(cfg.Tools),
		"resources":           stringListVal(cfg.Resources),
		"timeout_nanoseconds": cty.NumberIntVal(int64(cfg.Timeout)),
		"http":                httpVal,
		"stdio":               stdioVal,
	})
}

func encodeGoToolConfig(cfg toolspec.GoToolConfig) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"id":                cty.StringVal(cfg.ID),
		"name":              cty.StringVal(cfg.Name),
		"address":           cty.StringVal(cfg.Address),
		"canonical_address": cty.StringVal(cfg.CanonicalAddress),
		"description":       cty.StringVal(cfg.Description),
		"source":            cty.StringVal(cfg.Source),
		"dependencies":      stringListVal(cfg.Dependencies),
		"postconditions":    encodeConditions(cfg.Postconditions),
	})
}

func encodeExternalToolConfig(cfg toolspec.ExternalToolConfig) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"id":                cty.StringVal(cfg.ID),
		"name":              cty.StringVal(cfg.Name),
		"address":           cty.StringVal(cfg.Address),
		"canonical_address": cty.StringVal(cfg.CanonicalAddress),
		"description":       cty.StringVal(cfg.Description),
		"program":           stringListVal(cfg.Program),
		"working_dir":       cty.StringVal(cfg.WorkingDir),
		"postconditions":    encodeConditions(cfg.Postconditions),
	})
}

func blockEachValue(block golden.Block) cty.Value {
	if block == nil {
		return cty.NullVal(cty.EmptyObject)
	}
	for ctx := block.EvalContext(); ctx != nil; ctx = ctx.Parent() {
		if ctx.Variables != nil {
			if eachVal, ok := ctx.Variables["each"]; ok && eachVal != cty.NilVal {
				return eachVal
			}
		}
	}
	return cty.NullVal(cty.EmptyObject)
}

func encodeWorkerConfig(cfg workerspec.Config, eachVal cty.Value) cty.Value {
	eachVal = defaultCtyValue(eachVal, cty.NullVal(cty.EmptyObject))
	promptVal := defaultCtyValue(cfg.Prompt, cty.NullVal(cty.String))
	sandboxVal := defaultCtyValue(cfg.Sandbox, cty.NullVal(cty.EmptyObject))
	harnessVal := defaultCtyValue(cfg.Harness, cty.NullVal(cty.EmptyObject))
	providerVal := defaultCtyValue(cfg.ModelProvider, cty.NullVal(cty.EmptyObject))
	afterVal := defaultCtyValue(cfg.After, cty.EmptyTupleVal)

	return cty.ObjectVal(map[string]cty.Value{
		"upstream":                        ctyUpstreamVal(cfg.Upstream),
		"upstream_expr":                   cty.StringVal(cfg.UpstreamExpr),
		"upstream_url":                    cty.StringVal(cfg.UpstreamURL),
		"upstream_ref":                    cty.StringVal(cfg.UpstreamRef),
		"upstream_commit_sha":             cty.StringVal(cfg.UpstreamSHA),
		"source_url":                      cty.StringVal(cfg.SourceURL),
		"sandbox":                         sandboxVal,
		"harness":                         harnessVal,
		"model_provider":                  providerVal,
		"model":                           cty.StringVal(cfg.Model),
		"profile":                         cty.StringVal(cfg.Profile),
		"reasoning_effort":                cty.StringVal(cfg.ReasoningEffort),
		"system_prompt":                   cfg.SystemPrompt,
		"prompt":                          promptVal,
		"writable_paths":                  optionalStringListVal(cfg.WritablePaths),
		"tolerations":                     stringListVal(cfg.Tolerations),
		"checkpoint_every_rounds":         cty.NumberIntVal(int64(cfg.CheckpointRounds)),
		"checkpoint_every_tool_calls":     cty.NumberIntVal(int64(cfg.CheckpointToolCalls)),
		"context_window":                  cty.NumberIntVal(cfg.ContextWindow),
		"auto_compact_token_limit":        cty.NumberIntVal(cfg.AutoCompactTokenLimit),
		"read_only_call_cap":              cty.NumberIntVal(int64(cfg.ReadOnlyCallCap)),
		"checkpoint_interval_nanoseconds": cty.NumberIntVal(int64(cfg.CheckpointInterval)),
		"permission":                      cty.StringVal(cfg.Permission),
		"max_protocol_attempts":           cty.NumberIntVal(int64(cfg.MaxProtocolAttempts)),
		"timeout_nanoseconds":             optionalDurationPtrVal(cfg.Timeout),
		"timeout_raw":                     cty.StringVal(cfg.TimeoutRaw),
		"retry":                           encodeRetryOverride(cfg.Retry),
		"tool_ids":                        stringListVal(cfg.ToolIDs),
		"mcp_tool_ids":                    stringListVal(cfg.MCPToolIDs),
		"mcp_resource_ids":                stringListVal(cfg.MCPResourceIDs),
		"terminate_tool_id":               cty.StringVal(cfg.TerminateToolID),
		"tool_call_quota":                 intMapVal(cfg.ToolCallQuota),
		"allowed_tools":                   optionalStringListVal(cfg.AllowedTools),
		"disallowed_tools":                optionalStringListVal(cfg.DisallowedTools),
		"skill_directories":               stringListVal(cfg.SkillDirectories),
		"skills":                          stringListVal(cfg.Skills),
		"disabled_skills":                 stringListVal(cfg.DisabledSkills),
		"tool_uses":                       encodeWorkerToolUses(cfg.ToolUses),
		"artifacts":                       encodeWorkerArtifacts(cfg.Artifacts),
		"imports":                         encodeWorkerImports(cfg.Imports),
		"qc":                              encodeWorkerQC(cfg.QC),
		"fallbacks":                       encodeWorkerFallbacks(cfg.Fallbacks),
		"deferred_expression":             cty.StringVal(cfg.DeferredExpression),
		"after":                           afterVal,
		"each":                            eachVal,
	})
}

func defaultCtyValue(value, fallback cty.Value) cty.Value {
	if value == cty.NilVal {
		return fallback
	}
	return value
}

func encodeWorkerToolUses(uses []workerspec.ToolUse) cty.Value {
	toolUses := make([]cty.Value, len(uses))
	for i, tu := range uses {
		input := defaultCtyValue(tu.Input, cty.EmptyObjectVal)
		toolUses[i] = cty.ObjectVal(map[string]cty.Value{
			"name":      cty.StringVal(tu.Name),
			"tool_id":   cty.StringVal(tu.ToolID),
			"terminate": cty.BoolVal(tu.Terminate),
			"input":     input,
		})
	}
	if len(toolUses) == 0 {
		return cty.EmptyTupleVal
	}
	return cty.TupleVal(toolUses)
}

func encodeWorkerArtifacts(specs map[string]workerspec.Artifact) cty.Value {
	artifacts := make(map[string]cty.Value, len(specs))
	for name, art := range specs {
		artifacts[name] = cty.ObjectVal(map[string]cty.Value{
			"name":           cty.StringVal(art.Name),
			"type":           cty.StringVal(art.Type),
			"path":           cty.StringVal(art.Path),
			"container_path": cty.StringVal(art.ContainerPathFor(nibbrand.DefaultSofa())),
			"description":    cty.StringVal(art.Description),
			"required":       cty.BoolVal(art.Required),
			"non_empty":      cty.BoolVal(art.NonEmpty),
		})
	}
	if len(artifacts) == 0 {
		return cty.EmptyObjectVal
	}
	return cty.ObjectVal(artifacts)
}

func encodeWorkerImports(specs map[string]workerspec.ImportArtifact) cty.Value {
	imports := make(map[string]cty.Value, len(specs))
	for name, imp := range specs {
		srcs := defaultCtyValue(imp.Sources, cty.EmptyTupleVal)
		imports[name] = cty.ObjectVal(map[string]cty.Value{
			"name":           cty.StringVal(imp.Name),
			"desc":           cty.StringVal(imp.Desc),
			"path":           cty.StringVal(workerspec.EffectiveImportRelPath(imp)),
			"container_path": cty.StringVal(imp.ContainerPath()),
			"sources":        srcs,
		})
	}
	if len(imports) == 0 {
		return cty.EmptyObjectVal
	}
	return cty.ObjectVal(imports)
}

func encodeWorkerQC(qc *workerspec.QCConfig) cty.Value {
	if qc == nil {
		return cty.NullVal(cty.EmptyObject)
	}
	criteria := defaultCtyValue(qc.Criteria, cty.MapValEmpty(cty.String))
	qcH := defaultCtyValue(qc.Harness, cty.NullVal(cty.EmptyObject))
	qcMP := defaultCtyValue(qc.ModelProvider, cty.NullVal(cty.EmptyObject))
	return cty.ObjectVal(map[string]cty.Value{
		"criteria":                      criteria,
		"harness":                       qcH,
		"model_provider":                qcMP,
		"model_provider_set":            cty.BoolVal(qc.ModelProviderSet),
		"model":                         cty.StringVal(qc.Model),
		"profile":                       cty.StringVal(qc.Profile),
		"reasoning_effort":              cty.StringVal(qc.ReasoningEffort),
		"permission":                    cty.StringVal(qc.Permission),
		"context_window":                cty.NumberIntVal(qc.ContextWindow),
		"context_window_set":            cty.BoolVal(qc.ContextWindowSet),
		"auto_compact_token_limit":      cty.NumberIntVal(qc.AutoCompactTokenLimit),
		"auto_compact_token_limit_set":  cty.BoolVal(qc.AutoCompactTokenLimitSet),
		"max_qc_rounds":                 cty.NumberIntVal(int64(qc.MaxQCRounds)),
		"max_qc_negotiation_rounds":     cty.NumberIntVal(int64(qc.MaxQCNegotiationRounds)),
		"max_gatekeeper_reworks":        cty.NumberIntVal(int64(qc.MaxGatekeeperReworks)),
		"max_gatekeeper_reworks_set":    cty.BoolVal(qc.MaxGatekeeperReworksSet),
		"max_qc_negotiation_rounds_set": cty.BoolVal(qc.MaxQCNegotiationRoundsSet),
		"arbitrator":                    encodeQCArbitratorRef(qc),
		"arbitrator_config":             encodeQCArbitratorConfig(qc),
		"revise_triage":                 encodeQCReviseTriage(qc.ReviseTriage),
		"gatekeepers":                   encodeGatekeepers(qc.Gatekeepers),
		"tool_ids":                      stringListVal(qc.ToolIDs),
		"tool_call_quota":               intMapVal(qc.ToolCallQuota),
		"allowed_tools":                 optionalStringListVal(qc.AllowedTools),
		"disallowed_tools":              optionalStringListVal(qc.DisallowedTools),
		"skill_directories":             stringListVal(qc.SkillDirectories),
		"skills":                        stringListVal(qc.Skills),
		"disabled_skills":               stringListVal(qc.DisabledSkills),
		"retry":                         encodeRetryOverride(qc.Retry),
	})
}

func encodeQCReviseTriage(rt *workerspec.QCReviseTriageSpec) cty.Value {
	if rt == nil {
		return cty.NullVal(cty.EmptyObject)
	}
	timeout := strings.TrimSpace(rt.Timeout)
	if timeout == "" {
		timeout = "60s"
	}
	maxTokens := rt.MaxOutputTokens
	if maxTokens == 0 {
		maxTokens = workerspec.DefaultReviseTriageMaxOutputTokens
	}
	guidance := cty.StringVal(rt.Guidance)
	if rt.GuidanceSensitive {
		guidance = corespec.MarkSensitive(guidance)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"model_provider":                  defaultCtyValue(rt.ModelProvider, cty.NullVal(cty.EmptyObject)),
		"model_provider_set":              cty.BoolVal(rt.ModelProviderSet),
		"model":                           cty.StringVal(rt.Model),
		"reasoning_effort":                cty.StringVal(rt.ReasoningEffort),
		"timeout":                         cty.StringVal(timeout),
		"max_output_tokens":               cty.NumberIntVal(int64(maxTokens)),
		"max_consecutive_pedantic_rounds": cty.NumberIntVal(int64(rt.EffectiveMaxConsecutivePedanticRounds())),
		"guidance":                        guidance,
	})
}

func encodeWorkerFallbacks(specs []workerspec.FallbackConfig) cty.Value {
	fallbacks := make([]cty.Value, len(specs))
	for i, fb := range specs {
		fallbacks[i] = cty.ObjectVal(map[string]cty.Value{
			"name":        cty.StringVal(fb.Name),
			"on":          stringListVal(fb.On),
			"target":      cty.StringVal(fb.Target),
			"max_reworks": cty.NumberIntVal(int64(fb.MaxReworks)),
			"artifacts":   stringListVal(fb.Artifacts),
		})
	}
	if len(fallbacks) == 0 {
		return cty.ListValEmpty(cty.Object(map[string]cty.Type{
			"name": cty.String, "on": cty.List(cty.String), "target": cty.String,
			"max_reworks": cty.Number, "artifacts": cty.List(cty.String),
		}))
	}
	return cty.ListVal(fallbacks)
}

func encodeDynamicWorkerConfig(cfg workerspec.DynamicConfig) cty.Value {
	workersVal := cfg.Workers
	if workersVal == cty.NilVal {
		workersVal = cty.DynamicVal
	}
	return cty.ObjectVal(map[string]cty.Value{
		"name":         cty.StringVal(cfg.Name),
		"parallelism":  optionalIntPtrVal(cfg.Parallelism),
		"workers":      workersVal,
		"workers_expr": cty.StringVal(cfg.WorkersExpr),
	})
}

func encodeSerializedWorkerConfig(cfg workerspec.SerializedConfig) cty.Value {
	workersVal := cfg.Workers
	if workersVal == cty.NilVal {
		workersVal = cty.DynamicVal
	}
	return cty.ObjectVal(map[string]cty.Value{
		"name":          cty.StringVal(cfg.Name),
		"upstream":      ctyUpstreamVal(cfg.Upstream),
		"upstream_expr": cty.StringVal(cfg.UpstreamExpr),
		"workers":       workersVal,
		"workers_expr":  cty.StringVal(cfg.WorkersExpr),
	})
}

func ctyUpstreamVal(upstream cty.Value) cty.Value {
	if upstream == cty.NilVal {
		return cty.NullVal(cty.DynamicPseudoType)
	}
	return upstream
}

func encodeActionConfig(cfg actionspec.ActionConfig, eachVal cty.Value) cty.Value {
	if eachVal == cty.NilVal {
		eachVal = cty.NullVal(cty.EmptyObject)
	}
	sandboxVal := cfg.Sandbox
	if sandboxVal == cty.NilVal {
		sandboxVal = cty.NullVal(cty.EmptyObject)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"type":                cty.StringVal(cfg.Type),
		"name":                cty.StringVal(cfg.Name),
		"timeout_nanoseconds": optionalDurationPtrVal(cfg.Timeout),
		"timeout_raw":         cty.StringVal(cfg.TimeoutRaw),
		"env_refs":            stringMapVal(cfg.EnvRefs),
		"tool_id":             cty.StringVal(cfg.ToolID),
		"sandbox":             sandboxVal,
		"has_retry":           cty.BoolVal(cfg.HasRetry),
		"retry":               encodeRetryOverride(cfg.Retry),
		"has_config":          cty.BoolVal(cfg.HasConfig),
		"config_expr":         cty.StringVal(cfg.ConfigExpr),
		"tolerations":         stringListVal(cfg.Tolerations),
		"tolerations_expr":    cty.StringVal(cfg.TolerationsExpr),
		"each":                eachVal,
	})
}

func encodeTrapConfig(cfg trapspec.TrapConfig, eachVal cty.Value) cty.Value {
	if eachVal == cty.NilVal {
		eachVal = cty.NullVal(cty.EmptyObject)
	}
	promptVal := cfg.Prompt
	if promptVal == cty.NilVal {
		promptVal = cty.NullVal(cty.String)
	}
	bindSHAVal := cfg.BindSHA
	if bindSHAVal == cty.NilVal {
		bindSHAVal = cty.NullVal(cty.String)
	}
	artifactsVal := cfg.Artifacts
	if artifactsVal == cty.NilVal {
		artifactsVal = cty.NullVal(cty.EmptyObject)
	}
	sandboxVal := cfg.Sandbox
	if sandboxVal == cty.NilVal {
		sandboxVal = cty.NullVal(cty.EmptyObject)
	}
	inputVal := cfg.Input
	if inputVal == cty.NilVal {
		inputVal = cty.NullVal(cty.EmptyObject)
	}
	sourceVal := cfg.Source
	if sourceVal == cty.NilVal {
		sourceVal = cty.NullVal(cty.EmptyObject)
	}
	prNumberVal := cfg.PRNumber
	if prNumberVal == cty.NilVal {
		prNumberVal = cty.NullVal(cty.Number)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"address":                   cty.StringVal(cfg.Address),
		"type":                      cty.StringVal(cfg.Type),
		"name":                      cty.StringVal(cfg.Name),
		"timeout_nanoseconds":       optionalDurationPtrVal(cfg.Timeout),
		"timeout_raw":               cty.StringVal(cfg.TimeoutRaw),
		"pass_on":                   stringListVal(cfg.PassOn),
		"reworks":                   encodeTrapReworks(cfg.Reworks),
		"options":                   encodeTrapOptions(cfg.Options),
		"prompt":                    promptVal,
		"prompt_expr":               cty.StringVal(cfg.PromptExpr),
		"bind_sha":                  bindSHAVal,
		"bind_sha_expr":             cty.StringVal(cfg.BindSHAExpr),
		"artifacts":                 artifactsVal,
		"artifacts_expr":            cty.StringVal(cfg.ArtifactsExpr),
		"duration_nanoseconds":      optionalDurationPtrVal(cfg.Duration),
		"duration_raw":              cty.StringVal(cfg.DurationRaw),
		"tool":                      cty.StringVal(cfg.Tool),
		"sandbox":                   sandboxVal,
		"input":                     inputVal,
		"input_expr":                cty.StringVal(cfg.InputExpr),
		"env_refs":                  stringMapVal(cfg.EnvRefs),
		"poll_interval_nanoseconds": optionalDurationPtrVal(cfg.PollInterval),
		"poll_interval_raw":         cty.StringVal(cfg.PollIntervalRaw),
		"source":                    sourceVal,
		"source_expr":               cty.StringVal(cfg.SourceExpr),
		"pr_number":                 prNumberVal,
		"pr_number_expr":            cty.StringVal(cfg.PRNumberExpr),
		"checks_fail_fast":          cty.BoolVal(cfg.ChecksFailFast),
		"tolerations":               stringListVal(cfg.Tolerations),
		"tolerations_expr":          cty.StringVal(cfg.TolerationsExpr),
		"each":                      eachVal,
	})
}

func encodeTrapReworks(reworks []trapspec.ReworkConfig) cty.Value {
	reworkType := cty.Object(map[string]cty.Type{
		"name":            cty.String,
		"on":              cty.List(cty.String),
		"target":          cty.String,
		"target_raw":      cty.String,
		"max_reworks":     cty.Number,
		"max_reworks_set": cty.Bool,
	})
	if len(reworks) == 0 {
		return cty.ListValEmpty(reworkType)
	}
	items := make([]cty.Value, len(reworks))
	for i, rework := range reworks {
		items[i] = cty.ObjectVal(map[string]cty.Value{
			"name":            cty.StringVal(rework.Name),
			"on":              stringListVal(rework.On),
			"target":          cty.StringVal(rework.Target),
			"target_raw":      cty.StringVal(rework.TargetRaw),
			"max_reworks":     cty.NumberIntVal(int64(rework.MaxReworks)),
			"max_reworks_set": cty.BoolVal(rework.MaxReworksSet),
		})
	}
	return cty.ListVal(items)
}

func encodeTrapOptions(options []trapspec.TrapOption) cty.Value {
	optionType := cty.Object(map[string]cty.Type{
		"id":               cty.String,
		"label":            cty.String,
		"require_feedback": cty.Bool,
	})
	if len(options) == 0 {
		return cty.ListValEmpty(optionType)
	}
	items := make([]cty.Value, len(options))
	for i, option := range options {
		items[i] = cty.ObjectVal(map[string]cty.Value{
			"id":               cty.StringVal(option.ID),
			"label":            cty.StringVal(option.Label),
			"require_feedback": cty.BoolVal(option.RequireFeedback),
		})
	}
	return cty.ListVal(items)
}

func encodeMergeConfig(cfg mergespec.Config, eachVal cty.Value) cty.Value {
	if eachVal == cty.NilVal {
		eachVal = cty.NullVal(cty.EmptyObject)
	}
	sandboxVal := cfg.Sandbox
	if sandboxVal == cty.NilVal {
		sandboxVal = cty.NullVal(cty.EmptyObject)
	}
	afterVal := cfg.After
	if afterVal == cty.NilVal {
		afterVal = cty.EmptyTupleVal
	}
	return cty.ObjectVal(map[string]cty.Value{
		"name":                cty.StringVal(cfg.Name),
		"upstream":            ctyUpstreamVal(cfg.Upstream),
		"upstream_expr":       cty.StringVal(cfg.UpstreamExpr),
		"upstream_url":        cty.StringVal(cfg.UpstreamURL),
		"upstream_ref":        cty.StringVal(cfg.UpstreamRef),
		"upstream_commit_sha": cty.StringVal(cfg.UpstreamSHA),
		"source_url":          cty.StringVal(cfg.SourceURL),
		"sources":             cfg.Sources,
		"sources_expr":        cty.StringVal(cfg.SourcesExpr),
		"tolerations":         stringListVal(cfg.Tolerations),
		"tolerations_expr":    cty.StringVal(cfg.TolerationsExpr),
		"strategy":            cty.StringVal(cfg.Strategy),
		"max_reworks":         cty.NumberIntVal(int64(cfg.MaxReworks)),
		"max_reworks_set":     cty.BoolVal(cfg.MaxReworksSet),
		"sandbox":             sandboxVal,
		"gatekeepers":         encodeGatekeepers(cfg.Gatekeepers),
		"after":               afterVal,
		"each":                eachVal,
	})
}

func encodeModuleNodeConfig(mp modulespec.ModulePlan, eachVal cty.Value) cty.Value {
	if eachVal == cty.NilVal {
		eachVal = cty.NullVal(cty.EmptyObject)
	}
	inputs := cty.EmptyObjectVal
	if len(mp.Inputs) > 0 {
		inputs = cty.ObjectVal(mp.Inputs)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"source":            cty.StringVal(mp.Source),
		"canonical_address": cty.StringVal(mp.CanonicalAddress),
		"bundle_path":       cty.StringVal(mp.BundlePath),
		"parallelism":       optionalIntPtrVal(mp.Parallelism),
		"timeout_raw":       cty.StringVal(mp.TimeoutRaw),
		"inputs":            inputs,
		"input_exprs":       stringMapVal(mp.InputExprs),
		"each":              eachVal,
	})
}

func encodeGatekeepers(gatekeepers []workerspec.GatekeeperConfig) cty.Value {
	gkType := cty.Object(map[string]cty.Type{
		"name":                   cty.String,
		"command":                cty.List(cty.String),
		"working_dir":            cty.String,
		"timeout":                cty.String,
		"expect_exit_code":       cty.Number,
		"require_clean_worktree": cty.Bool,
	})
	if len(gatekeepers) == 0 {
		return cty.ListValEmpty(gkType)
	}
	items := make([]cty.Value, len(gatekeepers))
	for i, gk := range gatekeepers {
		items[i] = cty.ObjectVal(map[string]cty.Value{
			"name":                   cty.StringVal(gk.Name),
			"command":                stringListVal(gk.Command),
			"working_dir":            cty.StringVal(gk.WorkingDir),
			"timeout":                cty.StringVal(gk.Timeout),
			"expect_exit_code":       cty.NumberIntVal(int64(gk.ExpectExitCode)),
			"require_clean_worktree": cty.BoolVal(gk.RequireCleanTree),
		})
	}
	return cty.ListVal(items)
}

func encodeRetryOverride(r providerspec.RetryOverride) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"lifecycle_retries":        optionalIntPtrVal(r.LifecycleRetries),
		"model_call_retries":       optionalIntPtrVal(r.ModelCallRetries),
		"interval_nanoseconds":     optionalDurationPtrVal(r.Interval),
		"max_interval_nanoseconds": optionalDurationPtrVal(r.MaxInterval),
		"error_message_regex":      stringListVal(r.ErrorMessageRegex),
	})
}

func encodeArbitratorConfig(cfg arbitratorspec.ArbitratorConfig, eachVal cty.Value) cty.Value {
	if eachVal == cty.NilVal {
		eachVal = cty.NullVal(cty.EmptyObject)
	}
	var duoReview arbitratorspec.DuoReviewConfig
	if cfg.DuoReview != nil {
		duoReview = *cfg.DuoReview
	}
	maxArbitrations := duoReview.MaxArbitrations
	if maxArbitrations <= 0 {
		maxArbitrations = arbitratorspec.DefaultMaxArbitrations
	}
	return cty.ObjectVal(map[string]cty.Value{
		"address":                           cty.StringVal(cfg.Address),
		"type":                              cty.StringVal(cfg.Type),
		"name":                              cty.StringVal(cfg.Name),
		"trigger_after_round":               cty.NumberIntVal(int64(duoReview.TriggerAfterRound)),
		"max_arbitrations":                  cty.NumberIntVal(int64(maxArbitrations)),
		"fresh_qc_after_arbitration":        cty.BoolVal(duoReview.FreshQCAfterArbitration),
		"require_human_confirm_on_override": cty.BoolVal(duoReview.RequireHumanConfirmOnOverride),
		"expert1":                           encodeExpertConfig(duoReview.Expert1),
		"expert2":                           encodeExpertConfig(duoReview.Expert2),
		"each":                              eachVal,
	})
}

func encodeExpertConfig(cfg arbitratorspec.ExpertConfig) cty.Value {
	harnessVal := cfg.Harness
	if harnessVal == cty.NilVal {
		harnessVal = cty.NullVal(cty.EmptyObject)
	}
	providerVal := cfg.ModelProvider
	if providerVal == cty.NilVal {
		providerVal = cty.NullVal(cty.EmptyObject)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"harness":            harnessVal,
		"harness_name":       cty.StringVal(cfg.HarnessName),
		"model_provider":     providerVal,
		"model_provider_set": cty.BoolVal(cfg.ModelProviderSet),
		"model":              cty.StringVal(cfg.Model),
		"profile":            cty.StringVal(cfg.Profile),
		"reasoning_effort":   cty.StringVal(cfg.ReasoningEffort),
		"permission":         cty.StringVal(cfg.Permission),
		"tool_ids":           stringListVal(cfg.ToolIDs),
		"tool_call_quota":    intMapVal(cfg.ToolCallQuota),
		"allowed_tools":      optionalStringListVal(cfg.AllowedTools),
		"disallowed_tools":   optionalStringListVal(cfg.DisallowedTools),
		"skill_directories":  stringListVal(cfg.SkillDirectories),
		"skills":             stringListVal(cfg.Skills),
		"disabled_skills":    stringListVal(cfg.DisabledSkills),
		"retry":              encodeRetryOverride(cfg.Retry),
	})
}

func encodeConditions(conds []corespec.Condition) cty.Value {
	condType := cty.Object(map[string]cty.Type{
		"expression":    cty.String,
		"error_message": cty.String,
	})
	if len(conds) == 0 {
		return cty.ListValEmpty(condType)
	}
	vals := make([]cty.Value, len(conds))
	for i, cond := range conds {
		vals[i] = cty.ObjectVal(map[string]cty.Value{
			"expression":    cty.StringVal(cond.Expression),
			"error_message": cty.StringVal(cond.ErrorMessage),
		})
	}
	return cty.ListVal(vals)
}

func optionalStringPtrVal(v *string) cty.Value {
	if v == nil {
		return cty.NullVal(cty.String)
	}
	return cty.StringVal(*v)
}

func optionalIntPtrVal(v *int) cty.Value {
	if v == nil {
		return cty.NullVal(cty.Number)
	}
	return cty.NumberIntVal(int64(*v))
}

func optionalDurationPtrVal(d *time.Duration) cty.Value {
	if d == nil {
		return cty.NullVal(cty.Number)
	}
	return cty.NumberIntVal(int64(*d))
}

func stringListVal(items []string) cty.Value {
	if len(items) == 0 {
		return cty.ListValEmpty(cty.String)
	}
	vals := make([]cty.Value, len(items))
	for i, s := range items {
		vals[i] = cty.StringVal(s)
	}
	return cty.ListVal(vals)
}

func optionalStringListVal(items []string) cty.Value {
	if items == nil {
		return cty.NullVal(cty.List(cty.String))
	}
	return stringListVal(items)
}

func stringMapVal(m map[string]string) cty.Value {
	if len(m) == 0 {
		return cty.MapValEmpty(cty.String)
	}
	vals := make(map[string]cty.Value, len(m))
	for k, v := range m {
		vals[k] = cty.StringVal(v)
	}
	return cty.MapVal(vals)
}

func intMapVal(m map[string]int) cty.Value {
	if len(m) == 0 {
		return cty.MapValEmpty(cty.Number)
	}
	vals := make(map[string]cty.Value, len(m))
	for k, v := range m {
		vals[k] = cty.NumberIntVal(int64(v))
	}
	return cty.MapVal(vals)
}

func blockOrigin(block *golden.HclBlock, moduleDir string) plan.Origin {
	if block == nil || block.Block == nil {
		return plan.Origin{}
	}
	rangeVal := block.Range()
	filename := filepath.ToSlash(rangeVal.Filename)
	if moduleDir != "" {
		if rel, err := filepath.Rel(moduleDir, rangeVal.Filename); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			filename = filepath.ToSlash(rel)
		}
	}
	source := ""
	if raw, err := os.ReadFile(rangeVal.Filename); err == nil {
		start := max(0, rangeVal.Start.Byte)
		end := min(len(raw), rangeVal.End.Byte)
		if start < end {
			source = strings.TrimSpace(string(raw[start:end]))
		}
	}
	return plan.Origin{
		Filename:    filename,
		StartLine:   rangeVal.Start.Line,
		StartColumn: rangeVal.Start.Column,
		EndLine:     rangeVal.End.Line,
		EndColumn:   rangeVal.End.Column,
		Source:      source,
	}
}

func savedExpressionSource(attribute *golden.HclAttribute) string {
	source := attribute.ExprString()
	for _, token := range attribute.ExprTokens() {
		if token.Type == hclsyntax.TokenOHeredoc {
			return source + "\n"
		}
	}
	return source
}

// encodeQCArbitratorRef exports the `arbitrator.<type>.<name>` reference object, keeping the
// three-segment address available to diverge and to plan_refs credential extraction.
func encodeQCArbitratorRef(qc *workerspec.QCConfig) cty.Value {
	if qc == nil || qc.ArbitratorAddr == "" {
		return cty.NullVal(cty.EmptyObject)
	}
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal(qc.ArbitratorAddr),
		"kind":    cty.StringVal(arbitratorspec.Kind),
	})
}

// encodeQCArbitratorConfig exports the inline arbitrator snapshot so distributed workers and
// applyeval never need the control-plane registry to validate the duo-review invariants.
func encodeQCArbitratorConfig(qc *workerspec.QCConfig) cty.Value {
	if qc == nil || qc.ArbitratorConfig == nil {
		return cty.NullVal(cty.EmptyObject)
	}
	return encodeArbitratorConfig(*qc.ArbitratorConfig, cty.NullVal(cty.EmptyObject))
}
