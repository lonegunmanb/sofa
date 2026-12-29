package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/client"
	checkpointfailover "github.com/lonegunmanb/sofa/nib/examples/checkpoint_failover"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
)

const (
	workerBlobCheckpointKey = "ns/source/checkpoint.json"
	workerBlobTaskID        = "ns/target/worker-blob-task"
	workerBlobProcessID     = "slice-292b-worker"
	workerBlobSourceBearer  = "fixture-source-bearer"
	workerBlobTargetBearer  = "fixture-target-bearer"
	workerBlobMultiBearer   = "fixture-multi-namespace-bearer"
	workerBlobSigningKey    = "synthetic public 292b signing fixture"
	workerBlobPresignPath   = "/api/v1/blobs/presign"
)

func clearWorkerBlobEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"NIB_SERVER_URL", "NIB_SERVER_TOKEN", "NIB_BLOB_SIGNING_KEY",
		envWorkerExecutorPlugins, envWorkerExecutorPluginsCompat,
		envWorkerTaints, envWorkerTaintsCompat,
		envWorkerHostHelperPlugins,
		envWorkerSecretAllowedNamespaces, envWorkerSecretSharedSources,
	} {
		t.Setenv(name, "")
	}
}

func TestWorkerBlobStartupValidation(t *testing.T) {
	clearWorkerBlobEnv(t)
	for _, tc := range []struct{ name, flag, value, env string }{
		{"unsupported URL scheme", "server-url", "file:///tmp/fixture", ""},
		{"missing URL host", "server-url", "http:///artifact", ""},
		{"malformed environment URL", "server-url", "https://[", "NIB_SERVER_URL"},
		{"legacy mapping requires separator", "blob-legacy-read-prefix", "target", ""},
		{"legacy namespace must be one segment", "blob-legacy-read-prefix", "target/sub=old", ""},
		{"legacy prefix cannot be namespaced", "blob-legacy-read-prefix", "target=ns/source", ""},
		{"legacy prefix cannot traverse", "blob-legacy-read-prefix", "target=old/../other", ""},
		{"legacy mapping cannot be empty", "blob-legacy-read-prefix", "target=", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "must-not-initialize")
			args := []string{"--state-dir", t.TempDir(), "--blob-dir", path}
			if tc.env != "" {
				t.Setenv(tc.env, tc.value)
			} else {
				args = append(args, "--"+tc.flag, tc.value)
			}
			cmd := newWorkerCommand()
			cmd.SetArgs(args)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			// The env case would launch a worker with today's command, which does not read this env var.
			var err error
			if tc.env == "" || cmd.Flags().Lookup(tc.flag) != nil {
				err = cmd.ExecuteContext(t.Context())
			}
			require.NotNil(t, cmd.Flags().Lookup(tc.flag))
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.flag)
			require.NotContains(t, err.Error(), "unknown flag")
			require.NotContains(t, err.Error(), "initialize BlobStore")
			_, statErr := os.Stat(path)
			require.ErrorIs(t, statErr, os.ErrNotExist)
		})
	}
}

// Only the task control RPCs are fixtures; the CLI, worker, executor, grant endpoint,
// presign adapter, and signed download all run through their production code.
type workerBlobDapr struct {
	pb.UnimplementedDaprServer
	registered chan struct{}
	finished   chan task.CompleteTaskReq
}

func (d *workerBlobDapr) InvokeActor(_ context.Context, req *pb.InvokeActorRequest) (*pb.InvokeActorResponse, error) {
	var answer any
	switch req.GetMethod() {
	case "RegisterProcess":
		select {
		case d.registered <- struct{}{}:
		default:
		}
		answer = registry.RegisterProcessResp{Registered: true, Status: registry.StatusHealthy}
	case "StartExecution":
		answer = task.StartExecutionResp{Accepted: true, Status: model.TaskStatusRunning}
	case "CompleteTask":
		var got task.CompleteTaskReq
		if err := json.Unmarshal(req.GetData(), &got); err != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid completion fixture")
		}
		select {
		case d.finished <- got:
		default:
		}
		answer = task.CompleteTaskResp{Accepted: true, Terminal: true}
	default:
		return nil, status.Errorf(codes.Unimplemented, "unexpected worker RPC %s", req.GetMethod())
	}
	data, err := json.Marshal(answer)
	if err != nil {
		return nil, err
	}
	return &pb.InvokeActorResponse{Data: data}, nil
}

func (*workerBlobDapr) PublishEvent(context.Context, *pb.PublishEventRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

func startWorkerBlobDapr(t *testing.T) (*workerBlobDapr, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := grpc.NewServer()
	d := &workerBlobDapr{registered: make(chan struct{}, 1), finished: make(chan task.CompleteTaskReq, 1)}
	pb.RegisterDaprServer(s, d)
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)
	return d, strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
}

type workerBlobWireCall struct {
	req       client.PresignBlobRequest
	status    int
	code      string
	validJSON bool
}

type workerBlobHTTPFixture struct {
	url, dir, digest string
	issuer           *client.Client
	store            blob.Store
	calls            chan workerBlobWireCall
	downloads        atomic.Int32
}

func newWorkerBlobHTTPFixture(t *testing.T, echoErrorGrant bool) *workerBlobHTTPFixture {
	t.Helper()
	return newWorkerBlobHTTPFixtureWithPrincipals(t, echoErrorGrant, []server.AuthPrincipal{
		{ID: "source", Token: workerBlobSourceBearer, Role: server.RoleController, Namespaces: []string{"source"}},
		{ID: "target", Token: workerBlobTargetBearer, Role: server.RoleController, Namespaces: []string{"target"}},
	})
}

func newWorkerBlobHTTPFixtureWithPrincipals(t *testing.T, echoErrorGrant bool, principals []server.AuthPrincipal) *workerBlobHTTPFixture {
	t.Helper()
	f := &workerBlobHTTPFixture{dir: t.TempDir(), calls: make(chan workerBlobWireCall, 8)}
	store, err := blob.NewLocalStore(f.dir)
	require.NoError(t, err)
	f.store = store
	data, err := json.Marshal(checkpointfailover.CheckpointState{CompletedSteps: 1, TotalSteps: 1, ProgressDigest: checkpointfailover.ProgressDigest(1)})
	require.NoError(t, err)
	f.digest = fmt.Sprintf("%x", sha256.Sum256(data))
	_, err = store.Put(t.Context(), workerBlobCheckpointKey, bytes.NewReader(data), f.digest)
	require.NoError(t, err)
	srv, err := server.New(server.Config{
		PublicAddr: "127.0.0.1:0", InternalAddr: "127.0.0.1:0", BlobStore: store,
		BlobSigningKey: []byte(workerBlobSigningKey),
		AuthPrincipals: principals,
	})
	require.NoError(t, err)
	h := srv.PublicHandler()
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == workerBlobPresignPath {
			f.servePresign(w, r, h, echoErrorGrant)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/blobs/"+workerBlobCheckpointKey {
			f.downloads.Add(1)
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(web.Close)
	f.url, f.issuer = web.URL, client.New(web.URL, workerBlobSourceBearer)
	return f
}

func (f *workerBlobHTTPFixture) servePresign(w http.ResponseWriter, r *http.Request, real http.Handler, echoErrorGrant bool) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	var req client.PresignBlobRequest
	valid := json.Unmarshal(raw, &req) == nil
	rr := httptest.NewRecorder()
	real.ServeHTTP(rr, r)
	var apiErr client.APIError
	if rr.Code >= 400 {
		_ = json.Unmarshal(rr.Body.Bytes(), &apiErr)
	}
	f.calls <- workerBlobWireCall{req: req, status: rr.Code, code: apiErr.Code, validJSON: valid}
	for k, values := range rr.Header() {
		w.Header()[k] = values
	}
	if echoErrorGrant && rr.Code == http.StatusForbidden {
		// Simulate an upstream error message containing the credential. Keeping the real
		// status/code makes the adapter's redaction independently testable.
		apiErr.Message = "upstream input: " + req.GrantToken
		w.Header().Del("Content-Length")
		w.WriteHeader(rr.Code)
		_ = json.NewEncoder(w).Encode(apiErr)
		return
	}
	w.WriteHeader(rr.Code)
	_, _ = w.Write(rr.Body.Bytes())
}

func runWorkerBlobAssignment(t *testing.T, blobDir string, flags []string, req worker.StartTaskReq) (task.CompleteTaskReq, bool) {
	t.Helper()
	dapr, port := startWorkerBlobDapr(t)
	addr, err := ensureConcreteAddr("127.0.0.1:0")
	require.NoError(t, err)
	cmd := newWorkerCommand()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	wired := true
	for _, name := range []string{"server-url", "server-token", "blob-signing-key", "blob-legacy-read-prefix"} {
		wired = wired && cmd.Flags().Lookup(name) != nil
	}
	args := []string{"--listen", addr, "--id", workerBlobProcessID, "--state-dir", t.TempDir(), "--blob-dir", blobDir, "--dapr-grpc-port", port, "--app-api-token=", "--dapr-api-token=", "--heartbeat-interval=1h", "--max-concurrency=1"}
	if wired {
		args = append(args, flags...)
	}
	cmd.SetArgs(args)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	done, exited := make(chan error, 1), make(chan struct{})
	go func() { defer close(exited); done <- cmd.ExecuteContext(ctx) }()
	defer func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			t.Error("worker CLI did not stop")
		}
	}()
	select {
	case <-dapr.registered:
	case err := <-done:
		t.Fatalf("worker CLI exited before registering: %v", err)
	case <-ctx.Done():
		t.Fatal("worker CLI did not register")
	}
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	dispatch, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/start_task", bytes.NewReader(raw))
	require.NoError(t, err)
	dispatch.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(dispatch)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var ack worker.StartTaskResp
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&ack))
	require.True(t, ack.Accepted)
	select {
	case result := <-dapr.finished:
		return result, wired
	case err := <-done:
		t.Fatalf("worker CLI exited before task completion: %v", err)
	case <-ctx.Done():
		t.Fatal("worker did not complete assigned task")
	}
	return task.CompleteTaskReq{}, wired
}

func workerBlobAssignment(token, digest string) worker.StartTaskReq {
	return worker.StartTaskReq{
		TaskID: workerBlobTaskID, ProcessID: workerBlobProcessID, Generation: 1, Attempt: 1,
		LeaseID: "fixture-lease", LeaseKey: "fixture-lease-key",
		CheckpointSeq: 1, CheckpointBlobKey: workerBlobCheckpointKey, CheckpointDigest: digest,
		Spec: model.TaskSpec{TaskID: workerBlobTaskID, Generation: 1, Executor: checkpointfailover.DemoExecutorName,
			Owner:   model.OwnerRef{Namespace: "target", Kind: "run", ID: "fixture-owner"},
			Payload: json.RawMessage(`{"total_steps":1}`),
			Inputs:  []model.ArtifactRef{{Name: "checkpoint", BlobKey: workerBlobCheckpointKey, Digest: digest, GrantToken: token}},
		},
	}
}

func TestWorkerBlobCrossNamespaceCLI(t *testing.T) {
	clearWorkerBlobEnv(t)
	for _, tc := range []struct {
		name                                                                          string
		embedded, useEnv, wrongTarget, wrongDigest, wrongBearer, wrongNamespaceBearer bool
		status                                                                        int
		code                                                                          string
		wantError                                                                     error
	}{
		{name: "distributed succeeds through flags", status: http.StatusOK},
		{name: "distributed succeeds through environment", useEnv: true, status: http.StatusOK},
		{name: "distributed forbidden grant is redacted", wrongTarget: true, status: http.StatusForbidden, code: "FORBIDDEN_BLOB_GRANT", wantError: blob.ErrAccessDenied},
		{name: "distributed namespace-denied bearer is redacted", wrongNamespaceBearer: true, status: http.StatusForbidden, code: "FORBIDDEN_BLOB_GRANT", wantError: blob.ErrAccessDenied},
		{name: "distributed digest mismatch", wrongDigest: true, status: http.StatusBadRequest, code: "DIGEST_MISMATCH", wantError: blob.ErrDigestMismatch},
		{name: "distributed invalid bearer", wrongBearer: true, status: http.StatusUnauthorized, code: "UNAUTHORIZED", wantError: blob.ErrAccessDenied},
		{name: "embedded succeeds through signing key flag", embedded: true},
		{name: "embedded succeeds through signing key environment", embedded: true, useEnv: true},
		{name: "embedded rejects grant for another tenant", embedded: true, wrongTarget: true, wantError: blob.ErrAccessDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkerBlobHTTPFixture(t, (tc.wrongTarget || tc.wrongNamespaceBearer) && !tc.embedded)
			target, grantDigest := "target", f.digest
			if tc.wrongTarget {
				target = "another"
			}
			if tc.wrongDigest {
				grantDigest = fmt.Sprintf("%x", sha256.Sum256([]byte("different bytes")))
			}
			issued, err := f.issuer.CreateBlobGrant(t.Context(), client.CreateBlobGrantRequest{Key: workerBlobCheckpointKey, TargetNamespace: target, SHA256: grantDigest})
			require.NoError(t, err)
			require.NotEmpty(t, issued.GrantToken)
			require.Equal(t, target, issued.TargetNamespace)
			require.Equal(t, grantDigest, issued.SHA256)
			flags := []string{"--blob-legacy-read-prefix", "target=old", "--blob-legacy-read-prefix", "target=older/"}
			bearer := workerBlobTargetBearer
			if tc.wrongBearer {
				bearer = "wrong-fixture-bearer"
			}
			if tc.wrongNamespaceBearer {
				bearer = workerBlobSourceBearer
			}
			dir := configureWorkerBlobMode(t, tc.embedded, tc.useEnv, bearer, f, &flags)
			result, wired := runWorkerBlobAssignment(t, dir, flags, workerBlobAssignment(issued.GrantToken, f.digest))
			require.Equal(t, workerBlobTaskID, result.TaskID)
			require.True(t, wired, "worker blob flags are not registered")
			require.False(t, strings.Contains(result.ErrorMessage, issued.GrantToken), "worker completion error exposed the grant")
			require.False(t, strings.Contains(result.ErrorMessage, "?cap="), "worker completion error exposed a signed query")
			switch {
			case tc.embedded:
				require.Empty(t, f.calls)
				require.Zero(t, f.downloads.Load())
			case tc.wrongTarget:
				require.Zero(t, len(f.calls), "worker sent a wrong-target grant to presign")
				require.Zero(t, f.downloads.Load())
			default:
				require.Len(t, f.calls, 1)
				wire := <-f.calls
				require.True(t, wire.validJSON)
				require.Equal(t, http.MethodGet, wire.req.Method)
				require.Equal(t, workerBlobCheckpointKey, wire.req.Key)
				require.Equal(t, f.digest, wire.req.SHA256)
				require.True(t, wire.req.GrantToken == issued.GrantToken, "worker changed or omitted the input grant")
				require.Equal(t, tc.status, wire.status)
				require.Equal(t, tc.code, wire.code)
				if tc.wantError == nil {
					require.EqualValues(t, 1, f.downloads.Load())
				} else {
					require.Zero(t, f.downloads.Load())
				}
			}
			requireWorkerBlobTaskResult(t, dir, result, tc.wantError)
		})
	}
}

func TestWorkerBlobDistributedGrantTargetEnforcedByWorker(t *testing.T) {
	clearWorkerBlobEnv(t)
	for _, tc := range []struct {
		name          string
		grantTarget   string
		wantError     error
		wantPresigns  int
		wantDownloads int
	}{
		{name: "matching owner grant downloads", grantTarget: "target", wantPresigns: 1, wantDownloads: 1},
		{name: "foreign namespace grant denied before download", grantTarget: "another", wantError: blob.ErrAccessDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkerBlobHTTPFixtureWithPrincipals(t, false, []server.AuthPrincipal{
				{ID: "source", Token: workerBlobSourceBearer, Role: server.RoleController, Namespaces: []string{"source"}},
				{ID: "shared-worker", Token: workerBlobMultiBearer, Role: server.RoleController, Namespaces: []string{"target", "another"}},
			})
			issued, err := f.issuer.CreateBlobGrant(t.Context(), client.CreateBlobGrantRequest{
				Key: workerBlobCheckpointKey, TargetNamespace: tc.grantTarget, SHA256: f.digest,
			})
			require.NoError(t, err)
			dir := t.TempDir()
			flags := []string{"--server-url", f.url, "--server-token", workerBlobMultiBearer}
			result, wired := runWorkerBlobAssignment(t, dir, flags, workerBlobAssignment(issued.GrantToken, f.digest))
			require.True(t, wired, "worker blob flags are not registered")
			require.Equal(t, workerBlobTaskID, result.TaskID)
			require.False(t, strings.Contains(result.ErrorMessage, issued.GrantToken))
			require.False(t, strings.Contains(result.ErrorMessage, "?cap="))
			requireWorkerBlobTaskResult(t, dir, result, tc.wantError)
			require.Equal(t, tc.wantPresigns, len(f.calls))
			require.EqualValues(t, tc.wantDownloads, f.downloads.Load())
			if tc.wantPresigns > 0 {
				wire := <-f.calls
				require.True(t, wire.validJSON)
				require.Equal(t, http.MethodGet, wire.req.Method)
				require.Equal(t, workerBlobCheckpointKey, wire.req.Key)
				require.Equal(t, f.digest, wire.req.SHA256)
				require.Equal(t, http.StatusOK, wire.status)
			}
		})
	}
}

func TestWorkerBlobSignedDownloadDigestMismatch(t *testing.T) {
	clearWorkerBlobEnv(t)
	f := newWorkerBlobHTTPFixture(t, false)
	issued, err := f.issuer.CreateBlobGrant(t.Context(), client.CreateBlobGrantRequest{
		Key: workerBlobCheckpointKey, TargetNamespace: "target", SHA256: f.digest,
	})
	require.NoError(t, err)
	corrupt := []byte("replaced artifact bytes after grant issuance")
	corruptDigest := fmt.Sprintf("%x", sha256.Sum256(corrupt))
	_, err = f.store.Put(t.Context(), workerBlobCheckpointKey, bytes.NewReader(corrupt), corruptDigest)
	require.NoError(t, err)
	dir := t.TempDir()
	flags := []string{"--server-url", f.url, "--server-token", workerBlobTargetBearer}
	result, wired := runWorkerBlobAssignment(t, dir, flags, workerBlobAssignment(issued.GrantToken, f.digest))
	require.True(t, wired, "worker blob flags are not registered")
	require.Equal(t, workerBlobTaskID, result.TaskID)
	requireWorkerBlobTaskResult(t, dir, result, blob.ErrDigestMismatch)
	require.Len(t, f.calls, 1)
	wire := <-f.calls
	require.Equal(t, http.StatusOK, wire.status)
	require.Equal(t, workerBlobCheckpointKey, wire.req.Key)
	require.Equal(t, f.digest, wire.req.SHA256)
	require.EqualValues(t, 1, f.downloads.Load())
	require.False(t, strings.Contains(result.ErrorMessage, issued.GrantToken))
	require.False(t, strings.Contains(result.ErrorMessage, "?cap="))
}

func TestWorkerBlobPresignRedirectBlockedCrossOrigin(t *testing.T) {
	clearWorkerBlobEnv(t)
	const bearer = "synthetic-presign-bearer-marker-292b"
	const grant = "synthetic-presign-grant-marker-292b"
	var destinationHits atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		destinationHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(destination.Close)
	originSeen := make(chan [2]string, 1)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originSeen <- [2]string{r.Method, r.Header.Get("Authorization")}
		http.Redirect(w, r, destination.URL+"/captured?cap=redirect-marker", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(origin.Close)
	presigner, _, _, err := resolveWorkerBlobAuth(workerConfig{serverURL: origin.URL, serverToken: bearer})
	require.NoError(t, err)
	_, err = presigner.PresignBlob(t.Context(), worker.BlobPresignRequest{
		Key: workerBlobCheckpointKey, Method: http.MethodGet, GrantToken: grant,
	})
	require.Error(t, err)
	require.Zero(t, destinationHits.Load(), "presign redirect reached a different origin")
	seen := <-originSeen
	require.Equal(t, http.MethodPost, seen[0])
	require.Equal(t, "Bearer "+bearer, seen[1])
	for _, marker := range []string{bearer, grant, origin.URL, destination.URL, "?cap=", "redirect-marker"} {
		require.NotContains(t, err.Error(), marker)
	}
	adapter, ok := presigner.(*clientBlobPresigner)
	require.True(t, ok)
	require.NotNil(t, adapter.client.HTTPClient)
	require.Equal(t, client.DefaultHTTPTimeout, adapter.client.HTTPClient.Timeout)
}

func TestWorkerBlobCredentialFlagsHideEnvDefaults(t *testing.T) {
	clearWorkerBlobEnv(t)
	const envToken = "synthetic-env-bearer-marker-292b"
	const envSigning = "synthetic-env-signing-marker-292b"
	t.Setenv(envWorkerServerToken, envToken)
	t.Setenv(envWorkerBlobSigningKey, envSigning)
	runUsage := func(args ...string) (string, error) {
		cmd := newWorkerCommand()
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(&output)
		cmd.SetArgs(args)
		err := cmd.ExecuteContext(t.Context())
		return output.String(), err
	}
	helpOutput, err := runUsage("--help")
	require.NoError(t, err)
	require.Contains(t, helpOutput, "--server-token")
	require.Contains(t, helpOutput, "--blob-signing-key")
	require.NotContains(t, helpOutput, envToken)
	require.NotContains(t, helpOutput, envSigning)
	invalidOutput, err := runUsage("--definitely-unknown-worker-flag")
	require.Error(t, err)
	require.Contains(t, invalidOutput, "--server-token")
	require.Contains(t, invalidOutput, "--blob-signing-key")
	require.NotContains(t, invalidOutput, envToken)
	require.NotContains(t, invalidOutput, envSigning)

	presignAuth := make(chan string, 2)
	presignServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		presignAuth <- r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(client.PresignBlobResponse{URL: "http://artifact.invalid/object?cap=fixture", Method: http.MethodGet})
	}))
	t.Cleanup(presignServer.Close)
	claims := blob.GrantClaims{
		Key: workerBlobCheckpointKey, OwnerNS: "source", TargetNS: "target",
		SHA256: strings.Repeat("a", 64), Mode: blob.BlobGrantModeReadOnly,
		Exp: time.Now().Add(time.Minute).UnixNano(),
	}

	envCmd := newWorkerCommand()
	envCfg := resolveWorkerBlobConfig(envCmd, workerConfig{serverURL: presignServer.URL})
	require.Equal(t, envToken, envCfg.serverToken)
	require.Equal(t, envSigning, envCfg.blobSigningKey)
	envPresigner, envSigner, _, err := resolveWorkerBlobAuth(envCfg)
	require.NoError(t, err)
	_, err = envPresigner.PresignBlob(t.Context(), worker.BlobPresignRequest{Key: workerBlobCheckpointKey, Method: http.MethodGet, GrantToken: "synthetic-grant"})
	require.NoError(t, err)
	require.Equal(t, "Bearer "+envToken, <-presignAuth)
	expectedEnvSigner, err := blob.NewGrantSigner([]byte(envSigning), nil)
	require.NoError(t, err)
	envGrant, err := expectedEnvSigner.Mint(claims)
	require.NoError(t, err)
	_, err = envSigner.Verify(envGrant, claims.Key, claims.TargetNS, claims.SHA256)
	require.NoError(t, err)

	const overrideToken = "synthetic-override-bearer-marker-292b"
	const overrideSigning = "synthetic-override-signing-marker-292b"
	overrideCmd := newWorkerCommand()
	require.NoError(t, overrideCmd.Flags().Parse([]string{"--server-token", overrideToken, "--blob-signing-key", overrideSigning}))
	overrideTokenFlag, err := overrideCmd.Flags().GetString("server-token")
	require.NoError(t, err)
	overrideSigningFlag, err := overrideCmd.Flags().GetString("blob-signing-key")
	require.NoError(t, err)
	overrideCfg := resolveWorkerBlobConfig(overrideCmd, workerConfig{
		serverURL: presignServer.URL, serverToken: overrideTokenFlag, blobSigningKey: overrideSigningFlag,
	})
	require.Equal(t, overrideToken, overrideCfg.serverToken)
	require.Equal(t, overrideSigning, overrideCfg.blobSigningKey)
	overridePresigner, overrideSigner, _, err := resolveWorkerBlobAuth(overrideCfg)
	require.NoError(t, err)
	_, err = overridePresigner.PresignBlob(t.Context(), worker.BlobPresignRequest{Key: workerBlobCheckpointKey, Method: http.MethodGet, GrantToken: "synthetic-grant"})
	require.NoError(t, err)
	require.Equal(t, "Bearer "+overrideToken, <-presignAuth)
	expectedOverrideSigner, err := blob.NewGrantSigner([]byte(overrideSigning), nil)
	require.NoError(t, err)
	overrideGrant, err := expectedOverrideSigner.Mint(claims)
	require.NoError(t, err)
	_, err = overrideSigner.Verify(overrideGrant, claims.Key, claims.TargetNS, claims.SHA256)
	require.NoError(t, err)
	_, err = envSigner.Verify(overrideGrant, claims.Key, claims.TargetNS, claims.SHA256)
	require.ErrorIs(t, err, blob.ErrInvalidBlobGrant)
}

func configureWorkerBlobMode(t *testing.T, embedded, useEnv bool, bearer string, f *workerBlobHTTPFixture, flags *[]string) string {
	t.Helper()
	if embedded {
		if useEnv {
			t.Setenv("NIB_BLOB_SIGNING_KEY", workerBlobSigningKey)
		} else {
			t.Setenv("NIB_BLOB_SIGNING_KEY", "other-public-fixture-key")
			*flags = append(*flags, "--blob-signing-key", workerBlobSigningKey)
		}
		return f.dir
	}
	if useEnv {
		t.Setenv("NIB_SERVER_URL", f.url)
		t.Setenv("NIB_SERVER_TOKEN", bearer)
	} else {
		t.Setenv("NIB_SERVER_URL", "https://[")
		t.Setenv("NIB_SERVER_TOKEN", "other-fixture-bearer")
		*flags = append(*flags, "--server-url", f.url, "--server-token", bearer)
	}
	return t.TempDir()
}

func requireWorkerBlobTaskResult(t *testing.T, dir string, result task.CompleteTaskReq, wantError error) {
	t.Helper()
	if wantError != nil {
		require.Equal(t, model.TaskStatusFailed, result.Status)
		// CompleteTask serializes the Go error as text. Assert the sentinel text at
		// this process boundary, plus the actual upstream status and code in the caller.
		require.Contains(t, result.ErrorMessage, wantError.Error())
		require.Empty(t, result.ArtifactRefs)
		return
	}
	require.Equal(t, model.TaskStatusSucceeded, result.Status, result.ErrorMessage)
	require.Empty(t, result.ErrorMessage)
	require.Len(t, result.ArtifactRefs, 1)
	ref := result.ArtifactRefs[0]
	store, err := blob.NewLocalStore(dir)
	require.NoError(t, err)
	reader, meta, err := store.Get(t.Context(), ref.BlobKey, ref.Digest)
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, ref.Digest, meta.SHA256)
	var out checkpointfailover.ResultArtifact
	require.NoError(t, json.Unmarshal(data, &out))
	require.Equal(t, workerBlobTaskID, out.TaskID)
	require.EqualValues(t, 1, out.ResumedFromCheckpointSeq)
	require.Equal(t, checkpointfailover.ProgressDigest(1), out.ProgressDigest)
	require.Equal(t, 1, out.CompletedSteps)
	require.Zero(t, out.ExecutedStepsThisAttempt)
}
