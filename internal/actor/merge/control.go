package merge

import (
	"slices"

	"github.com/lonegunmanb/sofa/internal/actor/merge/domain"
)

// mergeNoTicket is the sentinel a string control slot carries when it is empty,
// so the control projection stays a total function with no nullable fields.
const mergeNoTicket = "none"

// mergeCtrl is the replay-visible control projection of persistedMergeState.
//
// It intentionally duplicates a small, deterministic summary of the domain state
// instead of referencing it: the generated state machine and the TLA+ model both
// operate on ctrl only, and the domain blob is never interpreted by the model.
type mergeCtrl struct {
	Queue           []string `json:"queue,omitempty" tla:"kind=Seq, elem=IDs"`
	InFlight        string   `json:"in_flight,omitempty"`
	InFlightClaim   string   `json:"in_flight_claim,omitempty"`
	LatestEpoch     uint64   `json:"latest_epoch,omitempty"`
	PendingReleases []string `json:"pending_releases,omitempty" tla:"kind=Seq, elem=IDs"`
	// OutboxLen and OutboxHead mirror the durable envelope outbox so the control projection
	// alone tells the model whether an acknowledgement is still owed and which row is next.
	OutboxLen  int    `json:"outbox_len,omitempty"`
	OutboxHead string `json:"outbox_head,omitempty"`
}

// Clone deep-copies the two sequence fields so a staged control projection can
// never alias the live one.
func (c mergeCtrl) Clone() mergeCtrl {
	out := c
	out.Queue = slices.Clone(c.Queue)
	out.PendingReleases = slices.Clone(c.PendingReleases)
	return out
}

// InFlightRequestID returns the dispatched request id, or "" when idle.
func (c mergeCtrl) InFlightRequestID() string {
	if c.InFlight == mergeNoTicket {
		return ""
	}
	return c.InFlight
}

// mergeCtrlFromState derives the control projection from the domain state. It is
// a pure function of the state, which keeps every persisted envelope consistent
// with the domain blob it ships with.
func mergeCtrlFromState(state persistedMergeState) mergeCtrl {
	ctrl := mergeCtrl{
		InFlight:        mergeNoTicket,
		InFlightClaim:   mergeNoTicket,
		LatestEpoch:     state.LatestTargetEpoch,
		OutboxLen:       len(state.PendingAcks),
		OutboxHead:      mergeNoTicket,
		Queue:           make([]string, 0, len(state.Queue)),
		PendingReleases: make([]string, 0, len(state.PendingReleaseKeys)),
	}
	for _, ticket := range state.Queue {
		ctrl.Queue = append(ctrl.Queue, ticket.RequestID)
	}
	if state.InFlight != nil {
		ctrl.InFlight = nonEmpty(state.InFlight.RequestID, mergeNoTicket)
		ctrl.InFlightClaim = nonEmpty(state.InFlight.LeaseKey, mergeNoTicket)
	}
	if len(state.PendingAcks) > 0 {
		ctrl.OutboxHead = mergeOutboxMessageID(state.PendingAcks[0])
	}
	for _, key := range state.PendingReleaseKeys {
		if trimmed := nonEmpty(key, ""); trimmed != "" {
			ctrl.PendingReleases = append(ctrl.PendingReleases, trimmed)
		}
	}
	return ctrl
}

// headClaimKey is the deterministic claim key of the queue head when it is not
// yet in flight, used by the anti-starvation wake predicate.
func headClaimKey(actorID string, state persistedMergeState) string {
	if len(state.Queue) == 0 {
		return mergeNoTicket
	}
	return domain.NextClaimKey(nonEmpty(actorID, "merge"), state.Queue[0].RequestID, state.Queue[0].Attempt)
}

// needsWake reports whether the queue head still has work pending. It is the
// WakeSelf anti-starvation predicate: a coalesced wake that finds nothing to do
// must not clear a queue that is still non-empty.
func needsWake(state persistedMergeState) bool {
	return len(state.Queue) > 0 && state.InFlight == nil
}
