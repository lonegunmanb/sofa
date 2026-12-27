package specgen

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// ComposePattern identifies one frozen cross-actor interaction skeleton. A
// declaration selects a pattern with `pattern=`, and a declaration without the
// attribute falls back to the module-name mapping of the built-in clusters.
type ComposePattern string

// Supported composition patterns.
const (
	ComposePatternOwnerRegistry  ComposePattern = "owner_registry"
	ComposePatternTaskRegistry   ComposePattern = "task_registry"
	ComposePatternControllerTask ComposePattern = "controller_task"
	ComposePatternTaskWorker     ComposePattern = "task_worker"
)

// ComposeClock is the optional discrete logical clock a cluster model advances.
// Max is either a decimal literal or the name of a declared //tla:bound.
type ComposeClock struct {
	Name string `json:"name"`
	Max  string `json:"max"`
}

// ComposeChannelKind distinguishes the two typed edges a composition records.
type ComposeChannelKind string

// Compose channel kinds.
const (
	ComposeChannelRPC    ComposeChannelKind = "rpc"
	ComposeChannelOutbox ComposeChannelKind = "outbox"
)

// ComposeChannel is one typed interaction edge of the topology IR. An RPC edge
// carries the callee operator; an outbox edge carries the boundary and handler.
type ComposeChannel struct {
	Kind                ComposeChannelKind `json:"kind"`
	From                string             `json:"from"`
	To                  string             `json:"to"`
	Op                  string             `json:"op"`
	Boundary            string             `json:"boundary,omitempty"`
	AllowTransientError bool               `json:"allow_transient_error,omitempty"`
}

// ComposeTopology is the generic composition IR: the participants, typed
// channels, finite model projection, optional clock and the cfg obligations.
// Every renderer consumes this value, so a cluster can never describe an edge,
// clock or invariant the Go source does not declare.
type ComposeTopology struct {
	Name         string               `json:"name"`
	Pattern      ComposePattern       `json:"pattern"`
	Owner        string               `json:"owner,omitempty"`
	OwnerOutbox  string               `json:"owner_outbox,omitempty"`
	ResultOp     string               `json:"result_op,omitempty"`
	OwnerPrefix  string               `json:"owner_prefix,omitempty"`
	Participants []ComposeParticipant `json:"participants"`
	Channels     []ComposeChannel     `json:"channels"`
	Wires        []ComposeWire        `json:"wires"`
	Outboxes     []ComposeOutbox      `json:"outboxes"`
	Projection   []ModelSetIR         `json:"model_sets,omitempty"`
	Bounds       []ModelBoundIR       `json:"model_bounds,omitempty"`
	ReplyDomains map[string][]string  `json:"reply_domains,omitempty"`
	TicketClaims []TicketClaimPair    `json:"ticket_claims,omitempty"`
	Clock        *ComposeClock        `json:"clock,omitempty"`
	Invariants   []string             `json:"invariants,omitempty"`
	Properties   []string             `json:"properties,omitempty"`
}

// ComposeClockPolicy says whether a pattern models a logical clock at all.
type ComposeClockPolicy int

const (
	ComposeClockForbidden ComposeClockPolicy = iota
	ComposeClockRequired
)

// ComposePatternSpec is the data-driven contract one pattern template needs.
type ComposePatternSpec struct {
	Template           string
	ParticipantCount   int
	OwnerActorDefault  string
	OwnerPrefix        string
	OwnerOutbox        string
	RegistryOutbox     string
	ResultOp           string
	NoticeOp           string
	RequiredOps        []string
	AllowedOps         []string
	RequiredDirections map[string]ComposeEdge
	TransientPolicy    map[string]bool
	RequiredReplies    map[string][]string
	RequiredSets       []string
	ExactSets          map[string][]string
	RequiredBounds     []string
	RequiresTickets    bool
	RequiresTicketSet  bool
	RequiredOutbox     *ComposeOutbox
	ExactOutbox        bool
	ClockPolicy        ComposeClockPolicy
	Invariants         []string
	Properties         []string
}

// ComposeEdge is the declared participant direction of one modelled channel.
// Both names are resolved //sofa:actor types, never compose-function receiver
// identifiers, so a reversed edge fails closed instead of rendering unchanged.
type ComposeEdge struct {
	From string
	To   string
}

// composePatternNames maps the historical module names to their pattern, so the
// pre-slice declarations keep working without editing contracts/actors.
var composePatternNames = map[string]ComposePattern{
	"TaskRegistryCluster": ComposePatternTaskRegistry,
	"ControllerTask":      ComposePatternControllerTask,
	"TaskWorkerCluster":   ComposePatternTaskWorker,
}

var composePatternIdentifier = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

var (
	tlaIdentifier   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	tlaDefinitionRE = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*(?:\([^)]*\))?\s*==`)
	tlaVarsTupleRE  = regexp.MustCompile(`(?s)vars\s*==\s*<<(.*?)>>`)
	tlaExtendsRE    = regexp.MustCompile(`(?m)^EXTENDS\s+(.+)$`)
	// composeTemplatePlaceholderRE matches the %UPPER_CASE% placeholder shape
	// used by every compose pattern template.
	composeTemplatePlaceholderRE = regexp.MustCompile(`%[A-Z][A-Z0-9_]*%`)
	// tlaModuleKeywords are reserved TLA+ words and built-in symbols that
	// cannot identify a module or variable. The set mirrors the pinned SANY
	// lexer's keyword tokens plus built-in constants SANY rejects semantically;
	// TLA+/TLC terminology such as FAIR, ALWAYS, EVENTUALLY and SYMMETRY is
	// valid as an identifier and must not be rejected.
	tlaModuleKeywords = map[string]bool{
		"MODULE": true, "EXTENDS": true, "CONSTANT": true, "CONSTANTS": true,
		"VARIABLE": true, "VARIABLES": true, "ASSUME": true, "ASSUMPTION": true,
		"AXIOM": true, "THEOREM": true, "INSTANCE": true, "LOCAL": true,
		"LET": true, "IN": true, "IF": true, "THEN": true, "ELSE": true,
		"CASE": true, "CHOOSE": true, "DOMAIN": true, "SUBSET": true,
		"UNION": true, "EXCEPT": true, "ENABLED": true, "UNCHANGED": true,
		"TRUE": true, "FALSE": true, "BOOLEAN": true, "STRING": true,
		"LAMBDA": true, "NEW": true, "ONLY": true, "OTHER": true, "PICK": true,
		"PROOF": true, "PROVE": true, "QED": true, "RECURSIVE": true,
		"SF_": true, "STATE": true, "SUFFICES": true, "TEMPORAL": true,
		"USE": true, "WF_": true, "WITH": true, "BY": true, "ACTION": true,
		"OBVIOUS": true, "OMITTED": true, "DEF": true, "DEFINE": true,
		"HIDE": true, "HAVE": true, "TAKE": true, "WITNESS": true,
		"PROPOSITION": true,
	}
)

// composeTemplatePlaceholders is the closed set of placeholders the compose
// renderer substitutes.
var composeTemplatePlaceholders = map[string]bool{
	"%MODULE%": true, "%DIRECTIVES%": true, "%OPS%": true,
	"%REPLY_VALUES%": true, "%TICKET_CLAIM%": true, "%INIT_QUEUE%": true,
	"%REPLY_DOMAINS%": true, "%OWNER_ACTOR%": true, "%OWNER_PREFIX%": true,
	"%OWNER_OUTBOX%": true, "%REGISTRY_OUTBOX%": true, "%RESULT_OP%": true,
	"%NOTICE_OP%": true, "%CLOCK_NAME%": true, "%CLOCK_MAX%": true,
}

// composeClockReserved names every lane and operator the controller template
// generates in its own scope. A clock must never shadow one of them, because
// TLA+ would reject (or silently reinterpret) the duplicate declaration.
var composeClockReserved = map[string]bool{
	"Naturals": true, "FiniteSets": true, "BOOLEAN": true, "TRUE": true, "FALSE": true,
	"vars": true, "NONE": true, "Phases": true, "Statuses": true, "Receipts": true,
	"Notices": true, "Ops": true, "ReplyValues": true, "TypeOK": true,
	"Init": true, "Tick": true, "Next": true, "Spec": true,
	"phase": true, "status": true, "task_state": true, "task_record": true,
	"canceled": true, "receipt": true, "acked": true, "adopted": true,
	"notice": true, "executions": true, "reauthorized": true,
	"ControllerSubmitTask": true, "ControllerCancelBeforeSubmit": true,
	"ControllerExpirePendingSubmit": true, "ControllerReauthorizeSubmit": true,
	"ControllerAckTerminal": true, "ControllerCollectAckedTerminal": true,
	"ControllerCrash": true, "ControllerRecover": true,
	"ControllerExpireLiveRecord": true, "ControllerDeliverCompletionNotice": true,
	"ControllerLoseTerminalReceipt": true, "ControllerFaultyNext": true,
	"ControllerFaultySpec": true,
	"TaskCreateRecord":     true, "TaskStartExecution": true, "TaskCompleteTask": true,
	"TaskLoseCompletionNotice": true, "TaskCancelTask": true,
	"ClusterInv_NoResurrectionAfterCancel":             true,
	"ClusterInv_NoDuplicateExecutionOnReauthorization": true,
}

var (
	composePatternMu    sync.RWMutex
	composePatternSpecs = []composePatternEntry{
		{
			pattern: ComposePatternOwnerRegistry,
			spec: ComposePatternSpec{
				Template:       composeModuleTemplate,
				OwnerOutbox:    "owner_outbox",
				RegistryOutbox: "registry_outbox",
				ResultOp:       "OwnerResult",
				OwnerPrefix:    "Owner",
				NoticeOp:       "OnWorkerDead",
				RequiredOps:    composeRequiredOps,
				AllowedOps:     composeRequiredOps,
				RequiredDirections: map[string]ComposeEdge{
					"ClaimSlot":     {From: composeRoleOwner, To: "ProcessRegistryActor"},
					"ReleaseSlot":   {From: composeRoleOwner, To: "ProcessRegistryActor"},
					"ReportSuspect": {From: composeRoleOwner, To: "ProcessRegistryActor"},
				},
				TransientPolicy:   map[string]bool{"ClaimSlot": false, "ReleaseSlot": true, "ReportSuspect": true},
				RequiredReplies:   composeRequiredReplyDomains,
				RequiredSets:      []string{"Workers", "Tickets", "Claims"},
				RequiredBounds:    []string{"MaxQueue", "MaxOutbox", "MaxFaults"},
				RequiresTickets:   true,
				RequiresTicketSet: true,
				RequiredOutbox:    &composeRequiredOutbox,
				ExactOutbox:       true,
				ClockPolicy:       ComposeClockForbidden,
				Invariants:        []string{"TypeOK", "ClusterInv_InFlightClaimConsistent"},
				Properties:        []string{"ClusterLive_NoLeakedClaimWhenIdle"},
			},
		},
		{
			pattern: ComposePatternTaskRegistry,
			spec: ComposePatternSpec{
				Template:    taskRegistryModuleTemplate,
				RequiredOps: []string{"ClaimSlot", "ReleaseSlot"},
				AllowedOps:  []string{"ClaimSlot", "ReleaseSlot"},
				RequiredDirections: map[string]ComposeEdge{
					"ClaimSlot":   {From: "TaskActor", To: "ProcessRegistryActor"},
					"ReleaseSlot": {From: "TaskActor", To: "ProcessRegistryActor"},
				},
				TransientPolicy: map[string]bool{"ClaimSlot": false, "ReleaseSlot": false},
				RequiredReplies: map[string][]string{"ClaimSlot": {"Granted"}, "ReleaseSlot": {"Freed"}},
				RequiredSets:    []string{"Workers", "Claims"},
				ClockPolicy:     ComposeClockForbidden,
				Invariants: []string{
					"TypeOK",
					"ClusterInv_UniqueLease",
					"ClusterInv_ClosedNeverReopened",
					"ClusterInv_ReleaseConsistent",
					"ClusterInv_DrainOwnership",
					"ClusterInv_SupersededStaysClosed",
					"ClusterInv_NoSupersededPendingOrDrain",
				},
				Properties: []string{
					"ClusterLive_NoLeaseAfterCancel",
					"ClusterLive_DrainEventuallyClears",
					"ClusterLive_NoGhostDrainStarvation",
				},
			},
		},
		{
			pattern: ComposePatternControllerTask,
			spec: ComposePatternSpec{
				Template:    controllerTaskModuleTemplate,
				RequiredOps: []string{"SubmitTask", "AckTerminal"},
				AllowedOps:  []string{"AckTerminal", "CancelTask", "GetTask", "ReauthorizeSubmit", "SubmitTask"},
				RequiredDirections: map[string]ComposeEdge{
					"AckTerminal":       {From: "Controller", To: "TaskActor"},
					"CancelTask":        {From: "Controller", To: "TaskActor"},
					"GetTask":           {From: "Controller", To: "TaskActor"},
					"ReauthorizeSubmit": {From: "Controller", To: "TaskActor"},
					"SubmitTask":        {From: "Controller", To: "TaskActor"},
				},
				TransientPolicy: map[string]bool{
					"AckTerminal": false, "CancelTask": false, "GetTask": false,
					"ReauthorizeSubmit": false, "SubmitTask": false,
				},
				RequiredSets:   []string{"Tasks"},
				RequiredBounds: []string{"MaxTime", "MaxExecutions", "SubmitDeadline", "ResultHorizon"},
				RequiredOutbox: &ComposeOutbox{From: "TaskActor", Boundary: "TASK_TO_CONTROLLER", To: "Controller", Handler: "OnTaskComplete"},
				ExactOutbox:    true,
				ClockPolicy:    ComposeClockRequired,
				Invariants:     []string{"TypeOK", "ClusterInv_NoResurrectionAfterCancel", "ClusterInv_NoDuplicateExecutionOnReauthorization"},
			},
		},
		{
			pattern: ComposePatternTaskWorker,
			spec: ComposePatternSpec{
				Template:    taskWorkerModuleTemplate,
				RequiredOps: []string{"StartTask", "PauseTask", "AbortTask", "StartExecution", "Checkpoint", "CompleteTask", "WaitForHuman"},
				AllowedOps:  []string{"StartTask", "PauseTask", "AbortTask", "StartExecution", "Checkpoint", "CompleteTask", "WaitForHuman"},
				RequiredDirections: map[string]ComposeEdge{
					"StartTask":      {From: "TaskActor", To: "TaskWorkerActor"},
					"PauseTask":      {From: "TaskActor", To: "TaskWorkerActor"},
					"AbortTask":      {From: "TaskActor", To: "TaskWorkerActor"},
					"StartExecution": {From: "TaskWorkerActor", To: "TaskActor"},
					"Checkpoint":     {From: "TaskWorkerActor", To: "TaskActor"},
					"CompleteTask":   {From: "TaskWorkerActor", To: "TaskActor"},
					"WaitForHuman":   {From: "TaskWorkerActor", To: "TaskActor"},
				},
				TransientPolicy: map[string]bool{
					"StartTask": false, "PauseTask": false, "AbortTask": false,
					"StartExecution": false, "Checkpoint": false, "CompleteTask": false, "WaitForHuman": false,
				},
				RequiredReplies: map[string][]string{
					"StartTask": {"Accepted", "Duplicate", "Stale"},
				},
				RequiredSets: []string{"Attempts", "Processes"},
				ExactSets: map[string][]string{
					"Attempts":  {"a1", "a2"},
					"Processes": {"p1", "p2"},
				},
				ClockPolicy: ComposeClockForbidden,
				Invariants: []string{
					"TypeOK",
					"ClusterInv_AtMostOneLiveAttempt",
					"ClusterInv_TerminalImmutable",
					"ClusterInv_WaitingAndPausedProtected",
					"ClusterInv_ReleaseObligationPreserved",
					"ClusterInv_CanceledTaskNeverLeaksUnabortedWorker",
					"ClusterInv_CanceledTerminalNeverOverwritten",
					"ClusterInv_EStopHarnessFirst",
					"ClusterInv_EStopCleanupAfterHarness",
					"ClusterInv_NoNewReserveWhileDraining",
				},
				Properties: []string{
					"ClusterLive_PauseAndTerminalConverge",
					"ClusterLive_CanceledWorkerEventuallyAborted",
				},
			},
		},
	}
)

type composePatternEntry struct {
	pattern ComposePattern
	spec    ComposePatternSpec
}

// lookupComposePattern returns a registered pattern contract under the read
// lock. Registered specs are immutable after insertion, so the returned value
// is safe to read concurrently.
func lookupComposePattern(pattern ComposePattern) (ComposePatternSpec, bool) {
	composePatternMu.RLock()
	defer composePatternMu.RUnlock()
	for _, entry := range composePatternSpecs {
		if entry.pattern == pattern {
			return entry.spec, true
		}
	}
	return ComposePatternSpec{}, false
}

// composePatternNamesList returns the registered pattern names in sorted order
// for deterministic diagnostics.
func composePatternNamesList() []string {
	composePatternMu.RLock()
	defer composePatternMu.RUnlock()
	names := make([]string, 0, len(composePatternSpecs))
	for _, entry := range composePatternSpecs {
		names = append(names, string(entry.pattern))
	}
	sort.Strings(names)
	return names
}

// RegisterComposePattern registers a custom cross-actor interaction pattern.
// Built-in and already registered names cannot be overwritten, and the spec is
// deep-copied so later caller mutations cannot race with generation.
func RegisterComposePattern(pattern ComposePattern, spec ComposePatternSpec) error {
	if !composePatternIdentifier.MatchString(string(pattern)) {
		return fmt.Errorf("specgen: compose pattern %q is invalid: names must match ^[a-z][a-z0-9_]*$", pattern)
	}
	if err := validateComposePatternSpec(spec); err != nil {
		return fmt.Errorf("specgen: compose pattern %q: %w", pattern, err)
	}
	clone := cloneComposePatternSpec(spec)
	composePatternMu.Lock()
	defer composePatternMu.Unlock()
	for _, entry := range composePatternSpecs {
		if entry.pattern == pattern {
			return fmt.Errorf("specgen: compose pattern %q is already registered and cannot be overwritten", pattern)
		}
	}
	composePatternSpecs = append(composePatternSpecs, composePatternEntry{pattern: pattern, spec: clone})
	return nil
}

func validateComposePatternSpec(spec ComposePatternSpec) error {
	if spec.Template == "" {
		return fmt.Errorf("templates cannot be empty")
	}
	if err := validateComposeTemplatePlaceholders(spec.Template); err != nil {
		return err
	}
	if spec.ClockPolicy != ComposeClockForbidden && spec.ClockPolicy != ComposeClockRequired {
		return fmt.Errorf("clock policy must be ComposeClockForbidden or ComposeClockRequired")
	}
	allowed := spec.AllowedOps
	if len(allowed) == 0 {
		allowed = spec.RequiredOps
	}
	for _, required := range spec.RequiredOps {
		if !containsString(allowed, required) {
			return fmt.Errorf("RequiredOps must be a subset of AllowedOps: %s is not allowed", required)
		}
		if _, ok := spec.RequiredDirections[required]; !ok {
			return fmt.Errorf("every AllowedOps entry requires a direction: %s has none", required)
		}
	}
	for _, op := range allowed {
		edge, ok := spec.RequiredDirections[op]
		if !ok {
			return fmt.Errorf("every AllowedOps entry requires a direction: %s has none", op)
		}
		if edge.From == "" || edge.To == "" {
			return fmt.Errorf("direction for %s must name both endpoints", op)
		}
	}
	return nil
}

// validateComposeTemplatePlaceholders rejects placeholder-shaped tokens the
// renderer cannot substitute, so a misspelled key never reaches an emitted
// module.
func validateComposeTemplatePlaceholders(template string) error {
	for _, token := range composeTemplatePlaceholderRE.FindAllString(template, -1) {
		if !composeTemplatePlaceholders[token] {
			return fmt.Errorf("template uses unsupported placeholder %s", token)
		}
	}
	return nil
}

// unresolvedComposePlaceholder returns the first placeholder-shaped token left
// after rendering, or the empty string when the module is complete.
func unresolvedComposePlaceholder(text string) string {
	return composeTemplatePlaceholderRE.FindString(text)
}

func cloneComposePatternSpec(spec ComposePatternSpec) ComposePatternSpec {
	clone := spec
	clone.RequiredOps = append([]string(nil), spec.RequiredOps...)
	clone.AllowedOps = append([]string(nil), spec.AllowedOps...)
	if len(clone.AllowedOps) == 0 {
		clone.AllowedOps = append([]string(nil), spec.RequiredOps...)
	}
	clone.RequiredSets = append([]string(nil), spec.RequiredSets...)
	clone.RequiredBounds = append([]string(nil), spec.RequiredBounds...)
	clone.Invariants = append([]string(nil), spec.Invariants...)
	clone.Properties = append([]string(nil), spec.Properties...)
	clone.RequiredDirections = cloneComposeEdges(spec.RequiredDirections)
	clone.TransientPolicy = cloneBoolMap(spec.TransientPolicy)
	clone.RequiredReplies = cloneReplyDomains(spec.RequiredReplies)
	clone.ExactSets = cloneReplyDomains(spec.ExactSets)
	if spec.RequiredOutbox != nil {
		outbox := *spec.RequiredOutbox
		clone.RequiredOutbox = &outbox
	}
	return clone
}

func cloneComposeEdges(in map[string]ComposeEdge) map[string]ComposeEdge {
	if in == nil {
		return nil
	}
	out := make(map[string]ComposeEdge, len(in))
	for key, edge := range in {
		out[key] = edge
	}
	return out
}

func cloneBoolMap(in map[string]bool) map[string]bool {
	if in == nil {
		return nil
	}
	out := make(map[string]bool, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

// resolveOwnerActor resolves the participant that fills a pattern's `$owner`
// sentinel or its direct %OWNER_ACTOR% reference.
func (u *ComposeUnit) resolveOwnerActor(spec ComposePatternSpec) (string, error) {
	if patternUsesOwner(spec) {
		return u.resolveSentinelOwner(spec)
	}
	owner := firstNonEmpty(u.Owner, spec.OwnerActorDefault)
	if strings.Contains(spec.Template, "%OWNER_ACTOR%") && owner == "" {
		return "", fmt.Errorf("pattern %s uses %%OWNER_ACTOR%% but no owner= or default is set", u.Pattern)
	}
	if owner != "" && !u.hasParticipant(owner) {
		return "", fmt.Errorf("//sofa:compose owner=%q is not a declared participant for pattern %s", owner, u.Pattern)
	}
	return owner, nil
}

func (u *ComposeUnit) hasParticipant(actor string) bool {
	for _, participant := range u.Participants {
		if participant.Actor == actor {
			return true
		}
	}
	return false
}

// resolveSentinelOwner resolves a `$owner` sentinel. Fixed peers come from
// every direction and the required outbox; the remaining participants are the
// candidates, narrowed by an explicit owner=.
func (u *ComposeUnit) resolveSentinelOwner(spec ComposePatternSpec) (string, error) {
	fixed := patternFixedPeers(spec)
	participants := make(map[string]bool, len(u.Participants))
	for _, participant := range u.Participants {
		participants[participant.Actor] = true
	}
	fixedSet := make(map[string]bool, len(fixed))
	for _, peer := range fixed {
		if !participants[peer] {
			return "", fmt.Errorf("%s is a fixed peer of pattern %s but is not a declared participant", peer, u.Pattern)
		}
		fixedSet[peer] = true
	}
	candidates := make([]string, 0, len(u.Participants))
	for _, participant := range u.Participants {
		if !fixedSet[participant.Actor] {
			candidates = append(candidates, participant.Actor)
		}
	}
	if u.Owner != "" {
		if !containsString(candidates, u.Owner) {
			if fixedSet[u.Owner] {
				return "", fmt.Errorf("//sofa:compose owner=%q is a fixed peer of pattern %s and cannot be the $owner", u.Owner, u.Pattern)
			}
			return "", fmt.Errorf("//sofa:compose owner=%q is not a candidate $owner for pattern %s", u.Owner, u.Pattern)
		}
		return u.Owner, nil
	}
	switch len(candidates) {
	case 1:
		return candidates[0], nil
	case 0:
		return "", fmt.Errorf("pattern %s $owner has no candidate participants: every participant is a fixed peer", u.Pattern)
	default:
		return "", fmt.Errorf("pattern %s $owner is ambiguous: found %d candidate participants (%s); set owner=", u.Pattern, len(candidates), strings.Join(candidates, ", "))
	}
}

func patternUsesOwner(spec ComposePatternSpec) bool {
	for _, edge := range spec.RequiredDirections {
		if edge.From == composeRoleOwner || edge.To == composeRoleOwner {
			return true
		}
	}
	if spec.RequiredOutbox == nil {
		return false
	}
	return spec.RequiredOutbox.From == composeRoleOwner || spec.RequiredOutbox.To == composeRoleOwner
}

func patternFixedPeers(spec ComposePatternSpec) []string {
	seen := map[string]bool{}
	add := func(actor string) {
		if actor != "" && actor != composeRoleOwner {
			seen[actor] = true
		}
	}
	ops := make([]string, 0, len(spec.RequiredDirections))
	for op := range spec.RequiredDirections {
		ops = append(ops, op)
	}
	sort.Strings(ops)
	for _, op := range ops {
		edge := spec.RequiredDirections[op]
		add(edge.From)
		add(edge.To)
	}
	if spec.RequiredOutbox != nil {
		add(spec.RequiredOutbox.From)
		add(spec.RequiredOutbox.To)
	}
	peers := make([]string, 0, len(seen))
	for peer := range seen {
		peers = append(peers, peer)
	}
	sort.Strings(peers)
	return peers
}

// resolveOwnerParams applies the declaration's owner-role overrides on top of
// the pattern defaults and rejects overrides a template cannot render.
func resolveOwnerParams(u *ComposeUnit, spec ComposePatternSpec, pattern ComposePattern) (string, string, string, error) {
	if u.OwnerOutbox != "" && !strings.Contains(spec.Template, "%OWNER_OUTBOX%") {
		return "", "", "", fmt.Errorf("//sofa:compose owner_outbox is not used by pattern %s", pattern)
	}
	if u.ResultOp != "" && !strings.Contains(spec.Template, "%RESULT_OP%") {
		return "", "", "", fmt.Errorf("//sofa:compose result_op is not used by pattern %s", pattern)
	}
	if u.OwnerPrefix != "" && !strings.Contains(spec.Template, "%OWNER_PREFIX%") {
		return "", "", "", fmt.Errorf("//sofa:compose owner_prefix is not used by pattern %s", pattern)
	}
	return firstNonEmpty(u.OwnerOutbox, spec.OwnerOutbox),
		firstNonEmpty(u.ResultOp, spec.ResultOp),
		firstNonEmpty(u.OwnerPrefix, spec.OwnerPrefix), nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// resolveRole expands the `$owner` sentinel to the resolved owner actor.
func (t *ComposeTopology) resolveRole(role string) string {
	if role == composeRoleOwner {
		return t.Owner
	}
	return role
}

// GenerateCompose renders one cross-actor cluster module from the generic
// topology IR. It selects the frozen pattern template, validates that the
// declaration matches the pattern, substitutes every derived value and renders
// the cfg obligations.
func GenerateCompose(unit *ComposeUnit) (tla, cfg []byte, err error) {
	if unit == nil {
		return nil, nil, fmt.Errorf("specgen: compose: nil unit")
	}
	topology, err := unit.Topology()
	if err != nil {
		return nil, nil, fmt.Errorf("specgen: compose %s: %w", unit.Name, err)
	}
	if err := topology.validate(); err != nil {
		return nil, nil, fmt.Errorf("specgen: compose %s: %w", unit.Name, err)
	}
	spec, ok := lookupComposePattern(topology.Pattern)
	if !ok {
		return nil, nil, fmt.Errorf("specgen: compose %s: pattern %q is not registered", unit.Name, topology.Pattern)
	}
	text := topology.renderModule(spec)
	if token := unresolvedComposePlaceholder(text); token != "" {
		return nil, nil, fmt.Errorf("specgen: compose %s: unresolved template placeholder %s", unit.Name, token)
	}
	return []byte(text), []byte(topology.renderConfig()), nil
}

// renderModule substitutes every derived value into the selected pattern's
// template. Validation and rendering share this function so an obligation can
// only name an operator the emitted module actually defines.
func (t *ComposeTopology) renderModule(spec ComposePatternSpec) string {
	return strings.NewReplacer(t.replacer(spec)...).Replace(spec.Template)
}

// Topology projects one parsed declaration into the generic composition IR.
func (u *ComposeUnit) Topology() (*ComposeTopology, error) {
	if u == nil {
		return nil, fmt.Errorf("specgen: compose: nil unit")
	}
	pattern, err := u.resolveComposePattern()
	if err != nil {
		return nil, err
	}
	spec, ok := lookupComposePattern(pattern)
	if !ok {
		return nil, fmt.Errorf("//sofa:compose pattern=%q is not registered", pattern)
	}
	owner, err := u.resolveOwnerActor(spec)
	if err != nil {
		return nil, err
	}
	ownerOutbox, resultOp, ownerPrefix, err := resolveOwnerParams(u, spec, pattern)
	if err != nil {
		return nil, err
	}
	topology := &ComposeTopology{
		Name:         u.Name,
		Pattern:      pattern,
		Owner:        owner,
		OwnerOutbox:  ownerOutbox,
		ResultOp:     resultOp,
		OwnerPrefix:  ownerPrefix,
		Participants: append([]ComposeParticipant(nil), u.Participants...),
		Wires:        append([]ComposeWire(nil), u.Wires...),
		Outboxes:     append([]ComposeOutbox(nil), u.Outboxes...),
		Projection:   append([]ModelSetIR(nil), u.ModelSets...),
		Bounds:       append([]ModelBoundIR(nil), u.ModelBounds...),
		ReplyDomains: cloneReplyDomains(u.ReplyDomains),
		TicketClaims: append([]TicketClaimPair(nil), u.TicketClaims...),
		Clock:        cloneClock(u.Clock),
		Invariants:   mergeObligations(spec.Invariants, u.Invariants),
		Properties:   mergeObligations(spec.Properties, u.Properties),
	}
	for _, wire := range u.Wires {
		topology.Channels = append(topology.Channels, ComposeChannel{
			Kind: ComposeChannelRPC, From: wire.CallerParticipant, To: wire.CalleeParticipant,
			Op: wire.Op, AllowTransientError: wire.AllowTransientError,
		})
	}
	for _, outbox := range u.Outboxes {
		topology.Channels = append(topology.Channels, ComposeChannel{
			Kind: ComposeChannelOutbox, From: outbox.From, To: outbox.To,
			Op: outbox.Handler, Boundary: outbox.Boundary,
		})
	}
	return topology, nil
}

// resolveComposePattern prefers an explicit pattern= and otherwise maps the
// historical module name to its pattern.
func (u *ComposeUnit) resolveComposePattern() (ComposePattern, error) {
	if raw := strings.TrimSpace(u.Pattern); raw != "" {
		pattern := ComposePattern(raw)
		if _, ok := lookupComposePattern(pattern); !ok {
			return "", fmt.Errorf("//sofa:compose pattern=%q is not supported (want %s)", raw, strings.Join(composePatternNamesList(), ", "))
		}
		return pattern, nil
	}
	pattern, ok := composePatternNames[u.Name]
	if !ok {
		names := make([]string, 0, len(composePatternNames))
		for name := range composePatternNames {
			names = append(names, name)
		}
		sort.Strings(names)
		return "", fmt.Errorf("//sofa:compose name=%q does not map to a supported composition pattern (want %s or an explicit pattern=)", u.Name, strings.Join(names, ", "))
	}
	return pattern, nil
}

// validate enforces the selected pattern's contract.
func (t *ComposeTopology) validate() error {
	spec, ok := lookupComposePattern(t.Pattern)
	if !ok {
		return fmt.Errorf("//sofa:compose pattern=%q is not registered", t.Pattern)
	}
	if err := t.validateHeader(spec); err != nil {
		return err
	}
	if err := t.validateOwnerParams(spec); err != nil {
		return err
	}
	if err := t.validateProjection(spec); err != nil {
		return err
	}
	if err := t.validateClock(spec); err != nil {
		return err
	}
	if err := t.validateWires(spec); err != nil {
		return err
	}
	if err := t.validateOutboxes(spec); err != nil {
		return err
	}
	if err := t.validateTicketClaims(spec); err != nil {
		return err
	}
	return t.validateObligations(spec)
}

func (t *ComposeTopology) validateHeader(spec ComposePatternSpec) error {
	if t.Name == "" {
		return fmt.Errorf("//sofa:compose is missing the name= field")
	}
	if !tlaIdentifier.MatchString(t.Name) || tlaModuleKeywords[t.Name] {
		return fmt.Errorf("//sofa:compose name=%q is not a valid TLA+ module identifier", t.Name)
	}
	if len(t.Participants) == 0 {
		return fmt.Errorf("//sofa:compose is missing the specs= field")
	}
	expected := spec.ParticipantCount
	if expected <= 0 {
		expected = 2
	}
	if len(t.Participants) != expected {
		return fmt.Errorf("pattern %s composes exactly %d participant specs, got %d", t.Pattern, expected, len(t.Participants))
	}
	return nil
}

// validateOwnerParams enforces the owner-role overrides that are substituted
// directly into TLA+ identifiers or quoted operator names.
func (t *ComposeTopology) validateOwnerParams(spec ComposePatternSpec) error {
	if strings.Contains(spec.Template, "%OWNER_OUTBOX%") && t.OwnerOutbox == "" {
		return fmt.Errorf("//sofa:compose owner_outbox is required by pattern %s", t.Pattern)
	}
	if t.OwnerOutbox != "" {
		if !tlaIdentifier.MatchString(t.OwnerOutbox) {
			return fmt.Errorf("//sofa:compose owner_outbox=%q is not a valid TLA+ identifier", t.OwnerOutbox)
		}
		if tlaModuleKeywords[t.OwnerOutbox] {
			return fmt.Errorf("//sofa:compose owner_outbox=%q is a reserved TLA+ keyword", t.OwnerOutbox)
		}
		if t.OwnerOutbox == t.Name {
			return fmt.Errorf("//sofa:compose owner_outbox=%q collides with the module name", t.OwnerOutbox)
		}
		if t.OwnerOutbox == spec.RegistryOutbox {
			return fmt.Errorf("//sofa:compose owner_outbox=%q collides with registry_outbox", t.OwnerOutbox)
		}
		if t.ownerOutboxTemplateSymbols(spec)[t.OwnerOutbox] {
			return fmt.Errorf("//sofa:compose owner_outbox=%q collides with a generated module symbol", t.OwnerOutbox)
		}
	}
	if strings.Contains(spec.Template, "%RESULT_OP%") && t.ResultOp == "" {
		return fmt.Errorf("//sofa:compose result_op is required by pattern %s", t.Pattern)
	}
	if t.ResultOp != "" && !tlaIdentifier.MatchString(t.ResultOp) {
		return fmt.Errorf("//sofa:compose result_op=%q is not a valid TLA+ identifier", t.ResultOp)
	}
	if strings.Contains(spec.Template, "%OWNER_PREFIX%") && t.OwnerPrefix == "" {
		return fmt.Errorf("//sofa:compose owner_prefix is required by pattern %s", t.Pattern)
	}
	if t.OwnerPrefix != "" {
		if !tlaIdentifier.MatchString(t.OwnerPrefix) {
			return fmt.Errorf("//sofa:compose owner_prefix=%q is not a valid TLA+ identifier", t.OwnerPrefix)
		}
		if tlaModuleKeywords[t.OwnerPrefix] {
			return fmt.Errorf("//sofa:compose owner_prefix=%q is a reserved TLA+ keyword", t.OwnerPrefix)
		}
	}
	return nil
}

func (t *ComposeTopology) validateProjection(spec ComposePatternSpec) error {
	if err := t.validateProjectionSymbols(spec); err != nil {
		return err
	}
	for _, name := range spec.RequiredSets {
		if _, err := t.modelSet(name); err != nil {
			return err
		}
	}
	if err := t.validateExactSets(spec); err != nil {
		return err
	}
	for _, name := range spec.RequiredBounds {
		if _, err := t.modelBound(name); err != nil {
			return err
		}
	}
	if !spec.RequiresTickets {
		return nil
	}
	tickets, err := t.modelSet("Tickets")
	if err != nil {
		return err
	}
	maxQueue, err := t.modelBound("MaxQueue")
	if err != nil {
		return err
	}
	if maxQueue < len(tickets.Values) {
		return fmt.Errorf("MaxQueue = %d cannot hold the %d declared tickets", maxQueue, len(tickets.Values))
	}
	return nil
}

// validateExactSets pins patterns whose template hardcodes canonical elements
// to the exact declared finite-set values, order-insensitively. Other patterns
// leave their set projections free within the template's symbolic ranges.
func (t *ComposeTopology) validateExactSets(spec ComposePatternSpec) error {
	names := make([]string, 0, len(spec.ExactSets))
	for name := range spec.ExactSets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		set, err := t.modelSet(name)
		if err != nil {
			return err
		}
		want := spec.ExactSets[name]
		if !sameStringMembers(set.Values, want) {
			return fmt.Errorf("//tla:model_set %s for pattern %s must declare exactly {%s}, got {%s}",
				name, t.Pattern, strings.Join(want, ", "), strings.Join(set.Values, ", "))
		}
	}
	return nil
}

func sameStringMembers(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	counts := make(map[string]int, len(want))
	for _, value := range want {
		counts[value]++
	}
	for _, value := range got {
		if counts[value] == 0 {
			return false
		}
		counts[value]--
	}
	return true
}

// validateProjectionSymbols rejects a finite-projection declaration whose name
// is not a TLA+ identifier, is declared twice, or shadows a name the selected
// template already generates. Rendering an `Init == 1` bound next to the
// generated `Init ==` state predicate would otherwise create a duplicate.
func (t *ComposeTopology) validateProjectionSymbols(spec ComposePatternSpec) error {
	generated := t.resolvedTemplateSymbols(spec)
	declared := map[string]string{}
	for _, set := range t.Projection {
		if err := validateProjectionName("model_set", set.Name, generated, declared); err != nil {
			return err
		}
	}
	for _, bound := range t.Bounds {
		if err := validateProjectionName("bound", bound.Name, generated, declared); err != nil {
			return err
		}
	}
	return nil
}

func validateProjectionName(directive, name string, generated map[string]bool, declared map[string]string) error {
	if !tlaIdentifier.MatchString(name) {
		return fmt.Errorf("//tla:%s %q is not a TLA+ identifier", directive, name)
	}
	if previous, ok := declared[name]; ok {
		return fmt.Errorf("//tla:%s %s is declared more than once (already a %s)", directive, name, previous)
	}
	if generated[name] {
		return fmt.Errorf("//tla:%s %s collides with a generated module symbol", directive, name)
	}
	declared[name] = directive
	return nil
}

// templateSymbols lists the variables and operators a frozen template declares.
// Projection names and the logical clock are validated against this set so a
// directive can never emit a duplicate definition.
func templateSymbols(template string) map[string]bool {
	masked := maskTLAComments(template)
	symbols := map[string]bool{}
	for _, line := range strings.Split(masked, "\n") {
		if match := tlaDefinitionRE.FindStringSubmatch(strings.TrimSpace(line)); match != nil {
			symbols[match[1]] = true
		}
	}
	for _, name := range tlaDeclaredVariables(masked) {
		symbols[name] = true
	}
	if match := tlaVarsTupleRE.FindStringSubmatch(masked); match != nil {
		for _, name := range strings.Split(match[1], ",") {
			if name = strings.TrimSpace(name); name != "" && !strings.Contains(name, "%") {
				symbols[name] = true
			}
		}
	}
	if match := tlaExtendsRE.FindStringSubmatch(masked); match != nil {
		for _, name := range strings.Split(match[1], ",") {
			if name = strings.TrimSpace(name); name != "" {
				symbols[name] = true
			}
		}
	}
	return symbols
}

// tlaDeclaredVariables extracts the names from standard VARIABLE/VARIABLES
// declarations, including continuation lines. Unresolved placeholders are
// skipped so the clock's own %CLOCK_NAME% slot is never treated as a symbol.
func tlaDeclaredVariables(template string) []string {
	lines := strings.Split(maskTLAComments(template), "\n")
	var names []string
	for i := 0; i < len(lines); i++ {
		rest, ok := tlaVariableDeclRest(lines[i])
		if !ok {
			continue
		}
		for i+1 < len(lines) && tlaVariableDeclContinues(rest, lines[i+1]) {
			i++
			rest += " " + strings.TrimSpace(lines[i])
		}
		names = append(names, tlaVariableTokens(rest)...)
	}
	return names
}

func tlaVariableDeclRest(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	for _, keyword := range []string{"VARIABLES", "VARIABLE"} {
		if trimmed == keyword {
			return "", true
		}
		if strings.HasPrefix(trimmed, keyword) {
			rest := trimmed[len(keyword):]
			if rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
				return strings.TrimSpace(rest), true
			}
		}
	}
	return "", false
}

func tlaVariableDeclContinues(rest, nextLine string) bool {
	trimmed := strings.TrimSpace(rest)
	if trimmed != "" && !strings.HasSuffix(trimmed, ",") {
		return false
	}
	return isIndented(nextLine) && strings.TrimSpace(nextLine) != ""
}

func tlaVariableTokens(rest string) []string {
	var names []string
	for _, token := range strings.Split(rest, ",") {
		token = strings.TrimSpace(token)
		if token != "" && tlaIdentifier.MatchString(token) && !strings.Contains(token, "%") {
			names = append(names, token)
		}
	}
	return names
}

// maskTLAComments blanks TLA+ block and line comments while preserving line
// breaks and quoted strings, so declaration scanning sees only active text.
func maskTLAComments(src string) string {
	out := []byte(src)
	for i := 0; i < len(src); {
		switch {
		case src[i] == '"':
			i = skipTLAString(src, i)
		case i+1 < len(src) && src[i] == '\\' && src[i+1] == '*':
			i = maskTLALineComment(src, out, i)
		case i+1 < len(src) && src[i] == '(' && src[i+1] == '*':
			i = maskTLABlockComment(src, out, i)
		default:
			i++
		}
	}
	return string(out)
}

func skipTLAString(src string, start int) int {
	i := start + 1
	for i < len(src) {
		if src[i] == '\\' && i+1 < len(src) {
			i += 2
			continue
		}
		if src[i] == '"' {
			return i + 1
		}
		i++
	}
	return i
}

func maskTLALineComment(src string, out []byte, start int) int {
	i := start
	for i < len(src) && src[i] != '\n' {
		out[i] = ' '
		i++
	}
	return i
}

func maskTLABlockComment(src string, out []byte, start int) int {
	depth := 0
	i := start
	for i < len(src) {
		if i+1 < len(src) && src[i] == '(' && src[i+1] == '*' {
			depth++
			out[i], out[i+1] = ' ', ' '
			i += 2
			continue
		}
		if i+1 < len(src) && src[i] == '*' && src[i+1] == ')' {
			depth--
			out[i], out[i+1] = ' ', ' '
			i += 2
			if depth == 0 {
				return i
			}
			continue
		}
		if src[i] != '\n' {
			out[i] = ' '
		}
		i++
	}
	return i
}

func isIndented(line string) bool {
	return len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
}

// ownerOutboxTemplateSymbols extracts template symbols with the owner outbox
// slot replaced by an unresolvable marker, so an override can be compared
// against every other generated symbol without colliding with itself.
func (t *ComposeTopology) ownerOutboxTemplateSymbols(spec ComposePatternSpec) map[string]bool {
	const outboxMarker = "%OWNER_OUTBOX_SYMBOL%"
	resolved := strings.NewReplacer(
		"%OWNER_OUTBOX%", outboxMarker,
		"%REGISTRY_OUTBOX%", spec.RegistryOutbox,
		"%OWNER_PREFIX%", t.OwnerPrefix,
	).Replace(spec.Template)
	return templateSymbols(resolved)
}

// resolvedTemplateSymbols substitutes the identifier-valued owner placeholders
// before extracting symbols, so a projection or clock directive cannot shadow a
// resolved state variable or action name.
func (t *ComposeTopology) resolvedTemplateSymbols(spec ComposePatternSpec) map[string]bool {
	resolved := strings.NewReplacer(
		"%OWNER_OUTBOX%", t.OwnerOutbox,
		"%REGISTRY_OUTBOX%", spec.RegistryOutbox,
		"%OWNER_PREFIX%", t.OwnerPrefix,
	).Replace(spec.Template)
	return templateSymbols(resolved)
}

func (t *ComposeTopology) validateClock(spec ComposePatternSpec) error {
	switch spec.ClockPolicy {
	case ComposeClockRequired:
		if t.Clock == nil {
			return fmt.Errorf("pattern %s requires //tla:logical_clock", t.Pattern)
		}
	case ComposeClockForbidden:
		if t.Clock != nil {
			return fmt.Errorf("pattern %s does not model a logical clock", t.Pattern)
		}
	}
	if t.Clock == nil {
		return nil
	}
	name := strings.TrimSpace(t.Clock.Name)
	max := strings.TrimSpace(t.Clock.Max)
	if name == "" {
		return fmt.Errorf("//tla:logical_clock is missing the name= field")
	}
	if !tlaIdentifier.MatchString(name) {
		return fmt.Errorf("//tla:logical_clock name=%q is not a TLA+ identifier", name)
	}
	if tlaModuleKeywords[name] {
		return fmt.Errorf("//tla:logical_clock name=%q is a reserved TLA+ keyword", name)
	}
	if composeClockReserved[name] || t.resolvedTemplateSymbols(spec)[name] {
		return fmt.Errorf("//tla:logical_clock name=%q collides with a generated variable or operator", name)
	}
	if name == t.Name {
		return fmt.Errorf("//tla:logical_clock name=%q collides with the module name", name)
	}
	if _, err := t.modelSet(name); err == nil {
		return fmt.Errorf("//tla:logical_clock name=%q collides with a model set", name)
	}
	if _, err := t.modelBound(name); err == nil {
		return fmt.Errorf("//tla:logical_clock name=%q collides with a model bound", name)
	}
	if max == "" {
		return fmt.Errorf("//tla:logical_clock is missing the max= field")
	}
	limit, err := t.clockLimit()
	if err != nil {
		return err
	}
	if limit < 0 {
		return fmt.Errorf("//tla:logical_clock max=%s cannot contain the initial value 0", max)
	}
	return nil
}

// clockLimit resolves max= to the finite upper bound it names.
func (t *ComposeTopology) clockLimit() (int, error) {
	max := strings.TrimSpace(t.Clock.Max)
	if limit, err := strconv.Atoi(max); err == nil {
		return limit, nil
	}
	limit, err := t.modelBound(max)
	if err != nil {
		return 0, fmt.Errorf("//tla:logical_clock max=%s is neither a declared bound nor an integer", max)
	}
	return limit, nil
}

func (t *ComposeTopology) validateWires(spec ComposePatternSpec) error {
	wired := map[string]bool{}
	for _, wire := range t.Wires {
		if wired[wire.Op] {
			return fmt.Errorf("actorspec.WireRPC declares the %s edge more than once", wire.Op)
		}
		wired[wire.Op] = true
	}
	for _, op := range spec.RequiredOps {
		if !wired[op] {
			return fmt.Errorf("actorspec.WireRPC is missing the %s edge", op)
		}
	}
	wiredOps := make([]string, 0, len(wired))
	for op := range wired {
		wiredOps = append(wiredOps, op)
	}
	sort.Strings(wiredOps)
	for _, op := range wiredOps {
		if err := t.validateReplyDomain(op, spec.RequiredReplies[op]); err != nil {
			return err
		}
		if !containsString(spec.AllowedOps, op) {
			return fmt.Errorf("actorspec.WireRPC declares the %s edge, which the cluster model does not describe", op)
		}
	}
	for _, wire := range t.Wires {
		want, ok := spec.RequiredDirections[wire.Op]
		if !ok {
			return fmt.Errorf("actorspec.WireRPC %s has no declared participant direction", wire.Op)
		}
		want.From = t.resolveRole(want.From)
		want.To = t.resolveRole(want.To)
		if wire.CallerParticipant != want.From || wire.CalleeParticipant != want.To {
			return fmt.Errorf("actorspec.WireRPC %s must run %s -> %s, got %s -> %s",
				wire.Op, want.From, want.To, wire.CallerParticipant, wire.CalleeParticipant)
		}
		if wire.AllowTransientError != spec.TransientPolicy[wire.Op] {
			return fmt.Errorf("actorspec.WireRPC %s has the wrong transient-error policy: got %t, want %t",
				wire.Op, wire.AllowTransientError, spec.TransientPolicy[wire.Op])
		}
	}
	return nil
}

func (t *ComposeTopology) validateReplyDomain(op string, required []string) error {
	if len(required) == 0 {
		return nil
	}
	declared := t.ReplyDomains[op]
	if len(declared) == 0 {
		return fmt.Errorf("//tla:wire_reply is missing the %s reply domain", op)
	}
	for _, outcome := range required {
		if !containsString(declared, outcome) {
			return fmt.Errorf("//tla:wire_reply %s does not declare the %q reply the cluster model handles", op, outcome)
		}
	}
	return nil
}

func (t *ComposeTopology) validateOutboxes(spec ComposePatternSpec) error {
	if spec.RequiredOutbox == nil {
		if len(t.Outboxes) != 0 {
			return fmt.Errorf("the %s cluster model has no consuming outbox, got %d", t.Pattern, len(t.Outboxes))
		}
		return nil
	}
	if len(t.Outboxes) == 0 {
		return fmt.Errorf("actorspec.WireOutbox is missing, so the cluster has no consuming outbox")
	}
	if len(t.Outboxes) > 1 {
		return fmt.Errorf("the cluster model describes exactly one consuming outbox, got %d", len(t.Outboxes))
	}
	want, got := *spec.RequiredOutbox, t.Outboxes[0]
	want.From = t.resolveRole(want.From)
	want.To = t.resolveRole(want.To)
	if !spec.ExactOutbox {
		if got.Boundary != want.Boundary || got.Handler != want.Handler {
			return fmt.Errorf("actorspec.WireOutbox must route %s to %s, got {%s, %s}", want.Boundary, want.Handler, got.Boundary, got.Handler)
		}
		return nil
	}
	if got != want {
		return fmt.Errorf("actorspec.WireOutbox must be {%s, %s, %s, %s}, got {%s, %s, %s, %s}",
			want.From, want.Boundary, want.To, want.Handler, got.From, got.Boundary, got.To, got.Handler)
	}
	return nil
}

func (t *ComposeTopology) validateTicketClaims(spec ComposePatternSpec) error {
	if !spec.RequiresTicketSet {
		return nil
	}
	tickets, err := t.modelSet("Tickets")
	if err != nil {
		return err
	}
	claims, err := t.modelSet("Claims")
	if err != nil {
		return err
	}
	if len(t.TicketClaims) == 0 {
		return fmt.Errorf("actorspec.TicketClaim is missing, so the model cannot relate a ticket to its claim")
	}
	paired := map[string]bool{}
	for _, pair := range t.TicketClaims {
		if !tickets.Has(pair.Ticket) {
			return fmt.Errorf("actorspec.TicketClaim names ticket %q which is not declared in //tla:model_set Tickets", pair.Ticket)
		}
		if !claims.Has(pair.Claim) {
			return fmt.Errorf("actorspec.TicketClaim names claim %q which is not declared in //tla:model_set Claims", pair.Claim)
		}
		if paired[pair.Ticket] {
			return fmt.Errorf("actorspec.TicketClaim pairs ticket %q more than once", pair.Ticket)
		}
		paired[pair.Ticket] = true
	}
	for _, ticket := range tickets.Values {
		if !paired[ticket] {
			return fmt.Errorf("actorspec.TicketClaim does not pair ticket %q", ticket)
		}
	}
	return nil
}

// validateObligations rejects a cfg entry that the emitted module does not
// define or that cannot serve in its requested role. Pattern defaults are
// always retained by mergeObligations, so a custom directive can add checks but
// never silently drop the blueprint's checks.
func (t *ComposeTopology) validateObligations(spec ComposePatternSpec) error {
	module := t.renderModule(spec)
	if err := t.validateObligationNames(module, t.Invariants, "invariant"); err != nil {
		return err
	}
	return t.validateObligationNames(module, t.Properties, "property")
}

func (t *ComposeTopology) validateObligationNames(module string, names []string, role string) error {
	for _, name := range names {
		if kind, ok := t.projectionKind(name); ok {
			return fmt.Errorf("//tla:%s %s is a model %s, not a boolean %s", role, name, kind, role)
		}
		definition, ok := findTLADefinition(module, name)
		if !ok {
			return fmt.Errorf("//tla:%s %s is not defined by the emitted module", role, name)
		}
		if definition.parameterized {
			return fmt.Errorf("//tla:%s %s is parameterized and cannot serve as a cfg %s", role, name, role)
		}
		if role == "invariant" && tlaPrimedLane.MatchString(definition.body) {
			return fmt.Errorf("//tla:%s %s is an action formula, not a state predicate", role, name)
		}
		if role == "invariant" && containsTemporalToken(definition.body) {
			return fmt.Errorf("//tla:%s %s is a temporal formula, not a state predicate", role, name)
		}
		if !tlaBooleanBody(definition.body) {
			return fmt.Errorf("//tla:%s %s is not a boolean %s", role, name, role)
		}
	}
	return nil
}

func (t *ComposeTopology) projectionKind(name string) (string, bool) {
	for _, set := range t.Projection {
		if set.Name == name {
			return "model_set", true
		}
	}
	for _, bound := range t.Bounds {
		if bound.Name == name {
			return "bound", true
		}
	}
	return "", false
}

// tlaOperatorDef is the parsed shape of one top-level TLA+ definition.
type tlaOperatorDef struct {
	parameterized bool
	body          string
}

// findTLADefinition locates name's definition in the emitted module and, for a
// body written on the following lines, collects the indented continuation.
func findTLADefinition(module, name string) (tlaOperatorDef, bool) {
	lines := strings.Split(module, "\n")
	for index, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, name) {
			continue
		}
		rest := trimmed[len(name):]
		if rest != "" && strings.IndexByte(" \t(=", rest[0]) < 0 {
			continue
		}
		rest = strings.TrimLeft(rest, " \t")
		definition := tlaOperatorDef{}
		if strings.HasPrefix(rest, "(") {
			closeIndex := strings.Index(rest, ")")
			if closeIndex < 0 {
				continue
			}
			definition.parameterized = true
			rest = strings.TrimSpace(rest[closeIndex+1:])
		}
		if !strings.HasPrefix(rest, "==") {
			continue
		}
		body := strings.TrimSpace(strings.TrimPrefix(rest, "=="))
		if body == "" {
			body = tlaContinuation(lines[index+1:])
		}
		definition.body = body
		return definition, true
	}
	return tlaOperatorDef{}, false
}

func tlaContinuation(lines []string) string {
	var body []string
	for _, line := range lines {
		next := strings.TrimSpace(line)
		if next == "" {
			if len(body) > 0 {
				break
			}
			continue
		}
		if next == "====" || strings.HasPrefix(next, "----") || tlaDefinitionRE.MatchString(next) {
			break
		}
		body = append(body, next)
	}
	return strings.Join(body, "\n")
}

var tlaPrimedLane = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*'`)

var tlaTemporalTokens = []string{"[]", "<>", "~>", "WF_", "SF_", `\Box`, `\Diamond`}

func containsTemporalToken(body string) bool {
	for _, token := range tlaTemporalTokens {
		if strings.Contains(body, token) {
			return true
		}
	}
	return false
}

var tlaBooleanTokens = []string{
	`/\`, `\/`, `=>`, `<=>`, `~>`, `\in`, `\notin`, `\subseteq`, `\subset`,
	`\A `, `\E `, `=`, `#`, `/=`, `<`, `>`, `~`, `IF `, `BOOLEAN`, `ENABLED`,
	`\neg`, `\land`, `\lor`,
}

var tlaBareBoolReference = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\s*\([^)]*\))?$`)

// tlaBooleanBody accepts a definition whose body can be evaluated as a boolean
// state or temporal predicate. Set, record, string and numeric definitions are
// rejected, as are set operations such as `\cup` that merely look structural.
func tlaBooleanBody(body string) bool {
	body = strings.TrimSpace(body)
	if body == "" {
		return false
	}
	if body == "TRUE" || body == "FALSE" {
		return true
	}
	if strings.ContainsAny(body[:1], "{[<\"") {
		return false
	}
	if body[0] >= '0' && body[0] <= '9' {
		return false
	}
	for _, token := range tlaBooleanTokens {
		if strings.Contains(body, token) {
			return true
		}
	}
	return tlaBareBoolReference.MatchString(body)
}

// replacer renders every placeholder the selected template uses. Keys are
// sorted so the replacement is deterministic.
func (t *ComposeTopology) replacer(spec ComposePatternSpec) []string {
	replacements := map[string]string{
		"%MODULE%":          t.Name,
		"%DIRECTIVES%":      t.directiveDefinitions(),
		"%OPS%":             braceLiteral(t.ops()),
		"%REPLY_VALUES%":    braceLiteral(t.replyValues()),
		"%TICKET_CLAIM%":    t.ticketClaimCases(),
		"%INIT_QUEUE%":      t.initQueue(),
		"%REPLY_DOMAINS%":   t.replyDomainComment(),
		"%OWNER_ACTOR%":     t.Owner,
		"%OWNER_PREFIX%":    t.OwnerPrefix,
		"%OWNER_OUTBOX%":    t.OwnerOutbox,
		"%REGISTRY_OUTBOX%": spec.RegistryOutbox,
		"%RESULT_OP%":       t.ResultOp,
		"%NOTICE_OP%":       spec.NoticeOp,
		"%CLOCK_NAME%":      t.clockName(),
		"%CLOCK_MAX%":       t.clockMax(),
	}
	keys := make([]string, 0, len(replacements))
	for key := range replacements {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	pairs := make([]string, 0, len(keys)*2)
	for _, key := range keys {
		pairs = append(pairs, key, replacements[key])
	}
	return pairs
}

// renderConfig renders the cfg from the topology's obligations.
func (t *ComposeTopology) renderConfig() string {
	var b strings.Builder
	b.WriteString("SPECIFICATION Spec\nINVARIANTS\n")
	for _, invariant := range t.Invariants {
		fmt.Fprintf(&b, "  %s\n", invariant)
	}
	if len(t.Properties) > 0 {
		b.WriteString("PROPERTIES\n")
		for _, property := range t.Properties {
			fmt.Fprintf(&b, "  %s\n", property)
		}
	}
	return b.String()
}

func (t *ComposeTopology) clockName() string {
	if t.Clock == nil {
		return ""
	}
	return t.Clock.Name
}

func (t *ComposeTopology) clockMax() string {
	if t.Clock == nil {
		return ""
	}
	return t.Clock.Max
}

// directiveDefinitions renders the finite model projection as module
// definitions, matching the single-actor generator's convention.
func (t *ComposeTopology) directiveDefinitions() string {
	var b strings.Builder
	sets := append([]ModelSetIR(nil), t.Projection...)
	sort.Slice(sets, func(i, j int) bool { return sets[i].Name < sets[j].Name })
	for _, set := range sets {
		fmt.Fprintf(&b, "%s == %s\n", set.Name, braceLiteral(set.Values))
	}
	bounds := append([]ModelBoundIR(nil), t.Bounds...)
	sort.Slice(bounds, func(i, j int) bool { return bounds[i].Name < bounds[j].Name })
	if len(bounds) == 0 {
		return strings.TrimRight(b.String(), "\n")
	}
	b.WriteString("\n")
	for _, bound := range bounds {
		fmt.Fprintf(&b, "%s == %d\n", bound.Name, bound.Value)
	}
	return strings.TrimRight(b.String(), "\n")
}

// ticketClaimCases renders the CASE arms of TicketClaim from the declared
// ticket/claim pairing.
func (t *ComposeTopology) ticketClaimCases() string {
	pairs := t.ticketClaimPairs()
	lines := make([]string, 0, len(pairs))
	for i, pair := range pairs {
		arm := fmt.Sprintf(`t = %q -> %q`, pair.Ticket, pair.Claim)
		if i == 0 {
			lines = append(lines, "CASE "+arm)
			continue
		}
		lines = append(lines, "  [] "+arm)
	}
	return strings.Join(lines, "\n")
}

// initQueue renders the initial dispatch queue in ticket declaration order.
func (t *ComposeTopology) initQueue() string {
	tickets, err := t.modelSet("Tickets")
	if err != nil {
		return "<<>>"
	}
	return "<< " + quotedList(tickets.Values) + " >>"
}

// replyDomainComment documents the declared reply domains inside the model.
func (t *ComposeTopology) replyDomainComment() string {
	ops := make([]string, 0, len(t.ReplyDomains))
	for op := range t.ReplyDomains {
		ops = append(ops, op)
	}
	sort.Strings(ops)
	parts := make([]string, 0, len(ops))
	for _, op := range ops {
		parts = append(parts, op+" in "+braceLiteral(t.ReplyDomains[op]))
	}
	return strings.Join(parts, ", ")
}

// replyValues is the union of every declared reply outcome plus the packet's
// own "no reply yet" marker, sorted so the generated model is byte-stable.
func (t *ComposeTopology) replyValues() []string {
	seen := map[string]bool{"none": true}
	values := []string{"none"}
	for _, outcomes := range t.ReplyDomains {
		for _, outcome := range outcomes {
			if seen[outcome] {
				continue
			}
			seen[outcome] = true
			values = append(values, outcome)
		}
	}
	sort.Strings(values)
	return values
}

// ops returns the modelled RPC method set, sorted for byte stability.
func (t *ComposeTopology) ops() []string {
	seen := map[string]bool{}
	ops := make([]string, 0, len(t.Channels))
	for _, channel := range t.Channels {
		if channel.Kind != ComposeChannelRPC || seen[channel.Op] {
			continue
		}
		seen[channel.Op] = true
		ops = append(ops, channel.Op)
	}
	sort.Strings(ops)
	return ops
}

// ticketClaimPairs returns the declared pairing in ticket model-set order.
func (t *ComposeTopology) ticketClaimPairs() []TicketClaimPair {
	tickets, err := t.modelSet("Tickets")
	if err != nil {
		return nil
	}
	byTicket := map[string]string{}
	for _, pair := range t.TicketClaims {
		byTicket[pair.Ticket] = pair.Claim
	}
	pairs := make([]TicketClaimPair, 0, len(tickets.Values))
	for _, ticket := range tickets.Values {
		pairs = append(pairs, TicketClaimPair{Ticket: ticket, Claim: byTicket[ticket]})
	}
	return pairs
}

func (t *ComposeTopology) modelSet(name string) (ModelSetIR, error) {
	for _, set := range t.Projection {
		if set.Name == name {
			return set, nil
		}
	}
	return ModelSetIR{}, fmt.Errorf("//tla:model_set %s is required by the cluster model", name)
}

func (t *ComposeTopology) modelBound(name string) (int, error) {
	for _, bound := range t.Bounds {
		if bound.Name == name {
			return bound.Value, nil
		}
	}
	return 0, fmt.Errorf("//tla:bound %s is required by the cluster model", name)
}

func cloneReplyDomains(in map[string][]string) map[string][]string {
	out := make(map[string][]string, len(in))
	for key, values := range in {
		out[key] = append([]string(nil), values...)
	}
	return out
}

func cloneClock(in *ComposeClock) *ComposeClock {
	if in == nil {
		return nil
	}
	clone := *in
	return &clone
}

// mergeObligations keeps the selected pattern's mandatory cfg entries and
// appends custom ones once, preserving first-seen order.
func mergeObligations(defaults, custom []string) []string {
	merged := append([]string(nil), defaults...)
	seen := make(map[string]bool, len(merged)+len(custom))
	for _, name := range merged {
		seen[name] = true
	}
	for _, name := range custom {
		if seen[name] {
			continue
		}
		seen[name] = true
		merged = append(merged, name)
	}
	return merged
}

// braceLiteral renders a TLA+ set literal of quoted values.
func braceLiteral(values []string) string {
	if len(values) == 0 {
		return "{}"
	}
	return "{" + quotedList(values) + "}"
}

// quotedList renders quoted, comma-separated values.
func quotedList(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = fmt.Sprintf("%q", value)
	}
	return strings.Join(quoted, ", ")
}
