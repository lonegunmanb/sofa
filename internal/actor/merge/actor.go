package merge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	daprclient "github.com/dapr/go-sdk/client"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

// NewNibTaskClient constructs the standard nib/client adapter for MergeActor.
func NewNibTaskClient(baseURL, token string, httpClient *http.Client) MergeTaskClient {
	c := nibclient.New(baseURL, token)
	if httpClient != nil {
		c.HTTPClient = httpClient
	}
	return c
}

// SubmitMergeTask builds the deterministic sofa.merge.v1 TaskSpec and submits it
// through the injected nib/client boundary.
func SubmitMergeTask(
	ctx context.Context,
	client MergeTaskClient,
	actorID, ticketID string,
	candidate CandidateTicket,
	issuedAt time.Time,
) (*task.SubmitTaskResp, error) {
	if client == nil {
		return nil, errors.New("merge: nib task client unavailable")
	}
	spec, err := BuildMergeTaskSpec(actorID, ticketID, candidate, "", 0)
	if err != nil {
		return nil, err
	}
	return SubmitMergeTaskSpec(ctx, client, spec, issuedAt)
}

// SubmitMergeTaskSpec submits one already-rendered deterministic TaskSpec.
func SubmitMergeTaskSpec(
	ctx context.Context,
	client MergeTaskClient,
	spec model.TaskSpec,
	issuedAt time.Time,
) (*task.SubmitTaskResp, error) {
	if client == nil {
		return nil, errors.New("merge: nib task client unavailable")
	}
	if issuedAt.IsZero() {
		issuedAt = time.Now().UTC()
	}
	opts := nibclient.SubmitTaskOptions{
		IssuedAt:       issuedAt,
		SubmitDeadline: issuedAt.Add(task.MaxSubmitLifetime),
	}
	return client.SubmitTask(ctx, spec, opts)
}

// GetMergeTask reads one deterministic merge task snapshot.
func GetMergeTask(
	ctx context.Context,
	client MergeTaskClient,
	taskID string,
	generation uint64,
) (*task.GetTaskResp, error) {
	if client == nil {
		return nil, errors.New("merge: nib task client unavailable")
	}
	return client.GetTask(ctx, taskID, generation)
}

// CancelMergeTask requests cancellation of one deterministic merge task.
func CancelMergeTask(
	ctx context.Context,
	client MergeTaskClient,
	taskID string,
	generation, controlVersion uint64,
	reason string,
) (*task.CancelTaskResp, error) {
	if client == nil {
		return nil, errors.New("merge: nib task client unavailable")
	}
	return client.CancelTask(ctx, task.CancelTaskReq{
		TaskID:         taskID,
		Generation:     generation,
		ControlVersion: controlVersion,
		Reason:         strings.TrimSpace(reason),
	})
}

// AckMergeTaskTerminal acknowledges one adopted terminal receipt.
func AckMergeTaskTerminal(
	ctx context.Context,
	client MergeTaskClient,
	taskID string,
	generation uint64,
	ackedAt time.Time,
) (*task.AckTaskTerminalResp, error) {
	if client == nil {
		return nil, errors.New("merge: nib task client unavailable")
	}
	if ackedAt.IsZero() {
		ackedAt = time.Now().UTC()
	}
	return client.AckTaskTerminal(ctx, task.AckTaskTerminalReq{
		TaskID:     taskID,
		Generation: generation,
		AckedAt:    ackedAt,
	})
}

// IsTaskNotFound reports whether err is a nib 404 response.
func IsTaskNotFound(err error) bool {
	var apiErr *nibclient.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// IsTaskPermanentRejection reports whether err is a non-retryable TaskActor
// validation or identity rejection.
func IsTaskPermanentRejection(err error) bool {
	var apiErr *nibclient.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.StatusCode {
	case http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

// ReadMergeCheckpoint reads and decodes one bounded sofa.merge.v1 checkpoint blob.
func ReadMergeCheckpoint(ctx context.Context, store blob.Store, key string) (*MergeCheckpoint, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, nil
	}
	if store == nil {
		return nil, errors.New("merge: blob store unavailable for merge checkpoint")
	}
	reader, _, err := store.Get(ctx, key, "")
	if err != nil {
		return nil, fmt.Errorf("merge: read checkpoint blob %q: %w", key, err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(reader, MaxMergeCheckpointBytes+1))
	closeErr := reader.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return nil, fmt.Errorf("merge: read checkpoint blob %q: %w", key, err)
	}
	if len(raw) > MaxMergeCheckpointBytes {
		return nil, fmt.Errorf("merge: checkpoint blob %q exceeds %d bytes", key, MaxMergeCheckpointBytes)
	}
	return DecodeMergeCheckpoint(raw)
}

// ClientStub provides a type-safe Dapr Actor client wrapper over MergeActor
// populated via daprclient.Client.ImplActorClientStub.
type ClientStub struct {
	ActorID               string
	EnqueueCandidate      func(context.Context, *EnqueueCandidateReq) (*EnqueueCandidateResp, error)
	ReportCandidateResult func(context.Context, *daemon.MergeOutcomeReport) (*ReportCandidateResultResp, error)
	CancelByRun           func(context.Context, *CancelByRunReq) (*CancelByRunResp, error)
	GetState              func(context.Context, *GetMergeStateReq) (*GetMergeStateResp, error)
	Recover               func(context.Context, *RecoverReq) (*RecoverResp, error)
}

// Type implements actor.Client.
func (c *ClientStub) Type() string { return ActorType }

// ID implements actor.Client.
func (c *ClientStub) ID() string { return c.ActorID }

// NewClientStub constructs a ClientStub for actorID bound to client via ImplActorClientStub.
func NewClientStub(actorID string, client daprclient.Client) *ClientStub {
	stub := &ClientStub{ActorID: actorID}
	if client != nil {
		client.ImplActorClientStub(stub)
	}
	return stub
}

// NewClientStubForTarget resolves the deterministic actor id of a merge target and
// binds a stub to it.
func NewClientStubForTarget(repoURL, effectiveTargetBranch string, client daprclient.Client) (*ClientStub, error) {
	actorID, err := MergeActorID(repoURL, effectiveTargetBranch)
	if err != nil {
		return nil, err
	}
	return NewClientStub(actorID, client), nil
}

// ActorIDForTarget exposes the deterministic actor id of one merge target.
func ActorIDForTarget(repoURL, effectiveTargetBranch string) (string, error) {
	return MergeActorID(repoURL, effectiveTargetBranch)
}

// TargetBranchForNode resolves the managed target branch of a merge node.
func TargetBranchForNode(runID, mergeNodeCanonicalAddr string) (string, error) {
	return EffectiveTargetBranch(runID, mergeNodeCanonicalAddr)
}
