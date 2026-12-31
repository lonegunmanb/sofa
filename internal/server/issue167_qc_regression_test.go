package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	actorconfig "github.com/dapr/go-sdk/actor/config"
	daprclient "github.com/dapr/go-sdk/client"
	daprhttp "github.com/dapr/go-sdk/service/http"
	"github.com/go-chi/chi/v5"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	appconfig "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue167DaprRunActorWrapper exposes a *run.RunActor to the Dapr SDK actor callback while
// keeping the Tier 1 in-memory state manager and skipping the SDK's daprd-backed SaveState.
// The type name must be exported because the SDK reflection rejects unexported actor types.
type Issue167DaprRunActorWrapper struct {
	*run.RunActor
}

func (w *Issue167DaprRunActorWrapper) SetStateManager(actor.StateManagerContext) {}

func (w *Issue167DaprRunActorWrapper) SaveState(context.Context) error { return nil }

// issue167DaprHTTPClient forwards InvokeActor calls to the real go-sdk HTTP actor callback so
// tests exercise the production transport behavior (including error flattening) instead of a
// fake backend that injects pre-formatted sentinel strings.
type issue167DaprHTTPClient struct {
	daprclient.Client
	baseURL    string
	httpClient *http.Client
	failMethod string
}

// ImplActorClientStub binds the SDK actor client stub's method fields to real InvokeActor HTTP
// calls, mirroring the go-sdk GRPCClient.ImplActorClientStub proxy so tests exercise the actual
// serialized wire shape instead of stubbing the methods directly.
func (c *issue167DaprHTTPClient) ImplActorClientStub(stub actor.Client, _ ...actorconfig.Option) {
	v := reflect.ValueOf(stub)
	if !v.IsValid() || v.Kind() != reflect.Pointer || v.IsNil() {
		return
	}
	elem := v.Elem()
	if elem.Kind() != reflect.Struct {
		return
	}
	ctxType := reflect.TypeOf((*context.Context)(nil)).Elem()
	for i := 0; i < elem.NumField(); i++ {
		field := elem.Field(i)
		fieldType := elem.Type().Field(i)
		if !field.CanSet() || field.Kind() != reflect.Func {
			continue
		}
		ft := field.Type()
		if ft.NumIn() != 2 || ft.NumOut() != 2 || !ft.In(0).Implements(ctxType) || ft.Out(0).Kind() != reflect.Pointer {
			continue
		}
		methodName := fieldType.Name
		field.Set(reflect.MakeFunc(ft, func(in []reflect.Value) []reflect.Value {
			ctx, _ := in[0].Interface().(context.Context)
			if ctx == nil {
				ctx = context.Background()
			}
			var data []byte
			if !in[1].IsNil() {
				var err error
				data, err = json.Marshal(in[1].Interface())
				if err != nil {
					return []reflect.Value{reflect.New(ft.Out(0).Elem()), reflect.ValueOf(err)}
				}
			}
			resp, err := c.InvokeActor(ctx, &daprclient.InvokeActorRequest{
				ActorType: stub.Type(), ActorID: stub.ID(), Method: methodName, Data: data,
			})
			out := reflect.New(ft.Out(0).Elem())
			if err != nil {
				return []reflect.Value{out, reflect.ValueOf(err)}
			}
			if len(resp.Data) > 0 {
				if uerr := json.Unmarshal(resp.Data, out.Interface()); uerr != nil {
					return []reflect.Value{out, reflect.ValueOf(uerr)}
				}
			}
			return []reflect.Value{out, reflect.Zero(ft.Out(1))}
		}))
	}
}

func (c *issue167DaprHTTPClient) InvokeActor(ctx context.Context, req *daprclient.InvokeActorRequest) (*daprclient.InvokeActorResponse, error) {
	if c.failMethod != "" && req.Method == c.failMethod {
		return nil, fmt.Errorf("injected transport failure for %s", req.Method)
	}
	url := fmt.Sprintf("%s/actors/%s/%s/method/%s", c.baseURL, req.ActorType, req.ActorID, req.Method)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(req.Data))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("dapr actor invoke failed: status %d body %s", resp.StatusCode, string(body))
	}
	return &daprclient.InvokeActorResponse{Data: body}, nil
}

func issue167ReservePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

// newIssue167DaprActorService starts the real go-sdk HTTP actor callback for one RunActor.
func newIssue167DaprActorService(t *testing.T, runActor *run.RunActor) (baseURL string, stop func()) {
	t.Helper()
	port := issue167ReservePort(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	svc := daprhttp.NewServiceWithMux(addr, chi.NewRouter())
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return &Issue167DaprRunActorWrapper{RunActor: runActor}
	})
	go func() {
		_ = svc.Start()
	}()
	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 10*time.Millisecond)
	return "http://" + addr, func() { _ = svc.Stop() }
}

const issue167QC001TwoWorkerPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "default" {
  runtime = "podman"
  image   = "example.invalid/go:1.27"
}
harness "copilot" {}
worker "docs" {
  upstream       = source.project
  model          = "gpt-5"
  system_prompt  = "Edit the docs."
  writable_paths = ["src/"]
}
worker "later" {
  upstream       = worker.docs
  model          = "gpt-5"
  system_prompt  = "Do the downstream work."
  writable_paths = ["src/"]
}
`

func issue167QC001Bundle(t *testing.T, store blob.Store, runID, planText string) blob.ObjectMeta {
	t.Helper()
	cfgDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "main.sofa.hcl"), []byte(planText), 0o600))
	loaded, diags, err := appconfig.LoadDirectoryContext(t.Context(), cfgDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())
	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: t.Context(), Directory: cfgDir, BundlePath: "config"})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())
	compiled, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	archive := filepath.Join(t.TempDir(), "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archive, compiled, plan.ArchiveSource{ConfigDir: cfgDir}))
	data, err := os.ReadFile(archive)
	require.NoError(t, err)
	meta, err := store.Put(t.Context(), "runs/"+runID+"/plan/plan.sofaplan", bytes.NewReader(data), "")
	require.NoError(t, err)
	return meta
}

// newIssue167QC001Fixture wires the real go-sdk HTTP actor callback, a RunActor and daprBackend
// so the public grant endpoint exercises the actual Dapr transport seam.
func newIssue167QC001Fixture(t *testing.T, runID, planText string) (http.Handler, *run.RunActor, *issue167DaprHTTPClient) {
	t.Helper()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	runActor := run.NewRunActor(run.RunOptions{
		Hooks: sofahooks.SofaRunHooks{}, BlobStore: store, BundleCacheRoot: t.TempDir(),
		GitAdapter: issue167RefreshGit{}, NibClient: &issue167RefreshClient{},
	})
	runActor.SetID(runID)
	runActor.SetStateManager(actorrt.NewMemStateManager())
	baseURL, stop := newIssue167DaprActorService(t, runActor)
	t.Cleanup(func() {
		// The go-sdk actor runtime is a process-global manager keyed only by actor ID, so release
		// this run's cached actor container before the next fixture registers its own factory.
		if req, err := http.NewRequest(http.MethodDelete, baseURL+"/actors/"+run.RunActorType+"/"+runID, nil); err == nil {
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}
		stop()
	})

	bundle := issue167QC001Bundle(t, store, runID, planText)
	started, err := runActor.StartRun(t.Context(), &run.StartRunReq{
		RunID: runID, PlanBlobKey: bundle.Key, PlanSHA256: bundle.SHA256,
	})
	require.NoError(t, err)
	require.True(t, started.Accepted, "%+v", started)

	client := &issue167DaprHTTPClient{baseURL: baseURL, httpClient: &http.Client{Timeout: 5 * time.Second}}
	backend := NewDaprBackend(func() daprclient.Client { return client })
	srv, err := New(Config{APIToken: issue167Token, Backend: backend, BlobStore: store})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, srv.Stop(context.Background())) })
	return srv.PublicHandler(), runActor, client
}

func TestIssue167QC001_DaprGrantErrorWire(t *testing.T) {
	// NewDefaultActorContainerContext unconditionally dials daprd via dapr.NewClient(). Point it
	// at an unparsable endpoint so that dial fails immediately instead of blocking 5s per call;
	// the wrapper above no-ops SetStateManager and SaveState so no sidecar is needed.
	t.Setenv("DAPR_GRPC_ENDPOINT", "bogus://no-daprd")

	t.Run("cumulative cap rejection surfaces as 400 across real Dapr transport", func(t *testing.T) {
		runID := "run-167-cap"
		h, runActor, _ := newIssue167QC001Fixture(t, runID, issue167RefreshPlan)
		const grantBatches = 4
		const grantsPerBatch = nibsession.MaxWritablePathGrants / grantBatches
		for batch := 0; batch < grantBatches; batch++ {
			paths := make([]string, grantsPerBatch)
			for i := range paths {
				paths[i] = fmt.Sprintf("gen%d/", batch*grantsPerBatch+i)
			}
			_, err := runActor.GrantNodeWritablePaths(t.Context(), &run.GrantNodeWritablePathsReq{
				RunID: runID, NodeAddr: issue167RefreshNode, Paths: paths,
			})
			require.NoError(t, err)
		}
		rec := issue167Request(t, h, http.MethodPost, "/api/v1/runs/"+runID+"/nodes/"+issue167RefreshNode+"/writable-paths", issue167Token,
			map[string]any{"paths": []string{"overflow/"}, "reason": "exceeds cap"})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})

	t.Run("unresolved scope rejection surfaces as 409 across real Dapr transport", func(t *testing.T) {
		runID := "run-167-unresolved"
		h, _, _ := newIssue167QC001Fixture(t, runID, issue167QC001TwoWorkerPlan)
		rec := issue167Request(t, h, http.MethodPost, "/api/v1/runs/"+runID+"/nodes/"+"worker.later"+"/writable-paths", issue167Token,
			map[string]any{"paths": []string{"docs/"}, "reason": "unresolved"})
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	})

	t.Run("actual transport failure remains 500", func(t *testing.T) {
		runID := "run-167-transport"
		h, _, client := newIssue167QC001Fixture(t, runID, issue167RefreshPlan)
		client.failMethod = "GrantNodeWritablePathsRPC"
		rec := issue167Request(t, h, http.MethodPost, "/api/v1/runs/"+runID+"/nodes/"+issue167RefreshNode+"/writable-paths", issue167Token,
			map[string]any{"paths": []string{"docs/"}, "reason": "transport"})
		assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	})
}
