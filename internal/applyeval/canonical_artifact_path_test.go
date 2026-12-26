package applyeval_test

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func declaredArtifactWorkerConfig() cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"artifacts": cty.ObjectVal(map[string]cty.Value{
			"report": cty.ObjectVal(map[string]cty.Value{
				"name":        cty.StringVal("report"),
				"type":        cty.StringVal("file"),
				"path":        cty.StringVal("report.md"),
				"description": cty.StringVal(""),
				"required":    cty.BoolVal(false),
				"non_empty":   cty.BoolVal(false),
			}),
		}),
	})
}

func TestBuildEvalContextNormalizesLegacyPublishedArtifactPath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		containerPath string
		wantPath      string
	}{
		{"legacy path normalized", "/.sofa/artifacts/report.md", "/.sofa/rw/artifacts/report.md"},
		{"canonical path unchanged", "/.sofa/rw/artifacts/report.md", "/.sofa/rw/artifacts/report.md"},
		{"lookalike prefix unchanged", "/.sofa/artifacts-evil/report.md", "/.sofa/artifacts-evil/report.md"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			planned, err := plan.New(plan.Args{Nodes: []plan.NodeSpec{
				{Kind: "worker", Address: "worker.declared", Config: declaredArtifactWorkerConfig()},
				{Kind: "worker", Address: "worker.runtime", Config: cty.EmptyObjectVal},
			}})
			require.NoError(t, err)
			state := applyeval.RuntimeState{Workers: map[string]applyeval.WorkerRuntimeResult{
				"worker.declared": {Artifacts: map[string]applyeval.ArtifactRuntimeState{
					"report": {ID: "art-1", Name: "report", Type: "file", RelPath: "report.md", ContainerPath: tc.containerPath},
				}},
				"worker.runtime": {Artifacts: map[string]applyeval.ArtifactRuntimeState{
					"report": {ID: "art-1", Name: "report", Type: "file", RelPath: "report.md", ContainerPath: tc.containerPath},
				}},
			}}
			ctx, err := applyeval.BuildEvalContext(planned, state)
			require.NoError(t, err)
			for _, workerName := range []string{"declared", "runtime"} {
				art := ctx.Variables["worker"].GetAttr(workerName).GetAttr("artifact").GetAttr("report")
				assert.Equal(t, tc.wantPath, art.GetAttr("path").AsString(), workerName)
				assert.Equal(t, "art-1", art.GetAttr("id").AsString(), workerName)
				assert.Equal(t, "report.md", art.GetAttr("rel_path").AsString(), workerName)
			}
		})
	}
}
