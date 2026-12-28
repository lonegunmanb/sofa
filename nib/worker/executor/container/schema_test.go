package container

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/require"
)

func TestContainerExecutorSchemaMatchesPayloadAndStageWire(t *testing.T) {
	for _, tc := range []struct {
		mode, label string
		ready       bool
		status      model.TaskStatus
		stages      []string
	}{
		{"oneshot", "One-Shot Job", false, model.TaskStatusSucceeded, []string{"prepare", "pull", "run", "collect_outputs"}},
		{"service", "Long-Running Service", true, model.TaskStatusFailed, []string{"prepare", "pull", "run"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			exec := New()
			task, rt := setup(t, withFields(`"mode":"`+tc.mode+`","working_dir":"/app"`))
			events := &eventSpy{}
			rt.events = events
			out, err := exec.Execute(t.Context(), task, rt)
			require.NoError(t, err)
			require.Equal(t, tc.status, out.Status)
			var emitted []string
			for _, event := range events.snapshot() {
				if event.Type == "nib.task.stage" {
					var stage stageWire
					require.NoError(t, json.Unmarshal(event.Payload, &stage))
					if stage.Status == "running" {
						emitted = append(emitted, stage.ID)
					}
				}
			}
			require.Equal(t, tc.stages, emitted)
			payloads := containerCatalogPayloadCases(tc.mode)
			t.Run("Slice 287 decoder", func(t *testing.T) {
				assertContainerDecoderPayloads(t, payloads)
			})
			provider, ok := any(exec).(executor.SchemaProvider)
			require.True(t, ok, "container must implement SchemaProvider")
			schemas := provider.ExecutorSchemas()
			require.Len(t, schemas, 1)
			schema := schemas[0]
			require.Equal(t, [4]string{"nib", "sandbox.container", "Container Sandbox", "v1"}, [4]string{schema.Service, schema.Executor, schema.DisplayName, schema.Version})
			require.Len(t, schema.TaskKinds, 2)
			var kinds []string
			for _, kind := range schema.TaskKinds {
				kinds = append(kinds, kind.Kind)
				if kind.Kind == tc.mode {
					require.Equal(t, tc.label, kind.DisplayName)
					require.Equal(t, tc.ready, kind.Capabilities.Readiness)
					assertContainerCatalogStages(t, kind.Stages, emitted)
					assertContainerCatalogPayload(t, kind.PayloadSchema, payloads)
				}
			}
			require.ElementsMatch(t, []string{"oneshot", "service"}, kinds)
		})
	}
}

func assertContainerCatalogStages(t *testing.T, stages []executor.StageDefinition, want []string) {
	t.Helper()
	var ids []string
	for _, stage := range stages {
		ids = append(ids, stage.ID)
		require.NotEmpty(t, strings.TrimSpace(stage.Label), stage.ID)
	}
	require.Equal(t, want, ids)
}

func assertContainerCatalogPayload(t *testing.T, raw json.RawMessage, payloads []containerCatalogPayloadCase) {
	t.Helper()
	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal(raw, &schema))
	require.Equal(t, "https://json-schema.org/draft/2020-12/schema", schema.Schema)
	require.Equal(t, "object", schema.Type)
	require.ElementsMatch(t, []string{"image", "command"}, schema.Required)
	var fields []string
	for _, field := range reflect.VisibleFields(reflect.TypeFor[ContainerTaskPayload]()) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		fields = append(fields, name)
	}
	var properties []string
	for name := range schema.Properties {
		properties = append(properties, name)
	}
	require.ElementsMatch(t, fields, properties)
	resolved, err := schema.Resolve(nil)
	require.NoError(t, err)
	for _, tc := range payloads {
		t.Run(tc.name, func(t *testing.T) {
			var value any
			require.NoError(t, json.Unmarshal([]byte(tc.raw), &value))
			err := resolved.Validate(value)
			if tc.decoderError != "" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

type containerCatalogPayloadCase struct {
	name, raw, decoderError string
}

func containerCatalogPayloadCases(mode string) []containerCatalogPayloadCase {
	const populated = `
        "runtime":"docker","driver":"runc","args":["--verbose"],"env":{"MODE":"prod"},
        "working_dir":"/app","network":"bridge","expose_ports":[8080],"grace_seconds":15,
        "readiness_probe":{"command":["check"],"interval_seconds":7},
        "output_paths":[{"name":"report","rel_path":"report.txt"}]`
	inMode := func(fields string) string { return withFields(`"mode":"` + mode + `",` + fields) }
	return []containerCatalogPayloadCase{
		{"all fields", inMode(populated), ""},
		{"missing command", `{"image":"busybox"}`, "command is required"},
		{"missing image", `{"command":["work"]}`, "image is required"},
		{"unknown field", inMode(`"not_a_payload_field":true`), `unknown field "not_a_payload_field"`},
		{"working_dir is a number", inMode(`"working_dir":42`), "working_dir"},
		{"output_paths is a string", inMode(`"output_paths":"report.txt"`), "output_paths"},
		{"env is an array", inMode(`"env":["MODE=prod"]`), "env"},
		{"readiness_probe is a string", inMode(`"readiness_probe":"check"`), "readiness_probe"},
		{"unknown probe field", inMode(`"readiness_probe":{"command":["check"],"interval_seconds":7,"unexpected":true}`), `unknown field "unexpected"`},
		{"output missing rel_path", inMode(`"output_paths":[{"name":"report"}]`), "relative path must not be empty"},
	}
}

func assertContainerDecoderPayloads(t *testing.T, payloads []containerCatalogPayloadCase) {
	t.Helper()
	for _, tc := range payloads {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodePayload(json.RawMessage(tc.raw))
			if tc.decoderError != "" {
				require.ErrorContains(t, err, tc.decoderError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestContainerCatalogPayloadParityWithDecoder(t *testing.T) {
	for _, kind := range New().(executor.SchemaProvider).ExecutorSchemas()[0].TaskKinds {
		t.Run(kind.Kind, func(t *testing.T) {
			resolved := resolveContainerSchema(t, kind.PayloadSchema)
			for _, tc := range []struct {
				name, fields string
			}{
				{"explicit grace default", `"grace_seconds":0`},
				{"explicit grace null", `"grace_seconds":null`},
				{"negative grace", `"grace_seconds":-1`},
				{"probe interval zero", `"readiness_probe":{"command":["check"],"interval_seconds":0}`},
				{"probe timeout zero", `"readiness_probe":{"command":["check"],"timeout_seconds":0}`},
				{"probe success threshold zero", `"readiness_probe":{"command":["check"],"success_threshold":0}`},
				{"probe failure threshold zero", `"readiness_probe":{"command":["check"],"failure_threshold":0}`},
				{"probe all defaults", `"readiness_probe":{"command":["check"],"interval_seconds":0,"timeout_seconds":0,"success_threshold":0,"failure_threshold":0}`},
				{"null optional probe", `"readiness_probe":null`},
				{"relative working directory", `"working_dir":"app"`},
				{"parent working directory", `"working_dir":"/app/../other"`},
				{"unclean working directory", `"working_dir":"/app/"`},
				{"absolute working directory", `"working_dir":"/app"`},
				{"null working directory", `"working_dir":null`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					raw := `{"image":"busybox","command":["work"],"mode":"` + kind.Kind + `",` + tc.fields + `}`
					var value any
					require.NoError(t, json.Unmarshal([]byte(raw), &value))
					_, decoderErr := decodePayload(json.RawMessage(raw))
					schemaErr := resolved.Validate(value)
					require.Equal(t, decoderErr == nil, schemaErr == nil,
						"decoder=%v; catalog=%v", decoderErr, schemaErr)
				})
			}
			for _, tc := range []struct {
				name, fields string
				wantAccepted bool
			}{
				{"absolute working directory accepted", `"working_dir":"/app"`, true},
				{"relative working directory rejected", `"working_dir":"app"`, false},
				{"zero grace accepted", `"grace_seconds":0`, true},
				{"zero probe settings accepted", `"readiness_probe":{"command":["check"],"interval_seconds":0,"timeout_seconds":0,"success_threshold":0,"failure_threshold":0}`, true},
				{"null probe accepted", `"readiness_probe":null`, true},
				{"null working directory accepted", `"working_dir":null`, true},
				{"negative grace rejected", `"grace_seconds":-1`, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					raw := `{"image":"busybox","command":["work"],"mode":"` + kind.Kind + `",` + tc.fields + `}`
					var value any
					require.NoError(t, json.Unmarshal([]byte(raw), &value))
					require.Equal(t, tc.wantAccepted, resolved.Validate(value) == nil)
					_, decoderErr := decodePayload(json.RawMessage(raw))
					require.Equal(t, tc.wantAccepted, decoderErr == nil)
				})
			}
		})
	}
}

func TestContainerCatalogKindStageParity(t *testing.T) {
	schemas := New().(executor.SchemaProvider).ExecutorSchemas()[0].TaskKinds
	for _, kind := range schemas {
		t.Run(kind.Kind, func(t *testing.T) {
			resolved := resolveContainerSchema(t, kind.PayloadSchema)
			for _, tc := range []struct {
				name, raw    string
				wantAccepted bool
			}{
				{"mode omitted", `{"image":"busybox","command":["work"]}`, kind.Kind == "oneshot"},
				{"explicit oneshot", `{"image":"busybox","command":["work"],"mode":"oneshot"}`, kind.Kind == "oneshot"},
				{"explicit service", `{"image":"busybox","command":["work"],"mode":"service"}`, kind.Kind == "service"},
				{"null mode", `{"image":"busybox","command":["work"],"mode":null}`, kind.Kind == "oneshot"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var value any
					require.NoError(t, json.Unmarshal([]byte(tc.raw), &value))
					schemaErr := resolved.Validate(value)
					require.Equal(t, tc.wantAccepted, schemaErr == nil, "schema error: %v", schemaErr)
					if schemaErr != nil {
						return
					}
					task, rt := setup(t, tc.raw)
					task.Spec.TaskKind = kind.Kind
					events := &eventSpy{}
					rt.events = events
					_, err := New().Execute(t.Context(), task, rt)
					require.NoError(t, err)
					var actual []string
					for _, event := range events.snapshot() {
						if event.Type != "nib.task.stage" {
							continue
						}
						var stage stageWire
						require.NoError(t, json.Unmarshal(event.Payload, &stage))
						if stage.Status == "running" {
							actual = append(actual, stage.ID)
						}
					}
					assertContainerCatalogStages(t, kind.Stages, actual)
					if kind.Kind == "oneshot" {
						require.Contains(t, actual, "collect_outputs")
					} else {
						require.NotContains(t, actual, "collect_outputs")
					}
				})
			}
		})
	}
}

func resolveContainerSchema(t *testing.T, raw json.RawMessage) *jsonschema.Resolved {
	t.Helper()
	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal(raw, &schema))
	resolved, err := schema.Resolve(nil)
	require.NoError(t, err)
	return resolved
}
