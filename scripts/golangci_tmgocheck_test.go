package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGolangCITmgocheckConfig(t *testing.T) {
	doc := loadYAML(t, ".golangci.yml")
	linters := object(t, doc["linters"], "linters")
	enabled := stringsOf(t, linters["enable"], "linters.enable")
	if !containsString(enabled, "tmgocheck") {
		t.Fatalf("linters.enable = %v, want tmgocheck enabled", enabled)
	}

	settings := object(t, linters["settings"], "linters.settings")
	custom := object(t, settings["custom"], "linters.settings.custom")
	tmgocheck := object(t, custom["tmgocheck"], "linters.settings.custom.tmgocheck")
	if got := str(t, tmgocheck["type"], "tmgocheck.type"); got != "module" {
		t.Fatalf("tmgocheck.type = %q, want module", got)
	}
	if got := str(t, tmgocheck["original-url"], "tmgocheck.original-url"); got != "github.com/lonegunmanb/tmgocheck" {
		t.Fatalf("tmgocheck.original-url = %q", got)
	}
	if got := str(t, tmgocheck["description"], "tmgocheck.description"); strings.TrimSpace(got) == "" {
		t.Fatal("tmgocheck.description must not be empty")
	}
}

func TestGolangCISecurityLintersConfig(t *testing.T) {
	doc := loadYAML(t, ".golangci.yml")
	linters := object(t, doc["linters"], "linters")
	enabled := stringsOf(t, linters["enable"], "linters.enable")
	for _, want := range []string{"gosec", "rowserrcheck", "sqlclosecheck"} {
		if !containsString(enabled, want) {
			t.Fatalf("linters.enable = %v, want %s enabled", enabled, want)
		}
	}

	exclusions := object(t, linters["exclusions"], "linters.exclusions")
	rules := list(t, exclusions["rules"], "linters.exclusions.rules")
	foundTestRule := false
	for _, raw := range rules {
		rule := object(t, raw, "linters.exclusions.rules[]")
		if path, ok := rule["path"].(string); ok && path == `_test\.go$` {
			foundTestRule = true
			if ruleLinters := stringsOf(t, rule["linters"], "rule.linters"); !containsString(ruleLinters, "gosec") {
				t.Fatalf("test exclusion rule linters = %v, want gosec excluded on _test.go", ruleLinters)
			}
		}
	}
	if !foundTestRule {
		t.Fatal("missing _test\\.go$ exclusion rule")
	}
}

func TestCheckGoQualityInvokesRootGolangCILint(t *testing.T) {
	sourcePath := filepath.Join(repoRoot(t), "scripts", "check-go-quality.go")
	raw, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("read check-go-quality.go: %v", err)
	}
	source := string(raw)

	if !strings.Contains(source, `if _, err := os.Stat(".golangci.yml"); err != nil {`) {
		t.Fatal("check-go-quality.go must require the root .golangci.yml before invoking golangci-lint")
	}
	if !strings.Contains(source, `cmd.Dir = dir`) {
		t.Fatal("makeLintCheck must execute golangci-lint in the requested directory")
	}
	if !strings.Contains(source, `rootArgs := []string{"run", "--allow-parallel-runners", "./nib/...", "./cmd/...", "./internal/...", "./pkg/...", "./scripts/...", "./tools/...", "./verification/..."}`) {
		t.Fatal("full lint check must run golangci-lint with --allow-parallel-runners across repository packages")
	}
	for _, line := range strings.Split(source, "\n") {
		if strings.Contains(line, "rootArgs :=") && (strings.Contains(line, `"-c"`) || strings.Contains(line, "--config")) {
			t.Fatalf("root lint invocation must use the default root .golangci.yml, got %q", line)
		}
	}
	if !strings.Contains(source, `makeLintCheck(lintBin, ".", rootArgs, env)`) {
		t.Fatal("full lint check must execute at repository root so root .golangci.yml is loaded")
	}
}
