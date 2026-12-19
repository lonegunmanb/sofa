package server

import (
	"context"
	"sort"

	runnerpkg "github.com/lonegunmanb/sofa/internal/worker/runner"
)

type projectedQCVerdict struct {
	epoch   uint64
	summary runnerpkg.QCRoundVerdictSummary
}

// projectNodeQCVerdicts reads the node's persisted log shards across epochs and projects each
// qc_verdict_summary record into the ordered, deduplicated REST view.
func (s *Server) projectNodeQCVerdicts(
	ctx context.Context,
	runID, nodeAddr string,
	currentEpoch uint64,
) []runnerpkg.QCRoundVerdictSummary {
	if s == nil || s.cfg.BlobStore == nil || nodeAddr == "" {
		return nil
	}
	if currentEpoch == 0 {
		currentEpoch = 1
	}
	seen := make(map[projectedQCVerdictKey]runnerpkg.QCRoundVerdictSummary)
	for epoch := uint64(1); epoch <= currentEpoch; epoch++ {
		digest := s.readSessionRuntime(ctx, runID, nodeAddr, epoch)
		if digest == nil {
			continue
		}
		for _, entry := range digest.qcVerdicts {
			recordEpoch := entry.epoch
			if recordEpoch == 0 {
				recordEpoch = epoch
			}
			seen[projectedQCVerdictKey{epoch: recordEpoch, round: entry.summary.Round}] = entry.summary
		}
	}
	if len(seen) == 0 {
		return nil
	}
	projected := make([]projectedQCVerdict, 0, len(seen))
	for key, summary := range seen {
		projected = append(projected, projectedQCVerdict{epoch: key.epoch, summary: summary})
	}
	sort.Slice(projected, func(i, j int) bool {
		if projected[i].epoch != projected[j].epoch {
			return projected[i].epoch < projected[j].epoch
		}
		return projected[i].summary.Round < projected[j].summary.Round
	})
	out := make([]runnerpkg.QCRoundVerdictSummary, 0, len(projected))
	for _, item := range projected {
		out = append(out, item.summary)
	}
	return out
}

type projectedQCVerdictKey struct {
	epoch uint64
	round int
}
