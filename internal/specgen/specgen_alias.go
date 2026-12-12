// Package specgen is the transitional compatibility facade kept for the gradual
// Stage 12 migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias, constant re-export or
// a plain function forward to github.com/lonegunmanb/sofa/nib/specgen. New code
// must import nib/specgen directly; slice 191 deletes this package.
package specgen

import nibspecgen "github.com/lonegunmanb/sofa/nib/specgen"

const (
	// RoleCtx is the spec Ctx parameter role.
	RoleCtx = nibspecgen.RoleCtx
	// RoleCtrl is the control-state parameter role.
	RoleCtrl = nibspecgen.RoleCtrl
	// RoleDomain is the Domain parameter role.
	RoleDomain = nibspecgen.RoleDomain
	// RoleEffects is the Effects parameter role.
	RoleEffects = nibspecgen.RoleEffects
	// RoleRequest is the request parameter role.
	RoleRequest = nibspecgen.RoleRequest
)

const (
	// OpSetAdd is the set-add container operation.
	OpSetAdd = nibspecgen.OpSetAdd
	// OpSetDel is the set-delete container operation.
	OpSetDel = nibspecgen.OpSetDel
	// OpMapSet is the map-set container operation.
	OpMapSet = nibspecgen.OpMapSet
	// OpSeqAppend is the sequence-append container operation.
	OpSeqAppend = nibspecgen.OpSeqAppend
	// OpSeqPrepend is the sequence-prepend container operation.
	OpSeqPrepend = nibspecgen.OpSeqPrepend
	// OpSeqRemove is the sequence-remove container operation.
	OpSeqRemove = nibspecgen.OpSeqRemove
	// OpSeqTail is the sequence-tail container operation.
	OpSeqTail = nibspecgen.OpSeqTail
)

const (
	// GoIfaceFileName is the generated control-state, enum and interface file.
	GoIfaceFileName = nibspecgen.GoIfaceFileName
)

const (
	// ExprIdent is an identifier expression.
	ExprIdent = nibspecgen.ExprIdent
	// ExprLiteral is a literal expression.
	ExprLiteral = nibspecgen.ExprLiteral
	// ExprSelector is a selector expression.
	ExprSelector = nibspecgen.ExprSelector
	// ExprCall is a call expression.
	ExprCall = nibspecgen.ExprCall
	// ExprBinary is a binary expression.
	ExprBinary = nibspecgen.ExprBinary
	// ExprUnary is a unary expression.
	ExprUnary = nibspecgen.ExprUnary
	// ExprParen is a parenthesized expression.
	ExprParen = nibspecgen.ExprParen
	// ExprIndex is an index expression.
	ExprIndex = nibspecgen.ExprIndex
	// ExprSlice is a slice expression.
	ExprSlice = nibspecgen.ExprSlice
	// ExprStar is a pointer-dereference expression.
	ExprStar = nibspecgen.ExprStar
	// ExprCompositeLit is a composite literal expression.
	ExprCompositeLit = nibspecgen.ExprCompositeLit
	// ExprKeyValue is a key/value expression.
	ExprKeyValue = nibspecgen.ExprKeyValue
	// ExprOther is an unclassified expression.
	ExprOther = nibspecgen.ExprOther
)

const (
	// StageRequire is an action-level precondition stage.
	StageRequire = nibspecgen.StageRequire
	// StageBranchRequire is a per-branch precondition stage.
	StageBranchRequire = nibspecgen.StageBranchRequire
	// StageSingleFlight is a single-flight declaration stage.
	StageSingleFlight = nibspecgen.StageSingleFlight
	// StageEmit is an outward boundary-crossing stage.
	StageEmit = nibspecgen.StageEmit
	// StageWakeSelf is a post-unlock self-wake stage.
	StageWakeSelf = nibspecgen.StageWakeSelf
	// StageScheduleReminder is a durable reminder registration stage.
	StageScheduleReminder = nibspecgen.StageScheduleReminder
	// StageCancelReminder is a durable reminder cancellation stage.
	StageCancelReminder = nibspecgen.StageCancelReminder
	// StageAssign is an assignment stage.
	StageAssign = nibspecgen.StageAssign
	// StageDomainCall is a Domain call stage.
	StageDomainCall = nibspecgen.StageDomainCall
	// StageEffectsCall is an Effects call stage.
	StageEffectsCall = nibspecgen.StageEffectsCall
	// StageContainerOp is a container mutation stage.
	StageContainerOp = nibspecgen.StageContainerOp
	// StageRange is a bounded range stage.
	StageRange = nibspecgen.StageRange
	// StageIf is an if stage.
	StageIf = nibspecgen.StageIf
	// StageSwitch is a switch stage.
	StageSwitch = nibspecgen.StageSwitch
	// StageReturn is a return stage.
	StageReturn = nibspecgen.StageReturn
	// StageExpr is an expression stage.
	StageExpr = nibspecgen.StageExpr
	// StageBlock is a block stage.
	StageBlock = nibspecgen.StageBlock
	// StageIncDec is an increment/decrement stage.
	StageIncDec = nibspecgen.StageIncDec
	// StageOther is an unclassified stage.
	StageOther = nibspecgen.StageOther
)

// ComposeUnit is one parsed cross-actor compose declaration.
type ComposeUnit = nibspecgen.ComposeUnit

// ComposeWire is one synchronous request/response edge of a compose unit.
type ComposeWire = nibspecgen.ComposeWire

// ComposeParticipant is one actor participating in a compose unit.
type ComposeParticipant = nibspecgen.ComposeParticipant

// ComposeOutbox is one consuming outbox route of a compose unit.
type ComposeOutbox = nibspecgen.ComposeOutbox

// TicketClaimPair binds one ticket to one claim key in a compose unit.
type TicketClaimPair = nibspecgen.TicketClaimPair

// GoGenOptions configures the idiomatic Go backend.
type GoGenOptions = nibspecgen.GoGenOptions

// ExprKind classifies one IR expression.
type ExprKind = nibspecgen.ExprKind

// ExprIR is one lowered expression.
type ExprIR = nibspecgen.ExprIR

// ModelSetIR is one TLA+ model-set declaration.
type ModelSetIR = nibspecgen.ModelSetIR

// ModelBoundIR is one TLA+ model bound.
type ModelBoundIR = nibspecgen.ModelBoundIR

// RPCBindingIR is one //sofa:rpc binding.
type RPCBindingIR = nibspecgen.RPCBindingIR

// CtrlFieldIR is one control-state struct field.
type CtrlFieldIR = nibspecgen.CtrlFieldIR

// EnumConstIR is one enum constant.
type EnumConstIR = nibspecgen.EnumConstIR

// EnumIR is one spec-local enum.
type EnumIR = nibspecgen.EnumIR

// StructFieldIR is one struct field.
type StructFieldIR = nibspecgen.StructFieldIR

// StructIR is one spec-declared struct.
type StructIR = nibspecgen.StructIR

// ParamIR is one action parameter.
type ParamIR = nibspecgen.ParamIR

// MethodSignatureIR is one Effects method signature.
type MethodSignatureIR = nibspecgen.MethodSignatureIR

// CallIR is one lowered call.
type CallIR = nibspecgen.CallIR

// GuardIR is one precondition guard.
type GuardIR = nibspecgen.GuardIR

// AssignIR is one assignment.
type AssignIR = nibspecgen.AssignIR

// ReturnIR is one return statement.
type ReturnIR = nibspecgen.ReturnIR

// SwitchIR is one switch statement.
type SwitchIR = nibspecgen.SwitchIR

// CaseIR is one switch case.
type CaseIR = nibspecgen.CaseIR

// RangeStmtIR is one bounded range statement.
type RangeStmtIR = nibspecgen.RangeStmtIR

// StageKind classifies one action stage.
type StageKind = nibspecgen.StageKind

// StageIR is one action stage.
type StageIR = nibspecgen.StageIR

// ActionIR is one lowered spec action.
type ActionIR = nibspecgen.ActionIR

// PredicateIR is one invariant/temporal predicate.
type PredicateIR = nibspecgen.PredicateIR

// ActorSpecIR is the compiler's frozen intermediate representation.
type ActorSpecIR = nibspecgen.ActorSpecIR

// Issue is one validation finding.
type Issue = nibspecgen.Issue

// ParseComposeFile parses a cross-actor compose declaration.
func ParseComposeFile(path string) (*ComposeUnit, error) { return nibspecgen.ParseComposeFile(path) }

// GenerateCompose renders the joint cluster TLA+ module and config.
func GenerateCompose(unit *ComposeUnit) (tla, cfg []byte, err error) {
	return nibspecgen.GenerateCompose(unit)
}

// GenerateGo renders the ActorSpecIR into the idiomatic Go backend files.
func GenerateGo(ir *ActorSpecIR, opts GoGenOptions) (map[string][]byte, error) {
	return nibspecgen.GenerateGo(ir, opts)
}

// GoGeneratedFileNames lists the file names GenerateGo emits for the spec.
func GoGeneratedFileNames(ir *ActorSpecIR) []string { return nibspecgen.GoGeneratedFileNames(ir) }

// NibSubstrateImports is the SubstrateImports value for a generated package that
// lives inside the nib/... substrate tree.
func NibSubstrateImports() map[string]string { return nibspecgen.NibSubstrateImports() }

// GenerateTLA lowers the ActorSpecIR into a TLA+ module and TLC config.
func GenerateTLA(ir *ActorSpecIR) ([]byte, []byte, error) { return nibspecgen.GenerateTLA(ir) }

// ParseFile parses one spec source into the intermediate representation.
func ParseFile(specPath string) (*ActorSpecIR, error) { return nibspecgen.ParseFile(specPath) }

// Check parses and validates a spec in one call.
func Check(specPath string) (*ActorSpecIR, []Issue, error) { return nibspecgen.Check(specPath) }

// Validate applies the frozen [SPEC001]-[SPEC007] rules to ir.
func Validate(ir *ActorSpecIR) []Issue { return nibspecgen.Validate(ir) }
