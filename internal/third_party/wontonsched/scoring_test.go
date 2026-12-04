// SPDX-License-Identifier: MPL-2.0
// Copyright (c) openwonton/openwonton contributors
// Portions ported and trimmed from github.com/openwonton/openwonton.
// See the LICENSE file in this directory for the full license text.

package wontonsched

import (
	"math"
	"reflect"
	"testing"
)

const gib = int64(1) << 30

func TestAllocsFit(t *testing.T) {
	alloc := ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 * gib}
	tests := []struct {
		name  string
		alloc ResourceTuple
		used  ResourceTuple
		req   ResourceTuple
		want  bool
	}{
		{"empty node", alloc, ResourceTuple{}, ResourceTuple{MilliCPU: 1000, MemoryBytes: gib}, true},
		{"exactly at boundary", alloc, ResourceTuple{MilliCPU: 1000, MemoryBytes: gib}, ResourceTuple{MilliCPU: 3000, MemoryBytes: 15 * gib}, true},
		{"one milli cpu over", alloc, ResourceTuple{MilliCPU: 1000, MemoryBytes: gib}, ResourceTuple{MilliCPU: 3001, MemoryBytes: 15 * gib}, false},
		{"one byte over", alloc, ResourceTuple{MilliCPU: 1000, MemoryBytes: gib}, ResourceTuple{MilliCPU: 3000, MemoryBytes: 15*gib + 1}, false},
		{"zero request", alloc, ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 * gib}, ResourceTuple{}, true},
		{"used exceeds allocatable", alloc, ResourceTuple{MilliCPU: 5000}, ResourceTuple{}, false},
		{"negative allocatable cpu", ResourceTuple{MilliCPU: -1, MemoryBytes: 16 * gib}, ResourceTuple{}, ResourceTuple{}, false},
		{"negative allocatable memory", ResourceTuple{MilliCPU: 4000, MemoryBytes: -1}, ResourceTuple{}, ResourceTuple{}, false},
		{"negative used", alloc, ResourceTuple{MilliCPU: -1}, ResourceTuple{}, false},
		{"negative request", alloc, ResourceTuple{}, ResourceTuple{MilliCPU: -1}, false},
		{"zero allocatable dimension with zero demand", ResourceTuple{}, ResourceTuple{}, ResourceTuple{}, true},
		{"zero allocatable cpu with cpu demand", ResourceTuple{MemoryBytes: gib}, ResourceTuple{}, ResourceTuple{MilliCPU: 1}, false},
		{"zero allocatable memory with memory demand", ResourceTuple{MilliCPU: 1000}, ResourceTuple{}, ResourceTuple{MemoryBytes: 1}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := AllocsFit(tc.alloc, tc.used, tc.req); got != tc.want {
				t.Fatalf("AllocsFit(%+v, %+v, %+v) = %v, want %v", tc.alloc, tc.used, tc.req, got, tc.want)
			}
		})
	}
}

func TestAllocsFitZeroAndOverflow(t *testing.T) {
	if !AllocsFit(ResourceTuple{}, ResourceTuple{}, ResourceTuple{}) {
		t.Fatal("all-zero node must fit an all-zero request")
	}
	if AllocsFit(ResourceTuple{}, ResourceTuple{}, ResourceTuple{MemoryBytes: 1}) {
		t.Fatal("zero-capacity node must not fit a non-zero request")
	}
	if AllocsFit(ResourceTuple{MilliCPU: -1, MemoryBytes: -1}, ResourceTuple{}, ResourceTuple{}) {
		t.Fatal("negative allocatable must never fit")
	}
	if AllocsFit(ResourceTuple{MemoryBytes: math.MaxInt64}, ResourceTuple{MemoryBytes: math.MaxInt64 - 1}, ResourceTuple{MemoryBytes: 2}) {
		t.Fatal("used+req overflow must not fit")
	}
	if !AllocsFit(ResourceTuple{MemoryBytes: math.MaxInt64}, ResourceTuple{MemoryBytes: math.MaxInt64 - 1}, ResourceTuple{MemoryBytes: 1}) {
		t.Fatal("exact max boundary must fit")
	}
	if AllocsFit(ResourceTuple{MilliCPU: math.MaxInt64}, ResourceTuple{MilliCPU: math.MaxInt64}, ResourceTuple{MilliCPU: 1}) {
		t.Fatal("full CPU node must not fit another milli-CPU")
	}
}

func TestScoreFitBinPack(t *testing.T) {
	alloc := ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 * gib}
	tests := []struct {
		name  string
		alloc ResourceTuple
		used  ResourceTuple
		want  float64
	}{
		{"empty", alloc, ResourceTuple{}, 0},
		{"half loaded", alloc, ResourceTuple{MilliCPU: 2000, MemoryBytes: 8 * gib}, 0.5},
		{"fully loaded", alloc, ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 * gib}, 1},
		{"cpu only dimension", ResourceTuple{MilliCPU: 4000}, ResourceTuple{MilliCPU: 1000}, 0.25},
		{"memory only dimension", ResourceTuple{MemoryBytes: gib}, ResourceTuple{MemoryBytes: gib / 2}, 0.5},
		{"used above allocatable clamps", alloc, ResourceTuple{MilliCPU: 8000, MemoryBytes: 32 * gib}, 1},
		{"negative used clamps to zero", ResourceTuple{MilliCPU: 4000}, ResourceTuple{MilliCPU: -1000}, 0},
		{"both dimensions zero", ResourceTuple{}, ResourceTuple{}, 0},
		{"cpu heavy, memory empty", alloc, ResourceTuple{MilliCPU: 4000}, 0.5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ScoreFitBinPack(tc.alloc, tc.used)
			if math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("ScoreFitBinPack(%+v, %+v) = %v, want %v", tc.alloc, tc.used, got, tc.want)
			}
			if got < 0 || got > 1 {
				t.Fatalf("ScoreFitBinPack out of range: %v", got)
			}
		})
	}
}

func TestScoreFitSpread(t *testing.T) {
	alloc := ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 * gib}
	tests := []struct {
		name  string
		alloc ResourceTuple
		used  ResourceTuple
		want  float64
	}{
		{"empty", alloc, ResourceTuple{}, 1},
		{"half loaded", alloc, ResourceTuple{MilliCPU: 2000, MemoryBytes: 8 * gib}, 0.5},
		{"fully loaded", alloc, ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 * gib}, 0},
		{"cpu only dimension", ResourceTuple{MilliCPU: 4000}, ResourceTuple{MilliCPU: 1000}, 0.75},
		{"memory only dimension", ResourceTuple{MemoryBytes: gib}, ResourceTuple{MemoryBytes: gib / 2}, 0.5},
		{"used above allocatable clamps", alloc, ResourceTuple{MilliCPU: 8000, MemoryBytes: 32 * gib}, 0},
		{"both dimensions zero", ResourceTuple{}, ResourceTuple{}, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ScoreFitSpread(tc.alloc, tc.used)
			if math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("ScoreFitSpread(%+v, %+v) = %v, want %v", tc.alloc, tc.used, got, tc.want)
			}
			if got < 0 || got > 1 {
				t.Fatalf("ScoreFitSpread out of range: %v", got)
			}
		})
	}
}

func TestScoreCandidate(t *testing.T) {
	node := NodeCandidate{
		ID:              "node-a",
		Allocatable:     ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 * gib},
		Used:            ResourceTuple{MilliCPU: 2000, MemoryBytes: 8 * gib},
		HealthyGPUCount: 0,
	}
	cpuReq := ResourceRequest{ResourceTuple: ResourceTuple{MilliCPU: 1000, MemoryBytes: gib}}

	if score, ok := ScoreCandidate(cpuReq, node, ScoringBinPack); !ok || score != 0.5 {
		t.Fatalf("ScoreCandidate(binpack) = (%v,%v), want (0.5,true)", score, ok)
	}
	if score, ok := ScoreCandidate(cpuReq, node, ScoringSpread); !ok || score != 0.5 {
		t.Fatalf("ScoreCandidate(spread) = (%v,%v), want (0.5,true)", score, ok)
	}

	tooBig := ResourceRequest{ResourceTuple: ResourceTuple{MilliCPU: 5000}}
	if score, ok := ScoreCandidate(tooBig, node, ScoringBinPack); ok || score != 0 {
		t.Fatalf("ScoreCandidate(too big) = (%v,%v), want (0,false)", score, ok)
	}
	if score, ok := ScoreCandidate(cpuReq, node, ScoringStrategy("random")); ok || score != 0 {
		t.Fatalf("ScoreCandidate(unknown strategy) = (%v,%v), want (0,false)", score, ok)
	}

	gpuIdle := NodeCandidate{
		ID:              "gpu-a",
		Allocatable:     ResourceTuple{MilliCPU: 8000, MemoryBytes: 32 * gib},
		HealthyGPUCount: 2,
	}
	score, ok := ScoreCandidate(cpuReq, gpuIdle, ScoringBinPack)
	if !ok || score != -GPUSoftAvoidancePenalty {
		t.Fatalf("ScoreCandidate(cpu on idle gpu) = (%v,%v), want (%v,true)", score, ok, -GPUSoftAvoidancePenalty)
	}
	if score, ok := ScoreCandidate(cpuReq, gpuIdle, ScoringSpread); !ok || score != 0.5 {
		t.Fatalf("ScoreCandidate(spread cpu on idle gpu) = (%v,%v), want (0.5,true)", score, ok)
	}

	gpuReq := ResourceRequest{ResourceTuple: ResourceTuple{MilliCPU: 1000, MemoryBytes: gib}, RequestsGPU: true}
	if score, ok := ScoreCandidate(gpuReq, gpuIdle, ScoringBinPack); !ok || score != 0 {
		t.Fatalf("ScoreCandidate(gpu request, binpack) = (%v,%v), want (0,true)", score, ok)
	}
	if score, ok := ScoreCandidate(gpuReq, gpuIdle, ScoringSpread); !ok || score != 1 {
		t.Fatalf("ScoreCandidate(gpu request, spread) = (%v,%v), want (1,true)", score, ok)
	}

	noGPU := node
	noGPU.HealthyGPUCount = 0
	if score, ok := ScoreCandidate(gpuReq, noGPU, ScoringBinPack); !ok || score != 0.5 {
		t.Fatalf("ScoreCandidate(gpu request on cpu node) = (%v,%v), want (0.5,true)", score, ok)
	}
}

func binPackNodes() []NodeCandidate {
	return []NodeCandidate{
		{ID: "empty", Allocatable: ResourceTuple{MilliCPU: 8000, MemoryBytes: 32 * gib}},
		{ID: "half", Allocatable: ResourceTuple{MilliCPU: 8000, MemoryBytes: 32 * gib},
			Used: ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 * gib}},
	}
}

func TestSelectCandidateBinPackPrefersLoaded(t *testing.T) {
	req := ResourceRequest{ResourceTuple: ResourceTuple{MilliCPU: 1000, MemoryBytes: gib}}
	got, ok := SelectCandidate(req, binPackNodes(), ScoringBinPack)
	if !ok {
		t.Fatal("SelectCandidate returned ok=false")
	}
	if got.ID != "half" {
		t.Fatalf("SelectCandidate(binpack) = %q, want half", got.ID)
	}
}

func TestSelectCandidateSpreadPrefersEmpty(t *testing.T) {
	req := ResourceRequest{ResourceTuple: ResourceTuple{MilliCPU: 1000, MemoryBytes: gib}}
	got, ok := SelectCandidate(req, binPackNodes(), ScoringSpread)
	if !ok {
		t.Fatal("SelectCandidate returned ok=false")
	}
	if got.ID != "empty" {
		t.Fatalf("SelectCandidate(spread) = %q, want empty", got.ID)
	}
}

func TestSelectCandidateGPUSoftAvoidance(t *testing.T) {
	req := ResourceRequest{ResourceTuple: ResourceTuple{MilliCPU: 1000, MemoryBytes: gib}}
	nodes := []NodeCandidate{
		{ID: "gpu-idle", Allocatable: ResourceTuple{MilliCPU: 8000, MemoryBytes: 32 * gib}, HealthyGPUCount: 2},
		{ID: "cpu-half", Allocatable: ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 * gib},
			Used: ResourceTuple{MilliCPU: 2000, MemoryBytes: 8 * gib}},
	}
	for _, strategy := range []ScoringStrategy{ScoringBinPack, ScoringSpread} {
		got, ok := SelectCandidate(req, nodes, strategy)
		if !ok {
			t.Fatalf("SelectCandidate(%s) returned ok=false", strategy)
		}
		if got.ID != "cpu-half" {
			t.Fatalf("SelectCandidate(%s) = %q, want cpu-half", strategy, got.ID)
		}
	}
}

func TestSelectCandidateGPUFallbackAntiStarvation(t *testing.T) {
	cpuOnly := NodeCandidate{
		ID:          "cpu-full",
		Allocatable: ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 * gib},
		Used:        ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 * gib},
	}
	gpu := NodeCandidate{
		ID:              "gpu-idle",
		Allocatable:     ResourceTuple{MilliCPU: 8000, MemoryBytes: 32 * gib},
		HealthyGPUCount: 1,
	}
	req := ResourceRequest{ResourceTuple: ResourceTuple{MilliCPU: 1000, MemoryBytes: gib}}

	got, ok := SelectCandidate(req, []NodeCandidate{cpuOnly, gpu}, ScoringBinPack)
	if !ok {
		t.Fatal("anti-starvation: GPU fallback must still be selected")
	}
	if got.ID != "gpu-idle" {
		t.Fatalf("SelectCandidate = %q, want gpu-idle", got.ID)
	}
	if score, ok := ScoreCandidate(req, gpu, ScoringBinPack); !ok || score >= 0 {
		t.Fatalf("GPU fallback score = (%v,%v), want negative and eligible", score, ok)
	}

	if got, ok := SelectCandidate(req, []NodeCandidate{cpuOnly, gpu}, ScoringSpread); !ok || got.ID != "gpu-idle" {
		t.Fatalf("spread fallback = (%q,%v), want gpu-idle,true", got.ID, ok)
	}
}

func TestSelectCandidateGPURequestNoPenalty(t *testing.T) {
	req := ResourceRequest{ResourceTuple: ResourceTuple{MilliCPU: 1000, MemoryBytes: gib}, RequestsGPU: true}
	nodes := []NodeCandidate{
		{ID: "gpu-idle", Allocatable: ResourceTuple{MilliCPU: 8000, MemoryBytes: 32 * gib}, HealthyGPUCount: 2},
		{ID: "cpu-half", Allocatable: ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 * gib},
			Used: ResourceTuple{MilliCPU: 2000, MemoryBytes: 8 * gib}},
	}
	if score, ok := ScoreCandidate(req, nodes[0], ScoringSpread); !ok || score != 1 {
		t.Fatalf("GPU request on idle GPU node = (%v,%v), want (1,true)", score, ok)
	}
	if got, ok := SelectCandidate(req, nodes, ScoringSpread); !ok || got.ID != "gpu-idle" {
		t.Fatalf("SelectCandidate = (%q,%v), want gpu-idle,true", got.ID, ok)
	}
}

func TestSelectCandidateTieBreak(t *testing.T) {
	req := ResourceRequest{ResourceTuple: ResourceTuple{MilliCPU: 1000, MemoryBytes: gib}}
	alloc := ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 * gib}
	nodes := []NodeCandidate{
		{ID: "node-b", Allocatable: alloc},
		{ID: "node-a", Allocatable: alloc},
	}
	got, ok := SelectCandidate(req, nodes, ScoringBinPack)
	if !ok || got.ID != "node-a" {
		t.Fatalf("tie-break = (%q,%v), want node-a,true", got.ID, ok)
	}

	gpuNodes := []NodeCandidate{
		{ID: "gpu-b", Allocatable: alloc, HealthyGPUCount: 1},
		{ID: "gpu-a", Allocatable: alloc, HealthyGPUCount: 1},
	}
	got, ok = SelectCandidate(req, gpuNodes, ScoringBinPack)
	if !ok || got.ID != "gpu-a" {
		t.Fatalf("gpu tie-break = (%q,%v), want gpu-a,true", got.ID, ok)
	}
}

func TestSelectCandidateNoFit(t *testing.T) {
	req := ResourceRequest{ResourceTuple: ResourceTuple{MilliCPU: 1000}}
	zero := NodeCandidate{}

	if got, ok := SelectCandidate(req, nil, ScoringBinPack); ok || got != zero {
		t.Fatalf("nil nodes = (%+v,%v), want zero,false", got, ok)
	}
	if got, ok := SelectCandidate(req, []NodeCandidate{}, ScoringBinPack); ok || got != zero {
		t.Fatalf("empty nodes = (%+v,%v), want zero,false", got, ok)
	}
	full := []NodeCandidate{{ID: "full", Allocatable: ResourceTuple{MilliCPU: 1000},
		Used: ResourceTuple{MilliCPU: 1000}}}
	if got, ok := SelectCandidate(req, full, ScoringBinPack); ok || got != zero {
		t.Fatalf("no fitting nodes = (%+v,%v), want zero,false", got, ok)
	}
	fit := []NodeCandidate{{ID: "idle", Allocatable: ResourceTuple{MilliCPU: 4000}}}
	if got, ok := SelectCandidate(req, fit, ScoringStrategy("bogus")); ok || got != zero {
		t.Fatalf("unknown strategy = (%+v,%v), want zero,false", got, ok)
	}
}

func TestSelectCandidateDoesNotMutate(t *testing.T) {
	req := ResourceRequest{ResourceTuple: ResourceTuple{MilliCPU: 1000, MemoryBytes: gib}}
	nodes := []NodeCandidate{
		{ID: "gpu-idle", Allocatable: ResourceTuple{MilliCPU: 8000, MemoryBytes: 32 * gib}, HealthyGPUCount: 2},
		{ID: "cpu-half", Allocatable: ResourceTuple{MilliCPU: 4000, MemoryBytes: 16 * gib},
			Used: ResourceTuple{MilliCPU: 2000, MemoryBytes: 8 * gib}},
	}
	snapshot := make([]NodeCandidate, len(nodes))
	copy(snapshot, nodes)

	SelectCandidate(req, nodes, ScoringBinPack)
	if !reflect.DeepEqual(nodes, snapshot) {
		t.Fatalf("SelectCandidate mutated its input: %+v", nodes)
	}
}
