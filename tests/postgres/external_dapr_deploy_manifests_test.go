package postgres_e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"gopkg.in/yaml.v3"
)

const (
	deployManifestReadmePath     = "deploy/external-dapr-postgres/README.md"
	deployManifestDockerfilePath = "deploy/external-dapr-postgres/Dockerfile"
	deployManifestDSNEnv         = "SOFA_TEST_POSTGRES_DSN"
	deployManifestFallbackDSNEnv = "NIB_TEST_POSTGRES_DSN"
	deployManifestRequireEnv     = "NIB_REQUIRE_POSTGRES_E2E"
	deployManifestFallbackReqEnv = "SOFA_REQUIRE_POSTGRES_E2E"
)

var (
	deployManifestBuildLineRe = regexp.MustCompile(`(?m)^\s*#?\s*(?:docker|podman)\s+build\b[^\n]*`)
	deployManifestBuildTagRe  = regexp.MustCompile(`(?:^|\s)-t(?:\s+|=)([^\s\\]+)`)
	deployManifestCopyBinRe   = regexp.MustCompile(`(?m)^COPY\s+--from=\S+\s+\S*/([A-Za-z0-9._-]+)\s+/usr/local/bin/([A-Za-z0-9._-]+)\s*$`)
)

type deployManifestContainer struct {
	Name    string   `yaml:"name"`
	Image   string   `yaml:"image"`
	Command []string `yaml:"command"`
}

type deployManifestDoc struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		InitContainers []deployManifestContainer `yaml:"initContainers"`
		Containers     []deployManifestContainer `yaml:"containers"`
		Template       struct {
			Spec struct {
				InitContainers []deployManifestContainer `yaml:"initContainers"`
				Containers     []deployManifestContainer `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

// TestExternalDaprPostgresDeploymentManifestsUsePackagedBinaries locks in the
// deployment guide's image/command pairing. The referenced image is built from
// deploy/external-dapr-postgres/Dockerfile, which must install both sofa and nib,
// and every documented Kubernetes command must start successfully with --help.
func TestExternalDaprPostgresDeploymentManifestsUsePackagedBinaries(t *testing.T) {
	root := deployManifestRepoRoot(t)
	readme := deployManifestReadFile(t, root, deployManifestReadmePath)
	dockerfile := deployManifestReadFile(t, root, deployManifestDockerfilePath)

	containers := deployManifestParseContainers(t, readme)
	if len(containers) == 0 {
		t.Fatalf("%s contains no Kubernetes Job/Pod containers", deployManifestReadmePath)
	}

	documentedImages := deployManifestBuildImages(t, readme)
	if len(documentedImages) == 0 {
		t.Fatalf("%s must document a docker/podman build command using %s and a -t image tag", deployManifestReadmePath, deployManifestDockerfilePath)
	}

	installed := deployManifestInstalledExecutables(t, dockerfile)
	seenExecutables := make(map[string]bool)
	for _, container := range containers {
		if container.Image == "" {
			t.Errorf("container %q has no image", container.Name)
		} else if !documentedImages[container.Image] {
			t.Errorf("container %q uses image %q, which is not produced by the documented build command %v", container.Name, container.Image, deployManifestSortedKeys(documentedImages))
		}
		if len(container.Command) == 0 {
			t.Errorf("container %q has no command", container.Name)
			continue
		}
		executable := container.Command[0]
		seenExecutables[executable] = true
		if !installed[executable] {
			t.Errorf("container %q invokes %q, but %s does not install /usr/local/bin/%s", container.Name, executable, deployManifestDockerfilePath, executable)
		}
	}
	for _, required := range []string{"nib", "sofa"} {
		if !seenExecutables[required] {
			t.Errorf("documented Kubernetes examples must invoke the %q executable", required)
		}
	}

	binaries := deployManifestBuildBinaries(t, root, seenExecutables)
	for _, container := range containers {
		deployManifestAssertHelp(t, root, binaries[container.Command[0]], container)
	}
	deployManifestRunMigrations(t, root, binaries, containers)
}

func deployManifestRepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}

func deployManifestReadFile(t *testing.T, root, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(raw)
}

func deployManifestParseContainers(t *testing.T, readme string) []deployManifestContainer {
	t.Helper()
	var containers []deployManifestContainer
	for _, block := range deployManifestYAMLBlocks(readme) {
		decoder := yaml.NewDecoder(strings.NewReader(block))
		for {
			var doc deployManifestDoc
			err := decoder.Decode(&doc)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("parse documented Kubernetes YAML: %v\n%s", err, block)
			}
			if doc.Kind != "Job" && doc.Kind != "Pod" {
				continue
			}
			containers = append(containers, doc.Spec.InitContainers...)
			containers = append(containers, doc.Spec.Containers...)
			containers = append(containers, doc.Spec.Template.Spec.InitContainers...)
			containers = append(containers, doc.Spec.Template.Spec.Containers...)
		}
	}
	return containers
}

func deployManifestYAMLBlocks(markdown string) []string {
	var blocks []string
	var current strings.Builder
	inBlock := false
	for _, line := range strings.Split(markdown, "\n") {
		trimmed := strings.TrimSpace(line)
		if !inBlock {
			if trimmed == "```yaml" || trimmed == "```yml" {
				inBlock = true
				current.Reset()
			}
			continue
		}
		if trimmed == "```" {
			blocks = append(blocks, current.String())
			inBlock = false
			continue
		}
		current.WriteString(line)
		current.WriteString("\n")
	}
	return blocks
}

func deployManifestBuildImages(t *testing.T, readme string) map[string]bool {
	t.Helper()
	images := make(map[string]bool)
	for _, line := range deployManifestBuildLineRe.FindAllString(readme, -1) {
		if !strings.Contains(line, "-f "+deployManifestDockerfilePath) &&
			!strings.Contains(line, "-f="+deployManifestDockerfilePath) {
			continue
		}
		for _, match := range deployManifestBuildTagRe.FindAllStringSubmatch(line, -1) {
			tag := strings.Trim(match[1], `"'`)
			if tag != "" {
				images[tag] = true
			}
		}
	}
	return images
}

func deployManifestInstalledExecutables(t *testing.T, dockerfile string) map[string]bool {
	t.Helper()
	installed := make(map[string]bool)
	for _, match := range deployManifestCopyBinRe.FindAllStringSubmatch(dockerfile, -1) {
		if match[1] != match[2] {
			t.Errorf("Dockerfile copies %q to /usr/local/bin/%q; want matching executable names", match[1], match[2])
		}
		installed[match[2]] = true
	}
	for _, source := range []string{"./cmd/sofa", "./nib/cmd/nib"} {
		if !strings.Contains(dockerfile, source) {
			t.Errorf("%s must build %s", deployManifestDockerfilePath, source)
		}
	}
	return installed
}

func deployManifestBuildBinaries(t *testing.T, root string, executables map[string]bool) map[string]string {
	t.Helper()
	sources := map[string]string{"sofa": "./cmd/sofa", "nib": "./nib/cmd/nib"}
	outDir := t.TempDir()
	built := make(map[string]string, len(executables))
	for _, executable := range deployManifestSortedKeys(executables) {
		source, ok := sources[executable]
		if !ok {
			t.Fatalf("documented executable %q has no known source package", executable)
		}
		binaryPath := filepath.Join(outDir, executable)
		if runtime.GOOS == "windows" {
			binaryPath += ".exe"
		}
		cmd := exec.Command("go", "build", "-trimpath", "-o", binaryPath, source)
		cmd.Dir = root
		cmd.Env = deployManifestWithEnv(os.Environ(), "CGO_ENABLED", "0")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("build %s (%s): %v\n%s", executable, source, err, stderr.String())
		}
		built[executable] = binaryPath
	}
	return built
}

func deployManifestAssertHelp(t *testing.T, root, binary string, container deployManifestContainer) {
	t.Helper()
	args := append(append([]string{}, container.Command[1:]...), "--help")
	stdout, stderr, err := deployManifestExec(t, root, binary, args, os.Environ())
	if err != nil {
		t.Fatalf("container %q command %q --help failed: %v\nstdout:\n%s\nstderr:\n%s", container.Name, strings.Join(container.Command, " "), err, stdout, stderr)
	}
	if !strings.Contains(stdout, "Usage:") {
		t.Errorf("container %q command %q --help did not print Usage:\n%s", container.Name, strings.Join(container.Command, " "), stdout)
	}
}

func deployManifestRunMigrations(t *testing.T, root string, binaries map[string]string, containers []deployManifestContainer) {
	t.Helper()
	var migrations []deployManifestContainer
	for _, container := range containers {
		if len(container.Command) >= 3 && container.Command[1] == "db" && container.Command[2] == "migrate" {
			migrations = append(migrations, container)
		}
	}
	if len(migrations) == 0 {
		t.Fatal("documented Kubernetes examples must include a db migrate Job")
	}

	dsn := strings.TrimSpace(os.Getenv(deployManifestDSNEnv))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv(deployManifestFallbackDSNEnv))
	}
	if dsn == "" {
		if deployManifestEnvTrue(deployManifestRequireEnv) || deployManifestEnvTrue(deployManifestFallbackReqEnv) {
			t.Fatal("disposable-schema migration verification requires SOFA_TEST_POSTGRES_DSN or NIB_TEST_POSTGRES_DSN when NIB_REQUIRE_POSTGRES_E2E=1")
		}
		t.Log("skipping disposable-schema migration execution: no PostgreSQL DSN configured")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect disposable PostgreSQL: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })

	for _, container := range migrations {
		schema := deployManifestDisposableSchema(t)
		t.Cleanup(func() {
			dropCtx, dropCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer dropCancel()
			if _, dropErr := admin.Exec(dropCtx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); dropErr != nil {
				t.Logf("drop disposable schema %s: %v", schema, dropErr)
			}
		})
		env := deployManifestMigrationEnv(dsn, schema)
		args := container.Command[1:]
		stdout, stderr, err := deployManifestExec(t, root, binaries[container.Command[0]], args, env)
		if err != nil {
			t.Fatalf("container %q migration command %q failed: %v\nstdout:\n%s\nstderr:\n%s", container.Name, strings.Join(container.Command, " "), err, stdout, stderr)
		}
		deployManifestAssertMigrationAction(t, container, stdout, "")
		stdout, stderr, err = deployManifestExec(t, root, binaries[container.Command[0]], args, env)
		if err != nil {
			t.Fatalf("container %q idempotent migration command %q failed: %v\nstdout:\n%s\nstderr:\n%s", container.Name, strings.Join(container.Command, " "), err, stdout, stderr)
		}
		deployManifestAssertMigrationAction(t, container, stdout, "up_to_date")
		deployManifestAssertTables(t, ctx, admin, schema, container)
	}
}

func deployManifestAssertMigrationAction(t *testing.T, container deployManifestContainer, stdout, wantAction string) {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		t.Fatalf("container %q migration output is not JSON: %v\n%s", container.Name, err, stdout)
	}
	action, _ := payload["action"].(string)
	if action == "" {
		t.Fatalf("container %q migration output missing action: %s", container.Name, stdout)
	}
	if wantAction != "" && action != wantAction {
		t.Fatalf("container %q migration action = %q, want %q", container.Name, action, wantAction)
	}
}

func deployManifestAssertTables(t *testing.T, ctx context.Context, admin *pgx.Conn, schema string, container deployManifestContainer) {
	t.Helper()
	for _, table := range []string{"nib_schema_migrations", "nib_runs"} {
		var exists bool
		err := admin.QueryRow(ctx,
			"SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema=$1 AND table_name=$2)",
			schema, table,
		).Scan(&exists)
		if err != nil {
			t.Fatalf("container %q query table %s: %v", container.Name, table, err)
		}
		if !exists {
			t.Errorf("container %q migration did not create %s.%s", container.Name, schema, table)
		}
	}
}

func deployManifestDisposableSchema(t *testing.T) string {
	t.Helper()
	random := make([]byte, 6)
	if _, err := rand.Read(random); err != nil {
		t.Fatalf("generate disposable schema suffix: %v", err)
	}
	return fmt.Sprintf("sofa_deploy_%s", hex.EncodeToString(random))
}

func deployManifestMigrationEnv(dsn, schema string) []string {
	env := os.Environ()
	env = deployManifestWithEnv(env, "NIB_POSTGRES_DSN", dsn)
	env = deployManifestWithEnv(env, "NIB_POSTGRES_SCHEMA", schema)
	env = deployManifestWithEnv(env, "SOFA_POSTGRES_DSN", dsn)
	env = deployManifestWithEnv(env, "SOFA_POSTGRES_SCHEMA", schema)
	return env
}

func deployManifestExec(t *testing.T, root, binary string, args, env []string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = root
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func deployManifestWithEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			out = append(out, entry)
		}
	}
	return append(out, prefix+value)
}

func deployManifestEnvTrue(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func deployManifestSortedKeys(values map[string]bool) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
