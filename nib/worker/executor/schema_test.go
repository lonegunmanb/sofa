package executor_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/require"
)

type schemaSource struct {
	executor.TaskExecutor
	schemas []executor.ExecutorSchema
}

func (s *schemaSource) ExecutorSchemas() []executor.ExecutorSchema { return s.schemas }

func schemaFixture(service, name, display string) executor.ExecutorSchema {
	return executor.ExecutorSchema{Service: service, Executor: name, DisplayName: display, Version: "v1",
		TaskKinds: []executor.TaskKindSchema{{Kind: "job", DisplayName: "Job",
			PayloadSchema: json.RawMessage(`{"type":"object"}`),
			Stages:        []executor.StageDefinition{{ID: "run", Label: "Run", Color: "#112233"}},
			Capabilities:  executor.TaskCapabilities{Pause: true},
		}},
	}
}

func mutateSchemaSnapshot(schemas []executor.ExecutorSchema) {
	schemas[0].DisplayName = "changed executor"
	k := &schemas[0].TaskKinds[0]
	k.DisplayName = "changed kind"
	k.Stages[0].Label = "changed stage"
	k.PayloadSchema[0] = '['
	k.Capabilities.Pause = false
}

func TestCloneExecutorSchemasDeepCopy(t *testing.T) {
	source := []executor.ExecutorSchema{schemaFixture("alpha", "a", "First"), {Executor: "no kinds"}}
	want := []executor.ExecutorSchema{schemaFixture("alpha", "a", "First"), {Executor: "no kinds"}}
	got := executor.CloneExecutorSchemas(source)
	require.Equal(t, want, got)
	mutateSchemaSnapshot(got)
	require.Equal(t, want, source)
	got = executor.CloneExecutorSchemas(source)
	mutateSchemaSnapshot(source)
	require.Equal(t, want, got)
	require.Empty(t, executor.CloneExecutorSchemas(nil))
}

func TestBuiltinExecutorSchemaAggregation(t *testing.T) {
	registry := executor.NewBuiltinExecutor()
	alpha := &schemaSource{schemas: []executor.ExecutorSchema{schemaFixture("alpha", "a", "A")}}
	zeta := &schemaSource{schemas: []executor.ExecutorSchema{
		schemaFixture(" zeta ", " z ", "Z"), schemaFixture("alpha", "z", "Z in alpha"),
		schemaFixture("zeta", "z", "duplicate"), schemaFixture(" 	", "z", "blank service"),
		schemaFixture("alpha", "a", "wrong executor"),
	}}
	require.NoError(t, registry.Register("z", zeta))
	require.NoError(t, registry.Register("a", alpha))
	require.NoError(t, registry.Register("plain", &schemaRoute{route: "plain"}))
	require.Equal(t, []string{"a", "plain", "z"}, registry.SupportedExecutors())
	provider, ok := any(registry).(executor.SchemaProvider)
	require.True(t, ok, "builtin must implement SchemaProvider")
	want := []executor.ExecutorSchema{schemaFixture("alpha", "a", "A"), schemaFixture("alpha", "z", "Z in alpha"), schemaFixture("zeta", "z", "Z")}
	got := provider.ExecutorSchemas()
	require.Equal(t, want, got)
	mutateSchemaSnapshot(got)
	require.Equal(t, want[:1], alpha.schemas)
	require.Equal(t, want, provider.ExecutorSchemas())
	require.Equal(t, " zeta ", zeta.schemas[0].Service, "discovery must not normalize source objects in place")
	require.Equal(t, " z ", zeta.schemas[0].Executor)
}

type schemaRoute struct{ route string }

func (s *schemaRoute) Execute(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
	return executor.Outcome{ErrorMessage: s.route}, nil
}

type retainedSchemaRegistry struct {
	*executor.BuiltinExecutor
	schemas []executor.ExecutorSchema
}

// ExecutorSchemas deliberately returns the same storage on every read.
func (r *retainedSchemaRegistry) ExecutorSchemas() []executor.ExecutorSchema { return r.schemas }

func TestCompositeExecutorSchemaSnapshotOwnership(t *testing.T) {
	source := &retainedSchemaRegistry{
		BuiltinExecutor: executor.NewBuiltinExecutor(),
		schemas:         []executor.ExecutorSchema{schemaFixture("alpha", "job", "Job")},
	}
	route := &schemaRoute{route: "job"}
	require.NoError(t, source.Register("job", route))
	c := executor.NewCompositeExecutor(source)
	owner, found := c.Lookup("job")
	require.True(t, found)
	require.Same(t, route, owner)
	want := []executor.ExecutorSchema{schemaFixture("alpha", "job", "Job")}
	require.Equal(t, want, source.ExecutorSchemas())
	provider, ok := any(c).(executor.SchemaProvider)
	require.True(t, ok, "composite must implement SchemaProvider")
	got := provider.ExecutorSchemas()
	require.Equal(t, want, got)
	mutateSchemaSnapshot(got)
	require.Equal(t, want, source.ExecutorSchemas(), "composite result aliases the child registry")
	require.Equal(t, want, provider.ExecutorSchemas(), "composite result aliases a subsequent snapshot")
}

func TestCompositeExecutorSchemaExcludesRetiredExecutor(t *testing.T) {
	source := &retainedSchemaRegistry{
		BuiltinExecutor: executor.NewBuiltinExecutor(),
		schemas: []executor.ExecutorSchema{
			schemaFixture("alpha", "live", "Live"),
			schemaFixture("alpha", "retired", "Retired"),
		},
	}
	require.NoError(t, source.Register("live", &schemaRoute{route: "live"}))
	composite := executor.NewCompositeExecutor(source)
	_, ok := composite.Lookup("retired")
	require.False(t, ok, "retired executor must not be routable")
	provider, ok := any(composite).(executor.SchemaProvider)
	require.True(t, ok, "composite must implement SchemaProvider")
	require.Equal(t, []executor.ExecutorSchema{schemaFixture("alpha", "live", "Live")}, provider.ExecutorSchemas())
}

func TestCompositeExecutorSchemaAdversarial(t *testing.T) {
	// Probe 1: compare schema ownership to Lookup and Execute, then reverse source order.
	// Probe 2: collide on an executor name using distinct service keys; also test a silent owner.
	// Probe 3: mutate a snapshot and reread; also see TestCompositeExecutorSchemaSnapshotOwnership.
	// Probe 4: N/A (aggregation has no I/O or persisted writes).
	// Probe 5: construct the real composite and builtins with optional providers.
	first, last := executor.NewBuiltinExecutor(), executor.NewBuiltinExecutor()
	owner := &schemaSource{TaskExecutor: &schemaRoute{route: "builtin"}, schemas: []executor.ExecutorSchema{schemaFixture("nib", "sandbox.container", "Built in")}}
	shadow := &schemaSource{TaskExecutor: &schemaRoute{route: "external"}, schemas: []executor.ExecutorSchema{schemaFixture("external", "sandbox.container", "Shadow")}}
	require.NoError(t, first.Register("sandbox.container", owner))
	require.NoError(t, last.Register("sandbox.container", shadow))
	require.NoError(t, first.Register("silent", &schemaRoute{route: "silent"}))
	require.NoError(t, last.Register("silent", &schemaSource{schemas: []executor.ExecutorSchema{schemaFixture("external", "silent", "Silent shadow")}}))
	require.NoError(t, last.Register("job", &schemaSource{schemas: []executor.ExecutorSchema{schemaFixture("alpha", "job", "Job")}}))
	for _, tc := range []struct {
		name, route string
		left, right *executor.BuiltinExecutor
		owner       *schemaSource
		want        []executor.ExecutorSchema
	}{
		{"builtin first", "builtin", first, last, owner, []executor.ExecutorSchema{schemaFixture("alpha", "job", "Job"), schemaFixture("nib", "sandbox.container", "Built in")}},
		{"external first", "external", last, first, shadow, []executor.ExecutorSchema{schemaFixture("alpha", "job", "Job"), schemaFixture("external", "sandbox.container", "Shadow"), schemaFixture("external", "silent", "Silent shadow")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := executor.NewCompositeExecutor(tc.left, tc.right)
			gotOwner, found := c.Lookup("sandbox.container")
			require.True(t, found)
			require.Same(t, tc.owner, gotOwner)
			out, err := c.Execute(t.Context(), executor.AssignedTask{Spec: model.TaskSpec{Executor: "sandbox.container"}}, nil)
			require.NoError(t, err)
			require.Equal(t, tc.route, out.ErrorMessage)
			provider, ok := any(c).(executor.SchemaProvider)
			require.True(t, ok, "composite must implement SchemaProvider")
			got := provider.ExecutorSchemas()
			require.Equal(t, tc.want, got)
			mutateSchemaSnapshot(got)
			require.Equal(t, tc.want, provider.ExecutorSchemas())
		})
	}
}
