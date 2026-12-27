//go:build !windows

package runtime

import (
	"context"
	"testing"

	corespec "github.com/lonegunmanb/sofa/nib/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHostEngineRunGatekeepersShellGoTestGrammar(t *testing.T) {
	fixture := newGoTestFixture(t)
	eng := newGuardTestHostEngine(t, "")

	t.Run("shell wrapped go test -run", func(t *testing.T) {
		t.Parallel()
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "shell-unit",
			Command:        []string{"sh", "-c", "go test -v -run '^TestRenamed$' ."},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Contains(t, failure.Stdout+failure.Stderr, goTestNoTestsWarning)
		assert.Contains(t, failure.Message, "go test -run")
	})

	t.Run("brace group", func(t *testing.T) {
		t.Parallel()
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "brace-group",
			Command:        []string{"sh", "-c", "{ go test -v -run '^TestRenamed$' .; }"},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Contains(t, failure.Stdout+failure.Stderr, goTestNoTestsWarning)
		assert.Contains(t, failure.Message, "go test -run")
	})

	t.Run("leading redirection", func(t *testing.T) {
		t.Parallel()
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "leading-redirect",
			Command:        []string{"sh", "-c", "</dev/null go test -v -run '^TestRenamed$' ."},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Contains(t, failure.Stdout+failure.Stderr, goTestNoTestsWarning)
		assert.Contains(t, failure.Message, "go test -run")
	})

	t.Run("literal here-doc transcript passes", func(t *testing.T) {
		t.Parallel()
		script := "cat <<'TRANSCRIPT'\nRecorded test transcript:\ngo test -v -run '^TestRenamed$' .\ntesting: warning: no tests to run\nTRANSCRIPT"
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "here-doc",
			Command:        []string{"sh", "-c", script},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		assert.Nil(t, failure)
	})

	t.Run("mixed smoke and focused no-match", func(t *testing.T) {
		t.Parallel()
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "mixed-focused",
			Command:        []string{"sh", "-c", `go test . && go test -v -run "^TestRenamed$" .`},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Equal(t, 0, failure.ExitCode)
		assert.Contains(t, failure.Stdout+failure.Stderr, goTestNoTestsWarning)
		assert.Contains(t, failure.Message, "go test -run")
	})

	t.Run("mixed smoke and focused pass", func(t *testing.T) {
		t.Parallel()
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "mixed-focused",
			Command:        []string{"sh", "-c", `go test . && go test -v -run "^TestExisting$" .`},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		assert.Nil(t, failure)
	})

	t.Run("single invocation mixed packages keeps sibling suppression", func(t *testing.T) {
		t.Parallel()
		twoPkg := newTwoPackageGoTestFixture(t)
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(twoPkg.dir), []corespec.GatekeeperConfig{{
			Name:           "single-invocation",
			Command:        []string{"sh", "-c", `go test -v -run '^TestExisting$' ./...`},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		assert.Nil(t, failure)
	})

	t.Run("arithmetic shift before focused no-match", func(t *testing.T) {
		t.Parallel()
		script := "mask=$((1 << 2))\necho feature-mask=$mask\ngo test -v -run '^TestRenamed$' ."
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "arithmetic-shift",
			Command:        []string{"sh", "-c", script},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Equal(t, 0, failure.ExitCode)
		assert.Contains(t, failure.Stdout+failure.Stderr, "feature-mask=4")
		assert.Contains(t, failure.Stdout+failure.Stderr, goTestNoTestsWarning)
		assert.Contains(t, failure.Message, "go test -run")
	})

	t.Run("shell non-go command ignores warning", func(t *testing.T) {
		t.Parallel()
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "echo",
			Command:        []string{"sh", "-c", "echo 'testing: warning: no tests to run'; exit 0"},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		assert.Nil(t, failure)
	})
}

func TestHostEngineRunGatekeepersMixedJSONSiblingAttribution(t *testing.T) {
	fixture := newFocusSiblingGoTestFixture(t)
	eng := newGuardTestHostEngine(t, "")

	t.Run("mixed smoke and focused json match with sibling no-match passes", func(t *testing.T) {
		t.Parallel()
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "mixed-json-match",
			Command:        []string{"sh", "-c", `go test ./smoke && go test -json -run "^TestExisting$" ./focus/...`},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		assert.Nil(t, failure)
	})

	t.Run("mixed smoke and focused json stale selector fails", func(t *testing.T) {
		t.Parallel()
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "mixed-json-stale",
			Command:        []string{"sh", "-c", `go test ./smoke && go test -json -run "^TestRenamed$" ./focus/...`},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Equal(t, 0, failure.ExitCode)
		assert.Contains(t, failure.Stdout+failure.Stderr, goTestNoTestsWarning)
		assert.Contains(t, failure.Message, "go test -run")
	})

	t.Run("single invocation json focused sibling suppression passes", func(t *testing.T) {
		t.Parallel()
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "single-json-match",
			Command:        []string{"sh", "-c", `go test -json -run "^TestExisting$" ./focus/...`},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		assert.Nil(t, failure)
	})

	t.Run("mixed plain smoke and focused stale selector still fails", func(t *testing.T) {
		t.Parallel()
		failure, err := eng.RunGatekeepers(context.Background(), guardTestHostSpec(fixture.dir), []corespec.GatekeeperConfig{{
			Name:           "mixed-plain-stale",
			Command:        []string{"sh", "-c", `go test ./smoke && go test -v -run "^TestRenamed$" ./focus/matching`},
			WorkingDir:     ".",
			Timeout:        "60s",
			ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.Equal(t, 0, failure.ExitCode)
		assert.Contains(t, failure.Stdout+failure.Stderr, goTestNoTestsWarning)
		assert.Contains(t, failure.Message, "go test -run")
	})
}
