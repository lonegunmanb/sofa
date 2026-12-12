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

// ComposeUnit is one parsed `//sofa:compose` cluster declaration: the actors it
// composes, the finite model projection it declares, and the typed interaction
// graph recorded by the wiring function.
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
}

// ComposeWire is one synchronous cluster edge. CallerActor and CalleeActor are
// the production Actor type names resolved from the wiring receiver/argument
// expressions.
type ComposeWire struct {
	// Op is the modelled RPC operator name, derived from the callee method by
	// dropping its `On` handler prefix (`OnReleaseSlot` -> `ReleaseSlot`).
	Op                  string `json:"op"`
	Caller              string `json:"caller"`
	CallerActor         string `json:"caller_actor"`
	Callee              string `json:"callee"`
	CalleeActor         string `json:"callee_actor"`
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
		To:       "MergeActor",
		Handler:  "OnWorkerDead",
	}
)

// ParseComposeFile loads one `//sofa:compose` declaration. It is a purely
// syntactic reader: the cluster's typed wiring lives in the same package as the
// actor specs, so `go build ./contracts/...` is what guarantees the edges still
// name real methods.
func ParseComposeFile(path string) (*ComposeUnit, error) {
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
	var declared bool
	for _, comment := range p.comments() {
		wasDeclared, err := applyComposeDirective(p, comment, unit)
		if err != nil {
			return nil, err
		}
		declared = declared || wasDeclared
	}
	if !declared {
		return nil, fmt.Errorf("specgen: %s: no //sofa:compose directive found", path)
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
// It reports whether the comment was the //sofa:compose declaration itself.
func applyComposeDirective(p *parsedSpec, comment *ast.CommentGroup, unit *ComposeUnit) (bool, error) {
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
	return false, nil
}

func parseComposeDecl(p *parsedSpec, comment *ast.CommentGroup, unit *ComposeUnit, raw string) error {
	kv, err := parseKVList(raw)
	if err != nil {
		return p.errorf(comment.List[0], "specgen: malformed //sofa:compose directive: %v", err)
	}
	unit.Name = strings.TrimSpace(kv["name"])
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
				wire, err := p.composeWire(call)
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

// composeWire decodes one `actorspec.WireRPC(c, caller, callee, opts...)` call.
func (p *parsedSpec) composeWire(call *ast.CallExpr) (ComposeWire, error) {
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
	wire := ComposeWire{
		Op:          strings.TrimPrefix(callee.name, "On"),
		Caller:      caller.name,
		CallerActor: caller.actor,
		Callee:      callee.name,
		CalleeActor: callee.actor,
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

// validate rejects a declaration the frozen cluster model cannot express. It
// fails closed on every missing or drifted declaration instead of guessing.
func (u *ComposeUnit) validate() error {
	if err := u.validateHeader(); err != nil {
		return err
	}
	if err := u.validateProjection(); err != nil {
		return err
	}
	if err := u.validateTicketClaims(); err != nil {
		return err
	}
	if err := u.validateWires(); err != nil {
		return err
	}
	return u.validateOutbox()
}

func (u *ComposeUnit) validateHeader() error {
	if u.Name == "" {
		return fmt.Errorf("//sofa:compose is missing the name= field")
	}
	if len(u.Specs) == 0 {
		return fmt.Errorf("//sofa:compose is missing the specs= field")
	}
	return nil
}

func (u *ComposeUnit) validateProjection() error {
	for _, name := range []string{"Workers", "Tickets", "Claims"} {
		if _, err := u.modelSet(name); err != nil {
			return err
		}
	}
	for _, name := range []string{"MaxQueue", "MaxOutbox", "MaxFaults"} {
		if _, err := u.modelBound(name); err != nil {
			return err
		}
	}
	tickets, err := u.modelSet("Tickets")
	if err != nil {
		return err
	}
	maxQueue, err := u.modelBound("MaxQueue")
	if err != nil {
		return err
	}
	if maxQueue < len(tickets.Values) {
		return fmt.Errorf("MaxQueue = %d cannot hold the %d declared tickets", maxQueue, len(tickets.Values))
	}
	return nil
}

func (u *ComposeUnit) validateTicketClaims() error {
	tickets, err := u.modelSet("Tickets")
	if err != nil {
		return err
	}
	claims, err := u.modelSet("Claims")
	if err != nil {
		return err
	}
	if len(u.TicketClaims) == 0 {
		return fmt.Errorf("actorspec.TicketClaim is missing, so the model cannot relate a ticket to its claim")
	}
	paired := map[string]bool{}
	for _, pair := range u.TicketClaims {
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

func (u *ComposeUnit) validateWires() error {
	wired := map[string]bool{}
	for _, wire := range u.Wires {
		if wired[wire.Op] {
			return fmt.Errorf("actorspec.WireRPC declares the %s edge more than once", wire.Op)
		}
		wired[wire.Op] = true
	}
	for _, op := range composeRequiredOps {
		if !wired[op] {
			return fmt.Errorf("actorspec.WireRPC is missing the %s edge", op)
		}
		declared := u.ReplyDomains[op]
		if len(declared) == 0 {
			return fmt.Errorf("//tla:wire_reply is missing the %s reply domain", op)
		}
		for _, outcome := range composeRequiredReplyDomains[op] {
			if !containsString(declared, outcome) {
				return fmt.Errorf("//tla:wire_reply %s does not declare the %q reply the cluster model handles", op, outcome)
			}
		}
	}
	for op := range wired {
		if !containsString(composeRequiredOps, op) {
			return fmt.Errorf("actorspec.WireRPC declares the %s edge, which the cluster model does not describe", op)
		}
	}
	return nil
}

func (u *ComposeUnit) validateOutbox() error {
	if len(u.Outboxes) == 0 {
		return fmt.Errorf("actorspec.WireOutbox is missing, so the cluster has no consuming outbox")
	}
	if len(u.Outboxes) > 1 {
		return fmt.Errorf("the cluster model describes exactly one consuming outbox, got %d", len(u.Outboxes))
	}
	if u.Outboxes[0] != composeRequiredOutbox {
		return fmt.Errorf("actorspec.WireOutbox must be {%s, %s, %s, %s}, got {%s, %s, %s, %s}",
			composeRequiredOutbox.From, composeRequiredOutbox.Boundary, composeRequiredOutbox.To, composeRequiredOutbox.Handler,
			u.Outboxes[0].From, u.Outboxes[0].Boundary, u.Outboxes[0].To, u.Outboxes[0].Handler)
	}
	return nil
}

// modelSet returns the declared model set with the given name.
func (u *ComposeUnit) modelSet(name string) (ModelSetIR, error) {
	for _, set := range u.ModelSets {
		if set.Name == name {
			return set, nil
		}
	}
	return ModelSetIR{}, fmt.Errorf("//tla:model_set %s is required by the cluster model", name)
}

// modelBound returns the declared bound with the given name.
func (u *ComposeUnit) modelBound(name string) (int, error) {
	for _, bound := range u.ModelBounds {
		if bound.Name == name {
			return bound.Value, nil
		}
	}
	return 0, fmt.Errorf("//tla:bound %s is required by the cluster model", name)
}

// Has reports whether the model set declares a value.
func (s ModelSetIR) Has(value string) bool { return containsString(s.Values, value) }

// replyValues is the union of every declared reply outcome plus the packet's
// own "no reply yet" marker, sorted so the generated model is byte-stable.
func (u *ComposeUnit) replyValues() []string {
	seen := map[string]bool{"none": true}
	values := []string{"none"}
	for _, outcomes := range u.ReplyDomains {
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

// ops returns the modelled RPC method set in declaration order, which is also
// the order the generated model lists.
func (u *ComposeUnit) ops() []string {
	ops := append([]string(nil), composeRequiredOps...)
	sort.Strings(ops)
	return ops
}

// ticketClaimPairs returns the declared pairing in ticket model-set order.
func (u *ComposeUnit) ticketClaimPairs() []TicketClaimPair {
	tickets, err := u.modelSet("Tickets")
	if err != nil {
		return nil
	}
	byTicket := map[string]string{}
	for _, pair := range u.TicketClaims {
		byTicket[pair.Ticket] = pair.Claim
	}
	pairs := make([]TicketClaimPair, 0, len(tickets.Values))
	for _, ticket := range tickets.Values {
		pairs = append(pairs, TicketClaimPair{Ticket: ticket, Claim: byTicket[ticket]})
	}
	return pairs
}
