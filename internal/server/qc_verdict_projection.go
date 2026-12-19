package server

import (
	"context"
	"sort"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/run"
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
	return sortProjectedQCVerdicts(s.collectShardQCVerdicts(ctx, runID, nodeAddr, currentEpoch))
}

func (s *Server) collectShardQCVerdicts(
	ctx context.Context,
	runID, nodeAddr string,
	currentEpoch uint64,
) map[projectedQCVerdictKey]runnerpkg.QCRoundVerdictSummary {
	seen := make(map[projectedQCVerdictKey]runnerpkg.QCRoundVerdictSummary)
	if s == nil || s.cfg.BlobStore == nil || nodeAddr == "" {
		return seen
	}
	if currentEpoch == 0 {
		currentEpoch = 1
	}
	for epoch := uint64(1); epoch <= currentEpoch; epoch++ {
		digest := s.readSessionRuntime(ctx, runID, nodeAddr, epoch)
		if digest == nil {
			continue
		}
		for _, entry := range digest.qcVerdicts {
			// The shard path is authoritative for copied shards (diverge copies a winning source
			// shard verbatim into destination epoch 1), so key by the destination epoch.
			seen[projectedQCVerdictKey{epoch: epoch, round: entry.summary.Round}] = entry.summary
		}
	}
	return seen
}

// projectNodeQCVerdictsForNode merges durable Nib verdict records, fenced authoritative Nib task
// history and legacy node-log shards keyed by destination (epoch, round).
func (s *Server) projectNodeQCVerdictsForNode(
	ctx context.Context,
	runID, nodeAddr, originalAddr string,
	sum *run.NodeRunSummary,
	currentEpoch uint64,
) []runnerpkg.QCRoundVerdictSummary {
	if s == nil {
		return nil
	}
	history := make(map[projectedQCVerdictKey]runnerpkg.QCRoundVerdictSummary)
	s.collectNibHistoryQCVerdicts(ctx, history, runID, nodeAddr, originalAddr, sum)
	durable := make(map[projectedQCVerdictKey]runnerpkg.QCRoundVerdictSummary)
	for _, addr := range uniqueQCVerdictAddrs(nodeAddr, originalAddr) {
		for key, summary := range s.collectDurableQCVerdicts(ctx, runID, addr) {
			durable[key] = summary
		}
	}
	maxEpoch := currentEpoch
	if sum != nil && sum.CurrentEpoch > maxEpoch {
		maxEpoch = sum.CurrentEpoch
	}
	for key := range history {
		if key.epoch > maxEpoch {
			maxEpoch = key.epoch
		}
	}
	for key := range durable {
		if key.epoch > maxEpoch {
			maxEpoch = key.epoch
		}
	}
	seen := s.collectShardQCVerdicts(ctx, runID, nodeAddr, maxEpoch)
	for key, summary := range history {
		seen[key] = summary
	}
	for key, summary := range durable {
		seen[key] = summary
	}
	return sortProjectedQCVerdicts(seen)
}

func uniqueQCVerdictAddrs(addrs ...string) []string {
	out := make([]string, 0, len(addrs))
	seen := make(map[string]struct{}, len(addrs))
	for _, addr := range addrs {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			continue
		}
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}
	return out
}

func (s *Server) collectNibHistoryQCVerdicts(
	ctx context.Context,
	seen map[projectedQCVerdictKey]runnerpkg.QCRoundVerdictSummary,
	runID, nodeAddr, originalAddr string,
	sum *run.NodeRunSummary,
) {
	if s == nil || sum == nil || strings.TrimSpace(sum.TaskID) == "" || !s.nibProxy().hasClient() {
		return
	}
	scope := nibTaskHistoryScope{
		TaskID:        sum.TaskID,
		RunID:         runID,
		CanonicalAddr: nodeAddr,
		OriginalAddr:  originalAddr,
		Generation:    sum.Generation,
	}
	query, err := s.queryNibTaskHistory(ctx, scope, 0)
	if err != nil || !query.Found {
		return
	}
	for _, event := range query.Events {
		logEvent := taskEventToDaemonLog(event)
		if logEvent.Kind != runnerpkg.QCVerdictSummaryKind {
			continue
		}
		summary, ok := runnerpkg.ParseQCRoundVerdictSummary(logEvent.Text)
		if !ok || summary.Round <= 0 {
			continue
		}
		eventRunID := strings.TrimSpace(logEvent.RunID)
		if eventRunID == "" {
			eventRunID = runID
		}
		eventNodeAddr := strings.TrimSpace(logEvent.NodeAddr)
		if eventNodeAddr == "" {
			eventNodeAddr = nodeAddr
		}
		// Backfill the durable archive from the fenced authoritative history so verdicts survive
		// bounded task windows, Nib restarts and MCP being disabled.
		s.persistNibQCVerdictEvent(ctx, event, eventRunID, eventNodeAddr)
		epoch := logEvent.Epoch
		if epoch == 0 {
			epoch = 1
		}
		seen[projectedQCVerdictKey{epoch: epoch, round: summary.Round}] = summary
	}
}

func (s *Server) collectDurableQCVerdicts(
	ctx context.Context,
	runID, nodeAddr string,
) map[projectedQCVerdictKey]runnerpkg.QCRoundVerdictSummary {
	out := make(map[projectedQCVerdictKey]runnerpkg.QCRoundVerdictSummary)
	for _, record := range s.readDurableQCVerdictRecords(ctx, runID, nodeAddr) {
		epoch := record.Epoch
		if epoch == 0 {
			epoch = 1
		}
		round := record.Summary.Round
		if round == 0 {
			round = record.Round
		}
		if round <= 0 {
			continue
		}
		out[projectedQCVerdictKey{epoch: epoch, round: round}] = record.Summary
	}
	return out
}

func sortProjectedQCVerdicts(
	seen map[projectedQCVerdictKey]runnerpkg.QCRoundVerdictSummary,
) []runnerpkg.QCRoundVerdictSummary {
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
