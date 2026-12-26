package specgen

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// TLA+ backend constants. MaxOutbox bounds the in-flight outbox so the reachable
// state graph stays finite; MaxInFlightProbes mirrors the production
// ProbeDispatchedAt grace period (at most one outstanding probe per worker).
const (
	tlaMaxOutboxDepth    = 3
	tlaMaxInFlightProbes = 1
	tlaInitialSFArg      = `"none"`
	tlaReminderTTL       = "-ttl"
)

// tlaCtrl is the resolved TLA+ shape of one *Ctrl field.
type tlaCtrl struct {
	GoName string
	Snake  string
	// Kind is "Seq", "Map" or "Scalar".
	Kind string
	// KeySet is the TLA+ domain of map keys.
	KeySet string
	// ValSet is the TLA+ domain of map values or of a scalar.
	ValSet string
	// ElemSet is the TLA+ domain of Seq elements.
	ElemSet string
	// StructName is the spec-declared record stored in the container, if any.
	StructName string
	// BoundName/Bound declare the finite `//tla:bound Max<Field>` domain.
	BoundName string
	Bound     int
	HasBound  bool
	// Numeric marks a numeric scalar or numeric map value, i.e. a monotonic
	// generation counter family.
	Numeric bool
	// Values is the declared literal domain of a string scalar or map value.
	Values []string
}

// tlaAction is one rendered spec action.
type tlaAction struct {
	Method string
	// SFName is the single-flight variable prefix, e.g. "sf_try_dispatch".
	SFName string
	SF     bool
	// Text holds the rendered operator definitions.
	Text string
	// ArgDomain is the TLA+ domain of sf_<act>_arg.
	ArgDomain string
	// Args holds one pinned argument slot per actorspec.PinID. A single pin
	// keeps the historical sf_<act>_arg name; two or more are numbered.
	Args []tlaPin
	// PCStates are the reachable values of sf_<act>_pc.
	PCStates []string
	// Liveness is the rendered liveness property, if any.
	Liveness string
	// FairActions names the per-branch helper actions that receive weak
	// fairness instead of the whole disjunctive action. Splitting fairness
	// keeps a non-progress branch from satisfying WF_vars while starving the
	// progress branch of a reminder-driven action.
	FairActions []string
	// Reminder is the durable reminder name that triggers this action.
	Reminder string
}

// tlaPin is one pinned single-flight argument slot.
type tlaPin struct {
	// Var is the TLA+ variable holding the slot.
	Var string
	// Pin is the translated pre-state expression of a plain PinID.
	Pin string
	// Peek is the snake name of the set field a SetPeek pin draws from. It is
	// empty for a plain pin.
	Peek string
	// PeekVar is the existential binder that ranges over Peek.
	PeekVar string
	// Domain is the TLA+ domain of the pinned value, without the sentinel.
	Domain string
}

// tlaGen accumulates generation state. Action bodies are rendered before the
// module header because the header needs the message domains discovered while
// walking the actions.
type tlaGen struct {
	ir     *ActorSpecIR
	module string

	ctrl      map[string]*tlaCtrl
	ctrlOrder []string

	sets   map[string][]string
	bounds map[string]int

	structs     map[string]*StructIR
	usedRecords map[string]bool

	actions []tlaAction

	// message channel domains
	msgLiterals [4]map[string]bool
	msgSubjects []string

	// probe channel
	probeNonce  *tlaCtrl
	probeStatus *tlaCtrl
	probeKeySet string

	// reminder channel
	reminderNames []string

	usedClamp map[string]bool
	helpers   []string

	// pinCounts holds the number of actorspec.PinID slots of every
	// single-flight action, so a wake target keeps the same variable names
	// even before its own body is rendered.
	pinCounts map[string]int

	currentMethod string
	noneLiteral   *bool

	// quantSeq numbers per-expression quantifier binders so nested or
	// side-by-side folds never collide.
	quantSeq int
}

// GenerateTLA lowers the ActorSpecIR into a TLA+ module and its TLC config. The
// artifacts are byte-identical for identical input and use LF line endings only
// so the committed proofs.lock.json fingerprint never drifts across platforms.
func GenerateTLA(ir *ActorSpecIR) ([]byte, []byte, error) {
	g, err := newTLAGen(ir)
	if err != nil {
		return nil, nil, err
	}
	module, cfg, err := g.renderModule()
	if err != nil {
		return nil, nil, err
	}
	return []byte(module), []byte(cfg), nil
}

func newTLAGen(ir *ActorSpecIR) (*tlaGen, error) {
	if ir == nil {
		return nil, fmt.Errorf("specgen: GenerateTLA: nil IR")
	}
	name := ir.Name
	if name == "" {
		name = ir.ActorType
	}
	if name == "" {
		return nil, fmt.Errorf("specgen: GenerateTLA: spec declares no actor name")
	}
	g := &tlaGen{
		ir:          ir,
		module:      name,
		ctrl:        map[string]*tlaCtrl{},
		sets:        map[string][]string{},
		bounds:      map[string]int{},
		structs:     map[string]*StructIR{},
		usedRecords: map[string]bool{},
		usedClamp:   map[string]bool{},
		pinCounts:   map[string]int{},
	}
	for i := range g.msgLiterals {
		g.msgLiterals[i] = map[string]bool{}
	}
	for _, ms := range ir.ModelSets {
		g.sets[ms.Name] = append([]string(nil), ms.Values...)
	}
	for _, b := range ir.ModelBounds {
		g.bounds[b.Name] = b.Value
	}
	for i := range ir.Structs {
		g.structs[ir.Structs[i].Name] = &ir.Structs[i]
	}
	for _, f := range ir.CtrlFields {
		c, err := g.resolveCtrl(f)
		if err != nil {
			return nil, err
		}
		g.ctrl[f.Name] = c
		g.ctrlOrder = append(g.ctrlOrder, f.Name)
	}
	if err := g.discoverProbeChannel(); err != nil {
		return nil, err
	}
	if err := g.discoverReminderNames(); err != nil {
		return nil, err
	}
	for i := range ir.Actions {
		method := ir.Actions[i].Method
		pins := countPins(&ir.Actions[i])
		if pins > maxSingleFlightArgPins {
			return nil, fmt.Errorf("action %s has %d actorspec.PinID slots, exceeding the single-flight TLA argument-slot limit of %d", method, pins, maxSingleFlightArgPins)
		}
		g.pinCounts[method] = pins
	}
	return g, nil
}

// countPins returns the number of actorspec.PinID slots of one action, i.e. the
// pinned argument bindings before the single-flight cut point.
func countPins(a *ActionIR) int {
	n := 0
	for i := range a.Stages {
		if a.SingleFlight && isCutStage(a.Stages[i]) {
			break
		}
		st := a.Stages[i]
		if st.Kind != StageAssign || len(st.Targets) == 0 || len(st.Values) == 0 {
			continue
		}
		val := st.Values[0]
		if val.Kind == ExprCall && callName(val.X) == "PinID" && len(val.Args) == 1 {
			n++
		}
	}
	return n
}

// sfArgVars lists the argument slot variables of one single-flight action. A
// single pin keeps the unnumbered name the earlier slices emitted; two or more
// pins are numbered from one.
const maxSingleFlightArgPins = 64

func (g *tlaGen) sfArgVars(method, sfName string) []string {
	n := min(g.pinCounts[method], maxSingleFlightArgPins)
	if n <= 1 {
		return []string{sfName + "_arg"}
	}
	out := make([]string, n)
	for i := range out {
		out[i] = sfName + "_arg" + strconv.Itoa(i+1)
	}
	return out
}

// ---------------------------------------------------------------------------
// controller field resolution
// ---------------------------------------------------------------------------

func (g *tlaGen) resolveCtrl(f CtrlFieldIR) (*tlaCtrl, error) {
	c := &tlaCtrl{GoName: f.Name, Snake: tlaSnake(f.Name)}
	attrs := f.TLAAttrs
	elemHint := attrs["elem"]
	if elemHint == "" {
		elemHint = attrs["keys"]
	}
	if v, ok := g.bounds["Max"+f.Name]; ok {
		c.BoundName = "Max" + f.Name
		c.Bound = v
		c.HasBound = true
	}
	kindHint := strings.ToLower(strings.TrimSpace(attrs["kind"]))
	switch {
	case strings.HasPrefix(f.GoType, "[]") && (kindHint == "set" || kindHint == "unordered_set"):
		// An unordered set is modelled as a TLA+ set: every member is reachable in
		// any order, so it carries no sequence length bound.
		return c, g.resolveSequenceCtrl(c, f, elemHint, true)
	case strings.HasPrefix(f.GoType, "[]"):
		return c, g.resolveSequenceCtrl(c, f, elemHint, false)
	case strings.HasPrefix(f.GoType, "map["):
		return c, g.resolveMapCtrl(c, f, attrs, elemHint)
	default:
		return c, g.resolveScalarCtrl(c, f, attrs)
	}
}

func (g *tlaGen) resolveSequenceCtrl(c *tlaCtrl, f CtrlFieldIR, elemHint string, unordered bool) error {
	if unordered {
		c.Kind = "Set"
	} else {
		c.Kind = "Seq"
	}
	elems, err := g.containerDomain(strings.TrimPrefix(f.GoType, "[]"), elemHint, f.Name)
	if err != nil {
		return err
	}
	c.ElemSet = elems
	c.KeySet = elems
	if !unordered && !c.HasBound {
		return fmt.Errorf("specgen: %s: ctrl field %s is a sequence and needs a finite //tla:bound Max%s length bound", g.module, f.Name, f.Name)
	}
	return nil
}

func (g *tlaGen) resolveMapCtrl(c *tlaCtrl, f CtrlFieldIR, attrs map[string]string, elemHint string) error {
	c.Kind = "Map"
	key, val, err := splitMapType(f.GoType)
	if err != nil {
		return fmt.Errorf("specgen: %s: ctrl field %s: %w", g.module, f.Name, err)
	}
	keys, err := g.containerDomain(key, elemHint, f.Name)
	if err != nil {
		return err
	}
	c.KeySet = keys
	switch {
	case g.structs[val] != nil:
		if _, err := g.recordDomainBody(val); err != nil {
			return err
		}
		c.StructName = val
		c.ValSet = val + "Set"
	case len(attrs["values"]) > 0:
		c.Values = splitValues(attrs["values"])
		c.ValSet = g.literalSet(c.Values)
	case strings.HasPrefix(val, "bool"):
		// Boolean maps model a zero-safe membership flag: Go's absent key and
		// TLA+'s FALSE init agree, so guards never compare against a sentinel
		// literal the Go runtime cannot represent.
		c.ValSet = "BOOLEAN"
	case isNumericGoType(val):
		c.Numeric = true
		if !c.HasBound {
			return fmt.Errorf("specgen: %s: ctrl field %s holds numeric values and needs a finite //tla:bound Max%s", g.module, f.Name, f.Name)
		}
		c.ValSet = "0.." + c.BoundName
	default:
		return fmt.Errorf("specgen: %s: ctrl field %s: cannot model map value type %q (add //tla:bound Max%s, a tla:\"values={...}\" tag or a spec-declared struct)", g.module, f.Name, val, f.Name)
	}
	return nil
}

func (g *tlaGen) resolveScalarCtrl(c *tlaCtrl, f CtrlFieldIR, attrs map[string]string) error {
	c.Kind = "Scalar"
	switch {
	case g.structs[f.GoType] != nil:
		if _, err := g.recordDomainBody(f.GoType); err != nil {
			return err
		}
		c.StructName = f.GoType
		c.ValSet = f.GoType + "Set"
	case len(attrs["values"]) > 0:
		c.Values = splitValues(attrs["values"])
		c.ValSet = g.literalSet(c.Values)
	case isNumericGoType(f.GoType):
		c.Numeric = true
		if !c.HasBound {
			return fmt.Errorf("specgen: %s: monotonic field %s needs a finite //tla:bound Max%s so the TLA+ state graph stays finite", g.module, f.Name, f.Name)
		}
		c.ValSet = "0.." + c.BoundName
	case strings.HasPrefix(f.GoType, "bool"):
		c.ValSet = "BOOLEAN"
	default:
		return fmt.Errorf("specgen: %s: ctrl field %s: cannot model scalar type %q (add a tla:\"values={...}\" tag)", g.module, f.Name, f.GoType)
	}
	return nil
}

// containerDomain resolves the TLA+ domain of map keys or sequence elements.
func (g *tlaGen) containerDomain(goType, hint, field string) (string, error) {
	for _, candidate := range []string{hint, goType} {
		if candidate == "" {
			continue
		}
		if g.structs[candidate] != nil {
			if _, err := g.recordDomainBody(candidate); err != nil {
				return "", err
			}
			return candidate + "Set", nil
		}
		if set, ok := g.resolveModelSet(candidate); ok {
			return set, nil
		}
	}
	return "", fmt.Errorf("specgen: %s: ctrl field %s: no model set for %q (declare //tla:model_set or a tla:\"elem=<Set>\" tag)", g.module, field, goType)
}

// resolveModelSet maps a Go type or field name hint onto a declared model set.
func (g *tlaGen) resolveModelSet(hint string) (string, bool) {
	if _, ok := g.sets[hint]; ok {
		return hint, true
	}
	base := strings.TrimSuffix(strings.TrimSuffix(hint, "ID"), "Id")
	if base != hint {
		if _, ok := g.sets[base+"s"]; ok {
			return base + "s", true
		}
	}
	if _, ok := g.sets[hint+"s"]; ok {
		return hint + "s", true
	}
	return "", false
}

func splitMapType(goType string) (string, string, error) {
	rest := strings.TrimPrefix(goType, "map[")
	depth := 1
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return rest[:i], rest[i+1:], nil
			}
		}
	}
	return "", "", fmt.Errorf("malformed map type %q", goType)
}

func splitValues(raw string) []string {
	raw = strings.TrimSpace(raw)
	// The struct tag keeps the braces of `values={A,B}`; strip them so the
	// literal domain is exactly the declared identifiers.
	raw = strings.TrimSuffix(strings.TrimPrefix(raw, "{"), "}")
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func tlaSnake(name string) string {
	var b strings.Builder
	for i, r := range name {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				prev, _ := utf8.DecodeRuneInString(name[i-1:])
				next := rune(0)
				if i+1 < len(name) {
					next, _ = utf8.DecodeRuneInString(name[i+1:])
				}
				if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') ||
					((prev >= 'A' && prev <= 'Z') && next >= 'a' && next <= 'z') {
					b.WriteByte('_')
				}
			}
			b.WriteRune(r - 'A' + 'a')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isNumericGoType(t string) bool {
	switch t {
	case "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64":
		return true
	}
	return false
}

func (g *tlaGen) literalSet(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = strconv.Quote(strings.TrimSpace(v))
	}
	return "{" + strings.Join(quoted, ", ") + "}"
}

// recordDomainBody renders the field list of a spec struct record domain and
// registers the struct so the module header emits it.
func (g *tlaGen) recordDomainBody(name string) (string, error) {
	s := g.structs[name]
	if s == nil {
		return "", fmt.Errorf("specgen: %s: unknown spec struct %q", g.module, name)
	}
	g.usedRecords[name] = true
	fields := make([]string, 0, len(s.Fields))
	for _, f := range s.Fields {
		dom, err := g.fieldDomain(s.Name, f)
		if err != nil {
			return "", err
		}
		fields = append(fields, tlaSnake(f.Name)+" : "+dom)
	}
	return strings.Join(fields, ", "), nil
}

// fieldDomain resolves the TLA+ domain of one struct field.
func (g *tlaGen) fieldDomain(structName string, f StructFieldIR) (string, error) {
	if g.structs[f.GoType] != nil {
		if _, err := g.recordDomainBody(f.GoType); err != nil {
			return "", err
		}
		return f.GoType + "Set", nil
	}
	switch {
	case isNumericGoType(f.GoType):
		bound := "Max" + f.Name
		if _, ok := g.bounds[bound]; !ok {
			return "", fmt.Errorf("specgen: %s: struct %s field %s is numeric and needs a finite //tla:bound %s", g.module, structName, f.Name, bound)
		}
		return "0.." + bound, nil
	case strings.HasPrefix(f.GoType, "bool"):
		return "BOOLEAN", nil
	}
	set, ok := g.resolveModelSet(f.Name)
	if !ok {
		return "", fmt.Errorf("specgen: %s: struct %s field %s: cannot infer a model set (declare //tla:model_set %s = {...})", g.module, structName, f.Name, f.Name+"s")
	}
	// A cleared reference is represented by the "none" sentinel in props such as
	// `Lease{WorkerID: "none"}`; allow it whenever the spec uses it.
	if g.usesLiteral("none") {
		return "(" + set + ` \cup {"none"})`, nil
	}
	return set, nil
}

// usesLiteral reports whether any string literal of the spec equals want.
func (g *tlaGen) usesLiteral(want string) bool {
	if want == "none" {
		if g.noneLiteral != nil {
			return *g.noneLiteral
		}
	}
	found := false
	for i := range g.ir.Actions {
		a := &g.ir.Actions[i]
		if stagesUseLiteral(a.Stages, want) {
			found = true
			break
		}
		for j := range a.Requires {
			if exprUsesLiteral(&a.Requires[j].Expr, want) {
				found = true
				break
			}
		}
		if found {
			break
		}
		for j := range a.Emits {
			for k := range a.Emits[j].Args {
				if exprUsesLiteral(&a.Emits[j].Args[k], want) {
					found = true
					break
				}
			}
		}
	}
	if want == "none" {
		g.noneLiteral = &found
	}
	return found
}

func exprUsesLiteral(e *ExprIR, want string) bool {
	if e == nil {
		return false
	}
	if e.Kind == ExprLiteral {
		if v, err := strconv.Unquote(e.Value); err == nil && v == want {
			return true
		}
	}
	for _, sub := range []*ExprIR{e.X, e.Y, e.Low, e.High, e.Max} {
		if exprUsesLiteral(sub, want) {
			return true
		}
	}
	for i := range e.Args {
		if exprUsesLiteral(&e.Args[i], want) {
			return true
		}
	}
	return false
}

func stagesUseLiteral(stages []StageIR, want string) bool {
	for i := range stages {
		if stageUsesLiteral(&stages[i], want) {
			return true
		}
	}
	return false
}

func stageUsesLiteral(st *StageIR, want string) bool {
	if exprUsesLiteral(st.Expr, want) {
		return true
	}
	for j := range st.Targets {
		if exprUsesLiteral(&st.Targets[j], want) {
			return true
		}
	}
	for j := range st.Values {
		if exprUsesLiteral(&st.Values[j], want) {
			return true
		}
	}
	if st.Call != nil {
		for j := range st.Call.Args {
			if exprUsesLiteral(&st.Call.Args[j], want) {
				return true
			}
		}
	}
	for j := range st.Cases {
		if stagesUseLiteral(st.Cases[j].Body, want) {
			return true
		}
	}
	if st.Range != nil && stagesUseLiteral(st.Range.Body, want) {
		return true
	}
	return stagesUseLiteral(st.Body, want) || stagesUseLiteral(st.Else, want)
}

func (g *tlaGen) recordFieldsOf(name string) []StructFieldIR {
	if s := g.structs[name]; s != nil {
		return s.Fields
	}
	return nil
}

// ---------------------------------------------------------------------------
// channel discovery
// ---------------------------------------------------------------------------

// discoverProbeChannel finds the monotonic nonce map and its paired worker
// status map. The spec source never names the probe channel, so the backend
// synthesizes it from the shape of the bounded generation counters.
func (g *tlaGen) discoverProbeChannel() error {
	// The nonce is the generation fence itself, so an explicitly named `*Nonce`
	// counter always wins over an earlier numeric map: picking the first numeric
	// map would hand the probe channel an unrelated capacity field and let the
	// environment-quiescence reduction zero it, breaking every read that depends
	// on it.
	for _, name := range g.ctrlOrder {
		if c := g.ctrl[name]; c.Kind == "Map" && c.Numeric && strings.HasSuffix(c.GoName, "Nonce") {
			g.probeNonce = c
			g.probeKeySet = c.KeySet
			break
		}
	}
	if g.probeNonce == nil {
		return nil
	}
	for _, name := range g.ctrlOrder {
		if c := g.ctrl[name]; c.Kind == "Map" && len(c.Values) > 0 && c.KeySet == g.probeKeySet {
			g.probeStatus = c
			break
		}
	}
	return nil
}

// discoverReminderNames collects every durable reminder name the spec can
// schedule so the reminder channel domain is finite and complete.
func (g *tlaGen) discoverReminderNames() error {
	seen := map[string]bool{}
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		g.reminderNames = append(g.reminderNames, name)
	}
	for i := range g.ir.Actions {
		a := &g.ir.Actions[i]
		add(a.Reminder)
		add(a.RetryReminder)
		for _, r := range a.Reminders {
			if len(r.Args) > 0 && r.Args[0].Kind == ExprLiteral {
				if v, err := strconv.Unquote(r.Args[0].Value); err == nil {
					add(v)
				}
			}
		}
	}
	sort.Strings(g.reminderNames)
	return nil
}

// quietStatusValues returns the status literals that mean "no outstanding
// probe": every declared status except the verdict the probe consumer writes.
// Declaration order is preserved so the generated guard stays stable.
func (g *tlaGen) quietStatusValues() []string {
	if g.probeStatus == nil {
		return nil
	}
	verdict := map[string]bool{}
	for i := range g.ir.Actions {
		a := &g.ir.Actions[i]
		if !g.consumesProbe(a) {
			continue
		}
		for si := range a.Stages {
			st := a.Stages[si]
			if st.ContainerOp != OpMapSet || st.Field != g.probeStatus.GoName {
				continue
			}
			args := containerOpArgs(st)
			if len(args) != 2 || args[1].Kind != ExprLiteral {
				continue
			}
			if v, err := strconv.Unquote(args[1].Value); err == nil {
				verdict[v] = true
			}
		}
	}
	var quiet []string
	for _, v := range g.probeStatus.Values {
		if !verdict[v] {
			quiet = append(quiet, v)
		}
	}
	return quiet
}

// reminderAnchoredGeneration pairs a monotone `<x>_epoch` counter with the
// `<x>-ttl` reminder that guards it and the phase field it is quiet in.
func (g *tlaGen) reminderAnchoredGeneration(epochField string) (string, *tlaCtrl, string) {
	prefix := strings.TrimSuffix(epochField, "Epoch")
	if prefix == "" {
		return "", nil, ""
	}
	want := tlaSnake(prefix) + tlaReminderTTL
	phase := g.reminderPhase(prefix)
	if phase == nil {
		return "", nil, ""
	}
	scheduled, quiet := g.reminderScheduleState(want, phase)
	if !scheduled || quiet == "" {
		return "", nil, ""
	}
	return want, phase, quiet
}

func (g *tlaGen) reminderPhase(prefix string) *tlaCtrl {
	for _, name := range g.ctrlOrder {
		c := g.ctrl[name]
		if c.Kind == "Scalar" && len(c.Values) > 0 && strings.HasPrefix(c.GoName, prefix) {
			return c
		}
	}
	return nil
}

func (g *tlaGen) reminderScheduleState(want string, phase *tlaCtrl) (bool, string) {
	scheduled, quiet := false, ""
	for i := range g.ir.Actions {
		a := &g.ir.Actions[i]
		for _, rem := range a.Reminders {
			if len(rem.Args) == 0 || rem.Args[0].Kind != ExprLiteral {
				continue
			}
			name, err := strconv.Unquote(rem.Args[0].Value)
			if err != nil || name != want {
				continue
			}
			scheduled = true
			if rem.Method != "CancelReminder" {
				continue
			}
			if value, ok := quietValueForPhase(a, phase.GoName); ok {
				quiet = value
			}
		}
	}
	return scheduled, quiet
}

func quietValueForPhase(a *ActionIR, fieldName string) (string, bool) {
	quiet, found := "", false
	for _, as := range a.Assignments {
		for k, target := range as.Targets {
			if field, ok := ctrlFieldOf(target); !ok || field != fieldName {
				continue
			}
			if k < len(as.Values) && as.Values[k].Kind == ExprLiteral {
				if v, err := strconv.Unquote(as.Values[k].Value); err == nil {
					quiet, found = v, true
				}
			}
		}
	}
	return quiet, found
}

// consumesProbe reports whether the action handles a probe report, i.e. a guard
// compares a request number against the nonce map.
func (g *tlaGen) consumesProbe(a *ActionIR) bool {
	if g.probeNonce == nil {
		return false
	}
	for _, guard := range a.Requires {
		if exprMentionsCtrlField(&guard.Expr, g.ir.CtrlType, g.probeNonce.GoName) {
			return true
		}
	}
	return false
}

// probeWorkerExpr returns the worker expression of a probe report guard, i.e.
// the index used to look the nonce up in the nonce map.
func (g *tlaGen) probeWorkerExpr(a *ActionIR) *ExprIR {
	if g.probeNonce == nil {
		return nil
	}
	for i := range a.Requires {
		if e := findCtrlIndex(&a.Requires[i].Expr, g.ir.CtrlType, g.probeNonce.GoName); e != nil {
			return e
		}
	}
	return nil
}

// probePackets renders the whole record of the in-flight probe packet this
// action answers. A report guard compares the reported nonce against the nonce
// stored for the reporting worker, and only one probe per worker can be in
// flight, so the pre-state nonce map names exactly the dispatched packet.
func (g *tlaGen) probePackets(a *ActionIR, sc *tlaScope) ([]string, error) {
	workerExpr := g.probeWorkerExpr(a)
	if workerExpr == nil {
		return nil, fmt.Errorf("probe consumer has no worker index in its report guard")
	}
	worker, err := g.translate(workerExpr, sc, newTLAPath())
	if err != nil {
		return nil, err
	}
	record := "[worker |-> " + worker + ", nonce |-> state." + g.probeNonce.Snake + "[" + worker + "]]"
	return []string{record}, nil
}

func exprMentionsCtrlField(e *ExprIR, ctrlType, field string) bool {
	if e == nil {
		return false
	}
	if e.Kind == ExprIndex {
		if x, ok := ctrlFieldSelector(e.X, ctrlType); ok && x == field {
			return true
		}
	}
	for _, sub := range []*ExprIR{e.X, e.Y, e.Low, e.High, e.Max} {
		if exprMentionsCtrlField(sub, ctrlType, field) {
			return true
		}
	}
	for i := range e.Args {
		if exprMentionsCtrlField(&e.Args[i], ctrlType, field) {
			return true
		}
	}
	return false
}

func findCtrlIndex(e *ExprIR, ctrlType, field string) *ExprIR {
	if e == nil {
		return nil
	}
	if e.Kind == ExprIndex {
		if x, ok := ctrlFieldSelector(e.X, ctrlType); ok && x == field {
			return e.Y
		}
	}
	for _, sub := range []*ExprIR{e.X, e.Y, e.Low, e.High, e.Max} {
		if got := findCtrlIndex(sub, ctrlType, field); got != nil {
			return got
		}
	}
	for i := range e.Args {
		if got := findCtrlIndex(&e.Args[i], ctrlType, field); got != nil {
			return got
		}
	}
	return nil
}

func ctrlFieldSelector(e *ExprIR, ctrlType string) (string, bool) {
	if e == nil || e.Kind != ExprSelector || e.X == nil || e.X.Kind != ExprIdent {
		return "", false
	}
	// ctrlType is the declared control-state *type*; the selector receiver is
	// the local ctrl parameter, so matching on the type name would never hit.
	// The field name is what identifies a control-state read.
	_ = ctrlType
	return e.Name, true
}

// ctrlFieldOf resolves `ctrl.<Field>` or `&ctrl.<Field>` to the field name.
func ctrlFieldOf(e ExprIR) (string, bool) {
	for e.Kind == ExprUnary && e.Op == "&" && e.X != nil {
		e = *e.X
	}
	if e.Kind != ExprSelector || e.X == nil || e.X.Kind != ExprIdent {
		return "", false
	}
	return e.Name, true
}

// ---------------------------------------------------------------------------
// scopes, binders and paths
// ---------------------------------------------------------------------------

// tlaBinders tracks the existential binders one disjunct needs.
type tlaBinders struct {
	order        []string
	dom          map[string]string
	proj         map[string]bool
	reqParam     string
	reqType      string
	reminderName string
	reminderVar  string
}

func (b *tlaBinders) bind(name, dom string) {
	if _, ok := b.dom[name]; ok {
		return
	}
	b.dom[name] = dom
	b.order = append(b.order, name)
}

func (b *tlaBinders) bindProjection(name, dom string) {
	if b.proj == nil {
		b.proj = map[string]bool{}
	}
	b.bind(name, dom)
	b.proj[name] = true
}

// tlaScope is the identifier resolution environment of one action.
type tlaScope struct {
	gen       *tlaGen
	ctrlParam string
	stateVar  string
	locals    map[string]string
	localDom  map[string]string
	valVars   map[string]string
	binders   *tlaBinders
	// projLocals maps a local bound to an actorspec.Eval[Proj](...) projection
	// to the projection struct type, so proj.<Field> translates to the same
	// nondeterministic environment variable as req_<field>.
	projLocals map[string]string
}

func (s *tlaScope) clone() *tlaScope {
	cp := *s
	cp.locals = map[string]string{}
	for k, v := range s.locals {
		cp.locals[k] = v
	}
	cp.localDom = map[string]string{}
	for k, v := range s.localDom {
		cp.localDom[k] = v
	}
	cp.valVars = map[string]string{}
	for k, v := range s.valVars {
		cp.valVars[k] = v
	}
	cp.projLocals = map[string]string{}
	for k, v := range s.projLocals {
		cp.projLocals[k] = v
	}
	return &cp
}

// withStateParam returns a scope whose ctrl reads go through another state
// variable (used by the recursive range folds).
func (s *tlaScope) withStateParam(name string) *tlaScope {
	cp := s.clone()
	cp.stateVar = name
	return cp
}

// tlaPath is one disjunct of an action's next-state relation.
type tlaPath struct {
	guards    []string
	pending   map[string]string
	probesAdd []string
	// probePackets holds whole probe records to remove, so a probe report
	// consumes exactly the packet it answered instead of every probe of that
	// worker.
	probePackets []string
	remAdd       []string
	remDel       []string
	outParts     []string
	wakes        []string
}

func newTLAPath() *tlaPath {
	return &tlaPath{pending: map[string]string{}}
}

func (p *tlaPath) clone() *tlaPath {
	cp := &tlaPath{pending: map[string]string{}}
	cp.guards = append(cp.guards, p.guards...)
	for k, v := range p.pending {
		cp.pending[k] = v
	}
	cp.probesAdd = append(cp.probesAdd, p.probesAdd...)
	cp.probePackets = append(cp.probePackets, p.probePackets...)
	cp.remAdd = append(cp.remAdd, p.remAdd...)
	cp.remDel = append(cp.remDel, p.remDel...)
	cp.outParts = append(cp.outParts, p.outParts...)
	cp.wakes = append(cp.wakes, p.wakes...)
	return cp
}

// ---------------------------------------------------------------------------
// expression translation
// ---------------------------------------------------------------------------

func (g *tlaGen) translate(e *ExprIR, sc *tlaScope, p *tlaPath) (string, error) {
	if e == nil {
		return "", fmt.Errorf("nil expression")
	}
	switch e.Kind {
	case ExprIdent:
		if v, ok := sc.locals[e.Name]; ok {
			return v, nil
		}
		switch e.Name {
		case "true":
			return "TRUE", nil
		case "false":
			return "FALSE", nil
		}
		return "", fmt.Errorf("identifier %q is not bound in the TLA+ model", e.Name)
	case ExprLiteral:
		return e.Value, nil
	case ExprParen:
		inner, err := g.translate(e.X, sc, p)
		if err != nil {
			return "", err
		}
		return "(" + inner + ")", nil
	case ExprSelector:
		return g.translateSelector(e, sc, p)
	case ExprIndex:
		return g.translateIndex(e, sc, p)
	case ExprBinary:
		return g.translateBinary(e, sc, p)
	case ExprUnary:
		inner, err := g.translate(e.X, sc, p)
		if err != nil {
			return "", err
		}
		switch e.Op {
		case "!":
			return "~(" + inner + ")", nil
		case "-":
			return "-(" + inner + ")", nil
		case "&", "*":
			return inner, nil
		}
		return "", fmt.Errorf("unsupported unary operator %q", e.Op)
	case ExprCall:
		return g.translateCall(e, sc, p)
	case ExprCompositeLit:
		return g.translateCompositeLit(e, sc, p)
	case ExprFuncLit:
		return "", fmt.Errorf("function literal %q is only supported as an argument to a bounded fold", e.GoString())
	}
	return "", fmt.Errorf("unsupported expression kind %q", e.Kind)
}

func (g *tlaGen) translateSelector(e *ExprIR, sc *tlaScope, p *tlaPath) (string, error) {
	if e.X == nil || e.X.Kind != ExprIdent {
		return "", fmt.Errorf("unsupported selector %q", e.GoString())
	}
	base := e.X.Name
	switch {
	case base == sc.ctrlParam:
		c := g.ctrl[e.Name]
		if c == nil {
			return "", fmt.Errorf("ctrl has no field %q", e.Name)
		}
		return g.currentValue(c, sc, p)
	case sc.binders != nil && sc.binders.reminderName != "" && base == sc.binders.reminderVar:
		return sc.binders.reminderVar + "." + tlaSnake(e.Name), nil
	case sc.binders != nil && base == sc.binders.reqParam:
		return g.requestField(base, e.Name, sc)
	case sc.binders != nil && sc.projLocals[base] != "":
		return g.projectionFieldTyped(base, e.Name, sc.projLocals[base], sc)
	}
	if accessor, ok := sc.valVars[base]; ok {
		return accessor + "." + tlaSnake(e.Name), nil
	}
	return "", fmt.Errorf("selector %q is not bound in the TLA+ model", e.GoString())
}

// requestField binds a request struct field as a nondeterministic environment
// value and returns its TLA+ name.
func (g *tlaGen) requestField(param, field string, sc *tlaScope) (string, error) {
	return g.requestFieldTyped(param, field, sc.binders.reqType, sc)
}

func (g *tlaGen) requestFieldTyped(param, field, typName string, sc *tlaScope) (string, error) {
	name := param + "_" + tlaSnake(field)
	dom, err := g.requestFieldDomain(typName, field)
	if err != nil {
		return "", err
	}
	sc.binders.bind(name, dom)
	return name, nil
}

func (g *tlaGen) projectionFieldTyped(param, field, typName string, sc *tlaScope) (string, error) {
	name := param + "_" + tlaSnake(field)
	dom, err := g.requestFieldDomain(typName, field)
	if err != nil {
		return "", err
	}
	sc.binders.bindProjection(name, dom)
	return name, nil
}

func (g *tlaGen) requestFieldDomain(reqType, field string) (string, error) {
	for _, f := range g.recordFieldsOf(reqType) {
		if f.Name != field {
			continue
		}
		if g.structs[f.GoType] != nil {
			if _, err := g.recordDomainBody(f.GoType); err != nil {
				return "", err
			}
			return f.GoType + "Set", nil
		}
		switch {
		case isNumericGoType(f.GoType):
			bound := "Max" + f.Name
			if _, ok := g.bounds[bound]; !ok {
				return "", fmt.Errorf("request field %s.%s is numeric and needs //tla:bound %s", reqType, f.Name, bound)
			}
			return "0.." + bound, nil
		case strings.HasPrefix(f.GoType, "bool"):
			return "BOOLEAN", nil
		}
		if set, ok := g.resolveModelSet(f.Name); ok {
			return set, nil
		}
		return "", fmt.Errorf("request field %s.%s needs a model set (declare //tla:model_set)", reqType, f.Name)
	}
	return "", fmt.Errorf("request type %s has no field %s", reqType, field)
}

func (g *tlaGen) translateIndex(e *ExprIR, sc *tlaScope, p *tlaPath) (string, error) {
	if e.X == nil || e.X.Kind != ExprSelector || e.X.X == nil || e.X.X.Kind != ExprIdent {
		return "", fmt.Errorf("unsupported index expression %q", e.GoString())
	}
	if e.X.X.Name != sc.ctrlParam {
		return "", fmt.Errorf("unsupported index expression %q", e.GoString())
	}
	c := g.ctrl[e.X.Name]
	if c == nil {
		return "", fmt.Errorf("ctrl has no field %q", e.X.Name)
	}
	base, err := g.translateSelector(e.X, sc, p)
	if err != nil {
		return "", err
	}
	idx, err := g.translate(e.Y, sc, p)
	if err != nil {
		return "", err
	}
	switch c.Kind {
	case "Map":
		return base + "[" + idx + "]", nil
	case "Seq":
		if n, ok := tlaIntLiteral(idx); ok && n == 0 {
			return "Head(" + base + ")", nil
		}
		return base + "[" + idx + " + 1]", nil
	}
	return "", fmt.Errorf("field %s is not indexable", e.X.Name)
}

func tlaIntLiteral(s string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0, false
	}
	return n, true
}

func (g *tlaGen) translateBinary(e *ExprIR, sc *tlaScope, p *tlaPath) (string, error) {
	left, err := g.translate(e.X, sc, p)
	if err != nil {
		return "", err
	}
	right, err := g.translate(e.Y, sc, p)
	if err != nil {
		return "", err
	}
	op := ""
	switch e.Op {
	case "==":
		op = "="
	case "!=":
		op = "#"
	case "&&":
		op = "/\\"
	case "||":
		op = "\\/"
	case "<", "<=", ">", ">=", "+", "-", "*", "%":
		op = e.Op
	default:
		return "", fmt.Errorf("unsupported binary operator %q", e.Op)
	}
	return "(" + left + " " + op + " " + right + ")", nil
}

func (g *tlaGen) translateCall(e *ExprIR, sc *tlaScope, p *tlaPath) (string, error) {
	if e.X != nil && e.X.Kind == ExprIdent && e.X.Name == "len" {
		return g.translateLenCall(e, sc, p)
	}
	if e.X != nil && e.X.Kind == ExprSelector && e.X.X != nil && e.X.X.Kind == ExprIdent {
		if e.X.X.Name == "actorspec" {
			if text, ok, err := g.translateActorspecCall(e, sc, p); ok || err != nil {
				return text, err
			}
		}
		if len(e.Args) == 0 && sc.projLocals[e.X.X.Name] != "" {
			return g.translateSelector(&ExprIR{Kind: ExprSelector, X: e.X.X, Name: e.X.Name}, sc, p)
		}
	}
	return "", fmt.Errorf("call %q has no TLA+ translation", e.GoString())
}

func (g *tlaGen) translateLenCall(e *ExprIR, sc *tlaScope, p *tlaPath) (string, error) {
	if len(e.Args) != 1 {
		return "", fmt.Errorf("len expects one argument")
	}
	inner, err := g.translate(&e.Args[0], sc, p)
	if err != nil {
		return "", err
	}
	if c := g.ctrlFieldOfExpr(&e.Args[0], sc); c != nil && c.Kind == "Set" {
		return "Cardinality(" + inner + ")", nil
	}
	return "Len(" + inner + ")", nil
}

func (g *tlaGen) translateActorspecCall(e *ExprIR, sc *tlaScope, p *tlaPath) (string, bool, error) {
	if op, ok := tlaPredicateOperators[e.X.Name]; ok {
		text, err := g.translateOpArgs(e, sc, p, e.X.Name, op.arity, op.render, true)
		return text, true, err
	}
	if op, ok := tlaSetOperators[e.X.Name]; ok {
		text, err := g.translateOpArgs(e, sc, p, e.X.Name, op.arity, op.render, false)
		return text, true, err
	}
	if e.X.Name == "MapTrueCount" {
		if len(e.Args) != 1 {
			return "", true, fmt.Errorf("MapTrueCount expects 1 argument")
		}
		c := g.ctrlFieldOfExpr(&e.Args[0], sc)
		if c == nil || c.Kind != "Map" || c.ValSet != "BOOLEAN" {
			return "", true, fmt.Errorf("MapTrueCount requires a boolean map ctrl field")
		}
		value, err := g.currentValue(c, sc, p)
		if err != nil {
			return "", true, err
		}
		return "Cardinality({tlaTrueKey \\in " + c.KeySet + " : " + value + "[tlaTrueKey]})", true, nil
	}
	if e.X.Name == "MapForAll" || e.X.Name == "MapNonZeroCount" || e.X.Name == "SeqForAll" || e.X.Name == "SetForAll" {
		text, err := g.translateInvariantFold(e, sc, p)
		return text, true, err
	}
	return "", false, nil
}

// translateInvariantFold lowers the key-generic predicate folds used by Inv_*
// assertions into finite TLA+ quantifiers over the control container's model
// domain.
func (g *tlaGen) translateInvariantFold(e *ExprIR, sc *tlaScope, p *tlaPath) (string, error) {
	switch e.X.Name {
	case "MapNonZeroCount":
		return g.translateMapNonZeroCount(e, sc, p)
	case "MapForAll":
		return g.translateMapForAll(e, sc, p)
	case "SeqForAll":
		return g.translateSeqForAll(e, sc, p)
	case "SetForAll":
		return g.translateSetForAll(e, sc, p)
	}
	return "", fmt.Errorf("unsupported invariant fold %q", e.X.Name)
}

func (g *tlaGen) translateSetForAll(e *ExprIR, sc *tlaScope, p *tlaPath) (string, error) {
	if len(e.Args) != 2 {
		return "", fmt.Errorf("SetForAll expects 2 arguments")
	}
	c := g.ctrlFieldOfExpr(&e.Args[0], sc)
	if c == nil || c.Kind != "Set" {
		return "", fmt.Errorf("SetForAll requires a set ctrl field")
	}
	fn := &e.Args[1]
	if fn.Kind != ExprFuncLit || fn.X == nil || len(fn.FuncParams) != 1 {
		return "", fmt.Errorf("SetForAll requires a one-parameter function literal")
	}
	value, err := g.currentValue(c, sc, p)
	if err != nil {
		return "", err
	}
	g.quantSeq++
	elemVar := fmt.Sprintf("qElem%d", g.quantSeq)
	inner := sc.clone()
	inner.locals[fn.FuncParams[0].Name] = elemVar
	body, err := g.translate(fn.X, inner, p)
	if err != nil {
		return "", err
	}
	return "(\\A " + elemVar + " \\in " + value + " : (" + body + "))", nil
}

func (g *tlaGen) translateMapNonZeroCount(e *ExprIR, sc *tlaScope, p *tlaPath) (string, error) {
	if len(e.Args) != 1 {
		return "", fmt.Errorf("MapNonZeroCount expects 1 argument")
	}
	c := g.ctrlFieldOfExpr(&e.Args[0], sc)
	if c == nil || c.Kind != "Map" || !c.Numeric {
		return "", fmt.Errorf("MapNonZeroCount requires a numeric map ctrl field")
	}
	value, err := g.currentValue(c, sc, p)
	if err != nil {
		return "", err
	}
	g.quantSeq++
	keyVar := fmt.Sprintf("qKey%d", g.quantSeq)
	return "Cardinality({" + keyVar + " \\in " + c.KeySet + " : " + value + "[" + keyVar + "] # 0})", nil
}

func (g *tlaGen) translateMapForAll(e *ExprIR, sc *tlaScope, p *tlaPath) (string, error) {
	if len(e.Args) != 2 {
		return "", fmt.Errorf("MapForAll expects 2 arguments")
	}
	c := g.ctrlFieldOfExpr(&e.Args[0], sc)
	if c == nil || c.Kind != "Map" {
		return "", fmt.Errorf("MapForAll requires a map ctrl field")
	}
	fn := &e.Args[1]
	if fn.Kind != ExprFuncLit || fn.X == nil || len(fn.FuncParams) != 2 {
		return "", fmt.Errorf("MapForAll requires a two-parameter function literal")
	}
	value, err := g.currentValue(c, sc, p)
	if err != nil {
		return "", err
	}
	g.quantSeq++
	keyVar := fmt.Sprintf("qKey%d", g.quantSeq)
	inner := sc.clone()
	inner.locals[fn.FuncParams[0].Name] = keyVar
	inner.locals[fn.FuncParams[1].Name] = value + "[" + keyVar + "]"
	body, err := g.translate(fn.X, inner, p)
	if err != nil {
		return "", err
	}
	return "(\\A " + keyVar + " \\in " + c.KeySet + " : (" + body + "))", nil
}

func (g *tlaGen) translateSeqForAll(e *ExprIR, sc *tlaScope, p *tlaPath) (string, error) {
	if len(e.Args) != 2 {
		return "", fmt.Errorf("SeqForAll expects 2 arguments")
	}
	c := g.ctrlFieldOfExpr(&e.Args[0], sc)
	if c == nil || c.Kind != "Seq" {
		return "", fmt.Errorf("SeqForAll requires a sequence ctrl field")
	}
	fn := &e.Args[1]
	if fn.Kind != ExprFuncLit || fn.X == nil || len(fn.FuncParams) != 1 {
		return "", fmt.Errorf("SeqForAll requires a one-parameter function literal")
	}
	value, err := g.currentValue(c, sc, p)
	if err != nil {
		return "", err
	}
	g.quantSeq++
	idxVar := fmt.Sprintf("qIdx%d", g.quantSeq)
	inner := sc.clone()
	inner.locals[fn.FuncParams[0].Name] = value + "[" + idxVar + "]"
	body, err := g.translate(fn.X, inner, p)
	if err != nil {
		return "", err
	}
	return "(\\A " + idxVar + " \\in DOMAIN " + value + " : (" + body + "))", nil
}

func (g *tlaGen) translateOpArgs(e *ExprIR, sc *tlaScope, p *tlaPath, name string, arity int, render func([]string) string, parenthesize bool) (string, error) {
	if len(e.Args) != arity {
		return "", fmt.Errorf("%s expects %d arguments", name, arity)
	}
	args := make([]string, 0, len(e.Args))
	for i := range e.Args {
		text, err := g.translate(&e.Args[i], sc, p)
		if err != nil {
			return "", err
		}
		if parenthesize {
			text = "(" + text + ")"
		}
		args = append(args, text)
	}
	return render(args), nil
}

// tlaSetOperators maps the unordered-set and container reader markers onto their
// TLA+ spelling.
var tlaSetOperators = map[string]struct {
	arity  int
	render func([]string) string
}{
	"SetHas":  {2, func(a []string) string { return "(" + a[1] + " \\in " + a[0] + ")" }},
	"SetLen":  {1, func(a []string) string { return "Cardinality(" + a[0] + ")" }},
	"SetPeek": {1, func(a []string) string { return "CHOOSE x \\in " + a[0] + " : TRUE" }},
	"SeqHas":  {2, func(a []string) string { return "(\\E i \\in DOMAIN " + a[0] + " : " + a[0] + "[i] = " + a[1] + ")" }},
	"SeqLen":  {1, func(a []string) string { return "Len(" + a[0] + ")" }},
	"SeqHead": {1, func(a []string) string { return "Head(" + a[0] + ")" }},
	"MapGet":  {2, func(a []string) string { return a[0] + "[" + a[1] + "]" }},
}

// ctrlFieldOfExpr resolves a bare ctrl field selector to its resolved shape.
func (g *tlaGen) ctrlFieldOfExpr(e *ExprIR, sc *tlaScope) *tlaCtrl {
	if e == nil || e.Kind != ExprSelector || e.X == nil || e.X.Kind != ExprIdent || e.X.Name != sc.ctrlParam {
		return nil
	}
	return g.ctrl[e.Name]
}

// tlaPredicateOperators maps the actorspec temporal/logical predicate markers
// onto their TLA+ spelling.
var tlaPredicateOperators = map[string]struct {
	arity  int
	render func([]string) string
}{
	"Implies":    {2, func(a []string) string { return "(" + a[0] + " => " + a[1] + ")" }},
	"Always":     {1, func(a []string) string { return "[]" + a[0] }},
	"Eventually": {1, func(a []string) string { return "<>" + a[0] }},
	"LeadsTo":    {2, func(a []string) string { return a[0] + " ~> " + a[1] }},
}

func (g *tlaGen) translateCompositeLit(e *ExprIR, sc *tlaScope, p *tlaPath) (string, error) {
	typeName := ""
	if e.X != nil && e.X.Kind == ExprIdent {
		typeName = e.X.Name
	}
	fields := g.recordFieldsOf(typeName)
	if fields == nil {
		return "", fmt.Errorf("composite literal %q is not a spec-declared struct", e.GoString())
	}
	values := map[string]string{}
	for i := range e.Args {
		kv := e.Args[i]
		if kv.Kind != ExprKeyValue {
			return "", fmt.Errorf("composite literal %q must use keyed fields", e.GoString())
		}
		val, err := g.translate(kv.Y, sc, p)
		if err != nil {
			return "", err
		}
		values[kv.X.Name] = g.clampStructField(fields, kv.X.Name, val)
	}
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		v, ok := values[f.Name]
		if !ok {
			v = g.zeroGoValue(f.GoType, f.Name)
		}
		parts = append(parts, tlaSnake(f.Name)+" |-> "+v)
	}
	return "[" + strings.Join(parts, ", ") + "]", nil
}

// clampStructField wraps a numeric record field write with its finite bound.
func (g *tlaGen) clampStructField(fields []StructFieldIR, name, val string) string {
	for _, f := range fields {
		if f.Name != name {
			continue
		}
		if !isNumericGoType(f.GoType) {
			return val
		}
		bound := "Max" + f.Name
		if _, ok := g.bounds[bound]; !ok {
			return val
		}
		g.usedClamp[bound] = true
		return "Clamp" + bound + "(" + val + ")"
	}
	return val
}

// clamp wraps a write to a bounded numeric ctrl field.
func (g *tlaGen) clamp(c *tlaCtrl, val string) string {
	if c == nil || !c.Numeric || !c.HasBound {
		return val
	}
	g.usedClamp[c.BoundName] = true
	return "Clamp" + c.BoundName + "(" + val + ")"
}

// ---------------------------------------------------------------------------
// stage walking
// ---------------------------------------------------------------------------

func (g *tlaGen) walk(stages []StageIR, sc *tlaScope, paths []*tlaPath) ([]*tlaPath, error) {
	for i := range stages {
		var err error
		paths, err = g.walkStage(stages[i], sc, paths)
		if err != nil {
			return nil, err
		}
	}
	return paths, nil
}

func (g *tlaGen) walkStage(st StageIR, sc *tlaScope, paths []*tlaPath) ([]*tlaPath, error) {
	switch st.Kind {
	case StageRequire, StageBranchRequire:
		return g.guardStage(st, sc, paths)
	case StageSingleFlight, StageReturn, StageExpr, StageDomainCall, StageEffectsCall:
		return paths, nil
	case StageBlock:
		return g.walk(st.Body, sc, paths)
	case StageEmit:
		return g.emitStages(st.Call, sc, paths)
	case StageWakeSelf:
		return g.wakeSelfStage(st.Call, paths)
	case StageScheduleReminder:
		return g.scheduleReminderStages(st.Call, sc, paths)
	case StageCancelReminder:
		return g.cancelReminderStages(st.Call, paths)
	case StageAssign:
		return g.assignStages(st, sc, paths)
	case StageContainerOp:
		return g.containerOpStages(st, sc, paths)
	case StageRange:
		return g.rangeStages(st, sc, paths)
	case StageIf:
		return g.ifStage(st, sc, paths)
	case StageSwitch:
		return g.switchStage(st, sc, paths)
	}
	return nil, fmt.Errorf("stage kind %q has no TLA+ translation", st.Kind)
}

func (g *tlaGen) guardStage(st StageIR, sc *tlaScope, paths []*tlaPath) ([]*tlaPath, error) {
	for _, p := range paths {
		grd, err := g.translate(st.Expr, sc, p)
		if err != nil {
			return nil, err
		}
		p.guards = append(p.guards, grd)
	}
	return paths, nil
}

func (g *tlaGen) emitStages(call *CallIR, sc *tlaScope, paths []*tlaPath) ([]*tlaPath, error) {
	for _, p := range paths {
		if err := g.emitStage(call, sc, p); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

func (g *tlaGen) scheduleReminderStages(call *CallIR, sc *tlaScope, paths []*tlaPath) ([]*tlaPath, error) {
	for _, p := range paths {
		if err := g.scheduleReminderStage(call, sc, p); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

func (g *tlaGen) cancelReminderStages(call *CallIR, paths []*tlaPath) ([]*tlaPath, error) {
	for _, p := range paths {
		if err := g.cancelReminderStage(call, p); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

func (g *tlaGen) assignStages(st StageIR, sc *tlaScope, paths []*tlaPath) ([]*tlaPath, error) {
	for _, p := range paths {
		if err := g.assignStage(st, sc, p); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

func (g *tlaGen) containerOpStages(st StageIR, sc *tlaScope, paths []*tlaPath) ([]*tlaPath, error) {
	for _, p := range paths {
		if err := g.containerOpStage(st, sc, p); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

func (g *tlaGen) rangeStages(st StageIR, sc *tlaScope, paths []*tlaPath) ([]*tlaPath, error) {
	for _, p := range paths {
		if err := g.rangeStage(st, sc, p); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

func (g *tlaGen) wakeSelfStage(call *CallIR, paths []*tlaPath) ([]*tlaPath, error) {
	if call == nil || len(call.Args) == 0 {
		return nil, fmt.Errorf("malformed s.WakeSelf call")
	}
	target, err := strconv.Unquote(call.Args[0].Value)
	if err != nil {
		return nil, fmt.Errorf("s.WakeSelf target must be a string literal")
	}
	var sf *tlaAction
	for i := range g.actions {
		a := &g.actions[i]
		if !a.SF {
			continue
		}
		if strings.TrimPrefix(a.Method, "On") == target || a.Method == target {
			sf = a
			break
		}
	}
	if sf == nil {
		return nil, fmt.Errorf("s.WakeSelf(%q) targets no single-flight action", target)
	}
	for _, p := range paths {
		p.wakes = append(p.wakes, sf.SFName+"_wake")
	}
	return paths, nil
}

func (g *tlaGen) scheduleReminderStage(call *CallIR, sc *tlaScope, p *tlaPath) error {
	if call == nil || len(call.Args) == 0 {
		return fmt.Errorf("malformed s.ScheduleReminder call")
	}
	name, err := strconv.Unquote(call.Args[0].Value)
	if err != nil {
		return fmt.Errorf("s.ScheduleReminder name must be a string literal")
	}
	epoch := "0"
	if len(call.Args) >= 3 {
		epoch, err = g.translate(&call.Args[2], sc, p)
		if err != nil {
			return err
		}
	} else if c, ok := g.ctrl["Epoch"]; ok {
		epoch = "state." + c.Snake
	}
	p.remAdd = append(p.remAdd, "[name |-> "+strconv.Quote(name)+", epoch |-> "+epoch+"]")
	return nil
}

func (g *tlaGen) cancelReminderStage(call *CallIR, p *tlaPath) error {
	if call == nil || len(call.Args) == 0 {
		return fmt.Errorf("malformed s.CancelReminder call")
	}
	name, err := strconv.Unquote(call.Args[0].Value)
	if err != nil {
		return fmt.Errorf("s.CancelReminder name must be a string literal")
	}
	p.remDel = append(p.remDel, name)
	return nil
}

func (g *tlaGen) assignStage(st StageIR, sc *tlaScope, p *tlaPath) error {
	if len(st.Targets) == 0 || len(st.Values) == 0 {
		return fmt.Errorf("malformed assignment")
	}
	// Typed projection assignment: remember the struct type so proj.<Field>
	// reads bind the same nondeterministic environment variables as req.<Field>.
	if st.ProjectionType != "" && st.Targets[0].Kind == ExprIdent {
		if name := st.Targets[0].Name; name != "_" {
			sc.projLocals[name] = st.ProjectionType
		}
		return nil
	}
	// Local variable declaration: hoist as a pre-state expression.
	if st.Targets[0].Kind == ExprIdent {
		name := st.Targets[0].Name
		if name == "_" {
			return nil
		}
		if val, err := g.translate(&st.Values[0], sc, p); err == nil {
			sc.locals[name] = val
			if dom, derr := g.domainOf(&st.Values[0], sc, p); derr == nil {
				sc.localDom[name] = dom
			}
		}
		return nil
	}
	field, ok := ctrlFieldOf(st.Targets[0])
	if !ok {
		return fmt.Errorf("unsupported assignment target %q", st.Targets[0].GoString())
	}
	c := g.ctrl[field]
	if c == nil {
		return fmt.Errorf("ctrl has no field %q", field)
	}
	if st.ContainerOp != "" {
		return g.applyContainerOp(c, st.ContainerOp, containerOpArgs(st), sc, p)
	}
	if c.Kind == "Seq" && st.Values[0].Kind == ExprIdent && st.Values[0].Name == "nil" {
		p.pending[field] = "<<>>"
		return nil
	}
	val, err := g.translate(&st.Values[0], sc, p)
	if err != nil {
		return err
	}
	p.pending[field] = g.clamp(c, val)
	return nil
}

func (g *tlaGen) containerOpStage(st StageIR, sc *tlaScope, p *tlaPath) error {
	c := g.ctrl[st.Field]
	if c == nil {
		return fmt.Errorf("ctrl has no field %q", st.Field)
	}
	return g.applyContainerOp(c, st.ContainerOp, containerOpArgs(st), sc, p)
}

func (g *tlaGen) applyContainerOp(c *tlaCtrl, op string, args []ExprIR, sc *tlaScope, p *tlaPath) error {
	cur, err := g.currentValue(c, sc, p)
	if err != nil {
		return err
	}
	switch op {
	case OpMapSet, OpMapDelete:
		return g.applyMapSet(c, cur, args, sc, p)
	case OpMapReset:
		return g.applyMapReset(c, args, p)
	case OpSeqAppend, OpSeqPrepend:
		return g.applySeqInsert(c, op, cur, args, sc, p)
	case OpSeqRemove:
		return g.applySeqRemove(c, cur, args, sc, p)
	case OpSeqTail:
		return g.applySeqTail(c, cur, args, p)
	case OpSetAdd, OpSetDel:
		return g.applySetOp(c, op, cur, args, sc, p)
	}
	return fmt.Errorf("unsupported container operation %q on %s", op, c.GoName)
}

func (g *tlaGen) applyMapReset(c *tlaCtrl, args []ExprIR, p *tlaPath) error {
	if c.Kind != "Map" {
		return fmt.Errorf("MapReset on non-map field %s", c.GoName)
	}
	if len(args) != 0 {
		return fmt.Errorf("MapReset on %s expects 0 arguments, got %d", c.GoName, len(args))
	}
	p.pending[c.GoName] = g.emptyMapValue(c)
	return nil
}

func (g *tlaGen) applyMapSet(c *tlaCtrl, cur string, args []ExprIR, sc *tlaScope, p *tlaPath) error {
	if c.Kind != "Map" {
		return fmt.Errorf("MapSet on non-map field %s", c.GoName)
	}
	if len(args) != 2 {
		return fmt.Errorf("MapSet on %s expects 2 arguments, got %d", c.GoName, len(args))
	}
	key, err := g.translate(&args[0], sc, p)
	if err != nil {
		return err
	}
	val, err := g.translate(&args[1], sc, p)
	if err != nil {
		return err
	}
	val = g.clamp(c, val)
	p.pending[c.GoName] = "[" + cur + " EXCEPT ![" + key + "] = " + val + "]"
	if c == g.probeNonce {
		p.guards = append(p.guards,
			"Cardinality({p \\in probes : p.worker = "+key+"}) < MaxInFlightProbes")
		p.probesAdd = append(p.probesAdd, "[worker |-> "+key+", nonce |-> "+val+"]")
	}
	return nil
}

func (g *tlaGen) applySeqInsert(c *tlaCtrl, op, cur string, args []ExprIR, sc *tlaScope, p *tlaPath) error {
	if c.Kind != "Seq" {
		return fmt.Errorf("%s on non-sequence field %s", op, c.GoName)
	}
	if len(args) != 1 {
		return fmt.Errorf("%s on %s expects 1 argument, got %d", op, c.GoName, len(args))
	}
	val, err := g.translate(&args[0], sc, p)
	if err != nil {
		return err
	}
	p.guards = append(p.guards, "Len("+cur+") < "+c.BoundName)
	if op == OpSeqAppend {
		p.pending[c.GoName] = "Append(" + cur + ", " + val + ")"
		return nil
	}
	p.pending[c.GoName] = "<<" + val + ">> \\o " + cur
	return nil
}

func (g *tlaGen) applySeqRemove(c *tlaCtrl, cur string, args []ExprIR, sc *tlaScope, p *tlaPath) error {
	if c.Kind != "Seq" {
		return fmt.Errorf("SeqRemove on non-sequence field %s", c.GoName)
	}
	if len(args) != 1 {
		return fmt.Errorf("SeqRemove on %s expects 1 argument, got %d", c.GoName, len(args))
	}
	val, err := g.translate(&args[0], sc, p)
	if err != nil {
		return err
	}
	p.pending[c.GoName] = "SelectSeq(" + cur + ", LAMBDA x : x # " + val + ")"
	return nil
}

func (g *tlaGen) applySeqTail(c *tlaCtrl, cur string, args []ExprIR, p *tlaPath) error {
	if c.Kind != "Seq" {
		return fmt.Errorf("SeqTail on non-sequence field %s", c.GoName)
	}
	if len(args) != 0 {
		return fmt.Errorf("SeqTail on %s expects 0 arguments, got %d", c.GoName, len(args))
	}
	p.pending[c.GoName] = "Tail(" + cur + ")"
	return nil
}

func (g *tlaGen) applySetOp(c *tlaCtrl, op, cur string, args []ExprIR, sc *tlaScope, p *tlaPath) error {
	if c.Kind != "Set" {
		return fmt.Errorf("%s on non-set field %s", op, c.GoName)
	}
	if len(args) != 1 {
		return fmt.Errorf("%s on %s expects 1 argument, got %d", op, c.GoName, len(args))
	}
	val, err := g.translate(&args[0], sc, p)
	if err != nil {
		return err
	}
	if op == OpSetAdd {
		p.pending[c.GoName] = "(" + cur + " \\cup {" + val + "})"
		return nil
	}
	p.pending[c.GoName] = "(" + cur + " \\ {" + val + "})"
	return nil
}

// currentValue returns the current (possibly rewritten) value of a ctrl field.
func (g *tlaGen) currentValue(c *tlaCtrl, sc *tlaScope, p *tlaPath) (string, error) {
	if v, ok := p.pending[c.GoName]; ok {
		return v, nil
	}
	if sc.stateVar == "" {
		return "", fmt.Errorf("no state variable in scope")
	}
	return sc.stateVar + "." + c.Snake, nil
}

func (g *tlaGen) ifStage(st StageIR, sc *tlaScope, paths []*tlaPath) ([]*tlaPath, error) {
	var out []*tlaPath
	for _, p := range paths {
		thenP := p.clone()
		elseP := p.clone()
		if !g.isEffectsCallExpr(st.Expr, sc) {
			grd, err := g.translate(st.Expr, sc, p)
			if err != nil {
				return nil, err
			}
			thenP.guards = append(thenP.guards, grd)
			elseP.guards = append(elseP.guards, "~("+grd+")")
		}
		thenPaths, err := g.walk(st.Body, sc, []*tlaPath{thenP})
		if err != nil {
			return nil, err
		}
		out = append(out, thenPaths...)
		if len(st.Else) == 0 {
			out = append(out, elseP)
			continue
		}
		elsePaths, err := g.walk(st.Else, sc, []*tlaPath{elseP})
		if err != nil {
			return nil, err
		}
		out = append(out, elsePaths...)
	}
	return out, nil
}

func (g *tlaGen) switchStage(st StageIR, sc *tlaScope, paths []*tlaPath) ([]*tlaPath, error) {
	var out []*tlaPath
	for _, p := range paths {
		for i := range st.Cases {
			br, err := g.walk(st.Cases[i].Body, sc, []*tlaPath{p.clone()})
			if err != nil {
				return nil, err
			}
			out = append(out, br...)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("switch has no reachable case")
	}
	return out, nil
}

// isEffectsCallExpr reports whether the expression calls an effect, i.e. a
// boundary method whose outcome is nondeterministic in the model. A pure
// actorspec marker call such as actorspec.SetHas is never an effect, so its
// truth value stays a real guard instead of forking both branches unguarded.
func (g *tlaGen) isEffectsCallExpr(e *ExprIR, sc *tlaScope) bool {
	if e == nil || e.Kind != ExprCall || e.X == nil || e.X.Kind != ExprSelector {
		return false
	}
	base := e.X.X
	if base == nil || base.Kind != ExprIdent {
		return false
	}
	if base.Name == "actorspec" {
		return false
	}
	_ = sc
	return true
}

// ---------------------------------------------------------------------------
// range translation
// ---------------------------------------------------------------------------

func (g *tlaGen) rangeStage(st StageIR, sc *tlaScope, p *tlaPath) error {
	if st.Range == nil {
		return fmt.Errorf("malformed range stage")
	}
	r := *st.Range
	c := g.ctrl[r.Container]
	if c == nil {
		return fmt.Errorf("range over unknown ctrl field %q", r.Container)
	}
	if _, ok := p.pending[r.Container]; ok {
		return fmt.Errorf("range over %s after the same field was already written in this action is not supported", r.Container)
	}
	switch r.Kind {
	case "map":
		return g.mapRange(r, c, sc, p)
	case "seq":
		return g.seqRange(r, c, sc, p)
	}
	return fmt.Errorf("range kind %q is not supported", r.Kind)
}

// mapRange lowers a bounded map loop into one function-comprehension EXCEPT. A
// quantified conjunction such as `\A k \in Tickets : state' = ...` is always
// FALSE for more than one key and would silently turn the branch into dead code.
// mapWrite is one ctrl map write found inside a bounded map loop, together
// with the condition under which the loop body reaches it.
type mapWrite struct {
	cond  string
	value string
}

func (g *tlaGen) mapRange(r RangeStmtIR, c *tlaCtrl, sc *tlaScope, p *tlaPath) error {
	if c.Kind != "Map" {
		return fmt.Errorf("map range over non-map field %s", c.GoName)
	}
	keyVar := r.KeyVar
	if keyVar == "" || keyVar == "_" {
		keyVar = "k"
	}
	accessor := "state." + c.Snake + "[" + keyVar + "]"
	sub := sc.clone()
	if r.ValVar != "" && r.ValVar != "_" {
		if c.StructName != "" {
			sub.valVars[r.ValVar] = accessor
		} else {
			// A scalar map value has no selector to hang the accessor on, so
			// bind the loop variable straight to the indexed element.
			sub.locals[r.ValVar] = accessor
		}
	}
	sub.locals[keyVar] = keyVar
	sub.localDom[keyVar] = c.KeySet

	var writes []mapWrite
	if err := g.collectMapWrites(r.Body, c, keyVar, sub, p, "", &writes); err != nil {
		return err
	}
	if len(writes) == 0 {
		return fmt.Errorf("map range body must call actorspec.MapSet(&ctrl.%s, %s, ...)", c.GoName, keyVar)
	}
	// Later writes win, so they are tested first. The composition stays a
	// single comprehension because a quantified EXCEPT conjunction would be
	// unsatisfiable whenever two keys are written.
	value := accessor
	for i := range writes {
		value = "IF " + writes[i].cond + " THEN " + writes[i].value + " ELSE " + value
	}
	p.pending[c.GoName] = "[" + keyVar + " \\in " + c.KeySet + " |-> " + value + "]"
	return nil
}

// collectMapWrites flattens the writes of one loop body into condition/value
// pairs. Only the map the loop ranges over may be written: the loop key indexes
// that map, so a write to any other map has no single position in the generated
// comprehension and must fail closed instead of being misdirected.
func (g *tlaGen) collectMapWrites(stages []StageIR, c *tlaCtrl, keyVar string, sc *tlaScope, p *tlaPath, cond string, out *[]mapWrite) error {
	guard := cond
	if guard == "" {
		guard = "TRUE"
	}
	for i := range stages {
		nextGuard, err := g.collectMapWriteStage(&stages[i], c, keyVar, sc, p, guard, out)
		if err != nil {
			return err
		}
		guard = nextGuard
	}
	return nil
}

func (g *tlaGen) collectMapWriteStage(st *StageIR, c *tlaCtrl, keyVar string, sc *tlaScope, p *tlaPath, guard string, out *[]mapWrite) (string, error) {
	switch st.Kind {
	case StageIf:
		return guard, g.collectMapIf(st, c, keyVar, sc, p, guard, out)
	case StageContainerOp:
		return guard, g.collectMapSet(st, c, keyVar, sc, p, guard, out)
	case StageRequire, StageBranchRequire:
		// A guard inside the loop is not a write; keep it as the write's
		// condition so the comprehension honours it.
		inner, err := g.translate(st.Expr, sc, p)
		if err != nil {
			return guard, err
		}
		return combineCond(guard, inner), nil
	default:
		return guard, fmt.Errorf("map range body may only contain if/MapSet (found %q)", st.Kind)
	}
}

func (g *tlaGen) collectMapIf(st *StageIR, c *tlaCtrl, keyVar string, sc *tlaScope, p *tlaPath, cond string, out *[]mapWrite) error {
	if len(st.Init) > 0 {
		return fmt.Errorf("map range condition with an init statement is not supported")
	}
	inner, err := g.translate(st.Expr, sc, p)
	if err != nil {
		return err
	}
	if err := g.collectMapWrites(st.Body, c, keyVar, sc, p, combineCond(cond, inner), out); err != nil {
		return err
	}
	return g.collectMapWrites(st.Else, c, keyVar, sc, p, combineCond(cond, "~("+inner+")"), out)
}

func (g *tlaGen) collectMapSet(st *StageIR, c *tlaCtrl, keyVar string, sc *tlaScope, p *tlaPath, guard string, out *[]mapWrite) error {
	if st.ContainerOp != OpMapSet && st.ContainerOp != OpMapDelete {
		return fmt.Errorf("map range body may only call actorspec.MapSet or actorspec.MapDelete (found %q)", st.ContainerOp)
	}
	if st.Field != c.GoName {
		return fmt.Errorf("map range over %s cannot write %s: the loop key indexes %s", c.GoName, st.Field, c.GoName)
	}
	args := containerOpArgs(*st)
	if len(args) != 2 {
		return fmt.Errorf("MapSet on %s expects 2 arguments, got %d", c.GoName, len(args))
	}
	key, err := g.translate(&args[0], sc, p)
	if err != nil {
		return err
	}
	if key != keyVar {
		return fmt.Errorf("map range over %s cannot write key %s: only the loop key %s is positional", c.GoName, key, keyVar)
	}
	val, err := g.translate(&args[1], sc, p)
	if err != nil {
		return err
	}
	*out = append(*out, mapWrite{cond: guard, value: g.clamp(c, val)})
	return nil
}

// combineCond conjoins two loop conditions, keeping the parenthesised form the
// translator already produces.
func combineCond(outer, inner string) string {
	if outer == "" || outer == "TRUE" {
		return inner
	}
	return "(" + outer + " /\\ " + inner + ")"
}

// seqRange folds the emits of a bounded sequence loop into a recursive operator
// so the batch stays one ordered concatenation instead of a quantified
// conjunction. A guard inside the loop filters the batch: FR-008 requires a
// sequence loop that only emits for some elements to stay modelable.
func (g *tlaGen) seqRange(r RangeStmtIR, c *tlaCtrl, sc *tlaScope, p *tlaPath) error {
	if c.Kind != "Seq" {
		return fmt.Errorf("seq range over non-sequence field %s", c.GoName)
	}
	name := "EmittedFor_" + g.currentMethod
	iter := r.ValVar
	if iter == "" || iter == "_" {
		iter = "x"
	}
	sub := sc.withStateParam("s")
	sub.locals[iter] = "s." + c.Snake + "[i]"
	sub.localDom[iter] = c.ElemSet
	if r.KeyVar != "" && r.KeyVar != "_" {
		sub.locals[r.KeyVar] = "i - 1"
	}
	parts, err := g.seqFoldParts(r.Body, sub, p, 0)
	if err != nil {
		return err
	}
	if len(parts) == 0 {
		return nil
	}
	// The fold is a module-level operator, so every variable the action bound
	// existentially (the request parameters) has to travel as a formal argument;
	// otherwise the emitted module references an unknown operator.
	params := append([]string{}, sc.binders.order...)
	formals := append([]string{"s", "i"}, params...)
	call := append([]string{"state", "1"}, params...)
	underscores := make([]string, len(formals))
	for i := range underscores {
		underscores[i] = "_"
	}
	recursive := append([]string{"s", "i + 1"}, params...)
	var b strings.Builder
	b.WriteString("RECURSIVE " + name + "(" + strings.Join(underscores, ", ") + ")\n")
	b.WriteString(name + "(" + strings.Join(formals, ", ") + ") ==\n")
	b.WriteString("  IF i > Len(s." + c.Snake + ")\n")
	b.WriteString("  THEN <<>>\n")
	b.WriteString("  ELSE " + strings.Join(parts, " \\o ") + " \\o " + name + "(" + strings.Join(recursive, ", ") + ")\n")
	g.helpers = append(g.helpers, b.String())
	p.outParts = append(p.outParts, name+"("+strings.Join(call, ", ")+")")
	return nil
}

// seqFoldParts renders the per-element contributions of one sequence loop
// body: one TLA+ sequence expression per emit, with guards turned into
// IF/ELSE filters. Each part is a complete expression so the caller can join
// them with \\o in body order; an empty list means the loop builds nothing.
func (g *tlaGen) seqFoldParts(stages []StageIR, sc *tlaScope, p *tlaPath, depth int) ([]string, error) {
	if depth > 8 {
		return nil, fmt.Errorf("sequence range is nested too deeply")
	}
	var parts []string
	for i := range stages {
		st := stages[i]
		switch st.Kind {
		case StageEmit:
			rec, err := g.messageRecord(st.Call, sc, p)
			if err != nil {
				return nil, err
			}
			parts = append(parts, "<<"+rec+">>")
		case StageIf:
			if len(st.Init) > 0 {
				return nil, fmt.Errorf("sequence range condition with an init statement is not supported")
			}
			inner, err := g.translate(st.Expr, sc, p)
			if err != nil {
				return nil, err
			}
			thenParts, err := g.seqFoldParts(st.Body, sc, p, depth+1)
			if err != nil {
				return nil, err
			}
			elseParts, err := g.seqFoldParts(st.Else, sc, p, depth+1)
			if err != nil {
				return nil, err
			}
			if len(thenParts) == 0 && len(elseParts) == 0 {
				continue
			}
			parts = append(parts, "IF "+inner+" THEN "+seqFoldJoin(thenParts)+" ELSE "+seqFoldJoin(elseParts))
		default:
			return nil, fmt.Errorf("sequence range body may only s.Emit or guard s.Emit (found %q)", st.Kind)
		}
	}
	return parts, nil
}

// seqFoldJoin concatenates the contributions of one branch into a single
// sequence expression, defaulting to the empty sequence.
func seqFoldJoin(parts []string) string {
	if len(parts) == 0 {
		return "<<>>"
	}
	return strings.Join(parts, " \\o ")
}

// ---------------------------------------------------------------------------
// emits and domains
// ---------------------------------------------------------------------------

func (g *tlaGen) emitStage(call *CallIR, sc *tlaScope, p *tlaPath) error {
	rec, err := g.messageRecord(call, sc, p)
	if err != nil {
		return err
	}
	p.outParts = append(p.outParts, "<<"+rec+">>")
	return nil
}

func (g *tlaGen) messageRecord(call *CallIR, sc *tlaScope, p *tlaPath) (string, error) {
	// The optional fifth argument is a transport-only correlation id: the
	// abstract message record keeps its four-field shape so the model never
	// carries runtime bookkeeping.
	if call == nil || len(call.Args) < 4 || len(call.Args) > 5 {
		return "", fmt.Errorf("s.Emit expects (kind, actor, subject, event[, correlationID])")
	}
	names := []string{"kind", "actor", "subject", "event"}
	parts := make([]string, 4)
	for i := range names {
		val, err := g.translate(&call.Args[i], sc, p)
		if err != nil {
			return "", err
		}
		if i == 2 {
			dom, err := g.domainOf(&call.Args[i], sc, p)
			if err != nil {
				return "", err
			}
			g.addSubject(dom)
		} else {
			if call.Args[i].Kind != ExprLiteral {
				return "", fmt.Errorf("s.Emit %s must be a string literal", names[i])
			}
			lit, err := strconv.Unquote(call.Args[i].Value)
			if err != nil {
				return "", fmt.Errorf("s.Emit %s must be a string literal", names[i])
			}
			g.msgLiterals[i][lit] = true
		}
		parts[i] = names[i] + " |-> " + val
	}
	return "[" + strings.Join(parts, ", ") + "]", nil
}

func (g *tlaGen) addSubject(dom string) {
	for _, existing := range g.msgSubjects {
		if existing == dom {
			return
		}
	}
	g.msgSubjects = append(g.msgSubjects, dom)
}

// domainOf resolves the TLA+ domain of a message subject expression.
func (g *tlaGen) domainOf(e *ExprIR, sc *tlaScope, p *tlaPath) (string, error) {
	_ = p
	switch e.Kind {
	case ExprLiteral:
		if v, err := strconv.Unquote(e.Value); err == nil {
			return "{" + strconv.Quote(v) + "}", nil
		}
		return "{" + e.Value + "}", nil
	case ExprIdent:
		if dom, ok := sc.localDom[e.Name]; ok {
			return dom, nil
		}
		if _, ok := sc.valVars[e.Name]; ok {
			if c := g.seqFieldOf(sc.stateVar); c != nil {
				return c.ElemSet, nil
			}
		}
		return "", fmt.Errorf("cannot infer the domain of %q", e.GoString())
	case ExprSelector:
		if e.X != nil && e.X.Kind == ExprIdent {
			if projType := sc.projLocals[e.X.Name]; projType != "" {
				return g.requestFieldDomain(projType, e.Name)
			}
			if sc.binders != nil && e.X.Name == sc.binders.reqParam {
				return g.requestFieldDomain(sc.binders.reqType, e.Name)
			}
		}
		return "", fmt.Errorf("cannot infer the domain of %q", e.GoString())
	case ExprCall:
		// A message subject read out of a control map inherits the map's declared
		// value domain, e.g. actorspec.MapGet(ctrl.TicketRuns, ticketID).
		if e.X != nil && e.X.Kind == ExprSelector && e.X.Name == "MapGet" &&
			e.X.X != nil && e.X.X.Kind == ExprIdent && e.X.X.Name == "actorspec" && len(e.Args) == 2 {
			if c := g.ctrlFieldOfExpr(&e.Args[0], sc); c != nil && c.Kind == "Map" {
				return c.ValSet, nil
			}
		}
		return "", fmt.Errorf("cannot infer the domain of %q", e.GoString())
	}
	return "", fmt.Errorf("cannot infer the domain of %q", e.GoString())
}

// seqFieldOf returns the ctrl field a range accessor reads from, so a message
// subject drawn from a sequence fold inherits the sequence element domain.
func (g *tlaGen) seqFieldOf(stateVar string) *tlaCtrl {
	for _, name := range g.ctrlOrder {
		if c := g.ctrl[name]; c.Kind == "Seq" {
			return c
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// action rendering
// ---------------------------------------------------------------------------

func paramByRole(a *ActionIR, role string) string {
	for _, p := range a.Params {
		if p.Role == role {
			return p.Name
		}
	}
	return ""
}

func (g *tlaGen) newScope(a *ActionIR) *tlaScope {
	ctrlParam := paramByRole(a, RoleCtrl)
	if ctrlParam == "" {
		ctrlParam = "ctrl"
	}
	sc := &tlaScope{
		gen:        g,
		ctrlParam:  ctrlParam,
		stateVar:   "state",
		locals:     map[string]string{},
		localDom:   map[string]string{},
		valVars:    map[string]string{},
		projLocals: map[string]string{},
		binders: &tlaBinders{
			dom:      map[string]string{},
			reqParam: paramByRole(a, RoleRequest),
			reqType:  a.Req,
		},
	}
	if a.Reminder != "" {
		sc.binders.reminderName = a.Reminder
		sc.binders.reminderVar = sc.binders.reqParam
	}
	return sc
}

// isCutStage reports whether the stage crosses the single-flight cut point, i.e.
// whether it touches state after the boundary call.
func isCutStage(st StageIR) bool {
	switch st.Kind {
	case StageRequire, StageBranchRequire, StageSingleFlight, StageReturn, StageExpr, StageDomainCall:
		return false
	case StageAssign:
		return len(st.Targets) == 0 || st.Targets[0].Kind != ExprIdent
	}
	return true
}

func (g *tlaGen) renderAction(a *ActionIR) (tlaAction, error) {
	prevMethod := g.currentMethod
	g.currentMethod = a.Method
	defer func() { g.currentMethod = prevMethod }()

	sc := g.newScope(a)
	out := tlaAction{Method: a.Method, SF: a.SingleFlight, Reminder: a.Reminder}
	if a.SingleFlight {
		out.SFName = "sf_" + tlaSnake(strings.TrimPrefix(a.Method, "On"))
		out.ArgDomain = `{"none"}`
	}

	pre, rest := splitActionStages(a)
	preGuards, livenessGuards, err := g.collectPreflight(a, pre, sc, &out)
	if err != nil {
		return out, err
	}

	resumePaths, err := g.walk(rest, sc, []*tlaPath{newTLAPath()})
	if err != nil {
		return out, fmt.Errorf("action %s: %w", a.Method, err)
	}
	if len(resumePaths) == 0 {
		return out, fmt.Errorf("action %s has no reachable branch", a.Method)
	}
	if g.consumesProbe(a) {
		consumed, err := g.probePackets(a, sc)
		if err != nil {
			return out, fmt.Errorf("action %s: %w", a.Method, err)
		}
		for _, p := range resumePaths {
			p.probePackets = append(p.probePackets, consumed...)
		}
	}

	if !a.SingleFlight {
		return g.finishSimpleAction(a, sc, out, resumePaths)
	}
	return g.finishSingleFlightAction(a, sc, out, resumePaths, preGuards, livenessGuards)
}

func splitActionStages(a *ActionIR) ([]StageIR, []StageIR) {
	if !a.SingleFlight {
		return nil, a.Stages
	}
	for i := range a.Stages {
		if isCutStage(a.Stages[i]) {
			return a.Stages[:i], a.Stages[i:]
		}
	}
	return a.Stages, nil
}

func (g *tlaGen) collectPreflight(a *ActionIR, pre []StageIR, sc *tlaScope, out *tlaAction) ([]string, []string, error) {
	// Pre-flight: guards, pinned single-flight arguments and hoisted locals.
	var preGuards []string
	// livenessGuards keeps the subset of the pre guards that only mentions
	// state, so the liveness property never references an environment binder.
	var livenessGuards []string
	argVars := g.sfArgVars(a.Method, out.SFName)
	pinIdx := 0
	for i := range pre {
		switch pre[i].Kind {
		case StageRequire, StageBranchRequire:
			bound := len(sc.binders.order)
			grd, err := g.translate(pre[i].Expr, sc, newTLAPath())
			if err != nil {
				return nil, nil, fmt.Errorf("action %s: %w", a.Method, err)
			}
			preGuards = append(preGuards, grd)
			if len(sc.binders.order) == bound {
				livenessGuards = append(livenessGuards, grd)
			}
		case StageAssign:
			if err := g.collectPreflightAssign(pre[i], sc, out, argVars, &pinIdx); err != nil {
				return nil, nil, fmt.Errorf("action %s: %w", a.Method, err)
			}
		}
	}
	return preGuards, livenessGuards, nil
}

func (g *tlaGen) collectPreflightAssign(st StageIR, sc *tlaScope, out *tlaAction, argVars []string, pinIdx *int) error {
	if len(st.Targets) == 0 || len(st.Values) == 0 || st.Targets[0].Kind != ExprIdent {
		return nil
	}
	name := st.Targets[0].Name
	if st.ProjectionType != "" {
		if name != "_" {
			sc.projLocals[name] = st.ProjectionType
		}
		return nil
	}
	val := st.Values[0]
	if val.Kind == ExprCall && callName(val.X) == "PinID" && len(val.Args) == 1 {
		pin, err := g.buildPin(&val.Args[0], argVars, *pinIdx, sc)
		if err != nil {
			return err
		}
		*pinIdx++
		out.Args = append(out.Args, pin)
		if len(out.Args) == 1 {
			out.ArgDomain = pin.Domain + ` \cup {"none"}`
		}
		sc.locals[name] = pin.Var
		sc.localDom[name] = pin.Domain
		return nil
	}
	if inner, err := g.translate(&val, sc, newTLAPath()); err == nil {
		sc.locals[name] = inner
	}
	return nil
}

func (g *tlaGen) finishSimpleAction(a *ActionIR, sc *tlaScope, out tlaAction, resumePaths []*tlaPath) (tlaAction, error) {
	// Wide multi-way reminder actions mix progress and cleanup branches under
	// one reminder. Fairness on the disjunction alone lets a cleanup branch
	// satisfy WF_vars forever while a progress branch never runs. Narrower
	// reminder actions keep their historical single constraint so their proven
	// model fingerprints do not churn.
	if len(g.ir.Liveness) > 0 && a.Reminder != "" && len(resumePaths) > 3 {
		text, fair, err := g.renderBranchFairDisjunction(a.Method, resumePaths, sc)
		if err != nil {
			return out, err
		}
		out.Text = text
		out.FairActions = fair
		return out, nil
	}
	text, err := g.renderDisjunction(a.Method, resumePaths, sc, nil)
	if err != nil {
		return out, err
	}
	out.Text = text
	return out, nil
}

// renderBranchFairDisjunction emits one helper action per switch branch and
// keeps the public action as their disjunction. The helpers are what Spec
// attaches WF_vars to, so a non-stuttering non-progress branch can no longer
// satisfy fairness on behalf of a progress branch that never runs.
func (g *tlaGen) renderBranchFairDisjunction(name string, paths []*tlaPath, sc *tlaScope) (string, []string, error) {
	var b strings.Builder
	names := make([]string, 0, len(paths))
	branches := make([]string, 0, len(paths))
	for i, p := range paths {
		helper := name + "_Branch" + strconv.Itoa(i)
		text, err := g.renderPath(p, sc, nil)
		if err != nil {
			return "", nil, err
		}
		b.WriteString(helper + " ==\n  \\/ " + text + "\n  \\/ FALSE\n\n")
		names = append(names, helper)
		branches = append(branches, helper)
	}
	b.WriteString(name + " ==\n")
	for _, helper := range branches {
		b.WriteString("  \\/ " + helper + "\n")
	}
	return b.String(), names, nil
}

func (g *tlaGen) finishSingleFlightAction(a *ActionIR, sc *tlaScope, out tlaAction, resumePaths []*tlaPath, preGuards, livenessGuards []string) (tlaAction, error) {
	pcVar := out.SFName + "_pc"
	wakeVar := out.SFName + "_wake"
	argVar := out.SFName + "_arg"

	var b strings.Builder
	b.WriteString("Stage0_" + a.Method + " ==\n")
	for _, line := range g.singleFlightStage0(a, &out, preGuards, pcVar, wakeVar, argVar) {
		b.WriteString("  /\\ " + line + "\n")
	}

	b.WriteString("\n" + a.Method + "_Resume ==\n")
	for _, p := range resumePaths {
		tr := &sfTransition{
			action: &out,
			guards: []string{pcVar + ` = "WAIT_1"`},
			pcNext: `"IDLE"`,
		}
		text, err := g.renderPath(p, sc, tr)
		if err != nil {
			return out, fmt.Errorf("action %s: %w", a.Method, err)
		}
		b.WriteString("  \\/ " + text + "\n")
	}
	out.PCStates = []string{`"IDLE"`, `"WAIT_1"`}
	out.Text = b.String()
	out.Liveness = g.renderLiveness(a, out.SFName, livenessGuards, out.Args)
	return out, nil
}

func (g *tlaGen) singleFlightStage0(a *ActionIR, out *tlaAction, preGuards []string, pcVar, wakeVar, argVar string) []string {
	// pinLines primes every pinned argument slot. A SetPeek slot ranges
	// existentially over the set members, so its binder has to be a fresh
	// variable: priming an already bound identifier is illegal TLA+.
	pinLines := buildPinLines(out.Args, argVar)
	if len(pinLines) == 0 {
		pinLines = append(pinLines, argVar+"' = "+tlaInitialSFArg)
	}

	// Stage 0 pins the turn argument and parks the action at the single
	// post-cut state. Modelling exactly one await point keeps the reachable
	// graph small while still exposing every interleaving between the pin and
	// the post-cut fragment.
	nextReminders := "reminders"
	reminderLine := "UNCHANGED reminders"
	if a.RetryReminder != "" {
		// The retry reminder is consumed when it fires, otherwise a stale
		// reminder would keep the stage enabled forever.
		nextReminders = "{r \\in reminders : r.name # " + strconv.Quote(a.RetryReminder) + "}"
		reminderLine = "reminders' = " + nextReminders
	}

	stage0 := []string{
		pcVar + ` = "IDLE"`,
		g.wakePrecondition(a, wakeVar),
	}
	stage0 = append(stage0, preGuards...)
	stage0 = append(stage0, pinLines...)
	stage0 = append(stage0,
		wakeVar+"' = FALSE",
		pcVar+`' = "WAIT_1"`,
		"state' = CanonicalizeState(state, probes, "+nextReminders+")",
		"UNCHANGED outbox",
		"UNCHANGED network",
		reminderLine,
		"UNCHANGED probes",
	)
	stage0 = append(stage0, g.otherSFUnchanged(out.SFName)...)
	return stage0
}

func buildPinLines(args []tlaPin, argVar string) []string {
	pinLines := make([]string, 0, len(args))
	for i := range args {
		pin := args[i]
		if pin.Peek != "" {
			pinLines = append(pinLines, "\\E "+pin.PeekVar+" \\in state."+pin.Peek+" : (Cardinality(state."+pin.Peek+") > 0 /\\ "+pin.Var+"' = "+pin.PeekVar+")")
			continue
		}
		pinLines = append(pinLines, pin.Var+"' = "+primePriorPins(pin.Pin, args, i))
	}
	return pinLines
}

func (g *tlaGen) otherSFUnchanged(self string) []string {
	var out []string
	for _, other := range g.actions {
		if !other.SF || other.SFName == self {
			continue
		}
		out = append(out, "UNCHANGED "+other.SFName+"_pc", "UNCHANGED "+other.SFName+"_wake")
		for _, v := range g.sfArgVars(other.Method, other.SFName) {
			out = append(out, "UNCHANGED "+v)
		}
	}
	return out
}

// orDefault returns v when it is set, else the fallback.
func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// wakePrecondition renders the explicit wake precondition of Stage 0. Without
// it the single-flight stage could start spontaneously and a spec that forgot
// s.WakeSelf would still verify.
func (g *tlaGen) wakePrecondition(a *ActionIR, wakeVar string) string {
	if a.RetryReminder == "" {
		return wakeVar + " = TRUE"
	}
	return "(" + wakeVar + ` = TRUE \/ (\E r \in reminders : r.name = ` + strconv.Quote(a.RetryReminder) + "))"
}

// renderLiveness states that a continuously enabled action eventually runs. The
// antecedent is the action's own business precondition; it must never mention
// the wake bit, otherwise a spec that forgot s.WakeSelf would still verify and
// the negative-control test would go vacuous.
func (g *tlaGen) renderLiveness(a *ActionIR, sfName string, preGuards []string, pins []tlaPin) string {
	guards := append([]string(nil), preGuards...)
	for i := range pins {
		if pins[i].Peek == "" {
			continue
		}
		nonEmpty := "Cardinality(state." + pins[i].Peek + ") > 0"
		if !containsString(guards, nonEmpty) {
			guards = append(guards, nonEmpty)
		}
	}
	trigger := strings.Join(guards, " /\\ ")
	if trigger == "" {
		for _, name := range g.ctrlOrder {
			if c := g.ctrl[name]; c.Kind == "Seq" {
				trigger = "Len(state." + c.Snake + ") > 0"
				break
			}
		}
	}
	if trigger == "" {
		trigger = "TRUE"
	}
	// The action must either start, or lose its own business precondition
	// because another RPC settled the outstanding work first (for example a
	// queued merge ticket cancelled before the dispatch loop reached it).
	// Without the second disjunct such a trace would be a false violation.
	return "Live_" + strings.TrimPrefix(a.Method, "On") + "Progress ==\n" +
		"  [](((" + trigger + ") /\\ " + sfName + `_pc = "IDLE") => <>(` + sfName + `_pc # "IDLE" \/ ~(` + trigger + ")))"
}

// sfTransition carries the single-flight continuation of one resume disjunct.
type sfTransition struct {
	action *tlaAction
	guards []string
	pcNext string
}

func (g *tlaGen) renderDisjunction(name string, paths []*tlaPath, sc *tlaScope, tr *sfTransition) (string, error) {
	var b strings.Builder
	b.WriteString(name + " ==\n")
	for _, p := range paths {
		text, err := g.renderPath(p, sc, tr)
		if err != nil {
			return "", err
		}
		b.WriteString("  \\/ " + text + "\n")
	}
	return b.String(), nil
}

// renderPath renders one disjunct of an action's next-state relation.
func (g *tlaGen) renderPath(p *tlaPath, sc *tlaScope, tr *sfTransition) (string, error) {
	nextProbes := renderProbeSet(p.probesAdd, p.probePackets)
	nextReminders := channelSet("reminders", p.remAdd, p.remDel)

	raw := g.pendingState(p)

	body := append([]string(nil), p.guards...)
	if tr != nil {
		body = append(body, tr.guards...)
	}
	body = append(body,
		"state' = CanonicalizeState("+raw+", "+nextProbes+", "+nextReminders+")",
		"probes' = "+nextProbes,
		"reminders' = "+nextReminders,
	)
	body = append(body, outboxClauses(p)...)
	body = append(body, "UNCHANGED network")

	body = append(body, g.selfSFClauses(p, tr)...)
	body = append(body, g.otherSFClauses(p, tr)...)
	lines := make([]string, 0, len(body))
	for _, line := range body {
		lines = append(lines, "/\\ "+line)
	}
	text := strings.Join(lines, "\n     ")
	binders := renderBindersForText(sc, text)
	if len(binders) == 0 {
		return text, nil
	}
	return strings.Join(binders, " :\n     ") + " :\n     " + text, nil
}

func (g *tlaGen) pendingState(p *tlaPath) string {
	if len(p.pending) == 0 {
		return "state"
	}
	names := tlaSortedKeys(p.pending)
	excepts := make([]string, 0, len(names))
	for _, name := range names {
		excepts = append(excepts, "!."+g.ctrl[name].Snake+" = "+p.pending[name])
	}
	return "[state EXCEPT " + strings.Join(excepts, ", ") + "]"
}

func outboxClauses(p *tlaPath) []string {
	if len(p.outParts) == 0 {
		return []string{"UNCHANGED outbox"}
	}
	parts := "outbox \\o " + strings.Join(p.outParts, " \\o ")
	return []string{"Len(" + parts + ") <= MaxOutbox", "outbox' = " + parts}
}

func (g *tlaGen) selfSFClauses(p *tlaPath, tr *sfTransition) []string {
	if tr == nil {
		return nil
	}
	sf := tr.action
	out := []string{sf.SFName + "_pc' = " + tr.pcNext}
	if containsString(p.wakes, sf.SFName+"_wake") {
		out = append(out, sf.SFName+"_wake' = TRUE")
	} else {
		out = append(out, "UNCHANGED "+sf.SFName+"_wake")
	}
	for _, v := range g.sfArgVars(sf.Method, sf.SFName) {
		if tr.pcNext == `"IDLE"` {
			// Returning to IDLE must clear the pinned argument slots. Leaving
			// stale PinID values in an idle SingleFlight multiplies the
			// reachable state space by the cartesian product of every idle
			// argument domain, which is what blew Merge.tla past its budget.
			out = append(out, v+"' = "+tlaInitialSFArg)
		} else {
			out = append(out, "UNCHANGED "+v)
		}
	}
	return out
}

func (g *tlaGen) otherSFClauses(p *tlaPath, tr *sfTransition) []string {
	var out []string
	for _, other := range g.actions {
		if !other.SF {
			continue
		}
		if tr != nil && other.SFName == tr.action.SFName {
			continue
		}
		woke := containsString(p.wakes, other.SFName+"_wake")
		out = append(out, "UNCHANGED "+other.SFName+"_pc")
		if woke {
			out = append(out, other.SFName+"_wake' = TRUE")
		} else {
			out = append(out, "UNCHANGED "+other.SFName+"_wake")
		}
		for _, v := range g.sfArgVars(other.Method, other.SFName) {
			out = append(out, "UNCHANGED "+v)
		}
	}
	return out
}

func renderBindersForText(sc *tlaScope, body string) []string {
	var binders []string
	if sc.binders.reminderName != "" {
		binders = append(binders,
			"\\E "+sc.binders.reminderVar+" \\in {r \\in reminders : r.name = "+strconv.Quote(sc.binders.reminderName)+"}")
	}
	for _, name := range sc.binders.order {
		if sc.binders.proj[name] && !containsTLAIdent(body, name) {
			continue
		}
		binders = append(binders, "\\E "+name+" \\in "+sc.binders.dom[name])
	}
	return binders
}

func containsTLAIdent(text, ident string) bool {
	for from := 0; ; {
		idx := strings.Index(text[from:], ident)
		if idx < 0 {
			return false
		}
		start := from + idx
		end := start + len(ident)
		beforeOK := start == 0 || !isTLAIdentChar(text[start-1])
		afterOK := end == len(text) || !isTLAIdentChar(text[end])
		if beforeOK && afterOK {
			return true
		}
		from = start + 1
	}
}

func isTLAIdentChar(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// channelSet renders the next value of the outbox/network/reminders/probes
// channel: add the new members, then drop the consumed ones.
func channelSet(base string, adds, dels []string) string {
	expr := base
	if len(adds) > 0 {
		expr = "(" + base + " \\cup {" + strings.Join(dedupeStrings(adds), ", ") + "})"
	}
	if len(dels) == 0 {
		return expr
	}
	var preds []string
	for _, d := range dedupeStrings(dels) {
		preds = append(preds, "x.name # "+strconv.Quote(d))
	}
	return "{x \\in " + expr + " : " + strings.Join(preds, " /\\ ") + "}"
}

// renderProbeSet renders the next value of the probe channel: the in-flight
// packets plus any newly dispatched ones, minus the whole records this action
// consumed.
func renderProbeSet(adds, consumed []string) string {
	expr := "probes"
	if len(adds) > 0 {
		expr = "(probes \\cup {" + strings.Join(dedupeStrings(adds), ", ") + "})"
	}
	if len(consumed) == 0 {
		return expr
	}
	return "(" + expr + " \\ {" + strings.Join(dedupeStrings(consumed), ", ") + "})"
}

func containsString(hay []string, needle string) bool {
	for _, v := range hay {
		if v == needle {
			return true
		}
	}
	return false
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func callName(e *ExprIR) string {
	if e == nil {
		return ""
	}
	switch e.Kind {
	case ExprSelector, ExprIdent:
		return e.Name
	}
	return ""
}

// pinnedArgDomain resolves the domain of the value pinned by actorspec.PinID.
func (g *tlaGen) pinnedArgDomain(e *ExprIR) (string, error) {
	if e == nil {
		return "", fmt.Errorf("actorspec.PinID must pin a ctrl value")
	}
	switch e.Kind {
	case ExprIndex:
		return g.pinnedIndexDomain(e)
	case ExprCall:
		return g.pinnedCallDomain(e)
	case ExprSelector:
		return g.pinnedSelectorDomain(e)
	}
	return "", fmt.Errorf("actorspec.PinID must pin a ctrl sequence head, map value, set member or finite scalar")
}

func (g *tlaGen) pinnedIndexDomain(e *ExprIR) (string, error) {
	field, ok := ctrlFieldOf(*e.X)
	if !ok {
		return "", fmt.Errorf("actorspec.PinID must pin a ctrl sequence head, map value, set member or finite scalar")
	}
	if c := g.ctrl[field]; c != nil && c.Kind == "Seq" {
		return c.ElemSet, nil
	}
	return "", fmt.Errorf("actorspec.PinID must pin a ctrl sequence head, map value, set member or finite scalar")
}

func (g *tlaGen) pinnedCallDomain(e *ExprIR) (string, error) {
	switch callName(e.X) {
	case "SeqHead":
		if dom, ok := g.pinnedCollectionDomain(e.Args, 1, "Seq"); ok {
			return dom, nil
		}
	case "MapGet":
		if dom, ok := g.pinnedCollectionDomain(e.Args, 2, "Map"); ok {
			return dom, nil
		}
	case "SetPeek":
		if dom, ok := g.pinnedCollectionDomain(e.Args, 1, "Set"); ok {
			return dom, nil
		}
	}
	return "", fmt.Errorf("actorspec.PinID must pin a ctrl sequence head, map value, set member or finite scalar")
}

func (g *tlaGen) pinnedCollectionDomain(args []ExprIR, wantLen int, kind string) (string, bool) {
	if len(args) != wantLen {
		return "", false
	}
	field, ok := ctrlFieldOf(args[0])
	if !ok {
		return "", false
	}
	c := g.ctrl[field]
	if c == nil || c.Kind != kind {
		return "", false
	}
	switch kind {
	case "Seq", "Set":
		return c.ElemSet, true
	case "Map":
		return c.ValSet, true
	}
	return "", false
}

func (g *tlaGen) pinnedSelectorDomain(e *ExprIR) (string, error) {
	if field, ok := ctrlFieldOf(*e); ok {
		if c := g.ctrl[field]; c != nil && c.Kind == "Scalar" && len(c.Values) > 0 {
			return g.literalSet(c.Values), nil
		}
	}
	return "", fmt.Errorf("actorspec.PinID must pin a ctrl sequence head, map value, set member or finite scalar")
}

// buildPin resolves one actorspec.PinID slot. A SetPeek pin is existential: the
// pinned value is an arbitrary member of the set, so it is bound by a fresh
// variable instead of being primed directly.
func (g *tlaGen) buildPin(arg *ExprIR, argVars []string, idx int, sc *tlaScope) (tlaPin, error) {
	if idx >= len(argVars) {
		return tlaPin{}, fmt.Errorf("more actorspec.PinID bindings than argument slots")
	}
	pin := tlaPin{Var: argVars[idx]}
	if arg != nil && arg.Kind == ExprCall && callName(arg.X) == "SetPeek" && len(arg.Args) == 1 {
		field, ok := ctrlFieldOf(arg.Args[0])
		if !ok {
			return pin, fmt.Errorf("actorspec.SetPeek must read a ctrl set field")
		}
		c := g.ctrl[field]
		if c == nil || c.Kind != "Set" {
			return pin, fmt.Errorf("actorspec.SetPeek must read a kind=Set ctrl field")
		}
		pin.Peek = c.Snake
		pin.PeekVar = "peek" + strconv.Itoa(idx+1)
		pin.Domain = c.ElemSet
		return pin, nil
	}
	inner, err := g.translate(arg, sc, newTLAPath())
	if err != nil {
		return pin, err
	}
	dom, err := g.pinnedArgDomain(arg)
	if err != nil {
		return pin, err
	}
	pin.Pin = inner
	pin.Domain = dom
	return pin, nil
}

// primePriorPins rewrites the expression of argument slot upTo so every
// reference to an earlier slot reads the value that slot pins in the very same
// Stage0 conjunct. A second actorspec.PinID derived from the first one (for
// example a claim key read out of the map the first slot addresses) otherwise
// reads the stale pre-state variable, which makes TLC apply a control map to the
// previous turn's "none" marker and abort the model.
func primePriorPins(expr string, pins []tlaPin, upTo int) string {
	for i := 0; i < upTo && i < len(pins); i++ {
		if pins[i].Peek != "" {
			continue
		}
		expr = primeIdentifier(expr, pins[i].Var)
	}
	return expr
}

// primeIdentifier suffixes every standalone occurrence of name with a prime.
func primeIdentifier(expr, name string) string {
	if expr == "" || name == "" {
		return expr
	}
	var b strings.Builder
	for i := 0; i < len(expr); {
		idx := strings.Index(expr[i:], name)
		if idx < 0 {
			b.WriteString(expr[i:])
			break
		}
		start := i + idx
		end := start + len(name)
		b.WriteString(expr[i:start])
		if (start > 0 && isIdentByte(expr[start-1])) || (end < len(expr) && isIdentByte(expr[end])) {
			b.WriteString(name)
		} else {
			b.WriteString(name + "'")
		}
		i = end
	}
	return b.String()
}

// isIdentByte reports whether c can continue a TLA+ identifier.
func isIdentByte(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func tlaSortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------------------
// module and config assembly
// ---------------------------------------------------------------------------

func (g *tlaGen) renderModule() (string, string, error) {
	if err := g.prepareActions(); err != nil {
		return "", "", err
	}

	var b strings.Builder
	b.WriteString("---- MODULE " + g.module + " ----\n")
	b.WriteString("EXTENDS Naturals, Sequences, FiniteSets\n\n")
	g.writeSetsAndBounds(&b)
	if err := g.writeRecordSets(&b); err != nil {
		return "", "", err
	}
	g.writeStateAndActions(&b)
	if err := g.writePredicates(&b); err != nil {
		return "", "", err
	}
	b.WriteString("====\n")
	return b.String(), g.renderConfig(), nil
}

func (g *tlaGen) prepareActions() error {
	// Stub every action first so a s.WakeSelf can target an action rendered later.
	for i := range g.ir.Actions {
		a := &g.ir.Actions[i]
		stub := tlaAction{Method: a.Method, SF: a.SingleFlight}
		if a.SingleFlight {
			stub.SFName = "sf_" + tlaSnake(strings.TrimPrefix(a.Method, "On"))
		}
		g.actions = append(g.actions, stub)
	}
	rendered := make([]tlaAction, len(g.actions))
	for i := range g.ir.Actions {
		a, err := g.renderAction(&g.ir.Actions[i])
		if err != nil {
			return err
		}
		rendered[i] = a
	}
	g.actions = rendered
	return nil
}

func (g *tlaGen) writeSetsAndBounds(b *strings.Builder) {
	for _, name := range tlaSortedKeys(g.sets) {
		b.WriteString(name + " == " + g.literalSet(g.sets[name]) + "\n")
	}
	if len(g.sets) > 0 {
		b.WriteString("\n")
	}

	maxOutbox := tlaMaxOutboxDepth
	// A spec may tighten the outbox depth with `//tla:bound MaxOutbox = N`. The
	// default stays 3 so specs that never declare it keep the historical shape.
	if v, ok := g.bounds["MaxOutbox"]; ok {
		maxOutbox = v
	}
	b.WriteString("MaxOutbox == " + strconv.Itoa(maxOutbox) + "\n")
	if g.probeNonce != nil {
		b.WriteString("MaxInFlightProbes == " + strconv.Itoa(tlaMaxInFlightProbes) + "\n")
	}
	for _, name := range tlaSortedKeys(g.bounds) {
		if name == "MaxOutbox" {
			continue
		}
		b.WriteString(name + " == " + strconv.Itoa(g.bounds[name]) + "\n")
	}
	b.WriteString("\n")

	if clamps := tlaSortedKeys(g.usedClamp); len(clamps) > 0 {
		for _, name := range clamps {
			b.WriteString("Clamp" + name + "(v) == IF v <= " + name + " THEN v ELSE " + name + "\n")
		}
		b.WriteString("\n")
	}
}

func (g *tlaGen) writeRecordSets(b *strings.Builder) error {
	for _, name := range tlaSortedKeys(g.usedRecords) {
		fields, err := g.recordDomainBody(name)
		if err != nil {
			return err
		}
		b.WriteString(name + "Set == [" + fields + "]\n")
	}
	if len(g.usedRecords) > 0 {
		b.WriteString("\n")
	}
	return nil
}

func (g *tlaGen) writeStateAndActions(b *strings.Builder) {
	b.WriteString("MessageSet == " + g.messageSet() + "\n\n")
	b.WriteString("ReminderSet == [name : " + g.reminderNameSet() + ", epoch : 0.." + g.epochBound() + "]\n\n")
	if g.probeNonce != nil {
		b.WriteString("ProbeSet == [worker : " + g.probeKeySet + ", nonce : 0.." + g.probeNonce.BoundName + "]\n\n")
	}

	for _, h := range g.helpers {
		b.WriteString(h + "\n")
	}

	vars := g.stateVars()
	b.WriteString("VARIABLES " + strings.Join(vars, ", ") + "\n\n")
	b.WriteString("vars == <<" + strings.Join(vars, ", ") + ">>\n\n")
	b.WriteString("StateSet == [" + g.stateFields() + "]\n\n")
	b.WriteString(g.renderTypeOK() + "\n\n")
	b.WriteString(g.renderInit() + "\n\n")
	b.WriteString(g.renderCanonicalizeState() + "\n\n")

	for _, a := range g.actions {
		b.WriteString(a.Text + "\n")
	}
	b.WriteString(g.renderChannels() + "\n")
	b.WriteString(g.renderNext() + "\n\n")
	b.WriteString(g.renderSpec() + "\n\n")
}

func (g *tlaGen) writePredicates(b *strings.Builder) error {
	for _, inv := range g.ir.Invariants {
		text, err := g.renderPredicate(inv)
		if err != nil {
			return err
		}
		b.WriteString(text + "\n\n")
	}
	for _, live := range g.ir.Liveness {
		text, err := g.renderPredicate(live)
		if err != nil {
			return err
		}
		b.WriteString(text + "\n\n")
	}
	for _, a := range g.actions {
		if a.Liveness != "" {
			b.WriteString(a.Liveness + "\n\n")
		}
	}
	return nil
}

func (g *tlaGen) renderConfig() string {
	var b strings.Builder
	b.WriteString("SPECIFICATION Spec\n")
	b.WriteString("INVARIANTS\n")
	b.WriteString("  TypeOK\n")
	for _, inv := range g.ir.Invariants {
		b.WriteString("  " + inv.Name + "\n")
	}
	var props []string
	for _, a := range g.actions {
		if a.Liveness != "" {
			props = append(props, "Live_"+strings.TrimPrefix(a.Method, "On")+"Progress")
		}
	}
	for _, live := range g.ir.Liveness {
		props = append(props, live.Name)
	}
	if len(props) > 0 {
		b.WriteString("PROPERTIES\n")
		for _, p := range props {
			b.WriteString("  " + p + "\n")
		}
	}
	return b.String()
}

func (g *tlaGen) messageSet() string {
	if len(g.msgSubjects) == 0 {
		return "{}"
	}
	subject := g.msgSubjects[0]
	if len(g.msgSubjects) > 1 {
		subject = "(" + strings.Join(g.msgSubjects, " \\cup ") + ")"
	}
	names := []string{"kind", "actor", "subject", "event"}
	doms := []string{
		g.literalSet(tlaSortedKeys(g.msgLiterals[0])),
		g.literalSet(tlaSortedKeys(g.msgLiterals[1])),
		subject,
		g.literalSet(tlaSortedKeys(g.msgLiterals[3])),
	}
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = n + " : " + doms[i]
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func (g *tlaGen) reminderNameSet() string {
	if len(g.reminderNames) == 0 {
		return "{}"
	}
	return g.literalSet(g.reminderNames)
}

func (g *tlaGen) epochBound() string {
	if _, ok := g.bounds["MaxEpoch"]; ok {
		return "MaxEpoch"
	}
	for _, name := range tlaSortedKeys(g.bounds) {
		if strings.HasSuffix(name, "Epoch") {
			return name
		}
	}
	return "0"
}

func (g *tlaGen) stateVars() []string {
	out := []string{"state", "outbox", "network", "reminders", "probes"}
	for _, a := range g.actions {
		if a.SF {
			out = append(out, a.SFName+"_pc", a.SFName+"_wake")
			out = append(out, g.sfArgVars(a.Method, a.SFName)...)
		}
	}
	return out
}

func (g *tlaGen) stateFields() string {
	parts := make([]string, 0, len(g.ctrlOrder))
	for _, name := range g.ctrlOrder {
		c := g.ctrl[name]
		dom := c.ValSet
		switch c.Kind {
		case "Seq":
			dom = "Seq(" + c.ElemSet + ")"
		case "Set":
			dom = "SUBSET " + c.ElemSet
		case "Map":
			dom = "[" + c.KeySet + " -> " + c.ValSet + "]"
		}
		parts = append(parts, c.Snake+" : "+dom)
	}
	return strings.Join(parts, ", ")
}

func (g *tlaGen) sfActions() []tlaAction {
	var out []tlaAction
	for _, a := range g.actions {
		if a.SF {
			out = append(out, a)
		}
	}
	return out
}

func (g *tlaGen) renderTypeOK() string {
	lines := []string{
		"TypeOK ==",
		"  /\\ state \\in StateSet",
		"  /\\ outbox \\in Seq(MessageSet)",
		"  /\\ network \\subseteq MessageSet",
		"  /\\ reminders \\subseteq ReminderSet",
	}
	if g.probeNonce != nil {
		lines = append(lines, "  /\\ probes \\subseteq ProbeSet")
	} else {
		lines = append(lines, "  /\\ probes = {}")
	}
	for _, a := range g.sfActions() {
		lines = append(lines, "  /\\ "+a.SFName+"_pc \\in "+pcDomain(a.PCStates))
		lines = append(lines, "  /\\ "+a.SFName+"_wake \\in BOOLEAN")
		lines = append(lines, g.typeOKArgLines(a)...)
	}
	return strings.Join(lines, "\n")
}

// typeOKArgLines types every pinned argument slot of one action.
func (g *tlaGen) typeOKArgLines(a tlaAction) []string {
	vars := g.sfArgVars(a.Method, a.SFName)
	out := make([]string, len(vars))
	for i, v := range vars {
		dom := a.ArgDomain
		if i < len(a.Args) {
			dom = a.Args[i].Domain + ` \cup {"none"}`
		}
		out[i] = "  /\\ " + v + " \\in " + orDefault(dom, `{"none"}`)
	}
	return out
}

func pcDomain(states []string) string {
	if len(states) == 0 {
		return `{"IDLE"}`
	}
	return "{" + strings.Join(dedupeStrings(states), ", ") + "}"
}

func (g *tlaGen) renderInit() string {
	fields := make([]string, 0, len(g.ctrlOrder))
	for _, name := range g.ctrlOrder {
		c := g.ctrl[name]
		switch c.Kind {
		case "Seq":
			fields = append(fields, c.Snake+" |-> <<>>")
		case "Set":
			fields = append(fields, c.Snake+" |-> {}")
		case "Map":
			// StateSet types a map as the function set [Keys -> Vals]; the
			// initial value is the constructor of the constant zero function.
			fields = append(fields, c.Snake+" |-> "+g.emptyMapValue(c))
		default:
			fields = append(fields, c.Snake+" |-> "+g.zeroValue(c))
		}
	}
	lines := []string{
		"Init ==",
		"  /\\ state = [" + strings.Join(fields, ", ") + "]",
		"  /\\ outbox = <<>>",
		"  /\\ network = {}",
		"  /\\ reminders = {}",
		"  /\\ probes = {}",
	}
	for _, a := range g.sfActions() {
		lines = append(lines,
			"  /\\ "+a.SFName+`_pc = "IDLE"`,
			"  /\\ "+a.SFName+"_wake = FALSE",
		)
		for _, v := range g.sfArgVars(a.Method, a.SFName) {
			lines = append(lines, "  /\\ "+v+" = "+tlaInitialSFArg)
		}
	}
	return strings.Join(lines, "\n")
}

// emptyMapValue renders the total zero function that represents an empty map
// in TLA+, where maps are functions over the declared KeySet.
func (g *tlaGen) emptyMapValue(c *tlaCtrl) string {
	return "[k \\in " + c.KeySet + " |-> " + g.zeroValue(c) + "]"
}

func (g *tlaGen) zeroValue(c *tlaCtrl) string {
	if c.Kind == "Set" {
		return "{}"
	}
	if c.Kind == "Map" || c.StructName != "" {
		if c.StructName != "" {
			fields := g.recordFieldsOf(c.StructName)
			parts := make([]string, len(fields))
			for i, f := range fields {
				parts[i] = tlaSnake(f.Name) + " |-> " + g.zeroGoValue(f.GoType, f.Name)
			}
			return "[" + strings.Join(parts, ", ") + "]"
		}
		if len(c.Values) > 0 {
			return strconv.Quote(c.Values[0])
		}
		if c.ValSet == "BOOLEAN" {
			return "FALSE"
		}
		return "0"
	}
	switch {
	case len(c.Values) > 0:
		return strconv.Quote(c.Values[0])
	case c.Numeric:
		return "0"
	case c.ValSet == "BOOLEAN":
		return "FALSE"
	}
	return "0"
}

func (g *tlaGen) zeroGoValue(goType, field string) string {
	if isNumericGoType(goType) {
		return "0"
	}
	if goType == "bool" {
		return "FALSE"
	}
	if g.structs[goType] != nil {
		fields := g.recordFieldsOf(goType)
		parts := make([]string, len(fields))
		for i, f := range fields {
			parts[i] = tlaSnake(f.Name) + " |-> " + g.zeroGoValue(f.GoType, f.Name)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	if set, ok := g.resolveModelSet(field); ok {
		if values := g.sets[set]; len(values) > 0 {
			return strconv.Quote(values[0])
		}
	}
	return `"none"`
}

// renderCanonicalizeState emits the joint environment-quiescence reduction that
// keeps a monotone generation counter canonical while no channel message can
// still reference the old value (zero false ABA).
func (g *tlaGen) renderCanonicalizeState() string {
	clauses := map[string][]string{}
	if g.probeNonce != nil && g.probeStatus != nil {
		if quiet := g.quietStatusValues(); len(quiet) > 0 {
			clauses[g.probeNonce.Snake] = []string{
				"[w \\in " + g.probeKeySet + " |->",
				"   IF raw." + g.probeStatus.Snake + "[w] \\in " + g.literalSet(quiet) +
					" /\\ ~(\\E p \\in nextProbes : p.worker = w)",
				"   THEN 0 ELSE raw." + g.probeNonce.Snake + "[w]]",
			}
		}
	}
	for _, name := range g.ctrlOrder {
		c := g.ctrl[name]
		if c.Kind != "Scalar" || !c.Numeric || !strings.HasSuffix(c.GoName, "Epoch") {
			continue
		}
		remName, phase, quiet := g.reminderAnchoredGeneration(c.GoName)
		if remName == "" || phase == nil {
			continue
		}
		clauses[c.Snake] = []string{
			"IF raw." + phase.Snake + " = " + strconv.Quote(quiet) +
				" /\\ ~(\\E r \\in nextReminders : r.name = " + strconv.Quote(remName) + ")",
			"THEN 0 ELSE raw." + c.Snake,
		}
	}
	lines := []string{"CanonicalizeState(raw, nextProbes, nextReminders) =="}
	if len(clauses) == 0 {
		lines = append(lines, "  raw")
		return strings.Join(lines, "\n")
	}
	var excepts []string
	for _, name := range tlaSortedKeys(clauses) {
		excepts = append(excepts, "    !."+name+" = "+strings.Join(clauses[name], "\n      "))
	}
	lines = append(lines, "  [raw EXCEPT")
	lines = append(lines, strings.Join(excepts, ",\n"))
	lines = append(lines, "  ]")
	return strings.Join(lines, "\n")
}

func (g *tlaGen) renderChannels() string {
	var b strings.Builder
	b.WriteString("PublishHeadOutbox ==\n")
	b.WriteString("  /\\ Len(outbox) > 0\n")
	b.WriteString("  /\\ Head(outbox) \\notin network\n")
	b.WriteString("  /\\ network' = network \\cup {Head(outbox)}\n")
	b.WriteString("  /\\ UNCHANGED outbox\n")
	for _, v := range g.channelUnchanged("network", "outbox") {
		b.WriteString("  /\\ UNCHANGED " + v + "\n")
	}
	b.WriteString("\nSettleNetworkMsg(m) ==\n")
	b.WriteString("  /\\ m \\in network\n")
	b.WriteString("  /\\ network' = network \\ {m}\n")
	b.WriteString("  /\\ \\/ (Len(outbox) > 0 /\\ Head(outbox) = m) /\\ outbox' = Tail(outbox)\n")
	b.WriteString("     \\/ (Len(outbox) = 0 \\/ Head(outbox) # m) /\\ outbox' = outbox\n")
	for _, v := range g.channelUnchanged("network", "outbox") {
		b.WriteString("  /\\ UNCHANGED " + v + "\n")
	}
	b.WriteString("\nRetryHeadOutbox ==\n")
	b.WriteString("  /\\ Len(outbox) > 0\n")
	b.WriteString("  /\\ Head(outbox) \\in network\n")
	b.WriteString("  /\\ network' = {Head(outbox)}\n")
	b.WriteString("  /\\ UNCHANGED outbox\n")
	for _, v := range g.channelUnchanged("network", "outbox") {
		b.WriteString("  /\\ UNCHANGED " + v + "\n")
	}
	return b.String()
}

func (g *tlaGen) channelUnchanged(except ...string) []string {
	skip := map[string]bool{}
	for _, e := range except {
		skip[e] = true
	}
	var out []string
	for _, v := range g.stateVars() {
		if !skip[v] {
			out = append(out, v)
		}
	}
	return out
}

func (g *tlaGen) renderNext() string {
	var b strings.Builder
	b.WriteString("Next ==\n")
	for _, a := range g.actions {
		if a.SF {
			b.WriteString("  \\/ Stage0_" + a.Method + "\n")
			b.WriteString("  \\/ " + a.Method + "_Resume\n")
			continue
		}
		b.WriteString("  \\/ " + a.Method + "\n")
	}
	b.WriteString("  \\/ PublishHeadOutbox\n")
	b.WriteString("  \\/ \\E m \\in network : SettleNetworkMsg(m)\n")
	b.WriteString("  \\/ RetryHeadOutbox\n")
	return b.String()
}

func (g *tlaGen) renderSpec() string {
	line := "Spec == Init /\\ [][Next]_vars"
	for _, a := range g.sfActions() {
		line += " /\\ WF_vars(Stage0_" + a.Method + ")"
		line += " /\\ WF_vars(" + a.Method + "_Resume)"
	}
	if len(g.ir.Liveness) == 0 {
		// Without a temporal property there is nothing to prove about stuttering
		// runs, so the safety-only spec stays exactly as slices 125/126 froze it.
		return line
	}
	// A liveness claim needs per-action weak fairness: `WF_vars(Next)` alone is
	// satisfied by any run that keeps taking some other action, so a stalled
	// state would silently refute every `~>` property the spec asserts.
	//
	// Only controlled actions get it. SingleFlight stages are covered by the
	// Stage0_/Resume pair above, and an external inbound RPC must stay
	// unconstrained: attaching WF_vars to e.g. ReleaseSlot would assume the
	// outside world always releases a slot and make the drain liveness property
	// vacuously true, while the per-state ENABLED evaluation of a
	// parameterised RPC costs roughly an order of magnitude in TLC runtime.
	// A durable reminder-driven action (a.Reminder != "") is the one
	// non-SingleFlight family whose scheduling the actor itself controls, so it
	// is the only one that legitimately earns fairness.
	for i := range g.actions {
		a := &g.actions[i]
		if a.SF || a.Reminder == "" {
			continue
		}
		line += " /\\ WF_vars(" + a.Method + ")"
		for _, fair := range a.FairActions {
			line += " /\\ WF_vars(" + fair + ")"
		}
	}
	return line
}

func (g *tlaGen) renderPredicate(p PredicateIR) (string, error) {
	if p.Expr == nil {
		return "", fmt.Errorf("specgen: %s: predicate %s has no expression", g.module, p.Name)
	}
	// Invariants are pure functions of the control snapshot; the TLA+ rendering
	// binds it as `state` and resolves the Go `ctrl.<Field>` selector against it.
	sc := &tlaScope{
		gen:       g,
		ctrlParam: "ctrl",
		stateVar:  "state",
		locals:    map[string]string{},
		localDom:  map[string]string{},
		valVars:   map[string]string{},
		binders:   &tlaBinders{dom: map[string]string{}},
	}
	expr, err := g.translate(p.Expr, sc, newTLAPath())
	if err != nil {
		return "", fmt.Errorf("specgen: %s: predicate %s: %w", g.module, p.Name, err)
	}
	return p.Name + " == " + expr, nil
}
