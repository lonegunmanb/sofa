package minimaldomain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"time"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// miniRuntime is the complete in-process assembly of the substrate. A real product replaces the
// fake Dapr service and the local blob store with the distributed transport; every other wiring
// below is exactly what r42 would use.
type miniRuntime struct {
	RunID    string
	NodeAddr string
	Store    *blob.LocalStore
	Registry *genregistry.ProcessRegistryActor
	Node     *node.NodeActor
	Run      *run.RunActor
	Daemon   *daemon.WorkerDaemon
	Backend  *miniBackend
	Executor *miniExecutor

	service *miniDaprService
}

// newMiniRuntime assembles the substrate for one run/node pair rooted at rootDir.
func newMiniRuntime(rootDir, runID, nodeAddr string) (*miniRuntime, error) {
	store, err := blob.NewLocalStore(filepath.Join(rootDir, "blobs"))
	if err != nil {
		return nil, fmt.Errorf("create local blob store: %w", err)
	}

	const processID = "mini-research-worker"
	const appID = "mini-research-worker-app"
	reg, err := newMiniRegistry(context.Background(), processID, appID)
	if err != nil {
		return nil, err
	}

	notifier := &miniRunNotifier{}
	dispatcher := &miniDispatcher{}
	nodeActor, err := newMiniNodeActor(reg, dispatcher, notifier, store, runID, nodeAddr)
	if err != nil {
		return nil, err
	}

	runActor := newMiniRunActor(runID, store, nodeActor)
	notifier.run = runActor

	executor := &miniExecutor{
		controlPlane: miniControlPlaneFor(nodeActor),
		started:      make(chan uint64, 8),
		drained:      make(chan []string, 8),
	}
	workerDaemon, err := newMiniWorkerDaemon(store, executor, nodeActor, processID, appID)
	if err != nil {
		return nil, err
	}
	svc := newMiniDaprService()
	if err := workerDaemon.RegisterHandlers(svc); err != nil {
		return nil, fmt.Errorf("register worker daemon handlers: %w", err)
	}
	dispatcher.service = svc

	return &miniRuntime{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Store:    store,
		Registry: reg,
		Node:     nodeActor,
		Run:      runActor,
		Daemon:   workerDaemon,
		Executor: executor,
		Backend:  &miniBackend{runActor: runActor, nodeActor: nodeActor},
		service:  svc,
	}, nil
}

func newMiniRegistry(ctx context.Context, processID, appID string) (*genregistry.ProcessRegistryActor, error) {
	reg := genregistry.NewProcessRegistryActor(genregistry.Options{})
	reg.SetID(registry.GlobalActorID)
	reg.SetStateManager(miniStateManager("ProcessRegistryActor", registry.GlobalActorID, nil))

	if _, err := reg.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:      processID,
		AppID:          appID,
		MaxConcurrency: 2,
		Arch:           "linux/" + runtime.GOARCH,
	}); err != nil {
		return nil, fmt.Errorf("register worker process: %w", err)
	}
	return reg, nil
}

func newMiniNodeActor(
	reg *genregistry.ProcessRegistryActor,
	dispatcher *miniDispatcher,
	notifier *miniRunNotifier,
	store *blob.LocalStore,
	runID string,
	nodeAddr string,
) (*node.NodeActor, error) {
	nodeActor := node.NewNodeActor(node.Options{
		SlotManager:      reg,
		WorkerDispatcher: dispatcher,
		RunNotifier:      notifier,
		BlobStore:        store,
		Clock:            func() time.Time { return time.Now().UTC() },
	})
	nodeID, err := node.EncodeNodeActorID(runID, nodeAddr)
	if err != nil {
		return nil, fmt.Errorf("encode node actor id: %w", err)
	}
	nodeActor.SetID(nodeID)
	nodeActor.SetStateManager(miniStateManager("NodeActor", nodeID, nil))
	return nodeActor, nil
}

func newMiniRunActor(runID string, store *blob.LocalStore, nodeActor *node.NodeActor) *run.RunActor {
	controller := &miniNodeController{actor: nodeActor}
	runActor := run.NewRunActor(run.RunOptions{
		BlobStore:      store,
		NodeController: controller,
		NibClient:      newMiniNibTaskClient(controller),
		GitAdapter:     stubGitAdapter{},
		Hooks:          miniHooks{},
		Clock:          func() time.Time { return time.Now().UTC() },
	})
	runActor.SetID(runID)
	runActor.SetStateManager(miniStateManager("RunActor", runID, nil))
	return runActor
}

func newMiniWorkerDaemon(
	store *blob.LocalStore,
	executor *miniExecutor,
	nodeActor *node.NodeActor,
	processID string,
	appID string,
) (*daemon.WorkerDaemon, error) {
	workerDaemon, err := daemon.New(daemon.Options{
		ProcessID:    processID,
		AppID:        appID,
		DevMode:      true,
		BlobStore:    store,
		NodeExecutor: executor,
		NodeReporter: &miniNodeReporter{actor: nodeActor},
	})
	if err != nil {
		return nil, fmt.Errorf("construct worker daemon: %w", err)
	}
	return workerDaemon, nil
}

// Close stops any in-flight daemon task and waits for it to exit.
func (r *miniRuntime) Close() {
	if r != nil && r.Daemon != nil {
		_ = r.Daemon.Stop(context.Background())
	}
}

// miniStateManager selects the actor state-manager seam. A distributed deployment passes its
// daprhost-managed client here; the E2E assembly passes nil and gets the daprd-free MemHarness with
// exactly the same actor.StateManagerContext contract.
func miniStateManager(actorType, actorID string, client daprclient.Client) actor.StateManagerContext {
	if sm := daprhost.NewActorStateManager(actorType, actorID, client); sm != nil {
		return sm
	}
	return actorrt.NewMemHarness().StateManager()
}

// miniDispatcher is the WorkerDispatcher SPI. It invokes the registered Dapr service-invocation
// handlers in-process, so the daemon owns task lifecycle, logging, pause flags and outcome
// delivery exactly as it would over Dapr.
type miniDispatcher struct {
	service *miniDaprService
}

func (d *miniDispatcher) StartNode(ctx context.Context, appID string, req daemon.StartNodeRequest) (daemon.StartNodeResponse, error) {
	var resp daemon.StartNodeResponse
	if d == nil || d.service == nil {
		return resp, errors.New("minimal domain: worker dispatcher is not wired")
	}
	err := d.service.invoke(ctx, "start_node", req, &resp)
	return resp, err
}

func (d *miniDispatcher) AbortNode(ctx context.Context, appID string, req daemon.AbortNodeRequest) (daemon.AbortNodeResponse, error) {
	var resp daemon.AbortNodeResponse
	err := d.service.invoke(ctx, "abort_node", req, &resp)
	return resp, err
}

func (d *miniDispatcher) PauseNode(ctx context.Context, appID string, req daemon.PauseNodeRequest) (daemon.PauseNodeResponse, error) {
	var resp daemon.PauseNodeResponse
	err := d.service.invoke(ctx, "pause_node", req, &resp)
	return resp, err
}

// miniRunNotifier is the RunNotifier SPI. Node events are delivered synchronously to the in-process
// RunActor; the returned AckVerdict drives the NodeActor outbox exactly as over Dapr.
type miniRunNotifier struct {
	run *run.RunActor
}

func (n *miniRunNotifier) RegisterManagedBranch(context.Context, node.RegisterManagedBranchReq) error {
	return nil
}

func (n *miniRunNotifier) NotifyNodeEvent(ctx context.Context, event node.NodeEventNotification) protocol.AckVerdict {
	if n == nil || n.run == nil {
		return protocol.AckRetryableError
	}
	resp, err := n.run.OnNodeEvent(ctx, &event)
	if err != nil {
		return protocol.AckRetryableError
	}
	switch {
	case resp == nil:
		return protocol.AckRetryableError
	case resp.StaleEpoch:
		return protocol.AckStaleOrDeleted
	case resp.Duplicate:
		return protocol.AckDuplicateNoOp
	case resp.Accepted:
		return protocol.AckAccepted
	default:
		return protocol.AckRetryableError
	}
}

// miniNodeController is the RunActor NodeController SPI over the single NodeActor of this example.
type miniNodeController struct {
	actor *node.NodeActor
}

func (c *miniNodeController) StartOrResume(ctx context.Context, runID, nodeAddr string, req *node.StartOrResumeReq) (*node.StartOrResumeResp, error) {
	cloned := *req
	cloned.RunID = runID
	cloned.NodeAddr = nodeAddr
	return c.actor.StartOrResume(ctx, &cloned)
}

func (c *miniNodeController) PauseNode(ctx context.Context, _ string, _ string, req *node.PauseNodeReq) (*node.PauseNodeResp, error) {
	return c.actor.PauseNode(ctx, req)
}

func (c *miniNodeController) AdvanceForRework(ctx context.Context, _ string, _ string, req *node.AdvanceForReworkReq) (*node.AdvanceForReworkResp, error) {
	return c.actor.AdvanceForRework(ctx, req)
}

func (c *miniNodeController) ResetForRerun(ctx context.Context, _ string, _ string, req *node.ResetForRerunReq) (*node.ResetForRerunResp, error) {
	return c.actor.ResetForRerun(ctx, req)
}

func (c *miniNodeController) SeedReusedNode(context.Context, string, string, *node.SeedReusedNodeReq) (*node.SeedReusedNodeResp, error) {
	return nil, errors.New("minimal domain: node reuse is not used")
}

func (c *miniNodeController) GetNodeState(ctx context.Context, _ string, _ string) (*node.GetNodeStateResp, error) {
	return c.actor.GetState(ctx, &node.GetNodeStateReq{})
}

func (c *miniNodeController) RecordAfterSteps(ctx context.Context, _ string, _ string, req *node.RecordAfterStepsReq) (*node.RecordAfterStepsResp, error) {
	return c.actor.RecordAfterSteps(ctx, req)
}

func (c *miniNodeController) RaiseTrapDecision(ctx context.Context, _ string, _ string, req *node.RaiseTrapDecisionReq) (*node.RaiseTrapDecisionResp, error) {
	return c.actor.RaiseTrapDecision(ctx, req)
}

func (c *miniNodeController) EnqueueInterjection(ctx context.Context, _ string, _ string, req *node.EnqueueInterjectionReq) (*node.EnqueueInterjectionResp, error) {
	return c.actor.EnqueueInterjection(ctx, req)
}

// miniNodeReporter is the daemon NodeResultReporter SPI.
type miniNodeReporter struct {
	actor *node.NodeActor
}

func (r *miniNodeReporter) ReportNodeOutcome(ctx context.Context, report daemon.NodeOutcomeReport) error {
	if r == nil || r.actor == nil {
		return errors.New("minimal domain: node reporter is not wired")
	}
	resp, err := r.actor.ReportNodeOutcome(ctx, &report)
	if err != nil {
		return err
	}
	if resp == nil || !resp.Accepted {
		return fmt.Errorf("node outcome rejected: %+v", resp)
	}
	return nil
}

// miniDaprService is the fake common.Service the daemon registers its handlers on. Only the
// service-invocation registration surface is exercised; every other interface method is irrelevant
// to this in-process assembly.
type miniDaprService struct {
	common.Service
	handlers map[string]common.ServiceInvocationHandler
}

func newMiniDaprService() *miniDaprService {
	return &miniDaprService{handlers: make(map[string]common.ServiceInvocationHandler)}
}

func (s *miniDaprService) AddServiceInvocationHandler(route string, fn common.ServiceInvocationHandler) error {
	s.handlers[route] = fn
	return nil
}

func (s *miniDaprService) invoke(ctx context.Context, route string, req any, resp any) error {
	handler, ok := s.handlers[route]
	if !ok {
		return fmt.Errorf("minimal domain: route %q is not registered", route)
	}
	data, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("encode %s request: %w", route, err)
	}
	out, err := handler(ctx, &common.InvocationEvent{
		Verb:        "POST",
		ContentType: "application/json",
		Data:        data,
	})
	if err != nil {
		return err
	}
	if out == nil || len(out.Data) == 0 {
		return nil
	}
	if resp == nil {
		return nil
	}
	if err := json.Unmarshal(out.Data, resp); err != nil {
		return fmt.Errorf("decode %s response: %w", route, err)
	}
	return nil
}
