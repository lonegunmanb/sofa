package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	appcfg "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cliTestStateManager struct {
	mu        sync.Mutex
	persisted map[string][]byte
	staged    map[string][]byte
}

func newCLITestStateManager() *cliTestStateManager {
	return &cliTestStateManager{persisted: make(map[string][]byte), staged: make(map[string][]byte)}
}

func (m *cliTestStateManager) Add(_ context.Context, stateName string, value any) error {
	return m.set(stateName, value)
}

func (m *cliTestStateManager) Get(_ context.Context, stateName string, reply any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, ok := m.staged[stateName]
	if !ok {
		raw, ok = m.persisted[stateName]
	}
	if !ok {
		return fmt.Errorf("state %q not found", stateName)
	}
	return json.Unmarshal(raw, reply)
}

func (m *cliTestStateManager) Set(_ context.Context, stateName string, value any) error {
	return m.set(stateName, value)
}

func (m *cliTestStateManager) set(stateName string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.staged[stateName] = raw
	m.mu.Unlock()
	return nil
}

func (m *cliTestStateManager) SetWithTTL(ctx context.Context, stateName string, value any, _ time.Duration) error {
	return m.Set(ctx, stateName, value)
}

func (m *cliTestStateManager) Remove(_ context.Context, stateName string) error {
	m.mu.Lock()
	delete(m.staged, stateName)
	delete(m.persisted, stateName)
	m.mu.Unlock()
	return nil
}

func (m *cliTestStateManager) Contains(_ context.Context, stateName string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.staged[stateName]
	if !ok {
		_, ok = m.persisted[stateName]
	}
	return ok, nil
}

func (m *cliTestStateManager) Save(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, raw := range m.staged {
		m.persisted[key] = append([]byte(nil), raw...)
	}
	m.staged = make(map[string][]byte)
	return nil
}

func (m *cliTestStateManager) Flush(context.Context) {}

func (m *cliTestStateManager) seedRaw(stateName string, raw []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.persisted[stateName] = append([]byte(nil), raw...)
}

func (m *cliTestStateManager) raw(stateName string) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]byte(nil), m.persisted[stateName]...)
}

type cliArtifactAckClient struct {
	terminal task.TerminalReceipt
	ackFn    func(task.AckTaskTerminalReq)
	mu       sync.Mutex
	acks     []task.AckTaskTerminalReq
}

func (c *cliArtifactAckClient) SubmitTask(context.Context, model.TaskSpec, nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	return nil, fmt.Errorf("unexpected submit")
}

func (c *cliArtifactAckClient) GetTask(_ context.Context, taskID string, generation uint64) (*task.GetTaskResp, error) {
	receipt := c.terminal
	return &task.GetTaskResp{Found: true, Generation: generation, Status: receipt.Status, Terminal: &receipt}, nil
}

func (c *cliArtifactAckClient) PauseTask(context.Context, task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return &task.PauseTaskResp{Accepted: true}, nil
}

func (c *cliArtifactAckClient) ResumeTask(context.Context, task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return &task.ResumeTaskResp{Accepted: true}, nil
}

func (c *cliArtifactAckClient) CancelTask(context.Context, task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return &task.CancelTaskResp{Accepted: true}, nil
}

func (c *cliArtifactAckClient) AckTaskTerminal(_ context.Context, req task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	c.mu.Lock()
	c.acks = append(c.acks, req)
	c.mu.Unlock()
	if c.ackFn != nil {
		c.ackFn(req)
	}
	return &task.AckTaskTerminalResp{Accepted: true}, nil
}

func (c *cliArtifactAckClient) ackCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.acks)
}

func storeCLITestPlan(t *testing.T, ctx context.Context, store blob.Store, runID string) blob.ObjectMeta {
	t.Helper()
	configDir := t.TempDir()
	const hcl = `
source "project" {
  url    = "https://example.test/repo.git"
  branch = "main"
}

sandbox "go" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  sandbox       = sandbox.go
  harness       = harness.copilot
  model         = "gpt-5"
  system_prompt = "Test"
}
`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "main.sofa.hcl"), []byte(hcl), 0o600))
	loaded, diags, err := appcfg.LoadDirectoryContext(ctx, configDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())
	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: ctx, Directory: configDir, BundlePath: "config"})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())
	planned, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	archivePath := filepath.Join(t.TempDir(), "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{ConfigDir: configDir}))
	file, err := os.Open(archivePath)
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	meta, err := store.Put(ctx, fmt.Sprintf("runs/%s/plan/plan.sofaplan", runID), file, "")
	require.NoError(t, err)
	return meta
}

func TestControlPlaneRunActorWiringPinsPersistsThenAcksArtifacts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const runID = "run-production-artifact-pin"
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	stateDir := t.TempDir()
	pinner, err := openRunArtifactPinner(stateDir)
	require.NoError(t, err)
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	meta := storeCLITestPlan(t, ctx, blobStore, runID)

	opts := newControlPlaneRunActorOptions(nil, blobStore, t.TempDir(), nil, controlPlaneWiring{artifactPinner: pinner})
	require.NotNil(t, opts.ArtifactPinner, "production control-plane wiring must configure the terminal artifact pinner")

	const taskID = "task-artifact-terminal"
	client := &cliArtifactAckClient{terminal: task.TerminalReceipt{
		TaskID: taskID, Generation: 1, Status: model.TaskStatusSucceeded,
		OutcomeDigest: "digest-artifact", FinishedAt: now,
		ArtifactRefs: []model.ArtifactRef{{Name: "output", BlobKey: "blob-artifact-1", Digest: "sha256-artifact"}},
	}}
	opts.NibBridge = run.NewNibTaskBridge(client, func() time.Time { return now })
	opts.Clock = func() time.Time { return now }
	actor := run.NewRunActor(opts)
	actor.SetID(runID)
	stateManager := newCLITestStateManager()
	actor.SetStateManager(stateManager)
	seed := map[string]any{
		"run_id": runID, "namespace": "default", "status": "RUNNING",
		"plan_blob_key": meta.Key, "plan_sha256": meta.SHA256, "seeds_applied": true,
		"nodes": map[string]any{
			"worker.w1": map[string]any{
				"address": "worker.w1", "canonical_address": "worker.w1", "kind": "worker",
				"status": "RUNNING", "current_epoch": 1, "task_id": taskID, "generation": 1,
				"issued_at": now.Add(-time.Hour).Format(time.RFC3339Nano),
				"repo_url":  "https://example.test/repo.git", "based_source": "refs/heads/main",
				"base_sha":    "1111111111111111111111111111111111111111",
				"work_branch": fmt.Sprintf("sofa/work/%s/worker.w1", runID),
			},
		},
	}
	seedRaw, err := json.Marshal(seed)
	require.NoError(t, err)
	stateManager.seedRaw("run_actor_v1", seedRaw)

	pinHolder := fmt.Sprintf("sofa.run.terminal:%s:worker.w1:%s:1", runID, taskID)
	pinPath := filepath.Join(stateDir, "artifact-pins.json")
	client.ackFn = func(req task.AckTaskTerminalReq) {
		assert.Equal(t, taskID, req.TaskID)
		store, openErr := artifact.NewFilePinStore(pinPath)
		require.NoError(t, openErr)
		pin, found, getErr := store.Get(ctx, pinHolder)
		require.NoError(t, getErr)
		require.True(t, found, "the artifact pin must be durable before ACK")
		assert.Contains(t, pin.BlobKeys, "blob-artifact-1")

		persisted := string(stateManager.raw("run_actor_v1"))
		assert.Contains(t, persisted, `"terminal_ack_pending":true`, "terminal adoption must be persisted before ACK")
		assert.Contains(t, persisted, `"terminal_adopted_generation":1`)
		assert.Contains(t, persisted, "blob-artifact-1")
	}

	_, err = actor.Reconcile(ctx, &run.ReconcileReq{Reason: "artifact_terminal"})
	require.NoError(t, err)
	assert.Equal(t, 1, client.ackCount(), "the terminal receipt must be acknowledged exactly once")
	persisted := string(stateManager.raw("run_actor_v1"))
	assert.NotContains(t, persisted, `"terminal_ack_pending":true`, "ACK completion must clear the pending marker")
	assert.Contains(t, persisted, `"terminal_adopted_generation":1`)
}
