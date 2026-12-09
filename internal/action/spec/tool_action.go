package spec

import (
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
)

// ToolRegistry resolves a `tool` argument to the registered tool's plan-time type
// information. *planner.SofaConfig satisfies it; the interface is declared here so this
// package never depends on the planner.
type ToolRegistry interface {
	LookupRegisteredTool(id string) (workerspec.ModuleToolInfo, bool)
}

// ToolAction plans `action "tool" "<name>" { tool = ... }`.
type ToolAction struct {
	*golden.BaseBlock
	planned      ActionConfig
	plannedValue cty.Value
	plannedSet   bool
}

func (a *ToolAction) Type() string            { return TypeTool }
func (a *ToolAction) BlockType() string       { return BlockName }
func (a *ToolAction) AddressLength() int      { return 3 }
func (a *ToolAction) CanExecutePrePlan() bool { return false }

// ActionConfig returns the plan-time snapshot of the decoded block.
func (a *ToolAction) ActionConfig() ActionConfig { return a.planned.Clone() }

func (a *ToolAction) Decode(block *golden.HclBlock, baseCtx *hcl.EvalContext) error {
	a.planned = ActionConfig{}
	a.plannedValue = cty.NilVal
	a.plannedSet = false
	return decodeAction(block, baseCtx, TypeTool, &a.planned)
}

func (a *ToolAction) ExecuteDuringPlan() error {
	result, err := a.plannedResult()
	if err != nil {
		return err
	}
	a.plannedValue = newActionValue(a.Address(), a.Name(), TypeTool, map[string]cty.Value{
		"result": result,
	})
	a.plannedSet = true
	return nil
}

// plannedResult resolves the referenced tool and publishes its output type. Without a
// registry (schema-level decoding) or with a plan-time unknown tool id the result stays
// dynamic, matching the 048a decoding contract.
func (a *ToolAction) plannedResult() (cty.Value, error) {
	registry, ok := a.Config().(ToolRegistry)
	if !ok {
		return cty.DynamicVal, nil
	}
	toolID := strings.TrimSpace(a.planned.ToolID)
	if toolID == "" {
		return cty.DynamicVal, nil
	}
	info, ok := registry.LookupRegisteredTool(toolID)
	if !ok {
		return cty.NilVal, fmt.Errorf("action %q %q references unregistered tool_id %q", TypeTool, a.Name(), toolID)
	}
	if err := validateToolActionConfig(a.planned, info); err != nil {
		return cty.NilVal, err
	}
	if info.OutputType == cty.NilType {
		return cty.DynamicVal, nil
	}
	return cty.UnknownVal(info.OutputType), nil
}

// validateToolActionConfig checks the static `config {}` attribute types against the
// tool input object type. Non-object input types are not validated, mirroring the
// worker tool-call behaviour.
func validateToolActionConfig(cfg ActionConfig, info workerspec.ModuleToolInfo) error {
	if !info.InputType.IsObjectType() {
		return nil
	}
	inputAttributes := info.InputType.AttributeTypes()
	configAttributes := map[string]cty.Type{}
	if cfg.ConfigType.IsObjectType() {
		configAttributes = cfg.ConfigType.AttributeTypes()
	}

	details := make(map[string]string, len(configAttributes)+len(inputAttributes))
	for name, configType := range configAttributes {
		inputType, ok := inputAttributes[name]
		if !ok {
			detail := fmt.Sprintf("unsupported attribute %q", name)
			if name == "tolerations" {
				detail += " (move tolerations to the top level of the action block)"
			}
			details[name] = detail
			continue
		}
		if configType == cty.DynamicPseudoType {
			continue
		}
		// GetConversion reports no conversion for identical primitive types, so an
		// exact type match is checked first.
		if !configType.Equals(inputType) && convert.GetConversion(configType, inputType) == nil {
			details[name] = fmt.Sprintf("attribute %q is not assignable to %s", name, inputType.FriendlyName())
		}
	}
	for name := range inputAttributes {
		if _, ok := configAttributes[name]; ok {
			continue
		}
		if info.InputType.AttributeOptional(name) {
			continue
		}
		details[name] = fmt.Sprintf("missing attribute %q", name)
	}
	if len(details) == 0 {
		return nil
	}
	names := make([]string, 0, len(details))
	for name := range details {
		names = append(names, name)
	}
	sort.Strings(names)
	rendered := make([]string, 0, len(names))
	for _, name := range names {
		rendered = append(rendered, details[name])
	}
	return fmt.Errorf("action %q %q config does not match tool %q input type: %s", cfg.Type, cfg.Name, info.ID, strings.Join(rendered, "; "))
}

// Values publishes `{ address, kind, type, name, result }` for golden's
// `action.tool.<name>` evaluation tree.
func (a *ToolAction) Values() map[string]cty.Value {
	if !a.plannedSet {
		return nil
	}
	return a.plannedValue.AsValueMap()
}
