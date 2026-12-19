package composeutil

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

type recorded struct {
	dir  string
	argv []string
}

func recorder(out []byte, runErr error) (Runner, *recorded) {
	rec := &recorded{}
	return func(_ context.Context, dir string, argv []string) ([]byte, error) {
		rec.dir = dir
		rec.argv = append([]string(nil), argv...)
		return out, runErr
	}, rec
}

func TestUpBuildsPinnedProjectArgv(t *testing.T) {
	t.Parallel()
	backend := Backend{Name: "docker compose", Prefix: []string{"docker", "compose"}}
	run, rec := recorder([]byte("ok"), nil)
	if _, err := backend.Up(context.Background(), run, "/chaos", "/chaos/compose.yaml", "worker-1"); err != nil {
		t.Fatalf("Up: %v", err)
	}
	want := []string{"docker", "compose", "-f", "/chaos/compose.yaml", "-p", "sofa-chaos", "up", "--detach", "--wait", "worker-1"}
	if !reflect.DeepEqual(rec.argv, want) {
		t.Fatalf("argv = %v, want %v", rec.argv, want)
	}
	if rec.dir != "/chaos" {
		t.Fatalf("dir = %q", rec.dir)
	}
}

func TestDownRemovesVolumes(t *testing.T) {
	t.Parallel()
	backend := Backend{Prefix: []string{"podman-compose"}}
	run, rec := recorder(nil, nil)
	if _, err := backend.Down(context.Background(), run, ".", "compose.yaml"); err != nil {
		t.Fatalf("Down: %v", err)
	}
	want := []string{"podman-compose", "-f", "compose.yaml", "-p", "sofa-chaos", "down", "--volumes", "--remove-orphans", "--timeout", "30"}
	if !reflect.DeepEqual(rec.argv, want) {
		t.Fatalf("argv = %v, want %v", rec.argv, want)
	}
}

func TestExecRunsInService(t *testing.T) {
	t.Parallel()
	backend := Backend{Prefix: []string{"docker", "compose"}}
	run, rec := recorder(nil, nil)
	if _, err := backend.Exec(context.Background(), run, ".", "compose.yaml", "worker-1", "sh", "-c", "true"); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	wantTail := []string{"exec", "-T", "worker-1", "sh", "-c", "true"}
	if got := rec.argv[len(rec.argv)-len(wantTail):]; !reflect.DeepEqual(got, wantTail) {
		t.Fatalf("argv tail = %v, want %v", got, wantTail)
	}
}

func TestKillTargetsService(t *testing.T) {
	t.Parallel()
	backend := Backend{Prefix: []string{"podman-compose"}}
	run, rec := recorder(nil, nil)
	if _, err := backend.Kill(context.Background(), run, ".", "compose.yaml", "worker-1"); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	want := []string{"podman-compose", "-f", "compose.yaml", "-p", "sofa-chaos", "kill", "worker-1"}
	if !reflect.DeepEqual(rec.argv, want) {
		t.Fatalf("argv = %v, want %v", rec.argv, want)
	}
}

func TestCommandFailureWrapsOutput(t *testing.T) {
	t.Parallel()
	backend := Backend{Name: "docker compose", Prefix: []string{"docker", "compose"}}
	run, _ := recorder([]byte("daemon unreachable"), errors.New("exit 1"))
	_, err := backend.Up(context.Background(), run, ".", "compose.yaml")
	if err == nil || !strings.Contains(err.Error(), "daemon unreachable") {
		t.Fatalf("err = %v, want wrapped output", err)
	}
}

func TestFileResolvesCompose(t *testing.T) {
	t.Parallel()
	if got := File("/chaos"); got != "/chaos/compose.yaml" {
		t.Fatalf("File = %q", got)
	}
}
