package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Dir(filepath.Dir(file))
}

func loadYAML(t *testing.T, rel string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}
	return doc
}

func object(t *testing.T, value any, label string) map[string]any {
	t.Helper()
	got, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("%s is %T, want object", label, value)
	}
	return got
}

func list(t *testing.T, value any, label string) []any {
	t.Helper()
	got, ok := value.([]any)
	if !ok {
		t.Fatalf("%s is %T, want list", label, value)
	}
	return got
}

func str(t *testing.T, value any, label string) string {
	t.Helper()
	got, ok := value.(string)
	if !ok {
		t.Fatalf("%s is %T, want string", label, value)
	}
	return got
}

func stringsOf(t *testing.T, value any, label string) []string {
	t.Helper()
	items := list(t, value, label)
	out := make([]string, 0, len(items))
	for i, item := range items {
		out = append(out, str(t, item, label+"["+strconv.Itoa(i)+"]"))
	}
	return out
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestGoReleaserConfig(t *testing.T) {
	doc := loadYAML(t, ".goreleaser.yaml")
	if version, ok := doc["version"].(int); !ok || version != 2 {
		t.Fatalf("version = %#v, want 2", doc["version"])
	}

	before := object(t, doc["before"], "before")
	if hooks := stringsOf(t, before["hooks"], "before.hooks"); !containsString(hooks, "go run ./scripts/build-webui.go") {
		t.Fatalf("before.hooks = %v", hooks)
	}

	builds := list(t, doc["builds"], "builds")
	var sofa map[string]any
	for _, raw := range builds {
		build := object(t, raw, "builds[]")
		if str(t, build["main"], "builds[].main") == "./cmd/sofa" {
			sofa = build
			break
		}
	}
	if sofa == nil {
		t.Fatal("missing ./cmd/sofa build")
	}
	if env := stringsOf(t, sofa["env"], "builds[].env"); !containsString(env, "CGO_ENABLED=0") {
		t.Fatalf("env = %v", env)
	}
	if goos := stringsOf(t, sofa["goos"], "builds[].goos"); !containsString(goos, "linux") || !containsString(goos, "darwin") || !containsString(goos, "windows") {
		t.Fatalf("goos = %v", goos)
	}
	if goarch := stringsOf(t, sofa["goarch"], "builds[].goarch"); !containsString(goarch, "amd64") || !containsString(goarch, "arm64") {
		t.Fatalf("goarch = %v", goarch)
	}
	ldflags := strings.Join(stringsOf(t, sofa["ldflags"], "builds[].ldflags"), " ")
	for _, want := range []string{
		"github.com/lonegunmanb/sofa/internal/version.Version={{.Tag}}",
		"github.com/lonegunmanb/sofa/internal/version.Commit={{.Commit}}",
		"github.com/lonegunmanb/sofa/internal/version.Date={{.Date}}",
	} {
		if !strings.Contains(ldflags, want) {
			t.Fatalf("ldflags %q missing %q", ldflags, want)
		}
	}

	archives := list(t, doc["archives"], "archives")
	archive := object(t, archives[0], "archives[0]")
	if got := str(t, archive["name_template"], "archives[0].name_template"); got != "sofa_{{ .Tag }}_{{ .Os }}_{{ .Arch }}" {
		t.Fatalf("name_template = %q", got)
	}
	if formats := stringsOf(t, archive["formats"], "archives[0].formats"); !containsString(formats, "tar.gz") {
		t.Fatalf("formats = %v", formats)
	}
	overrides := list(t, archive["format_overrides"], "archives[0].format_overrides")
	windows := object(t, overrides[0], "format_overrides[0]")
	if str(t, windows["goos"], "format_overrides[0].goos") != "windows" {
		t.Fatalf("override goos = %#v", windows["goos"])
	}
	if formats := stringsOf(t, windows["formats"], "format_overrides[0].formats"); !containsString(formats, "zip") {
		t.Fatalf("windows formats = %v", formats)
	}

	checksum := object(t, doc["checksum"], "checksum")
	if got := str(t, checksum["name_template"], "checksum.name_template"); got != "checksums.txt" {
		t.Fatalf("checksum name = %q", got)
	}
	release := object(t, doc["release"], "release")
	extras := list(t, release["extra_files"], "release.extra_files")
	if got := str(t, object(t, extras[0], "extra_files[0]")["glob"], "extra_files[0].glob"); got != "release-plugins/*.zip" {
		t.Fatalf("extra_files glob = %q", got)
	}
}

func TestReleaseWorkflow(t *testing.T) {
	doc := loadYAML(t, ".github/workflows/release.yml")
	on := object(t, doc["on"], "on")
	tags := stringsOf(t, object(t, on["push"], "on.push")["tags"], "on.push.tags")
	if len(tags) != 1 || tags[0] != "v[0-9]+.[0-9]+.[0-9]+*" {
		t.Fatalf("push tags = %v", tags)
	}
	if _, ok := on["workflow_dispatch"]; !ok {
		t.Fatal("workflow_dispatch trigger missing")
	}

	permissions := object(t, doc["permissions"], "permissions")
	for _, key := range []string{"contents", "id-token", "attestations"} {
		if got := str(t, permissions[key], "permissions."+key); got != "write" {
			t.Fatalf("permissions.%s = %q, want write", key, got)
		}
	}

	jobs := object(t, doc["jobs"], "jobs")
	build := object(t, jobs["build-plugins"], "jobs.build-plugins")
	strategy := object(t, build["strategy"], "build-plugins.strategy")
	matrix := object(t, strategy["matrix"], "build-plugins.strategy.matrix")
	include := list(t, matrix["include"], "matrix.include")
	if len(include) != 18 {
		t.Fatalf("matrix include has %d entries, want 18", len(include))
	}
	combos := map[string]bool{}
	for _, raw := range include {
		entry := object(t, raw, "matrix.include[]")
		key := str(t, entry["plugin"], "plugin") + "/" + str(t, entry["os"], "os") + "/" + str(t, entry["arch"], "arch")
		combos[key] = true
		if str(t, entry["runner"], "runner") == "" {
			t.Fatalf("matrix entry %s has no runner", key)
		}
	}
	for _, plugin := range []string{"copilot", "codex", "claude"} {
		for _, osName := range []string{"linux", "darwin", "windows"} {
			for _, arch := range []string{"amd64", "arm64"} {
				if !combos[plugin+"/"+osName+"/"+arch] {
					t.Fatalf("missing matrix combination %s/%s/%s", plugin, osName, arch)
				}
			}
		}
	}

	buildSteps := list(t, build["steps"], "build-plugins.steps")
	if !stepUses(buildSteps, "actions/upload-artifact@v4") {
		t.Fatal("build-plugins must upload plugin ZIP artifacts")
	}

	release := object(t, jobs["release"], "jobs.release")
	needs := release["needs"]
	if needs != "build-plugins" {
		if values := stringsOf(t, needs, "release.needs"); !containsString(values, "build-plugins") {
			t.Fatalf("release.needs = %#v", needs)
		}
	}
	releaseSteps := list(t, release["steps"], "release.steps")
	for _, action := range []string{
		"actions/checkout@v4",
		"actions/download-artifact@v4",
		"actions/setup-go@v5",
		"actions/setup-node@v4",
		"goreleaser/goreleaser-action@v6",
		"actions/attest-build-provenance@v2",
	} {
		if !stepUses(releaseSteps, action) {
			t.Fatalf("release steps missing %s", action)
		}
	}
	if !stepRunContains(releaseSteps, "npm --prefix web ci") {
		t.Fatal("release steps must install web dependencies before the GoReleaser web hook runs")
	}
}

func stepUses(steps []any, action string) bool {
	for _, raw := range steps {
		step, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if use, _ := step["uses"].(string); use == action {
			return true
		}
	}
	return false
}

func stepRunContains(steps []any, want string) bool {
	for _, raw := range steps {
		step, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if command, _ := step["run"].(string); strings.Contains(command, want) {
			return true
		}
	}
	return false
}
