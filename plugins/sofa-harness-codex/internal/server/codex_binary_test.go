package server

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func writeRegularFile(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// TestResolveCodexBinaryPrefersBundledBinDir pins the installer layout: the
// slice-132 artifact ships the CLI at <bundle>/bin/codex next to the plugin
// executable, so discovery must look there before $PATH.
func TestResolveCodexBinaryPrefersBundledBinDir(t *testing.T) {
	selfDir := t.TempDir()
	self := writeRegularFile(t, selfDir, "sofa-harness-codex")
	want := writeRegularFile(t, filepath.Join(selfDir, "bin"), "codex")

	got, err := resolveCodexBinary(sessionOptions{}, func() (string, error) { return self, nil },
		func(string) (string, error) {
			t.Fatal("lookPath must not be consulted when the bundled CLI exists")
			return "", nil
		})
	if err != nil {
		t.Fatalf("resolve bundled codex: %v", err)
	}
	if got != want {
		t.Fatalf("resolved %q, want %q", got, want)
	}
}

// TestResolveCodexBinaryRejectsDirectoryAtBundledPath keeps the fallbacks
// honest: a directory named codex must not be accepted as the CLI.
func TestResolveCodexBinaryRejectsDirectoryAtBundledPath(t *testing.T) {
	selfDir := t.TempDir()
	self := writeRegularFile(t, selfDir, "sofa-harness-codex")
	if err := os.MkdirAll(filepath.Join(selfDir, "bin", "codex"), 0o755); err != nil {
		t.Fatalf("mkdir bundled dir: %v", err)
	}

	_, err := resolveCodexBinary(sessionOptions{}, func() (string, error) { return self, nil },
		func(string) (string, error) { return "", errNoBinary })
	if !errors.Is(err, errNoBinary) {
		t.Fatalf("resolve codex against a directory: got %v, want %v", err, errNoBinary)
	}
}

// TestResolveCodexBinaryFallsBackToPath keeps development builds working when
// no bundle has been staged yet.
func TestResolveCodexBinaryFallsBackToPath(t *testing.T) {
	got, err := resolveCodexBinary(sessionOptions{}, func() (string, error) { return "/nonexistent/sofa-harness-codex", nil },
		func(name string) (string, error) {
			if name != "codex" {
				t.Fatalf("lookPath(%q), want codex", name)
			}
			return "/usr/local/bin/codex", nil
		})
	if err != nil {
		t.Fatalf("resolve from PATH: %v", err)
	}
	if got != "/usr/local/bin/codex" {
		t.Fatalf("resolved %q, want /usr/local/bin/codex", got)
	}
}
