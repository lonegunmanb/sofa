package runner

import (
	"context"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/session"
)

// NodeStateStore abstracts control-plane checkpoint persistence and epoch fencing for one worker
// execution. It is declared here rather than beside nib/checkpoint because a checkpoint record
// carries a diary input, so nib/checkpoint cannot depend on nib/session the other way around.
type NodeStateStore interface {
	// RegisterCheckpointBranch registers an e<epoch> checkpoint branch in the run branch ledger
	// before first push.
	RegisterCheckpointBranch(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) error
	// BeginCheckpoint verifies reqEpoch == currentEpoch, allocates the next Seq, and persists a
	// StatusPending record.
	BeginCheckpoint(ctx context.Context, reqEpoch uint64, branch, initialSHA string, diary session.DiaryInput) (uint64, error)
	// AppendFinalSHA verifies reqEpoch == currentEpoch and records a new commit SHA onto an
	// existing record.
	AppendFinalSHA(ctx context.Context, reqEpoch, seq uint64, finalSHA string) error
	// CompleteCheckpoint verifies reqEpoch == currentEpoch, stores the artifacts snapshot, and
	// marks the record StatusComplete.
	CompleteCheckpoint(ctx context.Context, reqEpoch, seq uint64, finalSHA string, artifactsSnap *blob.ObjectMeta) error
	// ListCheckpoints returns all checkpoint records ordered newest-to-oldest (Seq descending).
	ListCheckpoints(ctx context.Context) ([]nibcheckpoint.CheckpointRecord, error)
}

// NodeControlPlane abstracts epoch-fenced control-plane state for a single worker execution.
type NodeControlPlane interface {
	NodeStateStore
	DrainInterjections(ctx context.Context) ([]session.HumanInterjection, error)
	// DrainInterjectionsForRole drains only the messages addressed to one session role (worker or
	// qc). A `both` message is delivered to each role independently.
	DrainInterjectionsForRole(ctx context.Context, role string) ([]session.HumanInterjection, error)
	HasPendingInterjections(ctx context.Context) (bool, error)
	SaveQCLedgerSnapshot(ctx context.Context, epoch uint64, snapshot []byte) error
	LoadQCLedgerSnapshot(ctx context.Context) ([]byte, error)
	RegisterWorkBranch(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) error
	// BootstrapSessionContext returns checkpoints, board conversation and the drained pending
	// interjections in one atomic, epoch-fenced call.
	BootstrapSessionContext(ctx context.Context, epoch uint64) (SessionBootstrap, error)
	// ListConversation returns conversation entries after the exclusive afterSeq cursor.
	ListConversation(ctx context.Context, afterSeq uint64) ([]session.ConversationEntry, int, error)
	// PostBoardMessage appends a human board message and reports whether it woke the node.
	PostBoardMessage(ctx context.Context, text string) (BoardPostResult, error)
}

// MigrationStartBinder is the optional control-plane surface for the atomic baseline-migration
// binding. It is deliberately not part of NodeControlPlane so older control-plane implementations
// (and their fakes) keep working without a migration binding.
type MigrationStartBinder interface {
	// BindMigrationStart atomically binds the epoch's migration start SHA and registers the epoch
	// checkpoint branch with that base. A repeated bind returns the first writer's SHA.
	BindMigrationStart(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) (string, error)
	// GetMigrationStart returns the migration start bound to epoch, if any.
	GetMigrationStart(ctx context.Context, epoch uint64) (string, bool, error)
}

// SessionBootstrap is the single-shot Turn-1 payload: it can never be assembled from two
// independent reads, because the pending interjections it carries are drained atomically.
type SessionBootstrap struct {
	CurrentEpoch          uint64
	Checkpoints           []nibcheckpoint.CheckpointRecord
	Conversation          []session.ConversationEntry
	UnrepliedHumanCount   int
	RestoredCheckpointSeq uint64
	NextTimelineSeq       uint64
	PendingInterjections  []session.HumanInterjection
	// StaleEpoch reports that the requesting epoch was fenced off by a newer epoch. Nothing was
	// drained in that case: the stale worker must not consume a newer epoch's messages.
	StaleEpoch bool
}

// BoardPostResult reports the persisted agent reply position on the node board.
type BoardPostResult struct {
	Seq          uint64
	CurrentEpoch uint64
	Reply        string
}

// scrubbingNodeControlPlane decorates a node control plane so board messages written by the Agent
// are scrubbed of known credentials before they can reach the Actor's conversation. Every other
// call is delegated untouched, so fencing, counting and draining behave exactly as without the
// wrapper.
type scrubbingNodeControlPlane struct {
	NodeControlPlane
	redactor *redact.Redactor
}

// NewScrubbingNodeControlPlane wraps cp so PostBoardMessage text is scrubbed. A nil redactor or a
// nil control plane is a transparent passthrough.
func NewScrubbingNodeControlPlane(cp NodeControlPlane, r *redact.Redactor) NodeControlPlane {
	if cp == nil || r == nil {
		return cp
	}
	return &scrubbingNodeControlPlane{NodeControlPlane: cp, redactor: r}
}

func (c *scrubbingNodeControlPlane) PostBoardMessage(ctx context.Context, text string) (BoardPostResult, error) {
	return c.NodeControlPlane.PostBoardMessage(ctx, c.redactor.Scrub(text))
}

func (c *scrubbingNodeControlPlane) CompleteCheckpointWithQCRepros(ctx context.Context, reqEpoch, seq uint64, finalSHA string, artifactsSnap, qcReprosSnap *blob.ObjectMeta) error {
	if ext, ok := c.NodeControlPlane.(checkpoint.QCReprosCheckpointStore); ok {
		return ext.CompleteCheckpointWithQCRepros(ctx, reqEpoch, seq, finalSHA, artifactsSnap, qcReprosSnap)
	}
	return c.CompleteCheckpoint(ctx, reqEpoch, seq, finalSHA, artifactsSnap)
}

func (c *scrubbingNodeControlPlane) MarkCheckpointGatekeeperVerified(ctx context.Context, epoch, seq uint64, sha, treeSHA string) error {
	marker, ok := c.NodeControlPlane.(interface {
		MarkCheckpointGatekeeperVerified(context.Context, uint64, uint64, string, string) error
	})
	if !ok {
		return nil
	}
	return marker.MarkCheckpointGatekeeperVerified(ctx, epoch, seq, sha, treeSHA)
}
