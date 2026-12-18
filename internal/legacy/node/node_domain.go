package node

import "github.com/lonegunmanb/sofa/internal/actor/run"

type RefKind = run.RefKind

const (
	RefKindWork       = run.RefKindWork
	RefKindCheckpoint = run.RefKindCheckpoint
	RefKindMerge      = run.RefKindMerge
	RefKindCandidate  = run.RefKindCandidate
	RefKindBase       = run.RefKindBase
)

var (
	ErrInvalidRevision      = run.ErrInvalidRevision
	ErrProtectedSourceRef   = run.ErrProtectedSourceRef
	ErrRefOwnershipConflict = run.ErrRefOwnershipConflict
)

const (
	ErrorCodeInvalidRevision       = run.ErrorCodeInvalidRevision
	ErrorCodeProtectedSourceRef    = run.ErrorCodeProtectedSourceRef
	ErrorCodeRefOwnershipConflict  = run.ErrorCodeRefOwnershipConflict
	ErrorCodeRefRegistrationFailed = run.ErrorCodeRefRegistrationFailed
)

type DomainError = run.DomainError

func NewDomainError(code string, err error) *DomainError {
	return run.NewDomainError(code, err)
}

type SourceRef = run.SourceRef
type RefEntry = run.RefEntry
type RefRegistration = run.RefRegistration
type CheckpointRef = run.CheckpointRef
type StartNodeRequest = run.StartNodeRequest
type NodeState = run.NodeState
type PublishPayload = run.PublishPayload
type NodeHooks = run.NodeHooks
type NodeDomain = run.NodeDomain
type NoopNodeHooks = run.NoopNodeHooks
type NoopNodeDomain = run.NoopNodeDomain
