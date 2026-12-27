package run

import (
	"context"
	"errors"
	"fmt"
	"strings"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/blob"
)

const (
	errCodeStaleEpoch              = "STALE_EPOCH"
	errCodeInvalidBaseSHA          = "INVALID_BASE_SHA"
	errCodeProtectedSourceBranch   = "PROTECTED_SOURCE_BRANCH"
	errCodeBranchOwnershipConflict = "BRANCH_OWNERSHIP_CONFLICT"
	errCodeBlobDigestMismatch      = "BLOB_DIGEST_MISMATCH"
	errCodeBlobInvalidKey          = "BLOB_INVALID_KEY"
	errCodePresignUnavailable      = "PRESIGN_UNAVAILABLE"
)

// RemoteNodeControlPlane implements runner.NodeControlPlane over a NodeActor ClientStub,
// translating lossless StaleEpoch / ErrorCode RPC responses back into Go sentinel errors.
type RemoteNodeControlPlane struct {
	stub   *ClientStub
	epoch  uint64
	domain NodeDomain
}

var _ runner.NodeControlPlane = (*RemoteNodeControlPlane)(nil)

// NewRemoteNodeControlPlane wraps a NodeActor ClientStub and optional execution epoch
// (used to fence DrainInterjections when epoch > 0).
func NewRemoteNodeControlPlane(stub *ClientStub, epoch uint64) (*RemoteNodeControlPlane, error) {
	if stub == nil {
		return nil, errors.New("node: client stub is required")
	}
	return &RemoteNodeControlPlane{
		stub:   stub,
		epoch:  epoch,
		domain: NoopNodeDomain{},
	}, nil
}

// WithDomain installs the ref-naming domain the client pre-flights local arguments with. The
// actor re-validates every argument server-side, so this only short-circuits obvious mistakes.
func (c *RemoteNodeControlPlane) WithDomain(domain NodeDomain) *RemoteNodeControlPlane {
	if domain != nil {
		c.domain = domain
	}
	return c
}

func (c *RemoteNodeControlPlane) refDomain() NodeDomain {
	if c == nil || c.domain == nil {
		return NoopNodeDomain{}
	}
	return c.domain
}

// NewRemoteNodeControlPlaneForNode constructs a Dapr-backed RemoteNodeControlPlane for (runID, canonicalNodeAddr, epoch).
func NewRemoteNodeControlPlaneForNode(client daprclient.Client, runID, canonicalNodeAddr string, epoch uint64) (*RemoteNodeControlPlane, error) {
	if client == nil {
		return nil, errors.New("node: dapr client is required")
	}
	stub, err := NewClientStubForNode(runID, canonicalNodeAddr, client)
	if err != nil {
		return nil, err
	}
	return NewRemoteNodeControlPlane(stub, epoch)
}

// BindMigrationStart atomically binds the epoch's deterministic migration start and registers the
// epoch checkpoint branch with that base. A repeated binding returns the first writer's SHA.
func (c *RemoteNodeControlPlane) BindMigrationStart(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) (string, error) {
	if err := checkCtx(ctx); err != nil {
		return "", err
	}
	if strings.TrimSpace(repoURL) == "" {
		return "", errors.New("repository url is required")
	}
	if _, err := c.refDomain().NormalizeRef(branch); err != nil {
		return "", err
	}
	if !c.refDomain().ValidRevision(baseSHA) {
		return "", fmt.Errorf("%w: %q", ErrInvalidRevision, baseSHA)
	}
	resp, err := c.stub.BindMigrationStart(ensureCtx(ctx), &BindMigrationStartReq{
		Epoch:   epoch,
		RepoURL: repoURL,
		Branch:  branch,
		BaseSHA: baseSHA,
	})
	if err != nil {
		return "", err
	}
	if resp == nil {
		return "", errors.New("node: nil bind migration start response")
	}
	if resp.StaleEpoch || resp.ErrorCode == errCodeStaleEpoch {
		return "", checkpoint.ErrStaleEpoch
	}
	if resp.ErrorCode != "" {
		return "", mapErrorCode(resp.ErrorCode, resp.ErrorMessage)
	}
	if !resp.OK {
		return "", errors.New("node: bind migration start rejected")
	}
	return resp.BaseSHA, nil
}

// GetMigrationStart returns the migration start bound to epoch, if any.
func (c *RemoteNodeControlPlane) GetMigrationStart(ctx context.Context, epoch uint64) (string, bool, error) {
	if err := checkCtx(ctx); err != nil {
		return "", false, err
	}
	resp, err := c.stub.GetMigrationStart(ensureCtx(ctx), &GetMigrationStartReq{Epoch: epoch})
	if err != nil {
		return "", false, err
	}
	if resp == nil {
		return "", false, errors.New("node: nil get migration start response")
	}
	if resp.StaleEpoch || resp.ErrorCode == errCodeStaleEpoch {
		return "", false, checkpoint.ErrStaleEpoch
	}
	if resp.ErrorCode != "" {
		return "", false, mapErrorCode(resp.ErrorCode, resp.ErrorMessage)
	}
	if !resp.Bound {
		return "", false, nil
	}
	return resp.BaseSHA, true, nil
}

// RegisterCheckpointBranch verifies epoch fencing and registers the epoch checkpoint branch before push.
func (c *RemoteNodeControlPlane) RegisterCheckpointBranch(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) error {
	if err := checkCtx(ctx); err != nil {
		return err
	}
	if strings.TrimSpace(repoURL) == "" {
		return errors.New("repository url is required")
	}
	if _, err := c.refDomain().NormalizeRef(branch); err != nil {
		return err
	}
	if !c.refDomain().ValidRevision(baseSHA) {
		return fmt.Errorf("%w: %q", ErrInvalidRevision, baseSHA)
	}
	resp, err := c.stub.RegisterCheckpointBranch(ensureCtx(ctx), &RegisterCheckpointBranchReq{
		Epoch:   epoch,
		RepoURL: repoURL,
		Branch:  branch,
		BaseSHA: baseSHA,
	})
	if err != nil {
		return err
	}
	return decodeFencedResp(resp)
}

// RegisterWorkBranch verifies epoch fencing and registers the node's final work_branch before push.
func (c *RemoteNodeControlPlane) RegisterWorkBranch(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) error {
	if err := checkCtx(ctx); err != nil {
		return err
	}
	if strings.TrimSpace(repoURL) == "" {
		return errors.New("repository url is required")
	}
	if _, err := c.refDomain().NormalizeRef(branch); err != nil {
		return err
	}
	if !c.refDomain().ValidRevision(baseSHA) {
		return fmt.Errorf("%w: %q", ErrInvalidRevision, baseSHA)
	}
	resp, err := c.stub.RegisterWorkBranch(ensureCtx(ctx), &RegisterWorkBranchReq{
		Epoch:   epoch,
		RepoURL: repoURL,
		Branch:  branch,
		BaseSHA: baseSHA,
	})
	if err != nil {
		return err
	}
	return decodeFencedResp(resp)
}

// BeginCheckpoint verifies epoch fencing, allocates a sequence number, and persists a StatusPending diary record.
func (c *RemoteNodeControlPlane) BeginCheckpoint(ctx context.Context, reqEpoch uint64, branch, initialSHA string, diary session.DiaryInput) (uint64, error) {
	if err := checkCtx(ctx); err != nil {
		return 0, err
	}
	if _, err := c.refDomain().NormalizeRef(branch); err != nil {
		return 0, err
	}
	if !c.refDomain().ValidRevision(initialSHA) {
		return 0, fmt.Errorf("%w: initial_sha %q", ErrInvalidRevision, initialSHA)
	}
	if err := diary.Validate(); err != nil {
		return 0, err
	}
	resp, err := c.stub.BeginCheckpoint(ensureCtx(ctx), &BeginCheckpointReq{
		Epoch:      reqEpoch,
		Branch:     branch,
		InitialSHA: initialSHA,
		Diary:      diary,
	})
	if err != nil {
		return 0, err
	}
	if resp == nil {
		return 0, errors.New("node: nil BeginCheckpoint response")
	}
	if resp.StaleEpoch || resp.ErrorCode == errCodeStaleEpoch {
		return 0, checkpoint.ErrStaleEpoch
	}
	if resp.ErrorCode != "" {
		return 0, mapErrorCode(resp.ErrorCode, resp.ErrorMessage)
	}
	return resp.Seq, nil
}

// AppendFinalSHA verifies epoch fencing and records finalSHA onto a pending checkpoint record.
func (c *RemoteNodeControlPlane) AppendFinalSHA(ctx context.Context, reqEpoch, seq uint64, finalSHA string) error {
	if err := checkCtx(ctx); err != nil {
		return err
	}
	if !c.refDomain().ValidRevision(finalSHA) {
		return fmt.Errorf("%w: final_sha %q", ErrInvalidRevision, finalSHA)
	}
	resp, err := c.stub.AppendFinalSHA(ensureCtx(ctx), &AppendFinalSHAReq{
		Epoch:    reqEpoch,
		Seq:      seq,
		FinalSHA: finalSHA,
	})
	if err != nil {
		return err
	}
	return decodeFencedResp(resp)
}

// CompleteCheckpoint verifies epoch fencing, stores ArtifactsSnapshot, and marks StatusComplete.
func (c *RemoteNodeControlPlane) CompleteCheckpoint(ctx context.Context, reqEpoch, seq uint64, finalSHA string, artifactsSnap *blob.ObjectMeta) error {
	return c.CompleteCheckpointWithQCRepros(ctx, reqEpoch, seq, finalSHA, artifactsSnap, nil)
}

// CompleteCheckpointWithQCRepros verifies epoch fencing, stores ArtifactsSnapshot and optional
// QCReprosSnapshot, and marks StatusComplete.
func (c *RemoteNodeControlPlane) CompleteCheckpointWithQCRepros(ctx context.Context, reqEpoch, seq uint64, finalSHA string, artifactsSnap, qcReprosSnap *blob.ObjectMeta) error {
	if err := checkCtx(ctx); err != nil {
		return err
	}
	if !c.refDomain().ValidRevision(finalSHA) {
		return fmt.Errorf("%w: final_sha %q", ErrInvalidRevision, finalSHA)
	}
	for _, snap := range []*blob.ObjectMeta{artifactsSnap, qcReprosSnap} {
		if snap == nil {
			continue
		}
		if err := blob.ValidateKey(snap.Key); err != nil {
			return err
		}
		if !blob.IsValidSHA256Hex(snap.SHA256) {
			return fmt.Errorf("%w: invalid snapshot sha256 %q", blob.ErrDigestMismatch, snap.SHA256)
		}
	}
	resp, err := c.stub.CompleteCheckpoint(ensureCtx(ctx), &CompleteCheckpointReq{
		Epoch:             reqEpoch,
		Seq:               seq,
		FinalSHA:          finalSHA,
		ArtifactsSnapshot: artifactsSnap,
		QCReprosSnapshot:  qcReprosSnap,
	})
	if err != nil {
		return err
	}
	return decodeFencedResp(resp)
}

// ListCheckpoints returns all checkpoint records ordered newest-to-oldest.
func (c *RemoteNodeControlPlane) ListCheckpoints(ctx context.Context) ([]checkpoint.CheckpointRecord, error) {
	if err := checkCtx(ctx); err != nil {
		return nil, err
	}
	resp, err := c.stub.ListCheckpoints(ensureCtx(ctx), &ListCheckpointsReq{})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, nil
	}
	return cloneCheckpointRecords(resp.Records), nil
}

// DrainInterjections atomically drains pending human interjections, translating stale epoch responses to ErrStaleEpoch.
func (c *RemoteNodeControlPlane) DrainInterjections(ctx context.Context) ([]session.HumanInterjection, error) {
	return c.DrainInterjectionsForRole(ctx, session.InterjectionTargetWorker)
}

// DrainInterjectionsForRole drains only the interjections aimed at one session role. A `both`
// message is handed to each role exactly once and stays queued until every target drained it.
func (c *RemoteNodeControlPlane) DrainInterjectionsForRole(ctx context.Context, role string) ([]session.HumanInterjection, error) {
	if err := checkCtx(ctx); err != nil {
		return nil, err
	}
	resp, err := c.stub.DrainInterjections(ensureCtx(ctx), &DrainInterjectionsReq{Epoch: c.epoch, Role: role})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, nil
	}
	if resp.StaleEpoch {
		return nil, checkpoint.ErrStaleEpoch
	}
	return resp.Items, nil
}

// HasPendingInterjections reports whether undrained operator interjections are queued.
func (c *RemoteNodeControlPlane) HasPendingInterjections(ctx context.Context) (bool, error) {
	if err := checkCtx(ctx); err != nil {
		return false, err
	}
	resp, err := c.stub.HasPendingInterjections(ensureCtx(ctx), &HasPendingInterjectionsReq{})
	if err != nil {
		return false, err
	}
	if resp == nil {
		return false, nil
	}
	return resp.HasPending, nil
}

// SaveQCLedgerSnapshot persists the QC ledger snapshot under strict epoch fencing.
func (c *RemoteNodeControlPlane) SaveQCLedgerSnapshot(ctx context.Context, epoch uint64, snapshot []byte) error {
	if err := checkCtx(ctx); err != nil {
		return err
	}
	resp, err := c.stub.SaveQCLedgerSnapshot(ensureCtx(ctx), &SaveQCLedgerSnapshotReq{
		Epoch:    epoch,
		Snapshot: append([]byte(nil), snapshot...),
	})
	if err != nil {
		return err
	}
	return decodeFencedResp(resp)
}

// LoadQCLedgerSnapshot loads the saved QC ledger snapshot bytes.
func (c *RemoteNodeControlPlane) LoadQCLedgerSnapshot(ctx context.Context) ([]byte, error) {
	if err := checkCtx(ctx); err != nil {
		return nil, err
	}
	resp, err := c.stub.LoadQCLedgerSnapshot(ensureCtx(ctx), &LoadQCLedgerSnapshotReq{})
	if err != nil {
		return nil, err
	}
	if resp == nil || len(resp.Snapshot) == 0 {
		return nil, nil
	}
	return append([]byte(nil), resp.Snapshot...), nil
}

// MintScopedBlobURL mints a short-lived scoped object URL for one key allowed by
// this node's epoch. It translates the actor's deterministic denial codes into
// sentinel errors so callers can branch with errors.Is.
func (c *RemoteNodeControlPlane) MintScopedBlobURL(ctx context.Context, req MintScopedBlobURLReq) (blob.PresignedURL, error) {
	if err := checkCtx(ctx); err != nil {
		return blob.PresignedURL{}, err
	}
	resp, err := c.stub.MintScopedBlobURL(ensureCtx(ctx), &req)
	if err != nil {
		return blob.PresignedURL{}, err
	}
	if resp == nil {
		return blob.PresignedURL{}, errors.New("node: nil actor response")
	}
	if resp.StaleEpoch || resp.ErrorCode == errCodeStaleEpoch {
		return blob.PresignedURL{}, checkpoint.ErrStaleEpoch
	}
	if resp.ErrorCode != "" {
		return blob.PresignedURL{}, mapErrorCode(resp.ErrorCode, resp.ErrorMessage)
	}
	if !resp.OK {
		return blob.PresignedURL{}, errors.New("node: mint scoped blob url rejected")
	}
	return blob.PresignedURL{
		URL:       resp.URL,
		Method:    resp.Method,
		ExpiresAt: resp.ExpiresAt,
		Headers:   resp.Headers,
	}, nil
}

// ListConversation reads the append-only board conversation after an exclusive TimelineSeq cursor.
func (c *RemoteNodeControlPlane) ListConversation(ctx context.Context, afterSeq uint64) ([]session.ConversationEntry, int, error) {
	if err := checkCtx(ctx); err != nil {
		return nil, 0, err
	}
	resp, err := c.stub.ListConversation(ensureCtx(ctx), &ListConversationReq{AfterSeq: afterSeq})
	if err != nil {
		return nil, 0, err
	}
	if resp == nil {
		return nil, 0, errors.New("node: nil actor response")
	}
	if resp.ErrorCode != "" {
		return nil, 0, mapErrorCode(resp.ErrorCode, resp.ErrorMessage)
	}
	return resp.Entries, resp.PendingUnrepliedHumanCount, nil
}

// PostBoardMessage appends a human board message and surfaces the actor's wake decision. A stale
// epoch is mapped to checkpoint.ErrStaleEpoch so the caller can rebootstrap instead of retrying.
func (c *RemoteNodeControlPlane) PostBoardMessage(ctx context.Context, text string) (runner.BoardPostResult, error) {
	if err := checkCtx(ctx); err != nil {
		return runner.BoardPostResult{}, err
	}
	resp, err := c.stub.PostBoardMessage(ensureCtx(ctx), &PostBoardMessageReq{Epoch: c.epoch, Text: text})
	if err != nil {
		return runner.BoardPostResult{}, err
	}
	if resp == nil {
		return runner.BoardPostResult{}, errors.New("node: nil actor response")
	}
	result := runner.BoardPostResult{
		Seq:          resp.Seq,
		CurrentEpoch: resp.CurrentEpoch,
		Reply:        resp.Reply,
	}
	if resp.StaleEpoch || resp.ErrorCode == errCodeStaleEpoch {
		return result, checkpoint.ErrStaleEpoch
	}
	if resp.ErrorCode != "" {
		return result, mapErrorCode(resp.ErrorCode, resp.ErrorMessage)
	}
	if !resp.OK {
		return result, errors.New("node: post board message rejected")
	}
	return result, nil
}

// BootstrapSessionContext fetches checkpoints, conversation and the drained pending
// interjections in one fenced call, guaranteeing single delivery of human messages.
func (c *RemoteNodeControlPlane) BootstrapSessionContext(ctx context.Context, epoch uint64) (runner.SessionBootstrap, error) {
	if err := checkCtx(ctx); err != nil {
		return runner.SessionBootstrap{}, err
	}
	// The epoch is passed through verbatim: the actor fences the drain, so silently substituting a
	// guessed epoch would let a caller with no epoch drain another epoch's queue.
	resp, err := c.stub.BootstrapSessionContext(ensureCtx(ctx), &BootstrapSessionContextReq{Epoch: epoch})
	if err != nil {
		return runner.SessionBootstrap{}, err
	}
	if resp == nil {
		return runner.SessionBootstrap{}, errors.New("node: nil actor response")
	}
	if resp.StaleEpoch {
		return runner.SessionBootstrap{}, checkpoint.ErrStaleEpoch
	}
	if !resp.OK {
		return runner.SessionBootstrap{}, errors.New("node: bootstrap session context rejected")
	}
	return runner.SessionBootstrap{
		CurrentEpoch:          resp.CurrentEpoch,
		Checkpoints:           cloneCheckpointRecords(resp.Checkpoints),
		Conversation:          resp.Conversation,
		UnrepliedHumanCount:   resp.UnrepliedHumanCount,
		RestoredCheckpointSeq: resp.RestoredCheckpointSeq,
		NextTimelineSeq:       resp.NextTimelineSeq,
		PendingInterjections:  resp.PendingInterjections,
	}, nil
}

func decodeFencedResp(resp *EpochFencedResp) error {
	if resp == nil {
		return errors.New("node: nil actor response")
	}
	if resp.StaleEpoch || resp.ErrorCode == errCodeStaleEpoch {
		return checkpoint.ErrStaleEpoch
	}
	if resp.ErrorCode != "" {
		return mapErrorCode(resp.ErrorCode, resp.ErrorMessage)
	}
	if !resp.OK {
		return errors.New("node: operation rejected")
	}
	return nil
}

func mapErrorCode(code, msg string) error {
	switch code {
	case errCodeStaleEpoch:
		return checkpoint.ErrStaleEpoch
	case errCodeInvalidBaseSHA:
		return fmt.Errorf("%w: %s", ErrInvalidRevision, msg)
	case errCodeProtectedSourceBranch:
		return fmt.Errorf("%w: %s", ErrProtectedSourceRef, msg)
	case errCodeBranchOwnershipConflict:
		return fmt.Errorf("%w: %s", ErrRefOwnershipConflict, msg)
	case errCodeBlobDigestMismatch:
		return fmt.Errorf("%w: %s", blob.ErrDigestMismatch, msg)
	case errCodeBlobInvalidKey:
		return fmt.Errorf("%w: %s", blob.ErrInvalidKey, msg)
	case errCodePresignUnavailable:
		return fmt.Errorf("%w: %s", blob.ErrPresignerUnavailable, msg)
	default:
		if msg != "" {
			return errors.New(msg)
		}
		return errors.New("node: remote error " + code)
	}
}

func checkCtx(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func ensureCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func cloneCheckpointRecords(src []checkpoint.CheckpointRecord) []checkpoint.CheckpointRecord {
	if len(src) == 0 {
		return nil
	}
	out := make([]checkpoint.CheckpointRecord, len(src))
	for i, r := range src {
		out[i] = r.Clone()
	}
	return out
}
