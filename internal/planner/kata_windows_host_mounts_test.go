package planner

import (
	"fmt"
	"path/filepath"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// kataHostMountTree is an in-memory host filesystem so Plan-time mount inspection stays
// deterministic on Linux and Windows.
type kataHostMountTree map[string][]sandboxspec.HostDirEntry

func (tree kataHostMountTree) read(dir string) ([]sandboxspec.HostDirEntry, error) {
	entries, ok := tree[dir]
	if !ok {
		return nil, fmt.Errorf("host directory %q does not exist", dir)
	}
	return entries, nil
}

func kataHostFiles(count int) []sandboxspec.HostDirEntry {
	entries := make([]sandboxspec.HostDirEntry, 0, count)
	for index := 0; index < count; index++ {
		entries = append(entries, sandboxspec.HostDirEntry{Name: fmt.Sprintf("file-%03d", index)})
	}
	return entries
}

func kataSandboxHCL(runtimeName, mountSource string) string {
	network := "none"
	if runtimeName == "katacontainer" {
		network = "bridge"
	}
	return fmt.Sprintf(`
sandbox "env" {
  runtime = %q
  image   = "ghcr.io/example/base:1"
  network = %q

  mount {
    source    = %q
    target    = "/go/pkg/mod"
    read_only = true
  }
}
`, runtimeName, network, mountSource)
}

func planKataWorkerMount(t *testing.T, hostOS, runtimeName, mountSource string, tree kataHostMountTree) (*SofaConfig, error) {
	t.Helper()

	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/project.git"
  branch = "main"
}
`+kataSandboxHCL(runtimeName, mountSource)+`
harness "local" {}

worker "work" {
  upstream      = { source = source.project, ref = "main" }
  model         = "test-model"
  system_prompt = "do work"
}
`)

	cfg := newTestPlanner(t, dir, nil)
	cfg.hostOS = hostOS
	cfg.kataHostDirReader = tree.read
	initPlanner(t, cfg, dir)
	return cfg, cfg.RunPlan()
}

func TestPlanRejectsKataWindowsHostMountOverEntryLimit(t *testing.T) {
	t.Parallel()

	source := filepath.Join("C:", "Users", "dev", "go", "pkg", "mod")
	tree := kataHostMountTree{source: kataHostFiles(sandboxspec.KataWindowsHostMountEntryLimit)}

	_, err := planKataWorkerMount(t, "windows", "katacontainer", source, tree)
	require.Error(t, err)

	message := err.Error()
	assert.Contains(t, message, "sandbox.env")
	assert.Contains(t, message, `"katacontainer"`)
	assert.Contains(t, message, fmt.Sprintf("%q", source))
	assert.Contains(t, message, "/go/pkg/mod")
	assert.Contains(t, message, "500 direct entries")
	assert.Contains(t, message, "readdir truncation")
	assert.Contains(t, message, "go_mod_cache_dir")
	assert.Contains(t, message, "WSL2-native ext4")
}

func TestPlanAllowsKataWindowsHostMountUnderEntryLimit(t *testing.T) {
	t.Parallel()

	root := filepath.Join("C:", "Users", "dev", "go", "pkg", "mod")
	sub := filepath.Join(root, "example.com")
	tree := kataHostMountTree{
		root: append([]sandboxspec.HostDirEntry{{Name: "example.com", IsDir: true}}, kataHostFiles(10)...),
		sub:  kataHostFiles(20),
	}

	_, err := planKataWorkerMount(t, "windows", "katacontainer", root, tree)
	require.NoError(t, err)
}

func TestPlanIgnoresKataHostMountOnNonWindowsHost(t *testing.T) {
	t.Parallel()

	source := filepath.Join("/host", "go", "pkg", "mod")
	tree := kataHostMountTree{source: kataHostFiles(sandboxspec.KataWindowsHostMountEntryLimit * 2)}

	_, err := planKataWorkerMount(t, "linux", "katacontainer", source, tree)
	require.NoError(t, err)
}

func TestPlanIgnoresWindowsHostMountOnNonKataRuntimes(t *testing.T) {
	t.Parallel()

	source := filepath.Join("C:", "Users", "dev", "go", "pkg", "mod")
	tree := kataHostMountTree{source: kataHostFiles(sandboxspec.KataWindowsHostMountEntryLimit * 2)}

	for _, runtimeName := range []string{"docker", "podman", "nerdctl"} {
		runtimeName := runtimeName
		t.Run(runtimeName, func(t *testing.T) {
			t.Parallel()

			_, err := planKataWorkerMount(t, "windows", runtimeName, source, tree)
			require.NoError(t, err)
		})
	}
}
