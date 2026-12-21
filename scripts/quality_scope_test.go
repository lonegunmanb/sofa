package main

import (
	"slices"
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
