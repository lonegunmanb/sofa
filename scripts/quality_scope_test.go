package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/scripts/qualityscope"
)

func TestQualityScopeSelectsPluginEventGuardForPluginOnlyDiffs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		changed   []string
		wantCodex bool
		wantCop   bool
	}{
		{
			name:      "codex server only",
			changed:   []string{"plugins/sofa-harness-codex/internal/server/server.go"},
			wantCodex: true,
		},
		{
			name:    "copilot server only",
			changed: []string{"plugins/sofa-harness-copilot/internal/server/server.go"},
			wantCop: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sel := qualityscope.Select(tc.changed)
			if sel.Full {
				t.Fatal("plugin-only diff must stay incremental")
			}
			if sel.LintCodex != tc.wantCodex || sel.LintCopilot != tc.wantCop {
				t.Fatalf("lint flags = codex:%v copilot:%v, want codex:%v copilot:%v",
					sel.LintCodex, sel.LintCopilot, tc.wantCodex, tc.wantCop)
			}
			if !slices.Contains(sel.AddDirs, "scripts") {
				t.Fatalf("AddDirs = %v, must include scripts so the root event-emission guard runs", sel.AddDirs)
			}
			if !slices.Contains(sel.AddDirs, "examples") {
				t.Fatalf("AddDirs = %v, must include examples", sel.AddDirs)
			}
		})
	}
}

func TestQualityScopeSelectionClassification(t *testing.T) {
	t.Parallel()

	if sel := qualityscope.Select([]string{"go.mod"}); !sel.Full {
		t.Fatal("go.mod change must request a full gate")
	}
	if sel := qualityscope.Select([]string{"go.sum"}); !sel.Full {
		t.Fatal("go.sum change must request a full gate")
	}
	for _, path := range []string{".golangci.yml", "scripts/check-go-quality.go"} {
		sel := qualityscope.Select([]string{path})
		if sel.Full {
			t.Fatalf("%s change must not force full tests", path)
		}
		if !sel.LintAll {
			t.Fatalf("%s change must request full lint", path)
		}
		if !sel.LintCodex || !sel.LintCopilot || !sel.LintHarnessSDK {
			t.Fatalf("%s lint selection = %+v, want all module linters enabled", path, sel)
		}
	}
	if sel := qualityscope.Select([]string{"docs/notes.md"}); sel.NonDocChanged {
		t.Fatal("docs-only change must not mark non-doc changes")
	}
	sel := qualityscope.Select([]string{"nib/sdk/go/harnessv2/client.go"})
	if !sel.LintHarnessSDK || !sel.RunNibBoundary {
		t.Fatalf("nib/sdk/go change selection = %+v", sel)
	}
	if len(sel.AddDirs) != 0 {
		t.Fatalf("nib/sdk/go change must not add root dirs: %v", sel.AddDirs)
	}
}

func TestPureGoEnvUnifiesCGO(t *testing.T) {
	t.Parallel()

	got := qualityscope.PureGoEnv([]string{"PATH=/bin", "cgo_enabled=1", "CGO_ENABLED=1", "GOFLAGS=-mod=mod"})
	want := []string{"PATH=/bin", "CGO_ENABLED=0", "GOFLAGS=-mod=mod"}
	if !slices.Equal(got, want) {
		t.Fatalf("PureGoEnv = %v, want %v", got, want)
	}
	got = qualityscope.PureGoEnv([]string{"PATH=/bin"})
	if !slices.Contains(got, "CGO_ENABLED=0") {
		t.Fatalf("PureGoEnv did not add CGO_ENABLED=0: %v", got)
	}
}

func TestBoundaryEnvRestoresHostCGO(t *testing.T) {
	t.Parallel()

	host := []string{"PATH=/bin", "CGO_ENABLED=1", "GOFLAGS=-mod=mod"}
	pure := qualityscope.PureGoEnv(host)
	if !slices.Contains(pure, "CGO_ENABLED=0") {
		t.Fatalf("PureGoEnv = %v, want CGO_ENABLED=0", pure)
	}
	got := qualityscope.BoundaryEnv(pure, host)
	if !slices.Equal(got, host) {
		t.Fatalf("BoundaryEnv = %v, want host env %v", got, host)
	}
	noHostCGO := []string{"PATH=/bin"}
	got = qualityscope.BoundaryEnv(pure, noHostCGO)
	if slices.ContainsFunc(got, func(kv string) bool { return strings.HasPrefix(kv, "CGO_ENABLED=") }) {
		t.Fatalf("BoundaryEnv with unset host CGO must remove CGO_ENABLED: %v", got)
	}
}

func TestBoundaryEnvPreservesCGOTaggedBoundaryCoverage(t *testing.T) {
	root := repoRoot(t)
	binName := "nibboundary"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	bin := filepath.Join(t.TempDir(), binName)
	build := exec.Command("go", "build", "-o", bin, "./cmd/nibboundary")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build nibboundary: %v\n%s", err, out)
	}

	dir := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	writeFile("go.mod", "module github.com/lonegunmanb/sofa\n\ngo 1.27\n")
	writeFile("internal/native/native.go", "package native\n\nfunc Marker() string { return \"native\" }\n")
	writeFile("nib/sysinfo/sysinfo.go", "package sysinfo\n\nfunc Version() string { return \"pure-go\" }\n")
	writeFile("nib/sysinfo/native.go", "//go:build cgo\n\npackage sysinfo\n\nimport _ \"github.com/lonegunmanb/sofa/internal/native\"\n")

	hostEnv := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(strings.ToUpper(kv), "CGO_ENABLED=") {
			continue
		}
		hostEnv = append(hostEnv, kv)
	}
	hostEnv = append(hostEnv, "CGO_ENABLED=1")
	pureEnv := qualityscope.PureGoEnv(hostEnv)
	boundaryEnv := qualityscope.BoundaryEnv(pureEnv, hostEnv)

	run := func(env []string) (string, error) {
		cmd := exec.Command(bin, "./nib/...")
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	out, err := run(boundaryEnv)
	if err == nil || !strings.Contains(out, "NIB001") {
		t.Fatalf("nibboundary with host CGO build context must report NIB001 for cgo-tagged file: err=%v out=%s", err, out)
	}
	out, err = run(pureEnv)
	if err != nil || strings.Contains(out, "NIB001") {
		t.Fatalf("pure-Go env should skip cgo-tagged file (proves regression context): err=%v out=%s", err, out)
	}
}

func TestPlanOverlapChecks(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		full         bool
		nibTriggered bool
		hasNib       bool
		wantNib      bool
	}{
		{name: "full with nib", full: true, hasNib: true, wantNib: true},
		{name: "incremental nib change", nibTriggered: true, hasNib: true, wantNib: true},
		{name: "incremental non-nib change", hasNib: true, wantNib: false},
		{name: "nib trigger without nib dir", nibTriggered: true, hasNib: false, wantNib: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan := qualityscope.PlanOverlapChecks(tc.full, tc.nibTriggered, tc.hasNib)
			if plan.NibBoundary != tc.wantNib {
				t.Fatalf("NibBoundary = %v, want %v", plan.NibBoundary, tc.wantNib)
			}
			if !plan.Deadcode {
				t.Fatal("Deadcode must always overlap go test")
			}
		})
	}
}
