package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func TestParsePlugins(t *testing.T) {
	got, err := parsePlugins("all")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != "copilot" || got[1] != "codex" || got[2] != "claude" {
		t.Fatalf("parsePlugins(all) = %v", got)
	}

	got, err = parsePlugins(" codex, claude ")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "codex" || got[1] != "claude" {
		t.Fatalf("parsePlugins(codex,claude) = %v", got)
	}

	if _, err := parsePlugins("unknown"); err == nil {
		t.Fatal("parsePlugins(unknown) must fail")
	}
	if _, err := parsePlugins("codex,codex"); err == nil {
		t.Fatal("parsePlugins must reject duplicate plugins")
	}
}

func TestValidateReleaseTarget(t *testing.T) {
	if _, err := validateReleaseTarget("linux", "amd64"); err != nil {
		t.Fatalf("linux/amd64 must be valid: %v", err)
	}
	if _, err := validateReleaseTarget("plan9", "amd64"); err == nil {
		t.Fatal("unsupported OS must fail")
	}
	if _, err := validateReleaseTarget("linux", "386"); err == nil {
		t.Fatal("unsupported arch must fail")
	}
}

func TestPluginArchiveName(t *testing.T) {
	if got, want := pluginArchiveName("codex", "linux", "arm64"), "sofa-harness-codex_linux_arm64.zip"; got != want {
		t.Fatalf("pluginArchiveName = %q, want %q", got, want)
	}
}

func TestWriteBundleZipPreservesExecutableBits(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "sofa-harness-codex"), 0o755)
	writeFile(t, filepath.Join(root, "bin", "codex"), 0o755)
	writeFile(t, filepath.Join(root, "README.md"), 0o644)

	zipPath := filepath.Join(t.TempDir(), "bundle.zip")
	if err := writeBundleZip(root, zipPath, "linux"); err != nil {
		t.Fatal(err)
	}

	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()

	entries := map[string]*zip.File{}
	for _, f := range reader.File {
		entries[f.Name] = f
	}
	for _, name := range []string{"sofa-harness-codex", "bin/codex"} {
		f := entries[name]
		if f == nil {
			t.Fatalf("missing %s", name)
		}
		if got := f.Mode().Perm(); got != 0o755 {
			t.Fatalf("%s mode = %o, want 0755", name, got)
		}
		if creator := f.CreatorVersion >> 8; creator != 3 {
			t.Fatalf("%s creator system = %d, want 3 (Unix)", name, creator)
		}
	}
	if got := entries["README.md"].Mode().Perm(); got != 0o644 {
		t.Fatalf("README.md mode = %o, want 0644", got)
	}

	windowsPath := filepath.Join(filepath.Dir(zipPath), "windows.zip")
	if err := writeBundleZip(root, windowsPath, "windows"); err != nil {
		t.Fatal(err)
	}
	windowsReader, err := zip.OpenReader(windowsPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windowsReader.Close() }()
	for _, f := range windowsReader.File {
		if f.Name == "sofa-harness-codex" && f.Mode().Perm()&0o111 != 0 {
			t.Fatalf("windows entry %s must not carry POSIX exec bits", f.Name)
		}
	}

}

func writeFile(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("fixture"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}
