// Package minimaldomain is a complete, non-Git downstream-consumer example of the nib substrate.
//
// It exists to prove that a product with its own brand prefix, HCL block family and node executor can
// assemble the actor runtime, worker daemon and control-plane shell without importing any
// sofa/internal package. The package is intentionally small: it favors explicit wiring over
// abstractions so an embedding project such as r42 can copy the relevant seams.
package minimaldomain

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/brand"
	"github.com/zclconf/go-cty/cty"
)

const (
	miniResearchBlockType = "research"
	miniOutputName        = "research_summary"
	miniOutputValue       = "mini research report ready"
)

// MiniBrand is the product-prefix table this example passes to every substrate seam that accepts
// one. A real embedding product would construct the same value from its own configuration.
func MiniBrand() brand.Config {
	return brand.Config{
		AppName:          "mini-research",
		PubSubName:       "mini-research-pubsub",
		EventTopicPrefix: "mini-research",
		EnvVarPrefix:     "MINI_VAR_",
		PlanExtension:    ".miniplan",
		ToolPrefix:       "mini_",
		ContainerRootDir: "/.mini-research",
	}
}

func init() {
	golden.RegisterBlock(&ResearchBlock{})
}

// ResearchBlock is the example's custom golden block:
//
//	research "brief" "daily" {
//	  topic    = "distributed actors"
//	  question = "How should a downstream product embed nib?"
//	}
//
// It deliberately has two labels, so its canonical address is research.brief.daily.
type ResearchBlock struct {
	*golden.BaseBlock
	Topic    string
	Question string
	planned  cty.Value
}

// Type returns the optional block variant. The example has a single variant.
func (b *ResearchBlock) Type() string { return "" }

// BlockType returns the HCL block keyword.
func (b *ResearchBlock) BlockType() string { return miniResearchBlockType }

// AddressLength is the block keyword plus its two labels.
func (b *ResearchBlock) AddressLength() int { return 3 }

// CanExecutePrePlan keeps the block in the normal planning phase.
func (b *ResearchBlock) CanExecutePrePlan() bool { return false }

// BaseDecode decodes one static research block. Meta attributes remain delegated to golden: they are
// accepted here and consumed during golden's own static expansion, never re-implemented locally.
func (b *ResearchBlock) BaseDecode(block *golden.HclBlock, ctx *hcl.EvalContext) error {
	if block == nil {
		return fmt.Errorf("research block is nil")
	}
	// golden prepends one empty label for the default (Type() == "") block variant, so the
	// canonical form of `research "brief" "daily"` carries three entries.
	if len(block.Labels) != b.AddressLength() || block.Labels[0] != "" {
		return fmt.Errorf("research blocks require the default variant plus exactly two labels, got %v", block.Labels)
	}
	content, remain, diags := block.Body.PartialContent(&hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{
			{Name: "topic", Required: true},
			{Name: "question", Required: true},
			{Name: "for_each"},
			{Name: "depends_on"},
		},
	})
	if diags.HasErrors() {
		return diags
	}
	if remain != nil {
		if _, remainDiags := remain.Content(&hcl.BodySchema{}); remainDiags.HasErrors() {
			return remainDiags
		}
	}
	topic, err := stringAttribute(content.Attributes["topic"], ctx)
	if err != nil {
		return fmt.Errorf("research %q topic: %w", b.Address(), err)
	}
	question, err := stringAttribute(content.Attributes["question"], ctx)
	if err != nil {
		return fmt.Errorf("research %q question: %w", b.Address(), err)
	}
	b.Topic = topic
	b.Question = question
	b.planned = cty.ObjectVal(map[string]cty.Value{
		"address":  cty.StringVal(b.Address()),
		"kind":     cty.StringVal("worker"),
		"name":     cty.StringVal(b.Name()),
		"topic":    cty.StringVal(topic),
		"question": cty.StringVal(question),
	})
	return nil
}

// Value returns the static value projected into the plan.
func (b *ResearchBlock) Value() cty.Value {
	if b == nil || b.planned == cty.NilVal {
		return cty.DynamicVal
	}
	return b.planned
}

func stringAttribute(attr *hcl.Attribute, ctx *hcl.EvalContext) (string, error) {
	if attr == nil {
		return "", fmt.Errorf("attribute is missing")
	}
	value, diags := attr.Expr.Value(ctx)
	if diags.HasErrors() {
		return "", diags
	}
	if !value.IsKnown() || value.IsNull() || !value.Type().Equals(cty.String) {
		return "", fmt.Errorf("must be a known non-null string")
	}
	return strings.TrimSpace(value.AsString()), nil
}

// buildMiniPlan parses the example HCL into the substrate's immutable plan model. It is intentionally
// a tiny planner: registration, decoding and address construction are golden's responsibility, while
// the product owns only the mapping from its block to a worker node.
func buildMiniPlan(source []byte, filename string) (*plan.Plan, string, error) {
	syntaxFile, diags := hclsyntax.ParseConfig(source, filename, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, "", diags
	}
	writeFile, diags := hclwrite.ParseConfig(source, filename, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, "", diags
	}
	syntaxBody, ok := syntaxFile.Body.(*hclsyntax.Body)
	if !ok {
		return nil, "", fmt.Errorf("unexpected HCL body type %T", syntaxFile.Body)
	}
	blocks := golden.AsHclBlocks(syntaxBody.Blocks, writeFile.Body().Blocks())
	nodes := make([]plan.NodeSpec, 0, len(blocks))
	nodeAddress := ""
	for _, hb := range blocks {
		if hb.Type != miniResearchBlockType {
			return nil, "", fmt.Errorf("unsupported top-level block %q", hb.Type)
		}
		rb := &ResearchBlock{BaseBlock: golden.NewBaseBlock(nil, hb)}
		if err := rb.BaseDecode(hb, &hcl.EvalContext{}); err != nil {
			return nil, "", err
		}
		nodeAddress = rb.Address()
		nodes = append(nodes, plan.NodeSpec{
			Address: nodeAddress,
			Kind:    "worker",
			Config:  rb.Value(),
		})
	}
	if len(nodes) == 0 {
		return nil, "", fmt.Errorf("the plan must contain at least one research block")
	}
	planned, err := plan.New(plan.Args{
		Nodes: nodes,
		Outputs: map[string]plan.OutputSpec{
			miniOutputName: {Value: cty.StringVal(miniOutputValue)},
		},
	})
	if err != nil {
		return nil, "", err
	}
	return planned, nodeAddress, nil
}

// MiniPlan is the sample DSL input used by the E2E test and by anyone running the example.
const MiniPlan = `research "brief" "daily" {
  topic    = "distributed actors"
  question = "How does a downstream product embed nib without importing sofa/internal?"
}
`

// WriteMiniPlanArchive decodes MiniPlan, packages it as a real .miniplan archive and returns the
// archive path plus the canonical node address. The archive manifest is the frozen nib/sofa format;
// the product extension is only the file name, exactly as the substrate documents.
func writeMiniPlanArchive(rootDir string, source []byte) (archivePath, nodeAddress string, err error) {
	planned, nodeAddress, err := buildMiniPlan(source, "mini-research"+MiniBrand().PlanExtension)
	if err != nil {
		return "", "", err
	}
	configDir := filepath.Join(rootDir, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return "", "", err
	}
	configFile := filepath.Join(configDir, "research"+MiniBrand().PlanExtension)
	if err := os.WriteFile(configFile, source, 0o600); err != nil {
		return "", "", err
	}
	archivePath = filepath.Join(rootDir, "mini-research"+MiniBrand().PlanExtension)
	if err := plan.SaveArchive(archivePath, planned, plan.ArchiveSource{ConfigDir: configDir}); err != nil {
		return "", "", err
	}
	return archivePath, nodeAddress, nil
}
