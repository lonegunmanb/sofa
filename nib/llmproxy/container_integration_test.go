//go:build integration

package llmproxy_test

import (
	"archive/tar"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/llmproxy"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

type probeResponse struct {
	Status   int    `json:"status"`
	Body     string `json:"body"`
	Location string `json:"location"`
}

func TestNetworkNoneContainerUsesOnlyUDSLLMProxy(t *testing.T) {
	requirePodmanEngine(t)
	image := buildProbeImage(t)

	var stubCalls atomic.Int64
	var canaryHits atomic.Int64
	canary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		canaryHits.Add(1)
		_, _ = io.WriteString(w, "stolen")
	}))
	t.Cleanup(canary.Close)

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testRealSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		stubCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			_, _ = io.WriteString(w, `{"ok":true,"id":"stub-211"}`)
		case "/v1/echo-key":
			_, _ = io.WriteString(w, `{"key":"`+testRealSecret+`"}`)
		case "/v1/redirect":
			http.Redirect(w, r, canary.URL+"/steal", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(stub.Close)

	t.Setenv("SOFA_LLM_KEY", testRealSecret)
	mgrConfig := llmproxy.Config{
		Resolver: secrets.NewHostResolver(secrets.HostResolverOptions{}),
		Upstreams: []llmproxy.Upstream{{
			Host:         "llm-stub.test",
			BaseURL:      stub.URL,
			SecretName:   "llm",
			AuthHeader:   "Authorization",
			AuthScheme:   "Bearer",
			AllowPrivate: true,
		}},
		SocketRoot: shortSocketRoot(t),
	}
	mgr, err := llmproxy.NewManager(mgrConfig)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mgr.Close() })
	attempt, err := mgr.StartAttempt(t.Context(), llmproxy.AttemptRequest{
		AttemptID:  "attempt-211",
		TaskKey:    "sofa/sofa.node/run-211/node-1",
		Owner:      testOwner(),
		SecretRefs: testSecretRefs(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = attempt.Close() })
	oldToken := attempt.VirtualToken()

	layout := sandboxruntime.SessionMountLayout{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   image,
			Network: "none",
		},
		HostOS:               "linux",
		HostWorkspaceDir:     t.TempDir(),
		Entrypoint:           "/probe",
		Args:                 []string{"sleep", "300"},
		LLMProxySocketPath:   attempt.SocketPath(),
		LLMProxyToken:        oldToken,
		LLMProxyUpstreamHost: "llm-stub.test",
	}
	runArgs, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)
	require.NotContains(t, strings.Join(runArgs, "\n"), testRealSecret)

	engine := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{})
	containerName, err := engine.StartDetached(t.Context(), layout)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = engine.RemoveContainer(cleanupCtx, containerName)
	})

	execProbe := func(args []string, stdin io.Reader) sandboxruntime.ExecResult {
		res, execErr := engine.Exec(t.Context(), containerName, "/workspace", append([]string{"/probe"}, args...), nil, stdin)
		require.NoError(t, execErr)
		return res
	}
	request := func(token, path, body string) probeResponse {
		res := execProbe([]string{
			"request", "/.nib/llm-proxy.sock", "llm-stub.test", "POST", path, token,
		}, strings.NewReader(body))
		require.Equal(t, 0, res.ExitCode, "probe request failed: stdout=%q stderr=%q", res.Stdout, res.Stderr)
		var out probeResponse
		require.NoError(t, json.Unmarshal([]byte(res.Stdout), &out), "probe stdout=%q", res.Stdout)
		return out
	}

	// 1. Direct public/IP and DNS egress from a --network=none container must fail.
	for _, target := range []string{"1.1.1.1:443", "93.184.216.34:80", "example.com:80"} {
		res := execProbe([]string{"direct", target}, nil)
		assert.Equal(t, 4, res.ExitCode, "direct dial to %s must be blocked: stdout=%q stderr=%q", target, res.Stdout, res.Stderr)
		assert.Contains(t, res.Stdout, "DIRECT_FAILED")
	}

	// 2. Container environment contains only the virtual token, never the real API key.
	envResult := execProbe([]string{"env"}, nil)
	require.Equal(t, 0, envResult.ExitCode, "env probe: %s", envResult.Stderr)
	var envEntries []string
	require.NoError(t, json.Unmarshal([]byte(envResult.Stdout), &envEntries))
	envText := strings.Join(envEntries, "\n")
	assert.Contains(t, envText, llmproxy.EnvSocket+"="+llmproxy.ContainerSocketPath)
	assert.Contains(t, envText, llmproxy.EnvToken+"="+oldToken)
	assert.Contains(t, envText, llmproxy.EnvUpstream+"=llm-stub.test")
	assert.NotContains(t, envText, "SOFA_LLM_KEY")
	assert.NotContains(t, envText, testRealSecret)

	// 3. The container reaches the model gateway only via /.nib/llm-proxy.sock.
	okResp := request(oldToken, "/v1/chat/completions", `{"model":"stub"}`)
	assert.Equal(t, http.StatusOK, okResp.Status)
	assert.Contains(t, okResp.Body, `"ok":true`)
	assert.Equal(t, int64(1), stubCalls.Load())

	// 4. Upstream response echoes are scrubbed in the container-visible stream.
	echoResp := request(oldToken, "/v1/echo-key", `{}`)
	assert.Equal(t, http.StatusOK, echoResp.Status)
	assert.Contains(t, echoResp.Body, "[redacted]")
	assert.NotContains(t, echoResp.Body, testRealSecret)

	// 5. An upstream 3xx redirect is blocked and its Location is never contacted.
	redirectResp := request(oldToken, "/v1/redirect", `{}`)
	assert.Equal(t, http.StatusBadGateway, redirectResp.Status)
	assert.Contains(t, redirectResp.Body, string(llmproxy.CodeUpstreamRedirectBlocked))
	assert.Empty(t, redirectResp.Location)
	assert.Zero(t, canaryHits.Load())

	// 6. After Attempt revocation, the old token is rejected with 401.
	callsBeforeRevoke := stubCalls.Load()
	require.NoError(t, attempt.Revoke())
	revokedResp := request(oldToken, "/v1/chat/completions", `{}`)
	assert.Equal(t, http.StatusUnauthorized, revokedResp.Status)
	assert.Contains(t, revokedResp.Body, string(llmproxy.CodeInvalidToken))
	assert.Equal(t, callsBeforeRevoke, stubCalls.Load())

	// 7. The host-side inspect output and every captured stream carry zero real keys.
	inspectOut, inspectErr := runPodman(t.Context(), "inspect", containerName)
	require.NoError(t, inspectErr, "podman inspect: %s", inspectOut)
	for _, captured := range []string{envResult.Stdout, envResult.Stderr, okResp.Body, echoResp.Body, inspectOut} {
		assert.NotContains(t, captured, testRealSecret)
	}

	// 8. Attempt.Close removes the host socket file.
	socketPath := attempt.SocketPath()
	require.NoError(t, attempt.Close())
	_, statErr := os.Stat(socketPath)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func requirePodmanEngine(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skipf("podman is not installed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if out, err := runPodman(ctx, "version"); err != nil {
		t.Skipf("podman engine is not reachable: %v (%s)", err, out)
	}
}

func runPodman(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "podman", args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func buildProbeImage(t *testing.T) string {
	t.Helper()
	workDir, err := os.Getwd()
	require.NoError(t, err)
	binDir, err := os.MkdirTemp("", "nib211-probe-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(binDir) })

	binPath := filepath.Join(binDir, "probe")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binPath, "./testdata/containerprobe")
	build.Dir = workDir
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	out, err := build.CombinedOutput()
	require.NoError(t, err, "build containerprobe: %s", out)

	tarPath := filepath.Join(binDir, "rootfs.tar")
	writeProbeTar(t, tarPath, binPath)
	image := fmt.Sprintf("localhost/nib-llmproxy-probe:%d", time.Now().UnixNano())
	importOut, err := runPodman(t.Context(), "import", tarPath, image)
	require.NoError(t, err, "podman import: %s", importOut)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = runPodman(cleanupCtx, "rmi", "-f", image)
	})
	return image
}

func writeProbeTar(t *testing.T, tarPath, binPath string) {
	t.Helper()
	raw, err := os.ReadFile(binPath)
	require.NoError(t, err)
	file, err := os.Create(tarPath)
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	writer := tar.NewWriter(file)
	require.NoError(t, writer.WriteHeader(&tar.Header{
		Name:    "probe",
		Mode:    0o755,
		Size:    int64(len(raw)),
		ModTime: time.Unix(0, 0),
	}))
	_, err = writer.Write(raw)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
}

func shortSocketRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("", "nib211-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return root
}
