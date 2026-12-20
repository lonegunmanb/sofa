// Package composeutil discovers the host compose backend and drives the Stage 13
// multi-subnet chaos topology without assuming a single Docker/Podman install.
package composeutil

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// EnvCompose is the explicit backend override. Its value is split into command
// words, so both `docker compose` and an absolute wrapper script work.
const EnvCompose = "SOFA_CHAOS_COMPOSE"

// projectName pins the compose project so `down --volumes` only ever removes the
// chaos stack, never an unrelated project on the same host.
const projectName = "sofa-chaos"

// probeTimeout bounds one availability probe of a compose subcommand.
const probeTimeout = 10 * time.Second

// LookupEnv matches os.LookupEnv.
type LookupEnv func(key string) (string, bool)

// LookPathFunc matches exec.LookPath but reports availability without an error.
type LookPathFunc func(file string) (string, bool)

// ProbeFunc reports whether a compose prefix (for example ["docker","compose"])
// is runnable on this host.
type ProbeFunc func(ctx context.Context, prefix []string) bool

// Backend is one runnable compose CLI invocation prefix.
type Backend struct {
	// Name is a human readable label used in logs and test diagnostics.
	Name string
	// Prefix is the executable plus subcommand, for example ["docker","compose"].
	Prefix []string
}

// Argv returns the backend prefix followed by extra words. The result never
// aliases the receiver's slice.
func (b Backend) Argv(extra ...string) []string {
	argv := make([]string, 0, len(b.Prefix)+len(extra))
	argv = append(argv, b.Prefix...)
	return append(argv, extra...)
}

// Detect resolves the compose backend in the blueprint's precedence order:
// the SOFA_CHAOS_COMPOSE override, `docker compose`, `podman compose`, then the
// standalone `podman-compose` binary. A nil argument selects the real system
// implementation so callers only inject fakes in tests.
func Detect(lookup LookupEnv, lookPath LookPathFunc, probe ProbeFunc) (Backend, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	if lookPath == nil {
		lookPath = systemLookPath
	}
	if probe == nil {
		probe = systemProbe
	}
	if raw, ok := lookup(EnvCompose); ok {
		return backendFromOverride(raw)
	}
	for _, candidate := range composeCandidates() {
		if _, ok := lookPath(candidate.need); !ok {
			continue
		}
		// A standalone binary only needs to be installed; the version
		// subcommand is not guaranteed on older podman-compose releases.
		if len(candidate.prefix) > 1 && !probe(context.Background(), candidate.prefix) {
			continue
		}
		return Backend{Name: candidate.name, Prefix: candidate.prefix}, nil
	}
	return Backend{}, errors.New(
		"composeutil: no compose backend found; set " + EnvCompose +
			" or install docker compose, podman compose, or podman-compose",
	)
}

type candidate struct {
	name   string
	need   string
	prefix []string
}

func composeCandidates() []candidate {
	return []candidate{
		{name: "docker compose", need: "docker", prefix: []string{"docker", "compose"}},
		{name: "podman compose", need: "podman", prefix: []string{"podman", "compose"}},
		{name: "podman-compose", need: "podman-compose", prefix: []string{"podman-compose"}},
	}
}

// backendFromOverride validates the explicit override without probing it: the
// operator may point at a wrapper that only exists inside their harness shell.
func backendFromOverride(raw string) (Backend, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return Backend{}, fmt.Errorf("composeutil: %s is set but empty", EnvCompose)
	}
	return Backend{Name: "env:" + strings.Join(fields, " "), Prefix: fields}, nil
}

func systemLookPath(file string) (string, bool) {
	path, err := exec.LookPath(file)
	return path, err == nil
}

// systemProbe runs `<prefix> version`; it is the cheapest portable
// availability check shared by all three compose CLIs.
func systemProbe(ctx context.Context, prefix []string) bool {
	if len(prefix) == 0 {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	//nolint:gosec // G204: probes fixed compose CLI prefixes discovered from the local environment
	cmd := exec.CommandContext(probeCtx, prefix[0], append(append([]string{}, prefix[1:]...), "version")...)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run() == nil
}
