package gatequality

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiffDeadcode_UnlistedReachabilityFails(t *testing.T) {
	findings := []DeadcodeFinding{
		{File: "internal/a/a.go", Line: 10, Column: 1, Symbol: "OldHelper"},
		{File: "internal/b/b.go", Line: 20, Column: 3, Symbol: "NewStraggler"},
	}
	entries := []AllowlistEntry{{Key: "internal/a/a.go OldHelper", Line: 2}}

	report := DiffDeadcode(findings, entries)
	if report.OK() {
		t.Fatal("expected unlisted unreachable function to fail the gate")
	}
	if len(report.Unlisted) != 1 || report.Unlisted[0].Symbol != "NewStraggler" {
		t.Fatalf("unexpected unlisted findings: %+v", report.Unlisted)
	}
	if len(report.Stale) != 0 {
		t.Fatalf("unexpected stale entries: %+v", report.Stale)
	}
	if !strings.Contains(report.Error(), "internal/b/b.go:20:3: unreachable func: NewStraggler") {
		t.Fatalf("error must identify the new unreachable function, got %q", report.Error())
	}
}

func TestDiffDeadcode_AllowlistedPasses(t *testing.T) {
	findings := []DeadcodeFinding{
		{File: "internal/oldpkg/old.go", Line: 8, Column: 2, Symbol: "LegacyThing"},
		{File: "pkg/sdk/client.go", Line: 40, Column: 6, Symbol: "Client.Call"},
	}
	entries := []AllowlistEntry{
		{Key: "internal/oldpkg/old.go LegacyThing", Line: 1},
		{Key: "pkg/sdk/client.go Client.Call", Line: 2},
	}

	report := DiffDeadcode(findings, entries)
	if !report.OK() {
		t.Fatalf("allowlisted findings must pass, got unlisted=%+v stale=%+v", report.Unlisted, report.Stale)
	}
	if report.Error() != "" {
		t.Fatalf("passing report must render no error, got %q", report.Error())
	}
}

func TestDiffDeadcode_StaleAllowlistEntryFails(t *testing.T) {
	findings := []DeadcodeFinding{
		{File: "internal/a/a.go", Line: 10, Column: 1, Symbol: "OldHelper"},
	}
	entries := []AllowlistEntry{
		{Key: "internal/a/a.go OldHelper", Line: 2},
		{Key: "internal/a/a.go RemovedHelper", Line: 3},
	}

	report := DiffDeadcode(findings, entries)
	if report.OK() {
		t.Fatal("expected stale allowlist entry to fail the gate")
	}
	if len(report.Unlisted) != 0 {
		t.Fatalf("unexpected unlisted findings: %+v", report.Unlisted)
	}
	if len(report.Stale) != 1 || report.Stale[0].Key != "internal/a/a.go RemovedHelper" || report.Stale[0].Line != 3 {
		t.Fatalf("unexpected stale entries: %+v", report.Stale)
	}
	if !strings.Contains(report.Error(), "scripts/deadcode-allowlist.txt:3: internal/a/a.go RemovedHelper") {
		t.Fatalf("error must identify the stale allowlist entry, got %q", report.Error())
	}
}

func TestDiffDeadcode_ReportsBothClasses(t *testing.T) {
	findings := []DeadcodeFinding{{File: "nib/x/x.go", Line: 3, Column: 1, Symbol: "NewDead"}}
	entries := []AllowlistEntry{{Key: "nib/y/y.go StaleDead", Line: 7}}

	report := DiffDeadcode(findings, entries)
	if report.OK() {
		t.Fatal("expected both unlisted and stale failures")
	}
	if len(report.Unlisted) != 1 || len(report.Stale) != 1 {
		t.Fatalf("expected one unlisted and one stale, got %+v", report)
	}
}

func TestParseDeadcodeOutput(t *testing.T) {
	output := strings.Join([]string{
		"",
		"internal/actor/run/types.go:1245:6: unreachable func: NewDirectRunClient",
		"nib/actor/registry/actor.go:319:32: unreachable func: ProcessRegistryActor.Heartbeat",
		"",
	}, "\n")

	findings, err := ParseDeadcodeOutput(output)
	if err != nil {
		t.Fatalf("ParseDeadcodeOutput returned error: %v", err)
	}
	if len(findings) != 2 {
		t.Fatalf("expected 2 findings, got %+v", findings)
	}
	if got := findings[0].Key(); got != "internal/actor/run/types.go NewDirectRunClient" {
		t.Fatalf("unexpected first key %q", got)
	}
	if findings[0].Line != 1245 || findings[0].Column != 6 {
		t.Fatalf("unexpected first position: %+v", findings[0])
	}
	if got := findings[1].Key(); got != "nib/actor/registry/actor.go ProcessRegistryActor.Heartbeat" {
		t.Fatalf("unexpected second key %q", got)
	}
}

func TestParseDeadcodeOutput_RejectsMalformedLine(t *testing.T) {
	if _, err := ParseDeadcodeOutput("not a deadcode line\n"); err == nil {
		t.Fatal("expected malformed deadcode output to fail")
	}
}

func TestParseDeadcodeAllowlist(t *testing.T) {
	text := strings.Join([]string{
		"# Generated legacy allowlist",
		"",
		"internal/oldpkg/old.go LegacyThing # legacy compatibility shim",
		"pkg/sdk/client.go\tClient.Call # public SDK entrypoint",
		"  # indented comment",
	}, "\n")

	entries, err := ParseDeadcodeAllowlist(text)
	if err != nil {
		t.Fatalf("ParseDeadcodeAllowlist returned error: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %+v", entries)
	}
	if entries[0].Key != "internal/oldpkg/old.go LegacyThing" || entries[0].Reason != "legacy compatibility shim" {
		t.Fatalf("unexpected first entry: %+v", entries[0])
	}
	if entries[0].Line != 3 {
		t.Fatalf("expected first entry line 3, got %d", entries[0].Line)
	}
	if entries[1].Key != "pkg/sdk/client.go Client.Call" {
		t.Fatalf("unexpected second entry: %+v", entries[1])
	}
}

func TestParseDeadcodeAllowlist_RejectsMalformedAndDuplicateEntries(t *testing.T) {
	if _, err := ParseDeadcodeAllowlist("only-one-token # reason\n"); err == nil {
		t.Fatal("expected malformed allowlist entry to fail")
	}
	if _, err := ParseDeadcodeAllowlist("internal/oldpkg/old.go LegacyThing\n"); err == nil {
		t.Fatal("expected missing inline reason to fail")
	}
	duplicate := "internal/oldpkg/old.go LegacyThing # reason\ninternal/oldpkg/old.go LegacyThing # reason\n"
	if _, err := ParseDeadcodeAllowlist(duplicate); err == nil {
		t.Fatal("expected duplicate allowlist entry to fail")
	}
}

func TestDeadcodeAllowlistFileParses(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "scripts", "deadcode-allowlist.txt"))
	if err != nil {
		t.Fatalf("read allowlist: %v", err)
	}
	entries, err := ParseDeadcodeAllowlist(string(data))
	if err != nil {
		t.Fatalf("ParseDeadcodeAllowlist: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("allowlist must contain explicit entries")
	}
}
