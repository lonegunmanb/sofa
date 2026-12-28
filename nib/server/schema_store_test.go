package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
)

var (
	_ client.StageDefinition  = StageDefinition{}
	_ client.TaskCapabilities = TaskCapabilities{}
	_ client.TaskKindSchema   = TaskKindSchema{}
	_ client.ExecutorSchema   = ExecutorSchema{}
	_ client.CatalogResponse  = CatalogResponse{}
)

func TestCatalogResponseWireContract(t *testing.T) {
	updatedAt := time.Date(2026, 5, 1, 7, 0, 0, 0, time.UTC)
	t.Run("populated fields", func(t *testing.T) {
		schema := schemaFixture("team", "worker")
		schema.UpdatedAt = updatedAt
		raw, err := json.Marshal(client.CatalogResponse{Schemas: []client.ExecutorSchema{schema}})
		require.NoError(t, err)
		require.JSONEq(t, `{
		  "schemas": [{
		    "service": "team", "executor": "worker", "display_name": "Batch executor",
		    "version": "1.0", "updated_at": "2026-05-01T07:00:00Z",
		    "task_kinds": [{
		      "kind": "batch:job/v1", "display_name": "Batch job",
		      "description": "Run a job", "icon": "job-icon_v1.0",
		      "payload_schema": {"type": "object"},
		      "stages": [{"id": "job:start", "label": "Starting", "color": "#0088ff"}],
		      "capabilities": {"checkpoint": true, "pause": false, "decision": false, "live_query": true, "readiness": false}
		    }]
		  }]
		}`, string(raw))
	})
	t.Run("empty optional fields are omitted", func(t *testing.T) {
		schema := client.ExecutorSchema{
			Service: "team", Executor: "worker", DisplayName: "Worker", UpdatedAt: updatedAt,
			TaskKinds: []client.TaskKindSchema{
				{Kind: "bare", DisplayName: "Bare", PayloadSchema: json.RawMessage{}, Stages: []client.StageDefinition{}},
				{Kind: "staged", DisplayName: "Staged", Stages: []client.StageDefinition{{ID: "start", Label: "Start"}}},
			},
		}
		raw, err := json.Marshal(client.CatalogResponse{Schemas: []client.ExecutorSchema{schema}})
		require.NoError(t, err)
		require.JSONEq(t, `{
		  "schemas": [{
		    "service": "team", "executor": "worker", "display_name": "Worker", "updated_at": "2026-05-01T07:00:00Z",
		    "task_kinds": [
		      {"kind": "bare", "display_name": "Bare",
		       "capabilities": {"checkpoint": false, "pause": false, "decision": false, "live_query": false, "readiness": false}},
		      {"kind": "staged", "display_name": "Staged", "stages": [{"id": "start", "label": "Start"}],
		       "capabilities": {"checkpoint": false, "pause": false, "decision": false, "live_query": false, "readiness": false}}
		    ]
		  }]
		}`, string(raw))
	})
}

func TestSchemaStoreAdversarialParity(t *testing.T) {
	// Probe 1: concurrent Put, Get, and List; Close after the operations complete.
	// Probe 2: composite key collisions, eviction to capacity, and Dapr byte limits.
	// Probe 3: file reopen after a subsequent update and Dapr wire observations.
	// Probe 4: rejected upsert, failed file replacement, and Dapr retry cancellation.
	// Probe 5: public constructors, real file snapshots, and the Dapr SDK state seam.
	backends := []struct {
		name string
		open func(*testing.T, SchemaStoreConfig) SchemaStore
	}{
		{"memory", func(_ *testing.T, cfg SchemaStoreConfig) SchemaStore { return NewMemorySchemaStore(cfg) }},
		{"file", func(t *testing.T, cfg SchemaStoreConfig) SchemaStore {
			store, err := NewFileSchemaStore(filepath.Join(t.TempDir(), "schemas.json"), cfg)
			require.NoError(t, err)
			return store
		}},
		{"dapr", func(_ *testing.T, cfg SchemaStoreConfig) SchemaStore {
			return NewDaprSchemaStore(&schemaStateSpy{}, cfg)
		}},
	}
	cases := []struct {
		name       string
		maxSchemas int
		run        func(*testing.T, SchemaStore, *time.Time)
	}{
		{"CRUD and clock", 0, testSchemaCRUD},
		{"validation", 0, testSchemaValidation},
		{"valid boundaries", 0, testSchemaValidBoundaries},
		{"tab in version is rejected", 0, testSchemaVersionTab},
		{"raw payload size before normalization", 0, testSchemaRawPayloadBoundary},
		{"copy isolation", 0, testSchemaCopyIsolation},
		{"eviction priority and tie breaks", 4, testSchemaEviction},
		{"eviction rejects timestamp pinning", 2, testSchemaClockEviction},
		{"single slot protects current even against builtin", 1, testSchemaSingleSlot},
		{"concurrent siblings", 0, testSchemaConcurrentSiblings},
	}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					now := schemaTestTime()
					store := backend.open(t, SchemaStoreConfig{MaxSchemas: tc.maxSchemas, Clock: func() time.Time { return now }})
					tc.run(t, useTestSchemaStore(t, store), &now)
				})
			}
		})
	}
}

func useTestSchemaStore(t *testing.T, store SchemaStore) SchemaStore {
	t.Helper()
	require.NotNil(t, store)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func schemaTestTime() time.Time {
	return time.Date(2026, 5, 1, 8, 0, 0, 0, time.FixedZone("test offset", 3600))
}

func schemaFixture(service, executor string) client.ExecutorSchema {
	return client.ExecutorSchema{
		Service: service, Executor: executor, DisplayName: "Batch executor", Version: "1.0",
		TaskKinds: []client.TaskKindSchema{{
			Kind: "batch:job/v1", DisplayName: "Batch job", Description: "Run a job", Icon: "job-icon_v1.0",
			PayloadSchema: json.RawMessage(`{"type":"object"}`),
			Stages:        []client.StageDefinition{{ID: "job:start", Label: "Starting", Color: "#0088ff"}},
			Capabilities:  client.TaskCapabilities{Checkpoint: true, LiveQuery: true},
		}},
	}
}

func putTestSchema(t *testing.T, store SchemaStore, schema client.ExecutorSchema) client.ExecutorSchema {
	t.Helper()
	got, err := store.Put(t.Context(), schema)
	require.NoError(t, err)
	return got
}

func getTestSchema(t *testing.T, store SchemaStore, service, executor string) client.ExecutorSchema {
	t.Helper()
	got, found, err := store.Get(t.Context(), service, executor)
	require.NoError(t, err)
	require.True(t, found, "missing schema %s/%s", service, executor)
	return got
}

func requireMissingTestSchema(t *testing.T, store SchemaStore, service, executor string) {
	t.Helper()
	_, found, err := store.Get(t.Context(), service, executor)
	require.NoError(t, err)
	require.False(t, found, "unexpected schema %s/%s", service, executor)
}

func listTestSchemas(t *testing.T, store SchemaStore) []client.ExecutorSchema {
	t.Helper()
	got, err := store.List(t.Context())
	require.NoError(t, err)
	require.NotNil(t, got, "empty catalog must be a non-nil slice")
	return got
}

func schemaKeys(schemas []client.ExecutorSchema) []string {
	keys := make([]string, 0, len(schemas))
	for _, schema := range schemas {
		keys = append(keys, schema.Service+"/"+schema.Executor)
	}
	return keys
}

func testSchemaCRUD(t *testing.T, store SchemaStore, now *time.Time) {
	requireMissingTestSchema(t, store, "zeta", "shared")
	require.Empty(t, listTestSchemas(t, store))
	// The same executor across services and the same service across executors must coexist.
	zeta := schemaFixture("zeta", "shared")
	zeta.UpdatedAt = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	first := putTestSchema(t, store, zeta)
	zeta.UpdatedAt = now.UTC()
	require.Equal(t, zeta, first)
	require.Same(t, time.UTC, first.UpdatedAt.Location())
	alphaShared := putTestSchema(t, store, schemaFixture("alpha", "shared"))
	alphaOther := putTestSchema(t, store, schemaFixture("alpha", "other"))
	require.Equal(t, []client.ExecutorSchema{alphaOther, alphaShared, first}, listTestSchemas(t, store))

	*now = now.Add(time.Minute)
	update := schemaFixture("alpha", "shared")
	update.DisplayName, update.Version = "Replacement", "2.0"
	update.TaskKinds[0].Kind = "replacement"
	update.UpdatedAt = now.Add(-time.Hour)
	got := putTestSchema(t, store, update)
	update.UpdatedAt = now.UTC()
	require.Equal(t, update, got)
	require.Equal(t, update, getTestSchema(t, store, "alpha", "shared"))
	require.Equal(t, []client.ExecutorSchema{alphaOther, update, first}, listTestSchemas(t, store))
}

func mutateSchemaFixture(t *testing.T, schema client.ExecutorSchema) {
	t.Helper()
	require.Len(t, schema.TaskKinds, 1)
	kind := &schema.TaskKinds[0]
	require.NotEmpty(t, kind.PayloadSchema)
	require.Len(t, kind.Stages, 1)
	kind.DisplayName = "mutated"
	kind.PayloadSchema[1] = ' '
	kind.Stages[0].Label = "mutated"
}

func testSchemaCopyIsolation(t *testing.T, store SchemaStore, now *time.Time) {
	input := schemaFixture("team", "worker")
	want := schemaFixture("team", "worker")
	want.UpdatedAt = now.UTC()
	put := putTestSchema(t, store, input)
	mutateSchemaFixture(t, input)
	require.Equal(t, want, put, "input aliases the Put result")
	require.Equal(t, want, getTestSchema(t, store, want.Service, want.Executor), "input aliases the store")
	mutateSchemaFixture(t, put)
	got := getTestSchema(t, store, want.Service, want.Executor)
	require.Equal(t, want, got, "Put result aliases the store")
	mutateSchemaFixture(t, got)
	listed := listTestSchemas(t, store)
	require.Equal(t, []client.ExecutorSchema{want}, listed, "Get result aliases List")
	mutateSchemaFixture(t, listed[0])
	listed[0] = client.ExecutorSchema{}
	require.Equal(t, want, getTestSchema(t, store, want.Service, want.Executor), "List result aliases Get")
	require.Equal(t, []client.ExecutorSchema{want}, listTestSchemas(t, store))
}

func testSchemaEviction(t *testing.T, store SchemaStore, now *time.Time) {
	base := *now
	putTestSchema(t, store, schemaFixture(client.BuiltinSchemaService, "core"))
	*now = base.Add(time.Hour)
	// Insert equal-time peers out of sort order to exercise both components of the tie break.
	putTestSchema(t, store, schemaFixture("zeta", "a"))
	putTestSchema(t, store, schemaFixture("alpha", "z"))
	putTestSchema(t, store, schemaFixture("alpha", "a"))
	*now = base.Add(-time.Hour) // A clock rollback makes the incoming user schema the oldest.
	putTestSchema(t, store, schemaFixture("new", "keep"))
	require.Equal(t, []string{"alpha/z", "new/keep", "nib/core", "zeta/a"}, schemaKeys(listTestSchemas(t, store)))
	*now = base.Add(2 * time.Hour)
	putTestSchema(t, store, schemaFixture("zeta", "b"))
	require.Equal(t, []string{"alpha/z", "nib/core", "zeta/a", "zeta/b"}, schemaKeys(listTestSchemas(t, store)))
	putTestSchema(t, store, schemaFixture("zeta", "c"))
	require.Equal(t, []string{"nib/core", "zeta/a", "zeta/b", "zeta/c"}, schemaKeys(listTestSchemas(t, store)))
	requireMissingTestSchema(t, store, "alpha", "z")
}

func testSchemaClockEviction(t *testing.T, store SchemaStore, now *time.Time) {
	forged := schemaFixture("user", "forged")
	forged.UpdatedAt = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	putTestSchema(t, store, forged)
	*now = now.Add(time.Minute)
	putTestSchema(t, store, schemaFixture("user", "second"))
	*now = now.Add(time.Minute)
	putTestSchema(t, store, schemaFixture("user", "third"))
	requireMissingTestSchema(t, store, forged.Service, forged.Executor)
	require.Equal(t, []string{"user/second", "user/third"}, schemaKeys(listTestSchemas(t, store)))
}

func testSchemaSingleSlot(t *testing.T, store SchemaStore, _ *time.Time) {
	putTestSchema(t, store, schemaFixture(client.BuiltinSchemaService, "core"))
	putTestSchema(t, store, schemaFixture("user", "keep"))
	require.Equal(t, []string{"user/keep"}, schemaKeys(listTestSchemas(t, store)))
	requireMissingTestSchema(t, store, client.BuiltinSchemaService, "core")
}

func testSchemaConcurrentSiblings(t *testing.T, store SchemaStore, _ *time.Time) {
	seed := putTestSchema(t, store, schemaFixture("team", "stable"))
	ctx := t.Context()
	start := make(chan struct{})
	results := make(chan error, 3)
	var workers sync.WaitGroup
	for _, op := range []func() error{
		func() error { _, err := store.Put(ctx, schemaFixture("team", "new")); return err },
		func() error {
			got, found, err := store.Get(ctx, seed.Service, seed.Executor)
			if err == nil && (!found || got.DisplayName != seed.DisplayName) {
				return errors.New("concurrent Get lost the stable schema")
			}
			return err
		},
		func() error {
			rows, err := store.List(ctx)
			if err == nil {
				keys := strings.Join(schemaKeys(rows), ",")
				if keys != "team/stable" && keys != "team/new,team/stable" {
					return fmt.Errorf("unexpected concurrent List: %s", keys)
				}
			}
			return err
		},
	} {
		workers.Go(func() { <-start; results <- op() })
	}
	close(start)
	workers.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
	require.Equal(t, []string{"team/new", "team/stable"}, schemaKeys(listTestSchemas(t, store)))
}

func testSchemaValidation(t *testing.T, store SchemaStore, _ *time.Time) {
	cases := []struct {
		name   string
		mutate func(*client.ExecutorSchema)
	}{
		{"service dot", func(s *client.ExecutorSchema) { s.Service = "." }},
		{"service dot dot", func(s *client.ExecutorSchema) { s.Service = ".." }},
		{"service wildcard", func(s *client.ExecutorSchema) { s.Service = "*" }},
		{"executor dot", func(s *client.ExecutorSchema) { s.Executor = "." }},
		{"executor dot dot", func(s *client.ExecutorSchema) { s.Executor = ".." }},
		{"executor wildcard", func(s *client.ExecutorSchema) { s.Executor = "*" }},
		{"service traversal", func(s *client.ExecutorSchema) { s.Service = "../escape" }},
		{"executor control", func(s *client.ExecutorSchema) { s.Executor = "worker\x7f" }},
		{"display whitespace", func(s *client.ExecutorSchema) { s.DisplayName = " \t\n" }},
		{"display controls", func(s *client.ExecutorSchema) { s.DisplayName = "valid\x00name" }},
		{"kind duplicate", func(s *client.ExecutorSchema) { s.TaskKinds = append(s.TaskKinds, s.TaskKinds[0]) }},
		{"kind invalid", func(s *client.ExecutorSchema) { s.TaskKinds[0].Kind = "bad kind" }},
		{"task display whitespace", func(s *client.ExecutorSchema) { s.TaskKinds[0].DisplayName = " \t" }},
		{"description forbidden control", func(s *client.ExecutorSchema) { s.TaskKinds[0].Description = "bad\x00text" }},
		{"icon injection", func(s *client.ExecutorSchema) { s.TaskKinds[0].Icon = "<script>" }},
		{"icon whitespace", func(s *client.ExecutorSchema) { s.TaskKinds[0].Icon = " icon" }},
		{"payload non-object", func(s *client.ExecutorSchema) { s.TaskKinds[0].PayloadSchema = json.RawMessage(`[]`) }},
		{"payload malformed", func(s *client.ExecutorSchema) { s.TaskKinds[0].PayloadSchema = json.RawMessage(`{"type":`) }},
		{"payload invalid utf8", func(s *client.ExecutorSchema) {
			s.TaskKinds[0].PayloadSchema = legacyInvalidUTF8Payload()
		}},
		{"stage duplicate", func(s *client.ExecutorSchema) {
			s.TaskKinds[0].Stages = append(s.TaskKinds[0].Stages, s.TaskKinds[0].Stages[0])
		}},
		{"stage id invalid", func(s *client.ExecutorSchema) { s.TaskKinds[0].Stages[0].ID = "../bad" }},
		{"stage label whitespace", func(s *client.ExecutorSchema) { s.TaskKinds[0].Stages[0].Label = " \n" }},
		{"stage label controls", func(s *client.ExecutorSchema) { s.TaskKinds[0].Stages[0].Label = "line\x01break" }},
		{"stage css injection", func(s *client.ExecutorSchema) { s.TaskKinds[0].Stages[0].Color = "red;background:url(x)" }},
		{"stage color whitespace", func(s *client.ExecutorSchema) { s.TaskKinds[0].Stages[0].Color = " #fff" }},
		{"version controls", func(s *client.ExecutorSchema) { s.Version = "1\x1f" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := schemaFixture("team", "worker")
			tc.mutate(&bad)
			_, err := store.Put(t.Context(), bad)
			require.ErrorIs(t, err, ErrInvalidSchema)
			requireMissingTestSchema(t, store, "team", "worker")
		})
	}
}

func schemaTextBoundaryFixture() client.ExecutorSchema {
	schema := schemaFixture("a", "b")
	schema.DisplayName = " \u00e9 "
	schema.Version = "v1"
	schema.TaskKinds[0].Description = "line one\nline two\tend"
	schema.TaskKinds[0].PayloadSchema = json.RawMessage(" \n {\"type\":\"object\"} \t")
	return schema
}

func testSchemaValidBoundaries(t *testing.T, store SchemaStore, _ *time.Time) {
	schema := schemaTextBoundaryFixture()
	stored := putTestSchema(t, store, schema)
	require.Len(t, stored.TaskKinds, 1)
	require.Equal(t, schema.Version, stored.Version)
	require.Equal(t, schema.TaskKinds[0].Description, stored.TaskKinds[0].Description)
	require.Equal(t, json.RawMessage(`{"type":"object"}`), stored.TaskKinds[0].PayloadSchema)
}

func testSchemaVersionTab(t *testing.T, store SchemaStore, _ *time.Time) {
	schema := schemaTextBoundaryFixture()
	schema.Version = "v\t1"
	_, err := store.Put(t.Context(), schema)
	require.ErrorIs(t, err, ErrInvalidSchema)
}

const schemaRawPayloadLimit = 128 << 10

func testSchemaRawPayloadBoundary(t *testing.T, store SchemaStore, _ *time.Time) {
	t.Run("object", func(t *testing.T) {
		const object = `{}`
		schema := schemaFixture("team", "object")
		padded := object + strings.Repeat(" ", schemaRawPayloadLimit-len(object))
		schema.TaskKinds[0].PayloadSchema = json.RawMessage(padded)
		stored := putTestSchema(t, store, schema)
		require.Len(t, stored.TaskKinds, 1)
		require.Equal(t, json.RawMessage(object), stored.TaskKinds[0].PayloadSchema)
		schema.TaskKinds[0].PayloadSchema = json.RawMessage(padded + " ")
		_, err := store.Put(t.Context(), schema)
		require.ErrorIs(t, err, ErrInvalidSchema)
	})
	t.Run("whitespace only", func(t *testing.T) {
		schema := schemaFixture("team", "blank")
		blank := strings.Repeat(" \t\n\r", schemaRawPayloadLimit/4)
		schema.TaskKinds[0].PayloadSchema = json.RawMessage(blank)
		stored := putTestSchema(t, store, schema)
		got := getTestSchema(t, store, schema.Service, schema.Executor)
		rows := listTestSchemas(t, store)
		var listed client.ExecutorSchema
		for _, row := range rows {
			if row.Service == schema.Service && row.Executor == schema.Executor {
				listed = row
				break
			}
		}
		require.Len(t, stored.TaskKinds, 1, "Put")
		require.Nil(t, stored.TaskKinds[0].PayloadSchema, "Put")
		require.Len(t, got.TaskKinds, 1, "Get")
		require.Nil(t, got.TaskKinds[0].PayloadSchema, "Get")
		require.Len(t, listed.TaskKinds, 1, "List")
		require.Nil(t, listed.TaskKinds[0].PayloadSchema, "List")
		schema.TaskKinds[0].PayloadSchema = json.RawMessage(blank + " ")
		_, err := store.Put(t.Context(), schema)
		require.ErrorIs(t, err, ErrInvalidSchema)
	})
}

func TestSchemaStoreFilePersistenceBoundaries(t *testing.T) {
	t.Run("missing file is an empty store and restart recovers a later write", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "nested", "schemas.json")
		first := func() client.ExecutorSchema {
			store, err := NewFileSchemaStore(path, SchemaStoreConfig{Clock: schemaTestTime})
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			require.Empty(t, listTestSchemas(t, store))
			return putTestSchema(t, store, schemaFixture("team", "one"))
		}()
		second := func() client.ExecutorSchema {
			now := schemaTestTime().Add(time.Minute)
			store, err := NewFileSchemaStore(path, SchemaStoreConfig{Clock: func() time.Time { return now }})
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			require.Equal(t, first, getTestSchema(t, store, "team", "one"))
			second := putTestSchema(t, store, schemaFixture("team", "two"))
			require.Equal(t, []client.ExecutorSchema{first, second}, listTestSchemas(t, store))
			return second
		}()
		recovered, err := NewFileSchemaStore(path, SchemaStoreConfig{})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, recovered.Close()) })
		require.Equal(t, []client.ExecutorSchema{first, second}, listTestSchemas(t, recovered))
	})
	t.Run("duplicate composite key is rejected on load", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "schemas.json")
		snapshot := struct {
			Version int                     `json:"version"`
			Schemas []client.ExecutorSchema `json:"schemas"`
		}{
			Version: 1, Schemas: []client.ExecutorSchema{schemaFixture("team", "same"), schemaFixture("team", "same")},
		}
		raw, err := json.Marshal(snapshot)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, raw, 0o600))
		store, err := NewFileSchemaStore(path, SchemaStoreConfig{})
		if store != nil {
			t.Cleanup(func() { require.NoError(t, store.Close()) })
		}
		require.ErrorIs(t, err, ErrInvalidSchema)
		require.Nil(t, store)
	})
	t.Run("persist failure does not publish candidate", func(t *testing.T) {
		parent := t.TempDir()
		path := filepath.Join(parent, "schemas.json")
		store, err := NewFileSchemaStore(path, SchemaStoreConfig{})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		putTestSchema(t, store, schemaFixture("team", "stable"))
		require.NoError(t, os.Remove(path))
		require.NoError(t, os.Mkdir(path, 0o700))
		_, err = store.Put(t.Context(), schemaFixture("team", "failed"))
		require.Error(t, err)
		require.Equal(t, []string{"team/stable"}, schemaKeys(listTestSchemas(t, store)))
	})
}

func TestDaprSchemaStoreFirstWriteAndRetry(t *testing.T) {
	for _, conflicts := range []int{0, 2, 7, 8} {
		t.Run(fmt.Sprintf("conflicts-%d", conflicts), func(t *testing.T) {
			spy := &schemaStateSpy{}
			store := useTestSchemaStore(t, NewDaprSchemaStore(spy, SchemaStoreConfig{}))
			spy.onSave = func(attempt int) error {
				if attempt <= conflicts {
					spy.item = schemaStateItem(fmt.Sprintf("rival-%d", attempt), schemaSnapshotBytes(t, schemaFixture("rival", fmt.Sprintf("%d", attempt))))
				}
				return nil
			}
			_, err := store.Put(t.Context(), schemaFixture("team", "worker"))
			if conflicts == 8 {
				require.Error(t, err)
				require.Len(t, spy.writes, 8)
			} else {
				require.NoError(t, err)
				require.Len(t, spy.writes, conflicts+1)
			}
			require.NotNil(t, spy.writes[0].Options)
			require.Nil(t, spy.writes[0].Etag, "initial write uses first-write semantics")
		})
	}
	t.Run("context cancellation stops retries", func(t *testing.T) {
		spy := &schemaStateSpy{}
		store := useTestSchemaStore(t, NewDaprSchemaStore(spy, SchemaStoreConfig{}))
		ctx, cancel := context.WithCancel(t.Context())
		spy.onSave = func(int) error { cancel(); return status.Error(codes.Aborted, "etag conflict") }
		_, err := store.Put(ctx, schemaFixture("team", "worker"))
		require.ErrorIs(t, err, context.Canceled)
		require.Len(t, spy.writes, 1)
	})
}

func TestDaprSchemaStoreCache(t *testing.T) {
	for _, reader := range []struct {
		name string
		read func(*testing.T, SchemaStore) []client.ExecutorSchema
	}{
		{"Get", readSchemaCacheThroughGet},
		{"List", listTestSchemas},
	} {
		t.Run(reader.name, func(t *testing.T) { testDaprSchemaCache(t, reader.read) })
	}
}

func readSchemaCacheThroughGet(t *testing.T, store SchemaStore) []client.ExecutorSchema {
	t.Helper()
	row, found, err := store.Get(t.Context(), "team", "worker")
	require.NoError(t, err)
	if !found {
		return []client.ExecutorSchema{}
	}
	return []client.ExecutorSchema{row}
}

func testDaprSchemaCache(t *testing.T, read func(*testing.T, SchemaStore) []client.ExecutorSchema) {
	first := schemaFixture("team", "worker")
	first.UpdatedAt = schemaTestTime().UTC()
	changed := first
	changed.DisplayName = "Fresh from state"
	const tag = "A"
	warm := func(t *testing.T, etag string) (*schemaStateSpy, SchemaStore) {
		t.Helper()
		spy := &schemaStateSpy{item: schemaStateItem(etag, schemaSnapshotBytes(t, first))}
		store := useTestSchemaStore(t, NewDaprSchemaStore(spy, SchemaStoreConfig{}))
		require.Equal(t, []client.ExecutorSchema{first}, read(t, store))
		return spy, store
	}
	t.Run("matching tag and nonempty value use cache", func(t *testing.T) {
		spy, store := warm(t, tag)
		spy.item = schemaStateItem(tag, []byte("not json"))
		reads := len(spy.reads)
		require.Equal(t, []client.ExecutorSchema{first}, read(t, store))
		require.Greater(t, len(spy.reads), reads, "the read must fetch the current ETag")
	})
	for _, empty := range []struct {
		name string
		item *daprclient.StateItem
	}{
		{"missing state", nil},
		{"zero bytes with matching tag", schemaStateItem(tag, nil)},
	} {
		t.Run(empty.name, func(t *testing.T) {
			spy, store := warm(t, tag)
			spy.item = empty.item
			require.Empty(t, read(t, store))
			spy.item = schemaStateItem(tag, schemaSnapshotBytes(t, changed))
			require.Equal(t, []client.ExecutorSchema{changed}, read(t, store), "empty state must invalidate the cached tag")
		})
	}
	t.Run("nonempty values without a tag are not cached", func(t *testing.T) {
		spy, store := warm(t, "")
		spy.item = schemaStateItem("", schemaSnapshotBytes(t, changed))
		require.Equal(t, []client.ExecutorSchema{changed}, read(t, store))
	})
	t.Run("changed tag refreshes warm cache", func(t *testing.T) {
		spy, store := warm(t, tag)
		spy.item = schemaStateItem("B", schemaSnapshotBytes(t, changed))
		require.Equal(t, []client.ExecutorSchema{changed}, read(t, store))
	})
	t.Run("successful write invalidates ETag cache", func(t *testing.T) {
		spy, store := warm(t, tag)
		after := putTestSchema(t, store, changed)
		external := after
		external.DisplayName = "External update with old tag"
		spy.item = schemaStateItem(tag, schemaSnapshotBytes(t, external))
		require.Equal(t, []client.ExecutorSchema{external}, read(t, store))
	})
}

func TestDaprSchemaStoreDefaultPayloadLimit(t *testing.T) {
	const (
		defaultBudget = 3 << 20
		prefix        = `{"type":"object","description":"`
		suffix        = `"}`
	)
	payload := prefix + strings.Repeat("x", schemaRawPayloadLimit-len(prefix)-len(suffix)) + suffix
	base := schemaTestTime().UTC()
	rows := make([]client.ExecutorSchema, 23)
	rows[0] = schemaFixture(client.BuiltinSchemaService, "core")
	rows[0].UpdatedAt = base.Add(-time.Hour)
	for i := 1; i < len(rows); i++ {
		// Store equal-time peers in reverse lexical order so wire order is not the tie break.
		rows[i] = schemaFixture("bulk", fmt.Sprintf("old-%02d", len(rows)-1-i))
		rows[i].UpdatedAt = base
	}
	for i := range rows {
		rows[i].TaskKinds[0].PayloadSchema = json.RawMessage(payload)
	}
	current := schemaFixture("bulk", "current")
	current.UpdatedAt = base.Add(-2 * time.Hour)
	current.TaskKinds[0].PayloadSchema = json.RawMessage(payload)

	seed := schemaSnapshotBytes(t, rows...)
	spy := &schemaStateSpy{item: schemaStateItem("seed", seed)}
	unpruned := schemaSnapshotBytes(t, append(rows, current)...)
	require.LessOrEqual(t, len(seed), defaultBudget, "seed must fit the default budget")
	require.Greater(t, len(unpruned), defaultBudget, "candidate must trigger clipping")
	store := useTestSchemaStore(t, NewDaprSchemaStore(spy, SchemaStoreConfig{Clock: func() time.Time { return current.UpdatedAt }}))
	putTestSchema(t, store, current)

	require.Len(t, spy.writes, 1)
	written := spy.writes[0].Value
	require.LessOrEqual(t, len(written), defaultBudget)
	// bulk/old-00 is the lexically first tied user; keep the older builtin and the write.
	want := append(schemaKeys(rows[:len(rows)-1]), "bulk/current")
	require.ElementsMatch(t, want, schemaKeys(schemaPayloadSnapshot(t, written)))
}

func TestDaprSchemaStoreExplicitPayloadLimit(t *testing.T) {
	const budget = 900
	t.Run("current fits alone", func(t *testing.T) {
		now := schemaTestTime().UTC()
		small := schemaFixture("old", "small")
		large := schemaFixture("new", "large")
		small.UpdatedAt, large.UpdatedAt = now, now
		large.TaskKinds[0].Description = strings.Repeat("x", 400)
		require.LessOrEqual(t, len(schemaSnapshotBytes(t, small)), budget)
		require.LessOrEqual(t, len(schemaSnapshotBytes(t, large)), budget)
		require.Greater(t, len(schemaSnapshotBytes(t, small, large)), budget)

		spy := &schemaStateSpy{}
		store := useTestSchemaStore(t, NewDaprSchemaStore(spy, SchemaStoreConfig{MaxPayloadBytes: budget, Clock: func() time.Time { return now }}))
		putTestSchema(t, store, small)
		putTestSchema(t, store, large)
		require.Len(t, spy.writes, 2)
		written := spy.writes[1].Value
		require.LessOrEqual(t, len(written), budget)
		require.Equal(t, []string{"new/large"}, schemaKeys(schemaPayloadSnapshot(t, written)))
		require.Equal(t, []string{"new/large"}, schemaKeys(listTestSchemas(t, store)))
	})
	t.Run("single oversized row never saves", func(t *testing.T) {
		one := schemaFixture("team", "too-large")
		one.TaskKinds[0].Description = strings.Repeat("x", 2048)
		require.Greater(t, len(schemaSnapshotBytes(t, one)), budget)
		spy := &schemaStateSpy{}
		store := useTestSchemaStore(t, NewDaprSchemaStore(spy, SchemaStoreConfig{MaxPayloadBytes: budget}))
		_, err := store.Put(t.Context(), one)
		require.ErrorIs(t, err, ErrSchemaPayloadTooLarge)
		require.Empty(t, spy.writes)
	})
}

func TestFileSchemaStoreDaprLoadValidation(t *testing.T) {
	t.Run("invalid and oversized entries rejected on file load", func(t *testing.T) {
		for _, schema := range []client.ExecutorSchema{
			schemaFixture("team", "same"),
			func() client.ExecutorSchema {
				s := schemaFixture("team", "same")
				s.TaskKinds[0].Icon = "<script>"
				return s
			}(),
		} {
			path := filepath.Join(t.TempDir(), "schemas.json")
			raw, err := json.Marshal(struct {
				Version int                     `json:"version"`
				Schemas []client.ExecutorSchema `json:"schemas"`
			}{1, []client.ExecutorSchema{schema, schema}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, raw, 0o600))
			store, openErr := NewFileSchemaStore(path, SchemaStoreConfig{})
			if store != nil {
				t.Cleanup(func() { require.NoError(t, store.Close()) })
			}
			require.ErrorIs(t, openErr, ErrInvalidSchema)
			require.Nil(t, store)
		}
	})
}

func TestSchemaSnapshotPreservesHTMLSensitivePayloadAtLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		char string
	}{
		{"ampersand", "&"},
		{"less than", "<"},
		{"greater than", ">"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const suffix = `"}`
			prefix := `{"description":"Research & Development <a&b> ` + tc.char
			payload := prefix + strings.Repeat("x", schemaRawPayloadLimit-len(prefix)-len(suffix)) + suffix
			require.Len(t, payload, schemaRawPayloadLimit)
			schema := schemaFixture("team", "docs")
			schema.TaskKinds[0].PayloadSchema = json.RawMessage(payload)
			t.Run("file restart", func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "schemas.json")
				store, err := NewFileSchemaStore(path, SchemaStoreConfig{})
				require.NoError(t, err)
				putTestSchema(t, store, schema)
				require.NoError(t, store.Close())
				reopened, err := NewFileSchemaStore(path, SchemaStoreConfig{})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, reopened.Close()) })
				got := getTestSchema(t, reopened, schema.Service, schema.Executor)
				require.JSONEq(t, payload, string(got.TaskKinds[0].PayloadSchema))
				require.Equal(t, payload, string(got.TaskKinds[0].PayloadSchema))
			})
			t.Run("dapr reload and next put", func(t *testing.T) {
				spy := &schemaStateSpy{}
				first := useTestSchemaStore(t, NewDaprSchemaStore(spy, SchemaStoreConfig{}))
				putTestSchema(t, first, schema)
				second := useTestSchemaStore(t, NewDaprSchemaStore(spy, SchemaStoreConfig{}))
				got := getTestSchema(t, second, schema.Service, schema.Executor)
				require.JSONEq(t, payload, string(got.TaskKinds[0].PayloadSchema))
				require.Equal(t, payload, string(got.TaskKinds[0].PayloadSchema))
				putTestSchema(t, second, schemaFixture("team", "next"))
				require.Len(t, listTestSchemas(t, second), 2)
			})
		})
	}
}

func TestSchemaSnapshotRejectsInvalidUTF8(t *testing.T) {
	schema := schemaFixture("team", "docs")
	validSnapshot := schemaSnapshotBytes(t, schema)
	raw := bytes.Replace(validSnapshot, []byte("Batch executor"), []byte{'C', 'a', 'f', 0xe9}, 1)
	require.NotEqual(t, validSnapshot, raw)
	require.False(t, utf8.Valid(raw))
	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "schemas.json")
		require.NoError(t, os.WriteFile(path, raw, 0o600))
		store, err := NewFileSchemaStore(path, SchemaStoreConfig{})
		if store != nil {
			t.Cleanup(func() { require.NoError(t, store.Close()) })
		}
		require.ErrorIs(t, err, ErrInvalidSchema)
		require.Nil(t, store)
	})
	t.Run("dapr", func(t *testing.T) {
		spy := &schemaStateSpy{item: schemaStateItem("restored", raw)}
		store := useTestSchemaStore(t, NewDaprSchemaStore(spy, SchemaStoreConfig{}))
		_, err := store.List(t.Context())
		require.ErrorIs(t, err, ErrInvalidSchema)
		_, found, getErr := store.Get(t.Context(), schema.Service, schema.Executor)
		require.ErrorIs(t, getErr, ErrInvalidSchema)
		require.False(t, found)

		valid := schemaFixture("team", "docs")
		valid.UpdatedAt = schemaTestTime().UTC()
		spy.item = schemaStateItem("restored", schemaSnapshotBytes(t, valid))
		reads := len(spy.reads)
		got := getTestSchema(t, store, valid.Service, valid.Executor)
		require.Equal(t, valid, got)
		require.Greater(t, len(spy.reads), reads, "invalid snapshot must not populate the ETag cache")
	})
}

func legacyInvalidUTF8Payload() json.RawMessage {
	return json.RawMessage("{\"description\":\"Caf\xe9\"}")
}

func rejectedLegacyPayloadSchema(payload json.RawMessage) client.ExecutorSchema {
	schema := schemaFixture("team", "legacy")
	schema.TaskKinds[0].PayloadSchema = payload
	return schema
}

func openTestFileSchemaStore(t *testing.T, path string) SchemaStore {
	t.Helper()
	store, err := NewFileSchemaStore(path, SchemaStoreConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func assertSchemaCatalogAfterRejectedPayload(t *testing.T, store SchemaStore) {
	t.Helper()
	getTestSchema(t, store, "team", "healthy")
	requireMissingTestSchema(t, store, "team", "legacy")
	putTestSchema(t, store, schemaFixture("team", "next"))
	require.Equal(t, []string{"team/healthy", "team/next"}, schemaKeys(listTestSchemas(t, store)))
}

func TestSchemaPutRejectsInvalidUTF8PayloadWithoutChangingCatalog(t *testing.T) {
	payload := legacyInvalidUTF8Payload()
	require.True(t, json.Valid(payload), "fixture must remain syntactically valid JSON")
	require.False(t, utf8.Valid(payload), "fixture must contain malformed UTF-8")

	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "schemas.json")
		writer := openTestFileSchemaStore(t, path)
		putTestSchema(t, writer, schemaFixture("team", "healthy"))
		before, err := os.ReadFile(path)
		require.NoError(t, err)

		_, err = writer.Put(t.Context(), rejectedLegacyPayloadSchema(payload))
		require.ErrorIs(t, err, ErrInvalidSchema)
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, before, after, "rejected payload must leave persisted snapshot unchanged")
		require.NoError(t, writer.Close())

		assertSchemaCatalogAfterRejectedPayload(t, openTestFileSchemaStore(t, path))
	})

	t.Run("dapr", func(t *testing.T) {
		spy := &schemaStateSpy{}
		writer := useTestSchemaStore(t, NewDaprSchemaStore(spy, SchemaStoreConfig{}))
		putTestSchema(t, writer, schemaFixture("team", "healthy"))
		writesBefore := len(spy.writes)

		_, err := writer.Put(t.Context(), rejectedLegacyPayloadSchema(payload))
		require.ErrorIs(t, err, ErrInvalidSchema)
		require.Len(t, spy.writes, writesBefore, "rejected payload must not trigger a Dapr save")

		reader := useTestSchemaStore(t, NewDaprSchemaStore(spy, SchemaStoreConfig{}))
		assertSchemaCatalogAfterRejectedPayload(t, reader)
	})

	t.Run("memory", func(t *testing.T) {
		store := useTestSchemaStore(t, NewMemorySchemaStore(SchemaStoreConfig{}))
		putTestSchema(t, store, schemaFixture("team", "healthy"))

		_, err := store.Put(t.Context(), rejectedLegacyPayloadSchema(payload))
		require.ErrorIs(t, err, ErrInvalidSchema)

		assertSchemaCatalogAfterRejectedPayload(t, store)
	})
}

func schemaPayloadSnapshot(t *testing.T, raw []byte) []client.ExecutorSchema {
	t.Helper()
	var snapshot schemaSnapshot
	require.NoError(t, json.Unmarshal(raw, &snapshot))
	return snapshot.Schemas
}

type schemaSnapshot struct {
	Version int                     `json:"version"`
	Schemas []client.ExecutorSchema `json:"schemas"`
}

func schemaSnapshotBytes(t *testing.T, schemas ...client.ExecutorSchema) []byte {
	t.Helper()
	raw, err := json.Marshal(schemaSnapshot{Version: 1, Schemas: schemas})
	require.NoError(t, err)
	return raw
}

func schemaStateItem(etag string, raw []byte) *daprclient.StateItem {
	return &daprclient.StateItem{Key: schemaTestStateKey, Etag: etag, Value: bytes.Clone(raw)}
}

const schemaTestStateKey = "nib:schemas:v1"

type schemaStateSpy struct {
	mu       sync.Mutex
	item     *daprclient.StateItem
	reads    []string
	writes   []daprclient.SetStateItem
	onSave   func(int) error
	revision int
}

func (s *schemaStateSpy) GetState(ctx context.Context, store, key string) (*daprclient.StateItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if store != daprhost.StateStoreComponentName || key != schemaTestStateKey {
		return nil, fmt.Errorf("unexpected schema state target %s/%s", store, key)
	}
	etag := ""
	if s.item != nil {
		etag = s.item.Etag
	}
	s.reads = append(s.reads, etag)
	if s.item == nil {
		return nil, nil
	}
	copyItem := *s.item
	copyItem.Value = bytes.Clone(s.item.Value)
	return &copyItem, nil
}

func (s *schemaStateSpy) SaveBulkState(ctx context.Context, store string, items ...*daprclient.SetStateItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(items) != 1 || items[0] == nil {
		return fmt.Errorf("expected one schema state item")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	item := *items[0]
	item.Value = bytes.Clone(item.Value)
	if item.Etag != nil {
		tag := *item.Etag
		item.Etag = &tag
	}
	if item.Options != nil {
		options := *item.Options
		item.Options = &options
	}
	s.writes = append(s.writes, item)
	if store != daprhost.StateStoreComponentName || item.Key != schemaTestStateKey {
		return fmt.Errorf("unexpected schema state target %s/%s", store, item.Key)
	}
	if s.onSave != nil {
		if err := s.onSave(len(s.writes)); err != nil {
			return err
		}
	}
	current := ""
	if s.item != nil {
		current = s.item.Etag
	}
	if (current == "" && item.Etag != nil) || (current != "" && (item.Etag == nil || item.Etag.Value != current)) {
		return status.Error(codes.Aborted, "etag conflict")
	}
	s.revision++
	s.item = schemaStateItem(fmt.Sprintf("committed-%d", s.revision), item.Value)
	return nil
}
