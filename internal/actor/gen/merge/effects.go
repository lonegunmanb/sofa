package merge

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	daprclient "github.com/dapr/go-sdk/client"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/blob"
)

// releaseAttempts bounds one registry release retry burst inside a sweep step.
// A failure that outlives the burst keeps the claim in ctrl.PendingReleases, so
// the durable "merge-claim-release-retry" reminder retries it instead of the
// error being swallowed (this is the slice-129c lease-leak fix).
const releaseAttempts = 3

// mergeEffects is the slow external adapter boundary of the generated actor. It
// is the only place that performs cross-actor I/O, and the generated turns only
// ever call it after releasing turnMu at a single-stack-frame cut point.
type mergeEffects struct {
	actor *MergeActor
	held  *staging

	clientProvider    func() daprclient.Client
	configResolver    mergetypes.ConfigResolver
	slotManager       mergetypes.SlotManager
	workerDispatcher  mergetypes.MergeWorkerDispatcher
	runNotifier       mergetypes.RunMergeNotifier
	reminderScheduler mergetypes.ReminderScheduler
	blobStore         blob.Store
	clock             func() time.Time
	slotRetryInterval time.Duration
	slotReminderName  string
	relayPublisher    relay.Publisher
	baseContext       func() context.Context
}

var _ MergeEffects = (*mergeEffects)(nil)

// IsActorEffects marks the type as generated-actor effects.
func (e *mergeEffects) IsActorEffects() {}

// ctx returns the context the boundary calls run under. The frozen effect
// signatures carry no context, so hosts inject one through Options.BaseContext.
func (e *mergeEffects) ctx() context.Context {
	return e.actor.baseContext()
}

func (e *mergeEffects) actorID() string {
	return e.actor.effectiveActorID()
}

// ClaimSlot prepares the ticket and asks ProcessRegistryActor for one worker
// slot. The persisted domain owns both the exact acquisition key and its first
// issuance timestamp; this adapter only forwards them, so a lost or retried RPC
// can never derive a fresh key or extend an immutable deadline.
func (e *mergeEffects) ClaimSlot(ticketID string) (MergeClaimOutcome, error) {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" || ticketID == noneValue {
		return MergeClaimPrepFault, nil
	}
	ctx := e.ctx()
	_, dom, err := e.actor.snapshot(ctx)
	if err != nil {
		return "", err
	}
	ticket, ok := dom.Ticket(ticketID)
	if !ok {
		return MergeClaimPrepFault, nil
	}
	issuance, ok := ticket.Issuance()
	if !ok || issuance.IssuedAt == 0 {
		// BeginClaim persists the first issuance before the effect crosses the
		// process boundary. A missing timestamp is a programming fault, not a
		// reason to sample the clock here.
		return MergeClaimPrepFault, nil
	}
	key := issuance.Key
	candidate := ticket.Candidate
	issuedAt := time.Unix(0, issuance.IssuedAt).UTC()

	resolvedEnv, secretKeys, prepErr := e.resolveCredentials(ctx, candidate)
	if prepErr != nil {
		e.held.stagePrepFault(ticketID, prepErr.Error())
		return MergeClaimPrepFault, nil
	}
	if regErr := e.registerBranch(ctx, ticketID, candidate, dom); regErr != nil {
		e.held.stagePrepFault(ticketID, regErr.Error())
		return MergeClaimPrepFault, nil
	}

	slots := e.slotManager
	if slots == nil {
		e.held.stagePrepFault(ticketID, "merge: slot manager unavailable")
		return MergeClaimPrepFault, nil
	}
	demand := sandboxspec.SchedulerDemandFor(candidate.Sandbox)
	requireHostSandbox := strings.TrimSpace(candidate.Sandbox.Runtime) == sandboxspec.HostRuntime
	requiredArch := candidate.RequiredArch
	if requireHostSandbox {
		// The merge runs directly on the worker machine, so the container
		// platform arch does not constrain which worker may serve it.
		requiredArch = ""
	}
	resp, claimErr := slots.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:           key,
		OwnerActorType:     ActorType,
		OwnerActorID:       e.actorID(),
		IssuedAt:           issuedAt,
		RequiredArch:       requiredArch,
		RequireHostSandbox: requireHostSandbox,
		RunID:              candidate.RunID,
		NodeAddr:           candidate.MergeNodeAddr,
		MilliCPU:           demand.MilliCPU,
		MemoryBytes:        demand.MemoryBytes,
		RequestedDevices:   demand.Devices,
		Constraints:        demand.Constraints,
		Affinities:         demand.Affinities,
		Tolerations:        slices.Clone(candidate.Tolerations),
		TaskKind:           registry.TaskKindMerge,
	})
	if claimErr != nil || resp == nil || !resp.Granted {
		// Saturated keeps the head queued: the generated turn arms the durable
		// slot-retry reminder, and a head that left the queue meanwhile parks the
		// claim key in ctrl.PendingReleases so the sweep compensates it.
		return MergeClaimSaturated, nil //nolint:nilerr // Claim saturation is reported through the effect outcome; the turn itself succeeds.
	}
	e.held.stageClaim(ticketID, registryClaim{
		leaseID:          resp.LeaseID,
		leaseKey:         responseLeaseKey(resp, key),
		processID:        resp.ProcessID,
		appID:            resp.AppID,
		devices:          slices.Clone(resp.DeviceIDs),
		allocatedDevices: slices.Clone(resp.AllocatedDevices),
		resolvedEnv:      resolvedEnv,
		secretKeys:       slices.Clone(secretKeys),
	})
	return MergeClaimGranted, nil
}

// ReleaseClaim compensates one ticket's acquisition. The domain resolves the
// exact granted ClaimKey from durable state (including the retry chain), so this
// adapter never selects or rewrites a key. It only reports a claim as freed when
// the registry confirmed the release, so a transient failure can never silently
// drop a lease.
func (e *mergeEffects) ReleaseClaim(ticketID string) (MergeReleaseOutcome, error) {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" || ticketID == noneValue {
		return MergeReleaseEmpty, nil
	}
	slots := e.slotManager
	if slots == nil {
		return MergeReleaseRetained, nil
	}
	ctx := e.ctx()
	_, dom, err := e.actor.snapshot(ctx)
	if err != nil {
		return "", err
	}
	key, ok := dom.ReleaseKeyForTicket(ticketID)
	if !ok {
		// A cancellation can land between the registry grant and the domain
		// commit. The staged grant is the exact key the registry handed out, so
		// compensate it instead of acknowledging a release that never happened.
		if claim, staged := e.held.peekClaim(ticketID); staged {
			key = strings.TrimSpace(claim.leaseKey)
		}
		if key == "" || key == noneValue {
			return MergeReleaseEmpty, nil
		}
	}
	var releaseErr error
	for attempt := 0; attempt < releaseAttempts; attempt++ {
		if _, releaseErr = slots.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseKey: key}); releaseErr == nil {
			e.held.forgetByLeaseKey(key)
			return MergeReleaseFreed, nil
		}
	}
	return MergeReleaseRetained, nil
}

// ReportSuspect marks the worker that owned a ticket's lease as suspect.
func (e *mergeEffects) ReportSuspect(ticketID string) (SuspectOutcome, error) {
	claim, ok := e.held.peekClaim(ticketID)
	if !ok || strings.TrimSpace(claim.processID) == "" {
		return SuspectIgnored, nil
	}
	slots := e.slotManager
	if slots == nil {
		return SuspectIgnored, nil
	}
	resp, err := slots.ReportSuspect(e.ctx(), &registry.ReportSuspectReq{
		ProcessID: claim.processID,
		Reason:    "merge: worker rejected the merge candidate",
	})
	if err != nil || resp == nil {
		return SuspectIgnored, nil //nolint:nilerr // Suspect reporting is best-effort and failure is represented by the outcome value.
	}
	return SuspectMarked, nil
}

// LaunchWorker pushes the claimed ticket to the assigned worker daemon.
func (e *mergeEffects) LaunchWorker(ticketID, claimKey string) (MergeLaunchOutcome, error) {
	ctx := e.ctx()
	_, dom, err := e.actor.snapshot(ctx)
	if err != nil {
		return "", err
	}
	ticket, ok := dom.Ticket(ticketID)
	if !ok {
		return MergeLaunchRejected, nil
	}
	candidate := ticket.Candidate

	dispatcher := e.workerDispatcher
	if dispatcher == nil {
		return MergeLaunchNoDispatcher, nil
	}
	claim, staged := e.held.peekClaim(ticketID)
	if !staged {
		claim = registryClaim{
			leaseID:   candidate.LeaseID,
			leaseKey:  candidate.LeaseKey,
			processID: candidate.WorkerProcessID,
			appID:     candidate.WorkerAppID,
			devices:   slices.Clone(candidate.AllocatedDevices),
		}
	}
	appID := strings.TrimSpace(candidate.WorkerAppID)
	if appID == "" {
		appID = claim.appID
	}
	if appID == "" {
		e.held.stageLaunchFault(ticketID, "merge: worker app id unavailable")
		return MergeLaunchRejected, nil
	}
	req := buildRunMergeCandidateRequest(e.actorID(), candidate, claim, maps.Clone(claim.resolvedEnv), slices.Clone(claim.secretKeys), e.presignedGetURLs(ctx, candidate.PlanBlobKey))

	resp, runErr := dispatcher.RunMergeCandidate(ctx, appID, req)
	if runErr != nil || !resp.Accepted {
		e.held.stageLaunchFault(ticketID, launchError(runErr, resp))
		if strings.TrimSpace(claim.processID) != "" {
			_, _ = e.ReportSuspect(ticketID)
		}
		return MergeLaunchRejected, nil
	}
	return MergeLaunchAccepted, nil
}

// resolveCredentials resolves the managed env and secret keys the merge sandbox
// needs. It returns an error describing the missing keys so the head ticket is
// failed with an actionable message instead of being dispatched blind.
func (e *mergeEffects) resolveCredentials(ctx context.Context, candidate mergetypes.CandidateTicket) (map[string]string, []string, error) {
	keys := collectRequiredKeys(candidate)
	if len(keys) == 0 {
		return nil, nil, nil
	}
	resolver := e.configResolver
	if resolver == nil {
		return nil, nil, errors.New("merge: config resolver unavailable for required keys")
	}
	resp, err := resolver.ResolveForNode(ctx, &config.ResolveForNodeReq{
		RunID:        candidate.RunID,
		Namespace:    candidate.Namespace,
		RunOverrides: maps.Clone(candidate.RunOverrides),
		Keys:         keys,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("resolve merge credentials: %w", err)
	}
	if resp == nil || len(resp.MissingKeys) > 0 {
		var missing []string
		if resp != nil {
			missing = resp.MissingKeys
		}
		return nil, nil, fmt.Errorf("missing required managed env/secret keys: %s", strings.Join(missing, ", "))
	}
	return maps.Clone(resp.Values), slices.Clone(resp.SecretKeys), nil
}

// registerBranch records the managed merge branch in the Run git ledger before
// the worker pushes to it. The async hosts register it upward before enqueueing,
// so this only runs for the standalone loopback configuration.
func (e *mergeEffects) registerBranch(ctx context.Context, ticketID string, candidate mergetypes.CandidateTicket, dom MergeDomain) error {
	if e.actor.isAsyncMode() || false {
		return nil
	}
	notifier := e.runNotifier
	if notifier == nil {
		return nil
	}
	pinBase := strings.TrimSpace(candidate.BaseSHA)
	if pinBase == "" && (dom.LatestTargetEpoch == 0 || dom.LatestTargetEpoch == candidate.MergeEpoch) {
		pinBase = dom.LatestTargetSHA
	}
	if err := notifier.RegisterManagedBranch(ctx, mergetypes.RegisterManagedBranchReq{
		RunID:    candidate.RunID,
		NodeAddr: candidate.MergeNodeAddr,
		Epoch:    candidate.MergeEpoch,
		RepoURL:  candidate.RepoURL,
		Branch:   candidate.TargetBranch,
		BaseSHA:  pinBase,
		Kind:     git.KindMergeBranch,
	}); err != nil {
		return fmt.Errorf("register merge branch %q: %w", candidate.TargetBranch, err)
	}
	return nil
}

// candidateTicketIDs enumerates every ticket the turn could be reasoning about:
// the queued ids, the in-flight id and the tracked domain tickets.
func candidateTicketIDs(ctrl MergeCtrl, dom MergeDomain) []string {
	seen := make(map[string]struct{}, len(ctrl.Queue)+1)
	out := make([]string, 0, len(ctrl.Queue)+1)
	for _, id := range ctrl.Queue {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if id := strings.TrimSpace(ctrl.InFlight); id != "" && id != noneValue {
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	for id := range dom.Tickets {
		if _, dup := seen[id]; !dup {
			out = append(out, id)
		}
	}
	return out
}

func responseLeaseKey(resp *registry.ClaimSlotResp, fallback string) string {
	if resp != nil {
		if key := strings.TrimSpace(resp.LeaseKey); key != "" {
			return key
		}
	}
	return fallback
}

func launchError(runErr error, resp daemon.RunMergeCandidateResponse) string {
	if runErr != nil {
		return runErr.Error()
	}
	if resp.AlreadyRunning {
		return "merge: worker already running this candidate"
	}
	return "worker rejected run_merge_candidate"
}
