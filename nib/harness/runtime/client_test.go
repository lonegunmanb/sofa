package runtime_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	harnessv2 "github.com/lonegunmanb/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSanitizeHostBaseEnvTable(t *testing.T) {
	t.Parallel()

	t.Run("strips control tokens and preserves order", func(t *testing.T) {
		t.Parallel()
		in := []string{
			"PATH=/usr/local/bin:/usr/bin",
			"APP_API_TOKEN=app-secret",
			"SOFA_KEEP=1",
			"SOFA_API_TOKEN=sofa-secret",
			"SOFA_HARNESS_PLUGIN=copilot",
			"NIB_HARNESS_PLUGIN=nib-harness-v2",
			"PLUGIN_X=plugin-secret",
			"PLUGIN_=empty-suffix",
			"GIT_DIR=/tmp/gitdir",
			"GIT_WORK_TREE=/tmp/worktree",
			"GIT_INDEX_FILE=/tmp/index",
			"GIT_TERMINAL_PROMPT=0",
			"SYSTEMROOT=C:\\Windows",
			"USERPROFILE=C:\\Users\\dev",
			"HOME=/home/dev",
		}
		got := runtime.SanitizeHostBaseEnv(in)
		assert.Equal(t, []string{
			"PATH=/usr/local/bin:/usr/bin",
			"SOFA_KEEP=1",
			"SYSTEMROOT=C:\\Windows",
			"USERPROFILE=C:\\Users\\dev",
			"HOME=/home/dev",
		}, got)
	})

	t.Run("key comparison is case-insensitive", func(t *testing.T) {
		t.Parallel()
		in := []string{
			"path=/bin",
			"App_Api_Token=x",
			"sofa_api_token=y",
			"nib_harness_plugin=v2",
			"plugin_lower=z",
			"git_dir=d",
			"Git_Terminal_Prompt=1",
		}
		assert.Equal(t, []string{"path=/bin"}, runtime.SanitizeHostBaseEnv(in))
	})

	t.Run("nil yields empty non-nil slice", func(t *testing.T) {
		t.Parallel()
		got := runtime.SanitizeHostBaseEnv(nil)
		require.NotNil(t, got)
		assert.Empty(t, got)
	})

	t.Run("malformed entries without equals are preserved", func(t *testing.T) {
		t.Parallel()
		got := runtime.SanitizeHostBaseEnv([]string{"PATH=/bin", "JUST_A_FLAG", "=emptykey"})
		assert.Equal(t, []string{"PATH=/bin", "JUST_A_FLAG", "=emptykey"}, got)
	})

	t.Run("values containing equals are preserved verbatim", func(t *testing.T) {
		t.Parallel()
		got := runtime.SanitizeHostBaseEnv([]string{"PATH=/bin", "SOME_KEY=a=b=c"})
		assert.Equal(t, []string{"PATH=/bin", "SOME_KEY=a=b=c"}, got)
	})
}

func TestNewClientConfigProtocolSelection(t *testing.T) {
	t.Parallel()

	cfg := runtime.NewClientConfig(runtime.OpenerOptions{})
	assert.Equal(t, "NIB_HARNESS_PLUGIN", cfg.MagicCookieKey)
	assert.Equal(t, "nib-harness-v2", cfg.MagicCookieValue)
	assert.Equal(t, uint(2), cfg.ProtocolVersion)
	assert.Contains(t, cfg.Plugins, "agent_harness")
}

func TestNewHostSubprocessOpenerHandshakeAndCapabilities(t *testing.T) {
	pluginBin := buildLocalLoopbackPlugin(t)
	workDir := t.TempDir()

	baseEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"SOFA_KEEP=visible",
		"SOFA_API_TOKEN=must-be-stripped",
		"PLUGIN_COPILOT=must-be-stripped",
	}
	opener, err := runtime.NewHostSubprocessOpener(pluginBin, workDir, baseEnv, runtime.OpenerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	caps, err := opener.Capabilities(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "loopback", caps.HarnessName)
	assert.Equal(t, uint32(2), caps.ProtocolVersion)

	sess, err := opener.Open(t.Context(), runtime.SessionConfig{SessionID: "host-opener-session", Model: "loopback-model"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sess.Close(t.Context()) })

	envRes, err := sess.ReadMCPResource(t.Context(), "loopback", "loopback://env")
	require.NoError(t, err)
	require.Len(t, envRes, 1)
	var pluginEnv []string
	require.NoError(t, json.Unmarshal([]byte(envRes[0].Text), &pluginEnv))

	envKeys := make(map[string]string, len(pluginEnv))
	for _, entry := range pluginEnv {
		key, value, _ := strings.Cut(entry, "=")
		envKeys[key] = value
	}
	assert.Equal(t, "visible", envKeys["SOFA_KEEP"])
	assert.NotEmpty(t, envKeys["PATH"], "plugin must inherit PATH")
	for _, stripped := range []string{"SOFA_API_TOKEN", "PLUGIN_COPILOT"} {
		_, present := envKeys[stripped]
		assert.False(t, present, "%s must be stripped from the host plugin environment", stripped)
	}

	cwdRes, err := sess.ReadMCPResource(t.Context(), "loopback", "loopback://cwd")
	require.NoError(t, err)
	require.Len(t, cwdRes, 1)
	var gotCwd string
	require.NoError(t, json.Unmarshal([]byte(cwdRes[0].Text), &gotCwd))
	wantCwd, err := filepath.Abs(workDir)
	require.NoError(t, err)
	// macOS resolves tmp dirs through /private symlinks; compare resolved paths when possible.
	if resolved, evalErr := filepath.EvalSymlinks(gotCwd); evalErr == nil {
		if wantResolved, wantErr := filepath.EvalSymlinks(wantCwd); wantErr == nil {
			wantCwd = wantResolved
		}
		gotCwd = resolved
	}
	assert.Equal(t, wantCwd, gotCwd)
}

func TestNewHostSubprocessOpenerRejectsEmptyBinary(t *testing.T) {
	t.Parallel()
	opener, err := runtime.NewHostSubprocessOpener("  ", t.TempDir(), nil, runtime.OpenerOptions{})
	if opener != nil {
		t.Cleanup(func() { _ = opener.Close() })
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path")
}

func TestCapabilitiesDenyFeedbackAndPostToolContextMapping(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		protoMode        harnessv2.DenyFeedbackMode
		wantMode         runtime.DenyFeedbackMode
		wantInline       bool
		supportsPostTool bool
	}{
		{
			name:             "unspecified defaults to inline for backward compatibility",
			protoMode:        harnessv2.DenyFeedbackMode_DENY_FEEDBACK_MODE_UNSPECIFIED,
			wantMode:         runtime.DenyFeedbackUnspecified,
			wantInline:       true,
			supportsPostTool: false,
		},
		{
			name:             "inline mode reports inline feedback",
			protoMode:        harnessv2.DenyFeedbackMode_DENY_FEEDBACK_MODE_INLINE,
			wantMode:         runtime.DenyFeedbackInline,
			wantInline:       true,
			supportsPostTool: true,
		},
		{
			name:             "blind mode does not report inline feedback",
			protoMode:        harnessv2.DenyFeedbackMode_DENY_FEEDBACK_MODE_BLIND,
			wantMode:         runtime.DenyFeedbackBlind,
			wantInline:       false,
			supportsPostTool: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opener := runtime.NewGRPCClientOpener(&fakeHarnessClient{caps: &harnessv2.GetCapabilitiesResponse{
				ProtocolVersion:         2,
				DenyFeedbackMode:        tt.protoMode,
				SupportsPostToolContext: tt.supportsPostTool,
				BuiltinTools:            []*harnessv2.BuiltinToolSpec{{Name: "bash"}},
			}})
			caps, err := opener.Capabilities(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tt.wantMode, caps.DenyFeedbackMode)
			assert.Equal(t, tt.wantInline, caps.DenyFeedbackMode.EffectiveInline())
			assert.Equal(t, tt.supportsPostTool, caps.SupportsPostToolContext)
		})
	}
}

func TestCapabilitiesRejectsLegacyOrIncompleteManifest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		caps    *harnessv2.GetCapabilitiesResponse
		wantErr string
	}{
		{
			name: "protocol version 1 rejected",
			caps: &harnessv2.GetCapabilitiesResponse{
				ProtocolVersion: 1,
				BuiltinTools:    []*harnessv2.BuiltinToolSpec{{Name: "bash"}},
			},
			wantErr: "unsupported harness protocol_version 1",
		},
		{
			name: "missing builtin tools rejected",
			caps: &harnessv2.GetCapabilitiesResponse{
				ProtocolVersion: 2,
			},
			wantErr: "at least one builtin tool",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opener := runtime.NewGRPCClientOpener(&fakeHarnessClient{caps: tt.caps})
			_, err := opener.Capabilities(t.Context())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestOpenSessionContextWindowValidationAndForwarding(t *testing.T) {
	t.Parallel()

	t.Run("forwards explicit context window and auto compact limit", func(t *testing.T) {
		t.Parallel()
		client := &fakeHarnessClient{}
		opener := runtime.NewGRPCClientOpener(client)

		sess, err := opener.Open(t.Context(), runtime.SessionConfig{
			SessionID:             "ctx-window-session",
			Model:                 "loopback-model",
			ContextWindowTokens:   128000,
			AutoCompactTokenLimit: 115200,
		})
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, 1, client.openCalls)
		require.NotNil(t, client.lastOpenReq)
		assert.Equal(t, int64(128000), client.lastOpenReq.GetContextWindowTokens())
		assert.Equal(t, int64(115200), client.lastOpenReq.GetAutoCompactTokenLimit())
	})

	t.Run("rejects auto compact limit above context window before RPC", func(t *testing.T) {
		t.Parallel()
		client := &fakeHarnessClient{}
		opener := runtime.NewGRPCClientOpener(client)

		_, err := opener.Open(t.Context(), runtime.SessionConfig{
			SessionID:             "ctx-window-invalid",
			Model:                 "loopback-model",
			ContextWindowTokens:   128000,
			AutoCompactTokenLimit: 128001,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "auto_compact_token_limit")
		assert.Zero(t, client.openCalls)
	})
}

func TestRunTurnContextPressureCompactionAndPostToolContextRoundTrip(t *testing.T) {
	pluginBin := buildLocalLoopbackPlugin(t)
	opener, err := runtime.NewLocalSubprocessOpener(pluginBin)
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	t.Run("context hook takes precedence and round-trips all new fields", func(t *testing.T) {
		var (
			mu                sync.Mutex
			preInputs         []runtime.PreToolUseInput
			postContextInputs []runtime.PostToolUseInput
			legacyPostInputs  []runtime.PostToolUseInput
		)
		sess, err := opener.Open(t.Context(), runtime.SessionConfig{
			SessionID:             "ctx-roundtrip-primary",
			Model:                 "loopback-model",
			ContextWindowTokens:   128000,
			AutoCompactTokenLimit: 115200,
			PreToolUseHook: func(_ context.Context, input runtime.PreToolUseInput) (runtime.PreToolUseOutput, error) {
				mu.Lock()
				preInputs = append(preInputs, input)
				mu.Unlock()
				return runtime.PreToolUseOutput{Allow: true}, nil
			},
			PostToolUseContextHook: func(_ context.Context, input runtime.PostToolUseInput) (runtime.PostToolUseOutput, error) {
				mu.Lock()
				postContextInputs = append(postContextInputs, input)
				mu.Unlock()
				return runtime.PostToolUseOutput{AdditionalContext: "budget tail"}, nil
			},
			PostToolUseHook: func(_ context.Context, input runtime.PostToolUseInput) error {
				mu.Lock()
				legacyPostInputs = append(legacyPostInputs, input)
				mu.Unlock()
				return nil
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sess.Close(context.Background()) })

		var events []runtime.Event
		summary, err := sess.RunTurn(t.Context(), "prompt:context-pressure-and-post-tool-context", func(ev runtime.Event) {
			events = append(events, ev)
		})
		require.NoError(t, err)
		assert.Equal(t, "budget tail", summary.FinalContent)

		var pressure *runtime.ContextPressure
		sawCompaction := false
		for _, ev := range events {
			switch ev.Kind {
			case runtime.EventContextPressure:
				pressure = ev.ContextPressure
			case runtime.EventCompactionCompleted:
				sawCompaction = true
			}
		}
		require.NotNil(t, pressure, "context pressure event must carry a non-nil payload")
		assert.True(t, pressure.Known)
		assert.Equal(t, int64(96000), pressure.CurrentContextTokens)
		assert.Equal(t, int64(128000), pressure.ReportedWindowTokens)
		assert.Equal(t, int64(115200), pressure.EffectiveAutoCompactLimit)
		assert.InDelta(t, 0.833333, pressure.FillRatio, 0.0001)
		assert.True(t, sawCompaction)

		mu.Lock()
		require.Len(t, preInputs, 1)
		assert.Equal(t, runtime.ToolCategoryExec, preInputs[0].Category)
		assert.Equal(t, "go test ./...", preInputs[0].CommandPreview)
		require.Len(t, postContextInputs, 1)
		assert.Equal(t, "go test ./...", postContextInputs[0].CommandPreview)
		assert.True(t, postContextInputs[0].HasExitCode)
		assert.Equal(t, int32(0), postContextInputs[0].ExitCode)
		assert.Empty(t, legacyPostInputs, "context hook must take precedence over the legacy hook")
		mu.Unlock()

		res, err := sess.ReadMCPResource(t.Context(), "loopback", "loopback://session")
		require.NoError(t, err)
		require.Len(t, res, 1)
		var snapshot map[string]any
		require.NoError(t, json.Unmarshal([]byte(res[0].Text), &snapshot))
		assert.Equal(t, float64(128000), snapshot["context_window_tokens"])
		assert.Equal(t, float64(115200), snapshot["auto_compact_token_limit"])
	})

	t.Run("legacy post-tool hook still works when context hook is unset", func(t *testing.T) {
		var (
			mu               sync.Mutex
			legacyPostInputs []runtime.PostToolUseInput
		)
		sess, err := opener.Open(t.Context(), runtime.SessionConfig{
			SessionID: "ctx-roundtrip-legacy",
			Model:     "loopback-model",
			PreToolUseHook: func(_ context.Context, _ runtime.PreToolUseInput) (runtime.PreToolUseOutput, error) {
				return runtime.PreToolUseOutput{Allow: true}, nil
			},
			PostToolUseHook: func(_ context.Context, input runtime.PostToolUseInput) error {
				mu.Lock()
				legacyPostInputs = append(legacyPostInputs, input)
				mu.Unlock()
				return nil
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sess.Close(context.Background()) })

		summary, err := sess.RunTurn(t.Context(), "prompt:context-pressure-and-post-tool-context", nil)
		require.NoError(t, err)
		assert.Empty(t, summary.FinalContent)

		mu.Lock()
		require.Len(t, legacyPostInputs, 1)
		assert.Equal(t, "go test ./...", legacyPostInputs[0].CommandPreview)
		assert.True(t, legacyPostInputs[0].HasExitCode)
		assert.Equal(t, int32(0), legacyPostInputs[0].ExitCode)
		mu.Unlock()
	})
}

func TestBaseClientConfigWiresLoggerAndSyncStderr(t *testing.T) {
	t.Parallel()

	t.Run("provided logger and writer are wired verbatim", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		logger := hclog.New(&hclog.LoggerOptions{Name: "test", Output: &buf, Level: hclog.Trace})
		cfg := runtime.NewClientConfig(runtime.OpenerOptions{Logger: logger, SyncStderr: &buf})
		require.NotNil(t, cfg)
		assert.Same(t, logger, cfg.Logger, "OpenerOptions.Logger must be forwarded verbatim")
		assert.Same(t, &buf, cfg.SyncStderr, "OpenerOptions.SyncStderr must be forwarded to SyncStderr")
		assert.Same(t, &buf, cfg.Stderr, "raw subprocess stderr must be captured through cfg.Stderr")
		assert.Equal(t, time.Minute, cfg.StartTimeout, "default start timeout must stay 1m")
	})

	t.Run("zero options keep a null logger and no stderr sink", func(t *testing.T) {
		t.Parallel()
		cfg := runtime.NewClientConfig(runtime.OpenerOptions{})
		require.NotNil(t, cfg)
		require.NotNil(t, cfg.Logger, "logger must never be nil")
		assert.Contains(t, fmt.Sprintf("%T", cfg.Logger), "nullLogger", "silent unit-test behavior must be preserved")
		assert.Nil(t, cfg.SyncStderr)
		assert.Nil(t, cfg.Stderr)
		assert.Equal(t, time.Minute, cfg.StartTimeout)
	})

	t.Run("stderr streams seam keeps the muxer channel separate from raw stderr", func(t *testing.T) {
		t.Parallel()
		shared := &bytes.Buffer{}
		synced := &bytes.Buffer{}
		sink := &stderrStreamsWriter{shared: shared, synced: synced}
		cfg := runtime.NewClientConfig(runtime.OpenerOptions{SyncStderr: sink})
		require.NotNil(t, cfg)
		assert.Same(t, sink, cfg.Stderr, "the sink itself is the raw subprocess stderr channel")
		assert.Same(t, synced, cfg.SyncStderr, "the muxer channel must use the dedicated stream writer")
		assert.NotSame(t, cfg.Stderr, cfg.SyncStderr, "the two stderr channels must not share a line-assembly buffer")
	})

	t.Run("stderr streams seam falls back when no dedicated writer is offered", func(t *testing.T) {
		t.Parallel()
		sink := &stderrStreamsWriter{shared: &bytes.Buffer{}, synced: nil}
		cfg := runtime.NewClientConfig(runtime.OpenerOptions{SyncStderr: sink})
		require.NotNil(t, cfg)
		assert.Same(t, sink, cfg.SyncStderr, "a nil dedicated writer must fall back to the writer itself")
	})

	t.Run("explicit start timeout is preserved", func(t *testing.T) {
		t.Parallel()
		cfg := runtime.NewClientConfig(runtime.OpenerOptions{StartTimeout: 5 * time.Second})
		require.NotNil(t, cfg)
		assert.Equal(t, 5*time.Second, cfg.StartTimeout)
	})
}

type stderrStreamsWriter struct {
	shared *bytes.Buffer
	synced *bytes.Buffer
}

func (w *stderrStreamsWriter) Write(p []byte) (int, error) { return w.shared.Write(p) }

func (w *stderrStreamsWriter) SyncStderrWriter() io.Writer {
	if w.synced == nil {
		return nil
	}
	return w.synced
}
