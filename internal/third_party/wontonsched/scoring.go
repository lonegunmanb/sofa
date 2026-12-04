// SPDX-License-Identifier: MPL-2.0
// Copyright (c) openwonton/openwonton contributors
// Portions ported and trimmed from github.com/openwonton/openwonton.
// See the LICENSE file in this directory for the full license text.

package wontonsched

// ResourceTuple is a (CPU, memory) capacity vector: milli-CPU and bytes.
type ResourceTuple struct {
	MilliCPU    int64
	MemoryBytes int64
}

// ResourceRequest is a workload demand plus its GPU intent.
type ResourceRequest struct {
	ResourceTuple
	RequestsGPU bool
}

// NodeCandidate is a schedulable node snapshot.
type NodeCandidate struct {
	ID              string
	Allocatable     ResourceTuple
	Used            ResourceTuple
	HealthyGPUCount int
}

// ScoringStrategy selects the ranking algorithm.
type ScoringStrategy string

const (
	// ScoringBinPack prefers fuller nodes.
	ScoringBinPack ScoringStrategy = "binpack"
	// ScoringSpread prefers emptier nodes.
	ScoringSpread ScoringStrategy = "spread"
	// GPUSoftAvoidancePenalty is subtracted from CPU-only workloads landing on GPU nodes.
	GPUSoftAvoidancePenalty float64 = 0.5
)

// AllocsFit reports whether used+req still fits in allocatable, strictly and overflow-free.
func AllocsFit(allocatable, used, req ResourceTuple) bool {
	return dimensionFits(allocatable.MilliCPU, used.MilliCPU, req.MilliCPU) &&
		dimensionFits(allocatable.MemoryBytes, used.MemoryBytes, req.MemoryBytes)
}

func dimensionFits(allocatable, used, req int64) bool {
	if allocatable < 0 || used < 0 || req < 0 {
		return false
	}
	if used > allocatable {
		return false
	}
	return req <= allocatable-used
}

// weightedUtilization returns the renormalised mean utilisation of the dimensions that
// actually exist on the node.
func weightedUtilization(allocatable, used ResourceTuple) (float64, bool) {
	var sum, weight float64
	if allocatable.MilliCPU > 0 {
		sum += 0.5 * clampFloat(float64(used.MilliCPU)/float64(allocatable.MilliCPU), 0, 1)
		weight += 0.5
	}
	if allocatable.MemoryBytes > 0 {
		sum += 0.5 * clampFloat(float64(used.MemoryBytes)/float64(allocatable.MemoryBytes), 0, 1)
		weight += 0.5
	}
	if weight == 0 {
		return 0, false
	}
	return sum / weight, true
}

// ScoreFitBinPack returns the weighted mean utilisation in [0, 1]; fuller scores higher.
func ScoreFitBinPack(allocatable, used ResourceTuple) float64 {
	u, ok := weightedUtilization(allocatable, used)
	if !ok {
		return 0
	}
	return u
}

// ScoreFitSpread returns one minus the weighted mean utilisation in [0, 1]; emptier
// scores higher.
func ScoreFitSpread(allocatable, used ResourceTuple) float64 {
	u, ok := weightedUtilization(allocatable, used)
	if !ok {
		return 1
	}
	return 1 - u
}

// ScoreCandidate scores one node for a request. The second result reports feasibility.
func ScoreCandidate(req ResourceRequest, node NodeCandidate, strategy ScoringStrategy) (float64, bool) {
	if !AllocsFit(node.Allocatable, node.Used, req.ResourceTuple) {
		return 0, false
	}
	var score float64
	switch strategy {
	case ScoringBinPack:
		score = ScoreFitBinPack(node.Allocatable, node.Used)
	case ScoringSpread:
		score = ScoreFitSpread(node.Allocatable, node.Used)
	default:
		return 0, false
	}
	if !req.RequestsGPU && node.HealthyGPUCount > 0 {
		score -= GPUSoftAvoidancePenalty
	}
	return score, true
}

// SelectCandidate returns the best feasible node. Ties break deterministically: a node
// without healthy GPUs wins for CPU-only requests, then the lexicographically lowest ID.
func SelectCandidate(req ResourceRequest, nodes []NodeCandidate, strategy ScoringStrategy) (NodeCandidate, bool) {
	var (
		best      NodeCandidate
		bestScore float64
		found     bool
	)
	for i := range nodes {
		score, ok := ScoreCandidate(req, nodes[i], strategy)
		if !ok {
			continue
		}
		if !found || betterCandidate(req, nodes[i], score, best, bestScore) {
			best, bestScore, found = nodes[i], score, true
		}
	}
	return best, found
}

func betterCandidate(req ResourceRequest, cand NodeCandidate, candScore float64, best NodeCandidate, bestScore float64) bool {
	if candScore != bestScore {
		return candScore > bestScore
	}
	if !req.RequestsGPU {
		candGPU := cand.HealthyGPUCount > 0
		bestGPU := best.HealthyGPUCount > 0
		if candGPU != bestGPU {
			return !candGPU
		}
	}
	return cand.ID < best.ID
}
