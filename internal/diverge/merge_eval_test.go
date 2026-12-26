package diverge

import (
	"reflect"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	mergespec "github.com/lonegunmanb/sofa/internal/merge/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func mergeWorkerForTest(t *testing.T, original, override string) ApplyHCLOverrideResult {
	t.Helper()
	return ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.implement",
		Kind:        "worker",
		ShortName:   "implement",
		OriginalHCL: original,
		Override:    override,
		Mode:        OverrideModeMerge,
		EvalCtx:     testEvalContext(t),
	})
}

func TestApplyReplaceRoundTripsExportedHCL(t *testing.T) {
	original := decodeWorkerForTest(t, validWorkerHCL)

	exported := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:     "worker.implement",
		Kind:         "worker",
		ShortName:    "implement",
		OriginSource: validWorkerHCL,
	})
	require.Empty(t, exported.Diagnostics)

	out := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.implement",
		Kind:        "worker",
		ShortName:   "implement",
		OriginalHCL: validWorkerHCL,
		Override:    exported.HCL,
		Mode:        OverrideModeReplace,
		EvalCtx:     testEvalContext(t),
	})
	require.Empty(t, out.Diagnostics)
	require.NotNil(t, out.Worker)
	require.True(t, reflect.DeepEqual(original, out.Worker), "round trip config mismatch:\noriginal=%#v\nexported=%#v", original, out.Worker)
}

func TestApplyMergeMergesSingletonQCAttributes(t *testing.T) {
	out := mergeWorkerForTest(t, validWorkerHCL, `
qc {
  criteria      = { correctness = "override" }
  max_qc_rounds = 3
}
`)
	require.Empty(t, out.Diagnostics)
	require.NotNil(t, out.Worker)
	require.NotNil(t, out.Worker.QC)
	require.Equal(t, "override", out.Worker.QC.Criteria.GetAttr("correctness").AsString())
	require.Equal(t, 3, out.Worker.QC.MaxQCRounds)
	require.Len(t, out.Worker.QC.Gatekeepers, 1)
	require.Equal(t, "test", out.Worker.QC.Gatekeepers[0].Name)
	require.Equal(t, []string{"go", "test", "./..."}, out.Worker.QC.Gatekeepers[0].Command)
	// Unspecified originals stay untouched.
	require.Equal(t, []string{"tool_logs"}, out.Worker.ToolIDs)
	require.Equal(t, []string{"bash"}, out.Worker.DisallowedTools)
}

func TestApplyMergeEvaluatesSelfExpressions(t *testing.T) {
	out := mergeWorkerForTest(t, validWorkerHCL, `
prompt    = "${self.prompt}\nFollow-up"
tool_ids  = concat(self.tool_ids, ["extra"])
qc {
  criteria = merge(self.qc.criteria, { coverage = "90%" })
}
`)
	require.Empty(t, out.Diagnostics)
	require.NotNil(t, out.Worker)
	require.Equal(t, "base prompt\nFollow-up", out.Worker.Prompt.AsString())
	require.Equal(t, []string{"tool_logs", "extra"}, out.Worker.ToolIDs)
	require.NotNil(t, out.Worker.QC)
	criteria := out.Worker.QC.Criteria.AsValueMap()
	require.Equal(t, "must pass", criteria["correctness"].AsString())
	require.Equal(t, "90%", criteria["coverage"].AsString())
	require.Equal(t, 2, out.Worker.QC.MaxQCRounds)
	require.Len(t, out.Worker.QC.Gatekeepers, 1)

	mutation := mergeWorkerForTest(t, validWorkerHCL, `self = { prompt = "hijacked" }`)
	require.NotEmpty(t, mutation.Diagnostics)
	require.Nil(t, mutation.Worker)
	require.True(t, hasDiagnostic(mutation.Diagnostics, "self"), "diagnostics: %#v", mutation.Diagnostics)
}

func TestApplyReplaceNullClearsOptionalAttribute(t *testing.T) {
	original := decodeWorkerForTest(t, validWorkerHCL)
	require.Equal(t, []string{"bash"}, original.DisallowedTools)

	override := strings.Replace(validWorkerHCL, `disallowed_tools = ["bash"]`, `disallowed_tools = null`, 1)
	out := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.implement",
		Kind:        "worker",
		ShortName:   "implement",
		OriginalHCL: validWorkerHCL,
		Override:    override,
		Mode:        OverrideModeReplace,
		EvalCtx:     testEvalContext(t),
	})
	require.Empty(t, out.Diagnostics)
	require.NotNil(t, out.Worker)
	require.Empty(t, out.Worker.DisallowedTools)

	// Merge mode: attr = null removes the optional attribute as well.
	merged := mergeWorkerForTest(t, validWorkerHCL, `disallowed_tools = null`)
	require.Empty(t, merged.Diagnostics)
	require.NotNil(t, merged.Worker)
	require.Empty(t, merged.Worker.DisallowedTools)
}

func TestApplyOverrideRebindsArtifactPathsOnSandboxSwitch(t *testing.T) {
	artifactWorker := func(sandbox string) string {
		return `
worker "implement" {
  upstream      = source.repo
  sandbox       = ` + sandbox + `
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  prompt        = "${artifact("summary").path}"
  artifact "summary" {
    type        = "file"
    path        = "summary.md"
    description = "summary artifact"
  }
}
`
	}

	containerToHost := mergeWorkerForTest(t,
		artifactWorker("sandbox.go_env"),
		`sandbox = sandbox.host_env`,
	)
	require.Empty(t, containerToHost.Diagnostics)
	require.NotNil(t, containerToHost.Worker)
	require.Equal(t, ".sofa/artifacts/summary.md", containerToHost.Worker.Prompt.AsString())

	hostToContainer := mergeWorkerForTest(t,
		artifactWorker("sandbox.host_env"),
		`sandbox = sandbox.go_env`,
	)
	require.Empty(t, hostToContainer.Diagnostics)
	require.NotNil(t, hostToContainer.Worker)
	require.Equal(t, "/.sofa/rw/artifacts/summary.md", hostToContainer.Worker.Prompt.AsString())
}

func TestApplyOverrideGuardsReturnAccurateDiagnostics(t *testing.T) {
	cases := []struct {
		name      string
		override  string
		summary   string
		line, col int
	}{
		{
			name:     "upstream read only",
			override: "upstream = source.repo\nupstream = source.repo\n",
			summary:  "upstream",
			line:     1,
			col:      1,
		},
		{
			name:     "depends_on read only",
			override: "depends_on = []\n",
			summary:  "depends_on",
			line:     1,
			col:      1,
		},
		{
			name:     "for_each rejected",
			override: "for_each = { a = \"b\" }\n",
			summary:  "for_each",
			line:     1,
			col:      1,
		},
		{
			name:     "terminate tool id locked",
			override: "terminate_tool_id = \"tool_other\"\n",
			summary:  "terminate_tool_id",
			line:     1,
			col:      1,
		},
		{
			name:     "unknown self attribute",
			override: "prompt = self.nope\n",
			summary:  "self",
			line:     1,
			col:      10,
		},
	}
	original := strings.Replace(validWorkerHCL, `disallowed_tools = ["bash"]`, `disallowed_tools = ["bash"]
  terminate_tool_id = "tool_done"`, 1)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := mergeWorkerForTest(t, original, tc.override)
			require.NotEmpty(t, out.Diagnostics)
			diag := findDiagnostic(out.Diagnostics, tc.summary)
			require.NotNil(t, diag, "no diagnostic matching %q in %#v", tc.summary, out.Diagnostics)
			require.Equal(t, "worker.implement", diag.NodeAddr)
			require.Equal(t, tc.line, diag.Line, "diagnostic: %#v", diag)
			require.Equal(t, tc.col, diag.Column, "diagnostic: %#v", diag)
		})
	}

	// multi-node override files keep the original coordinates
	out := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.implement",
		Kind:        "worker",
		ShortName:   "implement",
		OriginalHCL: original,
		Override: `worker "other" {
  upstream = source.repo
}
worker "implement" {
  depends_on = []
}
`,
		Mode:    OverrideModeMerge,
		EvalCtx: testEvalContext(t),
	})
	diag := findDiagnostic(out.Diagnostics, "depends_on")
	require.NotNil(t, diag, "diagnostics: %#v", out.Diagnostics)
	require.Equal(t, 5, diag.Line)
	require.Equal(t, 3, diag.Column)
}

func TestApplyRepeatedBlocksReplaceAsGroup(t *testing.T) {
	original := `
worker "implement" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  tool_use "done" {
    tool_id   = "tool_done"
    terminate = true
  }
  tool_use "extra" {
    tool_id = "tool_extra"
  }
}
`
	dropped := mergeWorkerForTest(t, original, `
tool_use "extra" {
  tool_id = "tool_extra"
}
`)
	require.NotEmpty(t, dropped.Diagnostics)
	require.True(t, hasDiagnostic(dropped.Diagnostics, "terminat"), "diagnostics: %#v", dropped.Diagnostics)

	kept := mergeWorkerForTest(t, original, `
tool_use "done" {
  tool_id   = "tool_done"
  terminate = true
}
tool_use "replacement" {
  tool_id = "tool_replacement"
}
`)
	require.Empty(t, kept.Diagnostics)
	require.NotNil(t, kept.Worker)
	require.Len(t, kept.Worker.ToolUses, 2)
	require.Equal(t, "done", kept.Worker.ToolUses[0].Name)
	require.Equal(t, "replacement", kept.Worker.ToolUses[1].Name)
}

func TestApplyOverrideLocksArtifactContracts(t *testing.T) {
	override := strings.Replace(validWorkerHCL, `path        = "summary.md"`, `path        = "other.md"`, 1)
	out := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.implement",
		Kind:        "worker",
		ShortName:   "implement",
		OriginalHCL: validWorkerHCL,
		Override:    override,
		Mode:        OverrideModeReplace,
		EvalCtx:     testEvalContext(t),
	})
	require.NotEmpty(t, out.Diagnostics)
	require.Nil(t, out.Worker)
	diag := findDiagnostic(out.Diagnostics, "artifact contract")
	require.NotNil(t, diag, "diagnostics: %#v", out.Diagnostics)
	line, col := lineColumnOf(t, override, `path        = "other.md"`)
	require.Equal(t, "worker.implement", diag.NodeAddr)
	require.Equal(t, line, diag.Line, "diagnostic must point at the offending path attribute: %#v", diag)
	require.Equal(t, col, diag.Column, "diagnostic must point at the offending path attribute: %#v", diag)

	// artifact dropped entirely: there is no offending token, so the diagnostic is anchored on
	// the submitted override block header and says so.
	deleted := strings.Replace(validWorkerHCL, `  artifact "summary" {
    type        = "file"
    path        = "summary.md"
    description = "summary artifact"
  }
`, "", 1)
	require.NotEqual(t, validWorkerHCL, deleted)
	removed := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.implement",
		Kind:        "worker",
		ShortName:   "implement",
		OriginalHCL: validWorkerHCL,
		Override:    deleted,
		Mode:        OverrideModeReplace,
		EvalCtx:     testEvalContext(t),
	})
	require.NotEmpty(t, removed.Diagnostics)
	diag = findDiagnostic(removed.Diagnostics, "artifact contract")
	require.NotNil(t, diag, "diagnostics: %#v", removed.Diagnostics)
	headerLine, headerCol := lineColumnOf(t, deleted, `worker "implement" {`)
	require.Equal(t, headerLine, diag.Line)
	require.Equal(t, headerCol, diag.Column)
	require.Contains(t, strings.ToLower(diag.Detail), "override block header")
}

func TestApplyOverrideLocksImportArtifactContract(t *testing.T) {
	original := strings.Replace(validWorkerHCL, `  qc {`, `  import_artifact "spec" {
    desc    = "upstream spec"
    path    = "spec.md"
    sources = []
  }
  qc {`, 1)
	override := strings.Replace(validWorkerHCL, `  qc {`, `  import_artifact "spec" {
    desc    = "upstream spec"
    path    = "moved/spec.md"
    sources = []
  }
  qc {`, 1)
	out := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.implement",
		Kind:        "worker",
		ShortName:   "implement",
		OriginalHCL: original,
		Override:    override,
		Mode:        OverrideModeReplace,
		EvalCtx:     testEvalContext(t),
	})
	require.NotEmpty(t, out.Diagnostics)
	diag := findDiagnostic(out.Diagnostics, "import_artifact")
	require.NotNil(t, diag, "diagnostics: %#v", out.Diagnostics)
	line, col := lineColumnOf(t, override, `path    = "moved/spec.md"`)
	require.Equal(t, line, diag.Line, "diagnostic: %#v", diag)
	require.Equal(t, col, diag.Column, "diagnostic: %#v", diag)
}

func TestApplyOverrideAnchorsDroppedTerminatingTool(t *testing.T) {
	original := `
worker "implement" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  tool_use "done" {
    tool_id   = "tool_done"
    terminate = true
  }
}
`
	bare := `tool_use "extra" {
  tool_id = "tool_extra"
}
`
	out := mergeWorkerForTest(t, original, bare)
	require.NotEmpty(t, out.Diagnostics)
	diag := findDiagnostic(out.Diagnostics, "terminating tool_use")
	require.NotNil(t, diag, "diagnostics: %#v", out.Diagnostics)
	require.Equal(t, "worker.implement", diag.NodeAddr)
	line, col := lineColumnOf(t, bare, `tool_use "extra" {`)
	require.Equal(t, line, diag.Line, "diagnostic: %#v", diag)
	require.Equal(t, col, diag.Column, "diagnostic: %#v", diag)
	require.Contains(t, strings.ToLower(diag.Detail), "tool_use")
}

func TestApplyOverrideRejectsAddedArtifact(t *testing.T) {
	added := `artifact "extra" {
  type        = "file"
  path        = "extra.md"
  description = "extra artifact"
}
`
	out := mergeWorkerForTest(t, validWorkerHCL, added)
	require.NotEmpty(t, out.Diagnostics)
	require.Nil(t, out.Worker)
	diag := findDiagnostic(out.Diagnostics, "artifact contract")
	require.NotNil(t, diag, "diagnostics: %#v", out.Diagnostics)
	require.Equal(t, "worker.implement", diag.NodeAddr)
	line, col := lineColumnOf(t, added, `artifact "extra" {`)
	require.Equal(t, line, diag.Line, "diagnostic: %#v", diag)
	require.Equal(t, col, diag.Column, "diagnostic: %#v", diag)
	require.Contains(t, strings.ToLower(diag.Detail), "add")
}

func TestApplyOverrideRejectsAddedImportArtifact(t *testing.T) {
	original := strings.Replace(validWorkerHCL, `  qc {`, `  import_artifact "spec" {
    desc    = "upstream spec"
    path    = "spec.md"
    sources = []
  }
  qc {`, 1)
	added := `import_artifact "extra" {
  desc    = "extra"
  path    = "extra.md"
  sources = []
}
`
	out := mergeWorkerForTest(t, original, added)
	require.NotEmpty(t, out.Diagnostics)
	diag := findDiagnostic(out.Diagnostics, "import_artifact contract")
	require.NotNil(t, diag, "diagnostics: %#v", out.Diagnostics)
	line, col := lineColumnOf(t, added, `import_artifact "extra" {`)
	require.Equal(t, line, diag.Line, "diagnostic: %#v", diag)
	require.Equal(t, col, diag.Column, "diagnostic: %#v", diag)
	require.Contains(t, strings.ToLower(diag.Detail), "add")
}

func TestApplyOverrideRejectsIntroducedTerminatingTool(t *testing.T) {
	original := `
worker "implement" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  tool_use "extra" {
    tool_id = "tool_extra"
  }
}
`
	added := `tool_use "extra" {
  tool_id = "tool_extra"
}
tool_use "done" {
  tool_id   = "tool_done"
  terminate = true
}
`
	out := mergeWorkerForTest(t, original, added)
	require.NotEmpty(t, out.Diagnostics)
	require.Nil(t, out.Worker)
	diag := findDiagnostic(out.Diagnostics, "introduce")
	require.NotNil(t, diag, "diagnostics: %#v", out.Diagnostics)
	require.Equal(t, "worker.implement", diag.NodeAddr)
	line, col := lineColumnOf(t, added, `tool_use "done" {`)
	require.Equal(t, line, diag.Line, "diagnostic: %#v", diag)
	require.Equal(t, col, diag.Column, "diagnostic: %#v", diag)

	// introducing the same identity is also rejected.
	same := `tool_use "extra" {
  tool_id   = "tool_extra"
  terminate = true
}
`
	out = mergeWorkerForTest(t, original, same)
	require.NotEmpty(t, out.Diagnostics)
	diag = findDiagnostic(out.Diagnostics, "introduce")
	require.NotNil(t, diag, "diagnostics: %#v", out.Diagnostics)
	line, col = lineColumnOf(t, same, `tool_use "extra" {`)
	require.Equal(t, line, diag.Line, "diagnostic: %#v", diag)
	require.Equal(t, col, diag.Column, "diagnostic: %#v", diag)
}

func TestApplyOverrideAllowsNonTerminatingToolGroup(t *testing.T) {
	original := `
worker "implement" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
}
`
	out := mergeWorkerForTest(t, original, `
tool_use "lookup" {
  tool_id = "tool_lookup"
}
`)
	require.Empty(t, out.Diagnostics)
	require.NotNil(t, out.Worker)
	require.Len(t, out.Worker.ToolUses, 1)
	require.Equal(t, "lookup", out.Worker.ToolUses[0].Name)
	require.False(t, out.Worker.ToolUses[0].Terminate)
}

func TestApplyOverrideRejectsUnknownKind(t *testing.T) {
	out := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:  "worker.unknown",
		Kind:      "serialized_worker",
		ShortName: "unknown",
		Override:  `model = "x"`,
	})
	require.NotEmpty(t, out.Diagnostics)
	require.Nil(t, out.Worker)
}

func TestParseOverrideMode(t *testing.T) {
	mode, err := ParseOverrideMode("")
	require.NoError(t, err)
	require.Equal(t, OverrideModeMerge, mode)

	mode, err = ParseOverrideMode("replace")
	require.NoError(t, err)
	require.Equal(t, OverrideModeReplace, mode)

	_, err = ParseOverrideMode("bogus")
	require.Error(t, err)
}

func TestWrapInlineBodyIfNeeded(t *testing.T) {
	wrapped, offset, diags := WrapInlineBodyIfNeeded("worker.implement", "worker", "implement", `model = "gpt-5"`)
	require.Empty(t, diags)
	require.Equal(t, 1, offset)
	require.Contains(t, wrapped, `worker "implement"`)

	unwrapped, offset, diags := WrapInlineBodyIfNeeded("worker.implement", "worker", "implement", validWorkerHCL)
	require.Empty(t, diags)
	require.Equal(t, 0, offset)
	require.Equal(t, validWorkerHCL, unwrapped)
}

func hasDiagnostic(diags []Diagnostic, needle string) bool {
	for _, diag := range diags {
		combined := strings.ToLower(diag.Summary + " " + diag.Detail)
		if strings.Contains(combined, strings.ToLower(needle)) {
			return true
		}
	}
	return false
}

func findDiagnostic(diags []Diagnostic, needle string) *Diagnostic {
	for i := range diags {
		combined := strings.ToLower(diags[i].Summary + " " + diags[i].Detail)
		if strings.Contains(combined, strings.ToLower(needle)) {
			return &diags[i]
		}
	}
	return nil
}

// lineColumnOf returns the 1-based line and column of needle in source.
func lineColumnOf(t *testing.T, source, needle string) (int, int) {
	t.Helper()
	for index, line := range strings.Split(source, "\n") {
		if column := strings.Index(line, needle); column >= 0 {
			return index + 1, column + 1
		}
	}
	t.Fatalf("needle %q not found", needle)
	return 0, 0
}

func TestApplyMergeSelfTolerations(t *testing.T) {
	source := strings.Replace(validWorkerHCL,
		`  tool_ids      = ["tool_logs"]`,
		"  tool_ids      = [\"tool_logs\"]\n  tolerations   = [\"gpu\", \"canary\"]", 1)
	require.Contains(t, source, "tolerations")

	out := mergeWorkerForTest(t, source, `tolerations = concat(self.tolerations, ["extra"])`)
	require.Empty(t, out.Diagnostics, "%#v", out.Diagnostics)
	require.NotNil(t, out.Worker)
	require.Equal(t, []string{"canary", "extra", "gpu"}, out.Worker.Tolerations)
}

func TestApplyMergePartialTolerationsOverride(t *testing.T) {
	source := strings.Replace(validWorkerHCL,
		`  tool_ids      = ["tool_logs"]`,
		"  tool_ids      = [\"tool_logs\"]\n  tolerations   = [\"gpu\"]", 1)

	out := mergeWorkerForTest(t, source, `tolerations = ["canary"]`)
	require.Empty(t, out.Diagnostics, "%#v", out.Diagnostics)
	require.NotNil(t, out.Worker)
	require.Equal(t, []string{"canary"}, out.Worker.Tolerations)
}

func TestBuildSelfValueExposesMergeTolerations(t *testing.T) {
	self := buildSelfValue("merge", "m", nil, nil, &mergespec.Config{
		Strategy:    "rebase",
		Tolerations: []string{"gpu", "merge-node"},
	}, cty.NilVal)
	require.True(t, self.Type().HasAttribute("tolerations"))
	require.Equal(t, []string{"gpu", "merge-node"}, stringSlice(self.GetAttr("tolerations")))
}

func stringSlice(val cty.Value) []string {
	out := make([]string, 0, val.LengthInt())
	for it := val.ElementIterator(); it.Next(); {
		_, elem := it.Element()
		out = append(out, elem.AsString())
	}
	return out
}

func TestApplyEvalAndDiverge_ContextWindowRoundTrip(t *testing.T) {
	out := mergeWorkerForTest(t, validWorkerHCL, `
context_window           = 128000
auto_compact_token_limit = 115200
read_only_call_cap       = 40
qc {
  context_window           = 400000
  auto_compact_token_limit = 360000
}
`)
	require.Empty(t, out.Diagnostics)
	require.NotNil(t, out.Worker)
	require.Equal(t, int64(128000), out.Worker.ContextWindow)
	require.Equal(t, int64(115200), out.Worker.AutoCompactTokenLimit)
	require.Equal(t, 40, out.Worker.ReadOnlyCallCap)
	require.NotNil(t, out.Worker.QC)
	require.Equal(t, int64(400000), out.Worker.QC.ContextWindow)
	require.True(t, out.Worker.QC.ContextWindowSet)
	require.Equal(t, int64(360000), out.Worker.QC.AutoCompactTokenLimit)
	require.True(t, out.Worker.QC.AutoCompactTokenLimitSet)

	invalid := mergeWorkerForTest(t, validWorkerHCL, `
context_window           = 128000
auto_compact_token_limit = 130000
`)
	require.NotEmpty(t, invalid.Diagnostics)
	require.Nil(t, invalid.Worker)

	withWindow := mergeWorkerForTest(t, validWorkerHCL, `context_window = 128000`)
	require.Empty(t, withWindow.Diagnostics)
	selfOverride := mergeWorkerForTest(t, withWindow.MergedHCL, `context_window = self.context_window + 1000`)
	require.Empty(t, selfOverride.Diagnostics)
	require.NotNil(t, selfOverride.Worker)
	require.Equal(t, int64(129000), selfOverride.Worker.ContextWindow)

	positiveItem := workerspec.NamedWorkerItem{
		Name: "shard-1",
		Config: workerspec.Config{
			Model:                 "gpt-5",
			ContextWindow:         128000,
			AutoCompactTokenLimit: 115200,
			ReadOnlyCallCap:       40,
		},
		Value: cty.NilVal,
	}
	exported := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:    `dynamic_worker.fanout["shard-1"]`,
		Kind:        "dynamic_worker",
		ShortName:   "shard-1",
		DynamicItem: &positiveItem,
	})
	require.Empty(t, exported.Diagnostics)
	require.Contains(t, exported.HCL, "context_window")
	require.Contains(t, exported.HCL, "128000")
	require.Contains(t, exported.HCL, "auto_compact_token_limit")
	require.Contains(t, exported.HCL, "115200")
	require.Contains(t, exported.HCL, "read_only_call_cap")
	require.Contains(t, exported.HCL, "40")

	positiveQC := workerspec.NamedWorkerItem{
		Name: "shard-1",
		Config: workerspec.Config{
			Model: "gpt-5",
			QC: &workerspec.QCConfig{
				ContextWindow:            400000,
				ContextWindowSet:         true,
				AutoCompactTokenLimit:    360000,
				AutoCompactTokenLimitSet: true,
			},
		},
		Value: cty.ObjectVal(map[string]cty.Value{
			"qc": cty.ObjectVal(map[string]cty.Value{
				"context_window":           cty.NumberIntVal(400000),
				"auto_compact_token_limit": cty.NumberIntVal(360000),
			}),
		}),
	}
	exportedQC := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:    `dynamic_worker.fanout["shard-1"]`,
		Kind:        "dynamic_worker",
		ShortName:   "shard-1",
		DynamicItem: &positiveQC,
	})
	require.Empty(t, exportedQC.Diagnostics)
	require.Contains(t, exportedQC.HCL, "context_window")
	require.Contains(t, exportedQC.HCL, "400000")
	require.Contains(t, exportedQC.HCL, "auto_compact_token_limit")
	require.Contains(t, exportedQC.HCL, "360000")

	zeroItem := workerspec.NamedWorkerItem{
		Name:   "shard-0",
		Config: workerspec.Config{Model: "gpt-5"},
		Value:  cty.NilVal,
	}
	exportedZero := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:    `dynamic_worker.fanout["shard-0"]`,
		Kind:        "dynamic_worker",
		ShortName:   "shard-0",
		DynamicItem: &zeroItem,
	})
	require.Empty(t, exportedZero.Diagnostics)
	require.NotContains(t, exportedZero.HCL, "context_window")
	require.NotContains(t, exportedZero.HCL, "auto_compact_token_limit")
	require.NotContains(t, exportedZero.HCL, "read_only_call_cap")
}

func mergeEvalContextForTest(t *testing.T) *hcl.EvalContext {
	t.Helper()
	ctx := testEvalContext(t)
	workerValue := func(name string) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			"address":     cty.StringVal("worker." + name),
			"kind":        cty.StringVal("worker"),
			"name":        cty.StringVal(name),
			"url":         cty.StringVal("https://example.com/acme/repo.git"),
			"work_branch": cty.UnknownVal(cty.String),
			"commit_sha":  cty.UnknownVal(cty.String),
			"artifact":    cty.UnknownVal(cty.String),
		})
	}
	ctx.Variables["worker"] = cty.ObjectVal(map[string]cty.Value{
		"a": workerValue("a"),
		"b": workerValue("b"),
		"c": workerValue("c"),
	})
	return ctx
}

func applyMergeOverrideForTest(t *testing.T, original, override string) ApplyHCLOverrideResult {
	t.Helper()
	return ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "merge.integrate",
		Kind:        "merge",
		ShortName:   "integrate",
		OriginalHCL: original,
		Override:    override,
		Mode:        OverrideModeMerge,
		EvalCtx:     mergeEvalContextForTest(t),
	})
}

func TestApplyMergeMaxReworksOmittedAndExplicitPreservation(t *testing.T) {
	omitted := `
merge "integrate" {
  upstream = source.repo
  sources  = [worker.a, worker.b, worker.c]
}
`
	explicit := `
merge "integrate" {
  upstream    = source.repo
  sources     = [worker.a, worker.b, worker.c]
  max_reworks = 1
}
`
	out := applyMergeOverrideForTest(t, omitted, `strategy = "merge"`)
	require.Empty(t, out.Diagnostics, "%#v", out.Diagnostics)
	cfg := out.Merge
	require.NotNil(t, cfg)
	require.False(t, cfg.MaxReworksSet)
	require.Equal(t, 3, cfg.MaxReworks)
	require.NotContains(t, out.MergedHCL, "max_reworks")

	out = applyMergeOverrideForTest(t, omitted, `max_reworks = 0`)
	require.Empty(t, out.Diagnostics, "%#v", out.Diagnostics)
	cfg = out.Merge
	require.NotNil(t, cfg)
	require.True(t, cfg.MaxReworksSet)
	require.Equal(t, 0, cfg.MaxReworks)

	out = applyMergeOverrideForTest(t, explicit, `strategy = "squash"`)
	require.Empty(t, out.Diagnostics, "%#v", out.Diagnostics)
	cfg = out.Merge
	require.NotNil(t, cfg)
	require.True(t, cfg.MaxReworksSet)
	require.Equal(t, 1, cfg.MaxReworks)
	require.Contains(t, out.MergedHCL, "max_reworks = 1")

	out = applyMergeOverrideForTest(t, omitted, `max_reworks = 1`)
	require.Empty(t, out.Diagnostics, "%#v", out.Diagnostics)
	cfg = out.Merge
	require.NotNil(t, cfg)
	require.True(t, cfg.MaxReworksSet)
	require.Equal(t, 1, cfg.MaxReworks)

	out = applyMergeOverrideForTest(t, explicit, `max_reworks = null`)
	require.Empty(t, out.Diagnostics, "%#v", out.Diagnostics)
	cfg = out.Merge
	require.NotNil(t, cfg)
	require.False(t, cfg.MaxReworksSet, "null override must clear the explicit marker")
	require.Equal(t, 3, cfg.MaxReworks, "null override restores the omitted branch-count default")
}
