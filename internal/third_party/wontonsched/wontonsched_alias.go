// Package wontonsched is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain constant /
// variable / function forward to github.com/lonegunmanb/sofa/nib/sched. New code must
// import the nib package directly; slice 191 deletes this package.
package wontonsched

import (
	nibsched "github.com/lonegunmanb/sofa/nib/sched"
)

const (
	DefaultFloorMemoryBytes = nibsched.DefaultFloorMemoryBytes
	DefaultFloorMilliCPU    = nibsched.DefaultFloorMilliCPU
	GPUSoftAvoidancePenalty = nibsched.GPUSoftAvoidancePenalty
	ScoringBinPack          = nibsched.ScoringBinPack
	ScoringSpread           = nibsched.ScoringSpread
)

var (
	SupportedOperators = nibsched.SupportedOperators
)

type (
	Affinity         = nibsched.Affinity
	CPUSet           = nibsched.CPUSet
	Constraint       = nibsched.Constraint
	DeviceAccounter  = nibsched.DeviceAccounter
	DeviceAssignment = nibsched.DeviceAssignment
	DeviceInstance   = nibsched.DeviceInstance
	NodeCandidate    = nibsched.NodeCandidate
	NodeDeviceGroup  = nibsched.NodeDeviceGroup
	RequestedDevice  = nibsched.RequestedDevice
	ResourceRequest  = nibsched.ResourceRequest
	ResourceTuple    = nibsched.ResourceTuple
	ScoringStrategy  = nibsched.ScoringStrategy
)

func AllocsFit(p0 ResourceTuple, p1 ResourceTuple, p2 ResourceTuple) bool {
	return nibsched.AllocsFit(p0, p1, p2)
}

func NewCPUSet(p0 ...int) CPUSet {
	return nibsched.NewCPUSet(p0...)
}

func NewDeviceAccounter(p0 []NodeDeviceGroup, p1 []string) *DeviceAccounter {
	return nibsched.NewDeviceAccounter(p0, p1)
}

func ParseCPUSet(p0 string) (CPUSet, error) {
	r0, r1 := nibsched.ParseCPUSet(p0)
	return r0, r1
}

func ParseMemoryBytes(p0 string) (int64, error) {
	r0, r1 := nibsched.ParseMemoryBytes(p0)
	return r0, r1
}

func ParseMilliCPU(p0 string) (int64, error) {
	r0, r1 := nibsched.ParseMilliCPU(p0)
	return r0, r1
}

func ScoreCandidate(p0 ResourceRequest, p1 NodeCandidate, p2 ScoringStrategy) (float64, bool) {
	r0, r1 := nibsched.ScoreCandidate(p0, p1, p2)
	return r0, r1
}

func ScoreFitBinPack(p0 ResourceTuple, p1 ResourceTuple) float64 {
	return nibsched.ScoreFitBinPack(p0, p1)
}

func ScoreFitSpread(p0 ResourceTuple, p1 ResourceTuple) float64 {
	return nibsched.ScoreFitSpread(p0, p1)
}

func SelectCandidate(p0 ResourceRequest, p1 []NodeCandidate, p2 ScoringStrategy) (NodeCandidate, bool) {
	r0, r1 := nibsched.SelectCandidate(p0, p1, p2)
	return r0, r1
}
