// Package domain holds the pure merge-queue decision logic of MergeActor.
//
// Nothing here may touch Dapr, the network, wall-clock time or the actor state
// manager: cmd/hookspurity enforces that at analysis time (HP001-HP005) so the
// same functions can be reused by the generated state machine and by the TLA+
// specification.
package domain

import (
	"fmt"
	"strings"
)

// TicketKey is the identity of one merge candidate as seen by the queue
// decisions. It is a plain value so the domain package stays free of the
// Actor's transport and persistence types.
type TicketKey struct {
	RunID          string
	MergeNodeAddr  string
	MergeEpoch     uint64
	SourceNodeAddr string
	SourceEpoch    uint64
}

// Matches reports whether two identities describe the same candidate attempt.
// The enqueue path uses it to deduplicate across the pending queue, the
// in-flight ticket and the terminal history.
func (k TicketKey) Matches(other TicketKey) bool {
	return k.RunID == other.RunID &&
		k.MergeNodeAddr == other.MergeNodeAddr &&
		k.MergeEpoch == other.MergeEpoch &&
		k.SourceNodeAddr == other.SourceNodeAddr &&
		k.SourceEpoch == other.SourceEpoch
}

// NormalizeKey trims the free-form identity fields so a candidate enqueued with
// surrounding whitespace deduplicates against its canonical form.
func NormalizeKey(k TicketKey) TicketKey {
	k.RunID = strings.TrimSpace(k.RunID)
	k.MergeNodeAddr = strings.TrimSpace(k.MergeNodeAddr)
	k.SourceNodeAddr = strings.TrimSpace(k.SourceNodeAddr)
	return k
}

// CancelFilter selects the tickets one CancelByRun call must abort. An empty
// field is a wildcard, which preserves the frozen request semantics.
type CancelFilter struct {
	RunID          string
	MergeNodeAddr  string
	SourceNodeAddr string
}

// Matches reports whether the ticket identity is selected by the filter.
func (f CancelFilter) Matches(k TicketKey) bool {
	if runID := strings.TrimSpace(f.RunID); runID != "" && strings.TrimSpace(k.RunID) != runID {
		return false
	}
	if mergeAddr := strings.TrimSpace(f.MergeNodeAddr); mergeAddr != "" && strings.TrimSpace(k.MergeNodeAddr) != mergeAddr {
		return false
	}
	if sourceAddr := strings.TrimSpace(f.SourceNodeAddr); sourceAddr != "" && strings.TrimSpace(k.SourceNodeAddr) != sourceAddr {
		return false
	}
	return true
}

// ClaimKey is the deterministic registry lease key of one dispatch attempt. It
// is stable across retries so a saturated or cancelled claim can always be
// released even when the registry never handed out a LeaseID (FR-019).
func ClaimKey(actorID, requestID string, attempt uint64) string {
	return fmt.Sprintf("merge/%s/%s/a%d", actorID, requestID, attempt)
}

// NextClaimKey is the key of the attempt that is about to be claimed.
func NextClaimKey(actorID, requestID string, committedAttempts uint64) string {
	return ClaimKey(actorID, requestID, committedAttempts+1)
}

// LatestStamp decides whether a delivered merge notification may be re-stamped
// with the newest target tip, and returns the stamped tip.
//
// The tip is only refreshed for a successful result of the same merge epoch that
// produced the latest tip: a cross-epoch notification keeps the SHA it was
// created with, which is what merge_test.go:1971 pins.
func LatestStamp(noticeEpoch, latestEpoch uint64, latestSHA, noticeSHA string, succeeded bool) (string, bool) {
	if !succeeded {
		return noticeSHA, false
	}
	if noticeEpoch != latestEpoch {
		return noticeSHA, false
	}
	if strings.TrimSpace(latestSHA) == "" {
		return noticeSHA, false
	}
	return latestSHA, true
}

// AdvanceLatestTarget folds one successful integration into the target tip.
// An empty candidate tip never rewinds the tracked branch, which is why the
// caller falls back to the previous SHA.
func AdvanceLatestTarget(latestEpoch uint64, latestSHA string, ticketEpoch uint64, candidateSHA string) (uint64, string) {
	if strings.TrimSpace(candidateSHA) == "" {
		return latestEpoch, latestSHA
	}
	return ticketEpoch, candidateSHA
}
