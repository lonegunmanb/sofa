package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/blob"
	appcfg "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/internal/server"
	specpkg "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testToken = "test-secret-token-123"

// buildPlanArchiveWithVars compiles files under a private config dir with an optional var config
// dir, so fixtures can declare required input variables without defaults.
func buildPlanArchiveWithVars(t *testing.T, files map[string]string, vars map[string]any) []byte {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "cfg")
	for name, body := range files {
		target := filepath.Join(cfgDir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		require.NoError(t, os.WriteFile(target, []byte(body), 0o600))
	}

	var varDir string
	args := planner.ConfigArgs{Context: ctx, Directory: cfgDir, BundlePath: "config"}
	if vars != nil {
		varDir = filepath.Join(tmpDir, "vars")
		require.NoError(t, os.MkdirAll(varDir, 0o755))
		raw, err := json.Marshal(vars)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(varDir, "run.auto.sofavars.json"), raw, 0o600))
		args.VarConfigDir = &varDir
	}

	loaded, diags, err := appcfg.LoadDirectoryContext(ctx, cfgDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(args)
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())
	planned, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	archivePath := filepath.Join(tmpDir, "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{ConfigDir: cfgDir}))
	raw, err := os.ReadFile(archivePath)
	require.NoError(t, err)
	return raw
}

// seedRun stores archive under the canonical plan blob key and registers a finished-looking run.
func seedRun(t *testing.T, store blob.Store, backend *memBackend, runID, namespace string, archive []byte, withSHA bool) string {
	t.Helper()
	key := fmt.Sprintf("runs/%s/plan/plan.sofaplan", runID)
	sum := sha256.Sum256(archive)
	sha := hex.EncodeToString(sum[:])
	if !withSHA {
		sha = ""
	}
	_, err := store.Put(context.Background(), key, bytes.NewReader(archive), sha)
	require.NoError(t, err)

	backend.mu.Lock()
	defer backend.mu.Unlock()
	backend.runs[runID] = &run.GetRunStateResp{
		RunID:       runID,
		Namespace:   namespace,
		Status:      run.RunStatusRunning,
		PlanBlobKey: key,
		PlanSHA256:  sha,
	}
	return key
}

func doJSON(t *testing.T, method, url, body string) (*http.Response, []byte) {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+testToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw := new(bytes.Buffer)
	_, err = raw.ReadFrom(resp.Body)
	require.NoError(t, err)
	return resp, raw.Bytes()
}

type runVarItem struct {
	Name        string          `json:"name"`
	Kind        string          `json:"kind"`
	TypeExpr    string          `json:"type_expr"`
	Description string          `json:"description"`
	Sensitive   bool            `json:"sensitive"`
	Nullable    bool            `json:"nullable"`
	HasDefault  bool            `json:"has_default"`
	IsCustom    bool            `json:"is_custom"`
	IsSet       bool            `json:"is_set"`
	SourceScope string          `json:"source_scope"`
	Value       json.RawMessage `json:"value"`
}

type runVarsResp struct {
	RunID      string       `json:"run_id"`
	Namespace  string       `json:"namespace"`
	PlanSHA256 string       `json:"plan_sha256"`
	Vars       []runVarItem `json:"vars"`
}

func findVar(t *testing.T, vars []runVarItem, name string) runVarItem {
	t.Helper()
	for _, item := range vars {
		if item.Name == name {
			return item
		}
	}
	t.Fatalf("variable %q not present in %v", name, vars)
	return runVarItem{}
}

func collectModuleAddresses(planned *plan.Plan, prefix string, dst *[]string) {
	if planned == nil {
		return
	}
	for _, node := range planned.Nodes() {
		if node.Kind != "module" || node.Module == nil {
			continue
		}
		addr := node.Module.CanonicalAddress
		if addr == "" {
			addr = node.CanonicalAddress
		}
		*dst = append(*dst, prefix+addr)
		collectModuleAddresses(node.Module.Plan, "", dst)
	}
}

// TestVarsCRUDAndZeroHintSensitiveMasking covers the three /vars endpoints, their error mapping and
// the zero-hint rule on both /vars and /runs/{run_id}/vars.
func TestVarsCRUDAndZeroHintSensitiveMasking(t *testing.T) {
	srv, backend, store := newTestServer(t, nil)
	require.NoError(t, backend.UpsertVars2(context.Background(), config.ScopeNamespace, "default", "", []config.VarInput{
		{Name: "region", Value: json.RawMessage(`"eu-west-1"`)},
	}))

	archive := buildPlanArchiveWithVars(t, map[string]string{"main.sofa.hcl": `
variable "api_key" {
  type      = string
  sensitive = true
}

variable "region" {
  type    = string
  default = "us-east-1"
}

source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
model_provider "gemini" {
  type     = "openai"
  endpoint = "https://example.com/v1"
  api_key  = var.api_key
}
harness "copilot" {}
sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}
worker "step1" {
  upstream      = source.repo
  sandbox       = sandbox.sb
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
`}, map[string]any{"api_key": "sk-live-super-secret"})
	seedRun(t, store, backend, "run-vars", "default", archive, true)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	// Unauthenticated requests are refused before any handler runs.
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/vars", nil)
	require.NoError(t, err)
	unauthResp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = unauthResp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, unauthResp.StatusCode)

	// Invalid scope is a client error, not a 500.
	resp, raw := doJSON(t, http.MethodGet, ts.URL+"/api/v1/vars?scope=bogus", "")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))

	// A sensitive entry is stored but never echoed back.
	resp, raw = doJSON(t, http.MethodPut, ts.URL+"/api/v1/vars", `{
      "scope":"namespace","namespace":"default","entries":[
        {"name":"api_key","value":"\"sk-from-store\"","sensitive":true},
        {"name":"parallelism","value":"3","sensitive":false}]}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var putResp struct {
		Updated []string `json:"updated"`
	}
	require.NoError(t, json.Unmarshal(raw, &putResp))
	assert.Equal(t, []string{"api_key", "parallelism"}, putResp.Updated)

	// Same name with a conflicting sensitivity kind is a 409.
	resp, raw = doJSON(t, http.MethodPut, ts.URL+"/api/v1/vars", `{
      "scope":"namespace","namespace":"default","entries":[
        {"name":"api_key","value":"\"different\"","sensitive":false}]}`)
	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), config.ErrKindConflict.Error())

	// An invalid variable name is a 400.
	resp, raw = doJSON(t, http.MethodPut, ts.URL+"/api/v1/vars", `{
      "scope":"namespace","namespace":"default","entries":[
        {"name":"1bad","value":"\"x\"","sensitive":false}]}`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))

	resp, raw = doJSON(t, http.MethodGet, ts.URL+"/api/v1/vars?scope=namespace&namespace=default", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var listResp struct {
		Scope     string                `json:"scope"`
		Namespace string                `json:"namespace"`
		Vars      []config.VarEntryView `json:"vars"`
	}
	require.NoError(t, json.Unmarshal(raw, &listResp))
	assert.Equal(t, "namespace", listResp.Scope)
	assert.Equal(t, "default", listResp.Namespace)
	apiKeyEntry := config.VarEntryView{}
	for _, entry := range listResp.Vars {
		if entry.Name == "api_key" {
			apiKeyEntry = entry
		}
	}
	require.True(t, apiKeyEntry.Sensitive)
	assert.Empty(t, apiKeyEntry.Value, "sensitive value must never be serialized")
	assert.NotContains(t, string(raw), "sk-from-store")

	// /runs/{run_id}/vars: the plan declares api_key sensitive, so it is masked even though the
	// namespace tier also holds a plaintext value.
	resp, raw = doJSON(t, http.MethodGet, ts.URL+"/api/v1/runs/run-vars/vars", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var runVars runVarsResp
	require.NoError(t, json.Unmarshal(raw, &runVars))
	assert.Equal(t, "run-vars", runVars.RunID)
	assert.Equal(t, "default", runVars.Namespace)

	apiKey := findVar(t, runVars.Vars, "api_key")
	assert.True(t, apiKey.Sensitive)
	assert.True(t, apiKey.IsSet)
	assert.Equal(t, "null", string(apiKey.Value), "sensitive plan variables must emit null values")
	assert.NotContains(t, string(raw), "sk-live-super-secret")
	assert.NotContains(t, string(raw), "sk-from-store")
	// No length, prefix or mask hint may leak either.
	assert.NotContains(t, string(raw), "***")
	assert.NotContains(t, string(raw), "<sensitive>")

	region := findVar(t, runVars.Vars, "region")
	assert.False(t, region.Sensitive)
	assert.Equal(t, "namespace", region.SourceScope)
	assert.JSONEq(t, `"eu-west-1"`, string(region.Value))

	// Unknown run is a 404.
	resp, raw = doJSON(t, http.MethodGet, ts.URL+"/api/v1/runs/run-nope/vars", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, string(raw))

	// Deletion is idempotent.
	resp, raw = doJSON(t, http.MethodDelete, ts.URL+"/api/v1/vars/parallelism?scope=namespace&namespace=default", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.JSONEq(t, `{"deleted":true}`, string(raw))
	resp, raw = doJSON(t, http.MethodDelete, ts.URL+"/api/v1/vars/parallelism?scope=namespace&namespace=default", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.JSONEq(t, `{"deleted":false}`, string(raw))
}

// TestForkRunOverridesVariablesValidatesAndStartsNewRun is the end-to-end fork contract.
func TestForkRunOverridesVariablesValidatesAndStartsNewRun(t *testing.T) {
	srv, backend, store := newTestServer(t, nil)

	archive := buildPlanArchiveWithVars(t, map[string]string{
		"main.sofa.hcl": `
variable "parallelism" {
  type    = number
  default = 2
  validation {
    condition     = var.parallelism >= 1
    error_message = "parallelism must be at least 1"
  }
}

variable "api_key" {
  type      = string
  sensitive = true
}

variable "enable_opt" {
  type    = bool
  default = false
}

source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
model_provider "gemini" {
  type     = "openai"
  endpoint = "https://example.com/v1"
  api_key  = var.api_key
}
harness "copilot" {}
sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}
worker "step1" {
  upstream      = source.repo
  sandbox       = sandbox.sb
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
module "opt" {
  source   = "./modules/opt"
  for_each = toset(var.enable_opt ? ["1"] : ["0"])
}
`,
		"modules/opt/opt.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}
worker "check" {
  upstream      = { source = source.project, ref = "main" }
  model         = "gemini-2.5-pro"
  system_prompt = "check"
}
`,
	}, map[string]any{
		"parallelism": 2,
		"api_key":     "sk-original-secret",
		"enable_opt":  false,
	})
	seedRun(t, store, backend, "run-origin", "default", archive, true)

	// The old run owns a run-scoped container secret that must never survive the fork.
	_, err := backend.UpsertConfig(context.Background(), &config.UpsertEntriesReq{
		Scope:   config.ScopeRun,
		RunID:   "run-origin",
		Entries: []config.EntryInput{{Name: "OLD_RUN_TOKEN", Value: "old-run-value", IsSecret: true}},
	})
	require.NoError(t, err)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	// A value that violates the HCL validation block is rejected without starting a run.
	resp, raw := doJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/run-origin/fork", `{
      "persist_scope":"","vars":{"parallelism":0}}`)
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "parallelism must be at least 1")
	assert.NotContains(t, string(raw), "sk-original-secret")

	// A successful fork persists namespace scope, recompiles, and starts a brand-new run.
	resp, raw = doJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/run-origin/fork", `{
      "persist_scope":"namespace","vars":{"parallelism":4,"enable_opt":true}}`)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	var forkResp struct {
		RunID      string `json:"run_id"`
		Namespace  string `json:"namespace"`
		Status     string `json:"status"`
		PlanSHA256 string `json:"plan_sha256"`
	}
	require.NoError(t, json.Unmarshal(raw, &forkResp))
	require.NotEmpty(t, forkResp.RunID)
	assert.NotEqual(t, "run-origin", forkResp.RunID)
	assert.Equal(t, "default", forkResp.Namespace)
	assert.NotEmpty(t, forkResp.PlanSHA256)

	// The namespace tier received the persisted overrides.
	nsVars, err := backend.ListVars(context.Background(), &config.ListVarsReq{Scope: config.ScopeNamespace, Namespace: "default"})
	require.NoError(t, err)
	persisted := map[string]string{}
	for _, v := range nsVars.Vars {
		persisted[v.Name] = string(v.Value)
	}
	assert.JSONEq(t, `4`, persisted["parallelism"])
	assert.JSONEq(t, `true`, persisted["enable_opt"])

	// Exactly one StartRun reached the backend, carrying the new run scope.
	backend.mu.Lock()
	startCalls := append([]run.StartRunReq(nil), backend.startCalls...)
	backend.mu.Unlock()
	require.Len(t, startCalls, 1)
	assert.Equal(t, forkResp.RunID, startCalls[0].RunID)

	// The old run-scoped secret was neither copied nor referenced by the new run.
	for key, rec := range backend.secrets {
		if rec.meta.Scope == config.ScopeRun {
			assert.Equal(t, "run-origin", rec.meta.RunID, "no run-scoped secret may be created for a fork")
			assert.NotEqual(t, forkResp.RunID, rec.meta.RunID)
		}
		assert.NotContains(t, key, forkResp.RunID)
	}

	// Re-load the exported archive: the for_each module now exists and api_key survived.
	newArchive := loadArchiveBytes(t, store, startCalls[0].PlanBlobKey)
	var moduleAddrs []string
	collectModuleAddresses(newArchive.Plan, "", &moduleAddrs)
	require.NotEmpty(t, moduleAddrs, "enable_opt=true must materialize module.opt")
	assert.Contains(t, strings.Join(moduleAddrs, ","), "opt")

	varsVal, ok := newArchive.Plan.Context()["var"]
	require.True(t, ok)
	apiKeyVal := varsVal.GetAttr("api_key")
	unmarkedKey, _ := apiKeyVal.UnmarkDeep()
	assert.Equal(t, "sk-original-secret", unmarkedKey.AsString())
	assert.True(t, specpkg.IsSensitive(apiKeyVal), "the fork must keep api_key sensitive")
	assert.Equal(t, "4", varsVal.GetAttr("parallelism").AsBigFloat().Text('f', -1))
}

// TestForkRunRedactsSensitiveNewCustomValuesFromCompileDiagnostics guards the fork
// error-redaction contract: a `new_custom` entry flagged `sensitive` must be classified before the
// compile diagnostic is scrubbed, so its plaintext can never reach the 422 response body.
func TestForkRunRedactsSensitiveNewCustomValuesFromCompileDiagnostics(t *testing.T) {
	srv, backend, store := newTestServer(t, nil)

	const (
		sensitiveLeak = "sk-new-custom-sensitive-leak"
		publicLeak    = "public-new-custom-value"
	)

	// `file()` echoes its path argument verbatim, so routing a variable through it yields a
	// diagnostic that contains the raw value. The original snapshot points at a file that exists
	// (the config itself), so only the fork's overrides fail to compile.
	archive := buildPlanArchiveWithVars(t, map[string]string{
		"main.sofa.hcl": `
variable "custom_secret" {
  type      = string
  sensitive = true
}

variable "public_flag" {
  type = string
}

locals {
  leaked = file(var.custom_secret)
  public = file(var.public_flag)
}

source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
model_provider "gemini" {
  type     = "openai"
  endpoint = "https://example.com/v1"
  api_key  = "static-key"
}
harness "copilot" {}
sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}
worker "step1" {
  upstream      = source.repo
  sandbox       = sandbox.sb
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
`,
	}, map[string]any{
		"custom_secret": "main.sofa.hcl",
		"public_flag":   "main.sofa.hcl",
	})
	seedRun(t, store, backend, "run-redact", "default", archive, true)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, raw := doJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/run-redact/fork", `{
      "persist_scope":"",
      "new_custom":[
        {"name":"custom_secret","value":"\"`+sensitiveLeak+`\"","sensitive":true},
        {"name":"public_flag","value":"\"`+publicLeak+`\"","sensitive":false}
      ]}`)
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, string(raw))

	var envelope struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &envelope))
	require.NotEmpty(t, envelope.Error)
	assert.NotContains(t, envelope.Error, sensitiveLeak,
		"sensitive new_custom values must be scrubbed from the 422 diagnostic")
	assert.Contains(t, envelope.Error, publicLeak,
		"non-sensitive values stay readable so operators can debug the fork")
}

func loadArchiveBytes(t *testing.T, store blob.Store, key string) *plan.LoadedArchive {
	t.Helper()
	rc, _, err := store.Get(context.Background(), key, "")
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()

	dir := t.TempDir()
	path := filepath.Join(dir, "plan.sofaplan")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	require.NoError(t, err)
	_, err = f.ReadFrom(rc)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	loaded, err := plan.LoadArchive(path, filepath.Join(dir, "extract"), plan.LoadArchiveOptions{})
	require.NoError(t, err)
	return loaded
}

// TestGetRunVarsCachesImmutablePlanArchiveBySHA256 proves the archive is downloaded once per cache
// key and that the bounded FIFO cache never exceeds its capacity.
func TestGetRunVarsCachesImmutablePlanArchiveBySHA256(t *testing.T) {
	backend := newMemBackend()
	inner, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	store := newCountingStore(inner)

	srv, err := server.New(server.Config{
		PublicAddr: "127.0.0.1:0",
		APIToken:   testToken,
		Backend:    backend,
		BlobStore:  store,
	})
	require.NoError(t, err)

	archive := buildPlanArchiveWithVars(t, map[string]string{"main.sofa.hcl": `
variable "region" {
  type    = string
  default = "us-east-1"
}
source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
model_provider "gemini" {
  type     = "openai"
  endpoint = "https://example.com/v1"
  api_key  = "literal"
}
harness "copilot" {}
sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}
worker "step1" {
  upstream      = source.repo
  sandbox       = sandbox.sb
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
`}, nil)
	key := seedRun(t, inner, backend, "run-cache", "default", archive, true)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	for i := 0; i < 3; i++ {
		resp, raw := doJSON(t, http.MethodGet, ts.URL+"/api/v1/runs/run-cache/vars", "")
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	}
	assert.Equal(t, 1, store.getCount(key), "three sequential reads must download the archive once")

	// Distinct cache keys keep the projection bounded at the documented capacity.
	const capacity = 128
	for i := 0; i < capacity+1; i++ {
		runID := fmt.Sprintf("run-evict-%03d", i)
		seedRun(t, inner, backend, runID, "default", archive, false)
		resp, raw := doJSON(t, http.MethodGet, ts.URL+"/api/v1/runs/"+runID+"/vars", "")
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	}
	assert.LessOrEqual(t, srv.PlanVarsCacheSize(), capacity)
	assert.Equal(t, capacity, srv.PlanVarsCacheSize())

	// run-cache keyed by PlanSHA256 sat first, so it has been evicted; the key is fetched again.
	firstCount := store.getCount(key)
	resp, raw := doJSON(t, http.MethodGet, ts.URL+"/api/v1/runs/run-cache/vars", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Equal(t, firstCount+1, store.getCount(key), "an evicted entry must be re-fetched")
}

// TestForkRunRejectsHostSandboxOutsideDevMode keeps fork parity with handleCreateRun.
func TestForkRunRejectsHostSandboxOutsideDevMode(t *testing.T) {
	srv, backend, store := newTestServer(t, nil)

	archive := buildTestSofaplanBytesWithFiles(t, map[string]string{"main.sofa.hcl": `
source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
sandbox "dev" {
  runtime = "host"
}
model_provider "gemini" {
  type     = "openai"
  endpoint = "https://example.com/v1"
  api_key  = "literal"
}
harness "copilot" {}
worker "step1" {
  upstream      = source.repo
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
`})
	seedRun(t, store, backend, "run-host", "default", archive, true)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, raw := doJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/run-host/fork", `{}`)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, string(raw))
	var hostErr struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &hostErr))
	assert.Contains(t, hostErr.Error, `sandbox runtime "host" is only allowed in single-node "sofa server --dev" mode`)
}

// TestForkRunPreflightUsesNewRunScope proves the old run-scoped secret cannot satisfy the new run.
func TestForkRunPreflightUsesNewRunScope(t *testing.T) {
	srv, backend, store := newTestServer(t, nil)

	archive := buildTestSofaplanBytesWithFiles(t, map[string]string{"main.sofa.hcl": `
source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
model_provider "gemini" {
  type     = "openai"
  endpoint = "https://example.com/v1"
  api_key  = "literal"
}
harness "copilot" {
  env_refs = {
    DEPLOY_TOKEN = "DEPLOY_TOKEN"
  }
}
sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}
worker "step1" {
  upstream      = source.repo
  sandbox       = sandbox.sb
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
`})
	seedRun(t, store, backend, "run-pre", "default", archive, true)

	// Only the source run holds the secret, at run scope.
	_, err := backend.UpsertConfig(context.Background(), &config.UpsertEntriesReq{
		Scope:   config.ScopeRun,
		RunID:   "run-pre",
		Entries: []config.EntryInput{{Name: "DEPLOY_TOKEN", Value: "old-secret", IsSecret: true}},
	})
	require.NoError(t, err)

	pf, err := backend.PreflightCheck(context.Background(), &config.PreflightCheckReq{
		Namespace:    "default",
		RunID:        "run-pre",
		RequiredKeys: []string{"DEPLOY_TOKEN"},
	})
	require.NoError(t, err)
	require.True(t, pf.OK, "the source run itself is satisfied by its run-scoped secret")

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, raw := doJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/run-pre/fork", `{}`)
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "DEPLOY_TOKEN")

	backend.mu.Lock()
	startCount := len(backend.startCalls)
	backend.mu.Unlock()
	assert.Zero(t, startCount, "a failed preflight must never start a run")

	// Providing the secret at namespace scope makes the same fork succeed.
	_, err = backend.UpsertConfig(context.Background(), &config.UpsertEntriesReq{
		Scope:     config.ScopeNamespace,
		Namespace: "default",
		Entries:   []config.EntryInput{{Name: "DEPLOY_TOKEN", Value: "namespace-secret", IsSecret: true}},
	})
	require.NoError(t, err)

	resp, raw = doJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/run-pre/fork", `{}`)
	assert.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
}

// UpsertVars2 mirrors the ConfigActor semantics needed by fixtures.
func (b *memBackend) UpsertVars2(ctx context.Context, scope config.Scope, ns, runID string, entries []config.VarInput) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	normalized := ns
	if scope == config.ScopeNamespace {
		normalized = config.NormalizeNamespace(ns)
	} else {
		normalized = ""
	}
	if b.vars == nil {
		b.vars = make(map[string]storedTestVar)
	}
	for _, entry := range entries {
		b.vars[cfgKey(scope, normalized, runID, entry.Name)] = storedTestVar{value: entry.Value, sensitive: entry.Sensitive}
	}
	return nil
}

// ListVars reports name-sorted views and always strips sensitive values, mirroring ConfigActor.
func (b *memBackend) ListVars(_ context.Context, req *config.ListVarsReq) (*config.ListVarsResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	scope, ns, runID, err := normalizeTestScope(req.Scope, req.Namespace, req.RunID)
	if err != nil {
		return nil, err
	}
	resp := &config.ListVarsResp{Scope: scope, Namespace: ns, RunID: runID}
	prefix := cfgKey(scope, ns, runID, "")
	for key, item := range b.vars {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		name := strings.TrimPrefix(key, prefix)
		view := config.VarEntryView{
			Name:      name,
			Sensitive: item.sensitive,
			IsSet:     true,
			Scope:     scope,
			Namespace: ns,
			RunID:     runID,
		}
		if !item.sensitive {
			view.Value = item.value
		}
		resp.Vars = append(resp.Vars, view)
	}
	sort.Slice(resp.Vars, func(i, j int) bool { return resp.Vars[i].Name < resp.Vars[j].Name })
	return resp, nil
}

// UpsertVars mirrors ConfigActor UpsertVars including same-scope kind conflicts.
func (b *memBackend) UpsertVars(_ context.Context, req *config.UpsertVarsReq) (*config.UpsertVarsResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	scope, ns, runID, err := normalizeTestScope(req.Scope, req.Namespace, req.RunID)
	if err != nil {
		return nil, err
	}
	if b.vars == nil {
		b.vars = make(map[string]storedTestVar)
	}
	updated := make([]string, 0, len(req.Entries))
	for _, entry := range req.Entries {
		if err := config.ValidateKeyName(entry.Name); err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(entry.Value)) == 0 {
			return nil, fmt.Errorf("%w: %s", config.ErrInvalidVarValue, entry.Name)
		}
		key := cfgKey(scope, ns, runID, entry.Name)
		if existing, ok := b.vars[key]; ok && existing.sensitive != entry.Sensitive {
			return nil, fmt.Errorf("%w: %s", config.ErrKindConflict, entry.Name)
		}
		b.vars[key] = storedTestVar{value: append(json.RawMessage(nil), entry.Value...), sensitive: entry.Sensitive}
		updated = append(updated, entry.Name)
	}
	sort.Strings(updated)
	return &config.UpsertVarsResp{Updated: updated}, nil
}

// DeleteVar removes one variable and reports whether it existed.
func (b *memBackend) DeleteVar(_ context.Context, req *config.DeleteVarReq) (*config.DeleteVarResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	scope, ns, runID, err := normalizeTestScope(req.Scope, req.Namespace, req.RunID)
	if err != nil {
		return nil, err
	}
	if err := config.ValidateKeyName(req.Name); err != nil {
		return nil, err
	}
	key := cfgKey(scope, ns, runID, req.Name)
	if _, ok := b.vars[key]; !ok {
		return &config.DeleteVarResp{Deleted: false}, nil
	}
	delete(b.vars, key)
	return &config.DeleteVarResp{Deleted: true}, nil
}

// ResolveVarsForPlan overlays Global -> Namespace -> Run and reports the winning scope per name.
func (b *memBackend) ResolveVarsForPlan(_ context.Context, req *config.ResolveVarsForPlanReq) (*config.ResolveVarsForPlanResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ns := config.NormalizeNamespace(req.Namespace)
	runID := strings.TrimSpace(req.RunID)

	resp := &config.ResolveVarsForPlanResp{
		Values:       make(map[string]json.RawMessage),
		SourceScopes: make(map[string]config.Scope),
	}
	sensitive := make(map[string]struct{})
	for _, tier := range []struct {
		scope config.Scope
		ns    string
		runID string
	}{
		{config.ScopeGlobal, "", ""},
		{config.ScopeNamespace, ns, ""},
		{config.ScopeRun, "", runID},
	} {
		if tier.scope == config.ScopeRun && runID == "" {
			continue
		}
		prefix := cfgKey(tier.scope, tier.ns, tier.runID, "")
		for key, item := range b.vars {
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			name := strings.TrimPrefix(key, prefix)
			resp.Values[name] = append(json.RawMessage(nil), item.value...)
			resp.SourceScopes[name] = tier.scope
			if item.sensitive {
				sensitive[name] = struct{}{}
			}
		}
	}
	for name := range sensitive {
		resp.SensitiveNames = append(resp.SensitiveNames, name)
	}
	sort.Strings(resp.SensitiveNames)
	return resp, nil
}

func normalizeTestScope(scope config.Scope, ns, runID string) (config.Scope, string, string, error) {
	switch scope {
	case config.ScopeGlobal:
		if strings.TrimSpace(runID) != "" || strings.TrimSpace(ns) != "" {
			return "", "", "", fmt.Errorf("%w: global scope takes no qualifiers", config.ErrInvalidScope)
		}
		return config.ScopeGlobal, "", "", nil
	case config.ScopeNamespace:
		if strings.TrimSpace(runID) != "" {
			return "", "", "", fmt.Errorf("%w: namespace scope takes no run_id", config.ErrInvalidScope)
		}
		return config.ScopeNamespace, config.NormalizeNamespace(ns), "", nil
	case config.ScopeRun:
		trimmed := strings.TrimSpace(runID)
		if trimmed == "" {
			return "", "", "", fmt.Errorf("%w: run_id is required for run scope", config.ErrInvalidScope)
		}
		return config.ScopeRun, "", trimmed, nil
	default:
		return "", "", "", fmt.Errorf("%w: unsupported scope %q", config.ErrInvalidScope, scope)
	}
}
