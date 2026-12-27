package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const cliDivergeHCL = `worker "impl" {
  upstream       = worker.plan
  sandbox        = sandbox.go_env
  model_provider = model_provider.gemini
  harness        = harness.copilot
  model          = "gpt-5"
  system_prompt  = "implement the plan"
}
`

// newDivergeCLIStub serves the two diverge routes and records what the CLI sent.
type divergeCLIStub struct {
	mu sync.Mutex

	hclGets  int
	posts    int
	gotPath  string
	gotBody  []byte
	gotToken string
}

func (s *divergeCLIStub) handler(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.gotToken = r.Header.Get("Authorization")
		s.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/runs/run-1/nodes/worker.impl/hcl":
			s.mu.Lock()
			s.hclGets++
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(run.NodeHCLResponse{
				RunID:       "run-1",
				NodeAddr:    "worker.impl",
				Kind:        "worker",
				HCL:         cliDivergeHCL,
				HasWorkHead: true,
				WorkHeadSHA: "2222222222222222222222222222222222222222222222222222222222222222",
				BaseSHA:     "1111111111111111111111111111111111111111111111111111111111111111",
				AvailableSymbols: run.AvailableSymbols{
					Sandboxes:      []string{"sandbox.go_env"},
					Harnesses:      []string{"harness.copilot"},
					ModelProviders: []string{"model_provider.gemini"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs/run-1/nodes/worker.impl/diverge":
			raw := new(bytes.Buffer)
			_, err := raw.ReadFrom(r.Body)
			require.NoError(t, err)
			var sent run.DivergeRunRequest
			_ = json.Unmarshal(raw.Bytes(), &sent)
			s.mu.Lock()
			s.posts++
			s.gotPath = r.URL.Path
			s.gotBody = raw.Bytes()
			s.mu.Unlock()
			namespace := sent.Namespace
			if namespace == "" {
				namespace = "default"
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(run.DivergeRunResponse{
				RunID:            "run-2",
				ParentRunID:      "run-1",
				DivergedFromNode: "worker.impl",
				BaseMode:         "work_head",
				Namespace:        namespace,
				Status:           run.RunStatusPending,
			})
		default:
			http.NotFound(w, r)
		}
	})
}

func TestCLIDiverge_PrintHCLAndInlineOverride(t *testing.T) {
	stub := &divergeCLIStub{}
	ts := httptest.NewServer(stub.handler(t))
	defer ts.Close()

	opts := Options{
		LookupEnv: mapLookupEnv(map[string]string{
			"SOFA_SERVER_ADDR":       ts.URL,
			"SOFA_API_TOKEN":         "cli-token",
			"DIVERGE_SECRET_XY":      "secret-value",
			"SOFA_DIVERGE_TOKEN_SRC": "alias-secret",
		}),
	}

	// --- --print-hcl must be pure HCL on stdout ----------------------------------------------
	var outBuf, errBuf bytes.Buffer
	code := Run(t.Context(), []string{
		"diverge", "run-1", "worker.impl", "--print-hcl",
	}, strings.NewReader(""), &outBuf, &errBuf, opts)
	require.Equal(t, ExitSuccess, code, errBuf.String())
	assert.Equal(t, cliDivergeHCL, outBuf.String(), "print-hcl must emit the HCL verbatim with one trailing newline")
	assert.Empty(t, strings.TrimSpace(errBuf.String()), "print-hcl must not log anything")
	assert.Equal(t, 1, stub.hclGets)
	assert.Zero(t, stub.posts, "print-hcl must never create a Run")

	// --- inline override + --from-head must POST the expected payload ------------------------
	outBuf.Reset()
	errBuf.Reset()
	code = Run(t.Context(), []string{
		"diverge", "run-1", "worker.impl",
		"--from-head", "--replace",
		"--hcl", `worker "impl" { model = "gpt-5" }`,
		"-e", "EXTRA_FLAG=on",
		"--secret-env", "DIVERGE_SECRET_XY",
		"--secret-env", "API_TOKEN=SOFA_DIVERGE_TOKEN_SRC",
		"-n", "prod",
	}, strings.NewReader(""), &outBuf, &errBuf, opts)
	require.Equal(t, ExitSuccess, code, errBuf.String())
	assert.Equal(t, 1, stub.posts)

	var sent run.DivergeRunRequest
	require.NoError(t, json.Unmarshal(stub.gotBody, &sent))
	assert.Equal(t, "work_head", sent.BaseMode)
	assert.Equal(t, "replace", sent.OverrideMode, "--replace must switch the override mode")
	assert.Equal(t, "prod", sent.Namespace)
	assert.Contains(t, sent.InlineHCL, `model = "gpt-5"`)
	assert.Equal(t, "on", sent.Envs["EXTRA_FLAG"])
	assert.Equal(t, "secret-value", sent.Secrets["DIVERGE_SECRET_XY"],
		"the KEY form reads the variable of the same name")
	assert.Equal(t, "alias-secret", sent.Secrets["API_TOKEN"],
		"the KEY=ENV_VAR form reads the right-hand variable and sends it under the left-hand key")
	assert.NotContains(t, sent.Secrets, "SOFA_DIVERGE_TOKEN_SRC",
		"the source variable name must never leak into the request")

	combined := outBuf.String()
	assert.Contains(t, combined, "run-2")
	assert.Contains(t, combined, "prod")
	assert.NotContains(t, combined, "secret-value", "a resolved secret must never be echoed")
	assert.NotContains(t, combined, "alias-secret", "an aliased secret must never be echoed")

	// An unset --secret-env reference is a usage error, not a silent empty value.
	outBuf.Reset()
	errBuf.Reset()
	code = Run(t.Context(), []string{
		"diverge", "run-1", "worker.impl", "--secret-env", "NOT_SET_ANYWHERE",
	}, strings.NewReader(""), &outBuf, &errBuf, opts)
	assert.Equal(t, ExitFailure, code)
	assert.Contains(t, errBuf.String(), "NOT_SET_ANYWHERE")

	// 422 diagnostics must render with line:column.
	stub.mu.Lock()
	stub.posts = 0
	stub.mu.Unlock()
	diagSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": "override rejected",
			"diagnostics": []map[string]any{{
				"node_addr": "worker.impl",
				"summary":   "terminate_tool_id is read-only",
				"detail":    "the terminating tool contract is frozen for an existing node",
				"line":      2,
				"column":    3,
			}},
		})
	}))
	defer diagSrv.Close()

	outBuf.Reset()
	errBuf.Reset()
	code = Run(t.Context(), []string{
		"diverge", "run-1", "worker.impl", "--hcl", `terminate_tool_id = "x"`,
	}, strings.NewReader(""), &outBuf, &errBuf, Options{
		LookupEnv: mapLookupEnv(map[string]string{
			"SOFA_SERVER_ADDR": diagSrv.URL,
			"SOFA_API_TOKEN":   "cli-token",
		}),
	})
	assert.Equal(t, ExitFailure, code)
	rendered := errBuf.String() + outBuf.String()
	assert.Contains(t, rendered, "2:3", "diagnostics must render a line:column position")
	assert.Contains(t, rendered, "terminate_tool_id is read-only")
}

// TestCLIDiverge_SecretEnvMalformedForms rejects the two malformed shapes of KEY[=ENV_VAR] as usage
// errors naming the flag, so a typo can never silently drop a credential.
func TestCLIDiverge_SecretEnvMalformedForms(t *testing.T) {
	var posts int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	opts := Options{LookupEnv: mapLookupEnv(map[string]string{
		"SOFA_SERVER_ADDR": ts.URL,
		"SOFA_API_TOKEN":   "cli-token",
	})}

	for _, value := range []string{"=SOFA_API_TOKEN", "API_TOKEN="} {
		t.Run(value, func(t *testing.T) {
			var outBuf, errBuf bytes.Buffer
			code := Run(t.Context(), []string{
				"diverge", "run-1", "worker.impl", "--secret-env", value,
			}, strings.NewReader(""), &outBuf, &errBuf, opts)
			assert.Equal(t, ExitUsage, code, "a malformed --secret-env value is flag misuse")
			assert.Contains(t, errBuf.String(), "--secret-env", "the error must name the flag")
			assert.Zero(t, posts, "a malformed value must never reach the server")
		})
	}
}

// TestCLIDiverge_HTTPClientTimeoutAtLeastFiveMinutes pins the extended HTTP budget: remote Git
// branch anchoring and self-contained cloning can outlive the 30s default over a proxy, so the
// command must configure at least five minutes on its API client.
func TestCLIDiverge_HTTPClientTimeoutAtLeastFiveMinutes(t *testing.T) {
	stub := &divergeCLIStub{}
	ts := httptest.NewServer(stub.handler(t))
	defer ts.Close()

	original := newDivergeAPIClient
	t.Cleanup(func() { newDivergeAPIClient = original })
	var gotTimeout time.Duration
	newDivergeAPIClient = func(cf clientFlags, opts Options) (*apiClient, error) {
		gotTimeout = cf.Timeout
		return original(cf, opts)
	}

	var outBuf, errBuf bytes.Buffer
	code := Run(t.Context(), []string{
		"diverge", "run-1", "worker.impl", "--hcl", `model = "gpt-5"`,
	}, strings.NewReader(""), &outBuf, &errBuf, Options{
		LookupEnv: mapLookupEnv(map[string]string{
			"SOFA_SERVER_ADDR": ts.URL,
			"SOFA_API_TOKEN":   "cli-token",
		}),
	})
	require.Equal(t, ExitSuccess, code, errBuf.String())
	assert.GreaterOrEqual(t, gotTimeout, 5*time.Minute,
		"sofa diverge must configure at least a five-minute HTTP client timeout")
	assert.GreaterOrEqual(t, DivergeHTTPTimeout, 5*time.Minute)
}
