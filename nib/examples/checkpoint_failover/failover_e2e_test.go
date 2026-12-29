package checkpointfailover_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	checkpointfailover "github.com/lonegunmanb/sofa/nib/examples/checkpoint_failover"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

func TestProgressDigestIsDeterministic(t *testing.T) {
	t.Parallel()

	first := checkpointfailover.ProgressDigest(0)
	assert.Len(t, first, 64)
	assert.Equal(t, first, checkpointfailover.ProgressDigest(0))
	assert.Equal(t, checkpointfailover.ProgressDigest(1), checkpointfailover.ProgressDigest(1))
	assert.NotEqual(t, first, checkpointfailover.ProgressDigest(1))
	assert.NotEqual(t, checkpointfailover.ProgressDigest(1), checkpointfailover.ProgressDigest(2))
	assert.Equal(t, checkpointfailover.ProgressDigest(8), checkpointfailover.ProgressDigest(8))
}

func TestDemoExecutorFreshRunSavesCheckpointPerStep(t *testing.T) {
	t.Parallel()

	store := newMemoryArtifactStore()
	checkpoints := &fakeCheckpointStore{artifacts: store}
	rt := &fakeRuntime{artifacts: store, checkpoints: checkpoints}
	task := demoAssignedTask(t, 3, 0)
	task.TaskID = "task-fresh"
	task.Generation = 1
	task.Attempt = 1

	outcome, err := checkpointfailover.NewDemoExecutor().Execute(context.Background(), task, rt)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	assert.Equal(t, checkpointfailover.ProgressDigest(3), outcome.OutcomeDigest)
	require.Len(t, outcome.ArtifactRefs, 1)
	require.Len(t, checkpoints.saved, 3)
	for i, saved := range checkpoints.saved {
		var cp checkpointfailover.CheckpointState
		require.NoError(t, json.Unmarshal(saved.data, &cp))
		assert.Equal(t, i+1, cp.CompletedSteps)
		assert.Equal(t, 3, cp.TotalSteps)
		assert.Equal(t, checkpointfailover.ProgressDigest(i+1), cp.ProgressDigest)
	}

	raw := mustReadArtifact(t, store, outcome.ArtifactRefs[0])
	var artifact checkpointfailover.ResultArtifact
	require.NoError(t, json.Unmarshal(raw, &artifact))
	assert.Equal(t, "task-fresh", artifact.TaskID)
	assert.Equal(t, uint64(1), artifact.Generation)
	assert.Equal(t, uint64(1), artifact.Attempt)
	assert.Equal(t, 3, artifact.TotalSteps)
	assert.Equal(t, 3, artifact.CompletedSteps)
	assert.Equal(t, checkpointfailover.ProgressDigest(3), artifact.ProgressDigest)
	assert.Equal(t, uint64(0), artifact.ResumedFromCheckpointSeq)
	assert.Equal(t, 3, artifact.ExecutedStepsThisAttempt)
}

func TestDemoExecutorResumesFromCheckpointWithoutRecomputing(t *testing.T) {
	t.Parallel()

	store := newMemoryArtifactStore()
	checkpoints := &fakeCheckpointStore{artifacts: store}
	rt := &fakeRuntime{artifacts: store, checkpoints: checkpoints}
	first := demoAssignedTask(t, 3, 0)
	first.TaskID = "task-resume"
	first.Attempt = 1
	_, err := checkpointfailover.NewDemoExecutor().Execute(context.Background(), first, rt)
	require.NoError(t, err)
	require.Len(t, checkpoints.saved, 3)
	stepOne := checkpoints.saved[0]

	checkpoints.saved = nil
	checkpoints.lastSeq = 1
	resumed := first
	resumed.Attempt = 2
	resumed.CheckpointSeq = 1
	resumed.CheckpointBlobKey = stepOne.blobKey
	resumed.CheckpointDigest = stepOne.blobDigest

	outcome, err := checkpointfailover.NewDemoExecutor().Execute(context.Background(), resumed, rt)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	assert.Equal(t, checkpointfailover.ProgressDigest(3), outcome.OutcomeDigest)
	require.Len(t, checkpoints.saved, 2, "only steps 2 and 3 may be re-executed and checkpointed")
	var secondCheckpoint checkpointfailover.CheckpointState
	require.NoError(t, json.Unmarshal(checkpoints.saved[0].data, &secondCheckpoint))
	assert.Equal(t, 2, secondCheckpoint.CompletedSteps)
	var thirdCheckpoint checkpointfailover.CheckpointState
	require.NoError(t, json.Unmarshal(checkpoints.saved[1].data, &thirdCheckpoint))
	assert.Equal(t, 3, thirdCheckpoint.CompletedSteps)

	require.Len(t, outcome.ArtifactRefs, 1)
	raw := mustReadArtifact(t, store, outcome.ArtifactRefs[0])
	var artifact checkpointfailover.ResultArtifact
	require.NoError(t, json.Unmarshal(raw, &artifact))
	assert.Equal(t, uint64(2), artifact.Attempt)
	assert.Equal(t, uint64(1), artifact.ResumedFromCheckpointSeq)
	assert.Equal(t, 2, artifact.ExecutedStepsThisAttempt)
	assert.Equal(t, 3, artifact.CompletedSteps)
	assert.Equal(t, checkpointfailover.ProgressDigest(3), artifact.ProgressDigest)
}

func TestDemoExecutorAllStepsCheckpointedDoesNotDelayOrReexecute(t *testing.T) {
	t.Parallel()

	store := newMemoryArtifactStore()
	checkpoints := &fakeCheckpointStore{artifacts: store}
	rt := &fakeRuntime{artifacts: store, checkpoints: checkpoints}
	first := demoAssignedTask(t, 2, 0)
	_, err := checkpointfailover.NewDemoExecutor().Execute(context.Background(), first, rt)
	require.NoError(t, err)
	require.Len(t, checkpoints.saved, 2)
	final := checkpoints.saved[1]
	checkpoints.saved = nil
	checkpoints.lastSeq = 2

	resumed := demoAssignedTask(t, 2, 5000)
	resumed.Attempt = 3
	resumed.CheckpointSeq = 2
	resumed.CheckpointBlobKey = final.blobKey
	resumed.CheckpointDigest = final.blobDigest
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	started := time.Now()
	outcome, err := checkpointfailover.NewDemoExecutor().Execute(ctx, resumed, rt)
	require.NoError(t, err)
	assert.Less(t, time.Since(started), time.Second)
	assert.Empty(t, checkpoints.saved)
	require.Len(t, outcome.ArtifactRefs, 1)
	var artifact checkpointfailover.ResultArtifact
	require.NoError(t, json.Unmarshal(mustReadArtifact(t, store, outcome.ArtifactRefs[0]), &artifact))
	assert.Equal(t, uint64(2), artifact.ResumedFromCheckpointSeq)
	assert.Equal(t, 0, artifact.ExecutedStepsThisAttempt)
	assert.Equal(t, 2, artifact.CompletedSteps)
}

func TestDemoExecutorPauseStopsBeforeNextStep(t *testing.T) {
	t.Parallel()

	store := newMemoryArtifactStore()
	pauseCh := make(chan struct{})
	checkpoints := &fakeCheckpointStore{artifacts: store, onSave: func() { close(pauseCh) }}
	rt := &fakeRuntime{artifacts: store, checkpoints: checkpoints, pauseCh: pauseCh}
	task := demoAssignedTask(t, 3, 5000)

	started := time.Now()
	outcome, err := checkpointfailover.NewDemoExecutor().Execute(context.Background(), task, rt)
	require.NoError(t, err)
	assert.Less(t, time.Since(started), time.Second)
	assert.False(t, outcome.Status.IsTerminal())
	require.Len(t, checkpoints.saved, 1)
}

func TestDemoExecutorRejectsInvalidPayloadAndCheckpoint(t *testing.T) {
	t.Parallel()

	store := newMemoryArtifactStore()
	checkpoints := &fakeCheckpointStore{artifacts: store}
	rt := &fakeRuntime{artifacts: store, checkpoints: checkpoints}

	invalid := demoAssignedTask(t, 0, 0)
	_, err := checkpointfailover.NewDemoExecutor().Execute(context.Background(), invalid, rt)
	require.Error(t, err)

	tampered := []byte(`{"completed_steps":1,"total_steps":3,"progress_digest":"deadbeef"}`)
	meta, err := store.Put(context.Background(), "tampered.json", bytes.NewReader(tampered), "")
	require.NoError(t, err)
	resumed := demoAssignedTask(t, 3, 0)
	resumed.CheckpointSeq = 1
	resumed.CheckpointBlobKey = meta.Key
	resumed.CheckpointDigest = meta.SHA256
	_, err = checkpointfailover.NewDemoExecutor().Execute(context.Background(), resumed, rt)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "progress digest")

	missingKey := demoAssignedTask(t, 3, 0)
	missingKey.CheckpointSeq = 1
	_, err = checkpointfailover.NewDemoExecutor().Execute(context.Background(), missingKey, rt)
	require.Error(t, err)
}

func demoAssignedTask(t *testing.T, totalSteps, delayMS int) executor.AssignedTask {
	t.Helper()
	payload, err := json.Marshal(checkpointfailover.Payload{TotalSteps: totalSteps, StepDelayMS: delayMS})
	require.NoError(t, err)
	return executor.AssignedTask{
		TaskID:     "task-demo",
		Generation: 1,
		Attempt:    1,
		Spec: model.TaskSpec{
			TaskID:     "task-demo",
			Executor:   checkpointfailover.DemoExecutorName,
			Generation: 1,
			Payload:    payload,
		},
	}
}

func mustReadArtifact(t *testing.T, store *memoryArtifactStore, ref model.ArtifactRef) []byte {
	t.Helper()
	rc, _, err := store.Get(context.Background(), ref.BlobKey, ref.Digest)
	require.NoError(t, err)
	raw, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	require.NoError(t, errors.Join(readErr, closeErr))
	return raw
}

type memoryArtifactStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	meta    map[string]blob.ObjectMeta
}

func newMemoryArtifactStore() *memoryArtifactStore {
	return &memoryArtifactStore{objects: map[string][]byte{}, meta: map[string]blob.ObjectMeta{}}
}

func (s *memoryArtifactStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	if err := ctx.Err(); err != nil {
		return blob.ObjectMeta{}, err
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return blob.ObjectMeta{}, err
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if expectedSHA256 != "" && expectedSHA256 != digest {
		return blob.ObjectMeta{}, blob.ErrDigestMismatch
	}
	meta := blob.ObjectMeta{Key: key, SHA256: digest, SizeBytes: int64(len(raw))}
	s.mu.Lock()
	s.objects[key] = append([]byte(nil), raw...)
	s.meta[key] = meta
	s.mu.Unlock()
	return meta, nil
}

func (s *memoryArtifactStore) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, blob.ObjectMeta{}, err
	}
	s.mu.Lock()
	raw, ok := s.objects[key]
	meta := s.meta[key]
	s.mu.Unlock()
	if !ok {
		return nil, blob.ObjectMeta{}, blob.ErrNotFound
	}
	sum := sha256.Sum256(raw)
	if expectedSHA256 != "" && hex.EncodeToString(sum[:]) != expectedSHA256 {
		return nil, blob.ObjectMeta{}, blob.ErrDigestMismatch
	}
	return io.NopCloser(bytes.NewReader(raw)), meta, nil
}

type savedCheckpoint struct {
	seq        uint64
	data       []byte
	blobKey    string
	blobDigest string
}

type fakeCheckpointStore struct {
	mu        sync.Mutex
	lastSeq   uint64
	saved     []savedCheckpoint
	artifacts *memoryArtifactStore
	onSave    func()
}

func (s *fakeCheckpointStore) Save(ctx context.Context, cp executor.Checkpoint) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.lastSeq + 1
	if cp.Seq != 0 && cp.Seq != next {
		return 0, fmt.Errorf("checkpoint seq %d does not match next %d", cp.Seq, next)
	}
	key, digest := "", ""
	if len(cp.Data) > 0 {
		meta, err := s.artifacts.Put(ctx, fmt.Sprintf("checkpoints/%d.json", next), bytes.NewReader(cp.Data), "")
		if err != nil {
			return 0, err
		}
		key, digest = meta.Key, meta.SHA256
	}
	s.lastSeq = next
	s.saved = append(s.saved, savedCheckpoint{
		seq: next, data: append([]byte(nil), cp.Data...), blobKey: key, blobDigest: digest,
	})
	if s.onSave != nil {
		s.onSave()
	}
	return next, nil
}

type fakeRuntime struct {
	artifacts   executor.ArtifactStore
	checkpoints executor.CheckpointStore
	pauseCh     chan struct{}
}

func (r *fakeRuntime) Sandboxes() executor.SandboxManager    { return nil }
func (r *fakeRuntime) LLMProxy() executor.LLMProxyManager    { return nil }
func (r *fakeRuntime) Artifacts() executor.ArtifactStore     { return r.artifacts }
func (r *fakeRuntime) Checkpoints() executor.CheckpointStore { return r.checkpoints }
func (r *fakeRuntime) Events() executor.EventSink            { return nil }
func (r *fakeRuntime) Decisions() executor.DecisionClient    { return nil }
func (r *fakeRuntime) PauseRequested() <-chan struct{}       { return r.pauseCh }

const (
	e2eTotalSteps       = 6
	e2eStepDelayMS      = 2000
	e2eOwnerID          = "checkpoint-failover-e2e"
	e2eGeneration       = uint64(1)
	e2eAppTokenServer   = "app-server-token"
	e2eDaprTokenServer  = "dapr-server-token"
	e2eAppTokenWorker1  = "app-worker-1-token"
	e2eDaprTokenWorker1 = "dapr-worker-1-token"
	e2eAppTokenWorker2  = "app-worker-2-token"
	e2eDaprTokenWorker2 = "dapr-worker-2-token"

	e2eStartupTimeout  = 60 * time.Second
	e2eStepTimeout     = 60 * time.Second
	e2eFailoverTimeout = 120 * time.Second
	e2eTerminalTimeout = 60 * time.Second
	e2eReleaseTimeout  = 60 * time.Second
	e2eStopWait        = 15 * time.Second
)

type managedProc struct {
	name     string
	cmd      *exec.Cmd
	logPath  string
	done     chan struct{}
	stopWait time.Duration
	exitErr  error
}

func startManagedProc(t *testing.T, name, bin string, args, env []string, logPath string, stopWait time.Duration) *managedProc {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatalf("create log directory for %s: %v", name, err)
	}
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("create log file for %s: %v", name, err)
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatalf("start %s (%s): %v", name, bin, err)
	}
	proc := &managedProc{
		name: name, cmd: cmd, logPath: logPath, done: make(chan struct{}), stopWait: stopWait,
	}
	go func() {
		proc.exitErr = cmd.Wait()
		_ = logFile.Close()
		close(proc.done)
	}()
	t.Cleanup(proc.stop)
	return proc
}

func (p *managedProc) stop() {
	select {
	case <-p.done:
		return
	default:
	}
	if p.cmd.Process != nil {
		if err := p.cmd.Process.Signal(os.Interrupt); err == nil {
			select {
			case <-p.done:
				return
			case <-time.After(p.stopWait):
			}
		}
		_ = p.cmd.Process.Kill()
	}
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
	}
}

func (p *managedProc) forceKill(t *testing.T) time.Duration {
	t.Helper()
	if p.cmd.Process == nil {
		t.Fatalf("%s has no running process", p.name)
	}
	started := time.Now()
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatalf("force kill %s: %v", p.name, err)
	}
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not exit after forced termination", p.name)
	}
	if p.exitErr == nil {
		t.Fatalf("%s exited cleanly after forced termination; expected non-zero exit status", p.name)
	}
	return time.Since(started)
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if info, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil && !info.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate repository root above %s", dir)
		}
		dir = parent
	}
}

func resolveDaprBinaries(t *testing.T) (string, string) {
	t.Helper()
	root := repoRoot(t)
	goos, goarch := runtime.GOOS, runtime.GOARCH
	suffix := ""
	if goos == "windows" {
		suffix = ".exe"
	}
	home, _ := os.UserHomeDir()
	daprd := firstExistingFile(
		os.Getenv("NIB_DAPRD_BIN"),
		filepath.Join(root, "release-dapr", goos+"_"+goarch, "daprd"+suffix),
		filepath.Join(home, ".dapr", "bin", "daprd"+suffix),
		lookPath("daprd"+suffix),
	)
	scheduler := firstExistingFile(
		os.Getenv("NIB_SCHEDULER_BIN"),
		filepath.Join(root, "release-dapr", goos+"_"+goarch, "scheduler"+suffix),
		filepath.Join(home, ".dapr", "bin", "scheduler"+suffix),
		lookPath("scheduler"+suffix),
	)
	if daprd != "" && scheduler != "" {
		return daprd, scheduler
	}
	message := fmt.Sprintf(
		"Dapr binaries not found (daprd=%q scheduler=%q); run `go run ./scripts/fetch-dapr-bins.go -out release-dapr -targets %s/%s` or set NIB_DAPRD_BIN/NIB_SCHEDULER_BIN",
		daprd, scheduler, goos, goarch,
	)
	if os.Getenv("SOFA_REQUIRE_DAPR_E2E") == "1" {
		t.Fatal(message)
	}
	t.Skip(message)
	return "", ""
}

func firstExistingFile(candidates ...string) string {
	for _, candidate := range candidates {
		if strings.TrimSpace(candidate) == "" {
			continue
		}
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

func lookPath(name string) string {
	path, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	return path
}

func mergeEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok && envHasKey(overrides, key) {
			continue
		}
		out = append(out, entry)
	}
	for key, value := range overrides {
		out = append(out, key+"="+value)
	}
	return out
}

func envHasKey(overrides map[string]string, key string) bool {
	for candidate := range overrides {
		if strings.EqualFold(candidate, key) {
			return true
		}
	}
	return false
}

func e2eFastEnv(base []string) []string {
	return mergeEnv(base, map[string]string{
		"NIB_REGISTRY_HEARTBEAT_INTERVAL": "300ms",
		"NIB_REGISTRY_SUSPECT_TIMEOUT":    "900ms",
		"NIB_REGISTRY_PROBE_INTERVAL":     "300ms",
		"NIB_REGISTRY_DEAD_THRESHOLD":     "2",
		"NIB_OUTBOX_RETRY_BASE":           "150ms",
	})
}

func reserveLoopbackPorts(t *testing.T, count int) []int {
	t.Helper()
	listeners := make([]net.Listener, 0, count)
	ports := make([]int, 0, count)
	for range count {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			for _, open := range listeners {
				_ = open.Close()
			}
			t.Fatalf("reserve loopback port: %v", err)
		}
		listeners = append(listeners, listener)
		ports = append(ports, listener.Addr().(*net.TCPAddr).Port)
	}
	for _, open := range listeners {
		_ = open.Close()
	}
	return ports
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

type preparedDaprDir struct {
	rootDir       string
	componentsDir string
	configPath    string
}

func prepareDaprDir(t *testing.T, stateDir, nameResolutionDB string) preparedDaprDir {
	t.Helper()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("create dapr state dir %s: %v", stateDir, err)
	}
	keyPath, err := daprhost.EnsureMasterKey(stateDir)
	require.NoError(t, err)
	componentsDir, err := daprhost.WriteComponents(stateDir, keyPath)
	require.NoError(t, err)
	configPath, err := daprhost.WriteNameResolutionConfig(stateDir, nameResolutionDB)
	require.NoError(t, err)
	return preparedDaprDir{rootDir: stateDir, componentsDir: componentsDir, configPath: configPath}
}

type daprInstance struct {
	proc         *managedProc
	httpPort     int
	grpcPort     int
	appPort      int
	appID        string
	appAPIToken  string
	daprAPIToken string
}

type daprdStartSpec struct {
	name          string
	appID         string
	appPort       int
	appAPIToken   string
	daprAPIToken  string
	schedulerAddr string
	dir           preparedDaprDir
	logPath       string
}

func startDaprd(t *testing.T, bin string, spec daprdStartSpec) daprInstance {
	t.Helper()
	ports := reserveLoopbackPorts(t, 5)
	httpPort, grpcPort := ports[0], ports[1]
	args := []string{
		"--mode=standalone",
		"--app-id=" + spec.appID,
		"--dapr-listen-addresses=127.0.0.1",
		"--dapr-http-port=" + strconv.Itoa(httpPort),
		"--dapr-grpc-port=" + strconv.Itoa(grpcPort),
		"--dapr-internal-grpc-listen-address=127.0.0.1",
		"--dapr-internal-grpc-port=" + strconv.Itoa(ports[2]),
		"--dapr-public-listen-address=127.0.0.1",
		"--dapr-public-port=" + strconv.Itoa(ports[3]),
		"--metrics-listen-address=127.0.0.1",
		"--metrics-port=" + strconv.Itoa(ports[4]),
		"--enable-metrics=false",
		"--scheduler-host-address=" + spec.schedulerAddr,
		"--resources-path=" + spec.dir.componentsDir,
		"--config=" + spec.dir.configPath,
		"--disable-builtin-k8s-secret-store=true",
		"--enable-mtls=false",
		"--dapr-graceful-shutdown-seconds=2",
		"--log-level=info",
		"--app-port=" + strconv.Itoa(spec.appPort),
		"--app-channel-address=127.0.0.1",
		"--app-protocol=http",
	}
	env := mergeEnv(os.Environ(), map[string]string{
		"APP_API_TOKEN":  spec.appAPIToken,
		"DAPR_API_TOKEN": spec.daprAPIToken,
		"DAPR_HOST_IP":   "127.0.0.1",
	})
	proc := startManagedProc(t, spec.name, bin, args, env, spec.logPath, 8*time.Second)
	waitHTTPService(t, fmt.Sprintf("http://127.0.0.1:%d/v1.0/healthz/outbound", httpPort), proc, e2eStartupTimeout, http.StatusOK, http.StatusNoContent)
	return daprInstance{
		proc: proc, httpPort: httpPort, grpcPort: grpcPort, appPort: spec.appPort,
		appID: spec.appID, appAPIToken: spec.appAPIToken, daprAPIToken: spec.daprAPIToken,
	}
}

func waitHTTPService(t *testing.T, url string, proc *managedProc, timeout time.Duration, accepted ...int) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	httpClient := &http.Client{Timeout: time.Second}
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-proc.done:
			t.Fatalf("%s exited before %s became ready: %v\n%s", proc.name, url, proc.exitErr, readLogTail(proc.logPath, 40))
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			cancel()
			t.Fatalf("build readiness request for %s: %v", url, err)
		}
		resp, err := httpClient.Do(req)
		cancel()
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			for _, code := range accepted {
				if resp.StatusCode == code {
					return
				}
			}
			lastErr = fmt.Errorf("unexpected status %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s: %v\n%s", url, lastErr, readLogTail(proc.logPath, 40))
}

func newDaprClient(t *testing.T, grpcPort int, token string) daprclient.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dc, err := daprclient.NewClientWithAddressContext(ctx, "127.0.0.1:"+strconv.Itoa(grpcPort))
	require.NoError(t, err)
	dc.WithAuthToken(token)
	t.Cleanup(dc.Close)
	return dc
}

func waitDaprGRPCReady(t *testing.T, dc daprclient.Client, proc *managedProc, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-proc.done:
			t.Fatalf("%s exited before gRPC became ready: %v\n%s", proc.name, proc.exitErr, readLogTail(proc.logPath, 40))
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := dc.GrpcClient().GetMetadata(ctx, &pb.GetMetadataRequest{})
		cancel()
		if err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s gRPC readiness\n%s", proc.name, readLogTail(proc.logPath, 40))
}

func waitActorRuntimeReady(t *testing.T, dc daprclient.Client, proc *managedProc, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		select {
		case <-proc.done:
			t.Fatalf("%s exited before actor runtime readiness: %v\n%s", proc.name, proc.exitErr, readLogTail(proc.logPath, 40))
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		resp, err := dc.GrpcClient().GetMetadata(ctx, &pb.GetMetadataRequest{})
		cancel()
		if err != nil {
			last = err.Error()
			time.Sleep(100 * time.Millisecond)
			continue
		}
		ar := resp.GetActorRuntime()
		if ar == nil {
			last = "actor runtime missing"
			time.Sleep(100 * time.Millisecond)
			continue
		}
		last = fmt.Sprintf("status=%s host_ready=%v placement=%q", ar.GetRuntimeStatus().String(), ar.GetHostReady(), ar.GetPlacement())
		if ar.GetRuntimeStatus() == pb.ActorRuntime_RUNNING && ar.GetHostReady() && strings.Contains(ar.GetPlacement(), "connected") {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s actor runtime readiness (%s)\n%s", proc.name, last, readLogTail(proc.logPath, 40))
}

func readLogTail(path string, maxLines int) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("(unable to read %s: %v)", path, err)
	}
	text := strings.TrimRight(string(raw), "\r\n")
	if text == "" {
		return "(empty log)"
	}
	lines := strings.Split(text, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}

func dumpFailureLogs(t *testing.T, logDir string) {
	entries, err := os.ReadDir(logDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		t.Logf("=== %s (tail) ===\n%s", entry.Name(), readLogTail(filepath.Join(logDir, entry.Name()), 80))
	}
}

type failoverEnv struct {
	t             *testing.T
	root          string
	repoRoot      string
	nibBin        string
	clientBin     string
	daprdBin      string
	schedulerBin  string
	schedulerAddr string
	nrDB          string
	blobDir       string
	workers       map[string]*workerProcess
}

type serverProcess struct {
	proc         *managedProc
	dapr         daprInstance
	daprClient   daprclient.Client
	dir          preparedDaprDir
	publicPort   int
	internalPort int
	publicURL    string
}

type workerProcess struct {
	id        string
	proc      *managedProc
	dapr      daprInstance
	dir       preparedDaprDir
	appPort   int
	appToken  string
	daprToken string
}

func newFailoverEnv(t *testing.T) *failoverEnv {
	t.Helper()
	daprdBin, schedulerBin := resolveDaprBinaries(t)
	root := t.TempDir()
	env := &failoverEnv{
		t: t, root: root, repoRoot: repoRoot(t),
		daprdBin: daprdBin, schedulerBin: schedulerBin,
		nrDB:    filepath.Join(root, "nr.db"),
		blobDir: filepath.Join(root, "blobs"),
		workers: map[string]*workerProcess{},
	}
	require.NoError(t, os.MkdirAll(env.blobDir, 0o700))
	t.Cleanup(func() {
		if t.Failed() {
			dumpFailureLogs(t, filepath.Join(root, "logs"))
		}
	})
	env.nibBin = env.buildBinary("nib", nibCLIPackage(env.repoRoot))
	env.clientBin = env.buildBinary("checkpoint-client", "./nib/examples/checkpoint_failover/cmd/client")
	env.schedulerAddr = env.startScheduler()
	return env
}

func (e *failoverEnv) buildBinary(name, pkg string) string {
	e.t.Helper()
	output := filepath.Join(e.root, "bin", name+exeSuffix())
	require.NoError(e.t, os.MkdirAll(filepath.Dir(output), 0o755))
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", output, pkg)
	cmd.Dir = e.repoRoot
	cmd.Env = os.Environ()
	combined, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("go build %s failed: %v\n%s", pkg, err, combined)
	}
	return output
}

func nibCLIPackage(root string) string {
	for _, candidate := range []struct {
		dir string
		pkg string
	}{
		{filepath.Join(root, "nib", "cmd", "nib"), "./nib/cmd/nib"},
		{filepath.Join(root, "cmd", "nib"), "./cmd/nib"},
	} {
		if info, err := os.Stat(candidate.dir); err == nil && info.IsDir() {
			return candidate.pkg
		}
	}
	return "./nib/cmd/nib"
}

func (e *failoverEnv) startScheduler() string {
	e.t.Helper()
	ports := reserveLoopbackPorts(e.t, 5)
	dataDir := filepath.Join(e.root, "scheduler")
	require.NoError(e.t, os.MkdirAll(dataDir, 0o700))
	args := []string{
		"--mode=standalone",
		"--id=dapr-scheduler-server-0",
		"--etcd-embed=true",
		"--etcd-data-dir=" + dataDir,
		"--placement-enabled=true",
		"--listen-address=127.0.0.1",
		"--port=" + strconv.Itoa(ports[0]),
		"--healthz-listen-address=127.0.0.1",
		"--healthz-port=" + strconv.Itoa(ports[1]),
		"--metrics-listen-address=127.0.0.1",
		"--metrics-port=" + strconv.Itoa(ports[2]),
		"--enable-metrics=false",
		"--etcd-client-listen-address=127.0.0.1",
		"--etcd-client-port=" + strconv.Itoa(ports[3]),
		"--etcd-initial-cluster=dapr-scheduler-server-0=http://127.0.0.1:" + strconv.Itoa(ports[4]),
		"--log-level=info",
	}
	proc := startManagedProc(e.t, "scheduler", e.schedulerBin, args, os.Environ(),
		filepath.Join(e.root, "logs", "scheduler.log"), 2*time.Second)
	waitHTTPService(e.t, fmt.Sprintf("http://127.0.0.1:%d/healthz", ports[1]), proc, e2eStartupTimeout, http.StatusOK)
	return "127.0.0.1:" + strconv.Itoa(ports[0])
}

func (e *failoverEnv) startServerPair(suffix string) *serverProcess {
	e.t.Helper()
	serverStateDir := filepath.Join(e.root, "server")
	dir := prepareDaprDir(e.t, filepath.Join(serverStateDir, "dapr"), e.nrDB)
	appPort := reserveLoopbackPorts(e.t, 1)[0]
	dapr := startDaprd(e.t, e.daprdBin, daprdStartSpec{
		name:          "daprd-server" + suffix,
		appID:         "nib-server",
		appPort:       appPort,
		appAPIToken:   e2eAppTokenServer,
		daprAPIToken:  e2eDaprTokenServer,
		schedulerAddr: e.schedulerAddr,
		dir:           dir,
		logPath:       filepath.Join(e.root, "logs", "daprd-server"+suffix+".log"),
	})
	dc := newDaprClient(e.t, dapr.grpcPort, e2eDaprTokenServer)
	waitDaprGRPCReady(e.t, dc, dapr.proc, e2eStartupTimeout)

	publicPort := reserveLoopbackPorts(e.t, 1)[0]
	args := []string{
		"server",
		"--dev",
		"--listen=127.0.0.1:" + strconv.Itoa(publicPort),
		"--internal-listen=127.0.0.1:" + strconv.Itoa(appPort),
		"--state-dir=" + serverStateDir,
		"--app-id=nib-server",
		"--app-api-token=" + e2eAppTokenServer,
		"--dapr-api-token=" + e2eDaprTokenServer,
		"--dapr-grpc-port=" + strconv.Itoa(dapr.grpcPort),
		"--external-scheduler=" + e.schedulerAddr,
		"--name-resolution-db=" + e.nrDB,
		"--blob-dir=" + e.blobDir,
		"--dispatcher-interval=100ms",
	}
	proc := startManagedProc(e.t, "nib-server"+suffix, e.nibBin, args, e2eFastEnv(os.Environ()),
		filepath.Join(e.root, "logs", "server"+suffix+".log"), e2eStopWait)
	publicURL := "http://127.0.0.1:" + strconv.Itoa(publicPort)
	waitHTTPService(e.t, publicURL+"/healthz", proc, e2eStartupTimeout, http.StatusOK)
	waitActorRuntimeReady(e.t, dc, dapr.proc, e2eStartupTimeout)
	return &serverProcess{
		proc: proc, dapr: dapr, daprClient: dc, dir: dir,
		publicPort: publicPort, internalPort: appPort, publicURL: publicURL,
	}
}

func (e *failoverEnv) startWorker(id, appToken, daprToken string) *workerProcess {
	e.t.Helper()
	stateDir := filepath.Join(e.root, id)
	dir := prepareDaprDir(e.t, filepath.Join(stateDir, "dapr"), e.nrDB)
	appPort := reserveLoopbackPorts(e.t, 1)[0]
	appID := "nib-worker-" + id
	dapr := startDaprd(e.t, e.daprdBin, daprdStartSpec{
		name: "daprd-" + id, appID: appID, appPort: appPort,
		appAPIToken: appToken, daprAPIToken: daprToken,
		schedulerAddr: e.schedulerAddr, dir: dir,
		logPath: filepath.Join(e.root, "logs", "daprd-"+id+".log"),
	})
	dc := newDaprClient(e.t, dapr.grpcPort, daprToken)
	waitDaprGRPCReady(e.t, dc, dapr.proc, e2eStartupTimeout)

	args := []string{
		"worker",
		"--id=" + id,
		"--app-id=" + appID,
		"--listen=127.0.0.1:" + strconv.Itoa(appPort),
		"--state-dir=" + stateDir,
		"--app-api-token=" + appToken,
		"--dapr-api-token=" + daprToken,
		"--dapr-grpc-port=" + strconv.Itoa(dapr.grpcPort),
		"--external-scheduler=" + e.schedulerAddr,
		"--name-resolution-db=" + e.nrDB,
		"--blob-dir=" + e.blobDir,
		"--max-concurrency=1",
		"--cpu-reserve=0",
	}
	proc := startManagedProc(e.t, "nib-"+id, e.nibBin, args, e2eFastEnv(os.Environ()),
		filepath.Join(e.root, "logs", id+".log"), e2eStopWait)
	waitActorRuntimeReady(e.t, dc, dapr.proc, e2eStartupTimeout)
	worker := &workerProcess{
		id: id, proc: proc, dapr: dapr, dir: dir, appPort: appPort,
		appToken: appToken, daprToken: daprToken,
	}
	e.workers[id] = worker
	return worker
}

func (e *failoverEnv) restartServer(old *serverProcess) *serverProcess {
	e.t.Helper()
	old.proc.stop()
	old.daprClient.Close()
	old.dapr.proc.stop()
	return e.startServerPair("-restart")
}

type clientSubmitOutput struct {
	Accepted   bool             `json:"accepted"`
	TaskID     string           `json:"task_id"`
	Generation uint64           `json:"generation"`
	Status     model.TaskStatus `json:"status"`
	Reason     string           `json:"reason,omitempty"`
}

type clientArtifactOutput struct {
	Name      string          `json:"name"`
	BlobKey   string          `json:"blob_key"`
	Digest    string          `json:"digest"`
	SizeBytes int64           `json:"size_bytes"`
	Content   json.RawMessage `json:"content,omitempty"`
	Text      string          `json:"text,omitempty"`
}

type clientQueryOutput struct {
	Found         bool                       `json:"found"`
	TaskID        string                     `json:"task_id"`
	Generation    uint64                     `json:"generation"`
	Status        model.TaskStatus           `json:"status"`
	Attempt       uint64                     `json:"attempt"`
	CheckpointSeq uint64                     `json:"checkpoint_seq"`
	Terminal      *tasktypes.TerminalReceipt `json:"terminal"`
	AckedAt       *time.Time                 `json:"acked_at,omitempty"`
	Artifacts     []clientArtifactOutput     `json:"artifacts"`
}

func runClientBinary(t *testing.T, clientBin string, args ...string) ([]byte, time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, clientBin, args...)
	cmd.Env = os.Environ()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	started := time.Now()
	err := cmd.Run()
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("checkpoint-client %v failed after %s: %v\nstdout:\n%s\nstderr:\n%s",
			args, elapsed, err, stdout.String(), stderr.String())
	}
	return stdout.Bytes(), elapsed
}

func waitForTaskSnapshot(
	t *testing.T, sdk *client.Client, taskID string, generation uint64,
	timeout time.Duration, desc string, pred func(*tasktypes.GetTaskResp) bool,
) *tasktypes.GetTaskResp {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last *tasktypes.GetTaskResp
	var lastErr error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		snap, err := sdk.GetTask(ctx, taskID, generation)
		cancel()
		if err == nil {
			last = snap
			if snap != nil && pred(snap) {
				return snap
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			raw, _ := json.Marshal(last)
			t.Fatalf("timed out after %s waiting for %s (last snapshot=%s, last error=%v)", timeout, desc, raw, lastErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitForWorkers(
	t *testing.T, sdk *client.Client, includeDead bool,
	timeout time.Duration, desc string, pred func(*client.WorkersResponse) bool,
) *client.WorkersResponse {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last *client.WorkersResponse
	var lastErr error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		resp, err := sdk.ListWorkers(ctx, includeDead)
		cancel()
		if err == nil {
			last = resp
			if resp != nil && pred(resp) {
				return resp
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			raw, _ := json.Marshal(last)
			t.Fatalf("timed out after %s waiting for %s (last workers=%s, last error=%v)", timeout, desc, raw, lastErr)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func findWorkerView(resp *client.WorkersResponse, processID string) (client.WorkerView, bool) {
	if resp == nil {
		return client.WorkerView{}, false
	}
	for _, worker := range resp.Workers {
		if worker.ProcessID == processID {
			return worker, true
		}
	}
	return client.WorkerView{}, false
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func downloadPresignedBlob(t *testing.T, sdk *client.Client, key, digest string, expectedSize int64) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	presign, err := sdk.PresignBlob(ctx, client.PresignBlobRequest{
		Key: key, Method: http.MethodGet, SHA256: digest,
	})
	require.NoError(t, err)
	require.NotEmpty(t, presign.URL)
	require.Equal(t, http.MethodGet, presign.Method)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, presign.URL, nil)
	require.NoError(t, err)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	if expectedSize > 0 {
		require.Len(t, raw, int(expectedSize))
	}
	sum := sha256.Sum256(raw)
	assert.Equal(t, digest, hex.EncodeToString(sum[:]))
	return raw
}

type registryEnvelope struct {
	Control struct {
		WorkerStatus map[string]string `json:"worker_status"`
		WorkerSlots  map[string]int    `json:"worker_slots"`
	} `json:"control"`
	Domain struct {
		Leases       map[string]json.RawMessage `json:"leases"`
		PendingQueue []json.RawMessage          `json:"pending_queue"`
		ClosedClaims map[string]json.RawMessage `json:"closed_claims"`
	} `json:"domain"`
}

type taskEnvelope struct {
	Control struct {
		Status         string `json:"status"`
		Attempt        uint64 `json:"attempt"`
		CheckpointSeq  uint64 `json:"checkpoint_seq"`
		TerminalAcked  bool   `json:"terminal_acked"`
		ArtifactPinned bool   `json:"artifact_pinned"`
	} `json:"control"`
	Domain struct {
		Task *struct {
			ArtifactPin struct {
				Holder string `json:"holder"`
			} `json:"artifact_pin"`
		} `json:"task"`
		Terminal *struct {
			Status  string     `json:"status"`
			AckedAt *time.Time `json:"acked_at"`
		} `json:"terminal"`
		PendingReleases []json.RawMessage `json:"pending_releases"`
	} `json:"domain"`
}

func readActorEnvelope(ctx context.Context, dc daprclient.Client, actorType, actorID string, out any) error {
	resp, err := dc.GetActorState(ctx, &daprclient.GetActorStateRequest{
		ActorType: actorType,
		ActorID:   actorID,
		KeyName:   actorrt.KeyActorEnvelope,
	})
	if err != nil {
		return err
	}
	if len(resp.Data) == 0 {
		return fmt.Errorf("empty %s/%s actor envelope", actorType, actorID)
	}
	if err := json.Unmarshal(resp.Data, out); err != nil {
		return fmt.Errorf("decode %s/%s actor envelope: %w", actorType, actorID, err)
	}
	return nil
}

func getRegistryEnvelope(ctx context.Context, dc daprclient.Client) (registryEnvelope, error) {
	var env registryEnvelope
	err := readActorEnvelope(ctx, dc, "ProcessRegistryActor", "global", &env)
	return env, err
}

func getTaskEnvelope(ctx context.Context, dc daprclient.Client, taskID string) (taskEnvelope, error) {
	var env taskEnvelope
	err := readActorEnvelope(ctx, dc, "TaskActor", taskID, &env)
	return env, err
}

type releaseState struct {
	workers  *client.WorkersResponse
	registry registryEnvelope
	task     taskEnvelope
}

func waitForFullRelease(
	t *testing.T, sdk *client.Client, dc daprclient.Client, taskID string,
	leaseKeys []string, timeout time.Duration,
) releaseState {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last releaseState
	var lastErr error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		workers, wErr := sdk.ListWorkers(ctx, true)
		registry, rErr := getRegistryEnvelope(ctx, dc)
		taskEnv, tErr := getTaskEnvelope(ctx, dc, taskID)
		cancel()
		last = releaseState{workers: workers, registry: registry, task: taskEnv}
		lastErr = errors.Join(wErr, rErr, tErr)
		if lastErr == nil && releaseComplete(workers, registry, taskEnv, taskID, leaseKeys) {
			return last
		}
		if time.Now().After(deadline) {
			rawWorkers, _ := json.Marshal(workers)
			rawRegistry, _ := json.Marshal(registry)
			rawTask, _ := json.Marshal(taskEnv)
			t.Fatalf("timed out after %s waiting for full resource release (error=%v)\nworkers=%s\nregistry=%s\ntask=%s",
				timeout, lastErr, rawWorkers, rawRegistry, rawTask)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func releaseComplete(
	workers *client.WorkersResponse, registry registryEnvelope, taskEnv taskEnvelope,
	taskID string, leaseKeys []string,
) bool {
	if workers == nil || workers.PendingQueueDepth != 0 {
		return false
	}
	for _, worker := range workers.Workers {
		if worker.ActiveSlots != 0 {
			return false
		}
	}
	if len(registry.Domain.Leases) != 0 || len(registry.Domain.PendingQueue) != 0 {
		return false
	}
	for _, key := range leaseKeys {
		if _, ok := registry.Domain.ClosedClaims[key]; !ok {
			return false
		}
	}
	for _, slots := range registry.Control.WorkerSlots {
		if slots != 0 {
			return false
		}
	}
	if len(taskEnv.Domain.PendingReleases) != 0 || taskEnv.Domain.Task == nil {
		return false
	}
	return taskEnv.Domain.Task.ArtifactPin.Holder == tasktypes.TerminalPinHolder(taskID)
}

func waitForPostAckState(
	t *testing.T, sdk *client.Client, dc daprclient.Client, taskID string,
	leaseKeys []string, timeout time.Duration,
) releaseState {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last releaseState
	var lastErr error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		workers, wErr := sdk.ListWorkers(ctx, true)
		registry, rErr := getRegistryEnvelope(ctx, dc)
		taskEnv, tErr := getTaskEnvelope(ctx, dc, taskID)
		cancel()
		last = releaseState{workers: workers, registry: registry, task: taskEnv}
		lastErr = errors.Join(wErr, rErr, tErr)
		if lastErr == nil && postAckComplete(workers, registry, taskEnv, leaseKeys) {
			return last
		}
		if time.Now().After(deadline) {
			rawWorkers, _ := json.Marshal(workers)
			rawRegistry, _ := json.Marshal(registry)
			rawTask, _ := json.Marshal(taskEnv)
			t.Fatalf("timed out after %s waiting for ack persistence (error=%v)\nworkers=%s\nregistry=%s\ntask=%s",
				timeout, lastErr, rawWorkers, rawRegistry, rawTask)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func postAckComplete(
	workers *client.WorkersResponse, registry registryEnvelope, taskEnv taskEnvelope, leaseKeys []string,
) bool {
	if workers == nil || workers.PendingQueueDepth != 0 {
		return false
	}
	for _, worker := range workers.Workers {
		if worker.ActiveSlots != 0 {
			return false
		}
	}
	if len(registry.Domain.Leases) != 0 || len(registry.Domain.PendingQueue) != 0 {
		return false
	}
	for _, key := range leaseKeys {
		if _, ok := registry.Domain.ClosedClaims[key]; !ok {
			return false
		}
	}
	if !taskEnv.Control.TerminalAcked || taskEnv.Domain.Task == nil {
		return false
	}
	if taskEnv.Domain.Task.ArtifactPin.Holder != "" || len(taskEnv.Domain.PendingReleases) != 0 {
		return false
	}
	return taskEnv.Domain.Terminal != nil && taskEnv.Domain.Terminal.AckedAt != nil
}

func TestThreeProcessCheckpointFailoverAndServerRestart(t *testing.T) {
	env := newFailoverEnv(t)

	server := env.startServerPair("")
	env.startWorker("worker-1", e2eAppTokenWorker1, e2eDaprTokenWorker1)
	env.startWorker("worker-2", e2eAppTokenWorker2, e2eDaprTokenWorker2)
	sdk := client.New(server.publicURL, "")

	waitForWorkers(t, sdk, true, e2eStartupTimeout, "worker-1 and worker-2 HEALTHY with nib.demo.v1", func(resp *client.WorkersResponse) bool {
		w1, ok1 := findWorkerView(resp, "worker-1")
		w2, ok2 := findWorkerView(resp, "worker-2")
		return ok1 && ok2 && w1.Status == "HEALTHY" && w2.Status == "HEALTHY" &&
			containsString(w1.SupportedExecutors, checkpointfailover.DemoExecutorName) &&
			containsString(w2.SupportedExecutors, checkpointfailover.DemoExecutorName)
	})
	t.Logf("topology ready: real nib server + 2 nib workers + standalone Dapr scheduler; executor=%s", checkpointfailover.DemoExecutorName)

	// STEP 1: standalone client submits and exits immediately.
	submitRaw, submitElapsed := runClientBinary(t, env.clientBin,
		"submit",
		"-server", server.publicURL,
		"-owner-id", e2eOwnerID,
		"-generation", strconv.FormatUint(e2eGeneration, 10),
		"-total-steps", strconv.Itoa(e2eTotalSteps),
		"-step-delay-ms", strconv.Itoa(e2eStepDelayMS),
	)
	var submitted clientSubmitOutput
	require.NoError(t, json.Unmarshal(submitRaw, &submitted))
	require.True(t, submitted.Accepted, "client submit was rejected: %s", submitted.Reason)
	require.NotEmpty(t, submitted.TaskID)
	require.Equal(t, e2eGeneration, submitted.Generation)
	require.Less(t, submitElapsed, 5*time.Second, "client submit must exit immediately after acceptance")
	taskID := submitted.TaskID
	postSubmit := waitForTaskSnapshot(t, sdk, taskID, e2eGeneration, 10*time.Second, "task visible after submit", func(s *tasktypes.GetTaskResp) bool {
		return s.Found
	})
	require.False(t, postSubmit.Status.IsTerminal(), "client must exit before the multi-step task completes")
	t.Logf("STEP 1: independent client submitted task=%s generation=%d in %s and exited immediately (task status=%s)",
		taskID, e2eGeneration, submitElapsed, postSubmit.Status)

	// STEP 2: worker-1 acquires the lease and runs Attempt 1.
	attempt1 := waitForTaskSnapshot(t, sdk, taskID, e2eGeneration, e2eStepTimeout, "Attempt 1 RUNNING on worker-1", func(s *tasktypes.GetTaskResp) bool {
		return s.Found && s.Attempt == 1 && s.Status == model.TaskStatusRunning && s.LeaseID != "" && s.LeaseKey != ""
	})
	lease1ID, lease1Key := attempt1.LeaseID, attempt1.LeaseKey
	waitForWorkers(t, sdk, false, 10*time.Second, "worker-1 holds the lease and worker-2 is idle", func(resp *client.WorkersResponse) bool {
		w1, ok1 := findWorkerView(resp, "worker-1")
		w2, ok2 := findWorkerView(resp, "worker-2")
		return ok1 && ok2 && w1.ActiveSlots == 1 && w2.ActiveSlots == 0
	})
	t.Logf("STEP 2: worker-1 acquired lease_id=%s lease_key=%s (attempt=1, status=%s)", lease1ID, lease1Key, attempt1.Status)

	// STEP 3: worker-1 persists durable CheckpointSeq = 1.
	checkpointSnap := waitForTaskSnapshot(t, sdk, taskID, e2eGeneration, e2eStepTimeout, "CheckpointSeq = 1", func(s *tasktypes.GetTaskResp) bool {
		return s.Found && s.CheckpointSeq == 1 && s.CheckpointBlobKey != "" && s.CheckpointDigest != ""
	})
	checkpointRaw := downloadPresignedBlob(t, sdk, checkpointSnap.CheckpointBlobKey, checkpointSnap.CheckpointDigest, 0)
	var checkpointState checkpointfailover.CheckpointState
	require.NoError(t, json.Unmarshal(checkpointRaw, &checkpointState))
	assert.Equal(t, 1, checkpointState.CompletedSteps)
	assert.Equal(t, e2eTotalSteps, checkpointState.TotalSteps)
	assert.Equal(t, checkpointfailover.ProgressDigest(1), checkpointState.ProgressDigest)
	t.Logf("STEP 3: worker-1 persisted durable checkpoint seq=1 blob=%s digest=%s completed_steps=1",
		checkpointSnap.CheckpointBlobKey, checkpointSnap.CheckpointDigest)

	// STEP 4: external driver force-terminates worker-1.
	worker1 := env.workers["worker-1"]
	killElapsed := worker1.proc.forceKill(t)
	assert.Less(t, killElapsed, 5*time.Second)
	t.Logf("STEP 4: external driver force-terminated worker-1 pid=%d (SIGKILL exit observed in %s, wait status=%v)",
		worker1.proc.cmd.Process.Pid, killElapsed, worker1.proc.exitErr)

	// STEP 5: registry detects DEAD and worker-2 takes over Attempt 2.
	attempt2 := waitForTaskSnapshot(t, sdk, taskID, e2eGeneration, e2eFailoverTimeout, "Attempt 2 RUNNING on worker-2", func(s *tasktypes.GetTaskResp) bool {
		return s.Found && s.Attempt == 2 && s.Status == model.TaskStatusRunning &&
			s.LeaseID != "" && s.LeaseID != lease1ID && s.LeaseKey != "" && s.LeaseKey != lease1Key
	})
	lease2ID, lease2Key := attempt2.LeaseID, attempt2.LeaseKey
	waitForWorkers(t, sdk, true, 30*time.Second, "worker-1 DEAD and worker-2 active with takeover lease", func(resp *client.WorkersResponse) bool {
		w1, ok1 := findWorkerView(resp, "worker-1")
		w2, ok2 := findWorkerView(resp, "worker-2")
		return ok1 && ok2 && w1.Status == "DEAD" && w1.ActiveSlots == 0 && w2.Status == "HEALTHY" && w2.ActiveSlots == 1
	})
	t.Logf("STEP 5: nib detected worker-1 DEAD and worker-2 took over attempt=2 lease_id=%s lease_key=%s", lease2ID, lease2Key)

	// STEP 6: worker-2 resumes exactly from checkpoint 1 with zero recomputation.
	finalSnap := waitForTaskSnapshot(t, sdk, taskID, e2eGeneration, e2eTerminalTimeout, "task SUCCEEDED", func(s *tasktypes.GetTaskResp) bool {
		return s.Found && s.Status == model.TaskStatusSucceeded && s.Terminal != nil
	})
	require.NotNil(t, finalSnap.Terminal)
	require.Len(t, finalSnap.Terminal.ArtifactRefs, 1)
	artifactRef := finalSnap.Terminal.ArtifactRefs[0]
	artifactRaw := downloadPresignedBlob(t, sdk, artifactRef.BlobKey, artifactRef.Digest, artifactRef.SizeBytes)
	var result checkpointfailover.ResultArtifact
	require.NoError(t, json.Unmarshal(artifactRaw, &result))
	assert.Equal(t, taskID, result.TaskID)
	assert.Equal(t, e2eGeneration, result.Generation)
	assert.Equal(t, uint64(2), result.Attempt)
	assert.Equal(t, e2eTotalSteps, result.TotalSteps)
	assert.Equal(t, e2eTotalSteps, result.CompletedSteps)
	assert.Equal(t, checkpointfailover.ProgressDigest(e2eTotalSteps), result.ProgressDigest)
	assert.Equal(t, uint64(1), result.ResumedFromCheckpointSeq)
	assert.Equal(t, e2eTotalSteps-1, result.ExecutedStepsThisAttempt)
	assert.Equal(t, uint64(e2eTotalSteps), finalSnap.CheckpointSeq)
	t.Logf("STEP 6: worker-2 resumed from checkpoint_seq=%d and executed %d remaining steps (attempt=%d final_digest=%s)",
		result.ResumedFromCheckpointSeq, result.ExecutedStepsThisAttempt, result.Attempt, result.ProgressDigest)

	// STEP 7: exactly one adopted TerminalReceipt with deterministic digest and artifact.
	terminal := finalSnap.Terminal
	assert.Equal(t, taskID, terminal.TaskID)
	assert.Equal(t, e2eGeneration, terminal.Generation)
	assert.Equal(t, model.TaskStatusSucceeded, terminal.Status)
	assert.Equal(t, checkpointfailover.ProgressDigest(e2eTotalSteps), terminal.OutcomeDigest)
	require.Len(t, terminal.ArtifactRefs, 1)
	assert.Equal(t, "result", terminal.ArtifactRefs[0].Name)
	assert.Equal(t, artifactRef.Digest, terminal.ArtifactRefs[0].Digest)
	assert.Equal(t, int64(len(artifactRaw)), terminal.ArtifactRefs[0].SizeBytes)
	assert.Nil(t, terminal.AckedAt, "terminal must not be acknowledged before the post-restart client runs")
	assert.True(t, strings.HasSuffix(artifactRef.BlobKey, "/g1-a2/artifacts/result.json"),
		"only attempt 2's result may be adopted, got %s", artifactRef.BlobKey)
	recheck := waitForTaskSnapshot(t, sdk, taskID, e2eGeneration, 10*time.Second, "stable terminal receipt", func(s *tasktypes.GetTaskResp) bool {
		return s.Found && s.Terminal != nil
	})
	require.NotNil(t, recheck.Terminal)
	assert.Equal(t, terminal.OutcomeDigest, recheck.Terminal.OutcomeDigest)
	assert.Equal(t, terminal.FinishedAt, recheck.Terminal.FinishedAt)
	require.Len(t, recheck.Terminal.ArtifactRefs, 1)
	assert.Equal(t, artifactRef, recheck.Terminal.ArtifactRefs[0])
	t.Logf("STEP 7: unique TerminalReceipt adopted status=%s outcome_digest=%s artifacts=%d",
		terminal.Status, terminal.OutcomeDigest, len(terminal.ArtifactRefs))

	// STEP 8: all leases, queue entries, slots and pending releases are released.
	released := waitForFullRelease(t, sdk, server.daprClient, taskID, []string{lease1Key, lease2Key}, e2eReleaseTimeout)
	w1, ok := findWorkerView(released.workers, "worker-1")
	require.True(t, ok)
	assert.Equal(t, "DEAD", w1.Status)
	assert.Equal(t, 0, w1.ActiveSlots)
	w2, ok := findWorkerView(released.workers, "worker-2")
	require.True(t, ok)
	assert.Equal(t, "HEALTHY", w2.Status)
	assert.Equal(t, 0, w2.ActiveSlots)
	assert.Equal(t, 0, released.workers.PendingQueueDepth)
	assert.Empty(t, released.registry.Domain.Leases)
	assert.Empty(t, released.registry.Domain.PendingQueue)
	assert.Contains(t, released.registry.Domain.ClosedClaims, lease1Key)
	assert.Contains(t, released.registry.Domain.ClosedClaims, lease2Key)
	for id, slots := range released.registry.Control.WorkerSlots {
		assert.Zero(t, slots, "worker %s still holds active slots", id)
	}
	assert.Empty(t, released.task.Domain.PendingReleases)
	require.NotNil(t, released.task.Domain.Task)
	assert.Equal(t, tasktypes.TerminalPinHolder(taskID), released.task.Domain.Task.ArtifactPin.Holder)
	assert.False(t, released.task.Control.TerminalAcked)
	t.Logf("STEP 8: resources released: leases=0 pending_queue=0 active_slots=0 closed_claims=[%s,%s] pending_releases=0 artifact_pin=%s",
		lease1Key, lease2Key, released.task.Domain.Task.ArtifactPin.Holder)

	// STEP 9: restart nib server, query terminal receipt/artifact and acknowledge.
	restarted := env.restartServer(server)
	restartedSDK := client.New(restarted.publicURL, "")
	waitForWorkers(t, restartedSDK, true, 30*time.Second, "restarted server actor routing ready", func(resp *client.WorkersResponse) bool {
		return resp != nil && len(resp.Workers) > 0
	})
	queryRaw, queryElapsed := runClientBinary(t, env.clientBin,
		"query",
		"-server", restarted.publicURL,
		"-task-id", taskID,
		"-generation", strconv.FormatUint(e2eGeneration, 10),
		"-verify-artifacts=true",
		"-ack",
	)
	var queried clientQueryOutput
	require.NoError(t, json.Unmarshal(queryRaw, &queried))
	require.True(t, queried.Found)
	assert.Equal(t, taskID, queried.TaskID)
	assert.Equal(t, e2eGeneration, queried.Generation)
	assert.Equal(t, model.TaskStatusSucceeded, queried.Status)
	assert.Equal(t, uint64(2), queried.Attempt)
	assert.Equal(t, uint64(e2eTotalSteps), queried.CheckpointSeq)
	require.NotNil(t, queried.Terminal)
	assert.Equal(t, model.TaskStatusSucceeded, queried.Terminal.Status)
	assert.Equal(t, checkpointfailover.ProgressDigest(e2eTotalSteps), queried.Terminal.OutcomeDigest)
	assert.Equal(t, terminal.FinishedAt, queried.Terminal.FinishedAt)
	require.Len(t, queried.Terminal.ArtifactRefs, 1)
	assert.Equal(t, artifactRef, queried.Terminal.ArtifactRefs[0])
	require.NotNil(t, queried.AckedAt)
	require.NotNil(t, queried.Terminal.AckedAt)
	require.Len(t, queried.Artifacts, 1)
	assert.Equal(t, artifactRef.Name, queried.Artifacts[0].Name)
	assert.Equal(t, artifactRef.Digest, queried.Artifacts[0].Digest)
	assert.Equal(t, artifactRef.SizeBytes, queried.Artifacts[0].SizeBytes)
	assert.Equal(t, artifactRaw, []byte(queried.Artifacts[0].Content))

	ackState := waitForPostAckState(t, restartedSDK, restarted.daprClient, taskID, []string{lease1Key, lease2Key}, e2eReleaseTimeout)
	require.NotNil(t, ackState.task.Domain.Task)
	assert.Empty(t, ackState.task.Domain.Task.ArtifactPin.Holder)
	assert.Empty(t, ackState.task.Domain.PendingReleases)
	assert.True(t, ackState.task.Control.TerminalAcked)
	require.NotNil(t, ackState.task.Domain.Terminal)
	require.NotNil(t, ackState.task.Domain.Terminal.AckedAt)
	assert.Empty(t, ackState.registry.Domain.Leases)
	assert.Empty(t, ackState.registry.Domain.PendingQueue)
	assert.Contains(t, ackState.registry.Domain.ClosedClaims, lease1Key)
	assert.Contains(t, ackState.registry.Domain.ClosedClaims, lease2Key)
	assert.Equal(t, 0, ackState.workers.PendingQueueDepth)
	for _, worker := range ackState.workers.Workers {
		assert.Zero(t, worker.ActiveSlots)
	}
	t.Logf("STEP 9: restarted nib server served persisted TerminalReceipt and verified artifact in %s; AckTaskTerminal set acked_at=%s and cleared artifact_pin",
		queryElapsed, queried.AckedAt.UTC().Format(time.RFC3339Nano))
}
