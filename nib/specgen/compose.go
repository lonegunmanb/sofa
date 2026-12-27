package specgen

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ComposeUnit is one parsed `//nib:compose` (or legacy `//sofa:compose`) cluster
// declaration: the actors it composes, the finite model projection it declares,
// and the typed interaction graph recorded by the wiring function.
//
// Everything the renderer emits is derived from this value, so a cluster can
// never describe an edge or a reply domain that the Go source does not declare.
type ComposeUnit struct {
	// Name is the generated TLA+ module name.
	Name string `json:"name"`
	// File is the compose declaration source path.
	File string `json:"file"`
	// Specs are the participant spec paths, relative to the compose file.
	Specs []string `json:"specs"`
	// Participants are the resolved participant specs and the Actor types they
	// declare. They feed the model's Actors field, which is the interaction graph
	// SelectAffectedModels walks to propagate a single-actor change to the
	// cluster model that composes it.
	Participants []ComposeParticipant `json:"participants"`
	// ModelSets and ModelBounds are the declared finite projection.
	ModelSets   []ModelSetIR   `json:"model_sets,omitempty"`
	ModelBounds []ModelBoundIR `json:"model_bounds,omitempty"`
	// ReplyDomains maps a caller-side RPC method to the outcomes its reply may
	// carry. A cluster model that handles an outcome must declare it here.
	ReplyDomains map[string][]string `json:"reply_domains,omitempty"`
	// Wires are the synchronous request/response edges.
	Wires []ComposeWire `json:"wires,omitempty"`
	// Outboxes are the consuming notice routes.
	Outboxes []ComposeOutbox `json:"outboxes,omitempty"`
	// TicketClaims is the flat ticket/claim pairing the model needs to relate a
	// dispatched ticket to the claim it leases.
	TicketClaims []TicketClaimPair `json:"ticket_claims,omitempty"`
	// Pattern selects the interaction skeleton. It is optional: a declaration
	// without pattern= falls back to the module-name mapping of the built-in
	// clusters.
	Pattern string `json:"pattern,omitempty"`
	// Owner selects the participant that fills the pattern's `$owner` role.
	Owner string `json:"owner,omitempty"`
	// OwnerOutbox, ResultOp and OwnerPrefix override the selected pattern's
	// neutral owner-role defaults when its template parameterizes them.
	OwnerOutbox string `json:"owner_outbox,omitempty"`
	ResultOp    string `json:"result_op,omitempty"`
	OwnerPrefix string `json:"owner_prefix,omitempty"`
	// Clock is the optional discrete logical clock the pattern advances.
	Clock *ComposeClock `json:"clock,omitempty"`
	// Invariants and Properties are the cfg obligations. Empty means the
	// selected pattern's defaults.
	Invariants []string `json:"invariants,omitempty"`
	Properties []string `json:"properties,omitempty"`
}

// ComposeWire is one synchronous cluster edge. CallerActor and CalleeActor keep
// the compose-function receiver identifiers, while CallerParticipant and
// CalleeParticipant resolve those receivers to the declared //sofa:actor types.
type ComposeWire struct {
	// Op is the modelled RPC operator name, derived from the callee method by
	// dropping its `On` handler prefix (`OnReleaseSlot` -> `ReleaseSlot`).
	Op     string `json:"op"`
	Caller string `json:"caller"`
	// CallerActor is the compose-function receiver identifier (`ctrl`, `task`).
	// CallerParticipant is the declared //sofa:actor type it resolves to.
	CallerActor         string `json:"caller_actor"`
	CallerParticipant   string `json:"caller_participant"`
	Callee              string `json:"callee"`
	CalleeActor         string `json:"callee_actor"`
	CalleeParticipant   string `json:"callee_participant"`
	AllowTransientError bool   `json:"allow_transient_error"`
}

// ComposeParticipant is one actor spec the cluster composes.
type ComposeParticipant struct {
	// Spec is the participant spec path resolved against the compose file.
	Spec string `json:"spec"`
	// Actor is the `//sofa:actor type=` the participant spec declares.
	Actor string `json:"actor"`
}

// ComposeOutbox is one consuming outbox route.
type ComposeOutbox struct {
	From     string `json:"from"`
	Boundary string `json:"boundary"`
	To       string `json:"to"`
	Handler  string `json:"handler"`
}

// TicketClaimPair declares that a ticket leases exactly one claim.
type TicketClaimPair struct {
	Ticket string `json:"ticket"`
	Claim  string `json:"claim"`
}

// composeRoleOwner is the sentinel participant role resolved to the owning
// actor of a composition pattern.
const composeRoleOwner = "$owner"

// composeDirectiveKeys is the closed set of //nib:compose / //sofa:compose keys.
var composeDirectiveKeys = map[string]bool{
	"name": true, "pattern": true, "specs": true, "owner": true,
	"owner_outbox": true, "result_op": true, "owner_prefix": true,
}

// Compose actors and RPC methods the frozen cluster model requires. The model is
// hand-verified against these exact names, so a declaration that drifts from
// them must fail closed instead of generating a subtly different model.
var (
	composeRequiredOps          = []string{"ClaimSlot", "ReleaseSlot", "ReportSuspect"}
	composeRequiredReplyDomains = map[string][]string{
		"ClaimSlot":     {"Granted", "Saturated"},
		"ReleaseSlot":   {"Freed", "Failed"},
		"ReportSuspect": {"Marked"},
	}
	composeRequiredOutbox = ComposeOutbox{
		From:     "ProcessRegistryActor",
		Boundary: "REGISTRY_TO_OWNER",
		To:       composeRoleOwner,
		Handler:  "OnWorkerDead",
	}
)

// ParseComposeFile loads one `//nib:compose` (or legacy `//sofa:compose`)
// declaration. It is a purely syntactic reader: the cluster's typed wiring lives
// in the same package as the actor specs, so `go build ./contracts/...` is what
// guarantees the edges still name real methods.
func ParseComposeFile(path string) (*ComposeUnit, error) {
	//nolint:gosec // G304: path is the operator-supplied spec/compose input path
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("specgen: %s: %w", path, err)
	}
	p := &parsedSpec{fset: fset, file: file, path: path}
	unit := &ComposeUnit{File: path, ReplyDomains: map[string][]string{}}
	var composeDirectives int
	for _, comment := range p.comments() {
		wasCompose, err := applyComposeDirective(p, comment, unit)
		if err != nil {
			return nil, err
		}
		if !wasCompose {
			continue
		}
		composeDirectives++
		if composeDirectives > 1 {
			return nil, p.errorf(comment.List[0], "specgen: duplicate compose directive: a file may declare only one //nib:compose or //sofa:compose")
		}
	}
	if composeDirectives == 0 {
		return nil, fmt.Errorf("specgen: %s: no //sofa:compose directive (or //nib:compose) found", path)
	}
	if err := resolveComposeParticipants(unit); err != nil {
		return nil, fmt.Errorf("specgen: %s: %w", path, err)
	}
	if err := p.collectComposeWiring(unit); err != nil {
		return nil, err
	}
	if err := unit.validate(); err != nil {
		return nil, fmt.Errorf("specgen: %s: %w", path, err)
	}
	return unit, nil
}

// applyComposeDirective parses one annotation comment into the compose unit.
// It reports whether the comment was the compose declaration itself.
func applyComposeDirective(p *parsedSpec, comment *ast.CommentGroup, unit *ComposeUnit) (bool, error) {
	if raw, ok := directive(comment, "nib:compose"); ok {
		return true, parseComposeDecl(p, comment, unit, raw)
	}
	if raw, ok := directive(comment, "sofa:compose"); ok {
		return true, parseComposeDecl(p, comment, unit, raw)
	}
	if raw, ok := directive(comment, "tla:model_set"); ok {
		return false, parseModelSetDecl(p, comment, unit, raw)
	}
	if raw, ok := directive(comment, "tla:bound"); ok {
		return false, parseModelBoundDecl(p, comment, unit, raw)
	}
	if raw, ok := directive(comment, "tla:wire_reply"); ok {
		return false, parseWireReplyDecl(p, comment, unit, raw)
	}
	if raw, ok := directive(comment, "tla:logical_clock"); ok {
		return false, parseLogicalClockDecl(p, comment, unit, raw)
	}
	if raw, ok := directive(comment, "tla:invariant"); ok {
		return false, parseNamedObligation(p, comment, &unit.Invariants, raw, "tla:invariant")
	}
	if raw, ok := directive(comment, "tla:property"); ok {
		return false, parseNamedObligation(p, comment, &unit.Properties, raw, "tla:property")
	}
	return false, nil
}

func parseComposeDecl(p *parsedSpec, comment *ast.CommentGroup, unit *ComposeUnit, raw string) error {
	kv, err := parseKVList(raw)
	if err != nil {
		return p.errorf(comment.List[0], "specgen: malformed //sofa:compose directive: %v", err)
	}
	keys := make([]string, 0, len(kv))
	for key := range kv {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if !composeDirectiveKeys[key] {
			return p.errorf(comment.List[0], "specgen: //sofa:compose does not support key %q", key)
		}
	}
	for _, key := range []string{"owner_outbox", "result_op", "owner_prefix"} {
		if value, ok := kv[key]; ok && strings.TrimSpace(value) == "" {
			return p.errorf(comment.List[0], "specgen: //sofa:compose %s must not be empty", key)
		}
	}
	unit.Name = strings.TrimSpace(kv["name"])
	unit.Pattern = strings.TrimSpace(kv["pattern"])
	unit.Owner = strings.TrimSpace(kv["owner"])
	unit.OwnerOutbox = strings.TrimSpace(kv["owner_outbox"])
	unit.ResultOp = strings.TrimSpace(kv["result_op"])
	unit.OwnerPrefix = strings.TrimSpace(kv["owner_prefix"])
	for _, spec := range strings.Split(kv["specs"], ",") {
		if spec = strings.TrimSpace(spec); spec != "" {
			unit.Specs = append(unit.Specs, spec)
		}
	}
	return nil
}

func parseModelSetDecl(p *parsedSpec, comment *ast.CommentGroup, unit *ComposeUnit, raw string) error {
	name, value, found := strings.Cut(raw, "=")
	if !found {
		return p.errorf(comment.List[0], "specgen: //tla:model_set requires `Name = {a, b}`")
	}
	set := ModelSetIR{Name: strings.TrimSpace(name)}
	values, err := parseModelSetLiteral(set.Name, value)
	if err != nil {
		return p.errorf(comment.List[0], "%s", err)
	}
	set.Values = values
	unit.ModelSets = append(unit.ModelSets, set)
	return nil
}

func parseModelBoundDecl(p *parsedSpec, comment *ast.CommentGroup, unit *ComposeUnit, raw string) error {
	name, value, found := strings.Cut(raw, "=")
	if !found {
		return p.errorf(comment.List[0], "specgen: //tla:bound requires `Name = Int`")
	}
	bound := ModelBoundIR{Name: strings.TrimSpace(name)}
	number, err := parseModelBoundValue(bound.Name, value)
	if err != nil {
		return p.errorf(comment.List[0], "%s", err)
	}
	bound.Value = number
	unit.ModelBounds = append(unit.ModelBounds, bound)
	return nil
}

func parseWireReplyDecl(p *parsedSpec, comment *ast.CommentGroup, unit *ComposeUnit, raw string) error {
	op, value, found := strings.Cut(raw, "=")
	if !found {
		return p.errorf(comment.List[0], "specgen: //tla:wire_reply requires `Op = {A, B}`")
	}
	op = strings.TrimSpace(op)
	if op == "" {
		return p.errorf(comment.List[0], "specgen: //tla:wire_reply requires an RPC method name")
	}
	values, err := parseModelSetLiteral(op, value)
	if err != nil {
		return p.errorf(comment.List[0], "%s", err)
	}
	unit.ReplyDomains[op] = values
	return nil
}

// parseLogicalClockDecl parses `//tla:logical_clock name=<var> max=<bound>`.
func parseLogicalClockDecl(p *parsedSpec, comment *ast.CommentGroup, unit *ComposeUnit, raw string) error {
	kv, err := parseKVList(raw)
	if err != nil {
		return p.errorf(comment.List[0], "specgen: malformed //tla:logical_clock directive: %v", err)
	}
	clock := &ComposeClock{Name: strings.TrimSpace(kv["name"]), Max: strings.TrimSpace(kv["max"])}
	if clock.Name == "" {
		return p.errorf(comment.List[0], "specgen: //tla:logical_clock requires name=")
	}
	if clock.Max == "" {
		return p.errorf(comment.List[0], "specgen: //tla:logical_clock requires max=")
	}
	unit.Clock = clock
	return nil
}

// parseNamedObligation appends one cfg obligation operator name.
func parseNamedObligation(p *parsedSpec, comment *ast.CommentGroup, target *[]string, raw, directiveName string) error {
	name := strings.TrimSpace(raw)
	if name == "" || strings.ContainsAny(name, " \t") {
		return p.errorf(comment.List[0], "specgen: //%s requires a single operator name", directiveName)
	}
	*target = append(*target, name)
	return nil
}

// resolveComposeParticipants resolves every `specs=` entry against the compose
// file and records the Actor type each participant declares. A participant that
// cannot be read or that carries no //sofa:actor directive fails closed here,
// because the cluster model would otherwise lose the actor edge that makes an
// incremental run re-verify it.
func resolveComposeParticipants(unit *ComposeUnit) error {
	if len(unit.Specs) == 0 {
		return fmt.Errorf("//sofa:compose requires at least one participant spec")
	}
	dir := filepath.Dir(unit.File)
	seen := map[string]bool{}
	for _, spec := range unit.Specs {
		resolved := spec
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(dir, spec)
		}
		actor, err := participantActor(resolved)
		if err != nil {
			return err
		}
		if seen[actor] {
			return fmt.Errorf("//sofa:compose names %s more than once", actor)
		}
		seen[actor] = true
		unit.Participants = append(unit.Participants, ComposeParticipant{Spec: resolved, Actor: actor})
	}
	return nil
}

// participantActor reads the //sofa:actor type= declaration of one participant.
func participantActor(path string) (string, error) {
	//nolint:gosec // G304: path is a participant spec resolved from the operator-supplied //sofa:compose file
	src, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("participant spec %s: %w", path, err)
	}
	fset := token.NewFileSet()
	file, parseErr := parser.ParseFile(fset, path, src, parser.ParseComments)
	if parseErr != nil {
		return "", fmt.Errorf("participant spec %s: %w", path, parseErr)
	}
	p := &parsedSpec{fset: fset, file: file, path: path}
	for _, comment := range p.comments() {
		raw, ok := directive(comment, "sofa:actor")
		if !ok {
			continue
		}
		kv, err := parseKVList(raw)
		if err != nil {
			return "", fmt.Errorf("participant spec %s: malformed //sofa:actor directive: %w", path, err)
		}
		name := strings.TrimSpace(kv["type"])
		if name == "" {
			name = strings.TrimSpace(kv["name"])
		}
		if name == "" {
			return "", fmt.Errorf("participant spec %s: //sofa:actor declares no type", path)
		}
		return name, nil
	}
	return "", fmt.Errorf("participant spec %s: no //sofa:actor directive found", path)
}

// collectComposeWiring reads the typed wiring recorded by the cluster's compose
// function. Only `actorspec.WireRPC`, `actorspec.WireOutbox` and
// `actorspec.TicketClaim` calls are recognised; anything else is ignored so the
// file may hold ordinary Go helpers.
func (p *parsedSpec) collectComposeWiring(unit *ComposeUnit) error {
	var walkErr error
	for _, decl := range p.file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		receivers := composeReceivers(fn.Type.Params, unit.Participants)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if walkErr != nil {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch selector.Sel.Name {
			case "WireRPC":
				wire, err := p.composeWire(call, receivers)
				if err != nil {
					walkErr = err
					return false
				}
				unit.Wires = append(unit.Wires, wire)
			case "WireOutbox":
				route, err := composeOutbox(call)
				if err != nil {
					walkErr = err
					return false
				}
				unit.Outboxes = append(unit.Outboxes, route)
			case "TicketClaim":
				pairs, err := composeTicketClaims(call)
				if err != nil {
					walkErr = err
					return false
				}
				unit.TicketClaims = pairs
			}
			return true
		})
	}
	return walkErr
}

// composeReceivers maps each compose-function receiver identifier to the
// //sofa:actor type of the participant in the matching specs= position. The
// first parameter is the ClusterCtx and carries no participant identity.
func composeReceivers(params *ast.FieldList, participants []ComposeParticipant) map[string]string {
	receivers := map[string]string{}
	if params == nil {
		return receivers
	}
	index := 0
	for _, field := range params.List {
		count := len(field.Names)
		if count == 0 {
			count = 1
		}
		for i := 0; i < count; i++ {
			name := ""
			if i < len(field.Names) {
				name = field.Names[i].Name
			}
			if index > 0 && name != "" && name != "_" && index-1 < len(participants) {
				receivers[name] = participants[index-1].Actor
			}
			index++
		}
	}
	return receivers
}

// composeWire decodes one `actorspec.WireRPC(c, caller, callee, opts...)` call.
func (p *parsedSpec) composeWire(call *ast.CallExpr, receivers map[string]string) (ComposeWire, error) {
	if len(call.Args) < 3 {
		return ComposeWire{}, p.errorf(call, "specgen: actorspec.WireRPC requires a context, a caller method and a callee method")
	}
	caller, err := selectorName(call.Args[1])
	if err != nil {
		return ComposeWire{}, p.errorf(call, "specgen: actorspec.WireRPC caller: %v", err)
	}
	callee, err := selectorName(call.Args[2])
	if err != nil {
		return ComposeWire{}, p.errorf(call, "specgen: actorspec.WireRPC callee: %v", err)
	}
	callerActor, ok := receivers[caller.actor]
	if !ok {
		return ComposeWire{}, p.errorf(call, "specgen: actorspec.WireRPC caller receiver %q is not a declared participant", caller.actor)
	}
	calleeActor, ok := receivers[callee.actor]
	if !ok {
		return ComposeWire{}, p.errorf(call, "specgen: actorspec.WireRPC callee receiver %q is not a declared participant", callee.actor)
	}
	wire := ComposeWire{
		Op:                strings.TrimPrefix(callee.name, "On"),
		Caller:            caller.name,
		CallerActor:       caller.actor,
		CallerParticipant: callerActor,
		Callee:            callee.name,
		CalleeActor:       callee.actor,
		CalleeParticipant: calleeActor,
	}
	if wire.Op == "" {
		return ComposeWire{}, p.errorf(call, "specgen: actorspec.WireRPC callee %q has no modelled RPC operator", callee.name)
	}
	for _, opt := range call.Args[3:] {
		optCall, ok := opt.(*ast.CallExpr)
		if !ok {
			continue
		}
		ref, refErr := selectorName(optCall.Fun)
		if refErr != nil || ref.name != "AllowTransientError" || len(optCall.Args) != 1 {
			continue
		}
		flag, err := strconv.ParseBool(selectorText(optCall.Args[0]))
		if err != nil {
			return ComposeWire{}, p.errorf(optCall, "specgen: actorspec.AllowTransientError requires a bool literal")
		}
		wire.AllowTransientError = flag
	}
	return wire, nil
}

// composeOutbox decodes one `actorspec.WireOutbox(c, from, boundary, to, handler)`
// call.
func composeOutbox(call *ast.CallExpr) (ComposeOutbox, error) {
	if len(call.Args) != 5 {
		return ComposeOutbox{}, fmt.Errorf("specgen: actorspec.WireOutbox requires a context and four string arguments")
	}
	fields := make([]string, 4)
	for i, arg := range call.Args[1:] {
		lit, ok := arg.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return ComposeOutbox{}, fmt.Errorf("specgen: actorspec.WireOutbox argument %d must be a string literal", i+2)
		}
		value, err := strconv.Unquote(lit.Value)
		if err != nil {
			return ComposeOutbox{}, fmt.Errorf("specgen: actorspec.WireOutbox argument %d: %w", i+2, err)
		}
		fields[i] = value
	}
	return ComposeOutbox{From: fields[0], Boundary: fields[1], To: fields[2], Handler: fields[3]}, nil
}

// composeTicketClaims decodes the flat ticket/claim alternation of one
// `actorspec.TicketClaim(ticket, "t1", "c1", ...)` call.
func composeTicketClaims(call *ast.CallExpr) ([]TicketClaimPair, error) {
	if len(call.Args) < 3 || (len(call.Args)-1)%2 != 0 {
		return nil, fmt.Errorf("specgen: actorspec.TicketClaim requires a ticket and ticket/claim pairs")
	}
	pairs := make([]TicketClaimPair, 0, (len(call.Args)-1)/2)
	for i := 1; i+1 < len(call.Args); i += 2 {
		ticket, err := stringLiteral(call.Args[i])
		if err != nil {
			return nil, fmt.Errorf("specgen: actorspec.TicketClaim ticket: %w", err)
		}
		claim, err := stringLiteral(call.Args[i+1])
		if err != nil {
			return nil, fmt.Errorf("specgen: actorspec.TicketClaim claim: %w", err)
		}
		pairs = append(pairs, TicketClaimPair{Ticket: ticket, Claim: claim})
	}
	return pairs, nil
}

// selectorRef is one resolved `recv.Method` wiring target.
type selectorRef struct {
	// actor is the receiver identifier, which names the participating actor.
	actor string
	// name is the method name on that receiver.
	name string
}

// selectorName resolves a `recv.Method` expression, tolerating the method-value
// parenthesisation gofmt never produces but a hand-written spec may.
func selectorName(expr ast.Expr) (selectorRef, error) {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			break
		}
		expr = paren.X
	}
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return selectorRef{}, fmt.Errorf("expected a recv.Method expression, got %s", selectorText(expr))
	}
	ident, ok := selector.X.(*ast.Ident)
	if !ok {
		return selectorRef{}, fmt.Errorf("expected a recv.Method expression, got %s", selectorText(expr))
	}
	return selectorRef{actor: ident.Name, name: selector.Sel.Name}, nil
}

// selectorText renders a selector-or-bool expression for error messages.
func selectorText(expr ast.Expr) string {
	switch node := expr.(type) {
	case *ast.Ident:
		return node.Name
	case *ast.SelectorExpr:
		return selectorText(node.X) + "." + node.Sel.Name
	case *ast.BasicLit:
		return node.Value
	}
	return fmt.Sprintf("%T", expr)
}

// stringLiteral unquotes one string literal argument.
func stringLiteral(expr ast.Expr) (string, error) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", fmt.Errorf("expected a string literal, got %s", selectorText(expr))
	}
	return strconv.Unquote(lit.Value)
}

// validate projects the declaration into the generic topology and enforces the
// selected pattern's contract. It fails closed on every missing or drifted
// declaration instead of guessing.
func (u *ComposeUnit) validate() error {
	topology, err := u.Topology()
	if err != nil {
		return err
	}
	return topology.validate()
}

// Has reports whether the model set declares a value.
func (s ModelSetIR) Has(value string) bool { return containsString(s.Values, value) }
