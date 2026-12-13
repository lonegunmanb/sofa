package minimaldomain

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/brand"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/session"
)

// miniExecutor is the example's complete domain seam. It receives one already-fenced execution
// request and only ever talks to the substrate through ExecutionEnv plus the injected control
// plane. A real product would map its own worker declaration here; this example uses the epoch
// number as a tiny script:
//
//	epoch 1 -> ask the human one question and park;
//	epoch 2 -> consume the human reply/board messages and hand the work in on pause;
//	epoch 3 -> persist a blob checkpoint, publish an artifact and succeed.
type miniExecutor struct {
	controlPlane nibexecutor.NodeControlPlane

	// started and drained are test observability only. They let the E2E test synchronise the board
	// message and pause with the live attempt instead of sleeping.
	started chan uint64
	drained chan []string
}

var _ nibexecutor.NodeExecutor = (*miniExecutor)(nil)

// ExecuteNode is the custom NodeExecutor SPI implementation.
func (x *miniExecutor) ExecuteNode(ctx context.Context, req nibexecutor.ExecuteNodeRequest, env nibexecutor.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
	if x.started != nil {
		select {
		case x.started <- req.Epoch:
		default:
		}
	}
	cp := env.ControlPlane
	if cp == nil {
		cp = x.controlPlane
	}
	if cp == nil {
		return nibexecutor.NodeOutcome{}, fmt.Errorf("minimal domain: control plane is not wired")
	}
	switch req.Epoch {
	case 1:
		return x.askHuman(req)
	case 2:
		return x.drainAndPause(ctx, req, env, cp)
	default:
		return x.finish(ctx, req, env, cp)
	}
}

// askHuman raises the only decision card of the example. The answer is not evaluated by the
// substrate; it is persisted on the card and replayed as a human interjection on the next epoch.
func (x *miniExecutor) askHuman(req nibexecutor.ExecuteNodeRequest) (nibexecutor.NodeOutcome, error) {
	cfg := decodeMiniConfig(req.Worker)
	return nibexecutor.NodeOutcome{
		Status: nibexecutor.StatusWaitingHuman,
		DecisionRequest: &session.DecisionRequest{
			Question:    "Should the minimal research brief continue?",
			Context:     fmt.Sprintf("topic=%q question=%q", cfg.Topic, cfg.Question),
			Options:     []string{"approve", "revise"},
			Recommended: "approve",
			Category:    session.DecisionCategoryArchitecture,
			Tags:        []string{"mini-research", "human-gate"},
		},
	}, nil
}

// drainAndPause models a long-running research turn: it consumes the human board FIFO and then
// yields cooperatively once the operator asks the run to pause. Only ExecutionEnv.PauseRequested
// is consulted, so the executor never reaches into the daemon's pause flag directly.
func (x *miniExecutor) drainAndPause(
	ctx context.Context,
	req nibexecutor.ExecuteNodeRequest,
	env nibexecutor.ExecutionEnv,
	cp nibexecutor.NodeControlPlane,
) (nibexecutor.NodeOutcome, error) {
	drained := map[string]struct{}{}
	for {
		if ctx.Err() != nil {
			// A cancelled context is the example cooperative-pause signal, so it maps to a Paused
			// outcome instead of a hard node failure.
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusPaused, PauseReason: "context cancelled"}, nil //nolint:nilerr // cancellation is modelled as a cooperative pause
		}
		items, err := cp.DrainInterjections(ctx)
		if err != nil {
			return nibexecutor.NodeOutcome{}, fmt.Errorf("drain interjections: %w", err)
		}
		for _, item := range items {
			if _, seen := drained[item.ID]; seen {
				continue
			}
			drained[item.ID] = struct{}{}
			if x.drained != nil {
				select {
				case x.drained <- []string{item.ID, item.Message}:
				default:
				}
			}
		}
		if env.PauseRequested != nil && env.PauseRequested() {
			return nibexecutor.NodeOutcome{
				Status:      nibexecutor.StatusPaused,
				PauseReason: "operator requested a cooperative pause",
			}, nil
		}
		select {
		case <-ctx.Done():
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusPaused, PauseReason: "context cancelled"}, nil
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// finish persists a blob-only checkpoint, publishes a report artifact and reports SUCCEEDED. The
// 40-hex commit token is an opaque identity for the host's promotion seam; this example's Git
// adapter accepts it without ever touching a repository.
func (x *miniExecutor) finish(
	ctx context.Context,
	req nibexecutor.ExecuteNodeRequest,
	env nibexecutor.ExecutionEnv,
	cp nibexecutor.NodeControlPlane,
) (nibexecutor.NodeOutcome, error) {
	if env.BlobStore == nil {
		return nibexecutor.NodeOutcome{}, fmt.Errorf("minimal domain: blob store is required")
	}
	branch := fmt.Sprintf("sofa/ckpt/%s/%s/e%d", req.RunID, gitx.NodeKey(req.NodeAddr), req.Epoch)

	diary := nibcheckpoint.DiaryInput{
		Completed: []string{"research brief synthesized"},
		Decisions: []string{"checkpoint persisted only in blob storage"},
		NextSteps: []string{"publish the research report artifact"},
	}
	seq, err := cp.BeginCheckpoint(ctx, req.Epoch, branch, miniBaseSHA, diary)
	if err != nil {
		return nibexecutor.NodeOutcome{}, fmt.Errorf("begin checkpoint: %w", err)
	}

	published, err := x.publishArtifact(ctx, req, env)
	if err != nil {
		return nibexecutor.NodeOutcome{}, err
	}

	snapshot := map[string]any{
		"run_id":      req.RunID,
		"node_addr":   req.NodeAddr,
		"epoch":       req.Epoch,
		"diary":       diary,
		"artifacts":   published,
		"final_sha":   miniCommitSHA,
		"recorded_at": time.Now().UTC().Format(time.RFC3339Nano),
	}
	snapshotBody, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return nibexecutor.NodeOutcome{}, fmt.Errorf("encode checkpoint snapshot: %w", err)
	}
	snapshotKey := fmt.Sprintf("runs/%s/checkpoints/%s/e%d.json", req.RunID, gitx.NodeKey(req.NodeAddr), req.Epoch)
	digest := sha256.Sum256(snapshotBody)
	meta, err := env.BlobStore.Put(ctx, snapshotKey, bytes.NewReader(snapshotBody), hex.EncodeToString(digest[:]))
	if err != nil {
		return nibexecutor.NodeOutcome{}, fmt.Errorf("store checkpoint snapshot: %w", err)
	}
	if err := cp.CompleteCheckpoint(ctx, req.Epoch, seq, miniCommitSHA, &meta); err != nil {
		return nibexecutor.NodeOutcome{}, fmt.Errorf("complete checkpoint: %w", err)
	}

	result, err := json.Marshal(map[string]string{
		"answer":  "mini research report ready",
		"topic":   decodeMiniConfig(req.Worker).Topic,
		"summary": miniOutputValue,
	})
	if err != nil {
		return nibexecutor.NodeOutcome{}, fmt.Errorf("encode result: %w", err)
	}
	workBranch := gitx.WorkBranchName(gitx.NamespacesFor(brand.DefaultSofa()), req.RunID, req.NodeAddr)
	return nibexecutor.NodeOutcome{
		Status:     nibexecutor.StatusSucceeded,
		WorkBranch: workBranch,
		CommitSHA:  miniCommitSHA,
		ResultJSON: result,
		Artifacts:  published,
	}, nil
}

// publishArtifact writes one report file and uploads it through the generic artifact service.
func (x *miniExecutor) publishArtifact(ctx context.Context, req nibexecutor.ExecuteNodeRequest, env nibexecutor.ExecutionEnv) ([]artifact.PublishedArtifact, error) {
	dir, err := os.MkdirTemp(env.TempRoot, "mini-artifacts-*")
	if err != nil {
		if env.TempRoot == "" {
			dir, err = os.MkdirTemp("", "mini-artifacts-*")
		}
		if err != nil {
			return nil, fmt.Errorf("create artifact directory: %w", err)
		}
	}
	defer func() { _ = os.RemoveAll(dir) }()

	cfg := decodeMiniConfig(req.Worker)
	body := fmt.Sprintf("# Mini research brief\n\ntopic: %s\n\nquestion: %s\n\nstatus: complete\n", cfg.Topic, cfg.Question)
	if err := os.WriteFile(filepath.Join(dir, "report.md"), []byte(body), 0o600); err != nil {
		return nil, fmt.Errorf("write artifact: %w", err)
	}
	svc := artifact.NewService(env.BlobStore, artifact.ServiceOptions{CacheDir: filepath.Join(dir, "cache")})
	published, err := svc.Publish(ctx, req.RunID, dir, []artifact.Artifact{
		{Name: "report", Type: "file", Path: "report.md", Required: true, NonEmpty: true},
	})
	if err != nil {
		return nil, fmt.Errorf("publish artifact: %w", err)
	}
	return published, nil
}

func decodeMiniConfig(raw json.RawMessage) miniNodeConfig {
	var cfg miniNodeConfig
	_ = json.Unmarshal(raw, &cfg)
	return cfg
}

// miniControlPlane adapts one NodeActor to the worker-side epoch-fenced callback interface. It is
// the same surface a remote Dapr-backed control plane implements; here every call is in-process.
type miniControlPlane struct {
	actor *node.NodeActor
}

var _ nibexecutor.NodeControlPlane = miniControlPlane{}

func (c miniControlPlane) RegisterCheckpointBranch(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) error {
	resp, err := c.actor.RegisterCheckpointBranch(ctx, &node.RegisterCheckpointBranchReq{
		Epoch: epoch, RepoURL: repoURL, Branch: branch, BaseSHA: baseSHA,
	})
	if err != nil {
		return err
	}
	if resp == nil || !resp.OK {
		return fmt.Errorf("register checkpoint branch rejected: %s", respErrorMessage(resp))
	}
	return nil
}

func (c miniControlPlane) BeginCheckpoint(ctx context.Context, epoch uint64, branch, initialSHA string, diary nibcheckpoint.DiaryInput) (uint64, error) {
	resp, err := c.actor.BeginCheckpoint(ctx, &node.BeginCheckpointReq{
		Epoch: epoch, Branch: branch, InitialSHA: initialSHA, Diary: diary,
	})
	if err != nil {
		return 0, err
	}
	if resp == nil || resp.ErrorCode != "" || resp.StaleEpoch {
		return 0, fmt.Errorf("begin checkpoint rejected: %w", checkpointError(resp))
	}
	return resp.Seq, nil
}

func (c miniControlPlane) AppendFinalSHA(ctx context.Context, epoch, seq uint64, finalSHA string) error {
	resp, err := c.actor.AppendFinalSHA(ctx, &node.AppendFinalSHAReq{Epoch: epoch, Seq: seq, FinalSHA: finalSHA})
	if err != nil {
		return err
	}
	if resp == nil || !resp.OK {
		return fmt.Errorf("append final sha rejected")
	}
	return nil
}

func (c miniControlPlane) CompleteCheckpoint(ctx context.Context, epoch, seq uint64, finalSHA string, artifactsSnap *blob.ObjectMeta) error {
	resp, err := c.actor.CompleteCheckpoint(ctx, &node.CompleteCheckpointReq{
		Epoch: epoch, Seq: seq, FinalSHA: finalSHA, ArtifactsSnapshot: artifactsSnap,
	})
	if err != nil {
		return err
	}
	if resp == nil || !resp.OK {
		return fmt.Errorf("complete checkpoint rejected")
	}
	return nil
}

func (c miniControlPlane) ListCheckpoints(ctx context.Context) ([]nibcheckpoint.CheckpointRecord, error) {
	resp, err := c.actor.ListCheckpoints(ctx, &node.ListCheckpointsReq{})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, nil
	}
	return resp.Records, nil
}

func (c miniControlPlane) DrainInterjections(ctx context.Context) ([]session.HumanInterjection, error) {
	return c.DrainInterjectionsForRole(ctx, session.InterjectionTargetWorker)
}

func (c miniControlPlane) DrainInterjectionsForRole(ctx context.Context, role string) ([]session.HumanInterjection, error) {
	resp, err := c.actor.DrainInterjections(ctx, &node.DrainInterjectionsReq{Role: role})
	if err != nil {
		return nil, err
	}
	if resp == nil || resp.StaleEpoch {
		return nil, fmt.Errorf("drain interjections fenced")
	}
	return resp.Items, nil
}

func (c miniControlPlane) HasPendingInterjections(ctx context.Context) (bool, error) {
	resp, err := c.actor.HasPendingInterjections(ctx, &node.HasPendingInterjectionsReq{})
	if err != nil {
		return false, err
	}
	return resp != nil && resp.HasPending, nil
}

func (c miniControlPlane) SaveQCLedgerSnapshot(ctx context.Context, epoch uint64, snapshot []byte) error {
	_, err := c.actor.SaveQCLedgerSnapshot(ctx, &node.SaveQCLedgerSnapshotReq{Epoch: epoch, Snapshot: snapshot})
	return err
}

func (c miniControlPlane) LoadQCLedgerSnapshot(ctx context.Context) ([]byte, error) {
	resp, err := c.actor.LoadQCLedgerSnapshot(ctx, &node.LoadQCLedgerSnapshotReq{})
	if err != nil || resp == nil {
		return nil, err
	}
	return resp.Snapshot, nil
}

func (c miniControlPlane) RegisterWorkBranch(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) error {
	resp, err := c.actor.RegisterWorkBranch(ctx, &node.RegisterWorkBranchReq{
		Epoch: epoch, RepoURL: repoURL, Branch: branch, BaseSHA: baseSHA,
	})
	if err != nil {
		return err
	}
	if resp == nil || !resp.OK {
		return fmt.Errorf("register work branch rejected")
	}
	return nil
}

func (c miniControlPlane) BootstrapSessionContext(ctx context.Context, epoch uint64) (nibexecutor.SessionBootstrap, error) {
	resp, err := c.actor.BootstrapSessionContext(ctx, &node.BootstrapSessionContextReq{Epoch: epoch})
	if err != nil {
		return nibexecutor.SessionBootstrap{}, err
	}
	if resp == nil {
		return nibexecutor.SessionBootstrap{}, nil
	}
	return nibexecutor.SessionBootstrap{
		CurrentEpoch:          resp.CurrentEpoch,
		Checkpoints:           resp.Checkpoints,
		Conversation:          resp.Conversation,
		UnrepliedHumanCount:   resp.UnrepliedHumanCount,
		RestoredCheckpointSeq: resp.RestoredCheckpointSeq,
		NextTimelineSeq:       resp.NextTimelineSeq,
		PendingInterjections:  resp.PendingInterjections,
		StaleEpoch:            resp.StaleEpoch,
	}, nil
}

func (c miniControlPlane) ListConversation(ctx context.Context, afterSeq uint64) ([]session.ConversationEntry, int, error) {
	resp, err := c.actor.ListConversation(ctx, &node.ListConversationReq{AfterSeq: afterSeq})
	if err != nil || resp == nil {
		return nil, 0, err
	}
	return resp.Entries, resp.PendingUnrepliedHumanCount, nil
}

func (c miniControlPlane) PostBoardMessage(ctx context.Context, text string) (nibexecutor.BoardPostResult, error) {
	state, err := c.actor.GetState(ctx, &node.GetNodeStateReq{})
	if err != nil || state == nil {
		return nibexecutor.BoardPostResult{}, err
	}
	resp, err := c.actor.PostBoardMessage(ctx, &node.PostBoardMessageReq{
		RunID: state.RunID, NodeAddr: state.NodeAddr, Epoch: state.CurrentEpoch, Text: text,
	})
	if err != nil || resp == nil {
		return nibexecutor.BoardPostResult{}, err
	}
	if !resp.OK {
		return nibexecutor.BoardPostResult{}, fmt.Errorf("post board message rejected: %s", resp.ErrorMessage)
	}
	return nibexecutor.BoardPostResult{Seq: resp.Seq, CurrentEpoch: resp.CurrentEpoch, Reply: resp.Reply}, nil
}

func respErrorMessage(resp *node.EpochFencedResp) string {
	if resp == nil {
		return "nil response"
	}
	if resp.ErrorMessage != "" {
		return resp.ErrorMessage
	}
	return resp.ErrorCode
}

func checkpointError(resp *node.BeginCheckpointResp) error {
	if resp == nil {
		return fmt.Errorf("nil response")
	}
	if resp.ErrorMessage != "" {
		return fmt.Errorf("%s", resp.ErrorMessage)
	}
	if resp.ErrorCode != "" {
		return fmt.Errorf("%s", resp.ErrorCode)
	}
	if resp.StaleEpoch {
		return fmt.Errorf("stale epoch %d", resp.CurrentEpoch)
	}
	return fmt.Errorf("checkpoint rejected")
}

// miniControlPlaneFor returns a control plane bound to the node actor. The runtime uses it when the
// daemon did not inject an ExecutionEnv.ControlPlane (the in-process assembly).
func miniControlPlaneFor(actor *node.NodeActor) miniControlPlane {
	return miniControlPlane{actor: actor}
}
