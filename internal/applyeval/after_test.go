package applyeval_test

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/plan"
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
			wantErrSub: `must reference an action block, got kind "worker"`,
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
			applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "trap.human.approve"},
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
