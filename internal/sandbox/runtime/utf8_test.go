package runtime_test

import (
	"context"
	"encoding/binary"
	"io"
	"os"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// utf16LEBytes encodes s exactly like a Windows console tool (wsl.exe) writes its diagnostics:
// little-endian UTF-16 code units with NUL high bytes for ASCII text.
func utf16LEBytes(s string) string {
	units := utf16.Encode([]rune(s))
	raw := make([]byte, len(units)*2)
	for i, unit := range units {
		binary.LittleEndian.PutUint16(raw[i*2:], unit)
	}
	return string(raw)
}

func TestSanitizeProcessOutput(t *testing.T) {
	t.Parallel()

	const (
		valid   = "gatekeeper failed: 未找到命令\n"
		invalid = "before\x80after"
	)

	t.Run("valid UTF-8 is preserved byte for byte", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, valid, runtime.SanitizeProcessOutput(valid))
		assert.Equal(t, "", runtime.SanitizeProcessOutput(""))
	})

	t.Run("invalid byte runs become the replacement character", func(t *testing.T) {
		t.Parallel()
		got := runtime.SanitizeProcessOutput(invalid)
		assert.True(t, utf8.ValidString(got))
		assert.Equal(t, "before\uFFFDafter", got)
	})

	t.Run("NUL-padded UTF-16LE wsl.exe diagnostics are decoded", func(t *testing.T) {
		t.Parallel()
		raw := utf16LEBytes("wsl: 无法解析网络路径\r\n") + "\x00\x00"
		got := runtime.SanitizeProcessOutput(raw)
		assert.True(t, utf8.ValidString(got))
		assert.Equal(t, "wsl: 无法解析网络路径\r\n", got)
	})

	t.Run("a single NUL terminator after UTF-16LE is tolerated", func(t *testing.T) {
		t.Parallel()
		raw := utf16LEBytes("error: no such container") + "\x00"
		got := runtime.SanitizeProcessOutput(raw)
		assert.Equal(t, "error: no such container", got)
	})

	t.Run("trailing NUL padding on plain text is dropped", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "plain message", runtime.SanitizeProcessOutput("plain message\x00\x00\x00"))
	})

	t.Run("big-endian payloads are never misread as little-endian text", func(t *testing.T) {
		t.Parallel()
		be := "\x00a\x00b\x00c"
		got := runtime.SanitizeProcessOutput(be)
		assert.Equal(t, be, got, "a zero low byte means UTF-16BE, not text we may decode")
	})
}

func TestPodmanEngineExecSanitizesCapturedStreams(t *testing.T) {
	t.Parallel()

	t.Run("buffered exec", func(t *testing.T) {
		t.Parallel()

		runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
			return "tool said: \xff\xfe\n", utf16LEBytes("wsl.exe: 0x80070002\r\n") + "\x00\x00", 1, nil
		}}
		eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})

		res, err := eng.Exec(t.Context(), "ctr-1", "/workspace", []string{"echo"}, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, res.ExitCode)
		assert.True(t, utf8.ValidString(res.Stdout), "stdout must be marshable: %q", res.Stdout)
		assert.Equal(t, "tool said: \uFFFD\n", res.Stdout)
		assert.True(t, utf8.ValidString(res.Stderr), "stderr must be marshable: %q", res.Stderr)
		assert.Equal(t, "wsl.exe: 0x80070002\r\n", res.Stderr, "UTF-16LE stderr must decode to readable text")
	})

	t.Run("streaming exec", func(t *testing.T) {
		t.Parallel()

		runner := &streamingCmdRunner{
			stdout:   []string{"ok\n", "tail: \xff"},
			stderr:   []string{utf16LEBytes("wsl: boom\n")},
			exitCode: 0,
		}
		eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})

		res, err := eng.ExecStream(t.Context(), "ctr-1", "/workspace", []string{"run"}, nil, nil, io.Discard, io.Discard)
		require.NoError(t, err)
		assert.True(t, utf8.ValidString(res.Stdout), "streamed stdout must be marshable: %q", res.Stdout)
		assert.Equal(t, "ok\ntail: \uFFFD", res.Stdout)
		assert.Equal(t, "wsl: boom\n", res.Stderr)
	})
}

func TestPodmanEngineGatekeeperFailureEvidenceIsSanitized(t *testing.T) {
	t.Parallel()

	spec := func(results *[]runtime.GatekeeperRunResult) runtime.GatekeeperRunSpec {
		return runtime.GatekeeperRunSpec{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
			HostWorkspaceDir: newFakeGitDir(t),
			HostOS:           "linux",
			Results:          results,
		}
	}

	t.Run("standalone gatekeeper failure", func(t *testing.T) {
		t.Parallel()

		runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
			if len(args) > 0 && args[0] == "run" {
				return "lint: \xff\xfebad\n", utf16LEBytes("wsl: exit code 2\n"), 2, nil
			}
			return "", "", 0, nil
		}}
		eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})

		failure, err := eng.RunGatekeepers(t.Context(), spec(nil), []workerspec.GatekeeperConfig{{
			Name: "lint", Command: []string{"sh", "-c", "false"}, Timeout: "30s", ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.True(t, utf8.ValidString(failure.Stdout), "stdout evidence must be marshable: %q", failure.Stdout)
		assert.Equal(t, "lint: \uFFFDbad\n", failure.Stdout)
		assert.True(t, utf8.ValidString(failure.Stderr), "stderr evidence must be marshable: %q", failure.Stderr)
		assert.Equal(t, "wsl: exit code 2\n", failure.Stderr)
	})

	t.Run("shared-container gatekeeper failure", func(t *testing.T) {
		t.Parallel()

		runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
			return "", "bad \xfe\xff bytes", 3, nil
		}}
		eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		runSpec := spec(nil)
		runSpec.ExistingContainerName = "sofa-node-1-abcdef"

		failure, err := eng.RunGatekeepers(t.Context(), runSpec, []workerspec.GatekeeperConfig{{
			Name: "unit", Command: []string{"sh", "-c", "false"}, Timeout: "30s", ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.NotNil(t, failure)
		assert.True(t, utf8.ValidString(failure.Stderr))
		assert.Equal(t, "bad \uFFFD bytes", failure.Stderr)
	})

	t.Run("passed gatekeeper output tail stays valid after truncation", func(t *testing.T) {
		t.Parallel()

		// 4096 two-byte runes plus one ASCII byte: the 8 KiB tail starts at byte offset 1, in the
		// middle of a multi-byte rune.
		longOutput := strings.Repeat("é", 4096) + "a"
		runner := &scriptedCmdRunner{handler: func(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
			if len(args) > 0 && args[0] == "run" {
				return longOutput, "", 0, nil
			}
			return "", "", 0, nil
		}}
		eng := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
		results := []runtime.GatekeeperRunResult{}

		failure, err := eng.RunGatekeepers(t.Context(), spec(&results), []workerspec.GatekeeperConfig{{
			Name: "lint", Command: []string{"sh", "-c", "true"}, Timeout: "30s", ExpectExitCode: 0,
		}})
		require.NoError(t, err)
		require.Nil(t, failure)
		require.Len(t, results, 1)
		tail := results[0].OutputTail
		assert.True(t, utf8.ValidString(tail), "a truncated tail must never contain a severed rune")
		assert.True(t, strings.HasPrefix(tail, "\uFFFD"), "the severed rune must become U+FFFD: %q", tail[:3])
	})
}

func TestHostEngineGatekeeperFailureEvidenceIsSanitized(t *testing.T) {
	t.Parallel()
	requireHostShell(t)

	eng := hostTestEngine([]string{"PATH=" + os.Getenv("PATH")})
	failure, err := eng.RunGatekeepers(t.Context(), runtime.GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: t.TempDir(),
	}, []workerspec.GatekeeperConfig{{
		Name:           "raw",
		Command:        []string{"sh", "-c", `printf 'out \377\376\n'; printf 'err \376\n' >&2; exit 4`},
		Timeout:        "30s",
		ExpectExitCode: 0,
	}})
	require.NoError(t, err)
	require.NotNil(t, failure)
	assert.True(t, utf8.ValidString(failure.Stdout), "host stdout evidence must be marshable: %q", failure.Stdout)
	assert.True(t, utf8.ValidString(failure.Stderr), "host stderr evidence must be marshable: %q", failure.Stderr)
	assert.Equal(t, "out \uFFFD\n", failure.Stdout)
	assert.Equal(t, "err \uFFFD\n", failure.Stderr)
}
