package specgen

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ComposePattern identifies one frozen cross-actor interaction skeleton. A
// declaration selects a pattern with `pattern=`, and a declaration without the
// attribute falls back to the module-name mapping so the original
// MergeRegistryCluster file keeps rendering exactly as before.
type ComposePattern string

// Supported composition patterns.
const (
	ComposePatternMergeRegistry  ComposePattern = "merge_registry"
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

// composeClockPolicy says whether a pattern models a logical clock at all.
type composeClockPolicy int

const (
	composeClockForbidden composeClockPolicy = iota
	composeClockRequired
)

// composePatternSpec is the data-driven contract one pattern template needs.
type composePatternSpec struct {
	template           string
	ownerOutbox        string
	registryOutbox     string
	resultOp           string
	noticeOp           string
	requiredOps        []string
	allowedOps         []string
	requiredDirections map[string]composeEdge
	transientPolicy    map[string]bool
	requiredReplies    map[string][]string
	requiredSets       []string
	exactSets          map[string][]string
	requiredBounds     []string
	requiresTickets    bool
	requiresTicketSet  bool
	requiredOutbox     *ComposeOutbox
	exactOutbox        bool
	clockPolicy        composeClockPolicy
	invariants         []string
	properties         []string
}

// composeEdge is the declared participant direction of one modelled channel.
// Both names are resolved //sofa:actor types, never compose-function receiver
// identifiers, so a reversed edge fails closed instead of rendering unchanged.
type composeEdge struct {
	From string
	To   string
}

// composePatternNames maps the historical module names to their pattern, so the
// pre-slice declarations keep working without editing contracts/actors.
var composePatternNames = map[string]ComposePattern{
	"MergeRegistryCluster": ComposePatternMergeRegistry,
	"TaskRegistryCluster":  ComposePatternTaskRegistry,
	"ControllerTask":       ComposePatternControllerTask,
	"TaskWorkerCluster":    ComposePatternTaskWorker,
}

var (
	tlaIdentifier   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	tlaDefinitionRE = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*(?:\([^)]*\))?\s*==`)
	tlaVarsTupleRE  = regexp.MustCompile(`(?s)vars\s*==\s*<<(.*?)>>`)
	tlaExtendsRE    = regexp.MustCompile(`(?m)^EXTENDS\s+(.+)$`)
	// tlaModuleKeywords are reserved TLA+ words and cannot identify a module or
	// variable.
	tlaModuleKeywords = map[string]bool{
		"MODULE": true, "EXTENDS": true, "CONSTANTS": true, "VARIABLES": true,
		"ASSUME": true, "THEOREM": true, "INSTANCE": true, "LOCAL": true,
		"LET": true, "IN": true, "IF": true, "THEN": true, "ELSE": true,
		"CASE": true, "CHOOSE": true, "DOMAIN": true, "SUBSET": true,
		"UNION": true, "ENABLED": true, "UNCHANGED": true, "TRUE": true,
		"FALSE": true, "BOOLEAN": true, "STRING": true,
	}
)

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

var composePatternSpecs = map[ComposePattern]composePatternSpec{
	ComposePatternMergeRegistry: {
		template:       composeModuleTemplate,
		ownerOutbox:    "merge_outbox",
		registryOutbox: "registry_outbox",
		resultOp:       "MergeResult",
		noticeOp:       "OnWorkerDead",
		requiredOps:    composeRequiredOps,
		allowedOps:     composeRequiredOps,
		requiredDirections: map[string]composeEdge{
			"ClaimSlot":     {From: "MergeActor", To: "ProcessRegistryActor"},
			"ReleaseSlot":   {From: "MergeActor", To: "ProcessRegistryActor"},
			"ReportSuspect": {From: "MergeActor", To: "ProcessRegistryActor"},
		},
		transientPolicy:   map[string]bool{"ClaimSlot": false, "ReleaseSlot": true, "ReportSuspect": true},
		requiredReplies:   composeRequiredReplyDomains,
		requiredSets:      []string{"Workers", "Tickets", "Claims"},
		requiredBounds:    []string{"MaxQueue", "MaxOutbox", "MaxFaults"},
		requiresTickets:   true,
		requiresTicketSet: true,
		requiredOutbox:    &composeRequiredOutbox,
		exactOutbox:       true,
		clockPolicy:       composeClockForbidden,
		invariants:        []string{"TypeOK", "ClusterInv_InFlightClaimConsistent"},
		properties:        []string{"ClusterLive_NoLeakedClaimWhenIdle"},
	},
	ComposePatternTaskRegistry: {
		template:    taskRegistryModuleTemplate,
		requiredOps: []string{"ClaimSlot", "ReleaseSlot"},
		allowedOps:  []string{"ClaimSlot", "ReleaseSlot"},
		requiredDirections: map[string]composeEdge{
			"ClaimSlot":   {From: "TaskActor", To: "ProcessRegistryActor"},
			"ReleaseSlot": {From: "TaskActor", To: "ProcessRegistryActor"},
		},
		transientPolicy: map[string]bool{"ClaimSlot": false, "ReleaseSlot": false},
		requiredReplies: map[string][]string{"ClaimSlot": {"Granted"}, "ReleaseSlot": {"Freed"}},
		requiredSets:    []string{"Workers", "Claims"},
		clockPolicy:     composeClockForbidden,
		invariants: []string{
			"TypeOK",
			"ClusterInv_UniqueLease",
			"ClusterInv_ClosedNeverReopened",
			"ClusterInv_ReleaseConsistent",
			"ClusterInv_DrainOwnership",
			"ClusterInv_SupersededStaysClosed",
			"ClusterInv_NoSupersededPendingOrDrain",
		},
		properties: []string{
			"ClusterLive_NoLeaseAfterCancel",
			"ClusterLive_DrainEventuallyClears",
			"ClusterLive_NoGhostDrainStarvation",
		},
	},
	ComposePatternControllerTask: {
		template:    controllerTaskModuleTemplate,
		requiredOps: []string{"SubmitTask", "AckTerminal"},
		allowedOps:  []string{"AckTerminal", "CancelTask", "GetTask", "ReauthorizeSubmit", "SubmitTask"},
		requiredDirections: map[string]composeEdge{
			"AckTerminal":       {From: "Controller", To: "TaskActor"},
			"CancelTask":        {From: "Controller", To: "TaskActor"},
			"GetTask":           {From: "Controller", To: "TaskActor"},
			"ReauthorizeSubmit": {From: "Controller", To: "TaskActor"},
			"SubmitTask":        {From: "Controller", To: "TaskActor"},
		},
		transientPolicy: map[string]bool{
			"AckTerminal": false, "CancelTask": false, "GetTask": false,
			"ReauthorizeSubmit": false, "SubmitTask": false,
		},
		requiredSets:   []string{"Tasks"},
		requiredBounds: []string{"MaxTime", "MaxExecutions", "SubmitDeadline", "ResultHorizon"},
		requiredOutbox: &ComposeOutbox{From: "TaskActor", Boundary: "TASK_TO_CONTROLLER", To: "Controller", Handler: "OnTaskComplete"},
		exactOutbox:    true,
		clockPolicy:    composeClockRequired,
		invariants:     []string{"TypeOK", "ClusterInv_NoResurrectionAfterCancel", "ClusterInv_NoDuplicateExecutionOnReauthorization"},
	},
	ComposePatternTaskWorker: {
		template:    taskWorkerModuleTemplate,
		requiredOps: []string{"StartTask", "PauseTask", "AbortTask", "StartExecution", "Checkpoint", "CompleteTask", "WaitForHuman"},
		allowedOps:  []string{"StartTask", "PauseTask", "AbortTask", "StartExecution", "Checkpoint", "CompleteTask", "WaitForHuman"},
		requiredDirections: map[string]composeEdge{
			"StartTask":      {From: "TaskActor", To: "TaskWorkerActor"},
			"PauseTask":      {From: "TaskActor", To: "TaskWorkerActor"},
			"AbortTask":      {From: "TaskActor", To: "TaskWorkerActor"},
			"StartExecution": {From: "TaskWorkerActor", To: "TaskActor"},
			"Checkpoint":     {From: "TaskWorkerActor", To: "TaskActor"},
			"CompleteTask":   {From: "TaskWorkerActor", To: "TaskActor"},
			"WaitForHuman":   {From: "TaskWorkerActor", To: "TaskActor"},
		},
		transientPolicy: map[string]bool{
			"StartTask": false, "PauseTask": false, "AbortTask": false,
			"StartExecution": false, "Checkpoint": false, "CompleteTask": false, "WaitForHuman": false,
		},
		requiredReplies: map[string][]string{
			"StartTask": {"Accepted", "Duplicate", "Stale"},
		},
		requiredSets: []string{"Attempts", "Processes"},
		exactSets: map[string][]string{
			"Attempts":  {"a1", "a2"},
			"Processes": {"p1", "p2"},
		},
		clockPolicy: composeClockForbidden,
		invariants: []string{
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
		properties: []string{
			"ClusterLive_PauseAndTerminalConverge",
			"ClusterLive_CanceledWorkerEventuallyAborted",
		},
	},
}

// GenerateCompose renders one cross-actor cluster module from the generic
// topology IR. It selects the frozen pattern template, validates that the
// declaration matches the pattern, substitutes every derived value and renders
// the cfg obligations. The merge pattern is intentionally byte-stable with the
// pre-slice output (slice 198 acceptance criterion 1).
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
	spec := composePatternSpecs[topology.Pattern]
	text := topology.renderModule(spec)
	return []byte(text), []byte(topology.renderConfig()), nil
}

// renderModule substitutes every derived value into the selected pattern's
// template. Validation and rendering share this function so an obligation can
// only name an operator the emitted module actually defines.
func (t *ComposeTopology) renderModule(spec composePatternSpec) string {
	return strings.NewReplacer(t.replacer(spec)...).Replace(spec.template)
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
	spec := composePatternSpecs[pattern]
	topology := &ComposeTopology{
		Name:         u.Name,
		Pattern:      pattern,
		Participants: append([]ComposeParticipant(nil), u.Participants...),
		Wires:        append([]ComposeWire(nil), u.Wires...),
		Outboxes:     append([]ComposeOutbox(nil), u.Outboxes...),
		Projection:   append([]ModelSetIR(nil), u.ModelSets...),
		Bounds:       append([]ModelBoundIR(nil), u.ModelBounds...),
		ReplyDomains: cloneReplyDomains(u.ReplyDomains),
		TicketClaims: append([]TicketClaimPair(nil), u.TicketClaims...),
		Clock:        cloneClock(u.Clock),
		Invariants:   mergeObligations(spec.invariants, u.Invariants),
		Properties:   mergeObligations(spec.properties, u.Properties),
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
		if _, ok := composePatternSpecs[pattern]; !ok {
			return "", fmt.Errorf("//sofa:compose pattern=%q is not supported (want merge_registry, task_registry, controller_task, task_worker)", raw)
		}
		return pattern, nil
	}
	pattern, ok := composePatternNames[u.Name]
	if !ok {
		return "", fmt.Errorf("//sofa:compose name=%q does not map to a supported composition pattern (want MergeRegistryCluster, TaskRegistryCluster, ControllerTask, TaskWorkerCluster or an explicit pattern=)", u.Name)
	}
	return pattern, nil
}

// validate enforces the selected pattern's contract.
func (t *ComposeTopology) validate() error {
	spec := composePatternSpecs[t.Pattern]
	if err := t.validateHeader(); err != nil {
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

func (t *ComposeTopology) validateHeader() error {
	if t.Name == "" {
		return fmt.Errorf("//sofa:compose is missing the name= field")
	}
	if !tlaIdentifier.MatchString(t.Name) || tlaModuleKeywords[t.Name] {
		return fmt.Errorf("//sofa:compose name=%q is not a valid TLA+ module identifier", t.Name)
	}
	if len(t.Participants) == 0 {
		return fmt.Errorf("//sofa:compose is missing the specs= field")
	}
	if len(t.Participants) != 2 {
		return fmt.Errorf("pattern %s composes exactly two participant specs, got %d", t.Pattern, len(t.Participants))
	}
	return nil
}

func (t *ComposeTopology) validateProjection(spec composePatternSpec) error {
	if err := t.validateProjectionSymbols(spec); err != nil {
		return err
	}
	for _, name := range spec.requiredSets {
		if _, err := t.modelSet(name); err != nil {
			return err
		}
	}
	if err := t.validateExactSets(spec); err != nil {
		return err
	}
	for _, name := range spec.requiredBounds {
		if _, err := t.modelBound(name); err != nil {
			return err
		}
	}
	if !spec.requiresTickets {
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
func (t *ComposeTopology) validateExactSets(spec composePatternSpec) error {
	names := make([]string, 0, len(spec.exactSets))
	for name := range spec.exactSets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		set, err := t.modelSet(name)
		if err != nil {
			return err
		}
		want := spec.exactSets[name]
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
func (t *ComposeTopology) validateProjectionSymbols(spec composePatternSpec) error {
	generated := templateSymbols(spec.template)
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
	symbols := map[string]bool{}
	for _, line := range strings.Split(template, "\n") {
		if match := tlaDefinitionRE.FindStringSubmatch(strings.TrimSpace(line)); match != nil {
			symbols[match[1]] = true
		}
	}
	if match := tlaVarsTupleRE.FindStringSubmatch(template); match != nil {
		for _, name := range strings.Split(match[1], ",") {
			if name = strings.TrimSpace(name); name != "" && !strings.Contains(name, "%") {
				symbols[name] = true
			}
		}
	}
	if match := tlaExtendsRE.FindStringSubmatch(template); match != nil {
		for _, name := range strings.Split(match[1], ",") {
			if name = strings.TrimSpace(name); name != "" {
				symbols[name] = true
			}
		}
	}
	return symbols
}

func (t *ComposeTopology) validateClock(spec composePatternSpec) error {
	switch spec.clockPolicy {
	case composeClockRequired:
		if t.Clock == nil {
			return fmt.Errorf("pattern %s requires //tla:logical_clock", t.Pattern)
		}
	case composeClockForbidden:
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
	if composeClockReserved[name] || templateSymbols(spec.template)[name] {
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

func (t *ComposeTopology) validateWires(spec composePatternSpec) error {
	wired := map[string]bool{}
	for _, wire := range t.Wires {
		if wired[wire.Op] {
			return fmt.Errorf("actorspec.WireRPC declares the %s edge more than once", wire.Op)
		}
		wired[wire.Op] = true
	}
	for _, op := range spec.requiredOps {
		if !wired[op] {
			return fmt.Errorf("actorspec.WireRPC is missing the %s edge", op)
		}
		required := spec.requiredReplies[op]
		if len(required) == 0 {
			continue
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
	}
	wiredOps := make([]string, 0, len(wired))
	for op := range wired {
		wiredOps = append(wiredOps, op)
	}
	sort.Strings(wiredOps)
	for _, op := range wiredOps {
		if !containsString(spec.allowedOps, op) {
			return fmt.Errorf("actorspec.WireRPC declares the %s edge, which the cluster model does not describe", op)
		}
	}
	for _, wire := range t.Wires {
		want, ok := spec.requiredDirections[wire.Op]
		if !ok {
			return fmt.Errorf("actorspec.WireRPC %s has no declared participant direction", wire.Op)
		}
		if wire.CallerParticipant != want.From || wire.CalleeParticipant != want.To {
			return fmt.Errorf("actorspec.WireRPC %s must run %s -> %s, got %s -> %s",
				wire.Op, want.From, want.To, wire.CallerParticipant, wire.CalleeParticipant)
		}
		if wire.AllowTransientError != spec.transientPolicy[wire.Op] {
			return fmt.Errorf("actorspec.WireRPC %s has the wrong transient-error policy: got %t, want %t",
				wire.Op, wire.AllowTransientError, spec.transientPolicy[wire.Op])
		}
	}
	return nil
}

func (t *ComposeTopology) validateOutboxes(spec composePatternSpec) error {
	if spec.requiredOutbox == nil {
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
	want, got := *spec.requiredOutbox, t.Outboxes[0]
	if !spec.exactOutbox {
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

func (t *ComposeTopology) validateTicketClaims(spec composePatternSpec) error {
	if !spec.requiresTicketSet {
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
func (t *ComposeTopology) validateObligations(spec composePatternSpec) error {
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
func (t *ComposeTopology) replacer(spec composePatternSpec) []string {
	replacements := map[string]string{
		"%MODULE%":          t.Name,
		"%DIRECTIVES%":      t.directiveDefinitions(),
		"%OPS%":             braceLiteral(t.ops()),
		"%REPLY_VALUES%":    braceLiteral(t.replyValues()),
		"%TICKET_CLAIM%":    t.ticketClaimCases(),
		"%INIT_QUEUE%":      t.initQueue(),
		"%REPLY_DOMAINS%":   t.replyDomainComment(),
		"%OWNER_OUTBOX%":    spec.ownerOutbox,
		"%REGISTRY_OUTBOX%": spec.registryOutbox,
		"%RESULT_OP%":       spec.resultOp,
		"%NOTICE_OP%":       spec.noticeOp,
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
