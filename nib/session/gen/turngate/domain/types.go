// Package domain contains the pure, lock-free policy and subject-correlation
// primitives for the TurnGate state machine. It performs no I/O, retains no
// mutable package state, and has no wall-clock or randomness dependencies.
package domain

// Category is the strict tool classification used by TurnGate.
type Category string

const (
	CategoryUnspecified Category = "UNSPECIFIED"
	CategoryRead        Category = "READ"
	CategoryWrite       Category = "WRITE"
	CategoryExec        Category = "EXEC"
	CategoryMeta        Category = "META"
)

// ToolCategory is an alias kept for callers that mirror the protocol name.
type ToolCategory = Category

// ObservationChannel identifies which plugin transport produced an observation.
type ObservationChannel int

const (
	ObservationChannelUnknown    ObservationChannel = 0
	ObservationChannelHook       ObservationChannel = 1
	ObservationChannelStream     ObservationChannel = 2
	ObservationChannelPermission ObservationChannel = 3
)

// Channel aliases match the ordinal contract used by the plugin protocol.
const (
	ChannelHook       = ObservationChannelHook
	ChannelStream     = ObservationChannelStream
	ChannelPermission = ObservationChannelPermission
)

// ObservationKind classifies the lifecycle event carried by a ToolObservation.
type ObservationKind int

const (
	ObservationKindPreTool ObservationKind = iota
	ObservationKindPermission
	ObservationKindStreamStart
	ObservationKindStreamComplete
)

// ObservationKindHook is an alias for hook-side pre-tool observations.
const ObservationKindHook = ObservationKindPreTool

// ReadOnlyExecMode controls whether EXEC tools are permitted in read-only turns.
type ReadOnlyExecMode string

const (
	// ReadOnlyExecDeny is the fail-closed default: EXEC is denied.
	ReadOnlyExecDeny ReadOnlyExecMode = "deny"
	// ReadOnlyExecAllow permits EXEC while WRITE/unknown/non-whitelisted tools
	// remain hard-denied.
	ReadOnlyExecAllow ReadOnlyExecMode = "allow"
	// ReadOnlyExecPureReadOnly denies EXEC and is intended for isolated
	// read-only verification scenarios without an external filesystem guard.
	ReadOnlyExecPureReadOnly ReadOnlyExecMode = "pure_read_only"
)

// HostToolBarrierPolicy describes whether a host tool must wait for non-host
// in-flight tools to drain before it is allowed to proceed.
type HostToolBarrierPolicy string

const (
	BarrierNone         HostToolBarrierPolicy = "BARRIER_NONE"
	BarrierDrainNonHost HostToolBarrierPolicy = "BARRIER_DRAIN_NON_HOST"

	HostToolBarrierNone         = BarrierNone
	HostToolBarrierDrainNonHost = BarrierDrainNonHost
)

// BuiltinToolSpec is the handshake-declared metadata for a builtin tool.
type BuiltinToolSpec struct {
	Name               string
	Category           Category
	PathArgKeys        []string
	ExpectsStreamStart bool
}

// HostToolSpec is the handshake-declared metadata for a host-provided tool.
type HostToolSpec struct {
	Name                 string
	Category             Category
	PathArgKeys          []string
	ExpectsStreamStart   bool
	RequiresNonHostDrain bool
}

// ToolManifest is the immutable-by-convention view of registered tools.
type ToolManifest struct {
	Builtins             []BuiltinToolSpec
	HostTools            []HostToolSpec
	MCPReadOnlyWhitelist []string
}

// ToolSpec is the resolved classification for one tool name.
type ToolSpec struct {
	Name                 string
	Category             Category
	PathArgKeys          []string
	ExpectsStreamStart   bool
	Registered           bool
	IsMCP                bool
	AllowedMCP           bool
	IsHost               bool
	RequiresNonHostDrain bool
}

// TurnGateDomain is a pure value configuration passed to domain functions.
type TurnGateDomain struct {
	Manifest         ToolManifest
	ReadOnlyExecMode ReadOnlyExecMode
	WorkDir          string
	ReadOnly         bool
	PauseRequested   bool
	Paused           bool
}

// SubjectFingerprint is the deterministic Tier-2 subject identity for an
// observation.
type SubjectFingerprint struct {
	Category          Category
	ToolFamily        string
	PrimarySubject    string
	PrimarySubjectKey string
	ArgumentHash      string
}

// SlotFingerprint contains the matching fields of an in-flight slot.
type SlotFingerprint struct {
	EffectiveCategory   Category
	CanonicalToolFamily string
	SubjectKeys         []string
	BoundIDs            []string
	ArgumentHashes      []string
}

// InFlightSlot is a value snapshot of one approved or observed in-flight tool.
type InFlightSlot struct {
	SlotID                  string
	ToolName                string
	EffectiveCategory       Category
	CanonicalToolFamily     string
	SubjectKeys             []string
	ArgumentHashes          []string
	BoundIDs                []string
	ExpectsStreamStart      bool
	Approved                bool
	StreamStarted           bool
	Completed               bool
	ApprovedStep            int64
	ModelStepSeq            int64
	ReadOnlyReservationHeld bool
	HostTool                bool
	RequiresNonHostDrain    bool
	SubagentID              string
	Outcome                 string
}

// ToolObservation is one raw cross-channel event entering correlation.
type ToolObservation struct {
	Kind                  ObservationKind
	Channel               ObservationChannel
	ToolCallID            string
	ToolName              string
	Category              Category
	ArgumentsJSON         []byte
	ModifiedArgumentsJSON []byte
	PathArgKeys           []string
	WorkDir               string
	SubagentID            string
	ApprovedStep          int64
	ModelStepSeq          int64
	ReadOnlyReservation   bool
}

// Correlation tiers.
const (
	MatchTierNone    = 0
	MatchTierID      = 1
	MatchTierSubject = 2
)

// CorrelationResult reports how a ToolObservation was correlated.
type CorrelationResult struct {
	Matched       bool
	Created       bool
	IgnoredOrphan bool
	SlotID        string
	Tier          int
	Slot          InFlightSlot
	Reason        string
}

// ReadOnlyRequest carries the inputs for a read-only policy evaluation.
type ReadOnlyRequest struct {
	ToolName                string
	Category                Category
	EscalationCategory      Category
	ReadOnlyExecMode        ReadOnlyExecMode
	SubagentID              string
	PauseRequested          bool
	Paused                  bool
	ReadOnlyReservationHeld bool
	MetaDraftUsed           int
	MetaDraftLimit          int
}

// ReadOnlyDecision is the deterministic result of a read-only evaluation.
type ReadOnlyDecision struct {
	Allowed                    bool
	Code                       string
	Reason                     string
	EffectiveCategory          Category
	RollbackReadOnlyQuota      bool
	ChargeParentReadOnlyBucket bool
	MetaExempt                 bool
}

// ReclaimedSlot is one slot recovered as an abandoned pre-exec reservation.
type ReclaimedSlot struct {
	Slot                  InFlightSlot
	Reason                string
	RollbackReadOnlyQuota bool
}

// OrphanReclaimResult partitions slots into remaining and reclaimed values.
type OrphanReclaimResult struct {
	Slots     []InFlightSlot
	Reclaimed []ReclaimedSlot
}

// AdvisoryDelivery describes a synchronous advisory handoff.
type AdvisoryDelivery struct {
	Delivered []string
	Remaining []string
	Preserved bool
}

// HandoffState enumerates the handoff-draining denial situations.
type HandoffState int

const (
	HandoffNone HandoffState = iota
	HandoffDrainingReadOnly
	HandoffDrainingGraceExhausted
	HandoffCheckpointReady
)

// MetaDraftDecision reports whether a META draft is within its bounded quota.
type MetaDraftDecision struct {
	Allowed          bool
	Exempt           bool
	ChargeReadOnly   bool
	Exhausted        bool
	RemainingCredits int
}

// Clone functions keep slice ownership boundaries explicit.
func cloneStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneBuiltinSpecs(in []BuiltinToolSpec) []BuiltinToolSpec {
	if len(in) == 0 {
		return nil
	}
	out := make([]BuiltinToolSpec, len(in))
	for i, spec := range in {
		spec.PathArgKeys = cloneStrings(spec.PathArgKeys)
		out[i] = spec
	}
	return out
}

func cloneHostSpecs(in []HostToolSpec) []HostToolSpec {
	if len(in) == 0 {
		return nil
	}
	out := make([]HostToolSpec, len(in))
	for i, spec := range in {
		spec.PathArgKeys = cloneStrings(spec.PathArgKeys)
		out[i] = spec
	}
	return out
}

func cloneSlot(in InFlightSlot) InFlightSlot {
	in.SubjectKeys = cloneStrings(in.SubjectKeys)
	in.ArgumentHashes = cloneStrings(in.ArgumentHashes)
	in.BoundIDs = cloneStrings(in.BoundIDs)
	return in
}

func cloneSlots(in []InFlightSlot) []InFlightSlot {
	if len(in) == 0 {
		return nil
	}
	out := make([]InFlightSlot, len(in))
	for i, slot := range in {
		out[i] = cloneSlot(slot)
	}
	return out
}
