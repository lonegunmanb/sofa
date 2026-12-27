package gatequality_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lonegunmanb/sofa/internal/gatequality"
)

func TestHookspurityAffectedCoversGeneratedAdaptersAnywhereInRootModule(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		changed []string
		want    bool
	}{
		{"internal worker generated adapter logic", []string{"internal/worker/gen/admission/logic.go"}, true},
		{"windows separator generated adapter logic", []string{`internal\worker\gen\admission\logic.go`}, true},
		{"internal worker generated adapter sibling", []string{"internal/worker/gen/admission/effects.go"}, false},
		{"root-level generated adapter logic", []string{"gen/admission/logic.go"}, true},
		{"legacy actor tree", []string{"internal/actor/gen/merge/logic.go"}, true},
		{"nib worker domain", []string{"nib/worker/gen/workerstate/domain/worker.go"}, true},
		{"analyzer source", []string{"tools/linters/hookspurity/analyzer.go"}, true},
		{"cli source", []string{"cmd/hookspurity/main.go"}, true},
		{"unrelated path", []string{"docs/readme.md"}, false},
		{"adapter test file", []string{"internal/worker/gen/admission/logic_test.go"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := gatequality.HookspurityAffected(tc.changed); got != tc.want {
				t.Fatalf("HookspurityAffected(%v) = %v, want %v", tc.changed, got, tc.want)
			}
		})
	}
}

type hookspurityWorkflow struct {
	On struct {
		Push struct {
			Paths []string `yaml:"paths"`
		} `yaml:"push"`
		PullRequest struct {
			Paths []string `yaml:"paths"`
		} `yaml:"pull_request"`
	} `yaml:"on"`
	Jobs struct {
		Formal struct {
			Steps []struct {
				Name string `yaml:"name"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"formal"`
	} `yaml:"jobs"`
}

func TestHookspurityGateCoversGeneratedAdaptersLocallyAndInCI(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "formal-actor-specs.yml"))
	if err != nil {
		t.Fatalf("read formal-actor-specs workflow: %v", err)
	}
	var workflow hookspurityWorkflow
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatalf("parse formal-actor-specs workflow: %v", err)
	}

	const adapterPath = "internal/worker/gen/admission/logic.go"
	for _, tc := range []struct {
		name  string
		paths []string
	}{
		{"push", workflow.On.Push.Paths},
		{"pull_request", workflow.On.PullRequest.Paths},
	} {
		matched := false
		for _, pattern := range tc.paths {
			if githubPathPatternMatch(pattern, adapterPath) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("%s path filters %v do not trigger on %s", tc.name, tc.paths, adapterPath)
		}
	}

	purityRun := ""
	for _, step := range workflow.Jobs.Formal.Steps {
		if step.Name == "Hook purity" {
			purityRun = strings.TrimSpace(step.Run)
			break
		}
	}
	if purityRun != "go run ./cmd/hookspurity ./..." {
		t.Fatalf("Hook purity step = %q, want root-module ./... coverage", purityRun)
	}

	scriptRaw, err := os.ReadFile(filepath.Join(root, "scripts", "check-go-quality.go"))
	if err != nil {
		t.Fatalf("read check-go-quality.go: %v", err)
	}
	script := string(scriptRaw)
	for _, snippet := range []string{
		`return gatequality.HookspurityAffected(scope.changedFiles)`,
		`exec.Command("go", "run", "./cmd/hookspurity", "./...")`,
	} {
		if !strings.Contains(script, snippet) {
			t.Errorf("scripts/check-go-quality.go is missing %q", snippet)
		}
	}
}

func githubPathPatternMatch(pattern, file string) bool {
	var re strings.Builder
	re.WriteString("^")
	for i := 0; i < len(pattern); {
		switch {
		case strings.HasPrefix(pattern[i:], "**/"):
			re.WriteString("(?:.*/)?")
			i += 3
		case strings.HasPrefix(pattern[i:], "**"):
			re.WriteString(".*")
			i += 2
		case pattern[i] == '*':
			re.WriteString("[^/]*")
			i++
		case pattern[i] == '?':
			re.WriteString("[^/]")
			i++
		default:
			re.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
			i++
		}
	}
	re.WriteString("$")
	return regexp.MustCompile(re.String()).MatchString(file)
}
