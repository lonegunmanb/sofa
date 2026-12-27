package specgen_test

import (
	"errors"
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

// Replace this pre-implementation binding with aliases for specgen.ComposeEdge
// and specgen.ComposePatternSpec, and bind stage282Register to
// specgen.RegisterComposePattern when the public declarations are available.
// No test registry or fake registration behavior is provided here.
type stage282Edge struct{ From, To string }
type stage282PatternSpec struct {
	Template                     string
	ParticipantCount             int
	RequiredOps, AllowedOps      []string
	RequiredDirections           map[string]stage282Edge
	TransientPolicy              map[string]bool
	RequiredReplies              map[string][]string
	RequiredSets, RequiredBounds []string
	ExactSets                    map[string][]string
	RequiredOutbox               *specgen.ComposeOutbox
	ExactOutbox                  bool
	ClockPolicy                  int
	Invariants, Properties       []string
}

var errStage282NoRegistry = errors.New("RegisterComposePattern is not implemented")

func stage282Register(specgen.ComposePattern, stage282PatternSpec) error {
	return errStage282NoRegistry
}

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
			err := stage282Register(pattern, spec)
			if errors.Is(err, errStage282NoRegistry) {
				t.Skip("PENDING_IMPL: RegisterComposePattern registers isolated three-participant templates and deep-copies the caller's slices, maps, and outbox")
			}
			if err != nil {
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
			if errors.Is(err, errStage282NoRegistry) {
				t.Skip("PENDING_IMPL: RegisterComposePattern rejects registration when " + tc.reason)
			}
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
			if errors.Is(regErr, errStage282NoRegistry) {
				stage282RejectCompose(t, tla, cfg, resolveErr, `pattern="`+string(pattern)+`" is not supported`)
				t.Skip("PENDING_IMPL: " + tc.reason)
			}
			if regErr != nil {
				t.Fatalf("register pattern with owner role: %v", regErr)
			}
			if tc.errContext != "" {
				stage282RejectCompose(t, tla, cfg, resolveErr, tc.errContext)
				if !regexp.MustCompile(tc.diagnostic).MatchString(resolveErr.Error()) {
					t.Errorf("want %s diagnostic, got %v", tc.name, resolveErr)
				}
				return
			}
			if resolveErr != nil {
				t.Fatalf("generate with AuditActor as explicit owner: %v", resolveErr)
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
	if errors.Is(first.err, errStage282NoRegistry) && errors.Is(second.err, errStage282NoRegistry) {
		t.Skip("PENDING_IMPL: concurrent registration of the same name admits exactly one template without allowing replacement")
	}
	if (first.err == nil) == (second.err == nil) {
		t.Fatalf("expected exactly one registration to win: %v, %v", first.err, second.err)
	}
	winner := first
	if winner.err != nil {
		winner = second
	}
	stage282CheckTriad(t, path, pattern, winner.label)
}
