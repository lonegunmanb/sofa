package specgen

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// cardinalityCandidate is one Implies(cond, ctrl.Count == N) clause whose
// condition uses concrete model keys of a single control map.
type cardinalityCandidate struct {
	index      int
	cond       *ExprIR
	mapField   string
	mapGoType  string
	countField string
	rhsConst   int64
	keys       []string
}

// renderInvariantCheckExpr lowers one safety invariant to runtime-key-safe Go.
//
// Spec invariants occasionally index a control map with concrete TLA+ model
// keys (for example ctrl.Accounted["call-par-a"] or ctrl.SlotPhase["a1"]). Those
// literal keys only denote the finite sample domain TLC explores; at runtime
// the same map holds arbitrary keys. This lowering expresses the invariant over
// the actual runtime keys:
//
//   - complete boolean truth tables over model keys that constrain a scalar
//     count are rewritten into MapTrueCount / MapNonZeroCount over the whole map;
//   - single-key clauses are generalized with SetForAll over the union of the
//     runtime keyed collections the clause inspects.
//
// The TLA+ emitter is intentionally untouched: the model keeps its bounded
// finite keys while the generated Go check no longer rejects healthy runtime
// states with real-shaped IDs.
func renderInvariantCheckExpr(e *ExprIR, fields []CtrlFieldIR, defaults map[string]string) (string, error) {
	if e == nil || !exprUsesModelLiteralKey(e) {
		return renderInvariantExpr(e, defaults)
	}
	clauses := flattenInvariantAnd(e)
	replaced := make([]bool, len(clauses))
	cardinalities, err := lowerCardinalityGroups(clauses, fields, replaced)
	if err != nil {
		return "", err
	}
	var parts []string
	parts = append(parts, cardinalities...)
	for i, clause := range clauses {
		if replaced[i] {
			continue
		}
		rendered, err := lowerRuntimeKeyClause(clause, fields, defaults)
		if err != nil {
			return "", err
		}
		parts = append(parts, rendered)
	}
	if len(parts) == 1 {
		return parts[0], nil
	}
	return "(" + strings.Join(parts, " && ") + ")", nil
}

// exprUsesModelLiteralKey reports whether an invariant references a concrete
// model key either as a control-map index or as a SeqHas element literal.
func exprUsesModelLiteralKey(e *ExprIR) bool {
	if e == nil {
		return false
	}
	if literalMapIndexKey(e) != "" {
		return true
	}
	if key, ok := seqHasLiteralKey(e); ok && key != "" {
		return true
	}
	for _, child := range []*ExprIR{e.X, e.Y, e.Low, e.High, e.Max} {
		if exprUsesModelLiteralKey(child) {
			return true
		}
	}
	for i := range e.Args {
		if exprUsesModelLiteralKey(&e.Args[i]) {
			return true
		}
	}
	return false
}

// flattenInvariantAnd splits top-level conjunctions into their conjunct clauses.
func flattenInvariantAnd(e *ExprIR) []*ExprIR {
	if e == nil {
		return nil
	}
	for e.Kind == ExprParen && e.X != nil {
		e = e.X
	}
	if e.Kind == ExprBinary && e.Op == "&&" {
		out := flattenInvariantAnd(e.X)
		return append(out, flattenInvariantAnd(e.Y)...)
	}
	if isImpliesCall(e) {
		args := impliesArgs(e)
		if args != nil {
			rhs := flattenInvariantAnd(args[1])
			if len(rhs) > 1 {
				var out []*ExprIR
				for _, part := range rhs {
					out = append(out, &ExprIR{
						Kind: ExprCall, X: e.X, Args: []ExprIR{*args[0], *part},
					})
				}
				return out
			}
		}
	}
	return []*ExprIR{e}
}

// isImpliesCall reports whether e is a spec actorspec.Implies(lhs, rhs) call.
func isImpliesCall(e *ExprIR) bool {
	if e == nil {
		return false
	}
	for e.Kind == ExprParen && e.X != nil {
		e = e.X
	}
	if e.Kind != ExprCall || len(e.Args) != 2 {
		return false
	}
	name, ok := actorspecCallName(e.X)
	return ok && name == "Implies"
}

func impliesArgs(e *ExprIR) []*ExprIR {
	if !isImpliesCall(e) {
		return nil
	}
	for e.Kind == ExprParen && e.X != nil {
		e = e.X
	}
	return []*ExprIR{&e.Args[0], &e.Args[1]}
}

// lowerCardinalityGroups rewrites complete truth-table groups over model keys
// into a map cardinality comparison. It marks consumed clause indices in
// replaced and returns the rendered replacement predicates.
func lowerCardinalityGroups(clauses []*ExprIR, fields []CtrlFieldIR, replaced []bool) ([]string, error) {
	var buckets = make(map[string][]cardinalityCandidate)
	var order []string
	for i, clause := range clauses {
		cand, ok := parseCardinalityClause(clause, i, fields)
		if !ok {
			continue
		}
		bucketKey := cand.mapField + "|" + cand.countField + "|" + strings.Join(cand.keys, ",")
		if _, seen := buckets[bucketKey]; !seen {
			order = append(order, bucketKey)
		}
		buckets[bucketKey] = append(buckets[bucketKey], cand)
	}
	var out []string
	for _, bucketKey := range order {
		group := buckets[bucketKey]
		if len(group) < 2 || len(group[0].keys) < 2 {
			continue
		}
		expr, ok, err := validateCardinalityGroup(group, fields)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		for _, cand := range group {
			replaced[cand.index] = true
		}
		out = append(out, expr)
	}
	return out, nil
}

func parseCardinalityClause(clause *ExprIR, index int, fields []CtrlFieldIR) (cardinalityCandidate, bool) {
	var out cardinalityCandidate
	if !isImpliesCall(clause) {
		return out, false
	}
	args := impliesArgs(clause)
	cond, rhs := args[0], stripParens(args[1])
	if rhs.Kind != ExprBinary || rhs.Op != "==" {
		return out, false
	}
	countField, rhsConst, ok := countComparisonSides(rhs)
	if !ok {
		return out, false
	}
	mapField, mapGoType, keys, ok := condAtomUniverse(cond, fields)
	if !ok || len(keys) < 2 {
		return out, false
	}
	out = cardinalityCandidate{
		index: index, cond: cond, mapField: mapField, mapGoType: mapGoType,
		countField: countField, rhsConst: rhsConst, keys: keys,
	}
	return out, true
}

func countComparisonSides(rhs *ExprIR) (string, int64, bool) {
	if rhs.Kind != ExprBinary || rhs.Op != "==" || rhs.X == nil || rhs.Y == nil {
		return "", 0, false
	}
	if field, ok := ctrlScalarSelector(rhs.X); ok {
		if val, ok := intLiteral(rhs.Y); ok {
			return field, val, true
		}
	}
	if field, ok := ctrlScalarSelector(rhs.Y); ok {
		if val, ok := intLiteral(rhs.X); ok {
			return field, val, true
		}
	}
	return "", 0, false
}

func ctrlScalarSelector(e *ExprIR) (string, bool) {
	e = stripParens(e)
	if e.Kind != ExprSelector || e.X == nil || e.X.Kind != ExprIdent || e.X.Name != "ctrl" {
		return "", false
	}
	return e.Name, true
}

func intLiteral(e *ExprIR) (int64, bool) {
	e = stripParens(e)
	if e.Kind != ExprLiteral {
		return 0, false
	}
	val, err := strconv.ParseInt(e.Value, 10, 64)
	if err != nil {
		return 0, false
	}
	return val, true
}

// condAtomUniverse collects the single ctrl map field and sorted literal keys
// referenced by a cardinality condition.
func condAtomUniverse(e *ExprIR, fields []CtrlFieldIR) (string, string, []string, bool) {
	seen := make(map[string]bool)
	mapField := ""
	mapGoType := ""
	var walk func(*ExprIR) bool
	walk = func(node *ExprIR) bool {
		if node == nil {
			return true
		}
		if field, ty, ok := ctrlLiteralMapIndex(node, fields); ok {
			if mapField == "" {
				mapField, mapGoType = field, ty
			} else if mapField != field {
				return false
			}
			seen[unquoteKey(node.Y.Value)] = true
			return true
		}
		for _, child := range []*ExprIR{node.X, node.Y, node.Low, node.High, node.Max} {
			if !walk(child) {
				return false
			}
		}
		for i := range node.Args {
			if !walk(&node.Args[i]) {
				return false
			}
		}
		return true
	}
	if !walk(e) || mapField == "" {
		return "", "", nil, false
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return mapField, mapGoType, keys, true
}

func validateCardinalityGroup(group []cardinalityCandidate, fields []CtrlFieldIR) (string, bool, error) {
	keys := group[0].keys
	first := group[0]
	assignments := 1 << len(keys)
	for mask := 0; mask < assignments; mask++ {
		values := make(map[string]bool, len(keys))
		trueCount := int64(0)
		for i, key := range keys {
			truthy := mask&(1<<i) != 0
			values[key] = truthy
			if truthy {
				trueCount++
			}
		}
		matched := false
		for _, cand := range group {
			ok, supported, err := evalCardinalityCond(cand.cond, values, first.mapField, first.mapGoType)
			if err != nil {
				return "", false, err
			}
			if !supported {
				return "", false, nil
			}
			if !ok {
				continue
			}
			if cand.rhsConst != trueCount {
				return "", false, nil
			}
			matched = true
		}
		if !matched {
			return "", false, nil
		}
	}
	countType := fieldGoType(fields, first.countField)
	if countType == "" {
		return "", false, nil
	}
	var countExpr string
	switch {
	case first.mapGoType == "map[string]bool":
		countExpr = "actorrt.MapTrueCount(ctrl." + first.mapField + ")"
		if countType == "int" {
			countExpr = "int(" + countExpr + ")"
		}
	case strings.HasPrefix(first.mapGoType, "map[string]"):
		countExpr = "actorrt.MapNonZeroCount(ctrl." + first.mapField + ")"
		if countType == "int64" {
			countExpr = "int64(" + countExpr + ")"
		}
	default:
		return "", false, nil
	}
	return "(ctrl." + first.countField + " == " + countExpr + ")", true, nil
}

// evalCardinalityCond evaluates a boolean condition with every model key atom
// bound to its truthiness. ok=false means the expression is false; supported=false
// means the condition is outside the truth-table subset.
func evalCardinalityCond(e *ExprIR, values map[string]bool, mapField, mapGoType string) (ok bool, supported bool, err error) {
	val, supported, err := evalCardinalityValue(e, values, mapField, mapGoType)
	if err != nil || !supported {
		return false, supported, err
	}
	if !val.isBool {
		return false, false, nil
	}
	return val.b, true, nil
}

type cardinalityValue struct {
	isBool bool
	b      bool
	i      int64
}

func evalCardinalityValue(e *ExprIR, values map[string]bool, mapField, mapGoType string) (cardinalityValue, bool, error) {
	e = stripParens(e)
	if e == nil {
		return cardinalityValue{}, false, nil
	}
	switch e.Kind {
	case ExprLiteral:
		return evalCardinalityLiteral(e.Value)
	case ExprIndex:
		return evalCardinalityIndex(e, values, mapField, mapGoType)
	case ExprUnary:
		return evalCardinalityUnary(e, values, mapField, mapGoType)
	case ExprBinary:
		return evalCardinalityBinary(e, values, mapField, mapGoType)
	case ExprCall:
		return evalCardinalityCall(e, values, mapField, mapGoType)
	}
	return cardinalityValue{}, false, nil
}

func evalCardinalityLiteral(value string) (cardinalityValue, bool, error) {
	if value == "true" || value == "false" {
		return cardinalityValue{isBool: true, b: value == "true"}, true, nil
	}
	if val, err := strconv.ParseInt(value, 10, 64); err == nil {
		return cardinalityValue{i: val}, true, nil
	}
	return cardinalityValue{}, false, nil
}

func evalCardinalityIndex(e *ExprIR, values map[string]bool, mapField, mapGoType string) (cardinalityValue, bool, error) {
	if !isCtrlMapIndexLiteral(e) || !isCtrlSelectorNamed(e.X, mapField) {
		return cardinalityValue{}, false, nil
	}
	truthy := values[unquoteKey(e.Y.Value)]
	if mapGoType == "map[string]bool" {
		return cardinalityValue{isBool: true, b: truthy}, true, nil
	}
	if truthy {
		return cardinalityValue{i: 1}, true, nil
	}
	return cardinalityValue{i: 0}, true, nil
}

func evalCardinalityUnary(e *ExprIR, values map[string]bool, mapField, mapGoType string) (cardinalityValue, bool, error) {
	if e.Op != "!" {
		return cardinalityValue{}, false, nil
	}
	inner, supported, err := evalCardinalityValue(e.X, values, mapField, mapGoType)
	if err != nil || !supported || !inner.isBool {
		return cardinalityValue{}, supported, err
	}
	return cardinalityValue{isBool: true, b: !inner.b}, true, nil
}

func evalCardinalityCall(e *ExprIR, values map[string]bool, mapField, mapGoType string) (cardinalityValue, bool, error) {
	name, ok := actorspecCallName(e.X)
	if !ok || name != "Implies" || len(e.Args) != 2 {
		return cardinalityValue{}, false, nil
	}
	lhs, supported, err := evalCardinalityValue(&e.Args[0], values, mapField, mapGoType)
	if err != nil || !supported || !lhs.isBool {
		return cardinalityValue{}, supported, err
	}
	rhs, supported, err := evalCardinalityValue(&e.Args[1], values, mapField, mapGoType)
	if err != nil || !supported || !rhs.isBool {
		return cardinalityValue{}, supported, err
	}
	return cardinalityValue{isBool: true, b: !lhs.b || rhs.b}, true, nil
}

func evalCardinalityBinary(e *ExprIR, values map[string]bool, mapField, mapGoType string) (cardinalityValue, bool, error) {
	lhs, supported, err := evalCardinalityValue(e.X, values, mapField, mapGoType)
	if err != nil || !supported {
		return cardinalityValue{}, supported, err
	}
	rhs, supported, err := evalCardinalityValue(e.Y, values, mapField, mapGoType)
	if err != nil || !supported {
		return cardinalityValue{}, supported, err
	}
	switch e.Op {
	case "&&", "||":
		if !lhs.isBool || !rhs.isBool {
			return cardinalityValue{}, false, nil
		}
		if e.Op == "&&" {
			return cardinalityValue{isBool: true, b: lhs.b && rhs.b}, true, nil
		}
		return cardinalityValue{isBool: true, b: lhs.b || rhs.b}, true, nil
	case "==", "!=":
		if lhs.isBool != rhs.isBool {
			return cardinalityValue{}, false, nil
		}
		equal := false
		if lhs.isBool {
			equal = lhs.b == rhs.b
		} else {
			equal = lhs.i == rhs.i
		}
		if e.Op == "!=" {
			equal = !equal
		}
		return cardinalityValue{isBool: true, b: equal}, true, nil
	case "<", "<=", ">", ">=":
		if lhs.isBool || rhs.isBool {
			return cardinalityValue{}, false, nil
		}
		var result bool
		switch e.Op {
		case "<":
			result = lhs.i < rhs.i
		case "<=":
			result = lhs.i <= rhs.i
		case ">":
			result = lhs.i > rhs.i
		case ">=":
			result = lhs.i >= rhs.i
		}
		return cardinalityValue{isBool: true, b: result}, true, nil
	}
	return cardinalityValue{}, false, nil
}

// lowerRuntimeKeyClause renders one clause. A clause that references exactly
// one model key is quantified over the runtime keys of every keyed collection it
// reads; a clause with no model key is rendered unchanged.
func lowerRuntimeKeyClause(clause *ExprIR, fields []CtrlFieldIR, defaults map[string]string) (string, error) {
	keys := clauseModelLiteralKeys(clause)
	if len(keys) == 0 {
		return renderInvariantExpr(clause, defaults)
	}
	if len(keys) != 1 {
		return "", fmt.Errorf("specgen: invariant clause references %d model keys without a cardinality summary", len(keys))
	}
	key := keys[0]
	sources, err := clauseKeyedSources(clause, key, fields)
	if err != nil {
		return "", err
	}
	if len(sources) == 0 {
		return renderInvariantExpr(clause, defaults)
	}
	body, err := renderInvariantExpr(substituteModelKey(clause, key, "rtKey"), defaults)
	if err != nil {
		return "", err
	}
	union := "actorrt.SetUnion(" + strings.Join(sources, ", ") + ")"
	return "actorrt.SetForAll(" + union + ", func(rtKey string) bool { return " + body + " })", nil
}

// clauseModelLiteralKeys collects the model-key literals a clause references.
func clauseModelLiteralKeys(e *ExprIR) []string {
	seen := make(map[string]bool)
	var walk func(*ExprIR)
	walk = func(node *ExprIR) {
		if node == nil {
			return
		}
		if key := literalMapIndexKey(node); key != "" {
			seen[key] = true
		}
		if key, ok := seqHasLiteralKey(node); ok && key != "" {
			seen[key] = true
		}
		for _, child := range []*ExprIR{node.X, node.Y, node.Low, node.High, node.Max} {
			walk(child)
		}
		for i := range node.Args {
			walk(&node.Args[i])
		}
	}
	walk(e)
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// clauseKeyedSources lists the runtime key collections a clause quantifies over.
func clauseKeyedSources(e *ExprIR, key string, fields []CtrlFieldIR) ([]string, error) {
	seen := make(map[string]bool)
	var out []string
	add := func(field string, validate func(string) bool, source string) error {
		if seen[field] {
			return nil
		}
		goType := fieldGoType(fields, field)
		if goType == "" || !validate(goType) {
			return fmt.Errorf("specgen: model key %q is used on unsupported field %s (%s)", key, field, goType)
		}
		seen[field] = true
		out = append(out, source)
		return nil
	}
	var walk func(*ExprIR) error
	walk = func(node *ExprIR) error {
		if node == nil {
			return nil
		}
		if field, _, ok := ctrlLiteralMapIndex(node, fields); ok && unquoteKey(node.Y.Value) == key {
			if err := add(field, func(t string) bool { return strings.HasPrefix(t, "map[string]") },
				"actorrt.MapKeys(ctrl."+field+")"); err != nil {
				return err
			}
		}
		if field, ok := seqHasLiteralField(node, key); ok {
			if err := add(field, func(t string) bool { return t == "[]string" }, "ctrl."+field); err != nil {
				return err
			}
		}
		for _, child := range []*ExprIR{node.X, node.Y, node.Low, node.High, node.Max} {
			if err := walk(child); err != nil {
				return err
			}
		}
		for i := range node.Args {
			if err := walk(&node.Args[i]); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(e); err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// substituteModelKey returns a copy of e with every model-key reference for key
// replaced by the runtime loop variable.
func substituteModelKey(e *ExprIR, key, varName string) *ExprIR {
	if e == nil {
		return nil
	}
	if literalMapIndexKey(e) == key {
		out := *e
		y := *e.Y
		y.Kind = ExprIdent
		y.Name = varName
		y.Value = ""
		out.Y = &y
		return &out
	}
	if seqKey, ok := seqHasLiteralKey(e); ok && seqKey == key {
		out := *e
		out.Args = make([]ExprIR, len(e.Args))
		copy(out.Args, e.Args)
		arg := out.Args[1]
		arg.Kind = ExprIdent
		arg.Name = varName
		arg.Value = ""
		out.Args[1] = arg
		return &out
	}
	out := *e
	out.X = substituteModelKey(e.X, key, varName)
	out.Y = substituteModelKey(e.Y, key, varName)
	out.Low = substituteModelKey(e.Low, key, varName)
	out.High = substituteModelKey(e.High, key, varName)
	out.Max = substituteModelKey(e.Max, key, varName)
	if len(e.Args) > 0 {
		out.Args = make([]ExprIR, len(e.Args))
		for i := range e.Args {
			out.Args[i] = *substituteModelKey(&e.Args[i], key, varName)
		}
	}
	return &out
}

func stripParens(e *ExprIR) *ExprIR {
	for e != nil && e.Kind == ExprParen && e.X != nil {
		e = e.X
	}
	return e
}

func isCtrlSelectorNamed(e *ExprIR, field string) bool {
	e = stripParens(e)
	return e != nil && e.Kind == ExprSelector && e.X != nil &&
		e.X.Kind == ExprIdent && e.X.Name == "ctrl" && e.Name == field
}

func isCtrlMapIndexLiteral(e *ExprIR) bool {
	return literalMapIndexKey(e) != ""
}

func literalMapIndexKey(e *ExprIR) string {
	if e == nil || e.Kind != ExprIndex || e.X == nil || e.Y == nil {
		return ""
	}
	base := stripParens(e.X)
	if base.Kind != ExprSelector || base.X == nil || base.X.Kind != ExprIdent || base.X.Name != "ctrl" {
		return ""
	}
	if e.Y.Kind != ExprLiteral || !strings.HasPrefix(e.Y.Value, `"`) {
		return ""
	}
	return unquoteKey(e.Y.Value)
}

func ctrlLiteralMapIndex(e *ExprIR, fields []CtrlFieldIR) (string, string, bool) {
	if e == nil || e.Kind != ExprIndex || e.X == nil || e.Y == nil {
		return "", "", false
	}
	base := stripParens(e.X)
	if base.Kind != ExprSelector || base.X == nil || base.X.Kind != ExprIdent || base.X.Name != "ctrl" {
		return "", "", false
	}
	if e.Y.Kind != ExprLiteral || !strings.HasPrefix(e.Y.Value, `"`) {
		return "", "", false
	}
	goType := fieldGoType(fields, base.Name)
	if !strings.HasPrefix(goType, "map[string]") {
		return "", "", false
	}
	return base.Name, goType, true
}

func seqHasLiteralKey(e *ExprIR) (string, bool) {
	if e == nil || e.Kind != ExprCall || len(e.Args) != 2 {
		return "", false
	}
	name, ok := actorspecCallName(e.X)
	if !ok || name != "SeqHas" {
		return "", false
	}
	first := stripParens(&e.Args[0])
	if first.Kind != ExprSelector || first.X == nil || first.X.Kind != ExprIdent || first.X.Name != "ctrl" {
		return "", false
	}
	second := stripParens(&e.Args[1])
	if second.Kind != ExprLiteral || !strings.HasPrefix(second.Value, `"`) {
		return "", false
	}
	return unquoteKey(second.Value), true
}

func seqHasLiteralField(e *ExprIR, key string) (string, bool) {
	if e == nil || e.Kind != ExprCall || len(e.Args) != 2 {
		return "", false
	}
	name, ok := actorspecCallName(e.X)
	if !ok || name != "SeqHas" {
		return "", false
	}
	first := stripParens(&e.Args[0])
	if first.Kind != ExprSelector || first.X == nil || first.X.Kind != ExprIdent || first.X.Name != "ctrl" {
		return "", false
	}
	if got, ok := seqHasLiteralKey(e); !ok || got != key {
		return "", false
	}
	return first.Name, true
}

func unquoteKey(value string) string {
	unquoted, err := strconv.Unquote(value)
	if err != nil {
		return strings.Trim(value, `"`)
	}
	return unquoted
}

func fieldGoType(fields []CtrlFieldIR, name string) string {
	for i := range fields {
		if fields[i].Name == name {
			return fields[i].GoType
		}
	}
	return ""
}
