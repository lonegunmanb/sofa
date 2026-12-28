package specgen_test

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

// composeFixturePath is the real M2b cluster declaration. Reading it instead of
// a copy keeps the test honest: renaming a wired Actor method breaks
// `go build ./contracts/...`, and editing the declaration here breaks the
// assertions below.
const composeFixturePath = "../../contracts/actors/merge_registry_compose.go"

// parseCompose parses the shipped cluster declaration.
func parseCompose(t *testing.T, path string) *specgen.ComposeUnit {
	t.Helper()
	unit, err := specgen.ParseComposeFile(path)
	if err != nil {
		t.Fatalf("ParseComposeFile(%s): %v", path, err)
	}
	return unit
}

// mutateCompose copies the cluster declaration into a temp file after applying
// one textual mutation, so a fail-closed rule can be exercised without editing
// the shipped declaration.
func mutateCompose(t *testing.T, old, new string) string {
	t.Helper()
	src, err := os.ReadFile(composeFixturePath)
	if err != nil {
		t.Fatalf("read %s: %v", composeFixturePath, err)
	}
	if !bytes.Contains(src, []byte(old)) {
		t.Fatalf("fixture no longer contains %q, so this mutation cannot be expressed", old)
	}
	dir := t.TempDir()
	// The participant specs are resolved relative to the compose file, so the
	// mutated copy needs them next to it. Cross-directory specs= entries are
	// flattened to their base names to match the copied participant files.
	unit, err := specgen.ParseComposeFile(composeFixturePath)
	if err != nil {
		t.Fatalf("ParseComposeFile(%s): %v", composeFixturePath, err)
	}
	for _, participant := range unit.Participants {
		spec, err := os.ReadFile(participant.Spec)
		if err != nil {
			t.Fatalf("read participant %s: %v", participant.Spec, err)
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(participant.Spec)), spec, 0o644); err != nil {
			t.Fatalf("copy participant %s: %v", participant.Spec, err)
		}
	}
	mutated := bytes.Replace(src, []byte(old), []byte(new), 1)
	for _, raw := range unit.Specs {
		if base := filepath.Base(raw); base != raw {
			mutated = bytes.Replace(mutated, []byte(raw), []byte(base), 1)
		}
	}
	path := filepath.Join(dir, "compose.go")
	if err := os.WriteFile(path, mutated, 0o644); err != nil {
		t.Fatalf("write mutated compose file: %v", err)
	}
	return path
}

func TestParseComposeFileReadsTypedInteractionGraph(t *testing.T) {
	unit := parseCompose(t, composeFixturePath)

	if unit.Name != "MergeRegistryCluster" {
		t.Fatalf("Name = %q, want MergeRegistryCluster", unit.Name)
	}
	if len(unit.Specs) != 2 {
		t.Fatalf("Specs = %v, want the merge and registry specs", unit.Specs)
	}
	if unit.ModelSets == nil || unit.ModelBounds == nil {
		t.Fatalf("model projection not parsed: sets=%v bounds=%v", unit.ModelSets, unit.ModelBounds)
	}

	wantWires := []specgen.ComposeWire{
		{Op: "ClaimSlot", CallerActor: "merge", Callee: "OnClaimSlot", CalleeActor: "reg", AllowTransientError: false},
		{Op: "ReleaseSlot", CallerActor: "merge", Callee: "OnReleaseSlot", CalleeActor: "reg", AllowTransientError: true},
		{Op: "ReportSuspect", CallerActor: "merge", Callee: "OnReportSuspect", CalleeActor: "reg", AllowTransientError: true},
	}
	if len(unit.Wires) != len(wantWires) {
		t.Fatalf("Wires = %+v, want %d edges", unit.Wires, len(wantWires))
	}
	for i, want := range wantWires {
		got := unit.Wires[i]
		if got.Op != want.Op || got.CallerActor != want.CallerActor || got.CalleeActor != want.CalleeActor {
			t.Fatalf("Wires[%d] = %+v, want op=%s callers=%s/%s", i, got, want.Op, want.CallerActor, want.CalleeActor)
		}
		if got.Callee != want.Callee {
			t.Fatalf("Wires[%d].Callee = %q, want %q", i, got.Callee, want.Callee)
		}
		if got.AllowTransientError != want.AllowTransientError {
			t.Fatalf("Wires[%d] (%s).AllowTransientError = %v, want %v", i, got.Op, got.AllowTransientError, want.AllowTransientError)
		}
	}

	if len(unit.Outboxes) != 1 {
		t.Fatalf("Outboxes = %+v, want the single REGISTRY_TO_OWNER consuming route", unit.Outboxes)
	}
	route := unit.Outboxes[0]
	if route.From != "ProcessRegistryActor" || route.Boundary != "REGISTRY_TO_OWNER" || route.To != "MergeActor" || route.Handler != "OnWorkerDead" {
		t.Fatalf("Outboxes[0] = %+v, want the OnWorkerDead consuming route", route)
	}

	var participants []string
	for _, participant := range unit.Participants {
		participants = append(participants, participant.Actor)
	}
	if len(participants) != 2 || participants[0] != "MergeActor" || participants[1] != "ProcessRegistryActor" {
		t.Fatalf("Participants = %v, want the two composed Actor types", participants)
	}

	if len(unit.TicketClaims) != 2 {
		t.Fatalf("TicketClaims = %+v, want both declared tickets paired", unit.TicketClaims)
	}
	for _, pair := range unit.TicketClaims {
		if pair.Ticket == "" || pair.Claim == "" {
			t.Fatalf("TicketClaims contains an unpairable entry: %+v", pair)
		}
	}
}

func TestGenerateComposeRendersDeterministicClusterModule(t *testing.T) {
	unit := parseCompose(t, composeFixturePath)

	tla, cfg, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	if len(tla) == 0 || len(cfg) == 0 {
		t.Fatal("GenerateCompose returned an empty artifact")
	}

	text := string(tla)
	if !strings.HasPrefix(text, "---- MODULE MergeRegistryCluster ----") {
		t.Fatalf("module header = %q", firstLine(text))
	}
	if !strings.HasSuffix(strings.TrimSpace(text), "====") {
		t.Fatal("module does not terminate with ====")
	}
	if strings.Contains(text, "%") {
		t.Fatal("generated module still contains an unsubstituted %PLACEHOLDER%")
	}

	for _, variable := range []string{
		"queue", "in_flight", "in_flight_claim", "pending_releases",
		"merge_outbox", "registry_outbox", "worker_status", "claim_held",
		"claim_worker", "rpc_inflight", "fault_budget", "quiet",
	} {
		if !strings.Contains(text, variable) {
			t.Fatalf("generated module does not declare the %q lane", variable)
		}
	}

	// Two-step in-flight RPC: requests and replies are distinct packets of the
	// same alphabet, so the registry can retire a worker between them.
	for _, want := range []string{
		"RPCRequestSet ==",
		`phase : {"REQ"}`,
		"RPCReplySet ==",
		`phase : {"RESP"}`,
		"RegistryGrantClaim(c, w) ==",
		"RegistrySaturateClaim(c, w) ==",
		"MergeLaunchAccepted(t, w) ==",
		"MergeLaunchRejected(t, w) ==",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("generated module is missing %q", want)
		}
	}

	// The outbox must be consumed head-of-line by OnWorkerDead on both the idle
	// and the in-flight branch, which is the M2b compensation the slice exists for.
	if strings.Count(text, "Head(registry_outbox)") < 2 {
		t.Fatal("generated module does not consume the registry outbox head-of-line in both branches")
	}
	if !strings.Contains(text, "MergeConsumeNoticeInFlight(c) ==") {
		t.Fatal("generated module does not model the in-flight death notice")
	}

	// ReleaseSlot is a transient edge, so the model must model the retry chain.
	if !strings.Contains(text, "MergeRetryPendingReleases(c, w) ==") {
		t.Fatal("generated module does not model the pending-release retry loop")
	}
	if !strings.Contains(text, "RegistryFailRelease(c, w) ==") || !strings.Contains(text, "fault_budget > 0") {
		t.Fatal("generated module does not model the bounded transient network failure")
	}

	// Ticket/claim pairing must come from the declaration, not from identifier equality.
	if !strings.Contains(text, `CASE t = "t1" -> "c1"`) || !strings.Contains(text, `t = "t2" -> "c2"`) {
		t.Fatal("generated module does not render the declared ticket/claim pairing")
	}

	again, _, err := specgen.GenerateCompose(parseCompose(t, composeFixturePath))
	if err != nil {
		t.Fatalf("second GenerateCompose: %v", err)
	}
	if !bytes.Equal(tla, again) {
		t.Fatal("GenerateCompose is not byte-stable across runs")
	}

	config := string(cfg)
	for _, want := range []string{
		"SPECIFICATION Spec",
		"INVARIANTS",
		"  TypeOK",
		"  ClusterInv_InFlightClaimConsistent",
		"PROPERTIES",
		"  ClusterLive_NoLeakedClaimWhenIdle",
	} {
		if !strings.Contains(config, want) {
			t.Fatalf("generated config is missing %q:\n%s", want, config)
		}
	}
	for _, invariant := range []string{"ClusterInv_InFlightClaimConsistent", "ClusterLive_NoLeakedClaimWhenIdle"} {
		if !strings.Contains(text, invariant+" ==") {
			t.Fatalf("generated module does not define %s", invariant)
		}
	}
}

func TestGenerateComposeFailsClosedOnDriftedDeclaration(t *testing.T) {
	cases := []struct {
		name    string
		old     string
		new     string
		wantErr string
	}{
		{
			name:    "missing reply domain",
			old:     "//tla:wire_reply ReleaseSlot = {Freed, Failed}\n",
			new:     "",
			wantErr: "//tla:wire_reply is missing the ReleaseSlot reply domain",
		},
		{
			name:    "reply domain lost the transient reply",
			old:     "//tla:wire_reply ReleaseSlot = {Freed, Failed}",
			new:     "//tla:wire_reply ReleaseSlot = {Freed}",
			wantErr: `"Failed"`,
		},
		{
			name:    "missing wire",
			old:     "	actorspec.WireRPC(c, merge.ReleaseClaim, reg.OnReleaseSlot, actorspec.AllowTransientError(true))\n",
			new:     "",
			wantErr: "actorspec.WireRPC is missing the ReleaseSlot edge",
		},
		{
			name:    "extra wire",
			old:     "	actorspec.WireOutbox(c,",
			new:     "	actorspec.WireRPC(c, merge.LaunchWorker, reg.OnRetireWorker)\n	actorspec.WireOutbox(c,",
			wantErr: "the cluster model does not describe",
		},
		{
			name:    "missing ticket pairing",
			old:     `return actorspec.TicketClaim(ticket, "t1", "c1", "t2", "c2")`,
			new:     `return ticket`,
			wantErr: "actorspec.TicketClaim is missing",
		},
		{
			name:    "drifted outbox boundary",
			old:     `"REGISTRY_TO_OWNER"`,
			new:     `"REGISTRY_TO_MERGE"`,
			wantErr: "actorspec.WireOutbox must be",
		},
		{
			name:    "missing queue bound",
			old:     "//tla:bound MaxQueue = 2\n",
			new:     "",
			wantErr: "//tla:bound MaxQueue is required by the cluster model",
		},
		{
			name:    "queue bound cannot hold the tickets",
			old:     "//tla:bound MaxQueue = 2",
			new:     "//tla:bound MaxQueue = 1",
			wantErr: "cannot hold the 2 declared tickets",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := mutateCompose(t, tc.old, tc.new)
			_, err := specgen.ParseComposeFile(path)
			if err == nil {
				t.Fatal("ParseComposeFile accepted a drifted cluster declaration")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.wantErr)
			}
		})
	}
}

func TestParseComposeFileRejectsNonComposeDeclaration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plain.go")
	if err := os.WriteFile(path, []byte("package plain\n\n// Nothing to compose.\nvar _ = 1\n"), 0o644); err != nil {
		t.Fatalf("write plain file: %v", err)
	}
	if _, err := specgen.ParseComposeFile(path); err == nil || !strings.Contains(err.Error(), "no //sofa:compose directive") {
		t.Fatalf("error = %v, want the missing directive to be reported", err)
	}
}

// firstLine returns the first line of s for readable assertions.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// clusterActionHeader splits a rendered module into its top-level operator
// definitions, which is how the completeness gate below recovers one action body
// at a time without duplicating the template.
var clusterActionHeader = regexp.MustCompile(`(?m)^([A-Za-z_][A-Za-z0-9_]*)(?:\([^)\n]*\))? ==`)

// clusterAssignment matches an update of a primed variable ("lane' = ...") on its
// own bullet, including the indented continuation bullets of a multi-line guard.
var clusterAssignment = regexp.MustCompile(`(?m)^\s*(?:/\\\s*)?([A-Za-z_][A-Za-z0-9_]*)' =`)

// clusterUnchanged matches the UNCHANGED list, which may wrap across lines.
var clusterUnchanged = regexp.MustCompile(`(?s)UNCHANGED <<(.*?)>>`)

// clusterTuple matches the "<<...>>" tuple that begins the vars definition.
var clusterTuple = regexp.MustCompile(`(?s)<<(.*?)>>`)

// clusterActionBody returns the source of one named operator.
func clusterActionBody(t *testing.T, module, name string) string {
	t.Helper()
	matches := clusterActionHeader.FindAllStringSubmatchIndex(module, -1)
	for i, match := range matches {
		if module[match[2]:match[3]] != name {
			continue
		}
		end := len(module)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		return module[match[1]:end]
	}
	t.Fatalf("module does not define %s", name)
	return ""
}

// TestGenerateComposeConstrainsEveryVariableInEveryAction is the static stand-in
// for the lane check TLC performs: an action that neither writes a variable nor
// lists it in UNCHANGED leaves that lane unconstrained, which TLC reports as a
// missing transition (or, worse, as an unbounded state space) rather than as a
// proof. Keeping the check in Tier 1 means a template edit cannot introduce that
// class of bug on a host where the pinned jar cannot run.
func TestGenerateComposeConstrainsEveryVariableInEveryAction(t *testing.T) {
	tla, _, err := specgen.GenerateCompose(parseCompose(t, composeFixturePath))
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	module := string(tla)

	variables := map[string]bool{}
	tuple := clusterTuple.FindStringSubmatch(clusterActionBody(t, module, "vars"))
	if tuple == nil {
		t.Fatal("vars does not begin with a <<...>> tuple")
	}
	for _, match := range [][]string{tuple} {
		for _, name := range strings.Split(match[1], ",") {
			if name = strings.TrimSpace(name); name != "" {
				variables[name] = true
			}
		}
	}
	if len(variables) != 12 {
		t.Fatalf("vars declares %d lanes, want the 12 documented ones: %v", len(variables), variables)
	}

	// Next is the action alphabet; every member must be listed exactly once.
	var actions []string
	for _, line := range strings.Split(clusterActionBody(t, module, "Next"), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, `\/`) {
			continue
		}
		// The action name is the operator applied after the last quantifier
		// separator, e.g. "\/ \E c \in Claims, w \in Workers : RegistryGrantClaim(c, w)".
		call := strings.TrimSpace(strings.TrimPrefix(trimmed, `\/`))
		if i := strings.LastIndex(call, ":"); i >= 0 {
			call = strings.TrimSpace(call[i+1:])
		}
		if i := strings.Index(call, "("); i >= 0 {
			call = call[:i]
		}
		actions = append(actions, strings.TrimSpace(call))
	}
	if len(actions) != 21 {
		t.Fatalf("Next enumerates %d actions, want 21: %v", len(actions), actions)
	}

	for _, action := range actions {
		body := clusterActionBody(t, module, action)
		constrained := map[string]bool{}
		for _, match := range clusterAssignment.FindAllStringSubmatch(body, -1) {
			constrained[match[1]] = true
		}
		for _, match := range clusterUnchanged.FindAllStringSubmatch(body, -1) {
			for _, name := range strings.Split(match[1], ",") {
				if name = strings.TrimSpace(name); name != "" {
					constrained[name] = true
				}
			}
		}
		for variable := range variables {
			if !constrained[variable] {
				t.Fatalf("%s leaves %q unconstrained: it neither updates the lane nor lists it in UNCHANGED", action, variable)
			}
		}
	}

	// Fairness must cover the whole alphabet too, otherwise a transport action
	// could starve the release chain and falsify the liveness property for the
	// wrong reason.
	spec := clusterActionBody(t, module, "Spec")
	if got := strings.Count(spec, "WF_vars("); got != len(actions) {
		t.Fatalf("Spec declares %d WF_vars clauses, want one per action (%d)", got, len(actions))
	}
	for _, action := range actions {
		if !strings.Contains(spec, action+")") && !strings.Contains(spec, action+"(") {
			t.Fatalf("Spec has no fairness clause for %s", action)
		}
	}
}

// TestGenerateComposeGatesSingleFlightOverEveryClaimPacket pins the single-flight
// claim handshake. A ClaimSlot exchange is two packets: a request stays a request
// only until the registry turns it into a reply, and the reply stays on the wire
// until the owner consumes it. A gate (or invariant) that counted requests only
// would therefore stop counting at exactly the moment the handshake is still
// open, so a second request could be dispatched while the first reply is
// outstanding. Both the gate and the invariant must quantify over every
// ClaimSlot packet, in either phase.
func TestGenerateComposeGatesSingleFlightOverEveryClaimPacket(t *testing.T) {
	tla, _, err := specgen.GenerateCompose(parseCompose(t, composeFixturePath))
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	module := string(tla)

	if strings.Contains(module, "ClaimRequests") {
		t.Fatal("the model still uses the request-only ClaimRequests view; the handshake must be counted in both phases")
	}

	// The view itself must not filter on the phase: that filter is the defect.
	handshakes := clusterActionBody(t, module, "ClaimHandshakes")
	if !strings.Contains(handshakes, `q.op = "ClaimSlot"`) {
		t.Fatalf("ClaimHandshakes does not select the ClaimSlot packets: %s", handshakes)
	}
	if strings.Contains(handshakes, "phase") {
		t.Fatalf("ClaimHandshakes must include unconsumed replies, but it filters on the packet phase: %s", handshakes)
	}

	// The dispatch gate must be the all-phase view, not a request-only predicate.
	dispatch := clusterActionBody(t, module, "MergeTryDispatch")
	if !strings.Contains(dispatch, "ClaimHandshakes = {}") {
		t.Fatalf("MergeTryDispatch is not gated on an empty claim handshake set: %s", dispatch)
	}

	// And the invariant must state the contract's "at most one handshake".
	invariant := clusterActionBody(t, module, "ClusterInv_InFlightClaimConsistent")
	if !strings.Contains(invariant, "Cardinality(ClaimHandshakes) <= 1") {
		t.Fatalf("the invariant does not bound the whole handshake to one packet: %s", invariant)
	}

	// Single-flight is only true if MergeTryDispatch is the sole producer of a
	// ClaimSlot request: any second producer would bypass the gate entirely.
	producers := 0
	for _, action := range clusterActionNames(t, module) {
		if strings.Contains(clusterActionBody(t, module, action), `RPCRequest("ClaimSlot"`) {
			producers++
			if action != "MergeTryDispatch" && action != "RegistryGrantClaim" && action != "RegistrySaturateClaim" {
				t.Fatalf("%s introduces a ClaimSlot request outside the single-flight gate", action)
			}
		}
	}
	if producers != 3 {
		t.Fatalf("found %d ClaimSlot packet producers, want the dispatcher plus the two registry transitions", producers)
	}

	// The two registry transitions answer a request in place, so they must not
	// change how many handshake packets are on the wire.
	for _, action := range []string{"RegistryGrantClaim", "RegistrySaturateClaim"} {
		body := clusterActionBody(t, module, action)
		if !strings.Contains(body, `\ {RPCRequest("ClaimSlot"`) || !strings.Contains(body, `\cup {RPCReply("ClaimSlot"`) {
			t.Fatalf("%s must replace the ClaimSlot request with its reply: %s", action, body)
		}
	}
}

// clusterActionNames lists the operators enumerated by Next, in order.
func clusterActionNames(t *testing.T, module string) []string {
	t.Helper()
	var actions []string
	for _, line := range strings.Split(clusterActionBody(t, module, "Next"), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, `\/`) {
			continue
		}
		call := strings.TrimSpace(strings.TrimPrefix(trimmed, `\/`))
		if i := strings.LastIndex(call, ":"); i >= 0 {
			call = strings.TrimSpace(call[i+1:])
		}
		if i := strings.Index(call, "("); i >= 0 {
			call = call[:i]
		}
		actions = append(actions, strings.TrimSpace(call))
	}
	return actions
}
