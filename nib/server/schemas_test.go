package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/testutil"
)

const (
	schemaHTTPPutPath = "/api/v1/schemas/"
	schemaCatalogPath = "/api/v1/catalog"
	schemaHomePath    = schemaHTTPPutPath + "team/runner"
	schemaBuiltinPath = schemaHTTPPutPath + "nib/runner"
	schemaHTTPWriter  = "schema-writer-fixture"
	schemaHTTPReader  = "schema-reader-fixture"
	schemaHTTPGlobal  = "schema-controller-fixture"
	schemaHTTPLocal   = "schema-local-admin-fixture"
	schemaHTTPAdmin   = "schema-cluster-admin-fixture"
)

// PENDING_IMPL: the guard keeps pending assertions reachable for static analysis.
var schemaHTTPImplementationPending = true

type schemaHTTPStoreSpy struct {
	SchemaStore
	puts, gets, lists, closes testutil.Counter
	putErr, listErr           error
}

func (s *schemaHTTPStoreSpy) Put(ctx context.Context, schema client.ExecutorSchema) (client.ExecutorSchema, error) {
	s.puts.Inc()
	if s.putErr != nil {
		return client.ExecutorSchema{}, s.putErr
	}
	return s.SchemaStore.Put(ctx, schema)
}

func (s *schemaHTTPStoreSpy) Get(ctx context.Context, service, executor string) (client.ExecutorSchema, bool, error) {
	s.gets.Inc()
	return s.SchemaStore.Get(ctx, service, executor)
}

func (s *schemaHTTPStoreSpy) List(ctx context.Context) ([]client.ExecutorSchema, error) {
	s.lists.Inc()
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.SchemaStore.List(ctx)
}

func (s *schemaHTTPStoreSpy) Close() error {
	s.closes.Inc()
	return s.SchemaStore.Close()
}

type schemaHTTPPathStoreSpy struct {
	SchemaStore
	writes []client.ExecutorSchema
}

func (s *schemaHTTPPathStoreSpy) Put(_ context.Context, schema client.ExecutorSchema) (client.ExecutorSchema, error) {
	// Accept even invalid keys so only the HTTP layer can reject a blank segment.
	s.writes = append(s.writes, schema)
	return schema, nil
}

func schemaHTTPClock() time.Time { return time.Date(2026, 9, 2, 3, 4, 5, 0, time.UTC) }

func newSchemaHTTPServer(t *testing.T, store SchemaStore) *Server {
	t.Helper()
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0", InternalAddr: "127.0.0.1:0", Schemas: store, Clock: schemaHTTPClock,
		AuthPrincipals: []AuthPrincipal{
			{ID: "writer", Token: schemaHTTPWriter, Role: RoleController, Namespaces: []string{"team"}},
			{ID: "reader", Token: schemaHTTPReader, Role: RoleReadOnly, Namespaces: []string{"team"}},
			{ID: "global-controller", Token: schemaHTTPGlobal, Role: RoleController, Namespaces: []string{"*"}},
			{ID: "local-admin", Token: schemaHTTPLocal, Role: RoleAdmin, Namespaces: []string{"team", "nib"}},
			{ID: "cluster-admin", Token: schemaHTTPAdmin, Role: RoleAdmin, Namespaces: []string{"*"}},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	return srv
}

func newSchemaHTTPStore(t *testing.T) *schemaHTTPStoreSpy {
	t.Helper()
	return &schemaHTTPStoreSpy{SchemaStore: useTestSchemaStore(t, NewMemorySchemaStore(SchemaStoreConfig{Clock: schemaHTTPClock}))}
}

func schemaHTTPRequest(t *testing.T, srv *Server, method, target, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if method == http.MethodPut {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(rec, req)
	return rec
}

func schemaHTTPBody(t *testing.T, schema client.ExecutorSchema) string {
	t.Helper()
	payload, err := json.Marshal(schema)
	require.NoError(t, err)
	return string(payload)
}

func requireSchemaHTTPError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, rec.Code, "%s", rec.Body.String())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	var apiErr client.APIError
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))
	require.Equal(t, code, apiErr.Code)
}

func TestSchemaHTTPAdversarial(t *testing.T) {
	// Probe 1: PUT followed by GET, and public drain followed by full Stop.
	// Probe 2: same executor name across services and exact HTTP byte limit.
	// Probe 3: independent store operation counts, saved keys and close count.
	// Probe 4: principal changes and a rejected write leaves catalog state empty.
	// Probe 5: default constructor wiring, production router, escaped paths and raw JSON.
	t.Run("write authorization", testSchemaHTTPWriteAuthorization)
	t.Run("write then read", testSchemaHTTPWriteThenRead)
	t.Run("default memory store", testSchemaHTTPDefaultMemoryStore)
	t.Run("path parameters", testSchemaHTTPPathParameters)
	t.Run("write validation", testSchemaHTTPWriteValidation)
	t.Run("body limit", testSchemaHTTPBodyLimit)
	t.Run("storage errors", testSchemaHTTPStoreErrors)
	t.Run("catalog visibility", testSchemaHTTPCatalogVisibility)
	t.Run("catalog denials", testSchemaHTTPCatalogDenials)
	t.Run("shutdown", testSchemaHTTPShutdown)
}

func testSchemaHTTPWriteAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name, path, token, code string
		status                  int
		unavailable             bool
	}{
		{"unauthenticated", schemaHomePath, "", "UNAUTHORIZED", 401, false},
		{"wildcard controller cannot write built-in", schemaBuiltinPath, schemaHTTPGlobal, "FORBIDDEN_ROLE", 403, false},
		{"scoped admin cannot write built-in", schemaBuiltinPath, schemaHTTPLocal, "FORBIDDEN_ROLE", 403, false},
		{"readonly cannot write own service", schemaHomePath, schemaHTTPReader, "FORBIDDEN_ROLE", 403, false},
		{"controller cannot write foreign service", schemaHTTPPutPath + "foreign/runner", schemaHTTPWriter, "FORBIDDEN_NAMESPACE", 403, false},
		{"role check precedes availability", schemaBuiltinPath, schemaHTTPGlobal, "FORBIDDEN_ROLE", 403, true},
		{"namespace check precedes availability", schemaHTTPPutPath + "foreign/runner", schemaHTTPWriter, "FORBIDDEN_NAMESPACE", 403, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newSchemaHTTPStore(t)
			srv := newSchemaHTTPServer(t, store)
			if tc.unavailable {
				srv.cfg.Schemas = nil
			}
			// Invalid JSON verifies authorization precedes decoding.
			rec := schemaHTTPRequest(t, srv, http.MethodPut, tc.path, tc.token, "{")
			if schemaHTTPImplementationPending {
				// PENDING_IMPL: authorize before decoding or consulting the schema store.
				t.Skip("pending implementation in next worker")
			}
			requireSchemaHTTPError(t, rec, tc.status, tc.code)
			require.Zero(t, store.puts.Load())
			require.Zero(t, store.gets.Load())
			require.Zero(t, store.lists.Load())
		})
	}
}

func testSchemaHTTPWriteThenRead(t *testing.T) {
	for _, tc := range []struct{ service, path, token string }{
		{"team", schemaHomePath, schemaHTTPWriter},
		{"nib", schemaBuiltinPath, schemaHTTPAdmin},
	} {
		t.Run(tc.service, func(t *testing.T) {
			store := newSchemaHTTPStore(t)
			srv := newSchemaHTTPServer(t, store)
			require.Empty(t, listTestSchemas(t, store.SchemaStore))
			schema := schemaFixture("", "")
			schema.UpdatedAt = schemaHTTPClock().Add(time.Hour)
			put := schemaHTTPRequest(t, srv, http.MethodPut, tc.path, tc.token, schemaHTTPBody(t, schema))
			get := schemaHTTPRequest(t, srv, http.MethodGet, schemaCatalogPath, schemaHTTPReader, "")
			if schemaHTTPImplementationPending {
				// PENDING_IMPL: fill the path keys and return the saved schema on both endpoints.
				t.Skip("pending implementation in next worker")
			}
			want := schema
			want.Service, want.Executor, want.UpdatedAt = tc.service, "runner", schemaHTTPClock()
			require.Equal(t, http.StatusOK, put.Code, "%s", put.Body.String())
			var got client.ExecutorSchema
			require.NoError(t, json.Unmarshal(put.Body.Bytes(), &got))
			require.Equal(t, want, got)
			require.Equal(t, want, getTestSchema(t, store.SchemaStore, tc.service, "runner"))
			require.Equal(t, []client.ExecutorSchema{want}, requireSchemaHTTPCatalog(t, get))
			require.EqualValues(t, 1, store.puts.Load())
			require.EqualValues(t, 1, store.lists.Load())
		})
	}
}

func testSchemaHTTPDefaultMemoryStore(t *testing.T) {
	srv, err := New(Config{
		Clock: schemaHTTPClock,
		AuthPrincipals: []AuthPrincipal{
			{ID: "writer", Token: schemaHTTPWriter, Role: RoleController, Namespaces: []string{"team"}},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })

	schema := schemaFixture("team", "runner")
	empty := schemaHTTPRequest(t, srv, http.MethodGet, schemaCatalogPath, schemaHTTPWriter, "")
	put := schemaHTTPRequest(t, srv, http.MethodPut, schemaHomePath, schemaHTTPWriter, schemaHTTPBody(t, schema))
	get := schemaHTTPRequest(t, srv, http.MethodGet, schemaCatalogPath, schemaHTTPWriter, "")
	if schemaHTTPImplementationPending {
		// PENDING_IMPL: construct the default memory store with Config.Clock.
		t.Skip("pending implementation in next worker")
	}

	store := srv.Schemas()
	require.IsType(t, (*MemorySchemaStore)(nil), store)
	require.NotNil(t, store)
	require.Empty(t, requireSchemaHTTPCatalog(t, empty))
	require.Equal(t, http.StatusOK, put.Code, "%s", put.Body.String())
	var saved client.ExecutorSchema
	require.NoError(t, json.Unmarshal(put.Body.Bytes(), &saved))
	want := schema
	want.UpdatedAt = schemaHTTPClock()
	require.Equal(t, want, saved)
	require.Equal(t, want, getTestSchema(t, store, want.Service, want.Executor))
	require.Equal(t, []client.ExecutorSchema{want}, requireSchemaHTTPCatalog(t, get))
}

func testSchemaHTTPPathParameters(t *testing.T) {
	// Omit both keys so a body/path mismatch cannot mask a missing blank check.
	const body = `{"display_name":"Batch executor","task_kinds":[{"kind":"batch:job/v1","display_name":"Batch job"}]}`
	for _, tc := range []struct {
		name, path, token string
		blank             bool
	}{
		{"trim both keys", schemaHTTPPutPath + "%20team%20/%20runner%20", schemaHTTPWriter, false},
		{"blank service", schemaHTTPPutPath + "%20/runner", schemaHTTPAdmin, true},
		{"blank executor", schemaHTTPPutPath + "team/%20", schemaHTTPAdmin, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &schemaHTTPPathStoreSpy{SchemaStore: NewMemorySchemaStore(SchemaStoreConfig{})}
			srv := newSchemaHTTPServer(t, store)
			rec := schemaHTTPRequest(t, srv, http.MethodPut, tc.path, tc.token, body)
			if schemaHTTPImplementationPending {
				// PENDING_IMPL: trim both keys and reject blanks before calling Put.
				t.Skip("pending implementation in next worker")
			}
			if tc.blank {
				requireSchemaHTTPError(t, rec, http.StatusBadRequest, "INVALID_SCHEMA")
				require.Empty(t, store.writes)
				return
			}
			require.Equal(t, http.StatusOK, rec.Code, "%s", rec.Body.String())
			require.Len(t, store.writes, 1)
			require.Equal(t, "team", store.writes[0].Service)
			require.Equal(t, "runner", store.writes[0].Executor)
		})
	}
}

func testSchemaHTTPWriteValidation(t *testing.T) {
	valid := schemaHTTPBody(t, schemaFixture("team", "runner"))
	for _, tc := range []struct{ name, path, body, code string }{
		{"service mismatch", schemaHomePath, schemaHTTPBody(t, schemaFixture("foreign", "runner")), "INVALID_SCHEMA"},
		{"executor mismatch", schemaHomePath, schemaHTTPBody(t, schemaFixture("team", "other")), "INVALID_SCHEMA"},
		{"unknown field", schemaHomePath, fmt.Sprintf("{%q:true,%s", "extra", valid[1:]), "INVALID_INPUT"},
		{"trailing JSON", schemaHomePath, valid + ` {}`, "INVALID_INPUT"},
		{"invalid JSON", schemaHomePath, "{", "INVALID_INPUT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newSchemaHTTPStore(t)
			srv := newSchemaHTTPServer(t, store)
			rec := schemaHTTPRequest(t, srv, http.MethodPut, tc.path, schemaHTTPWriter, tc.body)
			if schemaHTTPImplementationPending {
				// PENDING_IMPL: reject invalid input before attempting any write.
				t.Skip("pending implementation in next worker")
			}
			requireSchemaHTTPError(t, rec, http.StatusBadRequest, tc.code)
			require.Zero(t, store.puts.Load())
		})
	}
}

func testSchemaHTTPBodyLimit(t *testing.T) {
	const limit = 2 << 20
	valid := schemaHTTPBody(t, schemaFixture("team", "runner"))
	for _, tc := range []struct {
		name               string
		size, status, puts int
	}{
		{"exact limit", limit, http.StatusOK, 1},
		{"one byte over", limit + 1, http.StatusRequestEntityTooLarge, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newSchemaHTTPStore(t)
			srv := newSchemaHTTPServer(t, store)
			// Pad with valid JSON whitespace so only the byte cap changes.
			body := valid + strings.Repeat(" ", tc.size-len(valid))
			require.Len(t, body, tc.size)
			rec := schemaHTTPRequest(t, srv, http.MethodPut, schemaHomePath, schemaHTTPWriter, body)
			if schemaHTTPImplementationPending {
				// PENDING_IMPL: enforce the 2 MiB limit through the final EOF check.
				t.Skip("pending implementation in next worker")
			}
			if tc.status == http.StatusOK {
				require.Equal(t, tc.status, rec.Code, "%s", rec.Body.String())
			} else {
				requireSchemaHTTPError(t, rec, tc.status, "SCHEMA_PAYLOAD_TOO_LARGE")
			}
			require.EqualValues(t, tc.puts, store.puts.Load())
		})
	}
}

func testSchemaHTTPStoreErrors(t *testing.T) {
	backendErr := errors.New("injected schema store failure")
	for _, tc := range []struct {
		name, method, path, code string
		storeErr                 error
		status                   int
	}{
		{"put unavailable", http.MethodPut, schemaHomePath, "SCHEMA_STORE_UNAVAILABLE", nil, 503},
		{"list unavailable", http.MethodGet, schemaCatalogPath, "SCHEMA_STORE_UNAVAILABLE", nil, 503},
		{"put failure", http.MethodPut, schemaHomePath, "SCHEMA_STORE_ERROR", backendErr, 502},
		{"list failure", http.MethodGet, schemaCatalogPath, "SCHEMA_STORE_ERROR", backendErr, 502},
		{"wrapped invalid schema", http.MethodPut, schemaHomePath, "INVALID_SCHEMA", fmt.Errorf("put: %w", ErrInvalidSchema), 400},
		{"wrapped store payload limit", http.MethodPut, schemaHomePath, "SCHEMA_PAYLOAD_TOO_LARGE", fmt.Errorf("put: %w", ErrSchemaPayloadTooLarge), 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newSchemaHTTPStore(t)
			srv := newSchemaHTTPServer(t, store)
			if tc.storeErr == nil {
				srv.cfg.Schemas = nil // Bypass the default to reach the defensive branch.
			}
			store.putErr, store.listErr = tc.storeErr, tc.storeErr
			body := schemaHTTPBody(t, schemaFixture("team", "runner"))
			rec := schemaHTTPRequest(t, srv, tc.method, tc.path, schemaHTTPWriter, body)
			if schemaHTTPImplementationPending {
				// PENDING_IMPL: map store failures without publishing a schema.
				t.Skip("pending implementation in next worker")
			}
			requireSchemaHTTPError(t, rec, tc.status, tc.code)
			var puts, lists int64
			if tc.storeErr != nil && tc.method == http.MethodPut {
				puts = 1
			}
			if tc.storeErr != nil && tc.method == http.MethodGet {
				lists = 1
			}
			require.Equal(t, puts, store.puts.Load())
			require.Equal(t, lists, store.lists.Load())
			require.Empty(t, listTestSchemas(t, store.SchemaStore))
		})
	}
}

func requireSchemaHTTPCatalog(t *testing.T, rec *httptest.ResponseRecorder) []client.ExecutorSchema {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, "%s", rec.Body.String())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	var catalog client.CatalogResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &catalog))
	require.NotNil(t, catalog.Schemas, "catalog must return an array, even when empty")
	return catalog.Schemas
}

func testSchemaHTTPCatalogVisibility(t *testing.T) {
	store := newSchemaHTTPStore(t)
	srv := newSchemaHTTPServer(t, store)
	home := putTestSchema(t, store.SchemaStore, schemaFixture("team", "runner"))
	builtIn := putTestSchema(t, store.SchemaStore, schemaFixture("nib", "runner"))
	foreign := putTestSchema(t, store.SchemaStore, schemaFixture("foreign", "runner"))
	other := putTestSchema(t, store.SchemaStore, schemaFixture("team", "other"))
	for _, tc := range []struct {
		name, query, token string
		want               []client.ExecutorSchema
	}{
		{"scoped visibility", "", schemaHTTPReader, []client.ExecutorSchema{builtIn, home, other}},
		{"wildcard visibility", "", schemaHTTPAdmin, []client.ExecutorSchema{builtIn, home, foreign, other}},
		{"shared service explicit", "?service=%20nib%20", schemaHTTPReader, []client.ExecutorSchema{builtIn}},
		{"executor only", "?executor=%20runner%20", schemaHTTPReader, []client.ExecutorSchema{builtIn, home}},
		{"combined filters", "?service=team&executor=runner", schemaHTTPReader, []client.ExecutorSchema{home}},
		{"no match uses empty array", "?service=team&executor=absent", schemaHTTPReader, []client.ExecutorSchema{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := store.lists.Load()
			rec := schemaHTTPRequest(t, srv, http.MethodGet, schemaCatalogPath+tc.query, tc.token, "")
			if schemaHTTPImplementationPending {
				// PENDING_IMPL: apply principal visibility and both filters to the wire response.
				t.Skip("pending implementation in next worker")
			}
			require.ElementsMatch(t, tc.want, requireSchemaHTTPCatalog(t, rec))
			require.Equal(t, before+1, store.lists.Load())
		})
	}
}

func testSchemaHTTPCatalogDenials(t *testing.T) {
	for _, tc := range []struct {
		name, query, token, code string
		status                   int
	}{
		{"unauthenticated", "", "", "UNAUTHORIZED", 401},
		{"foreign filter", "?service=%20foreign%20", schemaHTTPReader, "FORBIDDEN_NAMESPACE", 403},
		{"malformed filter", "?service=%ZZ", schemaHTTPReader, "INVALID_INPUT", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newSchemaHTTPStore(t)
			store.listErr = errors.New("catalog must reject this request before listing")
			srv := newSchemaHTTPServer(t, store)
			rec := schemaHTTPRequest(t, srv, http.MethodGet, schemaCatalogPath+tc.query, tc.token, "")
			if schemaHTTPImplementationPending {
				// PENDING_IMPL: reject invalid or unauthorized queries before listing.
				t.Skip("pending implementation in next worker")
			}
			requireSchemaHTTPError(t, rec, tc.status, tc.code)
			require.Zero(t, store.lists.Load())
			require.Zero(t, store.gets.Load())
		})
	}
}

func testSchemaHTTPShutdown(t *testing.T) {
	for _, tc := range []struct {
		name         string
		start, drain bool
	}{
		{"never started", false, false},
		{"direct public shutdown", true, false},
		{"drain public before full shutdown", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newSchemaHTTPStore(t)
			srv := newSchemaHTTPServer(t, store)
			if tc.start {
				require.NoError(t, srv.StartPublic(t.Context()))
			}
			require.Zero(t, store.closes.Load())
			if tc.drain {
				require.NoError(t, srv.StopPublic(t.Context()))
			}
			publicCloseCount := store.closes.Load()
			_, listErr := store.List(t.Context())
			firstStopErr := srv.Stop(t.Context())
			fullCloseCount := store.closes.Load()
			secondStopErr := srv.Stop(t.Context())
			if schemaHTTPImplementationPending {
				// PENDING_IMPL: full Stop owns exactly one close even if never started.
				t.Skip("pending implementation in next worker")
			}
			require.Same(t, store, srv.Schemas())
			require.Zero(t, publicCloseCount)
			require.NoError(t, listErr)
			require.NoError(t, firstStopErr)
			require.NoError(t, secondStopErr)
			require.EqualValues(t, 1, fullCloseCount)
			require.EqualValues(t, 1, store.closes.Load())
			_, err := store.List(t.Context())
			require.ErrorContains(t, err, "closed")
		})
	}
}
