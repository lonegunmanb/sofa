package executor

import (
	"context"

	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/session"
)

// NodeControlPlane abstracts epoch-fenced control-plane state for a single worker execution.
type NodeControlPlane interface {
	nibcheckpoint.NodeStateStore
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
