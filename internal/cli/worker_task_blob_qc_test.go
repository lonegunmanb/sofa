package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/dapr/go-sdk/actor"
	"github.com/dapr/go-sdk/actor/config"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	runpkg "github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	serverpkg "github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	artifact "github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
)

// QC-002: an unchanged standalone worker deployment configured only with Dapr
// must still resolve a usable task-scoped blob store without SOFA_SERVER_ADDR.
func TestQC215cTaskBlobStandaloneWithoutEnv(t *testing.T) {
	t.Setenv("SOFA_SERVER_ADDR", "")
	t.Setenv("SOFA_API_TOKEN", "")
	opts := captureFactoryOptions(t, func() error {
		return startStandaloneWorker(context.Background(), &cobra.Command{},
			&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
			&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil,
			func() daprclient.Client { return &recordingDaprClient{} })
	})
	require.Nil(t, opts.BlobStore)
	require.NotNil(t, opts.TaskBlobStore)
	store, err := opts.TaskBlobStore(context.Background(), "r", "worker.a", 2)
	require.NoError(t, err)
	require.NotNil(t, store)
}

func TestQC215cTaskBlobStandaloneDaprProviderUsable(t *testing.T) {
	t.Setenv("SOFA_SERVER_ADDR", "")
	t.Setenv("SOFA_API_TOKEN", "")
	sink := newQCBlobObjectSink(t)
	state := newQCBlobNodeState("r", "worker.a", 2)
	client := &qcBlobNodeDaprClient{state: state, objectBase: sink.server.URL}
	opts := captureFactoryOptions(t, func() error {
		return startStandaloneWorker(context.Background(), &cobra.Command{},
			&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
			&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil,
			func() daprclient.Client { return client })
	})
	store, err := opts.TaskBlobStore(context.Background(), "r", "worker.a", 2)
	require.NoError(t, err)
	require.NotNil(t, store)
	meta, err := store.Put(context.Background(), runner.NodeLogBlobKey("r", "worker.a", 2), strings.NewReader("safe log"), "")
	require.NoError(t, err)
	assert.Equal(t, "runs/r/logs/worker_a_51dc5787/e2.jsonl", meta.Key)
	assert.Equal(t, "safe log", sink.object(meta.Key))
	require.Equal(t, 1, state.mintCount())
}

func TestQC215cTaskBlobCanonicalServerPublicRoute(t *testing.T) {
	blobStore, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	srv, err := serverpkg.New(serverpkg.Config{
		DevMode:   true,
		APIToken:  "fixture-token",
		BlobStore: blobStore,
	})
	require.NoError(t, err)
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)
	t.Setenv("SOFA_SERVER_ADDR", ts.URL)
	t.Setenv("SOFA_API_TOKEN", "fixture-token")
	opts := captureFactoryOptions(t, func() error {
		return startStandaloneWorker(context.Background(), &cobra.Command{},
			&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
			&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil,
			func() daprclient.Client { return &recordingDaprClient{} })
	})
	store, err := opts.TaskBlobStore(context.Background(), "r", "worker.a", 2)
	require.NoError(t, err)
	require.NotNil(t, store)
	key := "runs/r/logs/worker_a_51dc5787/e2.jsonl"
	meta, err := store.Put(context.Background(), key, strings.NewReader("safe log"), "")
	require.NoError(t, err)
	assert.Equal(t, key, meta.Key)
	stored, _, err := blobStore.Get(context.Background(), key, meta.SHA256)
	require.NoError(t, err)
	data, err := io.ReadAll(stored)
	require.NoError(t, stored.Close())
	require.NoError(t, err)
	assert.Equal(t, "safe log", string(data))
	rc, _, err := store.Get(context.Background(), key, meta.SHA256)
	require.NoError(t, err)
	roundTrip, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)
	assert.Equal(t, "safe log", string(roundTrip))
}

func TestQC215cTaskBlobScopedArtifactCheckpointAndAssignedReads(t *testing.T) {
	boundary := newQCPresignBoundary(t, "fixture-token")
	state := newQCBlobNodeState("r", "worker.a", 2)
	state.planKey = "runs/r/plan/plan.zip"
	state.imports = []string{"runs/upstream-run/artifacts/art_up.zip"}
	state.dispatchImports = []artifact.ImportRequest{{
		Name: "up",
		Sources: []artifact.ImportSource{{
			Artifact: artifact.PublishedArtifact{BlobKey: "runs/upstream-run/artifacts/art_up.zip"},
		}},
	}}
	client := &qcBlobNodeDaprClient{state: state, objectBase: boundary.server.URL}
	opts := captureFactoryOptions(t, func() error {
		return startStandaloneWorker(context.Background(), &cobra.Command{},
			&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
			&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil,
			func() daprclient.Client { return client })
	})
	t.Setenv("SOFA_SERVER_ADDR", boundary.server.URL)
	t.Setenv("SOFA_API_TOKEN", "fixture-token")
	store, err := opts.TaskBlobStore(context.Background(), "r", "worker.a", 2)
	require.NoError(t, err)
	require.NotNil(t, store)

	ctx := context.Background()
	_, err = store.Put(ctx, "runs/r/artifacts/local.zip", strings.NewReader("archive fixture"), "")
	require.NoError(t, err)
	_, err = store.Put(ctx, "runs/r/checkpoints/worker_a_51dc5787/seq-000001-e2-artifacts.zip", strings.NewReader("archive fixture"), "")
	require.NoError(t, err)

	boundary.seedObject("runs/r/plan/plan.zip", []byte("plan fixture"))
	boundary.seedObject("runs/upstream-run/artifacts/art_up.zip", []byte("import fixture"))
	boundary.seedObject("runs/r/checkpoints/worker_a_51dc5787/seq-000001-e1-artifacts.zip", []byte("prior checkpoint"))
	for key, want := range map[string]string{
		"runs/r/plan/plan.zip":                                             "plan fixture",
		"runs/upstream-run/artifacts/art_up.zip":                           "import fixture",
		"runs/r/checkpoints/worker_a_51dc5787/seq-000001-e1-artifacts.zip": "prior checkpoint",
	} {
		rc, _, getErr := store.Get(ctx, key, "")
		require.NoErrorf(t, getErr, "assigned read %s", key)
		data, readErr := io.ReadAll(rc)
		require.NoError(t, rc.Close())
		require.NoError(t, readErr)
		assert.Equalf(t, want, string(data), "assigned read %s", key)
	}

	beforeDenied := len(boundary.requests())
	denied := []struct {
		name   string
		method string
		key    string
		data   string
	}{
		{"sibling checkpoint put", http.MethodPut, "runs/r/checkpoints/worker_b_f577cc71/seq-000001-e2-artifacts.zip", "denied"},
		{"stale checkpoint put", http.MethodPut, "runs/r/checkpoints/worker_a_51dc5787/seq-000001-e1-artifacts.zip", "denied"},
		{"unrelated artifact put", http.MethodPut, "runs/other/artifacts/x.zip", "denied"},
		{"sibling checkpoint get", http.MethodGet, "runs/r/checkpoints/worker_b_f577cc71/seq-000001-e2-artifacts.zip", ""},
		{"unrelated artifact get", http.MethodGet, "runs/other/artifacts/x.zip", ""},
	}
	for _, tc := range denied {
		t.Run(tc.name, func(t *testing.T) {
			if tc.method == http.MethodPut {
				_, putErr := store.Put(ctx, tc.key, strings.NewReader(tc.data), "")
				require.Error(t, putErr)
				return
			}
			_, _, getErr := store.Get(ctx, tc.key, "")
			require.Error(t, getErr)
		})
	}
	assert.Equal(t, beforeDenied, len(boundary.requests()), "denied operations must not reach presign")
}

func TestQC215cTaskBlobStaleEpochAndPausedFence(t *testing.T) {
	t.Setenv("SOFA_SERVER_ADDR", "")
	t.Setenv("SOFA_API_TOKEN", "")
	boundary := newQCPresignBoundary(t, "fixture-token")
	state := newQCBlobNodeState("r", "worker.a", 1)
	client := &qcBlobNodeDaprClient{state: state, objectBase: boundary.server.URL}
	opts := captureFactoryOptions(t, func() error {
		return startStandaloneWorker(context.Background(), &cobra.Command{},
			&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
			&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil,
			func() daprclient.Client { return client })
	})
	t.Setenv("SOFA_SERVER_ADDR", boundary.server.URL)
	t.Setenv("SOFA_API_TOKEN", "fixture-token")
	ctx := context.Background()
	staleStore, err := opts.TaskBlobStore(ctx, "r", "worker.a", 1)
	require.NoError(t, err)
	_, err = staleStore.Put(ctx, runner.NodeLogBlobKey("r", "worker.a", 1), strings.NewReader("epoch one"), "")
	require.NoError(t, err)

	state.setEpoch(2)
	fresh, err := opts.TaskBlobStore(ctx, "r", "worker.a", 2)
	require.NoError(t, err)
	_, err = fresh.Put(ctx, runner.NodeLogBlobKey("r", "worker.a", 2), strings.NewReader("current log"), "")
	require.NoError(t, err)
	mintsAfterFresh := len(boundary.requests())
	_, err = staleStore.Put(ctx, runner.NodeLogBlobKey("r", "worker.a", 1), strings.NewReader("late epoch-one log"), "")
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)
	assert.Equal(t, mintsAfterFresh, len(boundary.requests()), "stale store must fail before presign")

	state.setPaused(true)
	_, err = fresh.Put(ctx, runner.NodeLogBlobKey("r", "worker.a", 2), strings.NewReader("paused"), "")
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)
	assert.Equal(t, mintsAfterFresh, len(boundary.requests()), "paused assignment must fail before presign")

	state.setPaused(false)
	state.setStatus(runpkg.StatusFailed)
	_, err = fresh.Put(ctx, runner.NodeLogBlobKey("r", "worker.a", 2), strings.NewReader("terminal"), "")
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)
	assert.Equal(t, mintsAfterFresh, len(boundary.requests()), "terminal assignment must fail before presign")

	state.setStatus(runpkg.StatusRunning)
	_, err = fresh.Put(ctx, runner.NodeLogBlobKey("r", "worker.a", 2), strings.NewReader("active"), "")
	require.NoError(t, err)
	assert.Equal(t, mintsAfterFresh+1, len(boundary.requests()), "active epoch-two assignment must mint")

	freshResolver := newEnvTaskBlobStoreResolverWithProvider(
		func(key string) (string, bool) {
			switch key {
			case envTaskBlobServerAddr:
				return boundary.server.URL, true
			case envTaskBlobAPIToken:
				return "fixture-token", true
			default:
				return "", false
			}
		},
		func() daprclient.Client { return client },
	)
	staleScope, err := freshResolver(ctx, "r", "worker.a", 1)
	require.NoError(t, err)
	beforeScopeDenial := len(boundary.requests())
	_, err = staleScope.Put(ctx, runner.NodeLogBlobKey("r", "worker.a", 1), strings.NewReader("stale"), "")
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)
	assert.Equal(t, beforeScopeDenial, len(boundary.requests()), "authoritative control plane must fence stale scope")
}

func TestQC215cTaskBlobGetStateFallback(t *testing.T) {
	boundary := newQCPresignBoundary(t, "fixture-token")
	state := newQCBlobNodeState("r", "worker.a", 2)
	state.planKey = "runs/r/plan/plan.zip"
	state.imports = []string{"runs/upstream-run/artifacts/art_up.zip"}
	state.dispatchImports = []artifact.ImportRequest{{
		Name: "up",
		Sources: []artifact.ImportSource{{
			Artifact: artifact.PublishedArtifact{BlobKey: "runs/upstream-run/artifacts/art_up.zip"},
		}},
	}}
	client := &qcBlobNodeDaprClient{state: state, getStateOnly: true}
	opts := captureFactoryOptions(t, func() error {
		return startStandaloneWorker(context.Background(), &cobra.Command{},
			&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
			&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil,
			func() daprclient.Client { return client })
	})
	t.Setenv("SOFA_SERVER_ADDR", boundary.server.URL)
	t.Setenv("SOFA_API_TOKEN", "fixture-token")
	store, err := opts.TaskBlobStore(context.Background(), "r", "worker.a", 2)
	require.NoError(t, err)
	require.NotNil(t, store)
	ctx := context.Background()
	_, err = store.Put(ctx, "runs/r/artifacts/local.zip", strings.NewReader("archive fixture"), "")
	require.NoError(t, err)
	boundary.seedObject("runs/r/plan/plan.zip", []byte("plan fixture"))
	boundary.seedObject("runs/upstream-run/artifacts/art_up.zip", []byte("import fixture"))
	for _, key := range []string{"runs/r/plan/plan.zip", "runs/upstream-run/artifacts/art_up.zip"} {
		rc, _, getErr := store.Get(ctx, key, "")
		require.NoErrorf(t, getErr, "get %s", key)
		require.NoError(t, rc.Close())
	}

	state.setPaused(true)
	beforePaused := len(boundary.requests())
	_, err = store.Put(ctx, "runs/r/artifacts/again.zip", strings.NewReader("paused"), "")
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)
	assert.Equal(t, beforePaused, len(boundary.requests()))
}

type qcBlobObjectSink struct {
	server *httptest.Server
	mu     sync.Mutex
	objs   map[string][]byte
}

func newQCBlobObjectSink(t *testing.T) *qcBlobObjectSink {
	t.Helper()
	s := &qcBlobObjectSink{objs: map[string][]byte{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/blob", func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("key")
		switch r.Method {
		case http.MethodPut:
			data, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			s.mu.Lock()
			s.objs[key] = data
			s.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodGet, http.MethodHead:
			s.mu.Lock()
			data, ok := s.objs[key]
			s.mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			digest := sha256.Sum256(data)
			w.Header().Set("X-Amz-Meta-Sofa-Sha256", hex.EncodeToString(digest[:]))
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(data)
			}
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	s.server = httptest.NewServer(mux)
	t.Cleanup(s.server.Close)
	return s
}

func (s *qcBlobObjectSink) object(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.objs[key])
}

func (b *qcPresignBoundary) object(key string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.objects[key])
}

func (b *qcPresignBoundary) seedObject(key string, data []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[key] = append([]byte(nil), data...)
}

type qcBlobNodeState struct {
	mu              sync.Mutex
	runID           string
	nodeAddr        string
	epoch           uint64
	status          runpkg.NodeStatus
	paused          bool
	planKey         string
	imports         []string
	dispatchImports []artifact.ImportRequest
	mintCalls       int
}

func newQCBlobNodeState(runID, nodeAddr string, epoch uint64) *qcBlobNodeState {
	return &qcBlobNodeState{
		runID:    runID,
		nodeAddr: nodeAddr,
		epoch:    epoch,
		status:   runpkg.StatusRunning,
	}
}

func (s *qcBlobNodeState) setEpoch(epoch uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.epoch = epoch
}

func (s *qcBlobNodeState) setPaused(paused bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paused = paused
}

func (s *qcBlobNodeState) setStatus(status runpkg.NodeStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
}

func (s *qcBlobNodeState) mintCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mintCalls
}

type qcBlobNodeDaprClient struct {
	daprclient.Client
	state        *qcBlobNodeState
	objectBase   string
	getStateOnly bool
}

func (c *qcBlobNodeDaprClient) ImplActorClientStub(stub actor.Client, _ ...config.Option) {
	scoped, ok := stub.(*runpkg.ClientStub)
	if !ok {
		return
	}
	if !c.getStateOnly {
		scoped.MintScopedBlobURL = func(_ context.Context, req *runpkg.MintScopedBlobURLReq) (*runpkg.MintScopedBlobURLResp, error) {
			c.state.mu.Lock()
			c.state.mintCalls++
			active := req != nil && req.Epoch != 0 && req.Epoch == c.state.epoch && !c.state.paused && c.state.status == runpkg.StatusRunning
			key := ""
			method := ""
			if req != nil {
				key = req.Key
				method = req.Method
			}
			allowed := active && c.state.allowsKey(key, method, req.Epoch)
			objectBase := c.objectBase
			c.state.mu.Unlock()
			if !active {
				return &runpkg.MintScopedBlobURLResp{OK: false, StaleEpoch: true, ErrorCode: "STALE_EPOCH"}, nil
			}
			if !allowed {
				return &runpkg.MintScopedBlobURLResp{OK: false, ErrorCode: "BLOB_INVALID_KEY", ErrorMessage: blob.ErrInvalidKey.Error()}, nil
			}
			return &runpkg.MintScopedBlobURLResp{
				OK:     true,
				URL:    objectBase + "/blob?key=" + url.QueryEscape(key),
				Method: method,
			}, nil
		}
	}
	scoped.GetState = func(_ context.Context, _ *runpkg.GetNodeStateReq) (*runpkg.GetNodeStateResp, error) {
		c.state.mu.Lock()
		defer c.state.mu.Unlock()
		return &runpkg.GetNodeStateResp{
			RunID:        c.state.runID,
			NodeAddr:     c.state.nodeAddr,
			CurrentEpoch: c.state.epoch,
			Status:       c.state.status,
			ManualPaused: c.state.paused,
			Dispatch: &runpkg.DispatchSpec{
				RunID:       c.state.runID,
				NodeAddr:    c.state.nodeAddr,
				PlanBlobKey: c.state.planKey,
				Imports:     append([]artifact.ImportRequest(nil), c.state.dispatchImports...),
			},
		}, nil
	}
}

func (s *qcBlobNodeState) allowsKey(key, method string, epoch uint64) bool {
	method = strings.ToUpper(strings.TrimSpace(method))
	rest, ok := stripAttemptScopeKey(key)
	if !ok {
		return false
	}
	hasScope := rest != key
	runSeg := sanitizeRunSegment(s.runID)
	if method == http.MethodPut {
		if rest == runner.NodeLogBlobKey(s.runID, s.nodeAddr, epoch) {
			return true
		}
		if strings.HasPrefix(rest, "runs/"+runSeg+"/artifacts/") {
			return isArtifactObjectName(strings.TrimPrefix(rest, "runs/"+runSeg+"/artifacts/"))
		}
		if strings.HasPrefix(rest, "runs/"+runSeg+"/checkpoints/") {
			suffix := strings.TrimPrefix(rest, "runs/"+runSeg+"/checkpoints/")
			slash := strings.IndexByte(suffix, '/')
			if slash > 0 && checkpointNodeSegmentMatches(suffix[:slash], s.nodeAddr) {
				return checkpointObjectAllows(suffix[slash+1:], method, epoch, hasScope)
			}
		}
		return false
	}
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	if s.planKey != "" && (key == s.planKey || rest == s.planKey) {
		return true
	}
	for _, imp := range s.imports {
		if key == imp || rest == imp {
			return true
		}
	}
	if strings.HasPrefix(rest, "runs/"+runSeg+"/checkpoints/") {
		suffix := strings.TrimPrefix(rest, "runs/"+runSeg+"/checkpoints/")
		slash := strings.IndexByte(suffix, '/')
		if slash > 0 && checkpointNodeSegmentMatches(suffix[:slash], s.nodeAddr) {
			return checkpointObjectAllows(suffix[slash+1:], method, epoch, hasScope)
		}
	}
	return false
}

// QC-008: the production Sofa checkpoint writer emits attempt-prefixed .json
// keys. Exact active-assignment keys must be accepted while sibling attempts,
// generations, nodes and stale epochs remain hard denied.
func TestQC215cScopedCheckpointAttemptKeyParity(t *testing.T) {
	m := &taskScopedBlobMinter{
		runID:      "r",
		nodeAddr:   "worker.a",
		epoch:      2,
		generation: 1,
		attempt:    1,
		nodeLogKey: runner.NodeLogBlobKey("r", "worker.a", 2),
		runSeg:     sanitizeRunSegment("r"),
		nodeSeg:    sanitizeNodeSegment("worker.a"),
		nodeAlias:  sofaSanitizeSegment("worker.a", "worker"),
	}
	allowed := []struct {
		name   string
		key    string
		method string
	}{
		{"production checkpoint hashed segment", "g1-a1/runs/r/checkpoints/worker_a_51dc5787/seq-000001.json", http.MethodPut},
		{"production checkpoint writer segment", "g1-a1/runs/r/checkpoints/worker-a/seq-000001.json", http.MethodPut},
		{"production checkpoint read", "g1-a1/runs/r/checkpoints/worker-a/seq-000001.json", http.MethodGet},
		{"legacy current epoch zip", "runs/r/checkpoints/worker_a_51dc5787/seq-000001-e2-artifacts.zip", http.MethodPut},
		{"own artifact", "runs/r/artifacts/local.zip", http.MethodPut},
		{"assigned plan read", "runs/r/plan/plan.zip", http.MethodGet},
	}
	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			got, hardDenied := m.localAllow(tc.key, tc.method)
			assert.True(t, got, "key=%s method=%s", tc.key, tc.method)
			assert.False(t, hardDenied)
		})
	}
	denied := []struct {
		name   string
		key    string
		method string
	}{
		{"stale attempt write", "g1-a2/runs/r/checkpoints/worker-a/seq-000001.json", http.MethodPut},
		{"stale generation write", "g2-a1/runs/r/checkpoints/worker-a/seq-000001.json", http.MethodPut},
		{"sibling node write", "g1-a1/runs/r/checkpoints/worker-b/seq-000001.json", http.MethodPut},
		{"sibling node hashed write", "g1-a1/runs/r/checkpoints/worker_b_f577cc71/seq-000001.json", http.MethodPut},
		{"stale epoch zip write", "runs/r/checkpoints/worker_a_51dc5787/seq-000001-e1-artifacts.zip", http.MethodPut},
		{"malformed attempt prefix", "g1-ax/runs/r/checkpoints/worker-a/seq-000001.json", http.MethodPut},
		{"bare production json write", "runs/r/checkpoints/worker-a/seq-000001.json", http.MethodPut},
		{"unassigned run write", "g1-a1/runs/other/artifacts/x.zip", http.MethodPut},
	}
	for _, tc := range denied {
		t.Run(tc.name, func(t *testing.T) {
			got, hardDenied := m.localAllow(tc.key, tc.method)
			assert.False(t, got, "key=%s method=%s", tc.key, tc.method)
			assert.True(t, hardDenied)
		})
	}
}

// QC-003/QC-008: through the configured task store with no global BlobStore,
// production attempt-prefixed checkpoints and artifacts are authorized and
// stored, assigned reads remain available, and sibling/stale attempts are
// denied before any presign request.
func TestQC215cScopedProductionCheckpointStoreParity(t *testing.T) {
	t.Setenv("SOFA_SERVER_ADDR", "")
	t.Setenv("SOFA_API_TOKEN", "")
	boundary := newQCPresignBoundary(t, "fixture-token")
	state := newQCBlobNodeState("r", "worker.a", 2)
	state.planKey = "runs/r/plan/plan.zip"
	state.imports = []string{"runs/upstream-run/artifacts/art_up.zip"}
	state.dispatchImports = []artifact.ImportRequest{{
		Name: "up",
		Sources: []artifact.ImportSource{{
			Artifact: artifact.PublishedArtifact{BlobKey: "runs/upstream-run/artifacts/art_up.zip"},
		}},
	}}
	client := &qcBlobNodeDaprClient{state: state, objectBase: boundary.server.URL}
	opts := captureFactoryOptions(t, func() error {
		return startStandaloneWorker(context.Background(), &cobra.Command{},
			&workerCommandConfig{runtimeBin: "/nonexistent-podman-qc"},
			&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil,
			func() daprclient.Client { return client })
	})
	t.Setenv("SOFA_SERVER_ADDR", boundary.server.URL)
	t.Setenv("SOFA_API_TOKEN", "fixture-token")
	ctx := context.Background()
	store, err := opts.TaskBlobStore(ctx, "r", "worker.a", 2)
	require.NoError(t, err)
	require.NotNil(t, store)

	checkpointKey := "g1-a1/runs/r/checkpoints/worker-a/seq-000001.json"
	checkpointBytes := []byte(`{"seq":1,"diary":"step 1"}`)
	meta, err := store.Put(ctx, checkpointKey, bytes.NewReader(checkpointBytes), "")
	require.NoError(t, err)
	assert.Equal(t, checkpointKey, meta.Key)
	assert.Equal(t, checkpointBytes, []byte(boundary.object(checkpointKey)))

	artifactKey := "g1-a1/runs/r/artifacts/local.zip"
	_, err = store.Put(ctx, artifactKey, strings.NewReader("archive fixture"), "")
	require.NoError(t, err)
	assert.Equal(t, "archive fixture", boundary.object(artifactKey))

	boundary.seedObject("runs/r/plan/plan.zip", []byte("plan fixture"))
	boundary.seedObject("runs/upstream-run/artifacts/art_up.zip", []byte("import fixture"))
	priorKey := "g1-a2/runs/r/checkpoints/worker-a/seq-000000.json"
	boundary.seedObject(priorKey, []byte("prior checkpoint"))
	for key, want := range map[string]string{
		"runs/r/plan/plan.zip":                   "plan fixture",
		"runs/upstream-run/artifacts/art_up.zip": "import fixture",
		priorKey:                                 "prior checkpoint",
		"g1-a1/runs/r/checkpoints/worker-a/seq-000001.json": `{"seq":1,"diary":"step 1"}`,
	} {
		rc, _, getErr := store.Get(ctx, key, "")
		require.NoErrorf(t, getErr, "assigned read %s", key)
		data, readErr := io.ReadAll(rc)
		require.NoError(t, rc.Close())
		require.NoError(t, readErr)
		assert.Equalf(t, want, string(data), "assigned read %s", key)
	}

	beforeDenied := len(boundary.requests())
	deniedPuts := []string{
		"g1-a2/runs/r/checkpoints/worker-a/seq-000001.json",
		"g2-a1/runs/r/checkpoints/worker-a/seq-000001.json",
		"g1-a1/runs/r/checkpoints/worker-b/seq-000001.json",
	}
	for _, key := range deniedPuts {
		_, putErr := store.Put(ctx, key, strings.NewReader("denied"), "")
		require.Errorf(t, putErr, "stale/sibling PUT %s", key)
	}
	_, putErr := store.Put(ctx, "runs/r/checkpoints/worker_a_51dc5787/seq-000001-e1-artifacts.zip", strings.NewReader("stale epoch"), "")
	require.Error(t, putErr)
	_, _, getErr := store.Get(ctx, "runs/other/artifacts/unassigned.zip", "")
	require.Error(t, getErr)
	assert.Equal(t, beforeDenied, len(boundary.requests()), "denied operations must not reach presign")
}
