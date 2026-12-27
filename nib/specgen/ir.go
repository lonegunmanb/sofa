// Package specgen is the compiler frontend for sofa's model-driven Actor
// codegen (Stage 9 Track A). It loads a restricted Go spec source
// (contracts/actors/*_spec.go) through golang.org/x/tools/go/packages,
// enforces the frozen [SPEC001]-[SPEC007] rules, and lowers the Go AST into
// ActorSpecIR so the Go backend (slice 125) and the TLA+ backend (slice 126)
// never have to touch go/types themselves.
package specgen

import "strings"

// ExprKind enumerates the restricted Go expression forms a spec action may use.
type ExprKind string

const (
	ExprIdent        ExprKind = "ident"
	ExprLiteral      ExprKind = "literal"
	ExprSelector     ExprKind = "selector"
	ExprCall         ExprKind = "call"
	ExprBinary       ExprKind = "binary"
	ExprUnary        ExprKind = "unary"
	ExprParen        ExprKind = "paren"
	ExprIndex        ExprKind = "index"
	ExprSlice        ExprKind = "slice"
	ExprStar         ExprKind = "star"
	ExprCompositeLit ExprKind = "composite_lit"
	ExprKeyValue     ExprKind = "key_value"
	ExprFuncLit      ExprKind = "func_lit"
	ExprOther        ExprKind = "other"
)

// FuncParamIR is one parameter of a spec predicate function literal, used by
// key-generic invariant folds such as actorspec.MapForAll.
type FuncParamIR struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// ExprIR is a transport-free expression tree. The backends translate it into
// production Go or TLA+ without re-parsing source.
type ExprIR struct {
	Kind  ExprKind `json:"kind"`
	Op    string   `json:"op,omitempty"`
	Name  string   `json:"name,omitempty"`
	Value string   `json:"value,omitempty"`
	X     *ExprIR  `json:"x,omitempty"`
	Y     *ExprIR  `json:"y,omitempty"`
	Low   *ExprIR  `json:"low,omitempty"`
	High  *ExprIR  `json:"high,omitempty"`
	Max   *ExprIR  `json:"max,omitempty"`
	Args  []ExprIR `json:"args,omitempty"`
	// FuncParams holds the typed parameter list of an ExprFuncLit.
	FuncParams []FuncParamIR `json:"func_params,omitempty"`
	// Ellipsis records a variadic call (`args...`), which changes Go semantics
	// and must survive the round trip.
	Ellipsis bool `json:"ellipsis,omitempty"`
	Line     int  `json:"line,omitempty"`
	Col      int  `json:"col,omitempty"`
}

// GoString renders the expression back to canonical Go source text.
func (e ExprIR) GoString() string {
	switch e.Kind {
	case ExprIdent:
		return e.Name
	case ExprLiteral:
		return e.Value
	case ExprOther:
		return e.Value
	case ExprSelector:
		return e.leftString() + "." + e.Name
	case ExprCall:
		parts := make([]string, len(e.Args))
		for i := range e.Args {
			parts[i] = e.Args[i].GoString()
		}
		joined := strings.Join(parts, ", ")
		if e.Ellipsis {
			joined += "..."
		}
		return e.leftString() + "(" + joined + ")"
	case ExprBinary:
		return e.leftString() + " " + e.Op + " " + e.rightString()
	case ExprUnary:
		return e.Op + e.leftString()
	case ExprParen:
		return "(" + e.leftString() + ")"
	case ExprIndex:
		return e.leftString() + "[" + e.rightString() + "]"
	case ExprSlice:
		low, high, max := "", "", ""
		if e.Low != nil {
			low = e.Low.GoString()
		}
		if e.High != nil {
			high = e.High.GoString()
		}
		if e.Max != nil {
			max = ":" + e.Max.GoString()
		}
		return e.leftString() + "[" + low + ":" + high + max + "]"
	case ExprStar:
		return "*" + e.leftString()
	case ExprKeyValue:
		return e.leftString() + ": " + e.rightString()
	case ExprFuncLit:
		params := make([]string, 0, len(e.FuncParams))
		for _, param := range e.FuncParams {
			params = append(params, param.Name+" "+param.Type)
		}
		return "func(" + strings.Join(params, ", ") + ") bool { return " + e.leftString() + " }"
	case ExprCompositeLit:
		parts := make([]string, len(e.Args))
		for i := range e.Args {
			parts[i] = e.Args[i].GoString()
		}
		return e.leftString() + "{" + strings.Join(parts, ", ") + "}"
	}
	return e.Value
}

func (e ExprIR) leftString() string {
	if e.X == nil {
		return ""
	}
	return e.X.GoString()
}

func (e ExprIR) rightString() string {
	if e.Y == nil {
		return ""
	}
	return e.Y.GoString()
}

// ModelSetIR is one `//tla:model_set Name = {a, b}` directive.
type ModelSetIR struct {
	Name   string   `json:"name"`
	Values []string `json:"values"`
	Line   int      `json:"line"`
	Col    int      `json:"col"`
}

// ModelBoundIR is one `//tla:bound Name = Int` directive. It bounds a TLA+
// integer state domain only; executable Go guards must never reference it
// ([SPEC007]).
type ModelBoundIR struct {
	Name  string `json:"name"`
	Value int    `json:"value"`
	Line  int    `json:"line"`
	Col   int    `json:"col"`
}

// RPCBindingIR binds a spec function to the exported production Actor method
// declared by a `//sofa:rpc` directive.
type RPCBindingIR struct {
	Method        string `json:"method"`
	Req           string `json:"req"`
	Resp          string `json:"resp"`
	CoalescedResp string `json:"coalesced_resp,omitempty"`
	RetryReminder string `json:"retry_reminder,omitempty"`
	// Reminder names the durable reminder this action handles. The TLA+ backend
	// binds the request from the `reminders` channel and consumes it, so a
	// stale-epoch delivery is modelled as a real interleaving.
	Reminder string `json:"reminder,omitempty"`
	// ReadOnly marks a pure read-only RPC whose turn runs against live state
	// with zero cloning and no commit.
	ReadOnly bool `json:"read_only,omitempty"`
	Line     int  `json:"line"`
	Col      int  `json:"col"`
}

// CtrlFieldIR is one field of the *Ctrl control-state struct.
type CtrlFieldIR struct {
	Name     string            `json:"name"`
	GoType   string            `json:"go_type"`
	TLATag   string            `json:"tla_tag,omitempty"`
	TLAAttrs map[string]string `json:"tla_attrs,omitempty"`
	JSONTag  string            `json:"json_tag,omitempty"`
	Line     int               `json:"line"`
	Col      int               `json:"col"`
}

// EnumConstIR is one declared constant of a spec-local enum type.
type EnumConstIR struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Line  int    `json:"line"`
	Col   int    `json:"col"`
}

// EnumIR is one spec-local named enum. The Go backend re-declares it so
// generated actorspec.Eval switch cases can reference the very same constant
// names the spec used.
type EnumIR struct {
	Name       string        `json:"name"`
	Underlying string        `json:"underlying"`
	Consts     []EnumConstIR `json:"consts,omitempty"`
}

// StructFieldIR is one field of a spec-declared struct type. The TLA+ backend
// needs the field list of structs stored inside ctrl containers (for example a
// `map[string]Lease`) because the AST-level type name alone cannot describe the
// record shape it must generate.
type StructFieldIR struct {
	Name   string `json:"name"`
	GoType string `json:"go_type"`
	// Ref reports whether the field can transitively contain a map, slice,
	// pointer, interface or other reference-bearing value. Generated read-only
	// projections detach only Ref-bearing fields so scalar responses stay on
	// the zero-copy path.
	Ref bool `json:"ref,omitempty"`
}

// StructIR is one spec-declared struct type. Only structs whose fields are all
// base types or other spec-declared structs are useful to the TLA+ backend; the
// parser records every struct verbatim and the backend fails closed when it
// meets a shape it cannot model.
type StructIR struct {
	Name   string          `json:"name"`
	Fields []StructFieldIR `json:"fields,omitempty"`
}

// ParamIR classifies one spec action parameter.
type ParamIR struct {
	Name string `json:"name"`
	Type string `json:"type"`
	// Role is one of "ctx", "ctrl", "domain", "effects" or "request".
	Role string `json:"role"`
}

// Parameter roles.
const (
	RoleCtx     = "ctx"
	RoleCtrl    = "ctrl"
	RoleDomain  = "domain"
	RoleEffects = "effects"
	RoleRequest = "request"
)

// Generated Go backend runtimes.
const (
	RuntimeActor  = "actor"
	RuntimeMemory = "memory"
)

// MethodSignatureIR is one method of a Domain or Effects interface.
type MethodSignatureIR struct {
	Name         string   `json:"name"`
	Params       []string `json:"params,omitempty"`
	Results      []string `json:"results,omitempty"`
	TargetActor  string   `json:"target_actor,omitempty"`
	TargetMethod string   `json:"target_method,omitempty"`
	Line         int      `json:"line"`
	Col          int      `json:"col"`
}

// CallIR is one classified method call (domain, effects, container primitive or
// context directive).
type CallIR struct {
	Receiver string   `json:"receiver,omitempty"`
	Method   string   `json:"method"`
	Args     []ExprIR `json:"args,omitempty"`
	Line     int      `json:"line"`
	Col      int      `json:"col"`
}

// GuardIR is a `s.Require`/`s.BranchRequire` predicate.
type GuardIR struct {
	Expr ExprIR `json:"expr"`
	Line int    `json:"line"`
	Col  int    `json:"col"`
}

// AssignIR is a single assignment statement.
type AssignIR struct {
	Targets  []ExprIR `json:"targets"`
	Operator string   `json:"operator"`
	Values   []ExprIR `json:"values"`
	Declared bool     `json:"declared,omitempty"`
	Line     int      `json:"line"`
	Col      int      `json:"col"`
}

// ReturnIR is a return statement.
type ReturnIR struct {
	Values []ExprIR `json:"values,omitempty"`
	Line   int      `json:"line"`
	Col    int      `json:"col"`
}

// SwitchIR is an `actorspec.Eval[TOut]` outcome switch. The Go backend keeps
// one case per finite outcome; the TLA+ backend emits one disjunct per case.
type SwitchIR struct {
	Tag         ExprIR    `json:"tag"`
	OutcomeType string    `json:"outcome_type,omitempty"`
	Init        []StageIR `json:"init,omitempty"`
	Cases       []CaseIR  `json:"cases,omitempty"`
	Line        int       `json:"line"`
	Col         int       `json:"col"`
}

// CaseIR is one case clause of a switch.
type CaseIR struct {
	Values    []ExprIR  `json:"values,omitempty"`
	Body      []StageIR `json:"body,omitempty"`
	IsDefault bool      `json:"is_default,omitempty"`
	Line      int       `json:"line"`
	Col       int       `json:"col"`
}

// RangeStmtIR is a single-level bounded `for ... range ctrl.<Container>` loop.
type RangeStmtIR struct {
	KeyVar    string `json:"key_var,omitempty"`
	ValVar    string `json:"val_var,omitempty"`
	Container string `json:"container"`
	// Kind is "map" or "seq".
	Kind string    `json:"kind"`
	Body []StageIR `json:"body,omitempty"`
	Line int       `json:"line"`
	Col  int       `json:"col"`
}

// StageKind enumerates the statement-level stages of a spec action.
type StageKind string

const (
	StageRequire          StageKind = "require"
	StageBranchRequire    StageKind = "branch_require"
	StageSingleFlight     StageKind = "single_flight"
	StageEmit             StageKind = "emit"
	StageWakeSelf         StageKind = "wake_self"
	StageScheduleReminder StageKind = "schedule_reminder"
	StageCancelReminder   StageKind = "cancel_reminder"
	StageAssign           StageKind = "assign"
	StageDomainCall       StageKind = "domain_call"
	StageEffectsCall      StageKind = "effects_call"
	StageContainerOp      StageKind = "container_op"
	StageRange            StageKind = "range"
	StageIf               StageKind = "if"
	StageSwitch           StageKind = "switch"
	StageReturn           StageKind = "return"
	StageExpr             StageKind = "expr"
	StageBlock            StageKind = "block"
	StageIncDec           StageKind = "inc_dec"
	StageOther            StageKind = "other"
)

// ContainerOp names recognized by the generator for ctrl container mutation.
const (
	OpSetAdd     = "set_add"
	OpSetDel     = "set_del"
	OpMapSet     = "map_set"
	OpMapDelete  = "map_delete"
	OpMapReset   = "map_reset"
	OpSeqAppend  = "seq_append"
	OpSeqPrepend = "seq_prepend"
	OpSeqRemove  = "seq_remove"
	OpSeqTail    = "seq_tail"
)

// StageIR is one lowered statement of a spec action.
type StageIR struct {
	Kind StageKind `json:"kind"`
	// Expr carries the guard predicate, if condition or switch tag.
	Expr *ExprIR `json:"expr,omitempty"`
	// Targets/Values/Operator describe an assignment.
	Targets  []ExprIR `json:"targets,omitempty"`
	Values   []ExprIR `json:"values,omitempty"`
	Operator string   `json:"operator,omitempty"`
	// Declared marks a `var` declaration rather than a short variable
	// declaration or a plain assignment.
	Declared bool `json:"declared,omitempty"`
	// Init carries the init statement of an if/switch stage, which binds
	// locals the following condition or tag depends on.
	Init []StageIR `json:"init,omitempty"`
	// Call carries a classified call stage.
	Call *CallIR `json:"call,omitempty"`
	// Role is "ctx", "domain", "effects" or "actorspec" for call stages.
	Role string `json:"role,omitempty"`
	// Cases carries switch case clauses.
	Cases []CaseIR `json:"cases,omitempty"`
	// Range carries a bounded range loop.
	Range *RangeStmtIR `json:"range,omitempty"`
	// Body/Else carry if/else branches and block bodies.
	Body []StageIR `json:"body,omitempty"`
	Else []StageIR `json:"else,omitempty"`
	// Field/ContainerOp describe a ctrl container write.
	Field       string `json:"field,omitempty"`
	ContainerOp string `json:"container_op,omitempty"`
	// ProjectionType is the typed projection struct returned by an
	// actorspec.Eval[Proj](...) assignment.
	ProjectionType string `json:"projection_type,omitempty"`
	Line           int    `json:"line"`
	Col            int    `json:"col"`
}

// ActionIR is one spec action function lowered into stages plus flat indexes
// the backends can consume without walking the stage tree.
type ActionIR struct {
	FuncName      string `json:"func_name"`
	Method        string `json:"method"`
	Req           string `json:"req"`
	Resp          string `json:"resp"`
	CoalescedResp string `json:"coalesced_resp,omitempty"`
	RetryReminder string `json:"retry_reminder,omitempty"`
	Reminder      string `json:"reminder,omitempty"`
	SingleFlight  bool   `json:"single_flight"`
	// ReadOnly marks an action whose turn may only read live state.
	ReadOnly bool `json:"read_only,omitempty"`
	// DomainResp marks an action whose return statement forwards the rich
	// response of a Domain mutation via actorspec.DomainResp[TResp]().
	DomainResp bool `json:"domain_resp,omitempty"`
	// DomainRespType is the TResp the spec named, e.g. *DispatchResponse.
	DomainRespType string        `json:"domain_resp_type,omitempty"`
	Params         []ParamIR     `json:"params,omitempty"`
	Requires       []GuardIR     `json:"requires,omitempty"`
	BranchRequires []GuardIR     `json:"branch_requires,omitempty"`
	Assignments    []AssignIR    `json:"assignments,omitempty"`
	Ranges         []RangeStmtIR `json:"ranges,omitempty"`
	Switches       []SwitchIR    `json:"switches,omitempty"`
	DomainCalls    []CallIR      `json:"domain_calls,omitempty"`
	EffectsCalls   []CallIR      `json:"effects_calls,omitempty"`
	ContainerOps   []CallIR      `json:"container_ops,omitempty"`
	Emits          []CallIR      `json:"emits,omitempty"`
	WakeSelfs      []CallIR      `json:"wake_selfs,omitempty"`
	Reminders      []CallIR      `json:"reminders,omitempty"`
	Returns        []ReturnIR    `json:"returns,omitempty"`
	Stages         []StageIR     `json:"stages,omitempty"`
	Line           int           `json:"line"`
	Col            int           `json:"col"`
}

// PredicateIR is an Inv_* (safety) or Live_* (liveness) assertion function.
type PredicateIR struct {
	Name string  `json:"name"`
	Expr *ExprIR `json:"expr,omitempty"`
	Line int     `json:"line"`
	Col  int     `json:"col"`
}

// ActorSpecIR is the complete go/types-free intermediate representation of one
// spec source file.
type ActorSpecIR struct {
	Name       string `json:"name"`
	ActorType  string `json:"actor_type"`
	Package    string `json:"package"`
	DomainType string `json:"domain_type"`
	// ManualConstructor suppresses the generated New<Actor> factory so a
	// production package can keep an option-based constructor of its own. It is
	// set by the `constructor=manual` spec directive.
	ManualConstructor bool `json:"manual_constructor,omitempty"`
	// Runtime selects the generated Go backend: RuntimeActor emits the Dapr
	// actor state machine, RuntimeMemory emits the pure in-memory turnrt
	// machine. It is set by the `runtime=actor|memory` spec directive and
	// defaults to RuntimeActor.
	Runtime string `json:"runtime,omitempty"`
	// EffectsType is the spec-declared boundary interface name. The Go backend
	// re-declares it verbatim in the generated package.
	EffectsType string `json:"effects_type,omitempty"`
	File        string `json:"file"`
	// Imports maps a qualifier used by a spec-declared type to its import path,
	// e.g. {"time": "time", "registry": "example.com/mod/registry"}. The Go
	// backend resolves the generated import blocks from it so a qualified
	// pointer RPC or a qualified Effects signature stays compilable.
	Imports map[string]string `json:"imports,omitempty"`

	CtrlType   string        `json:"ctrl_type"`
	CtrlFields []CtrlFieldIR `json:"ctrl_fields,omitempty"`

	ModelSets   []ModelSetIR   `json:"model_sets,omitempty"`
	ModelBounds []ModelBoundIR `json:"model_bounds,omitempty"`
	// ComposeOnly marks a participant spec that only exists to be composed
	// into a cross-actor model by `--compose` (slice 129). The last-model
	// veto of slice 127 (a composed actor spec cannot be lowered by the shipped
	// single-actor backends) is expressed here instead of an invented
	// translation: the unit is still parsed and validated, but no
	// single-actor Go/TLA+ artifact is produced for it.
	ComposeOnly bool `json:"compose_only,omitempty"`

	Enums   []EnumIR   `json:"enums,omitempty"`
	Structs []StructIR `json:"structs,omitempty"`

	DomainMethods  []MethodSignatureIR `json:"domain_methods,omitempty"`
	EffectsMethods []MethodSignatureIR `json:"effects_methods,omitempty"`

	Actions    []ActionIR    `json:"actions,omitempty"`
	Invariants []PredicateIR `json:"invariants,omitempty"`
	Liveness   []PredicateIR `json:"liveness,omitempty"`

	parsed *parsedSpec
}

// Action returns the action bound to the given production method name.
func (ir *ActorSpecIR) Action(method string) (*ActionIR, bool) {
	for i := range ir.Actions {
		if ir.Actions[i].Method == method {
			return &ir.Actions[i], true
		}
	}
	return nil, false
}

// Bound returns the model bound value and whether it is declared.
func (ir *ActorSpecIR) Bound(name string) (int, bool) {
	for _, b := range ir.ModelBounds {
		if b.Name == name {
			return b.Value, true
		}
	}
	return 0, false
}

// Enum returns the declared enum by type name.
func (ir *ActorSpecIR) Enum(name string) (*EnumIR, bool) {
	for i := range ir.Enums {
		if ir.Enums[i].Name == name {
			return &ir.Enums[i], true
		}
	}
	return nil, false
}

// Struct returns the spec-declared struct type by name.
func (ir *ActorSpecIR) Struct(name string) (*StructIR, bool) {
	for i := range ir.Structs {
		if ir.Structs[i].Name == name {
			return &ir.Structs[i], true
		}
	}
	return nil, false
}

// CtrlField returns the control-state field declaration by name.
func (ir *ActorSpecIR) CtrlField(name string) (*CtrlFieldIR, bool) {
	for i := range ir.CtrlFields {
		if ir.CtrlFields[i].Name == name {
			return &ir.CtrlFields[i], true
		}
	}
	return nil, false
}
