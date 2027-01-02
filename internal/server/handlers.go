package server

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	git "github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/internal/plan"
	sofasession "github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/spec"
	runnerpkg "github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	nibmodel "github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
	"golang.org/x/sync/errgroup"
)

const (
	defaultMaxUploadBytes int64 = 256 << 20
	sensitiveMaskLiteral        = "<sensitive>"
	// tailWindowInitialCapacity caps the pre-read allocation of a newest-lines window, so an
	// arbitrarily large `tail_lines` cannot allocate (or overflow) before records are read.
	tailWindowInitialCapacity = 64
)

// Backend defines the Control Plane Actor boundary used by HTTP handlers.
type Backend interface {
	ListRuns(ctx context.Context, req *run.ListRunsReq) (*run.ListRunsResp, error)
	StartRun(ctx context.Context, req *run.StartRunReq) (*run.StartRunResp, error)
	GetRunState(ctx context.Context, runID string) (*run.GetRunStateResp, error)
	PauseRun(ctx context.Context, runID string, req *run.PauseRunReq) (*run.PauseRunResp, error)
	ResumeRun(ctx context.Context, runID string) (*run.ResumeRunResp, error)
	GetSystemPauseStatus(ctx context.Context) (*run.SystemPauseResp, error)
	SystemPause(ctx context.Context, req *run.SystemPauseReq) (*run.SystemPauseResp, error)
	SystemEmergencyStop(ctx context.Context, req *run.SystemEmergencyStopReq) (*run.SystemPauseResp, error)
	SystemResume(ctx context.Context, req *run.SystemResumeReq) (*run.SystemPauseResp, error)
	DeleteRun(ctx context.Context, runID string, noWait bool) (*run.DeleteRunResp, error)
	RerunNode(ctx context.Context, runID string, req *run.RerunNodeReq) (*run.RerunNodeResp, error)
	ResumeFailedNode(ctx context.Context, runID string, req *run.ResumeFailedNodeReq) (*run.ResumeFailedNodeResp, error)
	ForceSucceedNode(ctx context.Context, runID string, req *run.ForceSucceedNodeReq) (*run.ForceSucceedNodeResp, error)
	ListDecisions(ctx context.Context, runID string, req *run.ListDecisionsReq) (*run.ListDecisionsResp, error)
	ListNodeTrapDecisions(ctx context.Context, runID, nodeAddr string) (*run.ListDecisionsResp, error)
	GetNodeState(ctx context.Context, runID, nodeAddr string) (*run.GetNodeStateResp, error)
	EnqueueInterjection(ctx context.Context, runID, nodeAddr string, req *run.EnqueueInterjectionReq) (*run.EnqueueInterjectionResp, error)
	SubmitDecision(ctx context.Context, runID, nodeAddr string, req *run.SubmitDecisionReq) (*run.SubmitDecisionResp, error)
	SubmitTrapDecision(ctx context.Context, runID string, req *run.SubmitTrapDecisionReq) (*run.SubmitTrapDecisionResp, error)
	PreflightCheck(ctx context.Context, req *config.PreflightCheckReq) (*config.PreflightCheckResp, error)
	UpsertConfig(ctx context.Context, req *config.UpsertEntriesReq) (*config.UpsertEntriesResp, error)
	DeleteConfig(ctx context.Context, req *config.DeleteEntryReq) (*config.DeleteEntryResp, error)
	ListConfig(ctx context.Context, req *config.ListMetadataReq) (*config.ListMetadataResp, error)
	DeleteRunScope(ctx context.Context, runID string) (*config.DeleteRunScopeResp, error)
	ListVars(ctx context.Context, req *config.ListVarsReq) (*config.ListVarsResp, error)
	UpsertVars(ctx context.Context, req *config.UpsertVarsReq) (*config.UpsertVarsResp, error)
	DeleteVar(ctx context.Context, req *config.DeleteVarReq) (*config.DeleteVarResp, error)
	ResolveVarsForPlan(ctx context.Context, req *config.ResolveVarsForPlanReq) (*config.ResolveVarsForPlanResp, error)
	// SidecarAsk/SidecarGet/SidecarReset are the read-only sidecar boundary: they target the worker
	// daemon that leases the node, so workerAppID always comes from the NodeActor lease.
	SidecarAsk(ctx context.Context, workerAppID string, req runnerpkg.SidecarAskRequest) (runnerpkg.SidecarAskResponse, error)
	SidecarGet(ctx context.Context, workerAppID string, req runnerpkg.SidecarGetRequest) (runnerpkg.SidecarGetResponse, error)
	SidecarReset(ctx context.Context, workerAppID string, req runnerpkg.SidecarResetRequest) (runnerpkg.SidecarResetResponse, error)
}

// SchedulingAdmissionBackend is the optional OperatorActor admission extension. A backend that
// implements it lets decision-triggered task resumption serialize with the durable global pause
// lock instead of racing a Pause All from outside the Actor turn.
type SchedulingAdmissionBackend interface {
	BeginSchedulingAdmission(ctx context.Context, req *run.BeginSchedulingAdmissionReq) (*run.BeginSchedulingAdmissionResp, error)
	EndSchedulingAdmission(ctx context.Context, req *run.EndSchedulingAdmissionReq) (*run.EndSchedulingAdmissionResp, error)
}

// ResumeRunRequestBackend is the optional extension that forwards a full ResumeRunReq (including
// an optimistic expected_revision) without changing the frozen Backend interface.
type ResumeRunRequestBackend interface {
	ResumeRunWithReq(ctx context.Context, runID string, req *run.ResumeRunReq) (*run.ResumeRunResp, error)
}

// ControlPreconditionBackend is the optional RunActor extension that validates optimistic
// preconditions atomically inside the authoritative actor without widening the frozen Backend.
type ControlPreconditionBackend interface {
	CheckControlPreconditions(ctx context.Context, runID string, req *run.ControlPreconditionReq) (*run.ControlPreconditionResp, error)
}

var errControlPreconditionUnsupported = errors.New("server: backend does not support control preconditions")

// DivergeAdmissionBackend is the optional RunActor extension for the authoritative diverge
// admission fence. Begin validates source preconditions and reserves a token; the diverged
// child's StartRun atomically commits the fence before the child becomes durable; Release drops
// the reservation on every success, rejection, timeout, and ambiguous outcome.
type DivergeAdmissionBackend interface {
	BeginDivergeAdmission(ctx context.Context, runID string, req *run.DivergeAdmissionReq) (*run.DivergeAdmissionResp, error)
	CommitDivergeAdmission(ctx context.Context, runID string, req *run.DivergeAdmissionReq) (*run.DivergeAdmissionResp, error)
	ReleaseDivergeAdmission(ctx context.Context, runID string, req *run.DivergeAdmissionReq) (*run.DivergeAdmissionResp, error)
}

var errDivergeAdmissionUnsupported = errors.New("server: backend does not support diverge admission fences")

// DivergeOperationBackend is the optional OperatorActor extension that durably records
// idempotent diverge operation identities. The production Dapr backend delegates to the singleton
// OperatorActor("global"), so reservations survive server restarts and serialize across replicas.
type DivergeOperationBackend interface {
	ReserveDivergeOperation(ctx context.Context, req *run.ReserveDivergeOperationReq) (*run.ReserveDivergeOperationResp, error)
	CompleteDivergeOperation(ctx context.Context, req *run.CompleteDivergeOperationReq) (*run.CompleteDivergeOperationResp, error)
	FailDivergeOperation(ctx context.Context, req *run.FailDivergeOperationReq) (*run.FailDivergeOperationResp, error)
	GetDivergeOperation(ctx context.Context, req *run.GetDivergeOperationReq) (*run.GetDivergeOperationResp, error)
}

var errDivergeOperationUnsupported = errors.New("server: backend does not support durable diverge operations")

// WritablePathGrantBackend is the optional RunActor extension that persists dynamic temporary
// writable_paths grants for a node (Issue #167).
type WritablePathGrantBackend interface {
	GrantNodeWritablePaths(ctx context.Context, runID string, req *run.GrantNodeWritablePathsReq) (*run.GrantNodeWritablePathsResp, error)
}

type daprBackend struct {
	clientProvider func() daprclient.Client
}

// NewDaprBackend constructs a Backend wired to Dapr Control Plane Actors via clientProvider.
func NewDaprBackend(clientProvider func() daprclient.Client) Backend {
	return &daprBackend{clientProvider: clientProvider}
}

func (b *daprBackend) client() (daprclient.Client, error) {
	if b.clientProvider == nil {
		return nil, errors.New("server: dapr client provider is nil")
	}
	c := b.clientProvider()
	if c == nil {
		return nil, errors.New("server: dapr client unavailable")
	}
	return c, nil
}

func (b *daprBackend) ListRuns(ctx context.Context, req *run.ListRunsReq) (*run.ListRunsResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &run.ListRunsReq{}
	}
	return run.NewOperatorClientStub(c).ListRuns(ctx, req)
}

func (b *daprBackend) StartRun(ctx context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	rc, err := run.NewDaprRunClient(req.RunID, c)
	if err != nil {
		return nil, err
	}
	return rc.StartRun(ctx, req)
}

func (b *daprBackend) GetRunState(ctx context.Context, runID string) (*run.GetRunStateResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	rc, err := run.NewDaprRunClient(runID, c)
	if err != nil {
		return nil, err
	}
	return rc.GetRunState(ctx, &run.GetRunStateReq{})
}

func (b *daprBackend) PauseRun(ctx context.Context, runID string, req *run.PauseRunReq) (*run.PauseRunResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	rc, err := run.NewDaprRunClient(runID, c)
	if err != nil {
		return nil, err
	}
	return rc.PauseRun(ctx, req)
}

func (b *daprBackend) ResumeRun(ctx context.Context, runID string) (*run.ResumeRunResp, error) {
	return b.ResumeRunWithReq(ctx, runID, &run.ResumeRunReq{})
}

func (b *daprBackend) ResumeRunWithReq(ctx context.Context, runID string, req *run.ResumeRunReq) (*run.ResumeRunResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	rc, err := run.NewDaprRunClient(runID, c)
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &run.ResumeRunReq{}
	}
	return rc.ResumeRun(ctx, req)
}

func (b *daprBackend) CheckControlPreconditions(ctx context.Context, runID string, req *run.ControlPreconditionReq) (*run.ControlPreconditionResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	rc, err := run.NewDaprRunClient(runID, c)
	if err != nil {
		return nil, err
	}
	checker, ok := rc.(run.ControlPreconditionClient)
	if !ok {
		return nil, errControlPreconditionUnsupported
	}
	return checker.CheckControlPreconditions(ctx, req)
}

func (b *daprBackend) divergeAdmissionClient(runID string) (run.DivergeAdmissionClient, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	rc, err := run.NewDaprRunClient(runID, c)
	if err != nil {
		return nil, err
	}
	client, ok := rc.(run.DivergeAdmissionClient)
	if !ok {
		return nil, errDivergeAdmissionUnsupported
	}
	return client, nil
}

func (b *daprBackend) BeginDivergeAdmission(ctx context.Context, runID string, req *run.DivergeAdmissionReq) (*run.DivergeAdmissionResp, error) {
	client, err := b.divergeAdmissionClient(runID)
	if err != nil {
		return nil, err
	}
	return client.BeginDivergeAdmission(ctx, req)
}

func (b *daprBackend) CommitDivergeAdmission(ctx context.Context, runID string, req *run.DivergeAdmissionReq) (*run.DivergeAdmissionResp, error) {
	client, err := b.divergeAdmissionClient(runID)
	if err != nil {
		return nil, err
	}
	return client.CommitDivergeAdmission(ctx, req)
}

func (b *daprBackend) ReleaseDivergeAdmission(ctx context.Context, runID string, req *run.DivergeAdmissionReq) (*run.DivergeAdmissionResp, error) {
	client, err := b.divergeAdmissionClient(runID)
	if err != nil {
		return nil, err
	}
	return client.ReleaseDivergeAdmission(ctx, req)
}

func (b *daprBackend) ReserveDivergeOperation(ctx context.Context, req *run.ReserveDivergeOperationReq) (*run.ReserveDivergeOperationResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &run.ReserveDivergeOperationReq{}
	}
	return run.NewOperatorClientStub(c).ReserveDivergeOperation(ctx, req)
}

func (b *daprBackend) CompleteDivergeOperation(ctx context.Context, req *run.CompleteDivergeOperationReq) (*run.CompleteDivergeOperationResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &run.CompleteDivergeOperationReq{}
	}
	return run.NewOperatorClientStub(c).CompleteDivergeOperation(ctx, req)
}

func (b *daprBackend) FailDivergeOperation(ctx context.Context, req *run.FailDivergeOperationReq) (*run.FailDivergeOperationResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &run.FailDivergeOperationReq{}
	}
	return run.NewOperatorClientStub(c).FailDivergeOperation(ctx, req)
}

func (b *daprBackend) GetDivergeOperation(ctx context.Context, req *run.GetDivergeOperationReq) (*run.GetDivergeOperationResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &run.GetDivergeOperationReq{}
	}
	return run.NewOperatorClientStub(c).GetDivergeOperation(ctx, req)
}

func (b *daprBackend) GetSystemPauseStatus(ctx context.Context) (*run.SystemPauseResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	return run.NewOperatorClientStub(c).GetSystemPause(ctx, &run.GetSystemPauseReq{})
}

func (b *daprBackend) BeginSchedulingAdmission(ctx context.Context, req *run.BeginSchedulingAdmissionReq) (*run.BeginSchedulingAdmissionResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &run.BeginSchedulingAdmissionReq{}
	}
	return run.NewOperatorClientStub(c).BeginSchedulingAdmission(ctx, req)
}

func (b *daprBackend) EndSchedulingAdmission(ctx context.Context, req *run.EndSchedulingAdmissionReq) (*run.EndSchedulingAdmissionResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &run.EndSchedulingAdmissionReq{}
	}
	return run.NewOperatorClientStub(c).EndSchedulingAdmission(ctx, req)
}

func (b *daprBackend) SystemPause(ctx context.Context, req *run.SystemPauseReq) (*run.SystemPauseResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &run.SystemPauseReq{}
	}
	return run.NewOperatorClientStub(c).SystemPause(ctx, req)
}

func (b *daprBackend) SystemResume(ctx context.Context, req *run.SystemResumeReq) (*run.SystemPauseResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &run.SystemResumeReq{}
	}
	return run.NewOperatorClientStub(c).SystemResume(ctx, req)
}

func (b *daprBackend) DeleteRun(ctx context.Context, runID string, noWait bool) (*run.DeleteRunResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	rc, err := run.NewDaprRunClient(runID, c)
	if err != nil {
		return nil, err
	}
	return rc.DeleteRun(ctx, &run.DeleteRunReq{NoWait: noWait})
}

func (b *daprBackend) RerunNode(ctx context.Context, runID string, req *run.RerunNodeReq) (*run.RerunNodeResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	rc, err := run.NewDaprRunClient(runID, c)
	if err != nil {
		return nil, err
	}
	return rc.RerunNode(ctx, req)
}

func (b *daprBackend) ResumeFailedNode(ctx context.Context, runID string, req *run.ResumeFailedNodeReq) (*run.ResumeFailedNodeResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	rc, err := run.NewDaprRunClient(runID, c)
	if err != nil {
		return nil, err
	}
	return rc.ResumeFailedNode(ctx, req)
}

func (b *daprBackend) ForceSucceedNode(ctx context.Context, runID string, req *run.ForceSucceedNodeReq) (*run.ForceSucceedNodeResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	rc, err := run.NewDaprRunClient(runID, c)
	if err != nil {
		return nil, err
	}
	return rc.ForceSucceedNode(ctx, req)
}

func (b *daprBackend) GrantNodeWritablePaths(ctx context.Context, runID string, req *run.GrantNodeWritablePathsReq) (*run.GrantNodeWritablePathsResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &run.GrantNodeWritablePathsReq{}
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	resp, err := c.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: run.RunActorType,
		ActorID:   runID,
		Method:    "GrantNodeWritablePathsRPC",
		Data:      data,
	})
	if err != nil {
		return nil, err
	}
	var envelope run.GrantNodeWritablePathsRPCResp
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &envelope); err != nil {
			return nil, fmt.Errorf("decode run GrantNodeWritablePaths response: %w", err)
		}
	}
	if envelope.ErrorCode != "" {
		return nil, &run.GrantNodeWritablePathsRPCError{
			Code:    envelope.ErrorCode,
			Message: envelope.ErrorMessage,
		}
	}
	if envelope.Resp != nil {
		return envelope.Resp, nil
	}
	var legacy run.GrantNodeWritablePathsResp
	if len(resp.Data) > 0 && (strings.Contains(string(resp.Data), "initial_writable_paths") ||
		strings.Contains(string(resp.Data), "granted_writable_paths") ||
		strings.Contains(string(resp.Data), "effective_writable_paths")) {
		if err := json.Unmarshal(resp.Data, &legacy); err != nil {
			return nil, fmt.Errorf("decode run GrantNodeWritablePaths response: %w", err)
		}
		return &legacy, nil
	}
	return &run.GrantNodeWritablePathsResp{}, nil
}

func (b *daprBackend) ListDecisions(ctx context.Context, runID string, req *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	rc, err := run.NewDaprRunClient(runID, c)
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &run.ListDecisionsReq{}
	}
	return rc.ListDecisions(ctx, req)
}

// ListNodeTrapDecisions reads the RunActor-owned trap cards parked for one host. Merge hosts and
// closed-PR workers keep their gates on the RunActor rather than a NodeActor, and the scoped
// request skips the run-wide worker fan-out.
func (b *daprBackend) ListNodeTrapDecisions(ctx context.Context, runID, nodeAddr string) (*run.ListDecisionsResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	rc, err := run.NewDaprRunClient(runID, c)
	if err != nil {
		return nil, err
	}
	return rc.ListDecisions(ctx, &run.ListDecisionsReq{NodeAddr: nodeAddr})
}

func (b *daprBackend) GetNodeState(ctx context.Context, runID, nodeAddr string) (*run.GetNodeStateResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	stub, err := run.NewClientStubForNode(runID, nodeAddr, c)
	if err != nil {
		return nil, err
	}
	return stub.GetState(ctx, &run.GetNodeStateReq{})
}

func (b *daprBackend) EnqueueInterjection(ctx context.Context, runID, nodeAddr string, req *run.EnqueueInterjectionReq) (*run.EnqueueInterjectionResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	stub, err := run.NewClientStubForNode(runID, nodeAddr, c)
	if err != nil {
		return nil, err
	}
	resp, err := stub.EnqueueInterjection(ctx, req)
	if err != nil {
		return resp, translateNodeError(err)
	}
	return resp, nil
}

func (b *daprBackend) SidecarAsk(ctx context.Context, workerAppID string, req runnerpkg.SidecarAskRequest) (runnerpkg.SidecarAskResponse, error) {
	c, err := b.client()
	if err != nil {
		return runnerpkg.SidecarAskResponse{}, err
	}
	return runnerpkg.InvokeSidecarAsk(ctx, c, workerAppID, req)
}

func (b *daprBackend) SidecarGet(ctx context.Context, workerAppID string, req runnerpkg.SidecarGetRequest) (runnerpkg.SidecarGetResponse, error) {
	c, err := b.client()
	if err != nil {
		return runnerpkg.SidecarGetResponse{}, err
	}
	return runnerpkg.InvokeSidecarGet(ctx, c, workerAppID, req)
}

func (b *daprBackend) SidecarReset(ctx context.Context, workerAppID string, req runnerpkg.SidecarResetRequest) (runnerpkg.SidecarResetResponse, error) {
	c, err := b.client()
	if err != nil {
		return runnerpkg.SidecarResetResponse{}, err
	}
	return runnerpkg.InvokeSidecarReset(ctx, c, workerAppID, req)
}

func (b *daprBackend) SubmitDecision(ctx context.Context, runID, nodeAddr string, req *run.SubmitDecisionReq) (*run.SubmitDecisionResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	stub, err := run.NewClientStubForNode(runID, nodeAddr, c)
	if err != nil {
		return nil, err
	}
	resp, err := stub.SubmitDecision(ctx, req)
	if err != nil {
		return resp, translateNodeError(err)
	}
	return resp, nil
}

func (b *daprBackend) SubmitTrapDecision(ctx context.Context, runID string, req *run.SubmitTrapDecisionReq) (*run.SubmitTrapDecisionResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	rc, err := run.NewDaprRunClient(runID, c)
	if err != nil {
		return nil, err
	}
	return rc.SubmitTrapDecision(ctx, req)
}

func (b *daprBackend) PreflightCheck(ctx context.Context, req *config.PreflightCheckReq) (*config.PreflightCheckResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	resp, err := config.NewClientStub(c).PreflightCheck(ctx, req)
	if err != nil {
		return resp, translateConfigError(err)
	}
	return resp, nil
}

func (b *daprBackend) UpsertConfig(ctx context.Context, req *config.UpsertEntriesReq) (*config.UpsertEntriesResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	resp, err := config.NewClientStub(c).UpsertEntries(ctx, req)
	if err != nil {
		return resp, translateConfigError(err)
	}
	return resp, nil
}

func (b *daprBackend) DeleteConfig(ctx context.Context, req *config.DeleteEntryReq) (*config.DeleteEntryResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	resp, err := config.NewClientStub(c).DeleteEntry(ctx, req)
	if err != nil {
		return resp, translateConfigError(err)
	}
	return resp, nil
}

func (b *daprBackend) ListConfig(ctx context.Context, req *config.ListMetadataReq) (*config.ListMetadataResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	resp, err := config.NewClientStub(c).ListMetadata(ctx, req)
	if err != nil {
		return resp, translateConfigError(err)
	}
	return resp, nil
}

func (b *daprBackend) DeleteRunScope(ctx context.Context, runID string) (*config.DeleteRunScopeResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	resp, err := config.NewClientStub(c).DeleteRunScope(ctx, &config.DeleteRunScopeReq{RunID: runID})
	if err != nil {
		return resp, translateConfigError(err)
	}
	return resp, nil
}

func translateConfigError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	switch {
	case errors.Is(err, config.ErrKindConflict) || strings.Contains(msg, config.ErrKindConflict.Error()):
		return fmt.Errorf("%w: %s", config.ErrKindConflict, msg)
	case errors.Is(err, config.ErrInvalidKeyName) || strings.Contains(msg, config.ErrInvalidKeyName.Error()):
		return fmt.Errorf("%w: %s", config.ErrInvalidKeyName, msg)
	case errors.Is(err, config.ErrInvalidScope) || strings.Contains(msg, config.ErrInvalidScope.Error()):
		return fmt.Errorf("%w: %s", config.ErrInvalidScope, msg)
	case errors.Is(err, config.ErrInvalidVarValue) || strings.Contains(msg, config.ErrInvalidVarValue.Error()):
		return fmt.Errorf("%w: %s", config.ErrInvalidVarValue, msg)
	default:
		return err
	}
}

// translateNodeError restores the sentinel identity that the actor transport drops. A Dapr gRPC
// call only preserves the error message, so errors.Is alone cannot classify a remote refusal.
func translateNodeError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, sentinel := range []error{run.ErrInvalidDecision, run.ErrInvalidState, run.ErrInvalidInput} {
		if errors.Is(err, sentinel) {
			return err
		}
		if !strings.Contains(msg, sentinel.Error()) {
			continue
		}
		// The remote message already carries the sentinel text; re-prefixing it would duplicate
		// the reason in the REST error body.
		detail := strings.TrimSpace(strings.TrimPrefix(msg, sentinel.Error()+": "))
		if detail == "" {
			detail = msg
		}
		return fmt.Errorf("%w: %s", sentinel, detail)
	}
	return err
}

// RunOutputView is the REST JSON representation of one Run output value.
type RunOutputView struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Sensitive   bool   `json:"sensitive"`
	Unknown     bool   `json:"unknown,omitempty"`
	Value       any    `json:"value,omitempty"`
}

// RunDetailResponse is the REST JSON representation of GET /api/v1/runs/{run_id}.
type RunDetailResponse struct {
	RunID        string                   `json:"run_id"`
	Namespace    string                   `json:"namespace"`
	Status       run.RunStatus            `json:"status"`
	ManualPaused bool                     `json:"manual_paused"`
	PlanBlobKey  string                   `json:"plan_blob_key,omitempty"`
	PlanSHA256   string                   `json:"plan_sha256,omitempty"`
	ErrorMessage string                   `json:"error_message,omitempty"`
	Nodes        []run.NodeRunSummary     `json:"nodes,omitempty"`     //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Outputs      map[string]RunOutputView `json:"outputs,omitempty"`   //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Sources      []run.SourceRuntimeState `json:"sources,omitempty"`   //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Preserves    []git.PreserveRef        `json:"preserves,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Ledger       git.LedgerSnapshot       `json:"ledger,omitempty"`
	CreatedAt    time.Time                `json:"created_at"`
	UpdatedAt    time.Time                `json:"updated_at"`
}

// AfterStepView is the REST projection of one host `after` chain step.
type AfterStepView struct {
	Index         int            `json:"index"`
	Address       string         `json:"address,omitempty"`
	Kind          string         `json:"kind,omitempty"`
	Status        run.NodeStatus `json:"status"`
	Output        any            `json:"output,omitempty"`
	OutputMasked  bool           `json:"output_masked,omitempty"`
	UpdatedURL    string         `json:"updated_url,omitempty"`
	UpdatedBranch string         `json:"updated_branch,omitempty"`
	UpdatedSHA    string         `json:"updated_sha,omitempty"`
	ErrorMessage  string         `json:"error_message,omitempty"`
}

// clonePreserveNil defensively copies a string slice while keeping nil distinct from an
// explicitly empty slice (Issue #167 tri-state writable_paths projection).
func clonePreserveNil(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// NodeDetailResponse is the REST JSON representation of GET /api/v1/runs/{run_id}/nodes/{node_id}.
type NodeDetailResponse struct {
	RunID        string              `json:"run_id"`
	NodeAddr     string              `json:"node_addr"`
	Summary      *run.NodeRunSummary `json:"summary,omitempty"`
	CurrentEpoch uint64              `json:"current_epoch"`
	Status       run.NodeStatus      `json:"status"`
	ManualPaused bool                `json:"manual_paused"`
	// InitialWritablePaths/GrantedWritablePaths/EffectiveWritablePaths expose the node's
	// tri-state static writable_paths scope, accumulated grants and computed effective set
	// (Issue #167). Nil means unrestricted; an explicitly empty allowlist encodes as [].
	InitialWritablePaths   []string           `json:"initial_writable_paths"`
	GrantedWritablePaths   []string           `json:"granted_writable_paths"`
	EffectiveWritablePaths []string           `json:"effective_writable_paths"`
	WorkerProcessID        string             `json:"worker_process_id,omitempty"`
	WorkerAppID            string             `json:"worker_app_id,omitempty"`
	LastError              string             `json:"last_error,omitempty"`
	WorkerSession          *NodeSessionDetail `json:"worker_session,omitempty"`
	QCSession              *NodeSessionDetail `json:"qc_session,omitempty"`
	// WorkerConfig is the sanitized effective configuration projection (slice 113). Dispatched
	// nodes project the actor's DispatchSpec; PENDING nodes fall back to the compiled plan.
	WorkerConfig              *run.WorkerConfigSummary          `json:"worker_config,omitempty"`
	ActivePhase               SessionPhase                      `json:"active_phase,omitempty"`
	ResumeEligible            bool                              `json:"resume_eligible"`
	ForceSucceedEligible      bool                              `json:"force_succeed_eligible"`
	ForceSucceedCheckpointSHA string                            `json:"force_succeed_checkpoint_sha,omitempty"`
	GatekeeperVerified        *bool                             `json:"gatekeeper_verified,omitempty"`
	Checkpoints               []checkpoint.CheckpointRecord     `json:"checkpoints,omitempty"`           //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	PendingInterjections      []session.HumanInterjection       `json:"pending_interjections,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	InterjectionLog           []run.InterjectionRecord          `json:"interjection_log,omitempty"`      //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	DecisionCards             []run.DecisionCard                `json:"decision_cards,omitempty"`        //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Artifacts                 []artifact.PublishedArtifact      `json:"artifacts,omitempty"`             //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Outcome                   *runnerpkg.NodeOutcome            `json:"outcome,omitempty"`
	AfterSteps                []AfterStepView                   `json:"after_steps,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	QCVerdicts                []runnerpkg.QCRoundVerdictSummary `json:"qc_verdicts,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// Conversation is the cross-epoch board conversation projection (060d).
	Conversation               []session.ConversationEntry `json:"conversation,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	PendingUnrepliedHumanCount int                         `json:"pending_unreplied_human_count"`
}

// BoardConversationResponse is the REST projection of GET /api/v1/runs/{run_id}/nodes/{node_id}/messages.
type BoardConversationResponse struct {
	Conversation               []session.ConversationEntry `json:"conversation"`
	PendingUnrepliedHumanCount int                         `json:"pending_unreplied_human_count"`
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

// hostSandboxRejection is the single frozen admission message for a host sandbox the control
// plane was not explicitly configured to accept.
const hostSandboxRejection = `sandbox runtime "host" requires "sofa server --dev" or "--allow-host-sandbox"`

// hostSandboxAllowed reports whether this control plane accepts `runtime = "host"` sandboxes.
// `--dev` implies it (single-node deployments stay 100% backward compatible); a distributed
// server must opt in explicitly, which is the control-plane half of the dual safety gate.
func (s *Server) hostSandboxAllowed() bool {
	return s.cfg.DevMode || s.cfg.AllowHostSandbox
}

// planHasHostSandbox reports whether the plan, or any nested module plan, declares a host sandbox.
func planHasHostSandbox(planned *plan.Plan) bool {
	if planned == nil {
		return false
	}
	for _, node := range planned.Nodes() {
		if node.Kind == "sandbox" && spec.SandboxRuntimeIsHost(node.Config) {
			return true
		}
		if node.Module != nil && planHasHostSandbox(node.Module.Plan) {
			return true
		}
	}
	return false
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": s.cfg.Build.Version})
}

func (s *Server) handleVersion(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.buildInfo())
}

func (s *Server) handleCreateRun(w http.ResponseWriter, r *http.Request) {
	if _, ok := parseRequestQuery(w, r); !ok {
		return
	}
	if s.cfg.Backend == nil || s.cfg.BlobStore == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "server backend or blob store unavailable")
		return
	}

	tmpDir, err := os.MkdirTemp("", "sofa-upload-*")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	planPath := filepath.Join(tmpDir, "plan.sofaplan")
	namespace, runID, envs, secrets, ok := parseCreateRunUpload(w, r, planPath, s.cfg.MaxUploadBytes)
	if !ok {
		return
	}

	namespace = config.NormalizeNamespace(namespace)
	if runID == "" {
		runID = "run-" + uuid.NewString()
	}
	if err := blob.ValidateKey(fmt.Sprintf("runs/%s/plan/plan.sofaplan", runID)); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid run_id %q: %v", runID, err))
		return
	}

	runOverrides, entries, runOverrideErr := buildRunOverrideEntries(envs, secrets)
	if runOverrideErr != nil {
		writeJSON(w, runOverrideErr.Status, runOverrideErr.Payload)
		return
	}

	payload, status, startErr := s.startRunFromPlan(r.Context(), planStartRequest{
		PlanPath:     planPath,
		ExtractDir:   filepath.Join(tmpDir, "extract"),
		Namespace:    namespace,
		RunID:        runID,
		RunOverrides: runOverrides,
		Entries:      entries,
	})
	if startErr != nil {
		writeJSON(w, startErr.Status, startErr.Payload)
		return
	}
	writeJSON(w, status, payload)
}

// parseCreateRunUpload reads either a multipart form or a raw body upload into planPath. It writes
// the HTTP error itself and reports false when the caller must stop.
func parseCreateRunUpload(
	w http.ResponseWriter,
	r *http.Request,
	planPath string,
	maxUploadBytes int64,
) (namespace, runID string, envs, secrets map[string]string, ok bool) {
	envs = make(map[string]string)
	secrets = make(map[string]string)
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if !strings.HasPrefix(ct, "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
		namespace = strings.TrimSpace(requestQuery(r).Get("namespace"))
		runID = strings.TrimSpace(requestQuery(r).Get("run_id"))
		if err := copyBoundedToFile(r.Body, planPath, maxUploadBytes); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return "", "", nil, nil, false
		}
		return namespace, runID, envs, secrets, true
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(32 << 20); err != nil { //nolint:gosec // G120: request body is bounded by http.MaxBytesReader above
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid multipart payload: %v", err))
		return "", "", nil, nil, false
	}
	namespace = strings.TrimSpace(r.FormValue("namespace"))
	runID = strings.TrimSpace(r.FormValue("run_id"))
	if rawEnvs := strings.TrimSpace(r.FormValue("envs")); rawEnvs != "" {
		if err := json.Unmarshal([]byte(rawEnvs), &envs); err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid envs JSON: %v", err))
			return "", "", nil, nil, false
		}
	}
	if rawSecrets := strings.TrimSpace(r.FormValue("secrets")); rawSecrets != "" {
		if err := json.Unmarshal([]byte(rawSecrets), &secrets); err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid secrets JSON: %v", err))
			return "", "", nil, nil, false
		}
	}
	file, _, err := r.FormFile("plan")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("missing plan file field: %v", err))
		return "", "", nil, nil, false
	}
	defer func() { _ = file.Close() }()
	if err := copyBoundedToFile(file, planPath, maxUploadBytes); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return "", "", nil, nil, false
	}
	return namespace, runID, envs, secrets, true
}

func buildRunOverrideEntries(envs, secrets map[string]string) (map[string]string, []config.EntryInput, *planStartError) {
	runOverrides := make(map[string]string, len(envs)+len(secrets))
	entries := make([]config.EntryInput, 0, len(envs)+len(secrets))
	for k, v := range envs {
		if err := config.ValidateKeyName(k); err != nil {
			return nil, nil, &planStartError{
				Status:  http.StatusBadRequest,
				Payload: restErrorPayload(err.Error(), restErrorOptions{Code: run.ErrCodeInvalidInput, Retryable: boolPtr(false)}),
			}
		}
		if _, dup := secrets[k]; dup {
			return nil, nil, &planStartError{
				Status: http.StatusConflict,
				Payload: restErrorPayload(
					fmt.Sprintf("key %q cannot be specified in both envs and secrets", k),
					restErrorOptions{Code: run.ErrCodeConfigConflict, Retryable: boolPtr(false)},
				),
			}
		}
		runOverrides[k] = v
		entries = append(entries, config.EntryInput{Name: k, Value: v, IsSecret: false})
	}
	for k, v := range secrets {
		if err := config.ValidateKeyName(k); err != nil {
			return nil, nil, &planStartError{
				Status:  http.StatusBadRequest,
				Payload: restErrorPayload(err.Error(), restErrorOptions{Code: run.ErrCodeInvalidInput, Retryable: boolPtr(false)}),
			}
		}
		runOverrides[k] = v
		entries = append(entries, config.EntryInput{Name: k, Value: v, IsSecret: true})
	}
	return runOverrides, entries, nil
}

// planStartRequest is the shared `.sofaplan -> Run` tail of every upload entry point: the
// operator-facing POST /api/v1/runs and the ticket-only agent upload route.
type planStartRequest struct {
	PlanPath        string
	ExtractDir      string
	Namespace       string
	RunID           string
	RunOverrides    map[string]string
	Entries         []config.EntryInput
	CreatedBy       session.CallerSource
	MCPLineageDepth uint32
	SingleUse       bool
}

// planStartError carries the exact HTTP status and body an upload failure must surface, so both
// upload entry points share one response contract instead of duplicating the error policy.
type planStartError struct {
	Status  int
	Payload any
}

// apiError is a transport-neutral HTTP-shaped failure produced by a shared orchestration entry. The
// REST handler writes Status/Payload verbatim, while the MCP port inspects Cause to decide whether the
// failure must surface as JSON-RPC `-32024` or `-32025` instead of a business-text tool error.
type apiError struct {
	Status  int
	Payload any
	Cause   error
}

func errorPayload(msg string) map[string]any { return map[string]any{"error": msg} }

// planBlobKeyForAttempt returns a plan blob key unique to one upload attempt. RunActor downloads the
// archive during StartRun, so an accepted attempt must have already stored its bytes; giving every
// attempt its own key means a losing redemption (a replayed single-use upload ticket, on any replica)
// can never overwrite or delete the archive that the winning redemption committed.
func planBlobKeyForAttempt(runID string) string {
	return fmt.Sprintf("runs/%s/plan/plan-%s.sofaplan", runID, uuid.NewString())
}

// startRunFromPlan validates, preflights, stores, and starts one uploaded plan archive. It never
// writes to the response: the caller owns the status code and the body.
func (s *Server) startRunFromPlan(ctx context.Context, in planStartRequest) (map[string]any, int, *planStartError) {
	if resp, paused, err := s.rejectIfSystemPaused(ctx); err != nil {
		return nil, 0, &planStartError{Status: http.StatusServiceUnavailable, Payload: errorPayload("unable to read system pause state: " + err.Error())}
	} else if paused {
		return nil, 0, &planStartError{Status: http.StatusConflict, Payload: systemPausedPayload(resp)}
	}
	if startErr := s.preflightPlan(ctx, in); startErr != nil {
		return nil, 0, startErr
	}

	releaseRunScope := func() {
		if len(in.Entries) > 0 {
			_, _ = s.cfg.Backend.DeleteRunScope(ctx, in.RunID)
		}
	}
	if startErr := s.upsertPlanRunEntries(ctx, in); startErr != nil {
		return nil, 0, startErr
	}

	planSHA, err := sha256HexFile(in.PlanPath)
	if err != nil {
		releaseRunScope()
		return nil, 0, &planStartError{Status: http.StatusInternalServerError, Payload: errorPayload(err.Error())}
	}
	meta, startErr := s.storePlanArchiveBlob(ctx, in.PlanPath, in.RunID, planSHA)
	if startErr != nil {
		releaseRunScope()
		return nil, 0, startErr
	}
	// Re-check the durable global lock after preflight/blob staging so a pause committed while this
	// submission was in flight is not bypassed by a stale preflight read.
	if pauseResp, paused, gateErr := s.rejectIfSystemPaused(ctx); gateErr != nil {
		_ = s.cfg.BlobStore.Delete(ctx, meta.Key)
		releaseRunScope()
		return nil, 0, &planStartError{Status: http.StatusServiceUnavailable, Payload: errorPayload("unable to read system pause state: " + gateErr.Error())}
	} else if paused {
		_ = s.cfg.BlobStore.Delete(ctx, meta.Key)
		releaseRunScope()
		return nil, 0, &planStartError{Status: http.StatusConflict, Payload: systemPausedPayload(pauseResp)}
	}

	startResp, err := s.cfg.Backend.StartRun(ctx, s.startRunReq(in, meta))
	if err == nil && startResp != nil && startResp.Accepted {
		payload := map[string]any{
			"run_id":    startResp.RunID,
			"namespace": in.Namespace,
			"status":    startResp.Status,
		}
		if startResp.Parked {
			payload["parked"] = true
		}
		return payload, http.StatusCreated, nil
	}

	// Only this attempt's own staging key is removed. A rejected replay therefore cannot delete the
	// archive an accepted attempt already committed at its own, attempt-unique key.
	_ = s.cfg.BlobStore.Delete(ctx, meta.Key)
	releaseRunScope()
	return mapStartRunFailure(err, startResp)
}

// loadPreflightPlan parses the archive and validates the host-sandbox gate and managed env/secret
// preflight before any run state is written.
func (s *Server) preflightPlan(ctx context.Context, in planStartRequest) *planStartError {
	loaded, err := plan.LoadArchive(in.PlanPath, in.ExtractDir, plan.LoadArchiveOptions{})
	if err != nil {
		return &planStartError{
			Status:  http.StatusBadRequest,
			Payload: restErrorPayload(fmt.Sprintf("invalid .sofaplan archive: %v", err), restErrorOptions{Code: run.ErrCodeInvalidInput, Retryable: boolPtr(false)}),
		}
	}
	if !s.hostSandboxAllowed() && planHasHostSandbox(loaded.Plan) {
		return &planStartError{Status: http.StatusUnprocessableEntity, Payload: errorPayload(hostSandboxRejection)}
	}
	pf, err := s.cfg.Backend.PreflightCheck(ctx, &config.PreflightCheckReq{
		Namespace:    in.Namespace,
		RunID:        in.RunID,
		RunOverrides: in.RunOverrides,
		RequiredKeys: config.ExtractPlanEnvRefs(loaded.Plan),
	})
	if err != nil {
		switch {
		case errors.Is(err, config.ErrKindConflict):
			return &planStartError{
				Status:  http.StatusConflict,
				Payload: restErrorPayload(err.Error(), restErrorOptions{Code: run.ErrCodeConfigConflict, Retryable: boolPtr(false)}),
			}
		case errors.Is(err, config.ErrInvalidKeyName), errors.Is(err, config.ErrInvalidScope), errors.Is(err, config.ErrInvalidVarValue):
			return &planStartError{
				Status:  http.StatusBadRequest,
				Payload: restErrorPayload(err.Error(), restErrorOptions{Code: run.ErrCodeInvalidInput, Retryable: boolPtr(false)}),
			}
		}
		return &planStartError{Status: http.StatusInternalServerError, Payload: errorPayload(err.Error())}
	}
	if pf != nil && (!pf.OK || len(pf.MissingKeys) > 0) {
		return &planStartError{Status: http.StatusUnprocessableEntity, Payload: map[string]any{
			"error":        "missing required environment variables or secrets",
			"code":         run.ErrCodeConfigConflict,
			"retryable":    false,
			"missing_keys": pf.MissingKeys,
		}}
	}
	return nil
}

func (s *Server) upsertPlanRunEntries(ctx context.Context, in planStartRequest) *planStartError {
	if len(in.Entries) == 0 {
		return nil
	}
	if _, err := s.cfg.Backend.UpsertConfig(ctx, &config.UpsertEntriesReq{
		Scope:   config.ScopeRun,
		RunID:   in.RunID,
		Entries: in.Entries,
	}); err != nil {
		if errors.Is(err, config.ErrKindConflict) {
			return &planStartError{
				Status:  http.StatusConflict,
				Payload: restErrorPayload(err.Error(), restErrorOptions{Code: run.ErrCodeConfigConflict, Retryable: boolPtr(false)}),
			}
		}
		return &planStartError{
			Status:  http.StatusBadRequest,
			Payload: restErrorPayload(err.Error(), restErrorOptions{Code: run.ErrCodeInvalidInput, Retryable: boolPtr(false)}),
		}
	}
	return nil
}

func (s *Server) storePlanArchiveBlob(ctx context.Context, planPath, runID, planSHA string) (blob.ObjectMeta, *planStartError) {
	f, err := os.Open(planPath) //nolint:gosec // G304: planPath lives in an internally created temp dir
	if err != nil {
		return blob.ObjectMeta{}, &planStartError{Status: http.StatusInternalServerError, Payload: errorPayload(err.Error())}
	}
	meta, putErr := s.cfg.BlobStore.Put(ctx, planBlobKeyForAttempt(runID), f, planSHA)
	_ = f.Close()
	if putErr != nil {
		return blob.ObjectMeta{}, &planStartError{Status: http.StatusInternalServerError, Payload: errorPayload(putErr.Error())}
	}
	return meta, nil
}

func (s *Server) startRunReq(in planStartRequest, meta blob.ObjectMeta) *run.StartRunReq {
	return &run.StartRunReq{
		RunID:                 in.RunID,
		Namespace:             in.Namespace,
		PlanBlobKey:           meta.Key,
		PlanSHA256:            meta.SHA256,
		RequiredArch:          s.cfg.RunDefaults.RequiredArch,
		TargetPlatform:        s.cfg.RunDefaults.TargetPlatform,
		MaxGatekeeperReworks:  s.cfg.RunDefaults.MaxGatekeeperReworks,
		MaxArtifactReworks:    s.cfg.RunDefaults.MaxArtifactReworks,
		StallTimeout:          s.cfg.RunDefaults.StallTimeout,
		WatchdogCheckInterval: s.cfg.RunDefaults.WatchdogCheckInterval,
		CreatedBy:             in.CreatedBy,
		MCPLineageDepth:       in.MCPLineageDepth,
		SingleUse:             in.SingleUse,
	}
}

func mapStartRunFailure(err error, startResp *run.StartRunResp) (map[string]any, int, *planStartError) {
	if decErr := run.DecodeStartRunError(startResp, err); decErr != nil {
		err = decErr
	}
	if err != nil {
		apiErr := runBackendAPIError(err)
		if apiErr.Status == http.StatusInternalServerError {
			return nil, 0, &planStartError{Status: http.StatusBadRequest, Payload: errorPayload(err.Error())}
		}
		return nil, 0, &planStartError{Status: apiErr.Status, Payload: apiErr.Payload}
	}
	msg := "failed to start run"
	if startResp != nil && startResp.ErrorMessage != "" {
		msg = startResp.ErrorMessage
	}
	return nil, 0, &planStartError{Status: http.StatusBadRequest, Payload: errorPayload(msg)}
}

func copyBoundedToFile(src io.Reader, dstPath string, maxBytes int64) error {
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // G304: dstPath lives in an internally created temp dir
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(f, io.LimitReader(src, maxBytes+1))
	closeErr := f.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return err
	}
	if n == 0 {
		return errors.New("plan payload is empty")
	}
	if n > maxBytes {
		return fmt.Errorf("plan payload exceeds maximum size %d bytes", maxBytes)
	}
	return nil
}

func sha256HexFile(filePath string) (string, error) {
	f, err := os.Open(filePath) //nolint:gosec // G304: filePath is an internally derived plan archive path
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// runStateFreshnessRequested reports whether the caller explicitly demanded a non-cached snapshot:
// either a `Cache-Control: no-cache` directive or the `?fresh=true` query escape hatch.
func runStateFreshnessRequested(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(requestQuery(r).Get("fresh")), "true") {
		return true
	}
	// HTTP allows repeated field lines, and net/http keeps them as separate values. `Header.Get`
	// only returns the first one, so every line must be inspected: `no-cache` on a later line has
	// exactly the same meaning as on the first.
	for _, field := range r.Header.Values("Cache-Control") {
		for _, directive := range strings.Split(field, ",") {
			if strings.EqualFold(strings.TrimSpace(directive), "no-cache") {
				return true
			}
		}
	}
	return false
}

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	ns := strings.TrimSpace(q.Get("namespace"))
	status := run.RunStatus(strings.TrimSpace(q.Get("status")))
	resp, err := s.cfg.Backend.ListRuns(r.Context(), &run.ListRunsReq{
		Namespace: ns,
		Status:    status,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	runs := []run.RunSummary{}
	if resp != nil && resp.Runs != nil {
		runs = resp.Runs
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	fresh := runStateFreshnessRequested(r)
	// An explicit no-cache read must observe state written after the cached snapshot was taken, so
	// the invalidation has to happen before the read and not after it.
	if fresh {
		s.invalidateRunCache(runID)
	}
	st, err := s.cfg.Backend.GetRunState(r.Context(), runID)
	if err != nil {
		decodeRunBackendError(w, err)
		return
	}
	reveal := strings.EqualFold(strings.TrimSpace(q.Get("reveal_sensitive")), "true")
	outputs, err := formatRunOutputs(st.Outputs, reveal)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Sanitize a copy: the RunActor state returned by the backend must never be mutated by a
	// read path, otherwise a later non-revealing request would leak the revealed values.
	var nodes []run.NodeRunSummary
	if st.Nodes != nil {
		nodes = make([]run.NodeRunSummary, len(st.Nodes))
		copy(nodes, st.Nodes)
		if err := s.aggregateRunTaskStatuses(r.Context(), nodes, fresh); err != nil {
			writeNibProxyOrInternalError(w, err)
			return
		}
		for i := range nodes {
			nodes[i].AfterSteps = sanitizeSummaryAfterSteps(st.Nodes[i].AfterSteps, reveal)
		}
	}

	writeJSON(w, http.StatusOK, RunDetailResponse{
		RunID:        st.RunID,
		Namespace:    st.Namespace,
		Status:       st.Status,
		ManualPaused: st.ManualPaused,
		PlanBlobKey:  st.PlanBlobKey,
		PlanSHA256:   st.PlanSHA256,
		ErrorMessage: st.ErrorMessage,
		Nodes:        nodes,
		Outputs:      outputs,
		Sources:      st.Sources,
		Preserves:    st.Preserves,
		Ledger:       st.Ledger,
		CreatedAt:    st.CreatedAt,
		UpdatedAt:    st.UpdatedAt,
	})
}

func formatRunOutputs(raw map[string]run.EvaluatedOutput, reveal bool) (map[string]RunOutputView, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]RunOutputView, len(raw))
	rawNames := make([]string, 0, len(raw))
	for name := range raw {
		rawNames = append(rawNames, name)
	}
	sort.Strings(rawNames)
	for _, name := range rawNames {
		eo := raw[name]
		val, err := eo.DecodeValue()
		if err != nil {
			return nil, fmt.Errorf("decode output %q: %w", name, err)
		}
		isSensitive := eo.Sensitive || eo.HasMarks || len(eo.SensitivePaths) > 0 || (val != cty.NilVal && val.HasMarkDeep(golden.SensitiveMark))
		view := RunOutputView{
			Name:        eo.Name,
			Description: eo.Description,
			Sensitive:   isSensitive,
			Unknown:     eo.Unknown,
		}
		if view.Name == "" {
			view.Name = name
		}
		if isSensitive && !reveal && (eo.Sensitive || (val != cty.NilVal && val.HasMark(golden.SensitiveMark))) {
			view.Value = sensitiveMaskLiteral
			out[name] = view
			continue
		}
		if eo.Unknown || val == cty.NilVal || !val.IsKnown() {
			out[name] = view
			continue
		}
		rendered, err := renderCtyValue(val, reveal)
		if err != nil {
			return nil, fmt.Errorf("render output %q: %w", name, err)
		}
		view.Value = rendered
		out[name] = view
	}
	return out, nil
}

func renderCtyValue(val cty.Value, reveal bool) (any, error) {
	if val == cty.NilVal {
		return nil, nil
	}
	if !reveal && val.HasMark(golden.SensitiveMark) {
		return sensitiveMaskLiteral, nil
	}
	unmarked, _ := val.Unmark()
	if unmarked.IsNull() {
		return nil, nil
	}
	if !unmarked.IsKnown() {
		return nil, nil
	}
	t := unmarked.Type()
	switch {
	case t.IsObjectType() || t.IsMapType():
		m := make(map[string]any)
		for it := unmarked.ElementIterator(); it.Next(); {
			k, elem := it.Element()
			kUnmarked, _ := k.UnmarkDeep()
			v, err := renderCtyValue(elem, reveal)
			if err != nil {
				return nil, err
			}
			m[kUnmarked.AsString()] = v
		}
		return m, nil
	case t.IsListType() || t.IsTupleType() || t.IsSetType():
		arr := make([]any, 0, unmarked.LengthInt())
		for it := unmarked.ElementIterator(); it.Next(); {
			_, elem := it.Element()
			v, err := renderCtyValue(elem, reveal)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		return arr, nil
	default:
		deepUnmarked, _ := unmarked.UnmarkDeep()
		encoded, err := json.Marshal(ctyjson.SimpleJSONValue{Value: deepUnmarked})
		if err != nil {
			return nil, err
		}
		// json.RawMessage marshals verbatim, so the encoded primitive is emitted as-is instead of
		// being decoded into an `any` only for writeJSON to re-encode it.
		return json.RawMessage(encoded), nil
	}
}

func (s *Server) handlePauseRun(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	const unsupportedMode = "pause mode is no longer supported; use grace_seconds or immediate"
	query := q
	if query.Has("mode") {
		writeJSONError(w, http.StatusBadRequest, unsupportedMode)
		return
	}

	var body struct {
		Reason           string `json:"reason"`
		GraceSeconds     *int   `json:"grace_seconds"`
		Immediate        bool   `json:"immediate"`
		ExpectedRevision uint64 `json:"expected_revision"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeOptionalStrictJSON(r.Body, &body); err != nil {
			message := fmt.Sprintf("invalid json body: %v", err)
			if strings.Contains(err.Error(), `unknown field "mode"`) {
				message = unsupportedMode
			}
			writeJSONError(w, http.StatusBadRequest, message)
			return
		}
	}

	if query.Has("grace_seconds") {
		raw := query.Get("grace_seconds")
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid grace_seconds %q", raw))
			return
		}
		body.GraceSeconds = &parsed
	}
	if query.Has("immediate") {
		raw := query.Get("immediate")
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid immediate %q", raw))
			return
		}
		body.Immediate = parsed
	}
	if body.GraceSeconds != nil && *body.GraceSeconds <= 0 {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid grace_seconds %d (must be > 0)", *body.GraceSeconds))
		return
	}
	if body.Immediate && body.GraceSeconds != nil {
		writeJSONError(w, http.StatusBadRequest, "immediate and grace_seconds are mutually exclusive")
		return
	}

	resp, err := s.cfg.Backend.PauseRun(r.Context(), runID, &run.PauseRunReq{
		Reason:           body.Reason,
		GraceSeconds:     body.GraceSeconds,
		Immediate:        body.Immediate,
		ExpectedRevision: body.ExpectedRevision,
	})
	if err != nil {
		decodeRunBackendError(w, err)
		return
	}
	if resp != nil && (resp.ErrorCode != "" || resp.StableCode != "") {
		decodeRunBackendError(w, run.DecodePauseRunError(resp, nil))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleResumeRun(w http.ResponseWriter, r *http.Request) {
	if resp, paused, err := s.rejectIfSystemPaused(r.Context()); err != nil {
		writeRESTError(w, http.StatusServiceUnavailable, "unable to read system pause state: "+err.Error(), restErrorOptions{Retryable: boolPtr(true)})
		return
	} else if paused {
		writeJSON(w, http.StatusConflict, systemPausedPayload(resp))
		return
	}
	runID := chi.URLParam(r, "run_id")
	var body struct {
		ExpectedRevision uint64 `json:"expected_revision"`
		ExpectedStatus   string `json:"expected_status"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeOptionalSingleJSON(r.Body, &body); err != nil {
			writeRESTError(w, http.StatusBadRequest, fmt.Sprintf("invalid json body: %v", err), restErrorOptions{Code: run.ErrCodeInvalidInput, Retryable: boolPtr(false)})
			return
		}
	}
	resp, err := s.resumeRunWithReq(r.Context(), runID, &run.ResumeRunReq{
		ExpectedRevision: body.ExpectedRevision,
		ExpectedStatus:   body.ExpectedStatus,
	})
	if err != nil {
		decodeRunBackendError(w, err)
		return
	}
	if resp != nil && (resp.ErrorCode != "" || resp.StableCode != "") {
		decodeRunBackendError(w, run.DecodeResumeRunError(resp, nil))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) resumeRunWithReq(ctx context.Context, runID string, req *run.ResumeRunReq) (*run.ResumeRunResp, error) {
	if rb, ok := s.cfg.Backend.(ResumeRunRequestBackend); ok {
		return rb.ResumeRunWithReq(ctx, runID, req)
	}
	return s.cfg.Backend.ResumeRun(ctx, runID)
}

func (s *Server) handleDeleteRun(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	noWait := true
	if raw := strings.TrimSpace(q.Get("no_wait")); raw != "" {
		parsed, perr := strconv.ParseBool(raw)
		if perr != nil {
			writeJSONError(w, http.StatusBadRequest, "no_wait must be a boolean")
			return
		}
		noWait = parsed
	}
	resp, err := s.cfg.Backend.DeleteRun(r.Context(), runID, noWait)
	if err != nil {
		decodeRunBackendError(w, err)
		return
	}
	if resp != nil && (resp.ErrorCode != "" || resp.StableCode != "") {
		decodeRunBackendError(w, run.DecodeDeleteRunError(resp, nil))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func decodeSingleJSON(r io.Reader, dst any) error {
	dec := json.NewDecoder(r)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("trailing JSON data")
	}
	return nil
}

func decodeStrictSingleJSON(r io.Reader, dst any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("trailing JSON data")
	}
	return nil
}

func decodeOptionalSingleJSON(r io.Reader, dst any) error {
	dec := json.NewDecoder(r)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("trailing JSON data")
	}
	return nil
}

func decodeOptionalStrictJSON(r io.Reader, dst any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("trailing JSON data")
	}
	return nil
}

func decodeNodeIDParam(r *http.Request) string {
	raw := chi.URLParam(r, "node_id")
	if r != nil && r.URL != nil && r.URL.RawPath != "" {
		if unescaped, err := url.PathUnescape(raw); err == nil { //nolint:tmgocheck // chi.URLParam preserves raw percent-encoding when r.URL.RawPath is set (e.g. %2F in node addresses)
			return unescaped
		}
	}
	return raw
}

func findNodeSummary(st *run.GetRunStateResp, nodeAddr string) *run.NodeRunSummary {
	if st == nil {
		return nil
	}
	for i := range st.Nodes {
		if st.Nodes[i].CanonicalAddress == nodeAddr || st.Nodes[i].Address == nodeAddr {
			cp := st.Nodes[i]
			return &cp
		}
	}
	return nil
}

// getRunStateWithRetryOnMiss reads the run projection and, when pred rejects it, invalidates the
// backend cache and re-reads exactly once. Without the retry a PubSub delivery that lags a
// just-expanded node or freshly published artifact surfaces as a false 404.
func (s *Server) getRunStateWithRetryOnMiss(ctx context.Context, runID string, pred func(*run.GetRunStateResp) bool) (*run.GetRunStateResp, error) {
	st, err := s.cfg.Backend.GetRunState(ctx, runID)
	if err != nil || st == nil || pred == nil || pred(st) {
		return st, err
	}
	invalidator, ok := s.cfg.Backend.(RunCacheInvalidator)
	if !ok {
		return st, nil
	}
	invalidator.InvalidateRun(runID)
	return s.cfg.Backend.GetRunState(ctx, runID)
}

// afterStepOutputIsSensitive reports whether a persisted after-step output carries
// golden.SensitiveMark at the top level or on any nested path.
func afterStepOutputIsSensitive(w *run.WireValue, val cty.Value) bool {
	if w == nil {
		return false
	}
	if w.Sensitive || w.HasMarks || len(w.SensitivePaths) > 0 {
		return true
	}
	return val != cty.NilVal && val.HasMarkDeep(golden.SensitiveMark)
}

// formatAfterSteps projects the authoritative RunActor after-chain snapshot into the REST view,
// preserving persisted order (sorted by Index) and masking sensitive output unless reveal is set.
func formatAfterSteps(steps []run.AfterStepRecord, reveal bool) []AfterStepView {
	if len(steps) == 0 {
		return nil
	}
	ordered := make([]run.AfterStepRecord, len(steps))
	copy(ordered, steps)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Index < ordered[j].Index })

	views := make([]AfterStepView, 0, len(ordered))
	for _, step := range ordered {
		view := AfterStepView{
			Index:         step.Index,
			Address:       step.Address,
			Kind:          step.Kind,
			Status:        step.Status,
			UpdatedURL:    step.UpdatedURL,
			UpdatedBranch: step.UpdatedBranch,
			UpdatedSHA:    step.UpdatedSHA,
			ErrorMessage:  step.ErrorMessage,
		}
		if step.Output != nil {
			val, err := step.Output.DecodeWireValue()
			switch {
			case err != nil, step.Output.Unknown, val == cty.NilVal, !val.IsKnown():
				// Absent/undecodable output is omitted; one bad step must not fail the request.
			case afterStepOutputIsSensitive(step.Output, val) && !reveal:
				view.Output = sensitiveMaskLiteral
				view.OutputMasked = true
			default:
				if rendered, renderErr := renderCtyValue(val, reveal); renderErr == nil {
					view.Output = rendered
				}
			}
		}
		views = append(views, view)
	}
	return views
}

// sanitizeSummaryAfterSteps removes sensitive step outputs embedded in the node summary so the
// plaintext never appears anywhere in the response body. The summary shape stays unchanged.
func sanitizeSummaryAfterSteps(steps []run.AfterStepRecord, reveal bool) []run.AfterStepRecord {
	if len(steps) == 0 || reveal {
		return steps
	}
	out := make([]run.AfterStepRecord, len(steps))
	copy(out, steps)
	masked, err := run.EncodeWireValue(cty.StringVal(sensitiveMaskLiteral))
	if err != nil {
		return out
	}
	for i := range out {
		if out[i].Output == nil {
			continue
		}
		val, decErr := out[i].Output.DecodeWireValue()
		switch {
		case decErr != nil:
			out[i].Output = nil
		case afterStepOutputIsSensitive(out[i].Output, val):
			cp := masked
			out[i].Output = &cp
		}
	}
	return out
}

// handleGrantNodeWritablePaths persists a dynamic temporary writable_paths grant for a node
// (Issue #167). When the node is RUNNING and the mounted allowlist widened, the RunActor is asked
// to cooperatively pause the current task at a checkpoint and resume it in a new generation so the
// worker remounts the widened scope.
func (s *Server) handleGrantNodeWritablePaths(w http.ResponseWriter, r *http.Request) {
	runID := strings.TrimSpace(chi.URLParam(r, "run_id"))
	nodeAddr := strings.TrimSpace(decodeNodeIDParam(r))
	var body struct {
		Paths  []string `json:"paths"`
		Reason string   `json:"reason"`
	}
	if err := decodeSingleJSON(r.Body, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid json body: %v", err))
		return
	}
	resp, apiErr := s.grantNodeWritablePaths(r.Context(), runID, nodeAddr, body.Paths, body.Reason, "")
	if apiErr != nil {
		writeJSON(w, apiErr.Status, apiErr.Payload)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// grantNodeWritablePaths is the shared orchestration behind the REST handler and the MCP tool.
// It validates the grant, verifies the node exists and is unsettled, persists the grant through
// the RunActor, invalidates the run cache, and triggers the cooperative refresh pause/resume when
// the actor reports the running mount set widened.
// grantNodeWritablePaths persists cumulative writable-path grants and requests a cooperative pause when a RUNNING node needs a fresh generation.
func (s *Server) grantNodeWritablePaths(
	ctx context.Context,
	runID, nodeAddr string,
	rawPaths []string,
	reason, grantedBy string,
) (*run.GrantNodeWritablePathsResp, *apiError) {
	runID = strings.TrimSpace(runID)
	nodeAddr = strings.TrimSpace(nodeAddr)
	if runID == "" || nodeAddr == "" {
		return nil, badRequestAPIError("run_id and node_addr are required")
	}
	if len(rawPaths) == 0 {
		return nil, badRequestAPIError("paths must not be empty")
	}
	normalized, err := sofasession.ValidateWritablePathGrant(rawPaths)
	if err != nil {
		return nil, badRequestAPIError(err.Error())
	}
	if len(normalized) == 0 {
		return nil, badRequestAPIError("paths must not be empty")
	}
	if s.cfg.Backend == nil {
		return nil, serviceUnavailableAPIError("backend is not configured")
	}
	st, err := s.cfg.Backend.GetRunState(ctx, runID)
	if err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			return nil, &apiError{Status: http.StatusNotFound, Payload: errorPayload(err.Error())}
		}
		return nil, &apiError{Status: http.StatusInternalServerError, Payload: errorPayload(err.Error())}
	}
	summary := findNodeSummary(st, nodeAddr)
	if summary == nil {
		return nil, &apiError{
			Status:  http.StatusNotFound,
			Payload: errorPayload(fmt.Sprintf("node %q not found in run %q", nodeAddr, runID)),
		}
	}
	switch summary.Status {
	case run.StatusSucceeded, run.StatusFailed:
		return nil, &apiError{
			Status:  http.StatusConflict,
			Payload: errorPayload(fmt.Sprintf("node %q is in terminal status %s and cannot accept writable_paths grants", nodeAddr, summary.Status)),
		}
	}
	canonical := strings.TrimSpace(summary.CanonicalAddress)
	if canonical == "" {
		canonical = strings.TrimSpace(summary.Address)
	}
	if canonical == "" {
		canonical = nodeAddr
	}
	grantBackend, ok := s.cfg.Backend.(WritablePathGrantBackend)
	if !ok {
		return nil, serviceUnavailableAPIError("backend does not support writable_paths grants")
	}
	resp, err := grantBackend.GrantNodeWritablePaths(ctx, runID, &run.GrantNodeWritablePathsReq{
		RunID:     runID,
		NodeAddr:  canonical,
		Paths:     normalized,
		Reason:    strings.TrimSpace(reason),
		GrantedBy: grantedBy,
	})
	if err != nil {
		return nil, mapGrantNodeWritablePathsError(err)
	}
	if resp == nil {
		resp = &run.GrantNodeWritablePathsResp{
			InitialWritablePaths:   clonePreserveNil(summary.InitialWritablePaths),
			GrantedWritablePaths:   clonePreserveNil(summary.GrantedWritablePaths),
			EffectiveWritablePaths: session.ComputeEffectiveWritablePaths(summary.InitialWritablePaths, summary.GrantedWritablePaths),
		}
	}
	s.invalidateRunCache(runID)
	if resp.RefreshNeeded {
		if refreshErr := s.refreshNodeWritablePaths(ctx, runID, st.Status == run.RunStatusPaused); refreshErr != nil {
			return nil, refreshErr
		}
	}
	return resp, nil
}

func (s *Server) refreshNodeWritablePaths(ctx context.Context, runID string, alreadyPaused bool) *apiError {
	// A worker may have already cooperatively handed in and settled the run in PAUSED;
	// issuing another manual PauseRun would overwrite the refresh pause provenance and clear
	// the grant-owned resume marker needed for replay convergence.
	if !alreadyPaused {
		if latest, latestErr := s.cfg.Backend.GetRunState(ctx, runID); latestErr == nil && latest != nil {
			alreadyPaused = latest.Status == run.RunStatusPaused
		}
	}
	if !alreadyPaused {
		if _, err := s.cfg.Backend.PauseRun(ctx, runID, &run.PauseRunReq{}); err != nil {
			return &apiError{Status: http.StatusInternalServerError, Payload: errorPayload(fmt.Sprintf("writable_paths grant persisted, but cooperative pause failed: %v", err))}
		}
	}
	if _, err := s.cfg.Backend.ResumeRun(ctx, runID); err != nil {
		return &apiError{Status: http.StatusInternalServerError, Payload: errorPayload(fmt.Sprintf("writable_paths grant persisted, but resume failed: %v", err))}
	}
	s.invalidateRunCache(runID)
	return nil
}

// mapGrantNodeWritablePathsError classifies RunActor.GrantNodeWritablePaths errors using typed
// sentinels first and exact sentinel message prefixes second (for Dapr RPC transport), without
// scanning arbitrary substrings like "not found" that can collide with dynamic node keys.
func mapGrantNodeWritablePathsError(err error) *apiError {
	msg := err.Error()
	switch {
	case errors.Is(err, run.ErrRunNotFound), errors.Is(err, run.ErrNodeNotFound):
		return &apiError{Status: http.StatusNotFound, Payload: errorPayload(msg)}
	case errors.Is(err, run.ErrInvalidInput):
		return badRequestAPIError(msg)
	case errors.Is(err, run.ErrRunConflict), errors.Is(err, run.ErrWritablePathScopeUnresolved):
		return &apiError{Status: http.StatusConflict, Payload: errorPayload(msg)}
	case errors.Is(err, run.ErrInvalidDecision):
		if invalidDecisionIsValidation(err) {
			return badRequestAPIError(msg)
		}
		return &apiError{Status: http.StatusConflict, Payload: errorPayload(msg)}
	case sentinelPrefixMatch(msg, run.ErrRunNotFound.Error()), sentinelPrefixMatch(msg, run.ErrNodeNotFound.Error()):
		return &apiError{Status: http.StatusNotFound, Payload: errorPayload(msg)}
	case sentinelPrefixMatch(msg, run.ErrInvalidInput.Error()):
		return badRequestAPIError(msg)
	case sentinelPrefixMatch(msg, run.ErrRunConflict.Error()), sentinelPrefixMatch(msg, run.ErrWritablePathScopeUnresolved.Error()):
		return &apiError{Status: http.StatusConflict, Payload: errorPayload(msg)}
	default:
		return &apiError{Status: http.StatusInternalServerError, Payload: errorPayload(msg)}
	}
}

// sentinelPrefixMatch recognizes a serialized sentinel only at the start of the error or of a
// transport "desc = " segment, so a dynamic node key embedded later in a backend failure can
// never spoof a sentinel phrase.
func sentinelPrefixMatch(msg, sentinel string) bool {
	if sentinel == "" {
		return false
	}
	if strings.HasPrefix(msg, sentinel) {
		return true
	}
	for {
		idx := strings.Index(msg, "desc = ")
		if idx < 0 {
			return false
		}
		msg = msg[idx+len("desc = "):]
		if strings.HasPrefix(msg, sentinel) {
			return true
		}
	}
}

func (s *Server) handleGetNode(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	nodeAddr := decodeNodeIDParam(r)
	fresh := runStateFreshnessRequested(r)
	if fresh {
		s.invalidateRunCache(runID)
	}

	runState, err := s.getRunStateWithRetryOnMiss(r.Context(), runID, func(st *run.GetRunStateResp) bool {
		return findNodeSummary(st, nodeAddr) != nil
	})
	if err != nil {
		decodeRunBackendError(w, err)
		return
	}
	sum := findNodeSummary(runState, nodeAddr)
	if sum == nil {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("node %q not found in run %q", nodeAddr, runID))
		return
	}
	canonical := sum.CanonicalAddress
	if canonical == "" {
		canonical = nodeAddr
	}
	reveal := strings.EqualFold(strings.TrimSpace(q.Get("reveal_sensitive")), "true")
	// `projection=board` is the conversation-refresh view: it carries the actor-owned chat state
	// only, so it never opens the current epoch's log archive.
	boardOnly := strings.EqualFold(strings.TrimSpace(q.Get("projection")), "board")
	summary := *sum
	if len(summary.AfterSteps) > 0 {
		summary.AfterSteps = sanitizeSummaryAfterSteps(summary.AfterSteps, reveal)
	}

	detail := NodeDetailResponse{
		RunID:                  runID,
		NodeAddr:               canonical,
		Summary:                &summary,
		CurrentEpoch:           summary.CurrentEpoch,
		Status:                 summary.Status,
		LastError:              summary.ErrorMessage,
		Artifacts:              summary.Artifacts,
		AfterSteps:             formatAfterSteps(sum.AfterSteps, reveal),
		InitialWritablePaths:   clonePreserveNil(summary.InitialWritablePaths),
		GrantedWritablePaths:   clonePreserveNil(summary.GrantedWritablePaths),
		EffectiveWritablePaths: session.ComputeEffectiveWritablePaths(summary.InitialWritablePaths, summary.GrantedWritablePaths),
	}
	s.applyNodeActorState(r.Context(), runID, canonical, boardOnly, &summary, &detail)
	if err := s.applyTaskStateToNodeDetail(r.Context(), runID, canonical, &summary, &detail, fresh); err != nil {
		writeNibProxyOrInternalError(w, err)
		return
	}
	s.applyStaticWorkerConfig(r.Context(), runState, &summary, canonical, boardOnly, &detail)
	if s.isNibBackedNode(&summary) {
		if err := s.applyNibBoardStateToDetail(r.Context(), runID, canonical, &detail); err != nil {
			writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("resume guidance board unavailable: %v", err))
			return
		}
	}
	s.applyNibTaskRuntime(r.Context(), runID, canonical, &summary, &detail)

	// RunActor-owned trap gates (merge hosts, closed-PR workers) are parked on the run, so they are
	// projected into the node view here; the lookup is scoped to this node and never scans the run.
	if proxy := s.nibProxy(); proxy.hasClient() {
		rawCards, _, apiErr := proxy.nodeDecisionCards(r.Context(), runID, canonical, "")
		if apiErr != nil {
			writeJSON(w, apiErr.Status, apiErr.Payload)
			return
		}
		detail.DecisionCards = s.enrichNibDecisionCardsFromRaw(r.Context(), runID, rawCards, runState)
	} else {
		detail.DecisionCards = mergeDecisionCards(
			detail.DecisionCards,
			s.runOwnedTrapCards(r.Context(), runID, canonical),
		)
	}
	if !boardOnly {
		s.applyNodeQCVerdicts(r.Context(), runID, canonical, &summary, &detail)
	}

	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) applyNodeQCVerdicts(ctx context.Context, runID, canonical string, summary *run.NodeRunSummary, detail *NodeDetailResponse) {
	originalAddr := strings.TrimSpace(summary.Address)
	if originalAddr == "" {
		originalAddr = canonical
	}
	detail.QCVerdicts = s.projectNodeQCVerdictsForNode(
		ctx, runID, canonical, originalAddr, summary, detail.CurrentEpoch,
	)
}

// aggregateRunTaskStatuses refreshes every node carrying a nib task correlation from nib/client.
// Read failures other than a reaped 404 task are surfaced so a broken work plane cannot look up.
func (s *Server) aggregateRunTaskStatuses(ctx context.Context, nodes []run.NodeRunSummary, fresh bool) error {
	if !s.nibProxy().hasClient() || len(nodes) == 0 {
		return nil
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(taskStateFanOutLimit)
	for i := range nodes {
		i := i
		g.Go(func() error {
			_, err := s.applyTaskStateToNodeSummary(gctx, &nodes[i], fresh)
			return err
		})
	}
	return g.Wait()
}

func (s *Server) applyTaskStateToNodeSummary(
	ctx context.Context,
	sum *run.NodeRunSummary,
	fresh bool,
) (bool, error) {
	if sum == nil || strings.TrimSpace(sum.TaskID) == "" {
		return false, nil
	}
	proxy := s.nibProxy()
	if !proxy.hasClient() {
		return false, nil
	}
	if fresh {
		proxy.invalidateTask(sum.TaskID)
	}
	resp, apiErr := proxy.getTask(ctx, sum.TaskID, sum.Generation)
	if apiErr != nil {
		if apiErr.Status == http.StatusNotFound {
			return false, nil
		}
		return false, wrapNibProxyError(apiErr)
	}
	if resp == nil || !resp.Found {
		return false, nil
	}
	if resp.ControlVersion > 0 {
		sum.ControlVersion = resp.ControlVersion
	}
	// A RunActor force-accept override is authoritative for the current execution; the retained
	// FAILED nib terminal receipt must not regress the node projection while it is still retained.
	if sum.ForceAccepted {
		return true, nil
	}
	if status, ok := nibTaskStatusToNodeStatus(resp.Status); ok {
		sum.Status = status
	}
	if reason := strings.TrimSpace(resp.Reason); reason != "" {
		sum.ErrorMessage = reason
	}
	return true, nil
}

func (s *Server) applyTaskStateToNodeDetail(
	ctx context.Context,
	runID, canonical string,
	sum *run.NodeRunSummary,
	detail *NodeDetailResponse,
	fresh bool,
) error {
	if sum == nil || detail == nil {
		return nil
	}
	var resp *task.GetTaskResp
	if strings.TrimSpace(sum.TaskID) != "" {
		if proxy := s.nibProxy(); proxy.hasClient() {
			if fresh {
				proxy.invalidateTask(sum.TaskID)
			}
			fetched, apiErr := proxy.getTask(ctx, sum.TaskID, sum.Generation)
			if apiErr != nil {
				if apiErr.Status != http.StatusNotFound {
					return wrapNibProxyError(apiErr)
				}
			} else if fetched != nil && fetched.Found {
				resp = fetched
			}
		}
	}
	if resp != nil {
		s.applyRetainedNibTaskStateToDetail(ctx, runID, canonical, sum, detail, resp)
	}
	detail.ForceSucceedEligible, detail.ForceSucceedCheckpointSHA, detail.GatekeeperVerified =
		s.nibNodeForceSucceedProjection(ctx, sum, resp, detail)
	return nil
}

// applyRetainedNibTaskStateToDetail projects the still-retained nib task snapshot onto the node
// detail. A RunActor force-accept override wins over the retained FAILED terminal receipt for
// status/error/outcome, while task diagnostics such as checkpoint history remain available.
func (s *Server) applyRetainedNibTaskStateToDetail(
	ctx context.Context,
	runID, canonical string,
	sum *run.NodeRunSummary,
	detail *NodeDetailResponse,
	resp *task.GetTaskResp,
) {
	if resp.ControlVersion > 0 {
		sum.ControlVersion = resp.ControlVersion
	}
	if !sum.ForceAccepted {
		if status, ok := nibTaskStatusToNodeStatus(resp.Status); ok {
			sum.Status = status
			detail.Status = status
		} else {
			detail.Status = sum.Status
		}
		reason := strings.TrimSpace(resp.Reason)
		if resp.Terminal != nil {
			if terminalErr := strings.TrimSpace(resp.Terminal.ErrorMessage); terminalErr != "" {
				reason = terminalErr
			}
		}
		if outcome := nibTaskOutcome(resp); outcome != nil {
			detail.Outcome = outcome
		}
		if reason != "" {
			sum.ErrorMessage = reason
			detail.LastError = reason
		}
	}
	if resp.Generation > 0 {
		detail.CurrentEpoch = resp.Generation
	}
	detail.WorkerProcessID = strings.TrimSpace(resp.ProcessID)
	detail.WorkerAppID = strings.TrimSpace(resp.AppID)
	detail.ManualPaused = resp.ManualPaused || resp.Status == nibmodel.TaskStatusPaused
	if detail.WorkerConfig == nil && (sum.Kind == "worker" || strings.TrimSpace(sum.ParentDynamicAddr) != "") {
		detail.WorkerConfig = dispatchedWorkerConfigFromTask(resp)
	}
	for _, rec := range s.loadNibCheckpointHistory(ctx, runID, canonical, sum.TaskID, resp) {
		publicRec := publicCheckpointRecord(rec)
		detail.Checkpoints = mergeCheckpointRecords(detail.Checkpoints, publicRec)
		detail.Conversation = mergeConversationEntries(detail.Conversation, checkpointConversationEntry(publicRec))
	}
	detail.ResumeEligible = s.nibNodeResumeEligible(ctx, sum, resp, detail)
}

func publicCheckpointRecord(rec checkpoint.CheckpointRecord) checkpoint.CheckpointRecord {
	// QCLedgerSnapshot is private recovery data (it can contain QC issue evidence); keep it out of
	// the public node detail projection.
	rec.QCLedgerSnapshot = nil
	return rec
}

// checkpointConversationKind tags the synthesized timeline entries that project a nib task's
// structured checkpoint diary into the node conversation view.
const checkpointConversationKind = session.ConversationKind("checkpoint")

func checkpointConversationEntry(rec checkpoint.CheckpointRecord) session.ConversationEntry {
	timelineSeq := rec.TimelineSeq
	if timelineSeq == 0 {
		timelineSeq = rec.Seq
	}
	return session.ConversationEntry{
		ID:            fmt.Sprintf("checkpoint-%d-%d", rec.Epoch, rec.Seq),
		TimelineSeq:   timelineSeq,
		Epoch:         rec.Epoch,
		CheckpointSeq: rec.Seq,
		Kind:          checkpointConversationKind,
		Text:          checkpointDiarySummary(rec),
	}
}

func checkpointDiarySummary(rec checkpoint.CheckpointRecord) string {
	var parts []string
	appendSection := func(label string, items []string) {
		if len(items) == 0 {
			return
		}
		parts = append(parts, label+": "+strings.Join(items, "; "))
	}
	appendSection("completed", rec.Diary.Completed)
	appendSection("decisions", rec.Diary.Decisions)
	appendSection("test_evidence", rec.Diary.TestEvidence)
	appendSection("next_steps", rec.Diary.NextSteps)
	header := fmt.Sprintf("Checkpoint #%d", rec.Seq)
	if rec.Status != "" {
		header += " (" + string(rec.Status) + ")"
	}
	if len(parts) == 0 {
		return header
	}
	return header + ": " + strings.Join(parts, " | ")
}

func mergeConversationEntries(existing []session.ConversationEntry, extra ...session.ConversationEntry) []session.ConversationEntry {
	if len(extra) == 0 {
		return existing
	}
	out := make([]session.ConversationEntry, 0, len(existing)+len(extra))
	seen := make(map[string]struct{}, len(existing)+len(extra))
	for _, entry := range existing {
		if entry.ID != "" {
			if _, ok := seen[entry.ID]; ok {
				continue
			}
			seen[entry.ID] = struct{}{}
		}
		out = append(out, entry)
	}
	for _, entry := range extra {
		if entry.ID != "" {
			if _, ok := seen[entry.ID]; ok {
				continue
			}
			seen[entry.ID] = struct{}{}
		}
		out = append(out, entry)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].TimelineSeq != out[j].TimelineSeq {
			return out[i].TimelineSeq < out[j].TimelineSeq
		}
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func nibTaskOutcome(resp *task.GetTaskResp) *runnerpkg.NodeOutcome {
	if resp == nil {
		return nil
	}
	if terminal := resp.Terminal; terminal != nil {
		status := runnerpkg.StatusFailed
		if terminal.Status == nibmodel.TaskStatusSucceeded {
			status = runnerpkg.StatusSucceeded
		}
		return &runnerpkg.NodeOutcome{
			Status:        status,
			FailureReason: strings.TrimSpace(terminal.ErrorMessage),
		}
	}
	reason := strings.TrimSpace(resp.Reason)
	switch resp.Status {
	case nibmodel.TaskStatusSucceeded:
		return &runnerpkg.NodeOutcome{Status: runnerpkg.StatusSucceeded}
	case nibmodel.TaskStatusFailed, nibmodel.TaskStatusCanceled:
		return &runnerpkg.NodeOutcome{Status: runnerpkg.StatusFailed, FailureReason: reason}
	case nibmodel.TaskStatusPaused:
		return &runnerpkg.NodeOutcome{Status: runnerpkg.StatusPaused, PauseReason: reason}
	default:
		return nil
	}
}

func nibCheckpointBlobKey(taskID string, resp *task.GetTaskResp) string {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		taskID = strings.TrimSpace(resp.Spec.TaskID)
	}
	if taskID == "" {
		return ""
	}
	return fmt.Sprintf("%s/g%d-a%d/checkpoints/%d.json", taskID, resp.Generation, resp.Attempt, resp.CheckpointSeq)
}

const maxNibCheckpointProjectionBytes = 8 << 20

func mergeCheckpointRecords(existing []checkpoint.CheckpointRecord, record checkpoint.CheckpointRecord) []checkpoint.CheckpointRecord {
	out := make([]checkpoint.CheckpointRecord, 0, len(existing)+1)
	replaced := false
	for _, cp := range existing {
		if cp.Seq == record.Seq && cp.Epoch == record.Epoch {
			out = append(out, record)
			replaced = true
			continue
		}
		out = append(out, cp)
	}
	if !replaced {
		out = append(out, record)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].TimelineSeq != out[j].TimelineSeq {
			return out[i].TimelineSeq < out[j].TimelineSeq
		}
		if out[i].Epoch != out[j].Epoch {
			return out[i].Epoch < out[j].Epoch
		}
		return out[i].Seq < out[j].Seq
	})
	return out
}

func (s *Server) isNibBackedNode(sum *run.NodeRunSummary) bool {
	return sum != nil && strings.TrimSpace(sum.TaskID) != "" && s.nibProxy().hasClient()
}

func writeNibProxyOrInternalError(w http.ResponseWriter, err error) {
	if apiErr := nibProxyAPIError(err); apiErr != nil {
		writeJSON(w, apiErr.Status, apiErr.Payload)
		return
	}
	writeJSONError(w, http.StatusInternalServerError, err.Error())
}

func (s *Server) applyNodeActorState(
	ctx context.Context,
	runID, canonical string,
	boardOnly bool,
	sum *run.NodeRunSummary,
	detail *NodeDetailResponse,
) {
	ns, nErr := s.cfg.Backend.GetNodeState(ctx, runID, canonical)
	if nErr != nil || ns == nil {
		return
	}
	detail.Conversation = ns.Conversation
	detail.PendingUnrepliedHumanCount = ns.PendingUnrepliedHumanCount
	if sum.Kind != "worker" {
		return
	}
	detail.CurrentEpoch = ns.CurrentEpoch
	detail.Status = ns.Status
	detail.ManualPaused = ns.ManualPaused
	detail.WorkerProcessID = ns.WorkerProcessID
	detail.WorkerAppID = ns.WorkerAppID
	if ns.LastError != "" {
		detail.LastError = ns.LastError
	}
	detail.Checkpoints = publicCheckpointRecords(ns.Checkpoints)
	detail.PendingInterjections = ns.PendingInterjections
	detail.InterjectionLog = ns.InterjectionLog
	if !s.nibProxy().hasClient() {
		detail.DecisionCards = ns.DecisionCards
	}
	detail.Outcome = ns.Outcome
	detail.WorkerSession = sessionDetailFromSummary(ns.WorkerSession)
	detail.QCSession = sessionDetailFromSummary(ns.QCSession)
	detail.WorkerConfig = ns.WorkerConfig
	if digest := s.sessionRuntimeDigest(ctx, runID, canonical, detail.CurrentEpoch, boardOnly); digest != nil {
		detail.ActivePhase = SessionPhase(digest.activePhase)
		applySessionRuntime(detail.WorkerSession, "worker", digest)
		applySessionRuntime(detail.QCSession, "qc", digest)
	}
	if len(detail.Artifacts) == 0 && ns.Outcome != nil {
		detail.Artifacts = ns.Outcome.Artifacts
	}
}

// An undispatched node has no authoritative DispatchSpec yet, so the control plane projects the
// compiled plan instead. The board projection stays archive-free: it is refreshed by the chat poller
// and must never touch blob storage.
func (s *Server) applyStaticWorkerConfig(
	ctx context.Context,
	runState *run.GetRunStateResp,
	sum *run.NodeRunSummary,
	canonical string,
	boardOnly bool,
	detail *NodeDetailResponse,
) {
	if detail.WorkerConfig != nil || boardOnly || (sum.Kind != "worker" && sum.ParentDynamicAddr == "") {
		return
	}
	projected, workerSession, qcSession := s.resolveStaticWorkerConfig(ctx, runState, sum, canonical)
	if projected == nil {
		return
	}
	detail.WorkerConfig = projected
	if detail.WorkerSession == nil {
		detail.WorkerSession = workerSession
	}
	if detail.QCSession == nil {
		detail.QCSession = qcSession
	}
}

// runOwnedTrapCards returns the RunActor-owned trap cards parked for one host. Failures are
// swallowed: the node projection must still render when the run trap view is unavailable.
// sessionRuntimeDigest skips the archive read entirely for the board-only projection.
func (s *Server) sessionRuntimeDigest(ctx context.Context, runID, nodeAddr string, epoch uint64, skip bool) *runtimeDigest {
	if skip {
		return nil
	}
	return s.readSessionRuntime(ctx, runID, nodeAddr, epoch)
}

// pendingRunOwnedTrap reports the pending RunActor-owned trap gate of one host, if any.
func (s *Server) pendingRunOwnedTrap(ctx context.Context, runID, nodeAddr string) (run.DecisionCard, bool) {
	for _, card := range s.runOwnedTrapCards(ctx, runID, nodeAddr) {
		if card.Status != run.DecisionStatusPending {
			continue
		}
		if card.Kind != run.DecisionKindTrapHuman && card.Kind != run.DecisionKindTrapPRClosed {
			continue
		}
		return card, true
	}
	return run.DecisionCard{}, false
}

func (s *Server) runOwnedTrapCards(ctx context.Context, runID, nodeAddr string) []run.DecisionCard {
	if proxy := s.nibProxy(); proxy.hasClient() {
		rawCards, apiErr := proxy.nodeTrapCards(ctx, runID, nodeAddr)
		if apiErr != nil {
			return nil
		}
		var st *run.GetRunStateResp
		if s.cfg.Backend != nil {
			if state, err := s.cfg.Backend.GetRunState(ctx, runID); err == nil {
				st = state
			}
		}
		return s.enrichNibDecisionCardsFromRaw(ctx, runID, rawCards, st)
	}
	resp, err := s.cfg.Backend.ListNodeTrapDecisions(ctx, runID, nodeAddr)
	if err != nil || resp == nil {
		return nil
	}
	return resp.Decisions
}

// mergeDecisionCards unions two card projections by CardID, keeping the first occurrence.
func mergeDecisionCards(existing, extra []run.DecisionCard) []run.DecisionCard {
	if len(extra) == 0 {
		return existing
	}
	seen := make(map[string]struct{}, len(existing)+len(extra))
	out := make([]run.DecisionCard, 0, len(existing)+len(extra))
	for _, card := range existing {
		seen[card.CardID] = struct{}{}
		out = append(out, card)
	}
	for _, card := range extra {
		if _, dup := seen[card.CardID]; dup {
			continue
		}
		seen[card.CardID] = struct{}{}
		out = append(out, card)
	}
	return out
}

// normalizeNDJSONShard appends a trailing newline when a shard does not end with one, so
// concatenated shards can never fuse two JSON documents into an invalid line.
func normalizeNDJSONShard(shard []byte) []byte {
	if len(shard) == 0 || shard[len(shard)-1] == '\n' {
		return shard
	}
	out := make([]byte, len(shard)+1)
	copy(out, shard)
	out[len(shard)] = '\n'
	return out
}

// splitNDJSONLines splits a shard into its records. It reuses normalizeNDJSONShard so a shard
// that lacks a trailing newline can never merge its last record with the next shard's first.
func splitNDJSONLines(shard []byte) []string {
	var lines []string
	for _, line := range strings.Split(string(normalizeNDJSONShard(shard)), "\n") {
		if line == "" {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

// ndjsonShardWriter streams shards to the client while keeping one record per line across
// shard boundaries, without buffering more than a single copy chunk.
type ndjsonShardWriter struct {
	w        io.Writer
	lastByte byte
	wrote    bool
}

func (n *ndjsonShardWriter) Write(p []byte) (int, error) {
	written, err := n.w.Write(p)
	if written > 0 {
		n.lastByte = p[written-1]
		n.wrote = true
	}
	return written, err
}

// beginShard terminates a previous shard that did not end with a newline.
func (n *ndjsonShardWriter) beginShard() error {
	if !n.wrote || n.lastByte == '\n' {
		return nil
	}
	if _, err := n.w.Write([]byte("\n")); err != nil {
		return err
	}
	n.lastByte = '\n'
	return nil
}

func (n *ndjsonShardWriter) finish() error {
	if !n.wrote || n.lastByte == '\n' {
		return nil
	}
	_, err := n.w.Write([]byte("\n"))
	return err
}

func (s *Server) openNodeLogShard(ctx context.Context, runID, nodeAddr string, epoch uint64) (io.ReadCloser, error) {
	rc, _, err := s.cfg.BlobStore.Get(ctx, runnerpkg.NodeLogBlobKey(runID, nodeAddr, epoch), "")
	if err != nil {
		return nil, err
	}
	return rc, nil
}

func (s *Server) readNodeLogShard(ctx context.Context, runID, nodeAddr string, epoch uint64) ([]byte, error) {
	rc, err := s.openNodeLogShard(ctx, runID, nodeAddr, epoch)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(rc)
}

// tailNodeLogShard returns the newest maxRecords records of one shard, the total number of records
// it holds, and whether any retained record exceeded the per-record ceiling. The shard is streamed
// through a reusable chunk buffer, so the read costs memory proportional to the window rather than
// to the shard, and no single record can break that bound.
func (s *Server) tailNodeLogShard(ctx context.Context, runID, nodeAddr string, epoch uint64, maxRecords int) ([]string, int, bool, error) {
	rc, err := s.openNodeLogShard(ctx, runID, nodeAddr, epoch)
	if err != nil {
		return nil, 0, false, err
	}
	defer func() { _ = rc.Close() }()
	return tailRecordWindow(rc, maxRecords)
}

func writeNodeLogHeaders(w http.ResponseWriter, truncated bool) {
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if truncated {
		w.Header().Set("X-Sofa-Logs-Truncated", "true")
	}
}

func writeNodeLogs(w http.ResponseWriter, body []byte, truncated bool) {
	writeNodeLogHeaders(w, truncated)
	w.WriteHeader(http.StatusOK)
	if len(body) > 0 {
		_, _ = w.Write(body) //nolint:gosec // G705: ndjson response sets application/x-ndjson and nosniff
	}
}

func (s *Server) handleGetNodeLogs(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	nodeAddr := decodeNodeIDParam(r)

	runState, err := s.cfg.Backend.GetRunState(r.Context(), runID)
	if err != nil {
		decodeRunBackendError(w, err)
		return
	}
	sum := findNodeSummary(runState, nodeAddr)
	if sum == nil {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("node %q not found in run %q", nodeAddr, runID))
		return
	}
	canonical := sum.CanonicalAddress
	if canonical == "" {
		canonical = nodeAddr
	}
	currentEpoch := sum.CurrentEpoch
	if ns, nErr := s.cfg.Backend.GetNodeState(r.Context(), runID, canonical); nErr == nil && ns != nil && ns.CurrentEpoch > 0 {
		currentEpoch = ns.CurrentEpoch
	}
	if currentEpoch == 0 {
		currentEpoch = 1
	}

	// Explicit ?epoch= keeps single-shard semantics (404 for an unarchived shard).
	if rawEpoch := strings.TrimSpace(q.Get("epoch")); rawEpoch != "" {
		s.serveNodeLogsEpoch(w, r, runID, canonical, nodeAddr, sum, rawEpoch)
		return
	}

	tailLines := 0
	// A *supplied* tail_lines is validated even when its value is empty: an empty or
	// whitespace-only window is an invalid request, not an omitted parameter.
	if q.Has("tail_lines") {
		rawTail := strings.TrimSpace(q.Get("tail_lines"))
		parsed, parseErr := strconv.Atoi(rawTail)
		// tail_lines scopes the response to a strictly positive newest-lines window; zero would
		// silently select the unwindowed path, so it is rejected like any other invalid value.
		if parseErr != nil || parsed <= 0 {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid tail_lines %q", rawTail))
			return
		}
		tailLines = parsed
	}

	if handled, nimErr := s.serveNibNodeLogs(w, r, runID, canonical, nodeAddr, sum, 0, tailLines); nimErr != nil {
		writeNibProxyOrInternalError(w, nimErr)
		return
	} else if handled {
		return
	}
	if s.cfg.BlobStore == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "blob store unavailable")
		return
	}

	// Seamless cross-epoch view: unarchived shards are skipped, never surfaced as 404.
	if tailLines > 0 {
		s.writeNodeLogTail(r.Context(), w, runID, canonical, currentEpoch, tailLines)
		return
	}
	s.streamNodeLogs(r.Context(), w, runID, canonical, currentEpoch)
}

func (s *Server) serveNodeLogsEpoch(
	w http.ResponseWriter,
	r *http.Request,
	runID, canonical, originalAddr string,
	sum *run.NodeRunSummary,
	rawEpoch string,
) {
	epoch, parseErr := strconv.ParseUint(rawEpoch, 10, 64)
	if parseErr != nil || epoch == 0 {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid epoch %q", rawEpoch))
		return
	}
	if handled, nimErr := s.serveNibNodeLogs(w, r, runID, canonical, originalAddr, sum, epoch, 0); nimErr != nil {
		writeNibProxyOrInternalError(w, nimErr)
		return
	} else if handled {
		return
	}
	if s.cfg.BlobStore == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "blob store unavailable")
		return
	}
	body, readErr := s.readNodeLogShard(r.Context(), runID, canonical, epoch)
	if readErr != nil {
		if errors.Is(readErr, blob.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("logs not found for %s epoch %d", canonical, epoch))
			return
		}
		writeJSONError(w, http.StatusInternalServerError, readErr.Error())
		return
	}
	writeNodeLogs(w, normalizeNDJSONShard(body), false)
}

// streamNodeLogs delivers the seamless cross-epoch NDJSON view shard by shard in ascending epoch
// order so that the first record reaches the client without buffering the whole history.
func (s *Server) streamNodeLogs(ctx context.Context, w http.ResponseWriter, runID, nodeAddr string, currentEpoch uint64) {
	stream := &ndjsonShardWriter{w: w}
	headersSent := false
	buf := make([]byte, 32*1024)
	for epoch := uint64(1); epoch <= currentEpoch; epoch++ {
		rc, openErr := s.openNodeLogShard(ctx, runID, nodeAddr, epoch)
		if openErr != nil {
			if errors.Is(openErr, blob.ErrNotFound) {
				continue
			}
			if !headersSent {
				writeJSONError(w, http.StatusInternalServerError, openErr.Error())
			}
			// Once the 200 and the first records are on the wire the status is already
			// committed; stop rather than emit a second, invalid response.
			return
		}
		if !headersSent {
			writeNodeLogHeaders(w, false)
			w.WriteHeader(http.StatusOK)
			headersSent = true
		}
		if beginErr := stream.beginShard(); beginErr != nil {
			_ = rc.Close()
			return
		}
		_, copyErr := io.CopyBuffer(stream, rc, buf)
		_ = rc.Close()
		if copyErr != nil {
			return
		}
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}
	if !headersSent {
		writeNodeLogHeaders(w, false)
		w.WriteHeader(http.StatusOK)
		return
	}
	_ = stream.finish()
}

// writeNodeLogTail emits the newest tailLines records. Shards are read newest-first and only the
// window is retained, so memory is bounded by the records that actually exist rather than by the
// archive size. The initial capacity is deliberately capped: `tail_lines` accepts any positive
// value, and sizing the window from the request would allocate (or panic) before a single record
// is read.
func (s *Server) writeNodeLogTail(ctx context.Context, w http.ResponseWriter, runID, nodeAddr string, currentEpoch uint64, tailLines int) {
	window, _, truncated, err := s.nodeLogTailWindow(ctx, runID, nodeAddr, currentEpoch, tailLines)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var body []byte
	if len(window) > 0 {
		body = []byte(strings.Join(window, "\n") + "\n")
	}
	writeNodeLogs(w, body, truncated)
}

// nodeLogTailWindow collects the newest tailLines records across epochs, newest-first, and reports
// the newest epoch that actually contributed a read plus whether older records were dropped.
func (s *Server) nodeLogTailWindow(ctx context.Context, runID, nodeAddr string, currentEpoch uint64, tailLines int) ([]string, uint64, bool, error) {
	initialCapacity := tailLines
	if initialCapacity > tailWindowInitialCapacity {
		initialCapacity = tailWindowInitialCapacity
	}
	window := make([]string, 0, initialCapacity)
	readRecords := 0
	var newestReadEpoch uint64
	stoppedEarly := false
	clipped := false

	for epoch := currentEpoch; epoch >= 1; epoch-- {
		// The shard is streamed, never buffered: only the newest tailLines records survive the
		// read, so a huge archive costs no more memory than a tiny one.
		shardLines, shardRecords, shardClipped, readErr := s.tailNodeLogShard(ctx, runID, nodeAddr, epoch, tailLines)
		if readErr != nil {
			if errors.Is(readErr, blob.ErrNotFound) {
				continue
			}
			return nil, 0, false, readErr
		}
		newestReadEpoch = epoch
		readRecords += shardRecords
		clipped = clipped || shardClipped
		window = append(append(make([]string, 0, len(shardLines)+len(window)), shardLines...), window...)
		if len(window) > tailLines {
			window = window[len(window)-tailLines:]
		}
		if len(window) >= tailLines {
			// Older epochs can only hold older records, so they need not be read at all.
			stoppedEarly = epoch > 1
			break
		}
	}

	// Truncation is reported only when content really was dropped: either a read shard contained
	// more records than the window holds, a retained record exceeded the per-record ceiling, or an
	// older shard still holds records.
	truncated := readRecords > len(window) || clipped
	if !truncated && stoppedEarly {
		truncated = s.hasNodeLogRecordsBefore(ctx, runID, nodeAddr, newestReadEpoch)
	}
	return window, newestReadEpoch, truncated, nil
}

// hasNodeLogRecordsBefore reports whether any archived shard strictly older than newestEpoch still
// holds records. Metadata is enough when it is readable; when it is not, the shard itself is read so
// truncation is only ever reported for a record that really exists.
func (s *Server) hasNodeLogRecordsBefore(ctx context.Context, runID, nodeAddr string, newestEpoch uint64) bool {
	for epoch := newestEpoch; epoch > 1; epoch-- {
		older := epoch - 1
		meta, statErr := s.cfg.BlobStore.Stat(ctx, runnerpkg.NodeLogBlobKey(runID, nodeAddr, older))
		if statErr == nil {
			if meta.SizeBytes > 0 {
				return true
			}
			continue
		}
		if errors.Is(statErr, blob.ErrNotFound) {
			continue
		}
		// Metadata is unavailable, so an unarchived shard would otherwise be indistinguishable from
		// an unreadable one. Read it: the header may only be set for omitted records. Only one
		// record has to be retained to answer the question, so the shard is still streamed.
		_, total, _, readErr := s.tailNodeLogShard(ctx, runID, nodeAddr, older, 1)
		if readErr != nil {
			continue
		}
		if total > 0 {
			return true
		}
	}
	return false
}

func (s *Server) handleResumeNode(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "run_id")
	nodeAddr := decodeNodeIDParam(r)
	var body struct {
		ResetQCRounds          *bool  `json:"reset_qc_rounds"`
		ExtraQCRounds          int    `json:"extra_qc_rounds"`
		Message                string `json:"message"`
		GuidanceID             string `json:"guidance_id"`
		ExpectedStatus         string `json:"expected_status"`
		ExpectedGeneration     uint64 `json:"expected_generation"`
		ExpectedControlVersion uint64 `json:"expected_control_version"`
		ExpectedRevision       uint64 `json:"expected_revision"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeOptionalSingleJSON(r.Body, &body); err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid json body: %v", err))
			return
		}
	}
	if body.ExtraQCRounds < 0 {
		writeJSONError(w, http.StatusBadRequest, "extra_qc_rounds must be >= 0")
		return
	}
	resp, err := s.resumeFailedNodeAndRecordBoard(r.Context(), runID, &run.ResumeFailedNodeReq{
		NodeAddr:               nodeAddr,
		ResetQCRounds:          body.ResetQCRounds,
		ExtraQCRounds:          body.ExtraQCRounds,
		Message:                body.Message,
		GuidanceID:             body.GuidanceID,
		ExpectedStatus:         body.ExpectedStatus,
		ExpectedGeneration:     body.ExpectedGeneration,
		ExpectedControlVersion: body.ExpectedControlVersion,
		ExpectedRevision:       body.ExpectedRevision,
	}, session.CallerSource{Kind: session.CallerKindHuman})
	if err != nil {
		writeResumeNodeError(w, err)
		return
	}
	if resp != nil && (resp.ErrorCode != "" || resp.StableCode != "") {
		writeResumeNodeError(w, run.DecodeResumeFailedNodeError(resp, nil))
		return
	}
	if resp != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"resumed":         true,
			"run_id":          resp.RunID,
			"node_addr":       resp.NodeAddr,
			"status":          resp.Status,
			"generation":      resp.Generation,
			"qc_round_budget": resp.QCRoundBudget,
			"checkpoint_ref":  resp.CheckpointRef,
			"guidance_id":     resp.GuidanceID,
		})
		return
	}
	writeJSON(w, http.StatusOK, resumeFallbackResponse(runID, nodeAddr))
}

var errResumeBoardPersist = errors.New("resume guidance board persistence failed")

func (s *Server) attachResumeBoardContext(
	ctx context.Context,
	runID string,
	req *run.ResumeFailedNodeReq,
	source session.CallerSource,
) (session.CallerSource, error) {
	if source.Kind == "" {
		source = session.CallerSource{Kind: session.CallerKindHuman}
	}
	source = source.Normalize()
	if req == nil {
		return source, nil
	}
	req.Source = source
	if strings.TrimSpace(req.Message) == "" {
		return source, nil
	}
	st, sum, err := s.reconcileNibResumeGuidanceFromBackend(ctx, runID, req.NodeAddr)
	if err != nil {
		return source, fmt.Errorf("%w: %w", errResumeBoardPersist, err)
	}
	if strings.TrimSpace(req.GuidanceID) == "" {
		if sum != nil && sum.Status != run.StatusFailed &&
			sum.ResumeGuidanceID != "" &&
			sum.ResumeGuidanceGeneration == sum.Generation &&
			strings.TrimSpace(sum.ResumeGuidanceMessage) == strings.TrimSpace(req.Message) {
			req.GuidanceID = sum.ResumeGuidanceID
		} else {
			req.GuidanceID = uuid.NewString()
		}
	}
	if st == nil {
		return source, nil
	}
	if len(req.BoardConversation) == 0 && len(st.Conversation) > 0 {
		req.BoardConversation = append([]session.ConversationEntry(nil), st.Conversation...)
	}
	next := st.NextTimelineSeq
	for _, entry := range st.Conversation {
		if entry.TimelineSeq > next {
			next = entry.TimelineSeq
		}
	}
	if next > req.BoardNextTimelineSeq {
		req.BoardNextTimelineSeq = next
	}
	return source, nil
}

func (s *Server) resumeFailedNodeAndRecordBoard(
	ctx context.Context,
	runID string,
	req *run.ResumeFailedNodeReq,
	source session.CallerSource,
) (*run.ResumeFailedNodeResp, error) {
	var err error
	source, err = s.attachResumeBoardContext(ctx, runID, req, source)
	if err != nil {
		return nil, err
	}
	resp, err := s.cfg.Backend.ResumeFailedNode(ctx, runID, req)
	if err != nil {
		return nil, err
	}
	if resp != nil && resp.Accepted && resp.ErrorCode == "" && resp.StableCode == "" && strings.TrimSpace(req.Message) != "" {
		nodeAddr := resp.NodeAddr
		if nodeAddr == "" {
			nodeAddr = req.NodeAddr
		}
		guidanceID := strings.TrimSpace(resp.GuidanceID)
		if guidanceID == "" {
			guidanceID = req.GuidanceID
		}
		if guidanceID == "" {
			guidanceID = uuid.NewString()
		}
		_, _, err := s.boardStore().appendInterjection(ctx, runID, nodeAddr, nibBoardAppendInput{
			ID:      guidanceID,
			Message: req.Message,
			Target:  sofasession.InterjectionTargetBoth,
			Epoch:   resp.Generation,
			Floor:   req.BoardNextTimelineSeq,
			Now:     s.cfg.Clock().UTC(),
			Source:  source,
		})
		if err != nil {
			return resp, fmt.Errorf("%w: %w", errResumeBoardPersist, err)
		}
		if resp.GuidanceID == "" {
			resp.GuidanceID = guidanceID
		}
	}
	return resp, nil
}

func writeResumeNodeError(w http.ResponseWriter, err error) {
	if status, opts, ok := classifyRunError(err); ok {
		writeRESTError(w, status, err.Error(), opts)
		return
	}
	writeJSONError(w, http.StatusInternalServerError, err.Error())
}

func resumeFallbackResponse(runID, nodeAddr string) map[string]any {
	return map[string]any{
		"resumed":         true,
		"run_id":          runID,
		"node_addr":       nodeAddr,
		"status":          run.StatusQueuedSlot,
		"generation":      uint64(0),
		"qc_round_budget": 0,
		"checkpoint_ref":  "",
	}
}

func (s *Server) handleForceSucceedNode(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "run_id")
	nodeAddr := decodeNodeIDParam(r)
	var body struct {
		Reason                    string `json:"reason"`
		AllowUnverifiedGatekeeper bool   `json:"allow_unverified_gatekeeper"`
		ExpectedCheckpointSHA     string `json:"expected_checkpoint_sha"`
		ExpectedGeneration        uint64 `json:"expected_generation"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeOptionalSingleJSON(r.Body, &body); err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid json body: %v", err))
			return
		}
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		writeJSONError(w, http.StatusBadRequest, "reason is required")
		return
	}
	resp, err := s.cfg.Backend.ForceSucceedNode(r.Context(), runID, &run.ForceSucceedNodeReq{
		NodeAddr:                  nodeAddr,
		Reason:                    reason,
		AllowUnverifiedGatekeeper: body.AllowUnverifiedGatekeeper,
		ExpectedCheckpointSHA:     strings.TrimSpace(body.ExpectedCheckpointSHA),
		ExpectedGeneration:        body.ExpectedGeneration,
		Source:                    session.CallerSource{Kind: session.CallerKindHuman},
	})
	if err != nil {
		writeForceSucceedNodeError(w, err)
		return
	}
	if resp != nil && (resp.ErrorCode != "" || resp.StableCode != "") {
		writeForceSucceedNodeError(w, run.DecodeForceSucceedNodeError(resp, nil))
		return
	}
	if resp == nil {
		resp = &run.ForceSucceedNodeResp{
			Succeeded:     true,
			ForceAccepted: true,
			RunID:         runID,
			NodeAddr:      nodeAddr,
			Status:        run.StatusSucceeded,
		}
	}
	outRunID := resp.RunID
	if outRunID == "" {
		outRunID = runID
	}
	outNodeAddr := resp.NodeAddr
	if outNodeAddr == "" {
		outNodeAddr = nodeAddr
	}
	awakened := resp.AwakenedDownstream
	if awakened == nil {
		awakened = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"succeeded":           resp.Succeeded,
		"pending":             resp.Pending,
		"force_accepted":      resp.ForceAccepted,
		"already_succeeded":   resp.AlreadySucceeded,
		"run_id":              outRunID,
		"node_addr":           outNodeAddr,
		"status":              resp.Status,
		"work_branch":         resp.WorkBranch,
		"commit_sha":          resp.CommitSHA,
		"awakened_downstream": awakened,
		"run_status":          resp.RunStatus,
		"checkpoint_seq":      resp.CheckpointSeq,
		"checkpoint_sha":      resp.CheckpointSHA,
		"gatekeeper_verified": resp.GatekeeperVerified,
	})
}

func writeForceSucceedNodeError(w http.ResponseWriter, err error) {
	if status, opts, ok := classifyRunError(err); ok {
		writeRESTError(w, status, err.Error(), opts)
		return
	}
	writeJSONError(w, http.StatusInternalServerError, err.Error())
}

func (s *Server) handleRerunNode(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "run_id")
	nodeAddr := decodeNodeIDParam(r)
	var body struct {
		Reason            string `json:"reason"`
		ClearConversation bool   `json:"clear_conversation"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeOptionalSingleJSON(r.Body, &body); err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid json body: %v", err))
			return
		}
	}
	resp, err := s.cfg.Backend.RerunNode(r.Context(), runID, &run.RerunNodeReq{
		NodeAddr:          nodeAddr,
		Reason:            body.Reason,
		ClearConversation: body.ClearConversation,
	})
	if err != nil {
		if errors.Is(err, run.ErrSystemPaused) {
			writeJSON(w, http.StatusConflict, systemPausedPayload(nil))
			return
		}
		decodeRunBackendError(w, err)
		return
	}
	if resp != nil && (resp.ErrorCode != "" || resp.StableCode != "") {
		msg := resp.ErrorMessage
		if msg == "" {
			msg = "system is globally paused"
		}
		writeRunRespError(w, resp.ErrorCode, resp.StableCode, msg, resp.ErrorMeta, "system is globally paused")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// matchesSentinel reports whether err carries sentinel, tolerating transports (Dapr gRPC) that
// preserve only the message text of a remote Go error.
func matchesSentinel(err error, msg string, sentinel error) bool {
	return errors.Is(err, sentinel) || strings.Contains(msg, sentinel.Error())
}

// decodeBoardMessageError maps the NodeActor wake-matrix refusals onto REST contracts:
// missing run/node is 404, and a fail-closed state/decision refusal is 409 Conflict.
func decodeBoardMessageError(w http.ResponseWriter, err error) {
	msg := err.Error()
	switch {
	case matchesSentinel(err, msg, run.ErrRunNotFound), matchesSentinel(err, msg, run.ErrNodeNotFound):
		writeRESTError(w, http.StatusNotFound, err.Error(), restErrorOptions{Code: run.ErrCodeNotFound, Retryable: boolPtr(false)})
	case matchesSentinel(err, msg, sofasession.ErrInvalidInterjectionTarget):
		writeRESTError(w, http.StatusBadRequest, err.Error(), restErrorOptions{Code: run.ErrCodeInvalidInput, Retryable: boolPtr(false)})
	case matchesSentinel(err, msg, run.ErrInvalidState),
		matchesSentinel(err, msg, run.ErrInvalidDecision),
		matchesSentinel(err, msg, run.ErrInvalidInput),
		matchesSentinel(err, msg, run.ErrRunConflict):
		writeRESTError(w, http.StatusConflict, err.Error(), restErrorOptions{Code: run.ErrCodeInvalidState, Retryable: boolPtr(false)})
	default:
		writeJSONError(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *Server) handleListBoardMessages(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "run_id")
	nodeAddr := decodeNodeIDParam(r)

	runState, err := s.cfg.Backend.GetRunState(r.Context(), runID)
	if err != nil {
		decodeRunBackendError(w, err)
		return
	}
	sum := findNodeSummary(runState, nodeAddr)
	if sum == nil {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("node %q not found in run %q", nodeAddr, runID))
		return
	}
	canonical := sum.CanonicalAddress
	if canonical == "" {
		canonical = nodeAddr
	}
	if s.isNibBackedNode(sum) {
		if err := s.reconcileNibResumeGuidance(r.Context(), runID, canonical, sum); err != nil {
			writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("resume guidance board unavailable: %v", err))
			return
		}
		messages := s.boardStore().list(runID, canonical)
		if messages == nil {
			messages = []session.ConversationEntry{}
		}
		writeJSON(w, http.StatusOK, BoardConversationResponse{
			Conversation:               messages,
			PendingUnrepliedHumanCount: pendingHumanBoardCount(messages),
		})
		return
	}
	ns, err := s.cfg.Backend.GetNodeState(r.Context(), runID, canonical)
	if err != nil {
		if matchesSentinel(err, err.Error(), run.ErrNodeNotFound) {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		// The node exists in the run summary but its actor state is unreachable: the board
		// projection cannot be rendered right now, which is a retryable 503 rather than a 500.
		writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("node state unavailable: %v", err))
		return
	}
	// conversation is a required array; a nil slice would serialize as JSON null.
	conversation := ns.Conversation
	if conversation == nil {
		conversation = []session.ConversationEntry{}
	}
	writeJSON(w, http.StatusOK, BoardConversationResponse{
		Conversation:               conversation,
		PendingUnrepliedHumanCount: ns.PendingUnrepliedHumanCount,
	})
}

func (s *Server) handlePostBoardMessage(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "run_id")
	nodeAddr := decodeNodeIDParam(r)
	var req run.EnqueueInterjectionReq
	if err := decodeSingleJSON(r.Body, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid json body: %v", err))
		return
	}
	if strings.TrimSpace(req.Message) == "" {
		writeJSONError(w, http.StatusBadRequest, "message is required")
		return
	}
	target, err := sofasession.NormalizeInterjectionTarget(req.Target)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Target = target

	// Verify run & node exist before enqueueing on NodeActor.
	runState, err := s.getRunStateWithRetryOnMiss(r.Context(), runID, func(st *run.GetRunStateResp) bool {
		return findNodeSummary(st, nodeAddr) != nil
	})
	if err != nil {
		decodeRunBackendError(w, err)
		return
	}
	sum := findNodeSummary(runState, nodeAddr)
	if sum == nil {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("node %q not found in run %q", nodeAddr, runID))
		return
	}

	// RunPaused is derived server-side from RunState.ManualPaused; the client can never spoof it.
	req.RunPaused = runState.ManualPaused

	canonical := sum.CanonicalAddress
	if canonical == "" {
		canonical = nodeAddr
	}
	// A RunActor-owned trap gate (merge host, closed-PR worker) has no NodeActor card list, so the
	// node actor would happily queue the message. Refuse here instead: the gate must be answered
	// through the decision API before the node may be woken.
	if card, ok := s.pendingRunOwnedTrap(r.Context(), runID, canonical); ok {
		writeJSONError(w, http.StatusConflict, fmt.Sprintf(
			"%s: node %s has a pending %s trap decision %s that must be answered before posting a board message",
			run.ErrInvalidDecision.Error(), canonical, card.Kind, card.CardID))
		return
	}

	if s.isNibBackedNode(sum) {
		s.postNibBoardMessage(w, r, runID, canonical, sum, &req)
		return
	}

	resp, err := s.cfg.Backend.EnqueueInterjection(r.Context(), runID, canonical, &req)
	if err != nil {
		decodeBoardMessageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) postNibBoardMessage(
	w http.ResponseWriter,
	r *http.Request,
	runID, canonical string,
	sum *run.NodeRunSummary,
	req *run.EnqueueInterjectionReq,
) {
	epoch := sum.CurrentEpoch
	var taskResp *task.GetTaskResp
	if resp, apiErr := s.nibTaskAuthoritative(r.Context(), sum.TaskID, sum.Generation); apiErr == nil && resp != nil && resp.Found {
		if err := nibTaskTerminalError(resp); err != nil {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		taskResp = resp
		if resp.Generation != 0 {
			epoch = resp.Generation
		}
	}
	floor := maxCheckpointTimeline(s.loadNibCheckpointHistory(r.Context(), runID, canonical, sum.TaskID, taskResp))
	entry, st, err := s.boardStore().appendInterjection(r.Context(), runID, canonical, nibBoardAppendInput{
		ID:      req.ID,
		Message: req.Message,
		Target:  req.Target,
		Wait:    req.WaitForConfirmation,
		Epoch:   epoch,
		Floor:   floor,
		Now:     s.cfg.Clock().UTC(),
		Source:  req.Source,
	})
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("persist board message: %v", err))
		return
	}
	if taskResp != nil {
		// The durable board row is already persisted. A transient delivery failure is retried
		// server-side for this original message ID, while a browser or API replay with the same ID
		// is deduplicated downstream.
		if err := s.deliverNibBoardInterjection(r.Context(), sum.TaskID, taskResp, entry); err != nil {
			s.scheduleNibBoardDeliveryRetry(runID, canonical, sum.TaskID, taskResp, entry)
		}
	}
	writeJSON(w, http.StatusOK, run.EnqueueInterjectionResp{
		ID:                  entry.ID,
		Target:              entry.Target,
		WaitForConfirmation: req.WaitForConfirmation,
		Status:              run.InterjectionStatusPending,
		QueuedCount:         len(st.Interjections),
		Epoch:               entry.Epoch,
	})
}

// decisionFanOutLimit caps concurrent RunActor decision reads so a wide board never opens hundreds
// of Dapr gRPC calls at once.
const decisionFanOutLimit = 8

// taskStateFanOutLimit caps concurrent nib/client GetTask refreshes during a run state projection.
const taskStateFanOutLimit = 8

// runStatusCanOwnPendingDecision reports whether a run may still park a pending decision card.
// Terminal runs (SUCCEEDED/FAILED/DELETED) can only hold stale cards, so badge queries skip them.
func runStatusCanOwnPendingDecision(status run.RunStatus) bool {
	switch status {
	case run.RunStatusRunning, run.RunStatusWaitingHuman, run.RunStatusPausing, run.RunStatusPaused:
		return true
	default:
		return false
	}
}

const (
	decisionPriorityP0 = "P0"
	decisionPriorityP1 = "P1"
	decisionPriorityP2 = "P2"
	// decisionBlockingSampleLimit bounds the number of downstream node addresses echoed per card.
	decisionBlockingSampleLimit = 4
	// decisionWidgetTicketPrefix namespaces widget tickets away from artifact preview tickets so the
	// two scopes are cryptographically non-interchangeable.
	decisionWidgetTicketPrefix = "decision-widget:"
)

// decisionCardView is the server-side read model shipped to the decision board. It embeds the frozen
// 080a card and adds topology-derived triage fields the Actor state must never store.
type decisionCardView struct {
	run.DecisionCard
	Namespace     string   `json:"namespace,omitempty"`
	Priority      string   `json:"priority"`
	BlockingCount int      `json:"blocking_count"`
	BlockingNodes []string `json:"blocking_nodes,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// decisionTopology is the forward-adjacency graph of one Run, including the implicit
// `dynamic_worker child -> parent` aggregation edge that makes a stalled shard's merge impact
// visible.
type decisionTopology struct {
	byAddr         map[string]run.NodeRunSummary
	dependents     map[string][]string
	expandedParent map[string]bool
}

func buildDecisionTopology(st *run.GetRunStateResp) *decisionTopology {
	top := &decisionTopology{
		byAddr:         make(map[string]run.NodeRunSummary),
		dependents:     make(map[string][]string),
		expandedParent: make(map[string]bool),
	}
	if st == nil {
		return top
	}
	for _, n := range st.Nodes {
		addr := n.CanonicalAddress
		if addr == "" {
			addr = n.Address
		}
		if addr == "" {
			continue
		}
		top.byAddr[addr] = n
		if n.ParentDynamicAddr != "" {
			// The parent placeholder is the only address declared consumers (such as merge hosts)
			// depend on, so the aggregation edge is what makes a shard's blast radius transitive.
			top.expandedParent[n.ParentDynamicAddr] = true
			top.dependents[addr] = append(top.dependents[addr], n.ParentDynamicAddr)
		}
		for _, dep := range n.DependsOn {
			top.dependents[dep] = append(top.dependents[dep], addr)
		}
	}
	for addr := range top.dependents {
		sort.Strings(top.dependents[addr])
	}
	return top
}

func isTrapDecisionKind(kind run.DecisionCardKind) bool {
	return kind == run.DecisionKindTrapHuman || kind == run.DecisionKindTrapPRClosed
}

// mergeUpstreamSettled reports whether an upstream node can no longer hold the merge host open.
func mergeUpstreamSettled(status run.NodeStatus) bool {
	switch status {
	case run.StatusSucceeded, run.StatusFailed, run.StatusFallbackTriggered:
		return true
	default:
		return false
	}
}

// decideBlastRadius BFS-walks downstream from start, counting real nodes that have not succeeded.
// An expanded dynamic_worker placeholder is traversed but not counted, so a single stalled shard is
// not double-counted through its own parent shell.
func (t *decisionTopology) decideBlastRadius(start string) (int, []string, bool) {
	if start == "" {
		return 0, nil, false
	}
	visited := map[string]bool{start: true}
	queue := []string{start}
	blocking := make([]string, 0, 4)
	count := 0
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range t.dependents[cur] {
			if visited[next] {
				continue
			}
			visited[next] = true
			if sum, ok := t.byAddr[next]; ok {
				placeholder := sum.Kind == "dynamic_worker" && t.expandedParent[next]
				if !placeholder && sum.Status != run.StatusSucceeded {
					count++
					blocking = append(blocking, next)
				}
			}
			queue = append(queue, next)
		}
	}
	soleBlocker := t.soleBlockerOfMerge(start, visited)
	sort.Strings(blocking)
	if len(blocking) > decisionBlockingSampleLimit {
		blocking = blocking[:decisionBlockingSampleLimit]
	}
	return count, blocking, soleBlocker
}

// soleBlockerOfMerge reports whether a reachable merge host is parked only on this card's chain.
func (t *decisionTopology) soleBlockerOfMerge(start string, visited map[string]bool) bool {
	for addr := range visited {
		if addr == start {
			continue
		}
		sum, ok := t.byAddr[addr]
		if !ok || sum.Kind != "merge" {
			continue
		}
		chainBlocker := false
		otherPending := false
		for _, dep := range sum.DependsOn {
			depSum, exists := t.byAddr[dep]
			pending := !exists || !mergeUpstreamSettled(depSum.Status)
			if visited[dep] && pending {
				chainBlocker = true
				continue
			}
			if pending {
				otherPending = true
				break
			}
		}
		if chainBlocker && !otherPending {
			return true
		}
	}
	return false
}

func (t *decisionTopology) priorityFor(card run.DecisionCard, blocking int, soleBlocker bool) string {
	if isTrapDecisionKind(card.Kind) || soleBlocker || blocking >= 3 {
		return decisionPriorityP0
	}
	if blocking >= 1 || card.Category == session.DecisionCategorySecurity ||
		card.Category == session.DecisionCategoryArchitecture {
		return decisionPriorityP1
	}
	return decisionPriorityP2
}

func (t *decisionTopology) view(card run.DecisionCard, st *run.GetRunStateResp, excludeWidgets bool) decisionCardView {
	if card.Category == "" && isTrapDecisionKind(card.Kind) {
		card.Category = session.DecisionCategoryReleaseGate
	}
	if card.WidgetHTML != "" {
		card.HasWidget = true
	}
	// An offloaded widget must never ride the JSON board; the UI loads it through a ticket instead.
	if excludeWidgets || card.WidgetBlobKey != "" {
		card.WidgetHTML = ""
	}
	blockingCount, blockingNodes, soleBlocker := t.decideBlastRadius(card.NodeAddr)
	namespace := ""
	if st != nil {
		namespace = st.Namespace
	}
	if namespace == "" {
		namespace = run.DefaultNamespace
	}
	return decisionCardView{
		DecisionCard:  card,
		Namespace:     namespace,
		Priority:      t.priorityFor(card, blockingCount, soleBlocker),
		BlockingCount: blockingCount,
		BlockingNodes: blockingNodes,
	}
}

func decisionPriorityRank(priority string) int {
	switch priority {
	case decisionPriorityP0:
		return 0
	case decisionPriorityP1:
		return 1
	default:
		return 2
	}
}

func decisionCardMatchesFilters(view decisionCardView, namespace string, category session.DecisionCategory, tag, priority, status string) bool {
	if status != "" && view.Status != run.DecisionCardStatus(status) {
		return false
	}
	if namespace != "" && view.Namespace != namespace {
		return false
	}
	if category != "" && view.Category != category {
		return false
	}
	if priority != "" && view.Priority != priority {
		return false
	}
	if tag != "" {
		found := false
		for _, candidate := range view.Tags {
			if strings.EqualFold(candidate, tag) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func queryAlias(q url.Values, primary, alias string) string {
	if v := strings.TrimSpace(q.Get(primary)); v != "" {
		return v
	}
	return strings.TrimSpace(q.Get(alias))
}

// decisionQuery is the transport-neutral form of a decision-list read, shared by the REST handler
// and the MCP read-only tools.
type decisionQuery struct {
	RunID          string
	Status         run.DecisionCardStatus
	Namespace      string
	Category       session.DecisionCategory
	Tag            string
	Priority       string
	ExcludeWidgets bool
}

func (s *Server) handleListDecisions(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	countOnly := strings.EqualFold(strings.TrimSpace(q.Get("count_only")), "true")
	query := decisionQuery{
		RunID:          queryAlias(q, "run_id", "run"),
		Status:         run.DecisionCardStatus(strings.ToUpper(strings.TrimSpace(q.Get("status")))),
		Namespace:      strings.TrimSpace(q.Get("namespace")),
		Category:       session.DecisionCategory(strings.TrimSpace(q.Get("category"))),
		Tag:            strings.TrimSpace(q.Get("tag")),
		Priority:       strings.ToUpper(strings.TrimSpace(q.Get("priority"))),
		ExcludeWidgets: strings.EqualFold(strings.TrimSpace(q.Get("exclude_widgets")), "true"),
	}

	views, fanOutErr := s.buildDecisionViews(r.Context(), query)
	if fanOutErr != nil {
		if apiErr := nibProxyAPIError(fanOutErr); apiErr != nil {
			writeJSON(w, apiErr.Status, apiErr.Payload)
			return
		}
		// A run-scoped read keeps its 404/500 disambiguation; an unscoped sweep has no single run
		// to blame, so it must still surface the backend failure instead of masquerading as an
		// empty result set.
		if query.RunID != "" {
			decodeRunBackendError(w, fanOutErr)
			return
		}
		writeJSONError(w, http.StatusInternalServerError, fanOutErr.Error())
		return
	}
	if countOnly {
		writeJSON(w, http.StatusOK, map[string]any{"count": len(views)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"decisions": views})
}

// buildDecisionViews fans out over the runs that can own a matching card and returns the
// deterministically sorted, blast-radius enriched decision views.
func (s *Server) buildDecisionViews(ctx context.Context, query decisionQuery) ([]decisionCardView, error) {
	runIDFilter := query.RunID
	runIDs, err := s.decisionRunIDs(ctx, query)
	if err != nil {
		return nil, err
	}

	var (
		mu        sync.Mutex
		scopedErr error
		// Each slot is filled by the goroutine that owns that run, so fan-out completion order can
		// never leak into the response; the final deterministic sort happens after the barrier.
		perRun = make([][]decisionCardView, len(runIDs))
	)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(decisionFanOutLimit)
	for i, rid := range runIDs {
		i, rid := i, rid
		g.Go(func() error {
			cards, runErr := s.decisionsForRun(gctx, rid, query, runIDFilter != "")
			if runErr != nil {
				if runIDFilter != "" {
					mu.Lock()
					scopedErr = runErr
					mu.Unlock()
				}
				return nil
			}
			perRun[i] = cards
			return nil
		})
	}
	_ = g.Wait()

	views := make([]decisionCardView, 0)
	for i := range perRun {
		views = append(views, perRun[i]...)
	}
	sortDecisionViews(views)

	mu.Lock()
	fanOutErr := scopedErr
	mu.Unlock()
	if runIDFilter != "" && fanOutErr != nil {
		return nil, fanOutErr
	}
	return views, nil
}

// decisionRunIDs selects the runs a decision query fans out over. A pending-badge query only cares
// about runs that can still own a pending card, so terminal runs are skipped before fan-out.
func (s *Server) decisionRunIDs(ctx context.Context, query decisionQuery) ([]string, error) {
	if query.RunID != "" {
		return []string{query.RunID}, nil
	}
	runIDs := make([]string, 0)
	seen := make(map[string]struct{})
	if s.nibProxy().hasClient() {
		ids, apiErr := s.nibProxy().decisionRunIDs(ctx, query.Status)
		if apiErr != nil {
			return nil, wrapNibProxyError(apiErr)
		}
		for _, runID := range ids {
			runIDs = appendUniqueDecisionRunID(seen, runIDs, runID)
		}
		return runIDs, nil
	}
	if s.cfg.Backend == nil {
		return runIDs, nil
	}
	listResp, err := s.cfg.Backend.ListRuns(ctx, &run.ListRunsReq{})
	if err != nil {
		return nil, err
	}
	if listResp == nil {
		return runIDs, nil
	}
	pruneInactive := query.Status == run.DecisionStatusPending
	for _, rs := range listResp.Runs {
		if rs.Status == run.RunStatusDeleted {
			continue
		}
		if pruneInactive && !runStatusCanOwnPendingDecision(rs.Status) {
			continue
		}
		runIDs = appendUniqueDecisionRunID(seen, runIDs, rs.RunID)
	}
	return runIDs, nil
}

func appendUniqueDecisionRunID(seen map[string]struct{}, runIDs []string, raw string) []string {
	runID := strings.TrimSpace(raw)
	if runID == "" {
		return runIDs
	}
	if _, ok := seen[runID]; ok {
		return runIDs
	}
	seen[runID] = struct{}{}
	return append(runIDs, runID)
}

// decisionsForRun loads one run's decisions and enriches them from a single run-state read. A
// run-scoped query surfaces lookup failures; an unscoped sweep degrades to the decisions it has.
func (s *Server) decisionsForRun(ctx context.Context, rid string, query decisionQuery, runScoped bool) ([]decisionCardView, error) {
	cards, rawNib, viaNib, err := s.decisionCardsForRun(ctx, rid, query.Status, runScoped)
	if err != nil {
		return nil, err
	}
	var st *run.GetRunStateResp
	var stateErr error
	if s.cfg.Backend != nil {
		// Exactly one run-state read per run keeps blast-radius enrichment at O(runs + nodes)
		// instead of an N+1 `GetNodeState` sweep per card.
		st, stateErr = s.cfg.Backend.GetRunState(ctx, rid)
	}
	if stateErr != nil {
		if runScoped {
			return nil, stateErr
		}
		st = nil
	}
	if viaNib && !runScoped && !decisionRunVisibleForNib(st, query.Status, stateErr) {
		return nil, nil
	}
	if viaNib {
		cards = s.enrichNibDecisionCardsFromRaw(ctx, rid, rawNib, st)
	}
	rawByID := make(map[string]nibclient.Decision, len(rawNib))
	for _, raw := range rawNib {
		rawByID[raw.ID] = raw
	}
	top := buildDecisionTopology(st)
	nodeStatusCache := make(map[string]run.NodeStatus)
	views := make([]decisionCardView, 0, len(cards))
	for _, card := range cards {
		card, skip := s.prepareDecisionCardForRun(ctx, rid, st, card, rawByID, query.Status, nodeStatusCache)
		if skip {
			continue
		}
		if query.Status != "" && card.Status != query.Status {
			continue
		}
		view := top.view(card, st, query.ExcludeWidgets)
		if !decisionCardMatchesFilters(view, query.Namespace, query.Category, query.Tag, query.Priority, "") {
			continue
		}
		views = append(views, view)
	}
	return views, nil
}

func (s *Server) prepareDecisionCardForRun(
	ctx context.Context,
	rid string,
	st *run.GetRunStateResp,
	card run.DecisionCard,
	rawByID map[string]nibclient.Decision,
	status run.DecisionCardStatus,
	nodeStatusCache map[string]run.NodeStatus,
) (run.DecisionCard, bool) {
	taskWaiting := false
	if raw, ok := rawByID[card.CardID]; ok && card.Status == run.DecisionStatusPending {
		switch s.nibTaskDecisionStateForCard(ctx, raw, card.CardID) {
		case nibTaskDecisionWaiting:
			if nibTaskOwnershipSuperseded(raw, st, card) {
				card = markDecisionCardInvalidated(card)
			} else {
				taskWaiting = true
			}
		case nibTaskDecisionStale:
			card = markDecisionCardInvalidated(card)
		}
	}
	var nodeStatus run.NodeStatus
	if !taskWaiting && decisionCardIsGhostPending(st, card) {
		nodeStatus = s.decisionCardNodeStateStatus(ctx, rid, st, card, nodeStatusCache)
	}
	if status == run.DecisionStatusPending {
		return card, !taskWaiting && decisionCardIsGhostPendingWithNodeStatus(st, card, nodeStatus)
	}
	if !taskWaiting {
		if normalized, ghost := normalizeDecisionCardForRunWithNodeStatus(st, card, nodeStatus); ghost {
			card = normalized
		}
	}
	return card, false
}

// decisionRunVisibleForNib applies the legacy deleted/inactive run visibility rules to unscoped
// nib decision listings using the run state the panel already reads. Unavailable run state is
// degraded rather than hiding cards; an absent run behaves like a deleted one.
func decisionRunVisibleForNib(
	st *run.GetRunStateResp,
	status run.DecisionCardStatus,
	stateErr error,
) bool {
	if stateErr != nil {
		return !errors.Is(stateErr, run.ErrRunNotFound)
	}
	if st == nil {
		return true
	}
	if st.Status == run.RunStatusDeleted {
		return false
	}
	if status == run.DecisionStatusPending && !runStatusCanOwnPendingDecision(st.Status) {
		return false
	}
	return true
}

func (s *Server) decisionCardsForRun(
	ctx context.Context,
	runID string,
	status run.DecisionCardStatus,
	runScoped bool,
) ([]run.DecisionCard, []nibclient.Decision, bool, error) {
	nibCards, viaNib, apiErr := s.nibProxy().decisionCards(ctx, runID, status)
	if apiErr != nil {
		return nil, nil, viaNib, wrapNibProxyError(apiErr)
	}
	if viaNib {
		return nil, nibCards, true, nil
	}
	if s.cfg.Backend == nil {
		return nil, nil, false, nil
	}
	resp, err := s.cfg.Backend.ListDecisions(ctx, runID, &run.ListDecisionsReq{Status: status})
	if err != nil {
		if runScoped {
			return nil, nil, false, err
		}
		return nil, nil, false, nil
	}
	if resp == nil {
		return nil, nil, false, nil
	}
	return resp.Decisions, nil, false, nil
}

func sortDecisionViews(views []decisionCardView) {
	sort.SliceStable(views, func(i, j int) bool {
		li, lj := decisionPriorityRank(views[i].Priority), decisionPriorityRank(views[j].Priority)
		if li != lj {
			return li < lj
		}
		if views[i].BlockingCount != views[j].BlockingCount {
			return views[i].BlockingCount > views[j].BlockingCount
		}
		if !views[i].CreatedAt.Equal(views[j].CreatedAt) {
			return views[i].CreatedAt.Before(views[j].CreatedAt)
		}
		return views[i].CardID < views[j].CardID
	})
}

func (s *Server) handleRespondDecision(w http.ResponseWriter, r *http.Request) {
	cardID := chi.URLParam(r, "id")
	var body struct {
		RunID              string                        `json:"run_id,omitempty"`
		NodeAddr           string                        `json:"node_addr,omitempty"`
		SelectedOption     string                        `json:"selected_option,omitempty"`
		AnswerText         string                        `json:"answer_text,omitempty"`
		Answers            map[string]run.DecisionAnswer `json:"answers,omitempty"`
		GrantWritablePaths []string                      `json:"grant_writable_paths,omitempty"`
	}
	if err := decodeStrictSingleJSON(r.Body, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid json body: %v", err))
		return
	}

	runID := strings.TrimSpace(body.RunID)
	nodeAddr := strings.TrimSpace(body.NodeAddr)
	if runID == "" || nodeAddr == "" {
		foundRun, foundNode, found, err := s.locateDecisionOwner(r.Context(), cardID)
		if err != nil {
			if apiErr := nibProxyAPIError(err); apiErr != nil {
				writeJSON(w, apiErr.Status, apiErr.Payload)
				return
			}
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !found {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("decision %q not found", cardID))
			return
		}
		if runID != "" && runID != foundRun {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("decision %q not found", cardID))
			return
		}
		if nodeAddr != "" && nodeAddr != foundNode && !s.nibProxy().hasClient() {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("decision %q not found", cardID))
			return
		}
		if runID == "" {
			runID = foundRun
		}
		if nodeAddr == "" {
			nodeAddr = foundNode
		}
	}

	resolution, err := s.RespondDecision(r.Context(), RespondDecisionRequest{
		RunID:              runID,
		NodeAddr:           nodeAddr,
		CardID:             cardID,
		SelectedOption:     body.SelectedOption,
		AnswerText:         body.AnswerText,
		Answers:            body.Answers,
		GrantWritablePaths: body.GrantWritablePaths,
	})
	if err != nil {
		writeDecisionResponseError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resolution.Payload)
}

// writeDecisionResponseError maps a decision write failure onto its REST status.
func writeDecisionResponseError(w http.ResponseWriter, err error) {
	if apiErr := nibProxyAPIError(err); apiErr != nil {
		writeJSON(w, apiErr.Status, apiErr.Payload)
		return
	}
	switch {
	case errors.Is(err, run.ErrInvalidDecision):
		switch {
		case invalidDecisionIsNotFound(err):
			writeJSONError(w, http.StatusNotFound, err.Error())
		case invalidDecisionIsValidation(err):
			// Malformed or unsatisfiable answers are the caller's fault, not a conflict with
			// concurrent state, so they must surface as 400 rather than 409.
			writeJSONError(w, http.StatusBadRequest, err.Error())
		default:
			writeJSONError(w, http.StatusConflict, err.Error())
		}
	case errors.Is(err, run.ErrRunNotFound), errors.Is(err, run.ErrNodeNotFound):
		writeJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, run.ErrRunConflict):
		writeJSONError(w, http.StatusConflict, err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, err.Error())
	}
}

// DecisionTarget identifies which Actor owns the card that a decision answer addressed.
type DecisionTarget string

const (
	// DecisionTargetNode is a card parked on a NodeActor.
	DecisionTargetNode DecisionTarget = "node"
	// DecisionTargetRunTrap is a card owned by the RunActor (merge hosts and closed-PR workers).
	DecisionTargetRunTrap DecisionTarget = "run_trap"
)

// RespondDecisionRequest is the transport-neutral decision answer shape shared by the REST handler
// and (in slice 117) the MCP tool surface.
type RespondDecisionRequest struct {
	RunID              string
	NodeAddr           string
	CardID             string
	SelectedOption     string
	AnswerText         string
	Answers            map[string]run.DecisionAnswer
	GrantWritablePaths []string
	// Source is the trusted caller provenance forwarded to the owning Actor.
	Source session.CallerSource
	// cumulativeGrantedWritablePaths captures the actor's accumulated grants after a grant
	// succeeded so the nib answer embeds the full cumulative set (Issue #167).
	cumulativeGrantedWritablePaths []string
}

// DecisionResolution reports which Actor resolved the card and the payload to project back.
type DecisionResolution struct {
	RunID    string
	NodeAddr string
	Target   DecisionTarget
	Payload  any
}

// RespondDecision routes one human answer to the Actor that actually owns the card. Trap cards
// parked on a merge host have no NodeActor, so probing the RunActor's trap projection first is what
// keeps the REST decision center and the MCP tool surface from mis-routing a merge gate.
func (s *Server) RespondDecision(ctx context.Context, req RespondDecisionRequest) (*DecisionResolution, error) {
	runID := strings.TrimSpace(req.RunID)
	nodeAddr := strings.TrimSpace(req.NodeAddr)
	cardID := strings.TrimSpace(req.CardID)
	if runID == "" || nodeAddr == "" || cardID == "" {
		return nil, fmt.Errorf("%w: run_id, node_addr and card_id are required", run.ErrInvalidDecision)
	}

	if resolution, handled, err := s.answerNibDecision(ctx, req); handled {
		return resolution, err
	}

	if s.runTrapOwnsCard(ctx, runID, nodeAddr, cardID) {
		if len(req.GrantWritablePaths) > 0 {
			return nil, wrapNibProxyError(badRequestAPIError("trap decision cards do not accept writable path grants"))
		}
		resp, err := s.cfg.Backend.SubmitTrapDecision(ctx, runID, &run.SubmitTrapDecisionReq{
			CardID:         cardID,
			SelectedOption: req.SelectedOption,
			AnswerText:     req.AnswerText,
			Source:         req.Source.Normalize(),
		})
		if err != nil {
			return nil, err
		}
		s.invalidateRunCache(runID)
		return &DecisionResolution{RunID: runID, NodeAddr: nodeAddr, Target: DecisionTargetRunTrap, Payload: resp}, nil
	}

	runPaused := false
	if st, err := s.cfg.Backend.GetRunState(ctx, runID); err == nil && st != nil {
		runPaused = st.ManualPaused || st.Status == run.RunStatusPaused || st.Status == run.RunStatusPausing
	}
	normalizedGrants, err := sofasession.ValidateWritablePathGrant(req.GrantWritablePaths)
	if err != nil {
		return nil, wrapNibProxyError(badRequestAPIError(err.Error()))
	}
	resp, err := s.cfg.Backend.SubmitDecision(ctx, runID, nodeAddr, &run.SubmitDecisionReq{
		CardID:             cardID,
		SelectedOption:     req.SelectedOption,
		AnswerText:         req.AnswerText,
		Answers:            req.Answers,
		GrantWritablePaths: normalizedGrants,
		RunPaused:          runPaused,
		Source:             req.Source.Normalize(),
	})
	if err != nil {
		return nil, err
	}
	s.invalidateRunCache(runID)
	if resp != nil && resp.Accepted && resp.AutoResumed {
		s.publishNodeStatus(runID, nodeAddr, resp.Status, resp.Epoch)
	}
	return &DecisionResolution{RunID: runID, NodeAddr: nodeAddr, Target: DecisionTargetNode, Payload: resp}, nil
}

// answerNibDecision routes Decision Center answers through nib/client whenever a nib client is
// configured. A nib 404 is authoritative and is never masked by the legacy backend.
func (s *Server) answerNibDecision(ctx context.Context, req RespondDecisionRequest) (*DecisionResolution, bool, error) {
	proxy := s.nibProxy()
	if !proxy.hasClient() {
		return nil, false, nil
	}
	decision, found, apiErr := proxy.findDecision(ctx, req.CardID, req.RunID)
	if apiErr != nil {
		return nil, true, wrapNibProxyError(apiErr)
	}
	if !found || decision == nil {
		return nil, true, wrapNibProxyError(decisionNotFoundAPIError())
	}
	var st *run.GetRunStateResp
	if s.cfg.Backend != nil && strings.TrimSpace(decision.OwnerRef.ID) != "" {
		state, err := s.cfg.Backend.GetRunState(ctx, decision.OwnerRef.ID)
		if err == nil {
			st = state
		} else if errors.Is(err, run.ErrRunNotFound) {
			return nil, true, run.ErrRunNotFound
		}
	}
	if err := verifyNibDecisionTarget(*decision, req.RunID, req.NodeAddr, st); err != nil {
		return nil, true, err
	}
	if err := validateNibDecisionPreconditions(*decision, st); err != nil {
		return nil, true, err
	}
	proxy.invalidateTask(decision.TaskID)
	cache := newNibCardMetadataCache()
	card, err := s.enrichNibDecisionCardFromRawStrict(ctx, decision.OwnerRef.ID, *decision, st, cache)
	if err != nil {
		return nil, true, err
	}
	if card.Status != run.DecisionStatusPending {
		return nil, true, fmt.Errorf(
			"%w: decision card %q has status %s, expected PENDING",
			run.ErrInvalidDecision, card.CardID, card.Status,
		)
	}
	if err := validateNibDecisionResponse(card, req); err != nil {
		return nil, true, wrapNibProxyError(badRequestAPIError(err.Error()))
	}
	if err := s.applyNibDecisionWritablePaths(ctx, card, *decision, st, &req); err != nil {
		return nil, true, err
	}
	resp, apiErr := proxy.submitDecisionAnswer(ctx, *decision, card, req)
	if apiErr != nil {
		return nil, true, wrapNibProxyError(apiErr)
	}
	if resp == nil {
		return nil, true, wrapNibProxyError(&apiError{
			Status:  http.StatusBadGateway,
			Payload: errorPayload("nib decision answer returned an empty response"),
		})
	}
	resolved := resp.Decision
	fillNibDecisionDefaults(&resolved, *decision)
	answered := s.enrichNibDecisionCardFromRaw(ctx, resolved.OwnerRef.ID, resolved, st, cache)
	if answered.RunID == "" {
		answered.RunID = card.RunID
	}
	if answered.NodeAddr == "" {
		answered.NodeAddr = card.NodeAddr
	}
	autoResumed := false
	var resumedStatus nibmodel.TaskStatus
	if taskID := strings.TrimSpace(resolved.TaskID); taskID != "" {
		autoResumed, resumedStatus = s.admitAndResumeNibDecisionTask(
			ctx, proxy, taskID, resolved.ID, resolved.Generation, resolved.OwnerRef.ID, req.RunID, resp.Accepted,
		)
		proxy.invalidateTask(taskID)
	}
	resolution := buildNibDecisionResolution(ctx, proxy, resolved, answered, req, st, resp.Accepted, autoResumed, resumedStatus)
	s.publishNibDecisionTransition(resolution, req, *decision, autoResumed)
	return resolution, true, nil
}

func (s *Server) applyNibDecisionWritablePaths(
	ctx context.Context,
	card run.DecisionCard,
	decision nibclient.Decision,
	st *run.GetRunStateResp,
	req *RespondDecisionRequest,
) error {
	if len(req.GrantWritablePaths) > 0 {
		if isTrapDecisionCard(card, decision) {
			return wrapNibProxyError(badRequestAPIError("trap decision cards do not accept writable path grants"))
		}
		normalized, err := sofasession.ValidateWritablePathGrant(req.GrantWritablePaths)
		if err != nil {
			return wrapNibProxyError(badRequestAPIError(err.Error()))
		}
		return s.persistDecisionWritablePaths(ctx, decision, req, normalized)
	}
	if !isTrapDecisionCard(card, decision) {
		if grants := decisionCumulativeWritablePaths(decision, st); len(grants) > 0 {
			req.cumulativeGrantedWritablePaths = grants
		}
	}
	return nil
}

// isTrapDecisionCard reports whether a decision card belongs to a RunActor-owned trap rather than
// a task-bound worker request_decision card. Traps cannot carry writable path grants (Issue #167).
func isTrapDecisionCard(card run.DecisionCard, decision nibclient.Decision) bool {
	if strings.TrimSpace(decision.TaskID) == "" {
		return true
	}
	switch card.Kind {
	case run.DecisionKindTrapHuman, run.DecisionKindTrapPRClosed:
		return true
	}
	return strings.HasPrefix(string(card.Kind), "trap_")
}

// persistDecisionWritablePaths persists the operator's requested grants before the nib decision
// answer is saved, then records the actor's cumulative grant list on req for the answer payload.
func (s *Server) persistDecisionWritablePaths(
	ctx context.Context,
	decision nibclient.Decision,
	req *RespondDecisionRequest,
	normalized []string,
) error {
	if s.cfg.Backend == nil {
		return errors.New("server: backend is not configured")
	}
	grantBackend, ok := s.cfg.Backend.(WritablePathGrantBackend)
	if !ok {
		return errors.New("server: backend does not support writable-path grants")
	}
	resp, err := grantBackend.GrantNodeWritablePaths(ctx, decision.OwnerRef.ID, &run.GrantNodeWritablePathsReq{
		RunID:      decision.OwnerRef.ID,
		NodeAddr:   decision.OwnerRef.SubID,
		Paths:      normalized,
		GrantedBy:  string(req.Source.Normalize().Kind),
		DecisionID: decision.ID,
	})
	if err != nil {
		return err
	}
	if resp != nil {
		req.cumulativeGrantedWritablePaths = clonePreserveNil(resp.GrantedWritablePaths)
	}
	s.invalidateRunCache(decision.OwnerRef.ID)
	return nil
}

// decisionCumulativeWritablePaths returns the owning node's active-epoch temporary grants for a
// worker decision answer that adds no new grants. An ad-hoc grant made from the node panel while
// the worker waits for this decision must reach the resumed attempt even when the answer itself
// selects no additional paths.
func decisionCumulativeWritablePaths(decision nibclient.Decision, st *run.GetRunStateResp) []string {
	summary := findNodeSummary(st, decision.OwnerRef.SubID)
	if summary == nil || summary.CurrentEpoch == 0 {
		return nil
	}
	epoch, ok := workerDecisionCorrelationEpoch(decision.OwnerRef.CorrelationID)
	if !ok || epoch != summary.CurrentEpoch {
		return nil
	}
	return clonePreserveNil(summary.GrantedWritablePaths)
}

func workerDecisionCorrelationEpoch(correlationID string) (uint64, bool) {
	trimmed := strings.TrimSpace(correlationID)
	if !strings.HasPrefix(trimmed, "worker-epoch:") {
		return 0, false
	}
	epoch, err := strconv.ParseUint(strings.TrimPrefix(trimmed, "worker-epoch:"), 10, 64)
	if err != nil {
		return 0, false
	}
	return epoch, true
}

func fillNibDecisionDefaults(resolved *nibclient.Decision, decision nibclient.Decision) {
	if strings.TrimSpace(resolved.ID) == "" {
		*resolved = decision
	}
	if strings.TrimSpace(resolved.TaskID) == "" {
		resolved.TaskID = decision.TaskID
	}
	if resolved.Generation == 0 {
		resolved.Generation = decision.Generation
	}
	if resolved.OwnerRef == (nibmodel.OwnerRef{}) {
		resolved.OwnerRef = decision.OwnerRef
	}
}

// admitAndResumeNibDecisionTask resumes an answered nib task through the serialized Operator
// admission lease. The answer is already durable in nib, so a denied or unreadable admission gate
// keeps the task parked for the RunActor resume path instead of enqueueing work under a pause.
func (s *Server) admitAndResumeNibDecisionTask(
	ctx context.Context,
	proxy *nibProxy,
	taskID, decisionID string,
	generation uint64,
	ownerRunID, reqRunID string,
	accepted bool,
) (bool, nibmodel.TaskStatus) {
	if !accepted {
		return false, ""
	}
	resumeRunID := strings.TrimSpace(ownerRunID)
	if resumeRunID == "" {
		resumeRunID = strings.TrimSpace(reqRunID)
	}
	leaseID, admitted := s.beginDecisionResumeAdmission(ctx, resumeRunID)
	if !admitted {
		return false, ""
	}
	autoResumed, resumedStatus := proxy.resumeTaskAfterDecision(ctx, taskID, generation, decisionID)
	s.endDecisionResumeAdmission(ctx, leaseID)
	return autoResumed, resumedStatus
}

// publishNibDecisionTransition invalidates the cached run projection and, when a task decision
// auto-resumed the node, broadcasts the resulting node_status on sofa.run.events.
func (s *Server) publishNibDecisionTransition(
	resolution *DecisionResolution,
	req RespondDecisionRequest,
	decision nibclient.Decision,
	autoResumed bool,
) {
	if resolution == nil {
		return
	}
	runID := strings.TrimSpace(resolution.RunID)
	if runID == "" {
		runID = strings.TrimSpace(req.RunID)
	}
	if runID == "" {
		runID = strings.TrimSpace(decision.OwnerRef.ID)
	}
	if runID != "" {
		s.invalidateRunCache(runID)
	}
	if !autoResumed || runID == "" {
		return
	}
	payload, ok := resolution.Payload.(*run.SubmitDecisionResp)
	if !ok || payload == nil {
		return
	}
	nodeAddr := strings.TrimSpace(resolution.NodeAddr)
	if nodeAddr == "" {
		nodeAddr = strings.TrimSpace(req.NodeAddr)
	}
	s.publishNodeStatus(runID, nodeAddr, payload.Status, payload.Epoch)
}

func validateNibDecisionPreconditions(decision nibclient.Decision, st *run.GetRunStateResp) error {
	status := strings.ToUpper(strings.TrimSpace(decision.Status))
	if status != "" && status != string(run.DecisionStatusPending) {
		return fmt.Errorf("%w: decision card %q has status %s, expected PENDING",
			run.ErrInvalidDecision, decision.ID, status)
	}
	if st != nil && strings.TrimSpace(decision.TaskID) == "" &&
		(st.Status == run.RunStatusDeleting || st.Status == run.RunStatusDeleted) {
		return fmt.Errorf("%w: cannot answer a trap decision of a run in state %s",
			run.ErrRunConflict, st.Status)
	}
	return nil
}

func decisionNotFoundAPIError() *apiError {
	return &apiError{
		Status:  http.StatusNotFound,
		Payload: errorPayload("decision not found"),
	}
}

func verifyNibDecisionTarget(
	decision nibclient.Decision,
	runID, nodeAddr string,
	st *run.GetRunStateResp,
) error {
	if trimmed := strings.TrimSpace(runID); trimmed != "" && decision.OwnerRef.ID != trimmed {
		return wrapNibProxyError(decisionNotFoundAPIError())
	}
	nodeAddr = strings.TrimSpace(nodeAddr)
	if nodeAddr == "" {
		return nil
	}
	if st != nil {
		summary := findNodeSummary(st, nodeAddr)
		if summary == nil {
			return wrapNibProxyError(decisionNotFoundAPIError())
		}
		canonical := summary.CanonicalAddress
		if canonical == "" {
			canonical = summary.Address
		}
		if canonical != decision.OwnerRef.SubID {
			return wrapNibProxyError(decisionNotFoundAPIError())
		}
		return nil
	}
	if decision.OwnerRef.SubID == nodeAddr {
		return nil
	}
	return wrapNibProxyError(decisionNotFoundAPIError())
}

func nibDecisionTargetInScope(
	decision nibclient.Decision,
	runID, nodeAddr string,
	st *run.GetRunStateResp,
) bool {
	return verifyNibDecisionTarget(decision, runID, nodeAddr, st) == nil
}

func buildNibDecisionResolution(
	ctx context.Context,
	proxy *nibProxy,
	resolved nibclient.Decision,
	answered run.DecisionCard,
	req RespondDecisionRequest,
	st *run.GetRunStateResp,
	accepted bool,
	autoResumed bool,
	resumedStatus nibmodel.TaskStatus,
) *DecisionResolution {
	if strings.TrimSpace(resolved.TaskID) == "" {
		return buildNibTrapDecisionResolution(resolved, answered, req, st, accepted)
	}
	status := run.StatusWaitingHuman
	if autoResumed {
		if mapped, ok := nibTaskStatusToNodeStatus(resumedStatus); ok {
			status = mapped
		}
	} else if taskResp, apiErr := proxy.getTask(ctx, resolved.TaskID, resolved.Generation); apiErr == nil &&
		taskResp != nil && taskResp.Found {
		if mapped, ok := nibTaskStatusToNodeStatus(taskResp.Status); ok {
			status = mapped
		}
	}
	epoch := answered.Epoch
	if epoch == 0 && st != nil {
		if summary := findNodeSummary(st, answered.NodeAddr); summary != nil {
			epoch = summary.CurrentEpoch
		}
	}
	return &DecisionResolution{
		RunID:    answered.RunID,
		NodeAddr: answered.NodeAddr,
		Target:   DecisionTargetNode,
		Payload: &run.SubmitDecisionResp{
			Accepted:    accepted,
			Card:        &answered,
			Epoch:       epoch,
			Status:      status,
			AutoResumed: autoResumed,
		},
	}
}

func buildNibTrapDecisionResolution(
	resolved nibclient.Decision,
	answered run.DecisionCard,
	req RespondDecisionRequest,
	st *run.GetRunStateResp,
	accepted bool,
) *DecisionResolution {
	selected := answered.SelectedOption
	if selected == "" {
		selected = strings.TrimSpace(req.SelectedOption)
	}
	answerText := answered.AnswerText
	if answerText == "" {
		answerText = strings.TrimSpace(req.AnswerText)
	}
	trapAnswer := &run.TrapAnswer{
		CardID:         answered.CardID,
		TrapType:       answered.TrapType,
		TrapName:       answered.TrapName,
		SelectedOption: selected,
		AnswerText:     answerText,
		Outcome:        nibDecisionOutcome(resolved.Answer, selected),
		CommitSHA:      answered.CommitSHA,
		ArtifactIDs:    answered.ArtifactIDs,
		Epoch:          answered.Epoch,
	}
	if answered.AnsweredAt != nil {
		trapAnswer.AnsweredAt = *answered.AnsweredAt
	}
	var runStatus run.RunStatus
	if st != nil {
		runStatus = st.Status
	}
	return &DecisionResolution{
		RunID:    answered.RunID,
		NodeAddr: answered.NodeAddr,
		Target:   DecisionTargetRunTrap,
		Payload: &run.SubmitTrapDecisionResp{
			Accepted:   accepted,
			Card:       answered,
			TrapAnswer: trapAnswer,
			RunStatus:  runStatus,
		},
	}
}

type nibCardMetadataCache struct {
	nodeCards map[string][]run.DecisionCard
	trapCards map[string][]run.DecisionCard
}

func newNibCardMetadataCache() *nibCardMetadataCache {
	return &nibCardMetadataCache{
		nodeCards: make(map[string][]run.DecisionCard),
		trapCards: make(map[string][]run.DecisionCard),
	}
}

// enrichNibDecisionCardsFromRaw fills presentation-only fields that nib does not store using run,
// node, and scoped RunActor trap metadata reads, without ever adding or resolving decision
// membership outside nib.
func (s *Server) enrichNibDecisionCardsFromRaw(
	ctx context.Context,
	runID string,
	decisions []nibclient.Decision,
	st *run.GetRunStateResp,
) []run.DecisionCard {
	out := make([]run.DecisionCard, len(decisions))
	if len(decisions) == 0 {
		return out
	}
	cache := newNibCardMetadataCache()
	for i, decision := range decisions {
		out[i] = s.enrichNibDecisionCardFromRaw(ctx, runID, decision, st, cache)
	}
	return out
}

func (s *Server) enrichNibDecisionCardFromRaw(
	ctx context.Context,
	runID string,
	decision nibclient.Decision,
	st *run.GetRunStateResp,
	cache *nibCardMetadataCache,
) run.DecisionCard {
	card, _ := s.enrichNibDecisionCardFromRawStrict(ctx, runID, decision, st, cache)
	return card
}

func (s *Server) enrichNibDecisionCardFromRawStrict(
	ctx context.Context,
	runID string,
	decision nibclient.Decision,
	st *run.GetRunStateResp,
	cache *nibCardMetadataCache,
) (run.DecisionCard, error) {
	card := decisionCardFromNib(decision)
	runID = strings.TrimSpace(runID)
	if runID == "" {
		runID = strings.TrimSpace(decision.OwnerRef.ID)
	}
	if card.RunID == "" {
		card.RunID = runID
	}
	if s.cfg.Backend == nil || runID == "" {
		return s.normalizeNibDecisionCard(ctx, decision, card, st), nil
	}
	if cache == nil {
		cache = newNibCardMetadataCache()
	}
	return s.enrichNibDecisionCardCached(
		ctx, runID, decision, card, st, cache, nibDecisionNeedsRunTrapMetadata(decision),
	)
}

func (s *Server) enrichNibDecisionCardCached(
	ctx context.Context,
	runID string,
	decision nibclient.Decision,
	card run.DecisionCard,
	st *run.GetRunStateResp,
	cache *nibCardMetadataCache,
	allowRunTrapMetadata bool,
) (run.DecisionCard, error) {
	if st != nil {
		if meta, ok := matchDecisionCard(st.TrapDecisions, card.CardID); ok {
			return s.normalizeNibDecisionCard(
				ctx, decision, mergeDecisionCardMetadata(card, meta), st,
			), nil
		}
	}
	nodeAddr := strings.TrimSpace(card.NodeAddr)
	if nodeAddr == "" {
		return s.normalizeNibDecisionCard(ctx, decision, card, st), nil
	}
	metas, cached := cache.nodeCards[nodeAddr]
	if !cached {
		if ns, err := s.cfg.Backend.GetNodeState(ctx, runID, nodeAddr); err == nil && ns != nil {
			metas = ns.DecisionCards
		}
		cache.nodeCards[nodeAddr] = metas
	}
	if meta, ok := matchDecisionCard(metas, card.CardID); ok {
		return s.normalizeNibDecisionCard(
			ctx, decision, mergeDecisionCardMetadata(card, meta), st,
		), nil
	}
	if !allowRunTrapMetadata {
		return s.normalizeNibDecisionCard(ctx, decision, card, st), nil
	}
	trapMetas, cached := cache.trapCards[nodeAddr]
	if !cached {
		resp, err := s.cfg.Backend.ListDecisions(ctx, runID, &run.ListDecisionsReq{NodeAddr: nodeAddr})
		if err != nil {
			return card, fmt.Errorf("load RunActor trap metadata for %s: %w", card.CardID, err)
		}
		if resp != nil {
			trapMetas = resp.Decisions
		}
		cache.trapCards[nodeAddr] = trapMetas
	}
	if meta, ok := matchDecisionCard(trapMetas, card.CardID); ok {
		return s.normalizeNibDecisionCard(
			ctx, decision, mergeDecisionCardMetadata(card, meta), st,
		), nil
	}
	return s.normalizeNibDecisionCard(ctx, decision, card, st), nil
}

// runTrapOwnsCard reports whether cardID is one of the RunActor-owned trap cards parked for host.
// A lookup failure is treated as "not a trap card": the node path re-surfaces the same error.
func (s *Server) runTrapOwnsCard(ctx context.Context, runID, nodeAddr, cardID string) bool {
	resp, err := s.cfg.Backend.ListNodeTrapDecisions(ctx, runID, nodeAddr)
	if err != nil || resp == nil {
		return false
	}
	for _, card := range resp.Decisions {
		if card.CardID == cardID {
			return true
		}
	}
	return false
}

func invalidDecisionIsNotFound(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "unknown card")
}

func invalidDecisionIsValidation(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"exceeds",
		"unknown question",
		"not declared",
		"not a declared",
		"single-select",
		"single select",
		"single",
		"required",
		"cannot both",
		"too large",
		"byte limit",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func (s *Server) locateDecisionOwner(ctx context.Context, cardID string) (runID, nodeAddr string, found bool, err error) {
	if proxy := s.nibProxy(); proxy.hasClient() {
		decision, ok, apiErr := proxy.findDecision(ctx, cardID, "")
		if apiErr != nil {
			return "", "", false, wrapNibProxyError(apiErr)
		}
		if !ok || decision == nil {
			return "", "", false, nil
		}
		return decision.OwnerRef.ID, decision.OwnerRef.SubID, true, nil
	}
	if s.cfg.Backend == nil {
		return "", "", false, nil
	}
	listResp, err := s.cfg.Backend.ListRuns(ctx, &run.ListRunsReq{})
	if err != nil {
		return "", "", false, err
	}
	if listResp == nil {
		return "", "", false, nil
	}
	var fallbackRun, fallbackNode string
	for _, rs := range listResp.Runs {
		if rs.Status == run.RunStatusDeleted {
			continue
		}
		decResp, dErr := s.cfg.Backend.ListDecisions(ctx, rs.RunID, nil)
		if dErr != nil || decResp == nil {
			continue
		}
		for _, c := range decResp.Decisions {
			if c.CardID == cardID {
				if c.Status == run.DecisionStatusPending {
					return c.RunID, c.NodeAddr, true, nil
				}
				fallbackRun = c.RunID
				fallbackNode = c.NodeAddr
			}
		}
	}
	if fallbackRun != "" {
		return fallbackRun, fallbackNode, true, nil
	}
	return "", "", false, nil
}

// lookupDecisionCard resolves one card without sweeping every run. With a run and node address it
// performs at most one `GetRunState` plus one `GetNodeState`, which keeps deep links O(1) even for
// finished runs whose cards are no longer listed as pending.
func (s *Server) lookupDecisionCard(ctx context.Context, cardID, runID, nodeAddr string) (*decisionCardView, bool, error) {
	runID = strings.TrimSpace(runID)
	nodeAddr = strings.TrimSpace(nodeAddr)
	if proxy := s.nibProxy(); proxy.hasClient() {
		return s.lookupNibDecisionCard(ctx, proxy, cardID, runID, nodeAddr)
	}
	if s.cfg.Backend == nil {
		return nil, false, nil
	}
	if runID == "" {
		foundRun, foundNode, found, err := s.locateDecisionOwner(ctx, cardID)
		if err != nil || !found {
			return nil, false, err
		}
		return s.lookupDecisionCard(ctx, cardID, foundRun, foundNode)
	}
	return s.lookupDecisionCardInRun(ctx, cardID, runID, nodeAddr)
}

func (s *Server) lookupNibDecisionCard(
	ctx context.Context,
	proxy *nibProxy,
	cardID, runID, nodeAddr string,
) (*decisionCardView, bool, error) {
	decision, found, apiErr := proxy.findDecision(ctx, cardID, runID)
	if apiErr != nil {
		return nil, false, wrapNibProxyError(apiErr)
	}
	if !found || decision == nil {
		return nil, false, nil
	}
	effectiveRunID := strings.TrimSpace(runID)
	if effectiveRunID == "" {
		effectiveRunID = strings.TrimSpace(decision.OwnerRef.ID)
	}
	var st *run.GetRunStateResp
	if s.cfg.Backend != nil && effectiveRunID != "" {
		state, err := s.cfg.Backend.GetRunState(ctx, effectiveRunID)
		if err != nil {
			if errors.Is(err, run.ErrRunNotFound) {
				return nil, false, nil
			}
			return nil, false, err
		}
		st = state
	}
	if strings.TrimSpace(runID) == "" && st != nil && st.Status == run.RunStatusDeleted {
		return nil, false, nil
	}
	if !nibDecisionTargetInScope(*decision, effectiveRunID, nodeAddr, st) {
		return nil, false, nil
	}
	card := s.enrichNibDecisionCardFromRaw(ctx, effectiveRunID, *decision, st, nil)
	top := buildDecisionTopology(st)
	view := top.view(card, st, false)
	return &view, true, nil
}

func (s *Server) lookupDecisionCardInRun(ctx context.Context, cardID, runID, nodeAddr string) (*decisionCardView, bool, error) {
	st, stateErr := s.cfg.Backend.GetRunState(ctx, runID)
	if stateErr != nil && !errors.Is(stateErr, run.ErrRunNotFound) {
		return nil, false, stateErr
	}
	top := buildDecisionTopology(st)
	if st != nil {
		if card, ok := matchDecisionCard(st.TrapDecisions, cardID); ok {
			card, _ = normalizeDecisionCardForRun(st, card)
			view := top.view(card, st, false)
			return &view, true, nil
		}
		if nodeAddr == "" {
			return s.lookupListedDecision(ctx, cardID, runID, st, top)
		}
	}
	if nodeAddr != "" {
		if view, found, definitive, err := s.lookupNodeDecision(ctx, cardID, runID, nodeAddr, st, top); definitive || err != nil {
			return view, found, err
		}
	}
	if st == nil {
		return nil, false, nil
	}
	// The caller may not know the owning node, so fall back to a single run-scoped list read.
	return s.lookupListedDecision(ctx, cardID, runID, st, top)
}

// lookupNodeDecision resolves a card from one canonical node state. definitive reports that the
// node projection answered (including a missing node) and the run-scoped list must not be consulted.
func (s *Server) lookupNodeDecision(
	ctx context.Context,
	cardID, runID, nodeAddr string,
	st *run.GetRunStateResp,
	top *decisionTopology,
) (*decisionCardView, bool, bool, error) {
	// The deep-link query may carry either an alias or the canonical address; always key the
	// single node read on the canonical owner so aliases cannot 404 or read the wrong actor.
	if st != nil {
		summary := findNodeSummary(st, nodeAddr)
		if summary == nil {
			return nil, false, true, nil
		}
		if summary.CanonicalAddress != "" {
			nodeAddr = summary.CanonicalAddress
		}
	}
	nodeState, err := s.cfg.Backend.GetNodeState(ctx, runID, nodeAddr)
	if err != nil {
		if errors.Is(err, run.ErrNodeNotFound) || errors.Is(err, run.ErrRunNotFound) {
			return nil, false, true, nil
		}
		return nil, false, true, err
	}
	if nodeState == nil {
		return nil, false, false, nil
	}
	card, ok := matchDecisionCard(nodeState.DecisionCards, cardID)
	if !ok {
		return nil, false, false, nil
	}
	card, _ = normalizeDecisionCardForRun(st, card)
	view := top.view(card, st, false)
	return &view, true, true, nil
}

func (s *Server) lookupListedDecision(
	ctx context.Context,
	cardID, runID string,
	st *run.GetRunStateResp,
	top *decisionTopology,
) (*decisionCardView, bool, error) {
	decResp, err := s.cfg.Backend.ListDecisions(ctx, runID, nil)
	if err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if decResp == nil {
		return nil, false, nil
	}
	card, ok := matchDecisionCard(decResp.Decisions, cardID)
	if !ok {
		return nil, false, nil
	}
	card, _ = normalizeDecisionCardForRun(st, card)
	view := top.view(card, st, false)
	return &view, true, nil
}

func matchDecisionCard(cards []run.DecisionCard, cardID string) (run.DecisionCard, bool) {
	for _, card := range cards {
		if card.CardID == cardID {
			return card, true
		}
	}
	return run.DecisionCard{}, false
}

func (s *Server) handleGetDecision(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	cardID := chi.URLParam(r, "id")
	runID := queryAlias(q, "run_id", "run")
	nodeAddr := queryAlias(q, "node_addr", "node")
	excludeWidgets := strings.EqualFold(strings.TrimSpace(q.Get("exclude_widgets")), "true")

	view, found, err := s.lookupDecisionCard(r.Context(), cardID, runID, nodeAddr)
	if err != nil {
		if apiErr := nibProxyAPIError(err); apiErr != nil {
			writeJSON(w, apiErr.Status, apiErr.Payload)
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !found || view == nil {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("decision %q not found", cardID))
		return
	}
	if excludeWidgets {
		view.WidgetHTML = ""
	}
	writeJSON(w, http.StatusOK, view)
}

// decisionWidgetCard resolves the card backing a widget request and reports whether an offloaded
// blob exists for it.
func (s *Server) decisionWidgetCard(ctx context.Context, cardID, runID, nodeAddr string) (*decisionCardView, bool, error) {
	view, found, err := s.lookupDecisionCard(ctx, cardID, runID, nodeAddr)
	if err != nil || !found || view == nil {
		return nil, false, err
	}
	return view, true, nil
}

func (s *Server) handleMintDecisionWidgetTicket(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	cardID := chi.URLParam(r, "card_id")
	nodeAddr := queryAlias(q, "node_addr", "node")

	view, found, err := s.decisionWidgetCard(r.Context(), cardID, runID, nodeAddr)
	if err != nil {
		if apiErr := nibProxyAPIError(err); apiErr != nil {
			writeJSON(w, apiErr.Status, apiErr.Payload)
			return
		}
		if errors.Is(err, run.ErrRunNotFound) || errors.Is(err, run.ErrNodeNotFound) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("decision %q not found", cardID))
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !found {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("decision %q not found", cardID))
		return
	}
	if !view.HasWidget && view.WidgetBlobKey == "" && view.WidgetHTML == "" {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("decision %q has no widget", cardID))
		return
	}
	ticket, expiresAt, err := s.MintPreviewTicket(runID, decisionWidgetTicketPrefix+cardID, s.cfg.PreviewTicketTTL)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ticket":     ticket,
		"expires_at": expiresAt.UTC().Format(time.RFC3339),
	})
}

// handleDecisionWidgetContent serves agent-authored HTML under a hard zero-egress policy. The ticket
// is the only credential accepted, and it is scoped to exactly (run_id, card_id).
func (s *Server) handleDecisionWidgetContent(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	cardID := chi.URLParam(r, "card_id")
	ticket := strings.TrimSpace(q.Get("ticket"))
	if ticket == "" {
		writeJSONError(w, http.StatusUnauthorized, "widget ticket required")
		return
	}
	if err := s.VerifyPreviewTicket(ticket, runID, decisionWidgetTicketPrefix+cardID); err != nil {
		writeJSONError(w, http.StatusUnauthorized, "invalid widget ticket")
		return
	}

	view, found, err := s.decisionWidgetCard(r.Context(), cardID, runID, "")
	if err != nil {
		if errors.Is(err, run.ErrRunNotFound) || errors.Is(err, run.ErrNodeNotFound) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("decision %q not found", cardID))
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !found {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("decision %q not found", cardID))
		return
	}

	html, err := s.decisionWidgetHTML(r.Context(), *view)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("decision %q widget content not found", cardID))
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	h := w.Header()
	h.Set("Content-Security-Policy", ArtifactPreviewCSP)
	h.Set("Origin-Agent-Cluster", "?1")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")
	h.Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(html) //nolint:gosec // G705: sandboxed widget preview served with strict ArtifactPreviewCSP sandbox
}

// decisionWidgetHTML returns the widget body, distinguishing "missing" (blob.ErrNotFound) from
// genuine storage/transport faults so the caller can map them to 404 and 500 respectively.
func (s *Server) decisionWidgetHTML(ctx context.Context, card decisionCardView) ([]byte, error) {
	if card.WidgetBlobKey != "" {
		if s.cfg.BlobStore == nil {
			return nil, errors.New("decision widget blob store is not configured")
		}
		rc, _, err := s.cfg.BlobStore.Get(ctx, card.WidgetBlobKey, card.WidgetSHA256)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rc.Close() }()
		data, readErr := io.ReadAll(rc)
		if readErr != nil {
			return nil, readErr
		}
		return data, nil
	}
	if card.WidgetHTML == "" {
		return nil, fmt.Errorf("decision widget content: %w", blob.ErrNotFound)
	}
	return []byte(card.WidgetHTML), nil
}

func parseConfigScope(scopeStr, nsStr string) (config.Scope, string, error) {
	s := strings.ToLower(strings.TrimSpace(scopeStr))
	ns := strings.TrimSpace(nsStr)
	if s == "" {
		if ns != "" {
			return config.ScopeNamespace, config.NormalizeNamespace(ns), nil
		}
		return config.ScopeGlobal, "", nil
	}
	switch config.Scope(s) {
	case config.ScopeGlobal:
		if ns != "" {
			return "", "", fmt.Errorf("%w: namespace must be empty for global scope", config.ErrInvalidScope)
		}
		return config.ScopeGlobal, "", nil
	case config.ScopeNamespace:
		return config.ScopeNamespace, config.NormalizeNamespace(ns), nil
	default:
		return "", "", fmt.Errorf("%w: unsupported scope %q (allowed: global, namespace)", config.ErrInvalidScope, scopeStr)
	}
}

func (s *Server) handleListEnvs(w http.ResponseWriter, r *http.Request) {
	s.handleListConfigKind(w, r, false)
}

func (s *Server) handleListSecrets(w http.ResponseWriter, r *http.Request) {
	s.handleListConfigKind(w, r, true)
}

func (s *Server) handleListConfigKind(w http.ResponseWriter, r *http.Request, isSecret bool) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	scope, ns, err := parseConfigScope(q.Get("scope"), q.Get("namespace"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	resp, err := s.cfg.Backend.ListConfig(r.Context(), &config.ListMetadataReq{
		Scope:     scope,
		Namespace: ns,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if isSecret {
		secrets := []config.SecretMeta{}
		if resp != nil && resp.Secrets != nil {
			secrets = resp.Secrets
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"scope":     scope,
			"namespace": ns,
			"secrets":   secrets,
		})
		return
	}
	envs := []config.EnvEntry{}
	if resp != nil && resp.Envs != nil {
		envs = resp.Envs
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"scope":     scope,
		"namespace": ns,
		"envs":      envs,
	})
}

type configUpsertPayload struct {
	Scope     string     `json:"scope,omitempty"`
	Namespace string     `json:"namespace,omitempty"`
	Name      string     `json:"name,omitempty"`
	Value     string     `json:"value,omitempty"`
	Entries   []struct { //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"entries,omitempty"`
}

func (s *Server) handleUpsertEnvs(w http.ResponseWriter, r *http.Request) {
	s.handleUpsertConfigKind(w, r, false)
}

func (s *Server) handleUpsertSecrets(w http.ResponseWriter, r *http.Request) {
	s.handleUpsertConfigKind(w, r, true)
}

func (s *Server) handleUpsertConfigKind(w http.ResponseWriter, r *http.Request, isSecret bool) {
	var body configUpsertPayload
	if err := decodeSingleJSON(r.Body, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid json body: %v", err))
		return
	}
	scope, ns, err := parseConfigScope(body.Scope, body.Namespace)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if pathName := strings.TrimSpace(chi.URLParam(r, "name")); pathName != "" && body.Name == "" {
		body.Name = pathName
	}

	var entries []config.EntryInput
	switch {
	case len(body.Entries) > 0:
		entries = make([]config.EntryInput, 0, len(body.Entries))
		for _, item := range body.Entries {
			entries = append(entries, config.EntryInput{Name: item.Name, Value: item.Value, IsSecret: isSecret})
		}
	case strings.TrimSpace(body.Name) != "":
		entries = []config.EntryInput{{Name: body.Name, Value: body.Value, IsSecret: isSecret}}
	default:
		writeJSONError(w, http.StatusBadRequest, "name or entries is required")
		return
	}

	resp, err := s.cfg.Backend.UpsertConfig(r.Context(), &config.UpsertEntriesReq{
		Scope:     scope,
		Namespace: ns,
		Entries:   entries,
	})
	if err != nil {
		switch {
		case errors.Is(err, config.ErrKindConflict):
			writeJSONError(w, http.StatusConflict, err.Error())
		case errors.Is(err, config.ErrInvalidKeyName), errors.Is(err, config.ErrInvalidScope):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeleteEnvs(w http.ResponseWriter, r *http.Request) {
	s.handleDeleteConfigKind(w, r, false)
}

func (s *Server) handleDeleteSecrets(w http.ResponseWriter, r *http.Request) {
	s.handleDeleteConfigKind(w, r, true)
}

func (s *Server) handleDeleteConfigKind(w http.ResponseWriter, r *http.Request, isSecret bool) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	var body struct {
		Scope     string `json:"scope,omitempty"`
		Namespace string `json:"namespace,omitempty"`
		Name      string `json:"name,omitempty"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeOptionalSingleJSON(r.Body, &body); err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid json body: %v", err))
			return
		}
	}
	if qScope := strings.TrimSpace(q.Get("scope")); qScope != "" && body.Scope == "" {
		body.Scope = qScope
	}
	if qNS := strings.TrimSpace(q.Get("namespace")); qNS != "" && body.Namespace == "" {
		body.Namespace = qNS
	}
	if pathName := strings.TrimSpace(chi.URLParam(r, "name")); pathName != "" && body.Name == "" {
		body.Name = pathName
	}
	if qName := strings.TrimSpace(q.Get("name")); qName != "" && body.Name == "" {
		body.Name = qName
	}

	scope, ns, err := parseConfigScope(body.Scope, body.Namespace)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := config.ValidateKeyName(body.Name); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	meta, err := s.cfg.Backend.ListConfig(r.Context(), &config.ListMetadataReq{
		Scope:     scope,
		Namespace: ns,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if conflict := deleteConfigKindConflict(meta, body.Name, isSecret); conflict != "" {
		writeJSONError(w, http.StatusConflict, conflict)
		return
	}

	resp, err := s.cfg.Backend.DeleteConfig(r.Context(), &config.DeleteEntryReq{
		Scope:     scope,
		Namespace: ns,
		Name:      body.Name,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func deleteConfigKindConflict(meta *config.ListMetadataResp, name string, isSecret bool) string {
	if meta == nil {
		return ""
	}
	if isSecret {
		for _, env := range meta.Envs {
			if env.Name == name {
				return fmt.Sprintf("key %q is an env, not a secret", name)
			}
		}
		return ""
	}
	for _, sec := range meta.Secrets {
		if sec.Name == name {
			return fmt.Sprintf("key %q is a secret, not an env", name)
		}
	}
	return ""
}

func findArtifactInState(st *run.GetRunStateResp, artifactID string) (artifact.PublishedArtifact, bool) {
	if st == nil {
		return artifact.PublishedArtifact{}, false
	}
	for _, n := range st.Nodes {
		for _, art := range n.Artifacts {
			if art.ID == artifactID {
				return art, true
			}
		}
	}
	return artifact.PublishedArtifact{}, false
}

func (s *Server) findArtifactInRun(ctx context.Context, runID, artifactID string) (artifact.PublishedArtifact, bool, error) {
	st, err := s.getRunStateWithRetryOnMiss(ctx, runID, func(st *run.GetRunStateResp) bool {
		_, found := findArtifactInState(st, artifactID)
		return found
	})
	if err != nil {
		return artifact.PublishedArtifact{}, false, err
	}
	if art, found := findArtifactInState(st, artifactID); found {
		return art, true, nil
	}
	if decResp, dErr := s.cfg.Backend.ListDecisions(ctx, runID, nil); dErr == nil && decResp != nil {
		for _, card := range decResp.Decisions {
			for _, art := range card.Artifacts {
				if art.ID == artifactID {
					return art, true, nil
				}
			}
		}
	}
	return artifact.PublishedArtifact{}, false, nil
}

func (s *Server) handleMintPreviewTicket(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "run_id")
	artifactID := chi.URLParam(r, "artifact_id")
	if _, found, err := s.findArtifactInRun(r.Context(), runID, artifactID); err != nil {
		decodeRunBackendError(w, err)
		return
	} else if !found {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("artifact %q not found in run %q", artifactID, runID))
		return
	}

	ticket, expiresAt, err := s.MintPreviewTicket(runID, artifactID, s.cfg.PreviewTicketTTL)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ticket":     ticket,
		"expires_at": expiresAt,
	})
}

func (s *Server) handleArtifactContent(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	artifactID := chi.URLParam(r, "artifact_id")

	// Authorize via either Bearer token (when APIToken set) OR scoped HMAC preview ticket.
	if s.cfg.APIToken != "" {
		authorized := false
		if tok, ok := extractBearerToken(r); ok && constantTimeEqual(tok, s.cfg.APIToken) {
			authorized = true
		} else if ticket := strings.TrimSpace(q.Get("ticket")); ticket != "" {
			if err := s.VerifyPreviewTicket(ticket, runID, artifactID); err == nil {
				authorized = true
			}
		}
		if !authorized {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
	} else if ticket := strings.TrimSpace(q.Get("ticket")); ticket != "" {
		if err := s.VerifyPreviewTicket(ticket, runID, artifactID); err != nil {
			writeJSONError(w, http.StatusUnauthorized, err.Error())
			return
		}
	}

	if !s.hasArtifactBlobSource() {
		writeJSONError(w, http.StatusServiceUnavailable, "blob store unavailable")
		return
	}
	art, found, err := s.findArtifactInRun(r.Context(), runID, artifactID)
	if err != nil {
		decodeRunBackendError(w, err)
		return
	}
	if !found {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("artifact %q not found in run %q", artifactID, runID))
		return
	}

	blobKey := strings.TrimSpace(art.BlobKey)
	if blobKey == "" {
		blobKey = fmt.Sprintf("runs/%s/artifacts/%s.zip", runID, artifactID)
	}
	rawBytes, err := s.readArtifactBlob(r.Context(), blobKey, art.SHA256)
	if err != nil {
		if errors.Is(err, errArtifactBlobUnavailable) {
			writeJSONError(w, http.StatusServiceUnavailable, "blob store unavailable")
			return
		}
		if errors.Is(err, blob.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "artifact blob not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "failed to read artifact blob")
		return
	}

	payload, contentType, err := extractArtifactPreviewContent(art, rawBytes, strings.TrimSpace(q.Get("entry")))
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}

	w.Header().Set("Content-Security-Policy", ArtifactPreviewCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload) //nolint:gosec // G705: preview payload served with ArtifactPreviewCSP sandbox and nosniff
}

func extractArtifactPreviewContent(art artifact.PublishedArtifact, rawBytes []byte, entryQuery string) ([]byte, string, error) {
	if !isZipArtifact(rawBytes) {
		return rawBytes, detectArtifactContentType(art.RelPath, rawBytes), nil
	}

	zr, err := zip.NewReader(bytes.NewReader(rawBytes), int64(len(rawBytes)))
	if err != nil {
		return rawBytes, detectArtifactContentType(art.RelPath, rawBytes), nil //nolint:nilerr // non-zip artifacts are served raw by design
	}

	if art.Type == "directory" {
		return extractDirectoryPreview(zr, entryQuery)
	}
	return extractPayloadPreview(zr, art, rawBytes)
}

func isZipArtifact(rawBytes []byte) bool {
	return len(rawBytes) >= 4 && bytes.Equal(rawBytes[:4], []byte{'P', 'K', 0x03, 0x04})
}

func extractDirectoryPreview(zr *zip.Reader, entryQuery string) ([]byte, string, error) {
	targetEntry, err := resolveDirectoryPreviewEntry(zr, entryQuery)
	if err != nil {
		return nil, "", err
	}
	if targetEntry == "" {
		listing, _ := json.Marshal(map[string]any{"entries": directoryEntryNames(zr)})
		return listing, "application/json", nil
	}
	f := findZipFile(zr, targetEntry)
	if f == nil || f.Mode().IsDir() {
		return nil, "", fmt.Errorf("artifact entry %q not found", entryQuery)
	}
	data, err := readZipFileBytes(f)
	if err != nil {
		return nil, "", err
	}
	return data, detectArtifactContentType(targetEntry, data), nil
}

func resolveDirectoryPreviewEntry(zr *zip.Reader, entryQuery string) (string, error) {
	if entryQuery == "" {
		if f := findZipFile(zr, "tree/index.html"); f != nil {
			return f.Name, nil
		}
		return "", nil
	}
	clean := path.Clean(strings.TrimPrefix(entryQuery, "/"))
	if clean == "." || strings.HasPrefix(clean, "..") {
		return "", errors.New("invalid entry path")
	}
	return "tree/" + clean, nil
}

func directoryEntryNames(zr *zip.Reader) []string {
	names := make([]string, 0, len(zr.File))
	for _, f := range zr.File {
		if !strings.HasSuffix(f.Name, "/") {
			names = append(names, strings.TrimPrefix(f.Name, "tree/"))
		}
	}
	return names
}

func extractPayloadPreview(zr *zip.Reader, art artifact.PublishedArtifact, rawBytes []byte) ([]byte, string, error) {
	if f := findZipFile(zr, "payload"); f != nil && !f.Mode().IsDir() {
		data, err := readZipFileBytes(f)
		if err != nil {
			return nil, "", err
		}
		return data, detectArtifactContentType(art.RelPath, data), nil
	}
	return rawBytes, detectArtifactContentType(art.RelPath, rawBytes), nil
}

func findZipFile(zr *zip.Reader, name string) *zip.File {
	for _, f := range zr.File {
		if f.Name == name {
			return f
		}
	}
	return nil
}

func readZipFileBytes(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(io.LimitReader(rc, artifact.DefaultMaxSingleFileBytes))
}

func detectArtifactContentType(relPath string, data []byte) string {
	if ext := filepath.Ext(relPath); ext != "" {
		if ct := mime.TypeByExtension(ext); ct != "" {
			return ct
		}
	}
	return http.DetectContentType(data)
}

// Unused import safeguard check for maps.
var _ = maps.Clone[map[string]string]

func (b *daprBackend) ListVars(ctx context.Context, req *config.ListVarsReq) (*config.ListVarsResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	resp, err := config.NewClientStub(c).ListVars(ctx, req)
	if err != nil {
		return resp, translateConfigError(err)
	}
	return resp, nil
}

func (b *daprBackend) UpsertVars(ctx context.Context, req *config.UpsertVarsReq) (*config.UpsertVarsResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	resp, err := config.NewClientStub(c).UpsertVars(ctx, req)
	if err != nil {
		return resp, translateConfigError(err)
	}
	return resp, nil
}

func (b *daprBackend) DeleteVar(ctx context.Context, req *config.DeleteVarReq) (*config.DeleteVarResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	resp, err := config.NewClientStub(c).DeleteVar(ctx, req)
	if err != nil {
		return resp, translateConfigError(err)
	}
	return resp, nil
}

func (b *daprBackend) ResolveVarsForPlan(ctx context.Context, req *config.ResolveVarsForPlanReq) (*config.ResolveVarsForPlanResp, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	resp, err := config.NewClientStub(c).ResolveVarsForPlan(ctx, req)
	if err != nil {
		return resp, translateConfigError(err)
	}
	return resp, nil
}
