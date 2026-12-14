package applyeval_test

import (
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/plan"
	trapspec "github.com/lonegunmanb/sofa/internal/trap/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// afterChainPlan builds a plan with an optional root context and the supplied nodes.
// It is intentionally separate from newActionTestPlan because these tests need to seed
// `var` values for conditional `after` expressions.
func afterChainPlan(t *testing.T, ctxVars map[string]cty.Value, nodes ...plan.NodeSpec) *plan.Plan {
	t.Helper()
	planned, err := plan.New(plan.Args{
		Directory:  t.TempDir(),
		BundlePath: "config",
		Nodes:      nodes,
		Context:    ctxVars,
	})
	require.NoError(t, err)
	return planned
}

func afterActionNode(address, actionType, name string, extra map[string]cty.Value) plan.NodeSpec {
	cfg := map[string]cty.Value{
		"type": cty.StringVal(actionType),
		"name": cty.StringVal(name),
	}
	for k, v := range extra {
		cfg[k] = v
	}
	return plan.NodeSpec{Address: address, Kind: "action", Config: cty.ObjectVal(cfg)}
}

func afterRef(kind, address string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"kind":    cty.StringVal(kind),
		"address": cty.StringVal(address),
	})
}

func afterTuple(refs ...cty.Value) cty.Value {
	if len(refs) == 0 {
		return cty.EmptyTupleVal
	}
	return cty.TupleVal(refs)
}

func afterWorkerHost(address string) applyeval.AfterHost {
	return applyeval.AfterHost{
		Node: plan.NodeSpec{Address: address, Kind: "worker", Config: cty.EmptyObjectVal},
	}
}

func TestEvalAfterChainConditionalExpansion(t *testing.T) {
	t.Parallel()

	planned := afterChainPlan(t, map[string]cty.Value{
		"var": cty.ObjectVal(map[string]cty.Value{"push": cty.BoolVal(true)}),
	},
		afterActionNode("action.github_pr.open", "github_pr", "open", nil),
		afterActionNode("action.tool.notify", "tool", "notify", nil),
	)

	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	host := afterWorkerHost("worker.build")
	host.AfterExpr = "var.push ? [action.tool.notify, action.github_pr.open] : []"

	steps, err := applyeval.EvalAfterChain(ctx, host)
	require.NoError(t, err)
	require.Len(t, steps, 2)
	assert.Equal(t, []applyeval.AfterStepSpec{
		{Index: 0, Kind: "action", Address: "action.tool.notify"},
		{Index: 1, Kind: "action", Address: "action.github_pr.open"},
	}, steps)

	plannedOff := afterChainPlan(t, map[string]cty.Value{
		"var": cty.ObjectVal(map[string]cty.Value{"push": cty.BoolVal(false)}),
	},
		afterActionNode("action.github_pr.open", "github_pr", "open", nil),
		afterActionNode("action.tool.notify", "tool", "notify", nil),
	)
	ctxOff, err := applyeval.BuildEvalContext(plannedOff, applyeval.RuntimeState{})
	require.NoError(t, err)

	steps, err = applyeval.EvalAfterChain(ctxOff, host)
	require.NoError(t, err)
	assert.Empty(t, steps)
}

func TestEvalAfterChainReadsDecodedWorkerMergeAndDynamicWorkerInstance(t *testing.T) {
	t.Parallel()

	t.Run("worker", func(t *testing.T) {
		t.Parallel()
		after := afterTuple(afterRef("action", "action.github_pr.open"))
		planned := afterChainPlan(t, nil,
			afterActionNode("action.github_pr.open", "github_pr", "open", nil),
			plan.NodeSpec{
				Address: "worker.build",
				Kind:    "worker",
				Config:  cty.ObjectVal(map[string]cty.Value{"after": after}),
			},
		)
		ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
		require.NoError(t, err)

		steps, err := applyeval.EvalAfterChain(ctx, applyeval.AfterHost{
			Node: nodeByAddress(t, planned, "worker.build"),
		})
		require.NoError(t, err)
		assert.Equal(t, []applyeval.AfterStepSpec{
			{Index: 0, Kind: "action", Address: "action.github_pr.open"},
		}, steps)
	})

	t.Run("merge", func(t *testing.T) {
		t.Parallel()
		after := afterTuple(afterRef("action", "action.github_pr.open"))
		planned := afterChainPlan(t, nil,
			afterActionNode("action.github_pr.open", "github_pr", "open", nil),
			plan.NodeSpec{
				Address: "merge.integrate",
				Kind:    "merge",
				Config:  cty.ObjectVal(map[string]cty.Value{"after": after}),
			},
		)
		ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
		require.NoError(t, err)

		steps, err := applyeval.EvalAfterChain(ctx, applyeval.AfterHost{
			Node: nodeByAddress(t, planned, "merge.integrate"),
		})
		require.NoError(t, err)
		assert.Equal(t, []applyeval.AfterStepSpec{
			{Index: 0, Kind: "action", Address: "action.github_pr.open"},
		}, steps)
	})

	t.Run("dynamic_worker instances", func(t *testing.T) {
		t.Parallel()
		blue := cty.ObjectVal(map[string]cty.Value{
			"name":  cty.StringVal("blue"),
			"after": afterTuple(afterRef("action", "action.tool.notify")),
		})
		green := cty.ObjectVal(map[string]cty.Value{
			"name":  cty.StringVal("green"),
			"after": cty.EmptyTupleVal,
		})
		planned := afterChainPlan(t, nil,
			afterActionNode("action.tool.notify", "tool", "notify", nil),
			plan.NodeSpec{
				Address: "dynamic_worker.fanout",
				Kind:    "dynamic_worker",
				Config:  cty.ObjectVal(map[string]cty.Value{"workers": cty.TupleVal([]cty.Value{blue, green})}),
			},
		)
		ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
		require.NoError(t, err)

		steps, err := applyeval.EvalAfterChain(ctx, applyeval.AfterHost{
			Node:     nodeByAddress(t, planned, "dynamic_worker.fanout"),
			Instance: "blue",
		})
		require.NoError(t, err)
		assert.Equal(t, []applyeval.AfterStepSpec{
			{Index: 0, Kind: "action", Address: "action.tool.notify"},
		}, steps)

		steps, err = applyeval.EvalAfterChain(ctx, applyeval.AfterHost{
			Node:     nodeByAddress(t, planned, "dynamic_worker.fanout"),
			Instance: "green",
		})
		require.NoError(t, err)
		assert.Empty(t, steps)
	})

	t.Run("absent after", func(t *testing.T) {
		t.Parallel()
		planned := afterChainPlan(t, nil,
			plan.NodeSpec{Address: "worker.build", Kind: "worker", Config: cty.EmptyObjectVal},
			plan.NodeSpec{
				Address: "merge.integrate",
				Kind:    "merge",
				Config:  cty.ObjectVal(map[string]cty.Value{"after": cty.NilVal}),
			},
		)
		ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
		require.NoError(t, err)

		steps, err := applyeval.EvalAfterChain(ctx, applyeval.AfterHost{Node: nodeByAddress(t, planned, "worker.build")})
		require.NoError(t, err)
		assert.Empty(t, steps)

		steps, err = applyeval.EvalAfterChain(ctx, applyeval.AfterHost{Node: nodeByAddress(t, planned, "merge.integrate")})
		require.NoError(t, err)
		assert.Empty(t, steps)
	})
}

func TestEvalAfterChainRejectsMalformedAndUnknown(t *testing.T) {
	t.Parallel()

	emptyCtxPlan := afterChainPlan(t, nil,
		afterActionNode("action.tool.notify", "tool", "notify", nil),
		afterTrapNode("trap.human.approve", "human", "approve", map[string]cty.Value{
			"prompt_expr": cty.StringVal(`"ok"`),
		}),
	)
	ctx, err := applyeval.BuildEvalContext(emptyCtxPlan, applyeval.RuntimeState{})
	require.NoError(t, err)

	workerWithAfter := func(after cty.Value) applyeval.AfterHost {
		return applyeval.AfterHost{
			Node: plan.NodeSpec{
				Address: "worker.build",
				Kind:    "worker",
				Config:  cty.ObjectVal(map[string]cty.Value{"after": after}),
			},
		}
	}

	cases := []struct {
		name       string
		host       applyeval.AfterHost
		wantErrSub string
	}{
		{
			name:       "unknown whole value",
			host:       workerWithAfter(cty.UnknownVal(cty.List(cty.DynamicPseudoType))),
			wantErrSub: "must be wholly known during apply",
		},
		{
			name:       "string value",
			host:       workerWithAfter(cty.StringVal("nope")),
			wantErrSub: "must be a list or tuple",
		},
		{
			name:       "element string",
			host:       workerWithAfter(afterTuple(cty.StringVal("nope"))),
			wantErrSub: "must be an action block reference, got string",
		},
		{
			name:       "element wrong kind",
			host:       workerWithAfter(afterTuple(afterRef("worker", "action.tool.notify"))),
			wantErrSub: `must reference an action or trap block, got kind "worker"`,
		},
		{
			name:       "trap kind with action address",
			host:       workerWithAfter(afterTuple(afterRef("trap", "action.tool.notify"))),
			wantErrSub: "has invalid trap address",
		},
		{
			name:       "action kind with trap address",
			host:       workerWithAfter(afterTuple(afterRef("action", "trap.human.review"))),
			wantErrSub: "has invalid action address",
		},
		{
			name:       "trap kind blank address",
			host:       workerWithAfter(afterTuple(afterRef("trap", ""))),
			wantErrSub: "has invalid trap address",
		},
		{
			name:       "trap kind address missing type label",
			host:       workerWithAfter(afterTuple(afterRef("trap", "trap.human"))),
			wantErrSub: "has invalid trap address",
		},
		{
			name:       "element blank address",
			host:       workerWithAfter(afterTuple(afterRef("action", ""))),
			wantErrSub: "has invalid action address",
		},
		{
			name:       "element address missing kind prefix",
			host:       workerWithAfter(afterTuple(afterRef("action", "github_pr.open"))),
			wantErrSub: "has invalid action address",
		},
		{
			name: "dynamic_worker without instance",
			host: applyeval.AfterHost{
				Node: plan.NodeSpec{
					Address: "dynamic_worker.fanout",
					Kind:    "dynamic_worker",
					Config: cty.ObjectVal(map[string]cty.Value{
						"workers": cty.TupleVal([]cty.Value{
							cty.ObjectVal(map[string]cty.Value{
								"name":  cty.StringVal("blue"),
								"after": cty.EmptyTupleVal,
							}),
						}),
					}),
				},
			},
			wantErrSub: "requires a workers instance name",
		},
		{
			name: "dynamic_worker unknown instance",
			host: applyeval.AfterHost{
				Node: plan.NodeSpec{
					Address: "dynamic_worker.fanout",
					Kind:    "dynamic_worker",
					Config: cty.ObjectVal(map[string]cty.Value{
						"workers": cty.TupleVal([]cty.Value{
							cty.ObjectVal(map[string]cty.Value{
								"name":  cty.StringVal("blue"),
								"after": cty.EmptyTupleVal,
							}),
						}),
					}),
				},
				Instance: "missing",
			},
			wantErrSub: `has no workers element "missing"`,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := applyeval.EvalAfterChain(ctx, tc.host)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErrSub)
		})
	}

	t.Run("accepts a trap step", func(t *testing.T) {
		t.Parallel()
		steps, err := applyeval.EvalAfterChain(ctx, workerWithAfter(afterTuple(afterRef("trap", "trap.human.approve"))))
		require.NoError(t, err)
		assert.Equal(t, []applyeval.AfterStepSpec{
			{Index: 0, Kind: "trap", Address: "trap.human.approve"},
		}, steps)
	})

	t.Run("unsupported host kind", func(t *testing.T) {
		t.Parallel()
		_, err := applyeval.EvalAfterChain(ctx, applyeval.AfterHost{
			Node: plan.NodeSpec{Address: "source.project", Kind: "source", Config: cty.EmptyObjectVal},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot host an after chain")
	})

	t.Run("nil context", func(t *testing.T) {
		t.Parallel()
		_, err := applyeval.EvalAfterChain(nil, afterWorkerHost("worker.build"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "eval context is nil")
	})
}

func TestCallerValueIncludesHostStateAndArtifacts(t *testing.T) {
	t.Parallel()

	done := "done"
	caller := applyeval.CallerState{
		Kind:       "worker",
		Name:       "build",
		URL:        "https://example.test/repo",
		WorkBranch: "sofa/build",
		CommitSHA:  "abc123",
		Result:     &done,
		Artifacts: map[string]applyeval.ArtifactRuntimeState{
			"dist": {ID: "artifact-1", Type: "dir", RelPath: "dist", ContainerPath: "/work/dist"},
		},
	}
	val := applyeval.CallerValue(caller)
	require.True(t, val.Type().IsObjectType())
	for _, attr := range []string{"kind", "name", "url", "work_branch", "commit_sha", "result", "artifact"} {
		assert.True(t, val.Type().HasAttribute(attr), "missing caller attribute %q", attr)
	}
	assert.Equal(t, "worker", val.GetAttr("kind").AsString())
	assert.Equal(t, "build", val.GetAttr("name").AsString())
	assert.Equal(t, "https://example.test/repo", val.GetAttr("url").AsString())
	assert.Equal(t, "sofa/build", val.GetAttr("work_branch").AsString())
	assert.Equal(t, "abc123", val.GetAttr("commit_sha").AsString())
	assert.Equal(t, "done", val.GetAttr("result").AsString())

	artifact := val.GetAttr("artifact")
	require.True(t, artifact.Type().IsObjectType())
	require.True(t, artifact.Type().HasAttribute("dist"))
	assert.Equal(t, "/work/dist", artifact.GetAttr("dist").GetAttr("path").AsString())

	empty := applyeval.CallerValue(applyeval.CallerState{Kind: "worker", Name: "build"})
	assert.True(t, empty.GetAttr("result").IsNull())
	assert.Equal(t, cty.String, empty.GetAttr("result").Type())
	emptyArtifact := empty.GetAttr("artifact")
	assert.True(t, emptyArtifact.Type().IsObjectType())
	assert.Equal(t, 0, emptyArtifact.LengthInt())
}

func TestCallerBuilders(t *testing.T) {
	t.Parallel()

	workerNode := plan.NodeSpec{
		Address: "worker.build",
		Kind:    "worker",
		Config:  cty.ObjectVal(map[string]cty.Value{"source_url": cty.StringVal("https://example.test/repo")}),
	}
	workerCaller := applyeval.WorkerCaller(workerNode, applyeval.WorkerRuntimeResult{
		WorkBranch: "sofa/build",
		CommitSHA:  "abc123",
	})
	assert.Equal(t, "worker", workerCaller.Kind)
	assert.Equal(t, "build", workerCaller.Name)
	assert.Equal(t, "https://example.test/repo", workerCaller.URL)
	assert.Equal(t, "sofa/build", workerCaller.WorkBranch)
	assert.Equal(t, "abc123", workerCaller.CommitSHA)

	dynamicNode := plan.NodeSpec{
		Address: "dynamic_worker.fanout",
		Kind:    "dynamic_worker",
		Config: cty.ObjectVal(map[string]cty.Value{
			"source_url": cty.StringVal("https://example.test/node"),
			"workers": cty.TupleVal([]cty.Value{
				cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal("blue")}),
			}),
		}),
	}
	dynamicCaller := applyeval.DynamicWorkerCaller(dynamicNode, "blue", applyeval.WorkerRuntimeResult{
		WorkBranch: "sofa/blue",
	})
	assert.Equal(t, "dynamic_worker", dynamicCaller.Kind)
	assert.Equal(t, "blue", dynamicCaller.Name)
	assert.Equal(t, "https://example.test/node", dynamicCaller.URL)
	assert.Equal(t, "sofa/blue", dynamicCaller.WorkBranch)

	dynamicWithOwnURL := plan.NodeSpec{
		Address: "dynamic_worker.fanout",
		Kind:    "dynamic_worker",
		Config: cty.ObjectVal(map[string]cty.Value{
			"source_url": cty.StringVal("https://example.test/node"),
			"workers": cty.TupleVal([]cty.Value{
				cty.ObjectVal(map[string]cty.Value{
					"name":       cty.StringVal("blue"),
					"source_url": cty.StringVal("https://example.test/blue"),
				}),
			}),
		}),
	}
	assert.Equal(t, "https://example.test/blue",
		applyeval.DynamicWorkerCaller(dynamicWithOwnURL, "blue", applyeval.WorkerRuntimeResult{}).URL)

	mergeCaller := applyeval.MergeCaller(plan.NodeSpec{
		Address: "merge.integrate",
		Kind:    "merge",
		Config:  cty.ObjectVal(map[string]cty.Value{"source_url": cty.StringVal("https://example.test/repo")}),
	}, applyeval.MergeRuntimeResult{WorkBranch: "sofa/integrate", CommitSHA: "def456"})
	assert.Equal(t, "merge", mergeCaller.Kind)
	assert.Equal(t, "integrate", mergeCaller.Name)
	assert.Equal(t, "https://example.test/repo", mergeCaller.URL)
	assert.Equal(t, "sofa/integrate", mergeCaller.WorkBranch)
	assert.Equal(t, "def456", mergeCaller.CommitSHA)
	assert.Nil(t, mergeCaller.Result)
	assert.Nil(t, mergeCaller.Artifacts)
}

func TestEvalAfterStepConfigInjectsCaller(t *testing.T) {
	t.Parallel()

	configExpr := "branch = caller.work_branch\nname = caller.name\nsha = caller.commit_sha\npath = caller.artifact.dist.path\n"
	planned := afterChainPlan(t, nil, afterActionNode("action.tool.notify", "tool", "notify", map[string]cty.Value{
		"has_config":  cty.True,
		"config_expr": cty.StringVal(configExpr),
	}))
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	out, err := applyeval.EvalAfterStepConfig(ctx, planned,
		applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.tool.notify"},
		applyeval.CallerState{
			Kind:       "worker",
			Name:       "build",
			WorkBranch: "sofa/build",
			CommitSHA:  "abc123",
			Artifacts: map[string]applyeval.ArtifactRuntimeState{
				"dist": {ID: "artifact-1", Type: "dir", RelPath: "dist", ContainerPath: "/work/dist"},
			},
		},
		nil,
	)
	require.NoError(t, err)
	assert.Equal(t, "sofa/build", out.GetAttr("branch").AsString())
	assert.Equal(t, "build", out.GetAttr("name").AsString())
	assert.Equal(t, "abc123", out.GetAttr("sha").AsString())
	assert.Equal(t, "/work/dist", out.GetAttr("path").AsString())
	assert.True(t, out.IsWhollyKnown())
}

func TestEvalAfterStepConfigInjectsPredecessorOutputs(t *testing.T) {
	t.Parallel()

	planned := afterChainPlan(t, nil,
		afterActionNode("action.github_pr.open", "github_pr", "open", nil),
		afterActionNode("action.tool.notify", "tool", "notify", map[string]cty.Value{
			"has_config":  cty.True,
			"config_expr": cty.StringVal("path = action.github_pr.open.pr_url\n"),
		}),
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	prOutput := cty.ObjectVal(map[string]cty.Value{
		"pr_number": cty.NumberIntVal(7),
		"pr_url":    cty.StringVal("https://example.test/pr/7"),
	})

	out, err := applyeval.EvalAfterStepConfig(ctx, planned,
		applyeval.AfterStepSpec{Index: 1, Kind: "action", Address: "action.tool.notify"},
		applyeval.CallerState{Kind: "worker", Name: "build"},
		[]applyeval.AfterStepOutput{{
			Step:   applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.github_pr.open"},
			Output: prOutput,
		}},
	)
	require.NoError(t, err)
	assert.Equal(t, "https://example.test/pr/7", out.GetAttr("path").AsString())
	assert.True(t, out.IsWhollyKnown())
}

func TestEvalAfterStepConfigIsolatesConcurrentInstances(t *testing.T) {
	t.Parallel()

	planned := afterChainPlan(t, nil,
		afterActionNode("action.github_pr.open", "github_pr", "open", nil),
		afterActionNode("action.tool.notify", "tool", "notify", map[string]cty.Value{
			"has_config":  cty.True,
			"config_expr": cty.StringVal("path = action.github_pr.open.pr_url\n"),
		}),
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	step := applyeval.AfterStepSpec{Index: 1, Kind: "action", Address: "action.tool.notify"}
	caller := applyeval.CallerState{Kind: "worker", Name: "build"}

	predecessor := func(url string) []applyeval.AfterStepOutput {
		return []applyeval.AfterStepOutput{{
			Step: applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.github_pr.open"},
			Output: cty.ObjectVal(map[string]cty.Value{
				"pr_number": cty.NumberIntVal(1),
				"pr_url":    cty.StringVal(url),
			}),
		}}
	}

	outA, err := applyeval.EvalAfterStepConfig(ctx, planned, step, caller, predecessor("https://example.test/pr/a"))
	require.NoError(t, err)
	assert.Equal(t, "https://example.test/pr/a", outA.GetAttr("path").AsString())

	outB, err := applyeval.EvalAfterStepConfig(ctx, planned, step, caller, predecessor("https://example.test/pr/b"))
	require.NoError(t, err)
	assert.Equal(t, "https://example.test/pr/b", outB.GetAttr("path").AsString())

	_, err = applyeval.EvalAfterStepConfig(ctx, planned, step, caller, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "config is not wholly known")

	parentAction := ctx.Variables["action"]
	require.NotEqual(t, cty.NilVal, parentAction)
	prURL := parentAction.GetAttr("github_pr").GetAttr("open").GetAttr("pr_url")
	assert.False(t, prURL.IsKnown(), "parent eval context must not be mutated")

	outA2, err := applyeval.EvalAfterStepConfig(ctx, planned, step, caller, predecessor("https://example.test/pr/a"))
	require.NoError(t, err)
	assert.Equal(t, "https://example.test/pr/a", outA2.GetAttr("path").AsString())
}

func TestEvalAfterStepConfigErrorsOnForwardPredecessorAndMissingNode(t *testing.T) {
	t.Parallel()

	planned := afterChainPlan(t, nil,
		afterActionNode("action.github_pr.open", "github_pr", "open", nil),
		afterActionNode("action.tool.notify", "tool", "notify", map[string]cty.Value{
			"has_config":  cty.True,
			"config_expr": cty.StringVal("path = action.github_pr.open.pr_url\n"),
		}),
		afterActionNode("action.tool.no_config", "tool", "no_config", nil),
		afterActionNode("action.tool.blank_config", "tool", "blank_config", map[string]cty.Value{
			"has_config":  cty.True,
			"config_expr": cty.StringVal("  \n"),
		}),
		plan.NodeSpec{Address: "worker.build", Kind: "worker", Config: cty.EmptyObjectVal},
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	t.Run("forward predecessor", func(t *testing.T) {
		t.Parallel()
		_, err := applyeval.EvalAfterStepConfig(ctx, planned,
			applyeval.AfterStepSpec{Index: 1, Kind: "action", Address: "action.tool.notify"},
			applyeval.CallerState{},
			[]applyeval.AfterStepOutput{{
				Step:   applyeval.AfterStepSpec{Index: 1, Kind: "action", Address: "action.github_pr.open"},
				Output: cty.EmptyObjectVal,
			}},
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "out-of-order predecessor")
	})

	t.Run("unknown node", func(t *testing.T) {
		t.Parallel()
		_, err := applyeval.EvalAfterStepConfig(ctx, planned,
			applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.tool.missing"},
			applyeval.CallerState{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not present in the plan")
	})

	t.Run("worker node", func(t *testing.T) {
		t.Parallel()
		_, err := applyeval.EvalAfterStepConfig(ctx, planned,
			applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "worker.build"},
			applyeval.CallerState{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is not an action block")
	})

	t.Run("no config", func(t *testing.T) {
		t.Parallel()
		out, err := applyeval.EvalAfterStepConfig(ctx, planned,
			applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.tool.no_config"},
			applyeval.CallerState{}, nil)
		require.NoError(t, err)
		assert.True(t, out.RawEquals(cty.EmptyObjectVal))
	})

	t.Run("blank config", func(t *testing.T) {
		t.Parallel()
		out, err := applyeval.EvalAfterStepConfig(ctx, planned,
			applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.tool.blank_config"},
			applyeval.CallerState{}, nil)
		require.NoError(t, err)
		assert.True(t, out.RawEquals(cty.EmptyObjectVal))
	})

	t.Run("unsupported step kind", func(t *testing.T) {
		t.Parallel()
		_, err := applyeval.EvalAfterStepConfig(ctx, planned,
			applyeval.AfterStepSpec{Index: 1, Kind: "worker", Address: "worker.build"},
			applyeval.CallerState{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is not supported")
	})

	t.Run("nil context", func(t *testing.T) {
		t.Parallel()
		_, err := applyeval.EvalAfterStepConfig(nil, planned,
			applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.tool.notify"},
			applyeval.CallerState{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "eval context is nil")
	})

	t.Run("nil plan", func(t *testing.T) {
		t.Parallel()
		_, err := applyeval.EvalAfterStepConfig(ctx, nil,
			applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.tool.notify"},
			applyeval.CallerState{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "plan is nil")
	})
}

func TestEvalAfterChainResolvesIndexedAddress(t *testing.T) {
	t.Parallel()

	after := afterTuple(afterRef("action", "action.tool.notify[blue]"))
	planned := afterChainPlan(t, nil,
		afterActionNode("action.tool.notify[blue]", "tool", "notify", nil),
		plan.NodeSpec{
			Address: "worker.build",
			Kind:    "worker",
			Config:  cty.ObjectVal(map[string]cty.Value{"after": after}),
		},
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	steps, err := applyeval.EvalAfterChain(ctx, applyeval.AfterHost{
		Node: nodeByAddress(t, planned, "worker.build"),
	})
	require.NoError(t, err)
	require.Len(t, steps, 1)
	assert.Equal(t, applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.tool.notify[blue]"}, steps[0])
}

func TestEvalAfterChainNormalizesMapStringElements(t *testing.T) {
	t.Parallel()

	mapElement := cty.MapVal(map[string]cty.Value{
		"kind":    cty.StringVal("action"),
		"address": cty.StringVal("action.tool.notify[blue]"),
	})
	after := cty.ListVal([]cty.Value{mapElement})

	planned := afterChainPlan(t, nil,
		afterActionNode("action.tool.notify[blue]", "tool", "notify", nil),
		plan.NodeSpec{
			Address: "worker.build",
			Kind:    "worker",
			Config:  cty.ObjectVal(map[string]cty.Value{"after": after}),
		},
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	steps, err := applyeval.EvalAfterChain(ctx, applyeval.AfterHost{
		Node: nodeByAddress(t, planned, "worker.build"),
	})
	require.NoError(t, err)
	require.Len(t, steps, 1)
	assert.Equal(t, "action.tool.notify[blue]", steps[0].Address)
}

func TestEvalAfterStepConfigInjectsIndexedPredecessor(t *testing.T) {
	t.Parallel()

	planned := afterChainPlan(t, nil,
		afterActionNode("action.tool.notify[blue]", "tool", "notify", nil),
		afterActionNode("action.tool.notify[green]", "tool", "notify", nil),
		afterActionNode("action.tool.check", "tool", "check", map[string]cty.Value{
			"has_config":  cty.True,
			"config_expr": cty.StringVal("res = action.tool.notify[\"blue\"].result\n"),
		}),
		afterActionNode("action.tool.check_sibling", "tool", "check_sibling", map[string]cty.Value{
			"has_config":  cty.True,
			"config_expr": cty.StringVal("res = action.tool.notify[\"green\"].result\n"),
		}),
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	predecessor := applyeval.AfterStepOutput{
		Step:   applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.tool.notify[blue]"},
		Output: cty.ObjectVal(map[string]cty.Value{"result": cty.StringVal("blue-result")}),
	}

	out, err := applyeval.EvalAfterStepConfig(ctx, planned,
		applyeval.AfterStepSpec{Index: 1, Kind: "action", Address: "action.tool.check"},
		applyeval.CallerState{Kind: "worker", Name: "build"},
		[]applyeval.AfterStepOutput{predecessor},
	)
	require.NoError(t, err)
	assert.Equal(t, "blue-result", out.GetAttr("res").AsString())
	assert.True(t, out.IsWhollyKnown())

	// A sibling instance key that was not injected must stay unknown, never leak.
	_, err = applyeval.EvalAfterStepConfig(ctx, planned,
		applyeval.AfterStepSpec{Index: 1, Kind: "action", Address: "action.tool.check_sibling"},
		applyeval.CallerState{Kind: "worker", Name: "build"},
		[]applyeval.AfterStepOutput{predecessor},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "config is not wholly known")

	// The parent eval context keeps the original unknown instance output.
	injected := ctx.Variables["action"].GetAttr("tool").GetAttr("notify").
		GetAttr("blue").GetAttr("result")
	assert.False(t, injected.IsKnown(), "parent eval context must not be mutated")
}

// afterTrapNode builds a planned trap node using the exact Config key names produced by
// internal/planner.encodeTrapConfig.
func afterTrapNode(address, trapType, name string, extra map[string]cty.Value) plan.NodeSpec {
	cfg := map[string]cty.Value{
		"address": cty.StringVal(address),
		"type":    cty.StringVal(trapType),
		"name":    cty.StringVal(name),
	}
	for k, v := range extra {
		cfg[k] = v
	}
	return plan.NodeSpec{Address: address, Kind: "trap", Config: cty.ObjectVal(cfg)}
}

func ctyObjectKeys(t *testing.T, val cty.Value) []string {
	t.Helper()
	require.True(t, val.Type().IsObjectType())
	keys := make([]string, 0, len(val.Type().AttributeTypes()))
	for k := range val.Type().AttributeTypes() {
		keys = append(keys, k)
	}
	return keys
}

// assertTrapObjectMatches compares a published trap object against the frozen
// trapspec.TrapConfig.Value() shape (which intentionally has no golden `id`).
func assertTrapObjectMatches(t *testing.T, got cty.Value, cfg trapspec.TrapConfig) {
	t.Helper()
	want := cfg.Value()
	require.True(t, got.Type().IsObjectType())
	assert.Truef(t, got.Type().Equals(want.Type()),
		"trap object keys mismatch\n got: %v\nwant: %v", ctyObjectKeys(t, got), ctyObjectKeys(t, want))
	for name, wantType := range want.Type().AttributeTypes() {
		gotVal := got.GetAttr(name)
		wantVal := want.GetAttr(name)
		assert.Equalf(t, wantType, gotVal.Type(), "trap key %q type", name)
		assert.Equalf(t, wantVal.IsKnown(), gotVal.IsKnown(), "trap key %q knownness", name)
		if wantVal.IsKnown() && !wantVal.IsNull() {
			assert.Truef(t, gotVal.RawEquals(wantVal), "trap key %q mismatch", name)
		}
	}
	assert.False(t, got.Type().HasAttribute("id"), "published trap must not carry golden's id")
	for _, key := range ctyObjectKeys(t, got) {
		assert.False(t, strings.HasSuffix(key, "_expr"), "published trap must not leak %q", key)
	}
}

func TestBuildEvalContextPublishesTrapValues(t *testing.T) {
	t.Parallel()

	planned := afterChainPlan(t, nil,
		afterTrapNode("trap.human.review", "human", "review", nil),
		afterTrapNode("trap.timer.bake", "timer", "bake", nil),
		afterTrapNode("trap.probe.health", "probe", "health", nil),
		afterTrapNode("trap.github_pr.gate", "github_pr", "gate", nil),
		afterTrapNode("trap.github_pr.known", "github_pr", "known", map[string]cty.Value{
			"pr_number": cty.NumberIntVal(42),
		}),
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	root := ctx.Variables["trap"]
	require.NotEqual(t, cty.NilVal, root)
	require.True(t, root.Type().IsObjectType())

	human := root.GetAttr("human").GetAttr("review")
	assert.True(t, human.GetAttr("outcome").Type().Equals(cty.String))
	assert.False(t, human.GetAttr("outcome").IsKnown())
	assert.False(t, human.GetAttr("feedback").IsKnown())
	assertTrapObjectMatches(t, human, trapspec.TrapConfig{Address: "trap.human.review", Type: "human", Name: "review"})

	timer := root.GetAttr("timer").GetAttr("bake")
	assert.False(t, timer.GetAttr("completed_at").IsKnown())
	assertTrapObjectMatches(t, timer, trapspec.TrapConfig{Address: "trap.timer.bake", Type: "timer", Name: "bake"})

	probe := root.GetAttr("probe").GetAttr("health")
	assert.False(t, probe.GetAttr("outcome").IsKnown())
	assert.False(t, probe.GetAttr("summary").IsKnown())
	assert.False(t, probe.GetAttr("payload").IsKnown())
	assertTrapObjectMatches(t, probe, trapspec.TrapConfig{Address: "trap.probe.health", Type: "probe", Name: "health"})

	gate := root.GetAttr("github_pr").GetAttr("gate")
	assert.False(t, gate.GetAttr("pr_number").IsKnown())
	assertTrapObjectMatches(t, gate, trapspec.TrapConfig{Address: "trap.github_pr.gate", Type: "github_pr", Name: "gate"})

	known := root.GetAttr("github_pr").GetAttr("known")
	assert.Equal(t, "42", known.GetAttr("pr_number").AsBigFloat().Text('f', 0))
	assertTrapObjectMatches(t, known, trapspec.TrapConfig{
		Address: "trap.github_pr.known", Type: "github_pr", Name: "known", PRNumber: cty.NumberIntVal(42),
	})

	noTrapPlan := afterChainPlan(t, nil, afterActionNode("action.tool.notify", "tool", "notify", nil))
	noTrapCtx, err := applyeval.BuildEvalContext(noTrapPlan, applyeval.RuntimeState{})
	require.NoError(t, err)
	assert.True(t, noTrapCtx.Variables["trap"].RawEquals(cty.EmptyObjectVal))
}

func TestBuildEvalContextPublishesTrapForEachInstances(t *testing.T) {
	t.Parallel()

	planned := afterChainPlan(t, nil,
		afterTrapNode("trap.human.review[blue]", "human", "review", nil),
		afterTrapNode("trap.human.review[green]", "human", "review", nil),
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	review := ctx.Variables["trap"].GetAttr("human").GetAttr("review")
	require.True(t, review.Type().IsObjectType())
	require.True(t, review.Type().HasAttribute("blue"))
	require.True(t, review.Type().HasAttribute("green"))

	assert.Equal(t, "trap.human.review[blue]", review.GetAttr("blue").GetAttr("address").AsString())
	assert.Equal(t, "trap.human.review[green]", review.GetAttr("green").GetAttr("address").AsString())
	assert.False(t, review.GetAttr("blue").GetAttr("outcome").IsKnown())
	assert.False(t, review.GetAttr("green").GetAttr("outcome").IsKnown())
}

func TestEvalAfterChainAcceptsMixedTrapAndActionSteps(t *testing.T) {
	t.Parallel()

	after := afterTuple(
		afterRef("trap", "trap.human.review"),
		afterRef("action", "action.github_pr.open"),
		afterRef("trap", "trap.timer.bake"),
	)
	planned := afterChainPlan(t, nil,
		afterTrapNode("trap.human.review", "human", "review", nil),
		afterActionNode("action.github_pr.open", "github_pr", "open", nil),
		afterTrapNode("trap.timer.bake", "timer", "bake", nil),
		plan.NodeSpec{
			Address: "worker.build",
			Kind:    "worker",
			Config:  cty.ObjectVal(map[string]cty.Value{"after": after}),
		},
		plan.NodeSpec{
			Address: "merge.integrate",
			Kind:    "merge",
			Config:  cty.ObjectVal(map[string]cty.Value{"after": after}),
		},
		plan.NodeSpec{
			Address: "dynamic_worker.fanout",
			Kind:    "dynamic_worker",
			Config: cty.ObjectVal(map[string]cty.Value{"workers": cty.TupleVal([]cty.Value{
				cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal("blue"), "after": after}),
			})}),
		},
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	want := []applyeval.AfterStepSpec{
		{Index: 0, Kind: "trap", Address: "trap.human.review"},
		{Index: 1, Kind: "action", Address: "action.github_pr.open"},
		{Index: 2, Kind: "trap", Address: "trap.timer.bake"},
	}

	steps, err := applyeval.EvalAfterChain(ctx, applyeval.AfterHost{
		Node: nodeByAddress(t, planned, "worker.build"),
	})
	require.NoError(t, err)
	assert.Equal(t, want, steps)

	steps, err = applyeval.EvalAfterChain(ctx, applyeval.AfterHost{
		Node: nodeByAddress(t, planned, "merge.integrate"),
	})
	require.NoError(t, err)
	assert.Equal(t, want, steps)

	steps, err = applyeval.EvalAfterChain(ctx, applyeval.AfterHost{
		Node:     nodeByAddress(t, planned, "dynamic_worker.fanout"),
		Instance: "blue",
	})
	require.NoError(t, err)
	assert.Equal(t, want, steps)
}

func TestEvalAfterStepConfigEvaluatesHumanTrap(t *testing.T) {
	t.Parallel()

	planned := afterChainPlan(t, nil,
		afterActionNode("action.git_push.push", "git_push", "push", nil),
		afterTrapNode("trap.human.review", "human", "review", map[string]cty.Value{
			"prompt_expr":    cty.StringVal(`"Review ${caller.commit_sha} / ${action.git_push.push.commit_sha}"`),
			"prompt":         cty.UnknownVal(cty.String),
			"bind_sha_expr":  cty.StringVal("caller.commit_sha"),
			"artifacts_expr": cty.StringVal(`[{name = "diff", path = "out.diff"}]`),
		}),
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	predecessors := []applyeval.AfterStepOutput{{
		Step: applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.git_push.push"},
		Output: cty.ObjectVal(map[string]cty.Value{
			"url":        cty.StringVal("https://example.test/repo"),
			"ref":        cty.StringVal("sofa/build"),
			"commit_sha": cty.StringVal("def456"),
		}),
	}}

	out, err := applyeval.EvalAfterStepConfig(ctx, planned,
		applyeval.AfterStepSpec{Index: 1, Kind: "trap", Address: "trap.human.review"},
		applyeval.CallerState{Kind: "worker", Name: "build", CommitSHA: "abc123"},
		predecessors,
	)
	require.NoError(t, err)
	assert.Equal(t, "Review abc123 / def456", out.GetAttr("prompt").AsString())
	assert.Equal(t, "abc123", out.GetAttr("bind_sha").AsString())

	artifacts := out.GetAttr("artifacts")
	require.True(t, artifacts.CanIterateElements())
	require.Equal(t, 1, artifacts.LengthInt())
	elem := artifacts.Index(cty.NumberIntVal(0))
	assert.Equal(t, "diff", elem.GetAttr("name").AsString())
	assert.Equal(t, "out.diff", elem.GetAttr("path").AsString())
	assert.True(t, out.IsWhollyKnown())

	injected := ctx.Variables["action"].GetAttr("git_push").GetAttr("push").GetAttr("commit_sha")
	assert.False(t, injected.IsKnown(), "parent eval context must not be mutated")
}

func TestEvalAfterStepConfigInjectsTrapPredecessorIntoActionAndTrapSteps(t *testing.T) {
	t.Parallel()

	planned := afterChainPlan(t, nil,
		afterTrapNode("trap.human.review", "human", "review", nil),
		afterActionNode("action.tool.notify", "tool", "notify", map[string]cty.Value{
			"has_config":  cty.True,
			"config_expr": cty.StringVal("outcome = trap.human.review.outcome\n"),
		}),
		afterTrapNode("trap.human.second", "human", "second", map[string]cty.Value{
			"prompt_expr": cty.StringVal("trap.human.review.feedback"),
		}),
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	predecessor := applyeval.AfterStepOutput{
		Step: applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "trap.human.review"},
		Output: cty.ObjectVal(map[string]cty.Value{
			"address":  cty.StringVal("trap.human.review"),
			"kind":     cty.StringVal("trap"),
			"type":     cty.StringVal("human"),
			"name":     cty.StringVal("review"),
			"outcome":  cty.StringVal("approve"),
			"feedback": cty.StringVal("lgtm"),
		}),
	}

	actionOut, err := applyeval.EvalAfterStepConfig(ctx, planned,
		applyeval.AfterStepSpec{Index: 1, Kind: "action", Address: "action.tool.notify"},
		applyeval.CallerState{Kind: "worker", Name: "build"},
		[]applyeval.AfterStepOutput{predecessor},
	)
	require.NoError(t, err)
	assert.Equal(t, "approve", actionOut.GetAttr("outcome").AsString())

	trapOut, err := applyeval.EvalAfterStepConfig(ctx, planned,
		applyeval.AfterStepSpec{Index: 2, Kind: "trap", Address: "trap.human.second"},
		applyeval.CallerState{Kind: "worker", Name: "build"},
		[]applyeval.AfterStepOutput{predecessor},
	)
	require.NoError(t, err)
	assert.Equal(t, "lgtm", trapOut.GetAttr("prompt").AsString())
}

func TestEvalAfterStepConfigTrapErrors(t *testing.T) {
	t.Parallel()

	planned := afterChainPlan(t, nil,
		afterTrapNode("trap.human.review", "human", "review", map[string]cty.Value{
			"prompt_expr": cty.StringVal(`"ok"`),
		}),
		afterTrapNode("trap.human.blank", "human", "blank", map[string]cty.Value{
			"prompt": cty.StringVal(""),
		}),
		afterTrapNode("trap.human.unknown_prompt", "human", "unknown_prompt", map[string]cty.Value{
			"prompt_expr": cty.StringVal("trap.human.review.outcome"),
		}),
		afterTrapNode("trap.human.no_artifacts", "human", "no_artifacts", map[string]cty.Value{
			"prompt_expr":    cty.StringVal(`"ok"`),
			"artifacts_expr": cty.StringVal("  \n"),
		}),
		afterTrapNode("trap.timer.bake", "timer", "bake", nil),
		afterActionNode("action.tool.notify", "tool", "notify", nil),
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	t.Run("missing trap node", func(t *testing.T) {
		t.Parallel()
		_, err := applyeval.EvalAfterStepConfig(ctx, planned,
			applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "trap.human.missing"},
			applyeval.CallerState{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not present in the plan")
	})

	t.Run("trap address but action step", func(t *testing.T) {
		t.Parallel()
		_, err := applyeval.EvalAfterStepConfig(ctx, planned,
			applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "trap.human.review"},
			applyeval.CallerState{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is not an action block")
	})

	t.Run("action address but trap step", func(t *testing.T) {
		t.Parallel()
		_, err := applyeval.EvalAfterStepConfig(ctx, planned,
			applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "action.tool.notify"},
			applyeval.CallerState{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is not a trap block")
	})

	t.Run("forward predecessor", func(t *testing.T) {
		t.Parallel()
		_, err := applyeval.EvalAfterStepConfig(ctx, planned,
			applyeval.AfterStepSpec{Index: 1, Kind: "trap", Address: "trap.human.review"},
			applyeval.CallerState{},
			[]applyeval.AfterStepOutput{{
				Step:   applyeval.AfterStepSpec{Index: 1, Kind: "trap", Address: "trap.human.review"},
				Output: cty.EmptyObjectVal,
			}},
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "out-of-order predecessor")
	})

	t.Run("blank prompt", func(t *testing.T) {
		t.Parallel()
		_, err := applyeval.EvalAfterStepConfig(ctx, planned,
			applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "trap.human.blank"},
			applyeval.CallerState{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "prompt is not a known non-empty string")
	})

	t.Run("unknown prompt", func(t *testing.T) {
		t.Parallel()
		_, err := applyeval.EvalAfterStepConfig(ctx, planned,
			applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "trap.human.unknown_prompt"},
			applyeval.CallerState{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "prompt is not a known non-empty string")
	})

	t.Run("blank artifacts yields empty tuple", func(t *testing.T) {
		t.Parallel()
		out, err := applyeval.EvalAfterStepConfig(ctx, planned,
			applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "trap.human.no_artifacts"},
			applyeval.CallerState{}, nil)
		require.NoError(t, err)
		assert.True(t, out.GetAttr("artifacts").RawEquals(cty.EmptyTupleVal))
		assert.True(t, out.GetAttr("bind_sha").IsNull())
		assert.Equal(t, cty.String, out.GetAttr("bind_sha").Type())
	})

	t.Run("timer metadata only", func(t *testing.T) {
		t.Parallel()
		out, err := applyeval.EvalAfterStepConfig(ctx, planned,
			applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "trap.timer.bake"},
			applyeval.CallerState{}, nil)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"address", "kind", "type", "name"}, ctyObjectKeys(t, out))
		assert.Equal(t, "timer", out.GetAttr("type").AsString())
		assert.False(t, out.Type().HasAttribute("prompt"))
	})
}

func TestEvalAfterStepConfigTrapPredecessorIsolation(t *testing.T) {
	t.Parallel()

	planned := afterChainPlan(t, nil,
		afterTrapNode("trap.human.review", "human", "review", nil),
		afterTrapNode("trap.human.second", "human", "second", map[string]cty.Value{
			"prompt_expr": cty.StringVal("trap.human.review.feedback"),
		}),
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	step := applyeval.AfterStepSpec{Index: 1, Kind: "trap", Address: "trap.human.second"}
	predecessor := func(feedback string) []applyeval.AfterStepOutput {
		return []applyeval.AfterStepOutput{{
			Step: applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "trap.human.review"},
			Output: cty.ObjectVal(map[string]cty.Value{
				"address":  cty.StringVal("trap.human.review"),
				"kind":     cty.StringVal("trap"),
				"type":     cty.StringVal("human"),
				"name":     cty.StringVal("review"),
				"outcome":  cty.StringVal("approve"),
				"feedback": cty.StringVal(feedback),
			}),
		}}
	}

	outA, err := applyeval.EvalAfterStepConfig(ctx, planned, step, applyeval.CallerState{}, predecessor("lgtm-a"))
	require.NoError(t, err)
	assert.Equal(t, "lgtm-a", outA.GetAttr("prompt").AsString())

	outB, err := applyeval.EvalAfterStepConfig(ctx, planned, step, applyeval.CallerState{}, predecessor("lgtm-b"))
	require.NoError(t, err)
	assert.Equal(t, "lgtm-b", outB.GetAttr("prompt").AsString())

	injected := ctx.Variables["trap"].GetAttr("human").GetAttr("review").GetAttr("feedback")
	assert.False(t, injected.IsKnown(), "parent eval context must not be mutated")

	_, err = applyeval.EvalAfterStepConfig(ctx, planned, step, applyeval.CallerState{}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "prompt is not a known non-empty string")
}

// afterProbeTrapNode builds a planned `trap "probe"` node carrying both static plan-time values
// and the deferred `*_expr` attributes EvalPollTrapConfig must evaluate.
func afterProbeTrapNode(extra map[string]cty.Value) plan.NodeSpec {
	return afterTrapNode("trap.probe.gate", "probe", "gate", extra)
}

func TestEvalPollTrapConfigEvaluatesProbeInputAndCopiesStatics(t *testing.T) {
	t.Parallel()

	probeNode := afterProbeTrapNode(map[string]cty.Value{
		"tool":     cty.StringVal("checker"),
		"sandbox":  afterRef("sandbox", "sandbox.local"),
		"env_refs": cty.ObjectVal(map[string]cty.Value{"GITHUB_TOKEN": cty.StringVal("GITHUB_TOKEN")}),
		"pass_on":  cty.ListVal([]cty.Value{cty.StringVal("ready"), cty.StringVal("merged")}),
		"input_expr": cty.StringVal(
			`{sha = caller.commit_sha, pushed = action.git_push.push.commit_sha}`,
		),
		"poll_interval_nanoseconds": cty.NumberIntVal(int64(90 * time.Second)),
		"timeout_nanoseconds":       cty.NumberIntVal(int64(10 * time.Minute)),
		"checks_fail_fast":          cty.True,
		"reworks": cty.ListVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
			"name":            cty.StringVal("retry"),
			"on":              cty.ListVal([]cty.Value{cty.StringVal("changes_requested")}),
			"target":          cty.StringVal("caller"),
			"max_reworks":     cty.NumberIntVal(2),
			"max_reworks_set": cty.True,
		})}),
	})
	planned := afterChainPlan(t, nil,
		afterActionNode("action.git_push.push", "git_push", "push", nil),
		probeNode,
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	predecessors := []applyeval.AfterStepOutput{{
		Step: applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.git_push.push"},
		Output: cty.ObjectVal(map[string]cty.Value{
			"commit_sha": cty.StringVal("def456"),
		}),
	}}

	cfg, err := applyeval.EvalPollTrapConfig(ctx, applyeval.PollTrapEvalInput{
		Planned:      probeNode,
		Step:         applyeval.AfterStepSpec{Index: 1, Kind: "trap", Address: "trap.probe.gate"},
		Caller:       applyeval.CallerState{Kind: "worker", Name: "build", CommitSHA: "abc123"},
		Predecessors: predecessors,
	})
	require.NoError(t, err)

	assert.Equal(t, "trap.probe.gate", cfg.Address)
	assert.Equal(t, "probe", cfg.Type)
	assert.Equal(t, "gate", cfg.Name)
	assert.Equal(t, "checker", cfg.Tool)
	assert.Equal(t, map[string]string{"GITHUB_TOKEN": "GITHUB_TOKEN"}, cfg.EnvRefs)
	assert.Equal(t, []string{"ready", "merged"}, cfg.PassOn)
	assert.True(t, cfg.ChecksFailFast)
	require.NotNil(t, cfg.PollInterval)
	assert.Equal(t, 90*time.Second, *cfg.PollInterval)
	require.NotNil(t, cfg.Timeout)
	assert.Equal(t, 10*time.Minute, *cfg.Timeout)
	require.Len(t, cfg.Reworks, 1)
	assert.Equal(t, "retry", cfg.Reworks[0].Name)
	assert.True(t, cfg.Reworks[0].MaxReworksSet)
	assert.Equal(t, 2, cfg.Reworks[0].MaxReworks)

	require.True(t, cfg.Sandbox.Type().IsObjectType())
	assert.Equal(t, "sandbox.local", cfg.Sandbox.GetAttr("address").AsString())

	require.True(t, cfg.Input.IsWhollyKnown())
	assert.Equal(t, "abc123", cfg.Input.GetAttr("sha").AsString())
	assert.Equal(t, "def456", cfg.Input.GetAttr("pushed").AsString())
}

func TestEvalPollTrapConfigRejectsNonObjectInput(t *testing.T) {
	t.Parallel()

	planned := afterChainPlan(t, nil,
		afterProbeTrapNode(map[string]cty.Value{
			"tool":       cty.StringVal("checker"),
			"input_expr": cty.StringVal(`"not-an-object"`),
		}),
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	_, err = applyeval.EvalPollTrapConfig(ctx, applyeval.PollTrapEvalInput{
		Planned: afterProbeTrapNode(map[string]cty.Value{
			"tool":       cty.StringVal("checker"),
			"input_expr": cty.StringVal(`"not-an-object"`),
		}),
		Step:   applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "trap.probe.gate"},
		Caller: applyeval.CallerState{Kind: "worker", Name: "build"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must evaluate to an object")
	assert.Contains(t, err.Error(), "trap.probe.gate")
}

func TestEvalPollTrapConfigRejectsUnknownSourceExpr(t *testing.T) {
	t.Parallel()

	planned := afterChainPlan(t, nil,
		afterProbeTrapNode(map[string]cty.Value{
			"tool":        cty.StringVal("checker"),
			"source_expr": cty.StringVal(`caller.artifacts.diff`),
		}),
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	_, err = applyeval.EvalPollTrapConfig(ctx, applyeval.PollTrapEvalInput{
		Planned: afterProbeTrapNode(map[string]cty.Value{
			"tool":        cty.StringVal("checker"),
			"source_expr": cty.StringVal(`caller.artifacts.diff`),
		}),
		Step:   applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "trap.probe.gate"},
		Caller: applyeval.CallerState{Kind: "worker", Name: "build"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "trap.probe.gate")
}

// TestEvalTrapStepPublishedShapeUnchanged pins the `trap.<type>.<name>` object published by
// evalTrapStep: adding EvalPollTrapConfig must not widen or rename a single attribute.
func TestEvalTrapStepPublishedShapeUnchanged(t *testing.T) {
	t.Parallel()

	probeNode := afterProbeTrapNode(map[string]cty.Value{
		"tool":    cty.StringVal("checker"),
		"sandbox": afterRef("sandbox", "sandbox.local"),
		"pass_on": cty.ListVal([]cty.Value{cty.StringVal("ready")}),
	})
	planned := afterChainPlan(t, nil, probeNode)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	published, err := applyeval.EvalAfterStepConfig(ctx, planned,
		applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "trap.probe.gate"},
		applyeval.CallerState{Kind: "worker", Name: "build", CommitSHA: "abc123"}, nil)
	require.NoError(t, err)

	require.True(t, published.Type().IsObjectType())
	names := make([]string, 0, len(published.Type().AttributeTypes()))
	for name := range published.Type().AttributeTypes() {
		names = append(names, name)
	}
	sort.Strings(names)
	assert.Equal(t, []string{"address", "kind", "name", "type"}, names,
		"a non-human trap publishes exactly the frozen 051 object shape")
	assert.Equal(t, "trap.probe.gate", published.GetAttr("address").AsString())
	assert.Equal(t, "probe", published.GetAttr("type").AsString())
	assert.Equal(t, "gate", published.GetAttr("name").AsString())
	assert.Equal(t, "trap", published.GetAttr("kind").AsString())
}

func afterTolerationList(tokens ...string) cty.Value {
	if len(tokens) == 0 {
		return cty.ListValEmpty(cty.String)
	}
	vals := make([]cty.Value, len(tokens))
	for i, token := range tokens {
		vals[i] = cty.StringVal(token)
	}
	return cty.ListVal(vals)
}

func TestEvalAfterActionTolerationsStaticAndPredecessorDerived(t *testing.T) {
	t.Parallel()

	pushNode := afterActionNode("action.git_push.push", "git_push", "push", map[string]cty.Value{
		"tolerations":      afterTolerationList("canary", "upgrading"),
		"tolerations_expr": cty.StringVal(`["canary", "upgrading"]`),
	})
	prNode := afterActionNode("action.github_pr.open", "github_pr", "open", map[string]cty.Value{
		"tolerations":      cty.ListValEmpty(cty.String),
		"tolerations_expr": cty.StringVal(`action.git_push.push.tolerations`),
	})
	planned := afterChainPlan(t, nil, pushNode, prNode)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	static, err := applyeval.EvalAfterActionTolerations(ctx, planned,
		applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.git_push.push"},
		applyeval.CallerState{Kind: "worker", Name: "build"}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"canary", "upgrading"}, static)

	predecessors := []applyeval.AfterStepOutput{{
		Step: applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.git_push.push"},
		Output: cty.ObjectVal(map[string]cty.Value{
			"tolerations": afterTolerationList("upgrading", "canary", "upgrading"),
		}),
	}}
	dynamic, err := applyeval.EvalAfterActionTolerations(ctx, planned,
		applyeval.AfterStepSpec{Index: 1, Kind: "action", Address: "action.github_pr.open"},
		applyeval.CallerState{Kind: "worker", Name: "build"}, predecessors)
	require.NoError(t, err)
	assert.Equal(t, []string{"canary", "upgrading"}, dynamic, "apply-time tolerations must be normalised")
}

func TestEvalAfterActionTolerationsRejectsInvalidApplyTimeToken(t *testing.T) {
	t.Parallel()

	node := afterActionNode("action.github_pr.open", "github_pr", "open", map[string]cty.Value{
		"tolerations":      cty.ListValEmpty(cty.String),
		"tolerations_expr": cty.StringVal(`action.git_push.push.tolerations`),
	})
	planned := afterChainPlan(t, nil,
		afterActionNode("action.git_push.push", "git_push", "push", nil),
		node,
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	predecessors := []applyeval.AfterStepOutput{{
		Step: applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.git_push.push"},
		Output: cty.ObjectVal(map[string]cty.Value{
			"tolerations": afterTolerationList("has space"),
		}),
	}}
	_, err = applyeval.EvalAfterActionTolerations(ctx, planned,
		applyeval.AfterStepSpec{Index: 1, Kind: "action", Address: "action.github_pr.open"},
		applyeval.CallerState{Kind: "worker", Name: "build"}, predecessors)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tolerations")
}

func TestEvalPollTrapTolerationsStaticAndCallerDerived(t *testing.T) {
	t.Parallel()

	probeNode := afterProbeTrapNode(map[string]cty.Value{
		"tool":             cty.StringVal("checker"),
		"tolerations":      afterTolerationList("canary"),
		"tolerations_expr": cty.StringVal(`["canary"]`),
	})
	prNode := afterTrapNode("trap.github_pr.land", "github_pr", "land", map[string]cty.Value{
		"tolerations":      cty.ListValEmpty(cty.String),
		"tolerations_expr": cty.StringVal(`jsondecode(caller.result).probe_tolerations`),
	})
	planned := afterChainPlan(t, nil, probeNode, prNode)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	static, err := applyeval.EvalPollTrapTolerations(ctx, planned,
		applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "trap.probe.gate"},
		applyeval.CallerState{Kind: "worker", Name: "build"}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"canary"}, static)

	callerResult := `{"probe_tolerations": ["upgrading", "canary"]}`
	dynamic, err := applyeval.EvalPollTrapTolerations(ctx, planned,
		applyeval.AfterStepSpec{Index: 1, Kind: "trap", Address: "trap.github_pr.land"},
		applyeval.CallerState{Kind: "worker", Name: "build", Result: &callerResult}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"canary", "upgrading"}, dynamic)

	_, err = applyeval.EvalPollTrapTolerations(ctx, planned,
		applyeval.AfterStepSpec{Index: 1, Kind: "trap", Address: "trap.github_pr.land"},
		applyeval.CallerState{Kind: "worker", Name: "build"}, nil)
	require.Error(t, err, "an unknown caller result must fail closed at apply time")
}

func TestEvalPollTrapTolerationsRejectsNonListValue(t *testing.T) {
	t.Parallel()

	node := afterProbeTrapNode(map[string]cty.Value{
		"tool":             cty.StringVal("checker"),
		"tolerations":      cty.ListValEmpty(cty.String),
		"tolerations_expr": cty.StringVal(`"canary"`),
	})
	planned := afterChainPlan(t, nil, node)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	_, err = applyeval.EvalPollTrapTolerations(ctx, planned,
		applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "trap.probe.gate"},
		applyeval.CallerState{Kind: "worker", Name: "build"}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a list of strings")
}

func TestEvalTolerationsAcrossBlueprintChain(t *testing.T) {
	t.Parallel()

	decideNode := afterActionNode("action.tool.decide_target", "tool", "decide_target", map[string]cty.Value{
		"tolerations":      cty.ListValEmpty(cty.String),
		"tolerations_expr": cty.StringVal(`[]`),
	})
	pushNode := afterActionNode("action.git_push.push_branch", "git_push", "push_branch", map[string]cty.Value{
		"tolerations":      cty.ListValEmpty(cty.String),
		"tolerations_expr": cty.StringVal(`action.tool.decide_target.target_taints`),
	})
	probeNode := afterTrapNode("trap.probe.smoke", "probe", "smoke", map[string]cty.Value{
		"tolerations":      cty.ListValEmpty(cty.String),
		"tolerations_expr": cty.StringVal(`jsondecode(caller.result).probe_tolerations`),
	})
	planned := afterChainPlan(t, nil, decideNode, pushNode, probeNode)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	decidePredecessor := applyeval.AfterStepOutput{
		Step: applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.tool.decide_target"},
		Output: cty.ObjectVal(map[string]cty.Value{
			"target_taints": cty.ListVal([]cty.Value{
				cty.StringVal("upgrading"),
				cty.StringVal("canary"),
				cty.StringVal("upgrading"),
			}),
		}),
	}
	pushTolerations, err := applyeval.EvalAfterActionTolerations(ctx, planned,
		applyeval.AfterStepSpec{Index: 1, Kind: "action", Address: "action.git_push.push_branch"},
		applyeval.CallerState{Kind: "worker", Name: "build"}, []applyeval.AfterStepOutput{decidePredecessor})
	require.NoError(t, err)
	assert.Equal(t, []string{"canary", "upgrading"}, pushTolerations)

	pushPredecessor := applyeval.AfterStepOutput{
		Step: applyeval.AfterStepSpec{Index: 1, Kind: "action", Address: "action.git_push.push_branch"},
		Output: cty.ObjectVal(map[string]cty.Value{
			"commit_sha": cty.StringVal("def456"),
		}),
	}
	callerResult := `{"probe_tolerations": ["gpu", "canary"]}`
	probeTolerations, err := applyeval.EvalPollTrapTolerations(ctx, planned,
		applyeval.AfterStepSpec{Index: 2, Kind: "trap", Address: "trap.probe.smoke"},
		applyeval.CallerState{Kind: "worker", Name: "build", Result: &callerResult},
		[]applyeval.AfterStepOutput{decidePredecessor, pushPredecessor})
	require.NoError(t, err)
	assert.Equal(t, []string{"canary", "gpu"}, probeTolerations)

	invalidPredecessor := applyeval.AfterStepOutput{
		Step: applyeval.AfterStepSpec{Index: 0, Kind: "action", Address: "action.tool.decide_target"},
		Output: cty.ObjectVal(map[string]cty.Value{
			"target_taints": cty.ListVal([]cty.Value{cty.StringVal("bad taint!")}),
		}),
	}
	_, err = applyeval.EvalAfterActionTolerations(ctx, planned,
		applyeval.AfterStepSpec{Index: 1, Kind: "action", Address: "action.git_push.push_branch"},
		applyeval.CallerState{Kind: "worker", Name: "build"}, []applyeval.AfterStepOutput{invalidPredecessor})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid taint/toleration token")
}
