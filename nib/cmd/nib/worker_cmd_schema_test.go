package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/nib/client"
	pb "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/executor/container"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const (
	workerBuiltinSchemaPath = "/api/v1/schemas/nib/sandbox.container"
	workerTeamSchemaPath    = "/api/v1/schemas/team/team.runner"
	workerSchemaAdmin       = "fixture-catalog-admin"
	workerSchemaController  = "fixture-catalog-controller"
	workerSchemaFixtureWait = 10 * time.Second
)

type workerSchemaPUT struct {
	path   string
	status int
}

func startWorkerSchemaCatalog(t *testing.T, cancelOnBuiltin context.CancelFunc) (string, chan workerSchemaPUT) {
	t.Helper()
	srv, err := server.New(server.Config{PublicAddr: "127.0.0.1:0", InternalAddr: "127.0.0.1:0",
		AuthPrincipals: []server.AuthPrincipal{
			{ID: "admin", Token: workerSchemaAdmin, Role: server.RoleAdmin, Namespaces: []string{"*"}},
			{ID: "controller", Token: workerSchemaController, Role: server.RoleController, Namespaces: []string{"team"}},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	puts := make(chan workerSchemaPUT, 8)
	handler := srv.PublicHandler()
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			handler.ServeHTTP(w, r)
			return
		}
		if cancelOnBuiltin != nil && r.URL.Path == workerBuiltinSchemaPath {
			// Read to EOF so the HTTP/1 server can observe the client's disconnect.
			body, err := io.ReadAll(r.Body)
			if err != nil || !json.Valid(body) {
				t.Errorf("read canceled schema PUT body: valid JSON=%t, error=%v", json.Valid(body), err)
			}
			puts <- workerSchemaPUT{path: r.URL.Path}
			cancelOnBuiltin()
			select {
			case <-r.Context().Done():
			case <-time.After(workerSchemaFixtureWait):
				t.Error("schema PUT handler did not observe cancellation")
			}
			return
		}
		record := httptest.NewRecorder()
		handler.ServeHTTP(record, r)
		puts <- workerSchemaPUT{path: r.URL.Path, status: record.Code}
		for key, values := range record.Header() {
			w.Header()[key] = values
		}
		w.WriteHeader(record.Code)
		if _, err := w.Write(record.Body.Bytes()); err != nil {
			t.Errorf("write catalog response: %v", err)
		}
	}))
	t.Cleanup(httpServer.Close)
	return httpServer.URL, puts
}

type workerSchemaWarnings chan string

func (w workerSchemaWarnings) Write(p []byte) (int, error) {
	message := string(p)
	if strings.Contains(message, "sync executor schemas") {
		select {
		case w <- message:
		default: // Keep stderr writes nonblocking even if a broken worker repeats a warning.
		}
	}
	return len(p), nil
}

func registerSchemaCLIWorker(t *testing.T, ctx context.Context, serverURL, bearer, plugin string) workerSchemaWarnings {
	t.Helper()
	cmd := newWorkerCommand()
	warnings := make(workerSchemaWarnings, 8)
	cmd.SetErr(warnings)
	cfg := workerConfig{stateDir: t.TempDir(), id: "catalog-worker", maxConcurrency: 1, arch: runtime.GOARCH, serverURL: serverURL, serverToken: bearer}
	if plugin != "" {
		require.NoError(t, cmd.Flags().Set("executor-plugin", plugin))
		cfg.executorPlugins = []string{plugin}
	}
	prep, err := prepareWorker(ctx, cmd, cfg)
	require.NoError(t, err)
	dapr, port := startWorkerBlobDapr(t)
	api, err := daprclient.NewClientWithPort(port)
	require.NoError(t, err)
	t.Cleanup(api.Close)
	w, err := newTaskWorker(ctx, cmd, cfg, prep, func() daprclient.Client { return api })
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	require.Contains(t, w.SupportedExecutors(), "sandbox.container")
	if plugin != "" {
		require.Contains(t, w.SupportedExecutors(), "team.runner")
	}
	resp, err := w.RegisterOnce(ctx)
	require.NoError(t, err)
	require.True(t, resp.Registered)
	require.Len(t, dapr.registered, 1)
	return warnings
}

func awaitWorkerSchemaEvent[T any](t *testing.T, events <-chan T, description string) T {
	t.Helper()
	select {
	case got := <-events:
		return got
	case <-time.After(workerSchemaFixtureWait):
		t.Fatalf("timed out waiting for %s", description)
		var zero T
		return zero
	}
}

func assertWorkerSchemaPUT(t *testing.T, puts <-chan workerSchemaPUT, want workerSchemaPUT) {
	t.Helper()
	require.Equal(t, want, awaitWorkerSchemaEvent(t, puts, "schema PUT "+want.path))
}

func TestWorkerSchemaCatalogBuiltInRoundTrip(t *testing.T) {
	clearWorkerBlobEnv(t)
	url, puts := startWorkerSchemaCatalog(t, nil)
	api := client.New(url, workerSchemaAdmin)
	before, err := api.GetCatalog(t.Context(), "", "")
	require.NoError(t, err)
	require.Empty(t, before.Schemas)
	warnings := registerSchemaCLIWorker(t, t.Context(), url, workerSchemaAdmin, "")
	_, ok := any(container.New()).(executor.SchemaProvider)
	require.True(t, ok, "container must implement SchemaProvider")
	assertWorkerSchemaPUT(t, puts, workerSchemaPUT{workerBuiltinSchemaPath, http.StatusOK})
	catalog, err := api.GetCatalog(t.Context(), "nib", "sandbox.container")
	require.NoError(t, err)
	require.Len(t, catalog.Schemas, 1)
	require.False(t, catalog.Schemas[0].UpdatedAt.IsZero(), "schema store must stamp validated writes")
	provider, ok := any(container.New()).(executor.SchemaProvider)
	require.True(t, ok)
	want := provider.ExecutorSchemas()
	require.Len(t, want, 1)
	assertWorkerCatalogSchema(t, want[0], catalog.Schemas[0])
	require.Empty(t, puts)
	require.Empty(t, warnings)
}

func assertWorkerCatalogSchema(t *testing.T, want executor.ExecutorSchema, got client.ExecutorSchema) {
	t.Helper()
	wantJSON, err := json.Marshal(want)
	require.NoError(t, err)
	gotJSON, err := json.Marshal(got)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(gotJSON, &fields))
	delete(fields, "updated_at")
	gotJSON, err = json.Marshal(fields)
	require.NoError(t, err)
	require.JSONEq(t, string(wantJSON), string(gotJSON))
}

func TestWorkerSchemaCatalogPartial403(t *testing.T) {
	clearWorkerBlobEnv(t)
	plugin := createWorkerSchemaPlugin(t)
	url, puts := startWorkerSchemaCatalog(t, nil)
	warnings := registerSchemaCLIWorker(t, t.Context(), url, workerSchemaController, plugin)
	_, ok := any(container.New()).(executor.SchemaProvider)
	require.True(t, ok, "container must implement SchemaProvider")
	assertWorkerSchemaPUT(t, puts, workerSchemaPUT{workerBuiltinSchemaPath, http.StatusForbidden})
	assertWorkerSchemaPUT(t, puts, workerSchemaPUT{workerTeamSchemaPath, http.StatusOK})
	warning := awaitWorkerSchemaEvent(t, warnings, "schema sync warning after 403")
	require.Contains(t, warning, "FORBIDDEN_ROLE")
	require.Empty(t, puts)
	require.Empty(t, warnings)
	catalog, err := client.New(url, workerSchemaController).GetCatalog(t.Context(), "", "")
	require.NoError(t, err)
	require.Len(t, catalog.Schemas, 1)
	require.False(t, catalog.Schemas[0].UpdatedAt.IsZero())
	assertWorkerCatalogSchema(t, executor.ExecutorSchema{
		Service: "team", Executor: "team.runner", DisplayName: "Team Runner", Version: "v2.3.1",
		TaskKinds: []executor.TaskKindSchema{{
			Kind: "job", DisplayName: "Job", Description: "Runs a team job", Icon: "terminal",
			PayloadSchema: json.RawMessage(`{"type":"object"}`),
			Stages:        []executor.StageDefinition{{ID: "run", Label: "Running", Color: "#0088ff"}},
			Capabilities:  executor.TaskCapabilities{Pause: true, LiveQuery: true},
		}},
	}, catalog.Schemas[0])
}

func TestWorkerSchemaCatalogStopsOnCancellation(t *testing.T) {
	clearWorkerBlobEnv(t)
	plugin := createWorkerSchemaPlugin(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	url, puts := startWorkerSchemaCatalog(t, cancel)
	warnings := registerSchemaCLIWorker(t, ctx, url, workerSchemaAdmin, plugin)
	_, ok := any(container.New()).(executor.SchemaProvider)
	require.True(t, ok, "container must implement SchemaProvider")
	assertWorkerSchemaPUT(t, puts, workerSchemaPUT{path: workerBuiltinSchemaPath})
	warning := awaitWorkerSchemaEvent(t, warnings, "schema sync cancellation warning")
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Empty(t, puts)
	require.Empty(t, warnings)
	require.Contains(t, warning, "context canceled")
	require.NotContains(t, warning, workerTeamSchemaPath, "a canceled second client PUT would report its path")
	catalog, err := client.New(url, workerSchemaAdmin).GetCatalog(t.Context(), "", "")
	require.NoError(t, err)
	require.Empty(t, catalog.Schemas)
}

func TestWorkerSchemaSyncerStaysOnConfiguredOrigin(t *testing.T) {
	var crossOriginHits atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crossOriginHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer second.Close()
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Errorf("schema PUT method = %s, want PUT", r.Method)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer direct.Close()
	schemas := []executor.ExecutorSchema{{Service: "team", Executor: "team.runner", DisplayName: "Team Runner", Version: "v1"}}
	syncer, err := newWorkerSchemaSyncer(workerConfig{serverURL: direct.URL})
	require.NoError(t, err)
	require.NotNil(t, syncer)
	require.NoError(t, syncer.SyncSchemas(t.Context(), schemas))

	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Redirect(w, r, second.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirecting.Close()
	syncer, err = newWorkerSchemaSyncer(workerConfig{serverURL: redirecting.URL})
	require.NoError(t, err)
	err = syncer.SyncSchemas(t.Context(), schemas)
	require.Error(t, err)
	require.Contains(t, err.Error(), "refusing schema sync redirect")
	require.Zero(t, crossOriginHits.Load())
}

func createWorkerSchemaPlugin(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	name := workerSchemaPluginName
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(t.TempDir(), name)
	if runtime.GOOS != "windows" {
		if err := os.Link(exe, path); err == nil {
			return path
		}
	}
	data, err := os.ReadFile(exe)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o700))
	return path
}

const workerSchemaPluginName = "slice295d-schema-plugin"

func init() {
	endpoint := os.Getenv("NIB_EXECUTOR_ENDPOINT")
	if endpoint == "" || !isWorkerSchemaPluginExecutable() {
		return
	}
	if err := serveWorkerSchemaPlugin(context.Background(), endpoint); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(0)
}

func isWorkerSchemaPluginExecutable() bool {
	if len(os.Args) == 0 {
		return false
	}
	base := filepath.Base(os.Args[0])
	return base == workerSchemaPluginName || base == workerSchemaPluginName+".exe"
}

func serveWorkerSchemaPlugin(ctx context.Context, endpoint string) error {
	network, address, ok := strings.Cut(endpoint, "://")
	if !ok || address == "" {
		return fmt.Errorf("unexpected executor endpoint %q", endpoint)
	}
	lis, err := (&net.ListenConfig{}).Listen(ctx, network, address)
	if err != nil {
		return err
	}
	defer func() { _ = lis.Close() }()
	if network == "unix" {
		if err := os.Chmod(address, 0o600); err != nil {
			return err
		}
	}
	grpcServer := grpc.NewServer()
	pb.RegisterExecutorPluginServer(grpcServer, catalogSchemaPlugin{})
	return grpcServer.Serve(lis)
}

func TestWorkerSchemaCatalogPluginChild(t *testing.T) {
	endpoint := os.Getenv("NIB_EXECUTOR_ENDPOINT")
	if endpoint == "" {
		return
	}
	network, address, ok := strings.Cut(endpoint, "://")
	require.True(t, ok)
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), network, address)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })
	if network == "unix" {
		require.NoError(t, os.Chmod(address, 0o600))
	}
	grpcServer := grpc.NewServer()
	pb.RegisterExecutorPluginServer(grpcServer, catalogSchemaPlugin{})
	require.NoError(t, grpcServer.Serve(lis))
}

type catalogSchemaPlugin struct {
	pb.UnimplementedExecutorPluginServer
}

func (catalogSchemaPlugin) Handshake(context.Context, *pb.HandshakeRequest) (*pb.HandshakeResponse, error) {
	return &pb.HandshakeResponse{PluginName: "test-catalog", ProtocolVersion: 2, SupportedExecutors: []string{"team.runner"},
		Schemas: []*pb.ExecutorSchema{{Service: "team", Executor: "team.runner", DisplayName: "Team Runner", Version: "v2.3.1",
			TaskKinds: []*pb.TaskKindSchema{{
				Kind: "job", DisplayName: "Job", Description: "Runs a team job", Icon: "terminal",
				PayloadSchemaJson: []byte(`{"type":"object"}`),
				Stages:            []*pb.StageDefinition{{Id: "run", Label: "Running", Color: "#0088ff"}},
				Capabilities:      &pb.TaskCapabilities{Pause: true, LiveQuery: true},
			}},
		}},
	}, nil
}
