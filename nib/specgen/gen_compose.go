package specgen

import (
	"fmt"
	"sort"
	"strings"
)

// GenerateCompose renders the cross-actor cluster module (slice 129 M2b).
//
// The module is not derived action-by-action: composing two actors needs a
// joint packet alphabet, a bounded fault model and a fairness argument that no
// single-actor backend can infer from either participant. So the joint skeleton
// is frozen here, and every part that must agree with the actors is substituted
// from the ComposeUnit — the finite model projection, the ticket/claim pairing,
// the monitored RPC alphabet, the reply values and the bounds. Anything the
// skeleton needs and the declaration does not provide has already been rejected
// by ComposeUnit.validate, so this function either renders a self-consistent
// model or returns an error; it never guesses.
func GenerateCompose(unit *ComposeUnit) (tla, cfg []byte, err error) {
	if unit == nil {
		return nil, nil, fmt.Errorf("specgen: compose: nil unit")
	}
	if err := unit.validate(); err != nil {
		return nil, nil, fmt.Errorf("specgen: compose %s: %w", unit.Name, err)
	}
	replacements := map[string]string{
		"%MODULE%":        unit.Name,
		"%DIRECTIVES%":    unit.directiveDefinitions(),
		"%OPS%":           braceLiteral(unit.ops()),
		"%REPLY_VALUES%":  braceLiteral(unit.replyValues()),
		"%TICKET_CLAIM%":  unit.ticketClaimCases(),
		"%INIT_QUEUE%":    unit.initQueue(),
		"%REPLY_DOMAINS%": unit.replyDomainComment(),
	}
	text := composeModuleTemplate
	keys := make([]string, 0, len(replacements))
	for key := range replacements {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	replacer := make([]string, 0, len(keys)*2)
	for _, key := range keys {
		replacer = append(replacer, key, replacements[key])
	}
	text = strings.NewReplacer(replacer...).Replace(text)
	return []byte(text), []byte(unit.renderConfig()), nil
}

// directiveDefinitions renders the finite model projection as module
// definitions, matching the single-actor generator's convention.
func (u *ComposeUnit) directiveDefinitions() string {
	var b strings.Builder
	sets := append([]ModelSetIR(nil), u.ModelSets...)
	sort.Slice(sets, func(i, j int) bool { return sets[i].Name < sets[j].Name })
	for _, set := range sets {
		fmt.Fprintf(&b, "%s == %s\n", set.Name, braceLiteral(set.Values))
	}
	bounds := append([]ModelBoundIR(nil), u.ModelBounds...)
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
func (u *ComposeUnit) ticketClaimCases() string {
	pairs := u.ticketClaimPairs()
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
func (u *ComposeUnit) initQueue() string {
	tickets, err := u.modelSet("Tickets")
	if err != nil {
		return "<<>>"
	}
	return "<< " + quotedList(tickets.Values) + " >>"
}

// replyDomainComment documents the declared reply domains inside the model so a
// drifted `//tla:wire_reply` is visible next to the packets it describes.
func (u *ComposeUnit) replyDomainComment() string {
	ops := make([]string, 0, len(u.ReplyDomains))
	for op := range u.ReplyDomains {
		ops = append(ops, op)
	}
	sort.Strings(ops)
	parts := make([]string, 0, len(ops))
	for _, op := range ops {
		parts = append(parts, op+" in "+braceLiteral(u.ReplyDomains[op]))
	}
	return strings.Join(parts, ", ")
}

// renderConfig renders the TLC configuration: the cluster's safety invariants
// and its liveness property.
func (u *ComposeUnit) renderConfig() string {
	return "SPECIFICATION Spec\n" +
		"INVARIANTS\n" +
		"  TypeOK\n" +
		"  ClusterInv_InFlightClaimConsistent\n" +
		"PROPERTIES\n" +
		"  ClusterLive_NoLeakedClaimWhenIdle\n"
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
