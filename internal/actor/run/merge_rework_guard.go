package run

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

const defaultMergeMaxReworks = 3

// mergeGateFailure identifies a deterministic rejection of the same integration inputs.
// Store the report digest, not a second copy of the potentially large gatekeeper output.
type mergeGateFailure struct {
	CandidateSHA string `json:"candidate_sha"`
	TargetSHA    string `json:"target_sha"`
	Fingerprint  string `json:"fingerprint"`
}

func mergeGateFailureFor(candidateSHA, targetSHA, report string, result runner.MergeCandidateResult) mergeGateFailure {
	candidateSHA, targetSHA = strings.TrimSpace(candidateSHA), strings.TrimSpace(targetSHA)
	if candidateSHA == "" || targetSHA == "" || len(result.ConflictFiles) != 0 {
		return mergeGateFailure{}
	}
	// The generated MergeActor retains the rendered report on terminal tickets and outbox
	// notices. Conflicts have a Git diagnostic instead of this gatekeeper report header.
	report = strings.TrimSpace(strings.ReplaceAll(report, "\r\n", "\n"))
	header, _, _ := strings.Cut(report, "\n")
	if !strings.HasPrefix(header, `Gatekeeper "`) || !strings.HasSuffix(header, `" failed:`) {
		if result.GatekeeperFailure == nil {
			return mergeGateFailure{}
		}
		data, err := json.Marshal(result.GatekeeperFailure)
		if err != nil {
			return mergeGateFailure{}
		}
		report = string(data)
	}
	digest := sha256.Sum256([]byte(report))
	return mergeGateFailure{CandidateSHA: candidateSHA, TargetSHA: targetSHA, Fingerprint: hex.EncodeToString(digest[:])}
}

func mergeNoticeCandidateSHA(st *persistedRunState, track MergeCandidateTrack, source string, epoch uint64) string {
	if track.CandidateCommitSHA != "" {
		return track.CandidateCommitSHA
	}
	// Older tracks did not pin the candidate SHA. Only use the publication from the epoch
	// that produced the notice, and use the same SHA selection as enqueue.
	rec := st.Nodes[source]
	if rec == nil || epoch == 0 || mergeCandidateEpoch(rec) != epoch {
		return ""
	}
	if rec.Kind == "merge" {
		return rec.CommitSHA
	}
	return publicationCandidateSHA(rec)
}

type mergeReworkDecision struct {
	transition    protocol.MergeTransition
	failure       mergeGateFailure
	terminalError string
}

func decideMergeRework(rec *nodeStateRecord, source string, track MergeCandidateTrack, sameEpoch bool, budget int, failure mergeGateFailure) mergeReworkDecision {
	decision := mergeReworkDecision{
		transition: protocol.LookupMergeTransition(track.State, protocol.MergeEvTicketReworkRequired, sameEpoch),
		failure:    failure,
	}
	// Only a fresh rejection can spend budget, replace the previous failure, or trip the circuit.
	if !decision.transition.IncrementReworkCount {
		return decision
	}
	switch {
	case failure.Fingerprint != "" && failure == rec.LastMergeGateFailures[source]:
		decision.terminalError = fmt.Sprintf("repeated identical merge gatekeeper failure for %s (candidate %s, target %s); rework stopped",
			source, failure.CandidateSHA, failure.TargetSHA)
	case rec.ReworkCounts[source] >= budget:
		decision.terminalError = fmt.Sprintf("merge rework for %s exceeded max_reworks (%d)", source, budget)
	}
	return decision
}

func recordMergeRework(rec *nodeStateRecord, source string, failure mergeGateFailure) {
	if rec.ReworkCounts == nil {
		rec.ReworkCounts = make(map[string]int)
	}
	rec.ReworkCounts[source]++
	if failure.Fingerprint == "" {
		delete(rec.LastMergeGateFailures, source)
		return
	}
	if rec.LastMergeGateFailures == nil {
		rec.LastMergeGateFailures = make(map[string]mergeGateFailure)
	}
	rec.LastMergeGateFailures[source] = failure
}
