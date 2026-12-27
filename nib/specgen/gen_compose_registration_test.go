package specgen_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

type stage282Edge = specgen.ComposeEdge
type stage282PatternSpec = specgen.ComposePatternSpec

var stage282Register = specgen.RegisterComposePattern

var stage282Patterns atomic.Uint64

func stage282Pattern() specgen.ComposePattern {
	return specgen.ComposePattern(fmt.Sprintf("slice282_test_%d", stage282Patterns.Add(1)))
}

func TestRegisterComposePattern_Stage282ParallelThreeActorIsolation(t *testing.T) {
	t.Parallel()
	for _, label := range []string{"EastMarker", "WestMarker", "SouthMarker", "NorthMarker"} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			pattern := stage282Pattern()
			path := stage282ThreeActorFile(t, pattern, true, "")
			stage282CheckUnregistered(t, path, pattern)
			spec := stage282TriadSpec(label)
			if err := stage282Register(pattern, spec); err != nil {
				t.Fatalf("RegisterComposePattern(%s): %v", pattern, err)
			}
			stage282MutateSpec(spec)
			if err := stage282Register(pattern, stage282TriadSpec("ReplacementMarker")); err == nil {
				t.Fatal("duplicate custom pattern registration succeeded")
			}
			stage282CheckTriad(t, path, pattern, label)
			_, tla, cfg, err := stage282GenerateFile(stage282ThreeActorFile(t, pattern, false, ""))
			stage282RejectCompose(t, tla, cfg, err, "participant")
		})
	}
}

func stage282TriadSpec(label string) stage282PatternSpec {
	return stage282PatternSpec{
		Template: `---- MODULE %MODULE% ----
%DIRECTIVES%
` + label + ` == TRUE
Init == TRUE
Next == FALSE
Spec == Init
====
`,
		ParticipantCount: 3,
		RequiredOps:      []string{"Notify"}, AllowedOps: []string{"Notify"},
		RequiredDirections: map[string]stage282Edge{"Notify": {From: "OrderOwnerActor", To: "IndexActor"}},
		TransientPolicy:    map[string]bool{"Notify": true},
		RequiredReplies:    map[string][]string{"Notify": {"Applied"}},
		RequiredSets:       []string{"Routes"}, ExactSets: map[string][]string{"Routes": {"r1"}},
		RequiredBounds: []string{"MaxHops"},
		RequiredOutbox: &specgen.ComposeOutbox{From: "IndexActor", Boundary: "INDEX_TO_OWNER", To: "OrderOwnerActor", Handler: "OnIndexed"},
		ExactOutbox:    true, Invariants: []string{label},
	}
}

func stage282MutateSpec(spec stage282PatternSpec) {
	spec.RequiredOps[0] = "WrongOp"
	spec.AllowedOps[0] = "WrongOp"
	spec.RequiredDirections["Notify"] = stage282Edge{From: "AuditActor", To: "IndexActor"}
	spec.TransientPolicy["Notify"] = false
	spec.RequiredReplies["Notify"][0] = "WrongReply"
	spec.RequiredSets[0] = "WrongSet"
	spec.ExactSets["Routes"][0] = "wrong_route"
	spec.RequiredBounds[0] = "WrongBound"
	spec.RequiredOutbox.To = "AuditActor"
	spec.Invariants[0] = "WrongInvariant"
}

func stage282CheckUnregistered(t *testing.T, path string, pattern specgen.ComposePattern) {
	t.Helper()
	_, tla, cfg, err := stage282GenerateFile(path)
	stage282RejectCompose(t, tla, cfg, err, string(pattern))
}

func stage282CheckTriad(t *testing.T, path string, pattern specgen.ComposePattern, label string) {
	t.Helper()
	unit, tla, cfg, err := stage282GenerateFile(path)
	if err != nil {
		t.Fatalf("generate registered pattern %s: %v", pattern, err)
	}
	stage282AssertTriad(t, unit, tla, cfg, pattern, label)
}

func stage282AssertTriad(t *testing.T, unit *specgen.ComposeUnit, tla, cfg []byte, pattern specgen.ComposePattern, label string) *specgen.ComposeTopology {
	t.Helper()
	topo, err := unit.Topology()
	if err != nil {
		t.Fatalf("Topology(%s): %v", pattern, err)
	}
	var actors []string
	for _, participant := range topo.Participants {
		actors = append(actors, participant.Actor)
	}
	if topo.Pattern != pattern || !slices.Equal(actors, []string{"OrderOwnerActor", "IndexActor", "AuditActor"}) {
		t.Fatalf("registered topology lost its pattern or participant order: %+v", topo)
	}
	wantTLA := "---- MODULE CustomTriad ----\nRoutes == {\"r1\"}\n\nMaxHops == 2\n"
	if !strings.HasPrefix(string(tla), wantTLA) || strings.ContainsRune(string(tla), '%') {
		t.Errorf("wrong module projection: %s", tla)
	}
	if !strings.Contains(string(tla), label+" == TRUE") || string(cfg) != "SPECIFICATION Spec\nINVARIANTS\n  "+label+"\n" {
		t.Errorf("pattern %s lost its isolated template or invariant: TLA=%s CFG=%s", pattern, tla, cfg)
	}
	assertByteStable(t, unit, tla, cfg)
	return topo
}

func TestRegisterComposePattern_Stage282RejectsInvalidRegistration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reason string
		edit         func(*stage282PatternSpec, *specgen.ComposePattern)
	}{
		{"builtin overwrite", "built-in names cannot be overwritten", func(_ *stage282PatternSpec, p *specgen.ComposePattern) { *p = "task_registry" }},
		{"owner builtin overwrite", "owner_registry cannot be overwritten", func(_ *stage282PatternSpec, p *specgen.ComposePattern) { *p = "owner_registry" }},
		{"invalid name", "names must match the pattern identifier grammar", func(_ *stage282PatternSpec, p *specgen.ComposePattern) { *p = "9-invalid" }},
		{"empty template", "templates cannot be empty", func(s *stage282PatternSpec, _ *specgen.ComposePattern) { s.Template = "" }},
		{"invalid clock", "clock policy must be a defined value", func(s *stage282PatternSpec, _ *specgen.ComposePattern) { s.ClockPolicy = 99 }},
		{"required op not allowed", "RequiredOps must be a subset of AllowedOps", func(s *stage282PatternSpec, _ *specgen.ComposePattern) {
			s.AllowedOps = []string{"Other"}
			s.RequiredDirections["Other"] = s.RequiredDirections["Notify"]
		}},
		{"missing direction", "every AllowedOps entry requires a direction", func(s *stage282PatternSpec, _ *specgen.ComposePattern) { s.AllowedOps = append(s.AllowedOps, "Other") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pattern, spec := stage282Pattern(), stage282TriadSpec("ValidMarker")
			validPattern := pattern
			tc.edit(&spec, &pattern)
			err := stage282Register(pattern, spec)
			if err == nil {
				t.Fatalf("RegisterComposePattern(%q) accepted %s", pattern, tc.name)
			}
			if pattern == validPattern {
				path := stage282ThreeActorFile(t, pattern, true, "")
				stage282CheckUnregistered(t, path, pattern)
				if err := stage282Register(pattern, stage282TriadSpec("ValidMarker")); err != nil {
					t.Fatalf("register corrected definition under the rejected name: %v", err)
				}
				stage282CheckTriad(t, path, pattern, "ValidMarker")
			}
			if pattern == "task_registry" {
				old := parseFixtureCompose(t, taskRegistryFixtureDir, taskRegistryCompose)
				if _, _, err := specgen.GenerateCompose(old); err != nil {
					t.Fatalf("built-in pattern was corrupted: %v", err)
				}
			}
		})
	}
}

func TestRegisterComposePattern_Stage282OwnerResolution(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, owner        string
		optional           stage282Edge
		errContext, reason string
		diagnostic         string
	}{
		{name: "ambiguous", errContext: "owner", reason: "$owner rejects multiple candidates", diagnostic: `(?i)ambig|multiple .*candidates|(?:got|found) (?:2|two)\b`},
		{name: "later explicit owner", owner: "AuditActor", reason: "$owner honors a later explicit candidate for RPC and outbox routes"},
		{name: "no candidates", optional: stage282Edge{From: "OrderOwnerActor", To: "AuditActor"}, errContext: "owner",
			reason:     "$owner rejects zero candidates when all participants are fixed peers",
			diagnostic: `(?i)\b(?:no|zero|0)(?:[ -]+[a-z]+){0,3}[ -]+(?:candidates?|participants?|owners?)\b|\bcandidates?\b.*\b(?:zero|0)\b`},
		{name: "missing unwired fixed peer", owner: "AuditActor", optional: stage282Edge{From: "$owner", To: "MetricsActor"}, errContext: "MetricsActor",
			reason: "$owner rejects a missing fixed peer referenced only by an unwired optional direction", diagnostic: `(?i)\bfixed[ -](?:peer|participant)\b`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const label = "ResolvedMarker"
			pattern := stage282Pattern()
			path := stage282ThreeActorFile(t, pattern, true, tc.owner)
			spec := stage282TriadSpec(label)
			spec.RequiredDirections["Notify"] = stage282Edge{From: "$owner", To: "IndexActor"}
			spec.RequiredOutbox.To = "$owner"
			spec.AllowedOps = nil // Omission must default to RequiredOps.
			if tc.optional != (stage282Edge{}) {
				spec.AllowedOps = []string{"Notify", "Observe"}
				spec.RequiredDirections["Observe"] = tc.optional
			}
			regErr := stage282Register(pattern, spec)
			unit, tla, cfg, resolveErr := stage282GenerateFile(path)
			if regErr != nil {
				t.Fatalf("register pattern with owner role (%s): %v", tc.reason, regErr)
			}
			if tc.errContext != "" {
				stage282RejectCompose(t, tla, cfg, resolveErr, tc.errContext)
				if !regexp.MustCompile(tc.diagnostic).MatchString(resolveErr.Error()) {
					t.Errorf("want %s diagnostic, got %v", tc.name, resolveErr)
				}
				return
			}
			if resolveErr != nil {
				t.Fatalf("generate with AuditActor as explicit owner (%s): %v", tc.reason, resolveErr)
			}
			topo := stage282AssertTriad(t, unit, tla, cfg, pattern, label)
			want := []specgen.ComposeChannel{
				{Kind: specgen.ComposeChannelRPC, From: "AuditActor", To: "IndexActor", Op: "Notify", AllowTransientError: true},
				{Kind: specgen.ComposeChannelOutbox, From: "IndexActor", To: "AuditActor", Op: "OnIndexed", Boundary: "INDEX_TO_OWNER"},
			}
			if len(topo.Channels) != len(want) || !slices.Contains(topo.Channels, want[0]) || !slices.Contains(topo.Channels, want[1]) {
				t.Errorf("explicit owner routes = %+v, want %+v", topo.Channels, want)
			}
		})
	}
}

func stage282ThreeActorFile(t *testing.T, pattern specgen.ComposePattern, includeAudit bool, explicitOwner string) string {
	t.Helper()
	dir := t.TempDir()
	specs, param := "order.go,index.go", ""
	if includeAudit {
		specs += ",audit.go"
		param = ", audit AuditActor"
	}
	ownerDirective, caller, outboxTo := "", "order", "OrderOwnerActor"
	if explicitOwner != "" {
		if !includeAudit || explicitOwner != "AuditActor" {
			t.Fatalf("unsupported explicit owner in triad fixture: %q", explicitOwner)
		}
		ownerDirective, caller, outboxTo = " owner="+explicitOwner, "audit", explicitOwner
	}
	for file, actor := range map[string]string{"order.go": "OrderOwnerActor", "index.go": "IndexActor", "audit.go": "AuditActor"} {
		body := "package fixture\n\n//sofa:actor type=" + actor + "\ntype " + actor + " struct{}\n"
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", file, err)
		}
	}
	body := fmt.Sprintf(`package fixture

//sofa:compose name=CustomTriad pattern=%s specs=%s%s
//tla:model_set Routes = {r1}
//tla:bound MaxHops = 2
//tla:wire_reply Notify = {Applied}
func compose(c *actorspec.ClusterCtx, order OrderOwnerActor, index IndexActor%s) {
    actorspec.WireRPC(c, %s.Notify, index.OnNotify, actorspec.AllowTransientError(true))
    actorspec.WireOutbox(c, "IndexActor", "INDEX_TO_OWNER", %q, "OnIndexed")
}
`, pattern, specs, ownerDirective, param, caller, outboxTo)
	path := filepath.Join(dir, "custom_compose.go")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write compose fixture: %v", err)
	}
	return path
}

func TestRegisterComposePattern_Stage282ConcurrentDuplicate(t *testing.T) {
	t.Parallel()
	pattern := stage282Pattern()
	path := stage282ThreeActorFile(t, pattern, true, "")
	stage282CheckUnregistered(t, path, pattern)
	type registration struct {
		label string
		err   error
	}
	start, results := make(chan struct{}), make(chan registration, 2)
	for _, label := range []string{"FirstMarker", "SecondMarker"} {
		go func() {
			spec := stage282TriadSpec(label)
			<-start
			results <- registration{label, stage282Register(pattern, spec)}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if (first.err == nil) == (second.err == nil) {
		t.Fatalf("expected exactly one registration to win: %v, %v", first.err, second.err)
	}
	winner := first
	if winner.err != nil {
		winner = second
	}
	stage282CheckTriad(t, path, pattern, winner.label)
}

func stage282MinimalUnit(pattern specgen.ComposePattern, name string) *specgen.ComposeUnit {
	return &specgen.ComposeUnit{
		Name:         name,
		Pattern:      string(pattern),
		Participants: []specgen.ComposeParticipant{{Actor: "OrdersActor"}, {Actor: "IndexActor"}},
	}
}

func TestRegisterComposePattern_Stage282VariableDeclarationShadows(t *testing.T) {
	t.Parallel()
	const variableTemplate = "---- MODULE %MODULE% ----\nVARIABLE %OWNER_OUTBOX%\n%DIRECTIVES%\nInit == %OWNER_OUTBOX% = <<>>\nSpec == Init\n====\n"
	t.Run("projection bound", func(t *testing.T) {
		t.Parallel()
		pattern := stage282Pattern()
		spec := stage282PatternSpec{Template: variableTemplate, OwnerOutbox: "orders_outbox"}
		if err := stage282Register(pattern, spec); err != nil {
			t.Fatalf("register variable template: %v", err)
		}
		unit := stage282MinimalUnit(pattern, "Orders")
		unit.ModelBounds = []specgen.ModelBoundIR{{Name: "orders_outbox", Value: 1}}
		tla, cfg, err := specgen.GenerateCompose(unit)
		stage282RejectCompose(t, tla, cfg, err, "orders_outbox")
	})
	t.Run("projection model set", func(t *testing.T) {
		t.Parallel()
		pattern := stage282Pattern()
		spec := stage282PatternSpec{Template: variableTemplate, OwnerOutbox: "orders_outbox"}
		if err := stage282Register(pattern, spec); err != nil {
			t.Fatalf("register variable template: %v", err)
		}
		unit := stage282MinimalUnit(pattern, "Orders")
		unit.ModelSets = []specgen.ModelSetIR{{Name: "orders_outbox", Values: []string{"a"}}}
		tla, cfg, err := specgen.GenerateCompose(unit)
		stage282RejectCompose(t, tla, cfg, err, "orders_outbox")
	})
	t.Run("clock collision and distinct name", func(t *testing.T) {
		t.Parallel()
		pattern := stage282Pattern()
		spec := stage282PatternSpec{
			Template:    "---- MODULE %MODULE% ----\nVARIABLES %OWNER_OUTBOX%, %CLOCK_NAME%\nInit == %OWNER_OUTBOX% = <<>> /\\ %CLOCK_NAME% = 0\nSpec == Init\n====\n",
			OwnerOutbox: "orders_outbox",
			ClockPolicy: specgen.ComposeClockRequired,
		}
		if err := stage282Register(pattern, spec); err != nil {
			t.Fatalf("register clock template: %v", err)
		}
		unit := stage282MinimalUnit(pattern, "Orders")
		unit.Clock = &specgen.ComposeClock{Name: "orders_outbox", Max: "1"}
		tla, cfg, err := specgen.GenerateCompose(unit)
		stage282RejectCompose(t, tla, cfg, err, "orders_outbox")
		unit.Clock = &specgen.ComposeClock{Name: "logical_clock", Max: "1"}
		tla, cfg, err = specgen.GenerateCompose(unit)
		if err != nil {
			t.Fatalf("distinct clock name: %v", err)
		}
		if !strings.Contains(string(tla), "VARIABLES orders_outbox, logical_clock") || len(cfg) == 0 {
			t.Errorf("distinct clock name rendered unexpected module: %s", tla)
		}
	})
}

func TestRegisterComposePattern_Stage282CommentedVariableDoesNotShadow(t *testing.T) {
	t.Parallel()
	const commentedTemplate = `---- MODULE %MODULE% ----
(* Before moving the retry limit into a projection bound:
VARIABLE RetryLimit
*)
%DIRECTIVES%
Init == RetryLimit = 3
Spec == Init
====
`
	const activeTemplate = `---- MODULE %MODULE% ----
VARIABLE RetryLimit
%DIRECTIVES%
Init == RetryLimit = 3
Spec == Init
====
`
	t.Run("commented declaration", func(t *testing.T) {
		t.Parallel()
		pattern := stage282Pattern()
		if err := stage282Register(pattern, stage282PatternSpec{Template: commentedTemplate}); err != nil {
			t.Fatalf("register commented variable template: %v", err)
		}
		unit := stage282MinimalUnit(pattern, "RetryCluster")
		unit.ModelBounds = []specgen.ModelBoundIR{{Name: "RetryLimit", Value: 3}}
		tla, cfg, err := specgen.GenerateCompose(unit)
		if err != nil {
			t.Fatalf("generate commented variable template: %v", err)
		}
		if !strings.Contains(string(tla), "RetryLimit == 3") || len(cfg) == 0 {
			t.Errorf("commented variable shadowed bound: tla=%s cfg=%d", tla, len(cfg))
		}
	})
	t.Run("active declaration", func(t *testing.T) {
		t.Parallel()
		pattern := stage282Pattern()
		if err := stage282Register(pattern, stage282PatternSpec{Template: activeTemplate}); err != nil {
			t.Fatalf("register active variable template: %v", err)
		}
		unit := stage282MinimalUnit(pattern, "RetryCluster")
		unit.ModelBounds = []specgen.ModelBoundIR{{Name: "RetryLimit", Value: 3}}
		tla, cfg, err := specgen.GenerateCompose(unit)
		stage282RejectCompose(t, tla, cfg, err, "RetryLimit")
	})
	t.Run("nested and line comments", func(t *testing.T) {
		t.Parallel()
		const template = `---- MODULE %MODULE% ----
\* VARIABLE RetryLimit
(* outer
   (* inner
   VARIABLE RetryLimit
   *)
   VARIABLE RetryLimit
*)
%DIRECTIVES%
Init == RetryLimit = 3
Spec == Init
====
`
		pattern := stage282Pattern()
		if err := stage282Register(pattern, stage282PatternSpec{Template: template}); err != nil {
			t.Fatalf("register nested comment template: %v", err)
		}
		unit := stage282MinimalUnit(pattern, "RetryCluster")
		unit.ModelBounds = []specgen.ModelBoundIR{{Name: "RetryLimit", Value: 3}}
		tla, cfg, err := specgen.GenerateCompose(unit)
		if err != nil {
			t.Fatalf("generate nested comment template: %v", err)
		}
		if !strings.Contains(string(tla), "RetryLimit == 3") || len(cfg) == 0 {
			t.Errorf("nested/line comments shadowed bound: tla=%s cfg=%d", tla, len(cfg))
		}
	})
	t.Run("quoted comment delimiters do not hide active declaration", func(t *testing.T) {
		t.Parallel()
		const template = `---- MODULE %MODULE% ----
Marker == "(*"
VARIABLE RetryLimit
Marker2 == "*)"
%DIRECTIVES%
Init == RetryLimit = 3
Spec == Init
====
`
		pattern := stage282Pattern()
		if err := stage282Register(pattern, stage282PatternSpec{Template: template}); err != nil {
			t.Fatalf("register quoted delimiter template: %v", err)
		}
		unit := stage282MinimalUnit(pattern, "RetryCluster")
		unit.ModelBounds = []specgen.ModelBoundIR{{Name: "RetryLimit", Value: 3}}
		tla, cfg, err := specgen.GenerateCompose(unit)
		stage282RejectCompose(t, tla, cfg, err, "RetryLimit")
	})
}

func TestRegisterComposePattern_Stage282RejectsUnsupportedPlaceholder(t *testing.T) {
	t.Parallel()
	pattern := stage282Pattern()
	spec := stage282PatternSpec{
		Template: "---- MODULE %MODULE% ----\nInit == %OWNER_PRFIX%Ready\nSpec == Init\n====\n",
	}
	err := stage282Register(pattern, spec)
	if err == nil || !strings.Contains(err.Error(), "%OWNER_PRFIX%") {
		t.Fatalf("unsupported placeholder registration error = %v, want %%OWNER_PRFIX%%", err)
	}
	unit := stage282MinimalUnit(pattern, "Orders")
	tla, cfg, genErr := specgen.GenerateCompose(unit)
	if genErr == nil {
		t.Fatal("generation succeeded for an unregistered placeholder pattern")
	}
	if len(tla) != 0 || len(cfg) != 0 {
		t.Errorf("rejected placeholder emitted %d TLA and %d CFG bytes", len(tla), len(cfg))
	}
}

func TestRegisterComposePattern_Stage282RendersKnownPlaceholders(t *testing.T) {
	t.Parallel()
	pattern := stage282Pattern()
	spec := stage282PatternSpec{
		Template: "---- MODULE %MODULE% ----\n%DIRECTIVES%\nMarker == TRUE\nInit == TRUE\nSpec == Init\n====\n",
	}
	if err := stage282Register(pattern, spec); err != nil {
		t.Fatalf("register known placeholder template: %v", err)
	}
	unit := stage282MinimalUnit(pattern, "KnownPlaceholder")
	unit.ModelBounds = []specgen.ModelBoundIR{{Name: "MaxSteps", Value: 3}}
	tla, cfg, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("generate known placeholders: %v", err)
	}
	if !strings.Contains(string(tla), "---- MODULE KnownPlaceholder ----") || !strings.Contains(string(tla), "MaxSteps == 3") {
		t.Errorf("known placeholders did not render: %s", tla)
	}
	if strings.ContainsRune(string(tla), '%') || len(cfg) == 0 {
		t.Errorf("rendered module kept a placeholder or lost its cfg: %s", tla)
	}
}

func TestRegisterComposePattern_Stage282OwnerActorMembership(t *testing.T) {
	t.Parallel()
	const ownerTemplate = "---- MODULE %MODULE% ----\n\\* Protocol owner: %OWNER_ACTOR%\nInit == TRUE\nSpec == Init\n====\n"
	pattern := stage282Pattern()
	spec := stage282PatternSpec{Template: ownerTemplate, OwnerActorDefault: "OrdersActor"}
	if err := stage282Register(pattern, spec); err != nil {
		t.Fatalf("register owner actor template: %v", err)
	}
	for _, tc := range []struct{ name, owner string }{
		{"omitted uses default", ""},
		{"explicit declared participant", "OrdersActor"},
	} {
		unit := stage282MinimalUnit(pattern, "Orders")
		unit.Owner = tc.owner
		tla, cfg, err := specgen.GenerateCompose(unit)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !strings.Contains(string(tla), "OrdersActor") || len(cfg) == 0 {
			t.Errorf("%s: module did not name OrdersActor: %s", tc.name, tla)
		}
	}
	unit := stage282MinimalUnit(pattern, "Orders")
	unit.Owner = "UnknownActor"
	tla, cfg, err := specgen.GenerateCompose(unit)
	stage282RejectCompose(t, tla, cfg, err, "UnknownActor")

	badDefaultPattern := stage282Pattern()
	badDefaultSpec := stage282PatternSpec{Template: ownerTemplate, OwnerActorDefault: "UnknownActor"}
	if err := stage282Register(badDefaultPattern, badDefaultSpec); err != nil {
		t.Fatalf("register bad default template: %v", err)
	}
	unit = stage282MinimalUnit(badDefaultPattern, "Orders")
	tla, cfg, err = specgen.GenerateCompose(unit)
	stage282RejectCompose(t, tla, cfg, err, "UnknownActor")
}

func TestRegisterComposePattern_Stage282OptionalReplyDomain(t *testing.T) {
	t.Parallel()
	pattern := stage282Pattern()
	spec := stage282PatternSpec{
		Template:   "---- MODULE %MODULE% ----\n%DIRECTIVES%\nReplies == %REPLY_VALUES%\nInit == TRUE\nSpec == Init\n====\n",
		AllowedOps: []string{"Refresh"},
		RequiredDirections: map[string]stage282Edge{
			"Refresh": {From: "OrdersActor", To: "IndexActor"},
		},
		TransientPolicy: map[string]bool{"Refresh": false},
		RequiredReplies: map[string][]string{"Refresh": {"Applied"}},
	}
	if err := stage282Register(pattern, spec); err != nil {
		t.Fatalf("register optional reply pattern: %v", err)
	}
	unit := stage282MinimalUnit(pattern, "Orders")
	tla, cfg, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("unwired optional RPC: %v", err)
	}
	if !strings.Contains(string(tla), `Replies == {"none"}`) || len(cfg) == 0 {
		t.Errorf("unwired optional RPC rendered unexpected replies: %s", tla)
	}
	unit = stage282MinimalUnit(pattern, "Orders")
	unit.Wires = []specgen.ComposeWire{{Op: "Refresh", CallerParticipant: "OrdersActor", CalleeParticipant: "IndexActor"}}
	tla, cfg, err = specgen.GenerateCompose(unit)
	stage282RejectCompose(t, tla, cfg, err, "Refresh")
	unit = stage282MinimalUnit(pattern, "Orders")
	unit.Wires = []specgen.ComposeWire{{Op: "Refresh", CallerParticipant: "OrdersActor", CalleeParticipant: "IndexActor"}}
	unit.ReplyDomains = map[string][]string{"Refresh": {"Other"}}
	tla, cfg, err = specgen.GenerateCompose(unit)
	stage282RejectCompose(t, tla, cfg, err, "Applied")
	unit = stage282MinimalUnit(pattern, "Orders")
	unit.Wires = []specgen.ComposeWire{{Op: "Refresh", CallerParticipant: "OrdersActor", CalleeParticipant: "IndexActor"}}
	unit.ReplyDomains = map[string][]string{"Refresh": {"Applied"}}
	tla, cfg, err = specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("wired optional RPC with Applied: %v", err)
	}
	if !strings.Contains(string(tla), `Replies == {"Applied", "none"}`) || len(cfg) == 0 {
		t.Errorf("wired optional RPC did not render Applied: %s", tla)
	}
}
