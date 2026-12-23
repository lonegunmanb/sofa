package gatequality

import (
	"strings"
	"testing"
	"time"
)

func TestResolveSlowTestBudget(t *testing.T) {
	t.Parallel()

	got, err := ResolveSlowTestBudget("", DefaultSlowTestBudget)
	if err != nil || got != DefaultSlowTestBudget {
		t.Fatalf("empty env: got (%v, %v), want (%v, nil)", got, err, DefaultSlowTestBudget)
	}

	got, err = ResolveSlowTestBudget("0", DefaultSlowTestBudget)
	if err != nil || got != 0 {
		t.Fatalf("zero env: got (%v, %v), want (0, nil)", got, err)
	}

	got, err = ResolveSlowTestBudget("15s", DefaultSlowTestBudget)
	if err != nil || got != 15*time.Second {
		t.Fatalf("custom env: got (%v, %v), want (15s, nil)", got, err)
	}

	if _, err := ResolveSlowTestBudget("-2s", DefaultSlowTestBudget); err == nil {
		t.Fatal("negative duration should fail")
	}
	if _, err := ResolveSlowTestBudget("not-a-duration", DefaultSlowTestBudget); err == nil {
		t.Fatal("invalid duration should fail")
	}
}

func TestParseSlowTestAllowlist(t *testing.T) {
	t.Parallel()

	raw := `
# Header comment
./nib/harness/verify TestVerifySuite # spawns real plugin binary
scripts/plugininstall TestBuildAll
`
	entries, err := ParseSlowTestAllowlist(raw)
	if err != nil {
		t.Fatalf("ParseSlowTestAllowlist unexpected error: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2", len(entries))
	}
	if entries[0].Key != "nib/harness/verify TestVerifySuite" || entries[0].Reason != "spawns real plugin binary" {
		t.Fatalf("unexpected first entry: %+v", entries[0])
	}
	if entries[1].Key != "scripts/plugininstall TestBuildAll" || entries[1].Reason != "" {
		t.Fatalf("unexpected second entry: %+v", entries[1])
	}

	if _, err := ParseSlowTestAllowlist("onlyonefield\n"); err == nil {
		t.Fatal("malformed line should fail")
	}
	if _, err := ParseSlowTestAllowlist("a/b TestX\na/b TestX\n"); err == nil {
		t.Fatal("duplicate entry should fail")
	}
}

func TestParseGoTestJSONSkipsSubtestsAndExtractsFailures(t *testing.T) {
	t.Parallel()

	stream := strings.Join([]string{
		`{"Action":"run","Package":"github.com/lonegunmanb/sofa/internal/foo","Test":"TestFast"}`,
		`{"Action":"pass","Package":"github.com/lonegunmanb/sofa/internal/foo","Test":"TestFast/sub1","Elapsed":99.5}`,
		`{"Action":"pass","Package":"github.com/lonegunmanb/sofa/internal/foo","Test":"TestFast","Elapsed":1.25}`,
		`{"Action":"pass","Package":"github.com/lonegunmanb/sofa/internal/foo","Elapsed":1.3}`,
		`{"Action":"output","Package":"github.com/lonegunmanb/sofa/internal/bar","Test":"TestBroken","Output":"--- FAIL: TestBroken (0.01s)\n"}`,
		`{"Action":"output","Package":"github.com/lonegunmanb/sofa/internal/bar","Test":"TestBroken","Output":"    boom\n"}`,
		`{"Action":"fail","Package":"github.com/lonegunmanb/sofa/internal/bar","Test":"TestBroken","Elapsed":0.01}`,
		`{"Action":"fail","Package":"github.com/lonegunmanb/sofa/internal/bar","Elapsed":0.02}`,
		`{"Action":"pass","Package":"github.com/lonegunmanb/sofa","Test":"TestRoot","Elapsed":2.5}`,
		`raw compiler error line`,
	}, "\n")

	summary, err := ParseGoTestJSON(strings.NewReader(stream), "github.com/lonegunmanb/sofa")
	if err != nil {
		t.Fatalf("ParseGoTestJSON error: %v", err)
	}
	if len(summary.Timings) != 2 {
		t.Fatalf("got %d timings, want 2: %+v", len(summary.Timings), summary.Timings)
	}
	if summary.Timings[0].Package != "internal/foo" || summary.Timings[0].Test != "TestFast" || summary.Timings[0].Elapsed != 1250*time.Millisecond {
		t.Fatalf("unexpected timing[0]: %+v", summary.Timings[0])
	}
	if summary.Timings[1].Package != "." || summary.Timings[1].Test != "TestRoot" || summary.Timings[1].Elapsed != 2500*time.Millisecond {
		t.Fatalf("unexpected timing[1]: %+v", summary.Timings[1])
	}
	if !strings.Contains(summary.FailureOutput, "FAIL: TestBroken") || !strings.Contains(summary.FailureOutput, "raw compiler error line") {
		t.Fatalf("unexpected FailureOutput: %q", summary.FailureOutput)
	}
}

func TestCheckSlowTestsBudgetAndAllowlist(t *testing.T) {
	t.Parallel()

	timings := []TestTiming{
		{Package: "internal/a", Test: "TestQuick", Elapsed: 2 * time.Second},
		{Package: "nib/harness/verify", Test: "TestHeavyAllowed", Elapsed: 15 * time.Second},
		{Package: "internal/b", Test: "TestSlowUnlisted", Elapsed: 14 * time.Second},
	}
	allowlist := []SlowTestAllowlistEntry{
		{Key: "nib/harness/verify TestHeavyAllowed", Reason: "spawns plugin binary"},
	}

	report := CheckSlowTests(timings, 12*time.Second, allowlist)
	if report.OK() {
		t.Fatal("expected budget violation for TestSlowUnlisted")
	}
	if len(report.Violations) != 1 || report.Violations[0].Test != "TestSlowUnlisted" {
		t.Fatalf("unexpected violations: %+v", report.Violations)
	}
	errText := report.Error()
	for _, want := range []string{"internal/b TestSlowUnlisted", "t.Parallel()", "Benchmark*", SlowTestAllowlistPath} {
		if !strings.Contains(errText, want) {
			t.Fatalf("error text missing %q:\n%s", want, errText)
		}
	}

	top := report.FormatTop(5)
	if !strings.Contains(top, "nib/harness/verify TestHeavyAllowed [allowlisted]") {
		t.Fatalf("FormatTop missing allowlisted marker:\n%s", top)
	}

	disabled := CheckSlowTests(timings, 0, allowlist)
	if !disabled.OK() {
		t.Fatalf("budget=0 should disable gate, got violations: %+v", disabled.Violations)
	}
	if !strings.Contains(disabled.FormatTop(2), "budget disabled") {
		t.Fatalf("disabled FormatTop missing label:\n%s", disabled.FormatTop(2))
	}
}
