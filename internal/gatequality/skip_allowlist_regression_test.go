package gatequality_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/gatequality"
)

func TestParseSkipAllowlistFormats(t *testing.T) {
	t.Parallel()
	const (
		pkg         = "github.com/lonegunmanb/sofa/internal/a"
		numberedKey = pkg + " TestRuntimeContract/optional#01"
		commaKey    = pkg + " TestRuntimeContract/linux,arm64"
	)
	fileEntries := gatequality.ParseSkipAllowlistFile("# header comment\n\n" + numberedKey + "\n" + commaKey + "\n")
	if len(fileEntries) != 2 {
		t.Fatalf("file allowlist = %v, want exactly the two verbatim keys", fileEntries)
	}
	for _, key := range []string{numberedKey, commaKey} {
		if _, ok := fileEntries[key]; !ok {
			t.Fatalf("file allowlist lost exact key %q", key)
		}
	}
	for _, key := range []string{
		pkg + " TestRuntimeContract/optional",
		pkg + " TestRuntimeContract/linux",
		"arm64",
	} {
		if _, ok := fileEntries[key]; ok {
			t.Fatalf("file allowlist unexpectedly authorized shortened key %q", key)
		}
	}

	inlineEntries := gatequality.ParseSkipAllowlistInline(numberedKey + ", " + pkg + " TestRuntimeContract/optional")
	if len(inlineEntries) != 2 {
		t.Fatalf("inline allowlist = %v, want two entries", inlineEntries)
	}
	if _, ok := inlineEntries[numberedKey]; !ok {
		t.Fatalf("inline allowlist lost exact # key %q", numberedKey)
	}
	if _, ok := inlineEntries[pkg+" TestRuntimeContract/optional"]; !ok {
		t.Fatalf("inline allowlist lost exact optional key")
	}
}

func TestSkipAllowlistExactSubtestNamesFromGoTestJSON(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "go.mod", "module example.com/fixture\n\ngo 1.27.3\n")
	writeFixtureFile(t, dir, "fixture/feature_test.go", `package fixture

import "testing"

func TestRuntimeContract(t *testing.T) {
	t.Run("optional", func(t *testing.T) { t.Skip("optional prerequisite 1") })
	t.Run("optional", func(t *testing.T) { t.Skip("optional prerequisite 2") })
	t.Run("linux,arm64", func(t *testing.T) { t.Skip("optional prerequisite 3") })
}
`)

	stream := runCommandOutput(t, dir, "go", "test", "-json", "-count=1", "-run", "^TestRuntimeContract$", "./fixture")
	const (
		pkg         = "example.com/fixture/fixture"
		numberedKey = pkg + " TestRuntimeContract/optional#01"
		commaKey    = pkg + " TestRuntimeContract/linux,arm64"
	)
	entries := gatequality.ParseSkipAllowlistFile("# exact entries\n" + numberedKey + "\n" + commaKey + "\n")
	if len(entries) != 2 {
		t.Fatalf("allowlist = %v, want two exact entries", entries)
	}
	if _, ok := entries[pkg+" TestRuntimeContract/optional"]; ok {
		t.Fatalf("allowlist unexpectedly authorized distinct optional key")
	}
	if _, ok := entries[pkg+" TestRuntimeContract/linux"]; ok {
		t.Fatalf("allowlist unexpectedly authorized distinct linux key")
	}

	allowedSubset := skipJSONStream(t, pkg, "TestRuntimeContract/optional#01", "TestRuntimeContract/linux,arm64")
	if err := gatequality.RejectUnexpectedSkips(bytes.NewReader(allowedSubset), entries); err != nil {
		t.Fatalf("exact entries must authorize optional#01 and linux,arm64: %v", err)
	}

	err := gatequality.RejectUnexpectedSkips(bytes.NewReader(stream), entries)
	if err == nil || !strings.Contains(err.Error(), pkg+" TestRuntimeContract/optional") {
		t.Fatalf("distinct optional skip must remain unauthorized; got %v", err)
	}
	if strings.Contains(err.Error(), numberedKey) || strings.Contains(err.Error(), commaKey) {
		t.Fatalf("allowlisted exact skips must not be reported: %v", err)
	}

	entries[pkg+" TestRuntimeContract/optional"] = struct{}{}
	if err := gatequality.RejectUnexpectedSkips(bytes.NewReader(stream), entries); err != nil {
		t.Fatalf("all three exact entries must authorize the stream: %v", err)
	}
}

func TestCheckGoQualityRootAndSDKSkipGates(t *testing.T) {
	root := repoRoot(t)
	script, err := os.ReadFile(filepath.Join(root, "scripts", "check-go-quality.go"))
	if err != nil {
		t.Fatalf("read check-go-quality.go: %v", err)
	}
	checkout := t.TempDir()
	writeFixtureFile(t, checkout, "quality.go", string(script))
	writeFixtureFile(t, checkout, "go.mod", fmt.Sprintf(
		"module github.com/lonegunmanb/sofa/qcrepro\n\ngo 1.27.3\n\nrequire github.com/lonegunmanb/sofa v0.0.0\n\nreplace github.com/lonegunmanb/sofa => %q\n",
		filepath.ToSlash(root),
	))
	writeFixtureFile(t, checkout, "fixture/feature_test.go", `package fixture

import "testing"

func TestRuns(t *testing.T) {}

func TestRuntimeContract(t *testing.T) { t.Skip("ordinary optional prerequisite") }
`)
	writeFixtureFile(t, checkout, "nib/sdk/go/go.mod", "module github.com/lonegunmanb/sofa/nib/sdk/go\n\ngo 1.27.3\n")
	writeFixtureFile(t, checkout, "nib/sdk/go/plugin_test.go", `package sdk

import "testing"

func TestSDKRuntime(t *testing.T) { t.Skip("platform prerequisite") }
`)
	writeFixtureFile(t, checkout, "quality_test.go", rootSDKGateRegressionSource)

	runCommandOutput(t, checkout, "go", "test", "-count=1", "-run", "^Test(Root|SDK)SkipGateEnforcement$", "quality.go", "quality_test.go")
}

func skipJSONStream(t *testing.T, pkg string, tests ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, test := range tests {
		if err := enc.Encode(map[string]string{"Action": "skip", "Package": pkg, "Test": test}); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

func runCommandOutput(t *testing.T, dir, name string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = testEnv(os.Environ(), map[string]string{
		"CGO_ENABLED": "0",
		"GOFLAGS":     "-mod=mod",
		"GOWORK":      "off",
	})
	out, err := cmd.Output()
	if err == nil {
		return out
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		t.Fatalf("%s %s failed: %v\nstderr:\n%s", name, strings.Join(args, " "), err, exitErr.Stderr)
	}
	t.Fatalf("%s %s failed: %v", name, strings.Join(args, " "), err)
	return nil
}

func testEnv(base []string, updates map[string]string) []string {
	out := make([]string, 0, len(base)+len(updates))
	seen := make(map[string]struct{}, len(updates))
	for _, kv := range base {
		key, _, ok := strings.Cut(kv, "=")
		if ok {
			if value, replace := updates[key]; replace {
				if _, done := seen[key]; !done {
					out = append(out, key+"="+value)
					seen[key] = struct{}{}
				}
				continue
			}
		}
		out = append(out, kv)
	}
	for key, value := range updates {
		if _, done := seen[key]; !done {
			out = append(out, key+"="+value)
		}
	}
	return out
}

func writeFixtureFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root, err := filepath.Abs(filepath.Join(filepath.Dir(file), "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

const rootSDKGateRegressionSource = `package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRootSkipGateEnforcement(t *testing.T) {
	old := enforcePendingImpl
	defer func() { enforcePendingImpl = old }()
	t.Setenv("SOFA_SKIP_ALLOWLIST", "")
	t.Setenv("SOFA_SKIP_ALLOWLIST_FILE", "")

	enforcePendingImpl = true
	err := runRootGoTestWithBudget(io.Discard, os.Environ(), "1", []string{"./fixture"})
	if err == nil || !strings.Contains(err.Error(), "github.com/lonegunmanb/sofa/qcrepro/fixture TestRuntimeContract") {
		t.Fatalf("enforced root gate must reject and name TestRuntimeContract; got %v", err)
	}

	allowPath := filepath.Join(t.TempDir(), "skip-allowlist.txt")
	if err := os.WriteFile(allowPath, []byte("github.com/lonegunmanb/sofa/qcrepro/fixture TestRuntimeContract\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOFA_SKIP_ALLOWLIST_FILE", allowPath)
	if err := runRootGoTestWithBudget(io.Discard, os.Environ(), "1", []string{"./fixture"}); err != nil {
		t.Fatalf("exact allowlist entry must pass root gate: %v", err)
	}

	t.Setenv("SOFA_SKIP_ALLOWLIST_FILE", "")
	enforcePendingImpl = false
	if err := runRootGoTestWithBudget(io.Discard, os.Environ(), "1", []string{"./fixture"}); err != nil {
		t.Fatalf("enforcement off must preserve passing root gate: %v", err)
	}
}

func TestSDKSkipGateEnforcement(t *testing.T) {
	old := enforcePendingImpl
	defer func() { enforcePendingImpl = old }()
	t.Setenv("SOFA_SKIP_ALLOWLIST", "")
	t.Setenv("SOFA_SKIP_ALLOWLIST_FILE", "")

	gate, ok := findSDKGate(t)
	if !ok {
		t.Fatal("SDK test gate is missing")
	}
	enforcePendingImpl = true
	err := gate.fn(io.Discard)
	if err == nil || !strings.Contains(err.Error(), "github.com/lonegunmanb/sofa/nib/sdk/go TestSDKRuntime") {
		t.Fatalf("enforced SDK gate must reject and name TestSDKRuntime; got %v", err)
	}

	allowPath := filepath.Join(t.TempDir(), "skip-allowlist.txt")
	if err := os.WriteFile(allowPath, []byte("github.com/lonegunmanb/sofa/nib/sdk/go TestSDKRuntime\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOFA_SKIP_ALLOWLIST_FILE", allowPath)
	if err := gate.fn(io.Discard); err != nil {
		t.Fatalf("exact allowlist entry must pass SDK gate: %v", err)
	}

	t.Setenv("SOFA_SKIP_ALLOWLIST_FILE", "")
	enforcePendingImpl = false
	if err := gate.fn(io.Discard); err != nil {
		t.Fatalf("enforcement off must preserve passing SDK gate: %v", err)
	}
}

func findSDKGate(t *testing.T) (namedGate, bool) {
	t.Helper()
	for _, gate := range buildTestGates(os.Environ(), qualityScope{lintHarnessSDK: true}) {
		if gate.name == "go test (nib/sdk/go)" {
			return gate, true
		}
	}
	return namedGate{}, false
}
`
