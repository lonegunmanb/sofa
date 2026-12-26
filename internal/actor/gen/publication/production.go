package publication

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/dapr/go-sdk/actor"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// ErrStaleCandidate reports a candidate whose modeled epoch is older than the
// publication state machine's current epoch.
var ErrStaleCandidate = errors.New("publication: stale candidate")

// ErrRemoteConflict reports a shared branch tip the adapter cannot map onto the
// modeled predecessor.
var ErrRemoteConflict = errors.New("publication: shared branch moved to an unexpected commit")

// ErrUnsupportedEpoch is retained for source compatibility.
//
// Production publication no longer rejects epochs above the TLA+ bound: every
// positive monotonic epoch is mapped onto a fresh finite model generation. The
// [1,2] bound remains confined to the generated formal model and its proofs.
var ErrUnsupportedEpoch = errors.New("publication: unsupported epoch")

// Candidate is one concrete worker branch publication request. The adapter
// maps it onto the bounded v1/v2 model and stores the concrete commit SHA next
// to the modeled version.
type Candidate struct {
	RunID        string
	Node         string
	RepoURL      string
	WorkBranch   string
	CandidateSHA string
	BaseSHA      string
	Epoch        uint64
	Auth         git.AuthConfig
}

// Result reports the outcome of one Ensure call.
type Result struct {
	Confirmed          bool
	ConfirmedSHA       string
	MergeReleased      bool
	DownstreamReleased bool
	Stale              bool
}

// ControllerOptions carries the production boundaries of the publication
// adapter. StateManager should already be scoped to one node; the adapter never
// invents a second persistence path.
type ControllerOptions struct {
	Git git.Adapter
	// StateManager is the scoped state store backing both the generated actor
	// envelope and the concrete SHA map.
	StateManager actor.StateManagerContext
	// ActorID is the modeled actor id ("n1").
	ActorID string
	// AllowPush lets the adapter publish a candidate that is not yet on the
	// remote. Production normally leaves this false because the worker pushes
	// its own squashed work branch before reporting success.
	AllowPush    bool
	WorkspaceDir string
}

// Controller is the thin production adapter around the generated
// PublicationActor. It performs Git reads/writes, stores the concrete SHA of
// every modeled version, and translates the ordered state transitions; it never
// makes a publication decision itself.
type Controller struct {
	opts ControllerOptions
	a    *PublicationActor

	storeMu sync.Mutex
}

const publicationRecordsKey = "publication_records_v1"

type candidateRecord struct {
	Version             string  `json:"version"`
	Epoch               uint64  `json:"epoch"`
	Worker              string  `json:"worker"`
	Lease               string  `json:"lease"`
	OpID                string  `json:"op_id"`
	CandidateSHA        string  `json:"candidate_sha"`
	BaseSHA             string  `json:"base_sha,omitempty"`
	ExpectedOldSHAModel string  `json:"expected_old_sha,omitempty"`
	ExpectedGeneration  uint64  `json:"expected_generation,omitempty"`
	RepoURL             string  `json:"repo_url"`
	WorkBranch          string  `json:"work_branch"`
	TokenRef            *string `json:"token_ref,omitempty"`
	SSHKeyRef           *string `json:"ssh_key_ref,omitempty"`
}

type publicationRecords struct {
	Candidates       map[string]candidateRecord `json:"candidates,omitempty"`
	RemoteTipSHA     string                     `json:"remote_tip_sha,omitempty"`
	RemoteGeneration uint64                     `json:"remote_generation,omitempty"`
	ConfirmedVersion string                     `json:"confirmed_version,omitempty"`
	ConfirmedSHA     string                     `json:"confirmed_sha,omitempty"`
	// CurrentEpoch is the highest real publication epoch this node has ever
	// admitted. It is the production-level monotonic fence: the finite model
	// only knows two versions, so the real epoch lives here instead of in the
	// generated control state.
	CurrentEpoch uint64 `json:"current_epoch,omitempty"`
	// CurrentSHA binds CurrentEpoch to the exact candidate commit. A retry of
	// the same epoch must present the same SHA; a different SHA is stale.
	CurrentSHA string `json:"current_sha,omitempty"`
}

// NewController constructs the production adapter around one generated actor.
func NewController(opts ControllerOptions) (*Controller, error) {
	if opts.Git == nil {
		return nil, errors.New("publication: git adapter is required")
	}
	if opts.StateManager == nil {
		return nil, errors.New("publication: scoped state manager is required")
	}
	if strings.TrimSpace(opts.ActorID) == "" {
		opts.ActorID = "n1"
	}
	c := &Controller{opts: opts}
	a := NewPublicationActor(Options{
		Effects: &gitEffects{controller: c},
		Fallback: actorrt.FallbackHandler{DeliverOutbox: func(context.Context, protocol.OutboxEnvelope) protocol.AckVerdict {
			return protocol.AckAccepted
		}},
	})
	a.SetID(opts.ActorID)
	a.SetStateManager(opts.StateManager)
	c.a = a
	return c, nil
}

// ScopedStateManager prefixes every state key so several publication actors can
// share one RunActor state store without colliding on the generated envelope key.
func ScopedStateManager(parent actor.StateManagerContext, prefix string) actor.StateManagerContext {
	return &scopedStateManager{parent: parent, prefix: prefix}
}

type scopedStateManager struct {
	parent actor.StateManagerContext
	prefix string
}

func (s *scopedStateManager) key(name string) string { return s.prefix + "/" + name }

func (s *scopedStateManager) Add(ctx context.Context, stateName string, value any) error {
	return s.parent.Add(ctx, s.key(stateName), value)
}

func (s *scopedStateManager) Get(ctx context.Context, stateName string, reply any) error {
	return s.parent.Get(ctx, s.key(stateName), reply)
}

func (s *scopedStateManager) Set(ctx context.Context, stateName string, value any) error {
	return s.parent.Set(ctx, s.key(stateName), value)
}

func (s *scopedStateManager) SetWithTTL(ctx context.Context, stateName string, value any, ttl time.Duration) error {
	return s.parent.SetWithTTL(ctx, s.key(stateName), value, ttl)
}

func (s *scopedStateManager) Remove(ctx context.Context, stateName string) error {
	return s.parent.Remove(ctx, s.key(stateName))
}

func (s *scopedStateManager) Contains(ctx context.Context, stateName string) (bool, error) {
	return s.parent.Contains(ctx, s.key(stateName))
}

func (s *scopedStateManager) Save(ctx context.Context) error { return s.parent.Save(ctx) }
func (s *scopedStateManager) Flush(ctx context.Context)      { s.parent.Flush(ctx) }

// Ensure drives one candidate to a terminal publication decision. It is
// idempotent: rerunning it after a restart resumes from the durable generated
// state and never repeats a confirmation or release.
func (c *Controller) Ensure(ctx context.Context, cand Candidate) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateCandidate(cand); err != nil {
		return Result{}, err
	}
	records, err := c.prepareEpoch(ctx, cand)
	if err != nil {
		return Result{Stale: errors.Is(err, ErrStaleCandidate)}, err
	}
	model := modelForEpoch(cand.Epoch)
	record, exists := records.Candidates[model.version]
	if exists && record.CandidateSHA != cand.CandidateSHA {
		return Result{}, fmt.Errorf("publication: modeled version %s is already bound to %s, cannot rebind to %s",
			model.version, record.CandidateSHA, cand.CandidateSHA)
	}
	if !exists {
		record = candidateRecord{
			Version:      model.version,
			Epoch:        model.epoch,
			Worker:       model.worker,
			Lease:        model.lease,
			OpID:         fmt.Sprintf("%s|%s|%d", cand.RunID, cand.Node, cand.Epoch),
			CandidateSHA: cand.CandidateSHA,
			BaseSHA:      cand.BaseSHA,
			RepoURL:      cand.RepoURL,
			WorkBranch:   cand.WorkBranch,
		}
		if records.Candidates == nil {
			records.Candidates = map[string]candidateRecord{}
		}
		records.Candidates[model.version] = record
		if err := c.saveRecords(ctx, records); err != nil {
			return Result{}, err
		}
	}

	state, err := c.a.GetPublicationState(ctx, PublicationGetStateRequest{})
	if err != nil {
		return Result{}, err
	}
	if state.ConfirmedVersion == model.version {
		if records.ConfirmedSHA == "" {
			records.ConfirmedSHA = record.CandidateSHA
			if err := c.saveRecords(ctx, records); err != nil {
				return Result{}, err
			}
		}
		if records.ConfirmedSHA != cand.CandidateSHA {
			return Result{Stale: true}, fmt.Errorf("%w: confirmed %s is %s, candidate is %s",
				ErrStaleCandidate, model.version, records.ConfirmedSHA, cand.CandidateSHA)
		}
		return c.release(ctx, model, records, record)
	}

	ack, err := c.a.AdmitCandidate(ctx, AdmitCandidateRequest{
		Node: c.opts.ActorID, Worker: model.worker, Lease: model.lease, Epoch: model.epoch, Version: model.version,
	})
	if err != nil {
		return Result{}, err
	}
	if !ack.Accepted {
		state, stateErr := c.a.GetPublicationState(ctx, PublicationGetStateRequest{})
		if stateErr != nil {
			return Result{}, stateErr
		}
		if state.Epoch > model.epoch {
			return Result{Stale: true}, fmt.Errorf("%w: current epoch %d rejected epoch %d",
				ErrStaleCandidate, state.Epoch, model.epoch)
		}
		if state.CandidateVersion != model.version {
			return Result{}, fmt.Errorf("publication: candidate %s (epoch %d) was not admitted", model.version, model.epoch)
		}
	}
	return c.drive(ctx, cand, model, record)
}

// prepareEpoch applies the production-level monotonic epoch fence and starts a
// fresh finite model generation whenever the real publication epoch advances.
//
// The generated model deliberately models only v1/e1 and v2/e2 so TLC can
// exhaustively check the publication races. Production epochs, however, grow
// without bound across pause/resume, human decisions and reruns. A real epoch is
// therefore a production-level generation: the adapter keeps the highest real
// epoch in durable records, resets the finite actor envelope when that epoch
// advances, and lets the ordinary model run against the fresh v1/v2 slots.
func (c *Controller) prepareEpoch(ctx context.Context, cand Candidate) (publicationRecords, error) {
	records, err := c.loadRecords(ctx)
	if err != nil {
		return publicationRecords{}, err
	}
	switch {
	case cand.Epoch < records.CurrentEpoch:
		return records, fmt.Errorf("%w: current epoch %d rejected epoch %d",
			ErrStaleCandidate, records.CurrentEpoch, cand.Epoch)
	case cand.Epoch == records.CurrentEpoch:
		if records.CurrentSHA != "" && records.CurrentSHA != cand.CandidateSHA {
			return records, fmt.Errorf("%w: epoch %d is already bound to %s, candidate is %s",
				ErrStaleCandidate, cand.Epoch, records.CurrentSHA, cand.CandidateSHA)
		}
		if records.CurrentSHA == "" {
			records.CurrentSHA = cand.CandidateSHA
			if err := c.saveRecords(ctx, records); err != nil {
				return publicationRecords{}, err
			}
		}
		return records, nil
	default:
		return c.startEpoch(ctx, records, cand)
	}
}

// startEpoch replaces the finite modeled generation for a newer real epoch. The
// previous generation's candidate and confirmation records are dropped because
// the generated actor is reset below; only the concrete remote tip that the
// shared branch still carries survives as the CAS expectation for the next push.
func (c *Controller) startEpoch(ctx context.Context, previous publicationRecords, cand Candidate) (publicationRecords, error) {
	next := publicationRecords{
		Candidates:   map[string]candidateRecord{},
		CurrentEpoch: cand.Epoch,
		CurrentSHA:   cand.CandidateSHA,
		RemoteTipSHA: previous.RemoteTipSHA,
	}
	if err := c.resetGeneration(ctx, next); err != nil {
		return publicationRecords{}, err
	}
	return next, nil
}

// resetGeneration commits the durable records together with the deletion of the
// generated actor envelope in one Save, so a crash either keeps the old
// generation intact or starts the new one cleanly.
func (c *Controller) resetGeneration(ctx context.Context, records publicationRecords) error {
	c.storeMu.Lock()
	defer c.storeMu.Unlock()
	if err := c.opts.StateManager.Remove(ctx, actorrt.KeyActorEnvelope); err != nil { //nolint:tmgocheck // storeMu intentionally serializes transactional StateManager operations
		return err
	}
	if err := c.opts.StateManager.Set(ctx, publicationRecordsKey, records); err != nil { //nolint:tmgocheck // storeMu intentionally serializes transactional StateManager operations
		return err
	}
	return c.opts.StateManager.Save(ctx) //nolint:tmgocheck // storeMu intentionally serializes transactional StateManager operations
}

func (c *Controller) drive(ctx context.Context, cand Candidate, model modelCoords, record candidateRecord) (Result, error) {
	for {
		state, err := c.a.GetPublicationState(ctx, PublicationGetStateRequest{})
		if err != nil {
			return Result{}, err
		}
		ctrl, err := c.control(ctx)
		if err != nil {
			return Result{}, err
		}
		result, done, err := c.driveStep(ctx, cand, model, &record, state, ctrl)
		if done || err != nil {
			return result, err
		}
	}
}

func (c *Controller) driveStep(
	ctx context.Context,
	cand Candidate,
	model modelCoords,
	record *candidateRecord,
	state *PublicationStateResponse,
	ctrl PublicationCtrl,
) (Result, bool, error) {
	switch ctrl.Phase {
	case "IDLE", "CONFIRMED":
		return c.stepAdmit(ctx, cand, model, record, state, ctrl)
	case "AUTHORIZED":
		_, err := c.a.IssuePush(ctx, IssuePushRequest{})
		return Result{}, false, err
	case "ISSUED":
		return c.stepIssued(ctx, cand, model, record, state)
	case "REMOTE":
		return c.stepRemote(ctx, cand, model, record)
	case "UNKNOWN":
		return c.stepUnknown(ctx, cand, model, record, state)
	default:
		return Result{}, true, nil
	}
}

func (c *Controller) stepAdmit(
	ctx context.Context,
	cand Candidate,
	model modelCoords,
	record *candidateRecord,
	state *PublicationStateResponse,
	ctrl PublicationCtrl,
) (Result, bool, error) {
	if ctrl.Phase == "CONFIRMED" && state.ConfirmedVersion == model.version {
		records, err := c.loadRecords(ctx)
		if err != nil {
			return Result{}, true, err
		}
		result, err := c.release(ctx, model, records, *record)
		return result, true, err
	}
	return c.authorizePublish(ctx, cand, model, record, state)
}

func (c *Controller) authorizePublish(
	ctx context.Context,
	cand Candidate,
	model modelCoords,
	record *candidateRecord,
	state *PublicationStateResponse,
) (Result, bool, error) {
	expectedVersion := state.RemoteTip
	if expectedVersion == "" || expectedVersion == "none" {
		expectedVersion = "v0"
	}
	expectedOldSHA := ""
	records, err := c.loadRecords(ctx)
	if err != nil {
		return Result{}, true, err
	}
	expectedOldSHA = records.RemoteTipSHA
	if expectedOldSHA == "" {
		expectedOldSHA = cand.BaseSHA
	}
	record.ExpectedOldSHAModel = expectedOldSHA
	record.ExpectedGeneration = state.RemoteGeneration
	records.Candidates[model.version] = *record
	if err := c.saveRecords(ctx, records); err != nil {
		return Result{}, true, err
	}
	auth, err := c.a.AuthorizePublish(ctx, AuthorizePublishRequest{
		OpID: record.OpID, Worker: model.worker, Lease: model.lease, Epoch: model.epoch,
		Version: model.version, ExpectedVersion: expectedVersion, ExpectedGeneration: state.RemoteGeneration,
	})
	if err != nil {
		return Result{}, true, err
	}
	if !auth.Authorized {
		return Result{}, true, fmt.Errorf("publication: authorization for %s was rejected", model.version)
	}
	return Result{}, false, nil
}

func (c *Controller) stepIssued(ctx context.Context, cand Candidate, model modelCoords, record *candidateRecord, state *PublicationStateResponse) (Result, bool, error) {
	head, contains, err := c.opts.Git.BranchContainsSHA(ctx, record.RepoURL, record.WorkBranch, record.CandidateSHA, cand.Auth)
	if err != nil {
		_, _ = c.a.Restart(ctx, RestartRequest{})
		return Result{}, true, nil //nolint:nilerr // A transient git probe failure schedules Restart and retries on the next tick.
	}
	if !contains || head != record.CandidateSHA {
		_, _ = c.a.Restart(ctx, RestartRequest{})
		return Result{}, true, nil
	}
	applied, err := c.a.RemoteUpdate(ctx, RemoteUpdateRequest{
		OpID: record.OpID, Worker: model.worker, Lease: model.lease, Epoch: model.epoch,
		Version: model.version, ExpectedVersion: state.RemoteTip, ExpectedGeneration: record.ExpectedGeneration,
	})
	if err != nil {
		return Result{}, true, err
	}
	if !applied.Applied {
		return Result{}, true, nil
	}
	records, err := c.loadRecords(ctx)
	if err != nil {
		return Result{}, true, err
	}
	records.RemoteTipSHA = record.CandidateSHA
	records.RemoteGeneration = state.RemoteGeneration + 1
	if err := c.saveRecords(ctx, records); err != nil {
		return Result{}, true, err
	}
	return Result{}, false, nil
}

func (c *Controller) stepRemote(ctx context.Context, cand Candidate, model modelCoords, record *candidateRecord) (Result, bool, error) {
	_, contains, err := c.opts.Git.BranchContainsSHA(ctx, record.RepoURL, record.WorkBranch, record.CandidateSHA, cand.Auth)
	if err != nil {
		return Result{}, true, nil //nolint:nilerr // A transient git probe failure leaves the candidate for a later reconcile tick.
	}
	if !contains {
		return Result{}, true, nil
	}
	ack, err := c.a.ReceiveAck(ctx, ReceiveAckRequest{Epoch: model.epoch})
	if err != nil {
		return Result{}, true, err
	}
	if !ack.Confirmed {
		return Result{}, true, nil
	}
	records, err := c.loadRecords(ctx)
	if err != nil {
		return Result{}, true, err
	}
	records.ConfirmedVersion = model.version
	records.ConfirmedSHA = record.CandidateSHA
	if err := c.saveRecords(ctx, records); err != nil {
		return Result{}, true, err
	}
	result, err := c.release(ctx, model, records, *record)
	return result, true, err
}

func (c *Controller) stepUnknown(ctx context.Context, cand Candidate, model modelCoords, record *candidateRecord, state *PublicationStateResponse) (Result, bool, error) {
	head, contains, err := c.opts.Git.BranchContainsSHA(ctx, record.RepoURL, record.WorkBranch, record.CandidateSHA, cand.Auth)
	if err != nil {
		return Result{}, true, nil //nolint:nilerr // A transient git probe failure leaves the candidate for a later reconcile tick.
	}
	observedVersion := "v0"
	observedGeneration := state.RemoteGeneration
	if contains && head == record.CandidateSHA {
		observedVersion = model.version
		observedGeneration = record.ExpectedGeneration + 1
	}
	observe, err := c.a.ObserveRemote(ctx, ObserveRemoteRequest{
		Epoch: model.epoch, Tip: observedVersion, Generation: observedGeneration, Readable: true,
	})
	if err != nil {
		return Result{}, true, err
	}
	if !observe.Observed {
		return Result{}, true, nil
	}
	rec, err := c.a.Reconcile(ctx, ReconcileRequest{Epoch: model.epoch})
	if err != nil {
		return Result{}, true, err
	}
	if !rec.Reconciled {
		return Result{}, true, nil
	}
	return Result{}, false, nil
}

func (c *Controller) release(ctx context.Context, model modelCoords, records publicationRecords, record candidateRecord) (Result, error) {
	state, err := c.a.GetPublicationState(ctx, PublicationGetStateRequest{})
	if err != nil {
		return Result{}, err
	}
	ctrl, err := c.control(ctx)
	if err != nil {
		return Result{}, err
	}
	if ctrl.Phase != "CONFIRMED" || state.ConfirmedVersion != model.version {
		return Result{}, nil
	}
	if records.ConfirmedSHA == "" {
		records.ConfirmedSHA = record.CandidateSHA
	}
	mergeReleased := state.MergeReleased
	if !mergeReleased {
		ack, rerr := c.a.ReleaseMerge(ctx, ReleaseRequest{Epoch: model.epoch})
		if rerr != nil {
			return Result{}, rerr
		}
		mergeReleased = ack.Released
	}
	downstreamReleased := state.DownstreamReleased
	if !downstreamReleased {
		ack, rerr := c.a.ReleaseDownstream(ctx, ReleaseRequest{Epoch: model.epoch})
		if rerr != nil {
			return Result{}, rerr
		}
		downstreamReleased = ack.Released
	}
	state, err = c.a.GetPublicationState(ctx, PublicationGetStateRequest{})
	if err != nil {
		return Result{}, err
	}
	result := Result{
		Confirmed:          ctrl.Phase == "CONFIRMED" && state.ConfirmedVersion == model.version,
		ConfirmedSHA:       record.CandidateSHA,
		MergeReleased:      state.MergeReleased || mergeReleased,
		DownstreamReleased: state.DownstreamReleased || downstreamReleased,
	}
	if result.Confirmed && (records.ConfirmedVersion != model.version || records.ConfirmedSHA != record.CandidateSHA) {
		records.ConfirmedVersion = model.version
		records.ConfirmedSHA = record.CandidateSHA
		if err := c.saveRecords(ctx, records); err != nil {
			return Result{}, err
		}
	}
	return result, nil
}

func (c *Controller) control(ctx context.Context) (PublicationCtrl, error) {
	ok, err := c.opts.StateManager.Contains(ctx, actorrt.KeyActorEnvelope)
	if err != nil {
		return PublicationCtrl{}, err
	}
	if !ok {
		return defaultPublicationCtrl(), nil
	}
	var env actorrt.PersistedEnvelope[PublicationCtrl, PublicationDomain]
	if err := c.opts.StateManager.Get(ctx, actorrt.KeyActorEnvelope, &env); err != nil {
		return PublicationCtrl{}, err
	}
	if env.Control.Phase == "" {
		return defaultPublicationCtrl(), nil
	}
	return env.Control, nil
}

func (c *Controller) loadRecords(ctx context.Context) (publicationRecords, error) {
	c.storeMu.Lock()
	defer c.storeMu.Unlock()
	ok, err := c.opts.StateManager.Contains(ctx, publicationRecordsKey) //nolint:tmgocheck // storeMu intentionally serializes transactional StateManager operations
	if err != nil {
		return publicationRecords{}, err
	}
	if !ok {
		return publicationRecords{Candidates: map[string]candidateRecord{}}, nil
	}
	var records publicationRecords
	if err := c.opts.StateManager.Get(ctx, publicationRecordsKey, &records); err != nil { //nolint:tmgocheck // storeMu intentionally serializes transactional StateManager operations
		return publicationRecords{}, err
	}
	if records.Candidates == nil {
		records.Candidates = map[string]candidateRecord{}
	}
	return records, nil
}

func (c *Controller) saveRecords(ctx context.Context, records publicationRecords) error {
	c.storeMu.Lock()
	defer c.storeMu.Unlock()
	if err := c.opts.StateManager.Set(ctx, publicationRecordsKey, records); err != nil { //nolint:tmgocheck // storeMu intentionally serializes transactional StateManager operations
		return err
	}
	return c.opts.StateManager.Save(ctx) //nolint:tmgocheck // storeMu intentionally serializes transactional StateManager operations
}

func (c *Controller) issuePush(_ string, epoch uint64, targetVersion, expectedOldVersion string, expectedGeneration uint64, lease string) (PushOutcome, error) {
	records, err := c.loadRecords(context.Background())
	if err != nil {
		return PushRejected, err
	}
	record, ok := records.Candidates[targetVersion]
	if !ok || record.Epoch != epoch || record.Lease != lease {
		return PushRejected, nil
	}
	auth := git.AuthConfig{TokenRef: record.TokenRef, SSHKeyRef: record.SSHKeyRef}
	head, contains, rerr := c.opts.Git.BranchContainsSHA(context.Background(), record.RepoURL, record.WorkBranch, record.CandidateSHA, auth)
	if rerr == nil && contains && head == record.CandidateSHA {
		return PushIssued, nil
	}
	if rerr != nil {
		return PushTimedOut, nil //nolint:nilerr // Git probe failures map to PushTimedOut so the caller can retry.
	}
	_ = expectedOldVersion
	_ = expectedGeneration
	if !c.opts.AllowPush || strings.TrimSpace(c.opts.WorkspaceDir) == "" {
		return PushTimedOut, nil
	}
	if err := c.opts.Git.PushCommit(context.Background(), c.opts.WorkspaceDir, record.RepoURL, record.WorkBranch, record.CandidateSHA, record.ExpectedOldSHAModel, auth); err != nil {
		return PushTimedOut, nil //nolint:nilerr // Push failures map to PushTimedOut so the caller can retry.
	}
	return PushIssued, nil
}

func validateCandidate(c Candidate) error {
	if strings.TrimSpace(c.RunID) == "" {
		return errors.New("publication: run id is required")
	}
	if strings.TrimSpace(c.Node) == "" {
		return errors.New("publication: node is required")
	}
	if strings.TrimSpace(c.RepoURL) == "" {
		return errors.New("publication: repo url is required")
	}
	if !git.IsValidCommitSHA(c.CandidateSHA) {
		return fmt.Errorf("publication: candidate sha %q is invalid", c.CandidateSHA)
	}
	if strings.TrimSpace(c.WorkBranch) == "" {
		return errors.New("publication: work branch is required")
	}
	if c.Epoch == 0 {
		return errors.New("publication: epoch must be > 0")
	}
	return nil
}

type modelCoords struct {
	version string
	epoch   uint64
	worker  string
	lease   string
}

// modelForEpoch maps an unbounded real epoch onto one of the two finite model
// slots. The mapping is only a slot selector: monotonic fencing is enforced by
// prepareEpoch against the durable real epoch, and every advancing epoch gets a
// fresh actor envelope, so both slots are always admissible from a clean model.
func modelForEpoch(epoch uint64) modelCoords {
	if epoch%2 == 1 {
		return modelCoords{version: "v1", epoch: 1, worker: "w1", lease: "l1"}
	}
	return modelCoords{version: "v2", epoch: 2, worker: "w2", lease: "l2"}
}

type gitEffects struct {
	controller *Controller
}

func (g *gitEffects) IsActorEffects() {}

func (g *gitEffects) IssuePush(opID string, epoch uint64, targetVersion, expectedOldVersion string, expectedGeneration uint64, lease string) (PushOutcome, error) {
	return g.controller.issuePush(opID, epoch, targetVersion, expectedOldVersion, expectedGeneration, lease)
}
