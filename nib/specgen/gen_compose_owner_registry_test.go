package specgen_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

const stage282OwnerHeader = "name=OrderRegistryCluster pattern=owner_registry specs=merge_spec.go,registry_spec.go"

func TestGenerateCompose_Stage282OrderOwner(t *testing.T) {
	t.Parallel()
	path := stage282OwnerFile(t, "//nib:compose "+stage282OwnerHeader)
	unit, tla, cfg, err := stage282GenerateFile(path)
	if err != nil {
		t.Fatalf("parse and generate neutral OrderOwnerActor: %v", err)
	}
	stage282CheckOwnerModule(t, string(tla), "owner_outbox", "OwnerResult", "Owner")
	stage282CheckOwnerChannels(t, unit)
	assertByteStable(t, unit, tla, cfg)
}

func TestGenerateCompose_Stage282ExplicitOwner(t *testing.T) {
	t.Parallel()
	const overrides = " owner=OrderOwnerActor owner_outbox=orders_outbox result_op=OrderResult owner_prefix=Order"
	path := stage282OwnerFile(t, "//sofa:compose "+stage282OwnerHeader+overrides)
	unit, tla, _, err := stage282GenerateFile(path)
	if err != nil {
		t.Fatalf("parse and generate explicit OrderOwnerActor: %v", err)
	}
	stage282CheckOwnerModule(t, string(tla), "orders_outbox", "OrderResult", "Order")
	topo := stage282CheckOwnerChannels(t, unit)
	for _, projection := range []any{unit, topo} {
		data, err := json.Marshal(projection)
		if err != nil {
			t.Fatalf("marshal %T: %v", projection, err)
		}
		fields := map[string]json.RawMessage{}
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatalf("unmarshal %T: %v", projection, err)
		}
		for key, want := range map[string]string{
			"owner": `"OrderOwnerActor"`, "owner_outbox": `"orders_outbox"`,
			"result_op": `"OrderResult"`, "owner_prefix": `"Order"`,
		} {
			if got := string(fields[key]); got != want {
				t.Errorf("%T JSON field %s = %s, want %s", projection, key, got, want)
			}
		}
	}
}

func TestGenerateCompose_Stage282OwnerPrefixFAIR(t *testing.T) {
	t.Parallel()
	path := stage282OwnerFile(t, "//sofa:compose "+stage282OwnerHeader+" owner_prefix=FAIR")
	unit, tla, cfg, err := stage282GenerateFile(path)
	if err != nil {
		t.Fatalf("parse and generate FAIR owner prefix: %v", err)
	}
	if len(cfg) == 0 || !strings.Contains(string(tla), "FAIRTryDispatch") {
		t.Fatalf("FAIR owner prefix did not emit both artifacts and FAIRTryDispatch")
	}
	stage282CheckOwnerModule(t, string(tla), "owner_outbox", "OwnerResult", "FAIR")
	assertByteStable(t, unit, tla, cfg)
}

func stage282CheckOwnerModule(t *testing.T, module, outbox, result, prefix string) {
	t.Helper()
	if !strings.HasPrefix(module, "---- MODULE OrderRegistryCluster ----\n") || !varsOf(t, module)[outbox] {
		t.Fatalf("rendered module does not declare OrderRegistryCluster and outbox %s", outbox)
	}
	for _, want := range []string{"OrderOwnerActor", `op : {"` + result + `"}`, outbox + "' = Append(" + outbox, `op |-> "` + result + `"`} {
		if !strings.Contains(module, want) {
			t.Errorf("owner module lacks %q", want)
		}
	}
	for _, legacy := range []string{"%", "MergeActor", "MergeRegistryCluster", "merge_outbox", "MergeResult", "merge-result", "MergeTryDispatch"} {
		if strings.Contains(module, legacy) {
			t.Errorf("owner module still contains %q", legacy)
		}
	}
	next := nextActionNames(t, module)
	spec := actionBody(t, module, "Spec")
	// Capture whole operator names, with or without a fairness quantifier.
	wfCall := regexp.MustCompile(`(?m)^[ \t]*/\\[ \t]+WF_vars\([ \t]*(?:\\E[^:\n]+:[ \t]*)?([A-Za-z_][A-Za-z0-9_]*)[ \t]*[(\)]`)
	fairActions := make(map[string]bool)
	for _, ref := range wfCall.FindAllStringSubmatch(spec, -1) {
		fairActions[ref[1]] = true
	}
	for _, suffix := range []string{
		"TryDispatch", "LaunchAccepted", "LaunchRejected", "ClaimSaturated", "CompleteCandidate", "ReleaseResponse",
		"ReleaseFailed", "RetryPendingReleases", "SuspectResponse", "ConsumeNotice", "ConsumeNoticeInFlight", "SettleAckOutbox",
	} {
		action := prefix + suffix
		legacy := "Merge" + suffix
		_ = actionBody(t, module, action)
		if !contains(next, action) || contains(next, legacy) {
			t.Errorf("Next does not use the resolved owner action %s", action)
		}
		if !fairActions[action] {
			t.Errorf("Spec is missing a WF_vars reference to %s", action)
		}
		if regexp.MustCompile(`\b` + legacy + `\b`).MatchString(spec) {
			t.Errorf("Spec still references legacy owner action %s", legacy)
		}
	}
}

func stage282CheckOwnerChannels(t *testing.T, unit *specgen.ComposeUnit) *specgen.ComposeTopology {
	t.Helper()
	topo, err := unit.Topology()
	if err != nil {
		t.Fatalf("Topology: %v", err)
	}
	if topo.Pattern != "owner_registry" || len(topo.Participants) != 2 {
		t.Fatalf("unexpected owner topology: %+v", topo)
	}
	type edge struct{ from, to, boundary string }
	want := map[string]edge{
		"ClaimSlot":     {"OrderOwnerActor", "ProcessRegistryActor", ""},
		"ReleaseSlot":   {"OrderOwnerActor", "ProcessRegistryActor", ""},
		"ReportSuspect": {"OrderOwnerActor", "ProcessRegistryActor", ""},
		"OnWorkerDead":  {"ProcessRegistryActor", "OrderOwnerActor", "REGISTRY_TO_OWNER"},
	}
	for _, channel := range topo.Channels {
		if expected, ok := want[channel.Op]; !ok || expected != (edge{channel.From, channel.To, channel.Boundary}) {
			t.Errorf("unexpected owner channel: %+v", channel)
		}
		delete(want, channel.Op)
	}
	if len(want) != 0 {
		t.Errorf("missing owner channels: %v", want)
	}
	return topo
}

func TestGenerateCompose_Stage282AdversarialOwnerInputs(t *testing.T) {
	// Probe 1: N/A (parsing and generation are synchronous; no background workers).
	// Probe 2: Outbox collisions and projection shadowing exercise shared TLA+ names.
	// Probe 3: Cause-specific errors and no emitted bytes are independent output checks.
	// Probe 4: Invalid owner selection and directives must fail before any model is emitted.
	// Probe 5: Inputs pass through real Go comment parsing, topology validation, and rendering.
	t.Parallel()
	cases := []struct{ name, suffix, projection, want, reason string }{
		{"outbox punctuation", " owner_outbox=bad-name", "", "owner_outbox", "owner_outbox must be a TLA+ identifier"},
		{"outbox keyword", " owner_outbox=VARIABLES", "", "owner_outbox", "owner_outbox must reject TLA+ keywords"},
		{"outbox singular keyword", " owner_outbox=VARIABLE", "", "owner_outbox", "owner_outbox must reject TLA+ keywords"},
		{"outbox shadows template variable", " owner_outbox=queue", "", "owner_outbox", "owner_outbox must not reuse a generated variable"},
		{"outbox shadows module", " owner_outbox=OrderRegistryCluster", "", "owner_outbox", "owner_outbox must differ from the module name"},
		{"outbox shadows registry lane", " owner_outbox=registry_outbox", "", "owner_outbox", "owner_outbox must differ from registry_outbox"},
		{"prefix punctuation", " owner_prefix=bad-name", "", "owner_prefix", "owner_prefix must be a TLA+ identifier"},
		{"prefix keyword", " owner_prefix=LET", "", "owner_prefix", "owner_prefix must reject TLA+ keywords"},
		{"prefix singular keyword", " owner_prefix=VARIABLE", "", "owner_prefix", "owner_prefix must reject TLA+ keywords"},
		{"result quote", ` result_op=Bad"Name`, "", "result_op", "result_op must reject quotes"},
		{"bound shadows default owner lane", "", "//tla:bound owner_outbox = 1", "owner_outbox", "bound names cannot shadow resolved owner outbox symbols"},
		{"bound shadows registry lane", "", "//tla:bound registry_outbox = 1", "registry_outbox", "bound names cannot shadow resolved registry outbox symbols"},
		{"set shadows overridden action", " owner_prefix=Order", "//tla:model_set OrderTryDispatch = {d1}", "OrderTryDispatch", "model sets cannot shadow resolved owner action names"},
		{"unknown owner", " owner=UnknownActor", "", "UnknownActor", "explicit $owner must be a declared candidate"},
		{"fixed peer cannot be owner", " owner=ProcessRegistryActor", "", "ProcessRegistryActor", "explicit $owner cannot name a fixed peer"},
		{"unknown directive key", " owner_prefx=Order", "", "owner_prefx", "compose directives reject keys outside the whitelist"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := stage282OwnerFile(t, "//sofa:compose "+stage282OwnerHeader+tc.suffix+"\n"+tc.projection)
			_, tla, cfg, err := stage282GenerateFile(path)
			if err == nil {
				t.Fatalf("%s: %s", tc.name, tc.reason)
			}
			stage282RejectCompose(t, tla, cfg, err, tc.want)
		})
	}
}

func TestGenerateCompose_Stage282RejectsResultLineBreak(t *testing.T) {
	t.Parallel()
	// A physical line break cannot reach parseKVList inside a // comment. The
	// public IR can also arrive via JSON, so validate the decoded value there.
	unit := parseFixtureCompose(t, "merge_registry", mergeComposeFixture)
	unit.Pattern = "owner_registry"
	if err := json.Unmarshal([]byte(`{"result_op":"Bad\nName"}`), unit); err != nil {
		t.Fatalf("decode result op: %v", err)
	}
	tla, cfg, err := specgen.GenerateCompose(unit)
	stage282RejectCompose(t, tla, cfg, err, "result_op")
}

func TestGenerateCompose_Stage282DirectiveMultiplicity(t *testing.T) {
	t.Parallel()
	const key = "//sofa:compose name=TaskRegistryCluster pattern=task_registry specs=task_spec.go,registry_spec.go"
	for _, tc := range []struct{ name, replacement string }{
		{"mixed prefixes", key + "\n//nib:compose name=Shadow pattern=task_registry specs=task_spec.go,registry_spec.go"},
		{"same prefix", key + "\n//sofa:compose name=Shadow pattern=task_registry specs=task_spec.go,registry_spec.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := mutateFixture(t, taskRegistryFixtureDir, taskRegistryCompose, key, tc.replacement)
			_, tla, cfg, err := stage282GenerateFile(path)
			stage282RejectCompose(t, tla, cfg, err, "compose")
			message := strings.ToLower(err.Error())
			if !strings.Contains(message, "directive") || (!strings.Contains(message, "duplicate") && !strings.Contains(message, "multiple") && !strings.Contains(message, "more than one")) {
				t.Errorf("want compose directive multiplicity diagnostic, got %v", err)
			}
		})
	}
}

func TestGenerateCompose_Stage282RejectsUnusedOverrides(t *testing.T) {
	t.Parallel()
	const key = "pattern=task_registry"
	for field, value := range map[string]string{"owner_outbox": "owner_outbox", "result_op": "OwnerResult", "owner_prefix": "Owner"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			path := mutateFixture(t, taskRegistryFixtureDir, taskRegistryCompose, key, key+" "+field+"="+value)
			_, tla, cfg, err := stage282GenerateFile(path)
			stage282RejectCompose(t, tla, cfg, err, field)
		})
	}
}

func TestGenerateCompose_Stage282RejectsEmptyOwnerOverrides(t *testing.T) {
	t.Parallel()
	overrides := []string{
		`owner_outbox=""`, `result_op=""`, `owner_prefix=""`,
		`owner_outbox="   "`, `result_op="   "`, `owner_prefix="   "`,
	}
	for _, override := range overrides {
		field, _, _ := strings.Cut(override, "=")
		t.Run("task_registry/"+override, func(t *testing.T) {
			t.Parallel()
			const key = "pattern=task_registry"
			path := mutateFixture(t, taskRegistryFixtureDir, taskRegistryCompose, key, key+" "+override)
			_, tla, cfg, err := stage282GenerateFile(path)
			stage282RejectCompose(t, tla, cfg, err, field)
		})
		t.Run("owner_registry/"+override, func(t *testing.T) {
			t.Parallel()
			path := stage282OwnerFile(t, "//sofa:compose "+stage282OwnerHeader+" "+override)
			_, tla, cfg, err := stage282GenerateFile(path)
			stage282RejectCompose(t, tla, cfg, err, field)
		})
	}
	t.Run("omitted fields keep defaults", func(t *testing.T) {
		t.Parallel()
		unit := parseFixtureCompose(t, taskRegistryFixtureDir, taskRegistryCompose)
		tla, cfg, err := specgen.GenerateCompose(unit)
		if err != nil {
			t.Fatalf("task_registry defaults: %v", err)
		}
		if len(tla) == 0 || len(cfg) == 0 {
			t.Fatal("task_registry defaults emitted empty artifacts")
		}
		ownerPath := stage282OwnerFile(t, "//sofa:compose "+stage282OwnerHeader)
		_, ownerTLA, ownerCFG, err := stage282GenerateFile(ownerPath)
		if err != nil {
			t.Fatalf("owner_registry defaults: %v", err)
		}
		stage282CheckOwnerModule(t, string(ownerTLA), "owner_outbox", "OwnerResult", "Owner")
		if len(ownerCFG) == 0 {
			t.Fatal("owner_registry defaults emitted empty CFG")
		}
	})
}

func stage282OwnerFile(t *testing.T, directive string) string {
	t.Helper()
	const dir = "merge_registry"
	source, err := os.ReadFile(filepath.Join("testdata", dir, mergeComposeFixture))
	if err != nil {
		t.Fatalf("read owner fixture: %v", err)
	}
	for _, line := range strings.Split(string(source), "\n") {
		if strings.HasPrefix(line, "//sofa:compose name=") || strings.HasPrefix(line, "//nib:compose name=") {
			path := mutateFixture(t, dir, mergeComposeFixture, line, directive)
			stage282RenameActor(t, path, "MergeActor", "OrderOwnerActor")
			stage282RenameActor(t, filepath.Join(filepath.Dir(path), "merge_spec.go"), "MergeActor", "OrderOwnerActor")
			return path
		}
	}
	t.Fatal("merge fixture has no compose declaration")
	return ""
}

func stage282RenameActor(t *testing.T, path, from, to string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	if !strings.Contains(string(data), from) {
		t.Fatalf("fixture %s is missing actor %s", path, from)
	}
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(data), from, to)), 0o600); err != nil {
		t.Fatalf("rename fixture actor %s: %v", from, err)
	}
}

func stage282GenerateFile(path string) (*specgen.ComposeUnit, []byte, []byte, error) {
	unit, err := specgen.ParseComposeFile(path)
	if err != nil {
		return nil, nil, nil, err
	}
	tla, cfg, err := specgen.GenerateCompose(unit)
	return unit, tla, cfg, err
}

func stage282RejectCompose(t *testing.T, tla, cfg []byte, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(want)) {
		t.Fatalf("expected rejection naming %q, got %v", want, err)
	}
	if len(tla) != 0 || len(cfg) != 0 {
		t.Errorf("rejected input emitted %d TLA and %d CFG bytes", len(tla), len(cfg))
	}
}
