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

// ClaimSlot prepares the queue head and asks ProcessRegistryActor for one worker
// slot. Every failure that happens *after* the registry granted a lease is
// reported as a launch failure instead, so the claim is always either committed
// or parked in ctrl.PendingReleases for compensation.
func (e *mergeEffects) ClaimSlot(claimKey string) (MergeClaimOutcome, error) {
	key := strings.TrimSpace(claimKey)
	if key == "" || key == noneValue {
		return MergeClaimPrepFault, nil
	}
	ctx := e.ctx()
	ctrl, dom, err := e.actor.snapshot(ctx)
	if err != nil {
		return "", err
	}
	ticketID := ticketByClaimKey(ctrl, dom, key)
	if ticketID == "" {
		return MergeClaimPrepFault, nil
	}
	ticket, ok := dom.Ticket(ticketID)
	if !ok {
		return MergeClaimPrepFault, nil
	}
	// The domain ticket is the authoritative owner of the current acquisition
	// key. A launch rejection retargets it at a fresh key before the sweep
	// closes the old one, so the control projection's pinned key can be one
	// attempt behind; claiming under the ticket's key keeps both in lockstep.
	if current := strings.TrimSpace(ticket.ClaimKey); current != "" && current != noneValue {
		key = current
	}
	candidate := ticket.Candidate
	// Reuse the timestamp BeginClaim persisted before the first attempt for this
	// acquisition key. The registry's deadline is immutable across retries, so a
	// fresh clock reading here would launder a stale request into a new admission.
	issuedAt := e.clock()
	if ticket.ClaimIssuedAt != 0 {
		issuedAt = time.Unix(0, ticket.ClaimIssuedAt).UTC()
	}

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

// ReleaseClaim compensates one claim. It only reports a claim as freed when the
// registry confirmed the release, so a transient registry failure can never
// silently drop a lease.
func (e *mergeEffects) ReleaseClaim(claimKey string) (MergeReleaseOutcome, error) {
	key := strings.TrimSpace(claimKey)
	if key == "" || key == noneValue {
		return MergeReleaseEmpty, nil
	}
	slots := e.slotManager
	if slots == nil {
		return MergeReleaseRetained, nil
	}
	ctx := e.ctx()
	key = e.releaseKey(ctx, key)
	var releaseErr error
	for attempt := 0; attempt < releaseAttempts; attempt++ {
		if _, releaseErr = slots.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseKey: key}); releaseErr == nil {
			e.held.forgetByLeaseKey(key)
			return MergeReleaseFreed, nil
		}
	}
	return MergeReleaseRetained, nil
}

// releaseKey resolves the key a retained release must target. The control
// pending-release set pins the key the turn saw, which is stale for a retried
// acquisition; the staged grant and the domain ticket both carry the key the
// registry actually handed out, so releasing that key can never strand a live
// lease under the ticket's newer key.
func (e *mergeEffects) releaseKey(ctx context.Context, pinned string) string {
	ctrl, dom, err := e.actor.snapshot(ctx)
	if err != nil {
		return pinned
	}
	ticketID := ticketByClaimKey(ctrl, dom, pinned)
	if ticketID == "" {
		ticketID = ticketByReleaseKey(dom, pinned)
	}
	if ticketID == "" {
		if key := historyReleaseKey(dom, pinned); key != "" {
			return key
		}
		return pinned
	}
	if claim, ok := e.held.peekClaim(ticketID); ok {
		if key := strings.TrimSpace(claim.leaseKey); key != "" && key != noneValue {
			return key
		}
	}
	if ticket, ok := dom.Ticket(ticketID); ok {
		// Candidate.LeaseKey is the key the registry actually granted for the
		// ticket's most recent attempt; ClaimKey is the next attempt after a
		// rejection. Releasing the granted key first can never strand a lease
		// behind a newer, never-granted acquisition key.
		if key := strings.TrimSpace(ticket.Candidate.LeaseKey); key != "" && key != noneValue {
			return key
		}
		if key := strings.TrimSpace(ticket.ClaimKey); key != "" && key != noneValue {
			return key
		}
	}
	if key := historyReleaseKey(dom, pinned); key != "" {
		return key
	}
	return pinned
}

// historyReleaseKey resolves a stale control-projection key against the durable
// terminal history. Settlement and cancellation drop the live ticket before the
// sweep runs, but the history row keeps the exact LeaseKey the registry granted
// - including a /retry chain - so the compensation releases the live lease
// instead of acknowledging the already-closed base key.
func historyReleaseKey(dom MergeDomain, pinned string) string {
	pinned = strings.TrimSpace(pinned)
	if pinned == "" || pinned == noneValue {
		return ""
	}
	for i := len(dom.History) - 1; i >= 0; i-- {
		key := strings.TrimSpace(dom.History[i].LeaseKey)
		if key == "" || key == noneValue {
			continue
		}
		if key == pinned || strings.HasPrefix(key, pinned+"/retry") {
			return key
		}
	}
	return ""
}

// ticketByReleaseKey finds the ticket whose current or last-granted claim key
// still names a live lease. A retained release can outlive the attempt that
// pinned it, so a stale key must resolve back to the ticket by its retry chain
// instead of being released blindly.
func ticketByReleaseKey(dom MergeDomain, key string) string {
	for ticketID, ticket := range dom.Tickets {
		if strings.TrimSpace(ticket.Candidate.LeaseKey) == key {
			return ticketID
		}
		current := strings.TrimSpace(ticket.ClaimKey)
		if current == key {
			return ticketID
		}
		if current != "" && strings.HasPrefix(current, key+"/retry") {
			return ticketID
		}
	}
	return ""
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

// ticketByClaimKey resolves the ctrl claim key back to its ticket. The control
// projection is authoritative because it is what the current turn pinned.
func ticketByClaimKey(ctrl MergeCtrl, dom MergeDomain, claimKey string) string {
	for _, ticketID := range candidateTicketIDs(ctrl, dom) {
		if strings.TrimSpace(ctrl.TicketClaims[ticketID]) == claimKey {
			return ticketID
		}
	}
	return ""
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
