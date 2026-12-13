package composeutil

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func noEnv(string) (string, bool) { return "", false }

func envWith(value string) LookupEnv {
	return func(string) (string, bool) { return value, true }
}

func allPresent(string) (string, bool) { return "/usr/bin/tool", true }

func missing(string) (string, bool) { return "", false }

func onlyProbe(want string) ProbeFunc {
	return func(_ context.Context, prefix []string) bool {
		return reflect.DeepEqual(prefix, strings.Fields(want))
	}
}

func TestDetectExplicitOverrideWins(t *testing.T) {
	t.Parallel()
	backend, err := Detect(envWith("/opt/chaos/wrap compose"), missing, func(context.Context, []string) bool { return false })
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if want := []string{"/opt/chaos/wrap", "compose"}; !reflect.DeepEqual(backend.Prefix, want) {
		t.Fatalf("prefix = %v, want %v", backend.Prefix, want)
	}
	if backend.Name != "env:/opt/chaos/wrap compose" {
		t.Fatalf("name = %q", backend.Name)
	}
}

func TestDetectEmptyOverrideFails(t *testing.T) {
	t.Parallel()
	if _, err := Detect(envWith("   "), allPresent, onlyProbe("docker compose")); err == nil {
		t.Fatal("expected error for empty override")
	}
}

func TestDetectPrefersDockerCompose(t *testing.T) {
	t.Parallel()
	backend, err := Detect(noEnv, allPresent, onlyProbe("docker compose"))
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if !reflect.DeepEqual(backend.Prefix, []string{"docker", "compose"}) {
		t.Fatalf("prefix = %v", backend.Prefix)
	}
}

func TestDetectFallsBackToPodmanCompose(t *testing.T) {
	t.Parallel()
	lookPath := func(file string) (string, bool) {
		if file == "docker" {
			return "", false
		}
		return "/usr/bin/" + file, true
	}
	backend, err := Detect(noEnv, lookPath, onlyProbe("podman compose"))
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if backend.Name != "podman compose" {
		t.Fatalf("name = %q", backend.Name)
	}
}

func TestDetectFallsBackToPodmanComposeBinary(t *testing.T) {
	t.Parallel()
	lookPath := func(file string) (string, bool) {
		if file == "podman-compose" {
			return "/usr/bin/podman-compose", true
		}
		return "", false
	}
	backend, err := Detect(noEnv, lookPath, func(context.Context, []string) bool { return false })
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if !reflect.DeepEqual(backend.Prefix, []string{"podman-compose"}) {
		t.Fatalf("prefix = %v", backend.Prefix)
	}
}

func TestDetectNoBackend(t *testing.T) {
	t.Parallel()
	_, err := Detect(noEnv, missing, func(context.Context, []string) bool { return false })
	if err == nil || !strings.Contains(err.Error(), EnvCompose) {
		t.Fatalf("error = %v, want mention of %s", err, EnvCompose)
	}
}

func TestArgvDoesNotAliasPrefix(t *testing.T) {
	t.Parallel()
	backend := Backend{Prefix: []string{"docker", "compose"}}
	got := backend.Argv("up")
	got[0] = "mutated"
	if backend.Prefix[0] != "docker" {
		t.Fatalf("Argv aliased the prefix slice: %v", backend.Prefix)
	}
}
