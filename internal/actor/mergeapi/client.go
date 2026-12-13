package mergeapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	daprclient "github.com/dapr/go-sdk/client"

	"github.com/lonegunmanb/sofa/internal/git/substrate"
)

// ActorType is the fixed Dapr Actor type name for target-branch serial merge queues.
const ActorType = "MergeActor"

// ErrInvalidTarget reports an unusable merge target identity (empty repo URL, empty node address
// or an unpushable branch name).
var ErrInvalidTarget = errors.New("merge: invalid merge target")

// EffectiveTargetBranch returns the target branch the merge queue of one merge node owns.
func EffectiveTargetBranch(ns gitx.Namespaces, runID, mergeNodeCanonicalAddr string) (string, error) {
	if strings.TrimSpace(runID) == "" {
		return "", fmt.Errorf("%w: run_id is required", ErrInvalidTarget)
	}
	if strings.TrimSpace(mergeNodeCanonicalAddr) == "" {
		return "", fmt.Errorf("%w: merge_node_addr is required", ErrInvalidTarget)
	}
	return gitx.WorkBranchName(ns, runID, mergeNodeCanonicalAddr), nil
}

// MergeActorID computes the deterministic, URL-safe 64-char lowercase hex Dapr Actor ID for
// (repoURL, effectiveTargetBranch).
func MergeActorID(repoURL, effectiveTargetBranch string) (string, error) {
	if strings.TrimSpace(repoURL) == "" {
		return "", fmt.Errorf("%w: repo_url is required", ErrInvalidTarget)
	}
	normRepo := gitx.NormalizeRepoURL(repoURL)
	if normRepo == "" {
		return "", fmt.Errorf("%w: repo_url normalized to empty", ErrInvalidTarget)
	}
	cleanBranch, err := gitx.NormalizeBranchName(effectiveTargetBranch)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidTarget, err)
	}
	sum := sha256.Sum256([]byte(normRepo + "\x00" + cleanBranch))
	return hex.EncodeToString(sum[:]), nil
}

// Client is the narrow control-plane view of one merge queue actor. It carries only the RPCs a
// generic run orchestrator drives; the queue's own worker-facing surface stays host-side.
type Client struct {
	ActorID          string
	EnqueueCandidate func(context.Context, *EnqueueCandidateReq) (*EnqueueCandidateResp, error)
	CancelByRun      func(context.Context, *CancelByRunReq) (*CancelByRunResp, error)
	GetState         func(context.Context, *GetMergeStateReq) (*GetMergeStateResp, error)
	Recover          func(context.Context, *RecoverReq) (*RecoverResp, error)
}

// Type implements actor.Client.
func (c *Client) Type() string { return ActorType }

// ID implements actor.Client.
func (c *Client) ID() string { return c.ActorID }

// NewClient constructs a Client for actorID bound to client via ImplActorClientStub.
func NewClient(actorID string, client daprclient.Client) *Client {
	c := &Client{ActorID: actorID}
	if client != nil {
		client.ImplActorClientStub(c)
	}
	return c
}

// NewClientForTarget computes MergeActorID(repoURL, effectiveTargetBranch) and returns a bound Client.
func NewClientForTarget(repoURL, effectiveTargetBranch string, client daprclient.Client) (*Client, error) {
	actorID, err := MergeActorID(repoURL, effectiveTargetBranch)
	if err != nil {
		return nil, err
	}
	return NewClient(actorID, client), nil
}
