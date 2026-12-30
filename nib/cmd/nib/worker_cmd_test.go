package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	checkpointfailover "github.com/lonegunmanb/sofa/nib/examples/checkpoint_failover"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sysinfo"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

func TestWorkerMaxConcurrencyFlagDefaultsToResourceDriven(t *testing.T) {
	cmd := newWorkerCommand()
	flag := cmd.Flags().Lookup("max-concurrency")
	require.NotNil(t, flag)
	assert.Equal(t, "0", flag.DefValue)

	value, err := cmd.Flags().GetInt("max-concurrency")
	require.NoError(t, err)
	assert.Zero(t, value)
}

func TestBuildWorkerCapacityAppliesSafetyGuard(t *testing.T) {
	info := sysinfo.HostInfo{TotalMilliCPU: 4000, TotalMemoryBytes: 8 << 30}
	for _, tc := range []struct {
		name  string
		input int
		want  int
	}{
		{"zero uses safety guard", 0, registry.DefaultSafetyMaxLeases},
		{"negative uses safety guard", -3, registry.DefaultSafetyMaxLeases},
		{"explicit limit is preserved", 4, 4},
		{"guard boundary is preserved", registry.DefaultSafetyMaxLeases, registry.DefaultSafetyMaxLeases},
		{"oversized limit is clamped", 1000, registry.DefaultSafetyMaxLeases},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capacity, err := buildWorkerCapacity(
				workerConfig{maxConcurrency: tc.input, arch: "amd64"},
				info,
				sysinfo.ReserveOptions{},
				nil,
			)
			require.NoError(t, err)
			assert.Equal(t, tc.want, capacity.MaxConcurrency)
		})
	}
}

func TestWorkerSecretPolicyFlagsRegistered(t *testing.T) {
	cmd := newWorkerCommand()
	for _, name := range []string{"secret-allowed-namespaces", "secret-shared-sources"} {
		flag := cmd.Flags().Lookup(name)
		require.NotNil(t, flag, name)
		assert.Equal(t, "stringArray", flag.Value.Type(), name)
		values, err := cmd.Flags().GetStringArray(name)
		require.NoError(t, err)
		assert.Empty(t, values, name)
	}
}

func TestWorkerSecretPolicyFlagsParseRepeatedAndCommaSeparatedValues(t *testing.T) {
	t.Setenv(envWorkerSecretAllowedNamespaces, "env-ns")
	t.Setenv(envWorkerSecretSharedSources, "ENV_SHARED")
	cmd := newWorkerCommand()
	require.NoError(t, cmd.Flags().Parse([]string{
		"--secret-allowed-namespaces", "sofa, r42",
		"--secret-allowed-namespaces", "sofa",
		"--secret-shared-sources", "SHARED_A,SHARED_B",
		"--secret-shared-sources", "SHARED_A",
	}))

	require.True(t, cmd.Flags().Changed("secret-allowed-namespaces"))
	allowed, err := cmd.Flags().GetStringArray("secret-allowed-namespaces")
	require.NoError(t, err)
	namespaces, err := resolveWorkerSecretAllowedNamespaces(allowed, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"sofa", "r42"}, namespaces, "repeated comma-separated flags must override env")

	require.True(t, cmd.Flags().Changed("secret-shared-sources"))
	shared, err := cmd.Flags().GetStringArray("secret-shared-sources")
	require.NoError(t, err)
	sources, err := resolveWorkerSecretSharedSources(shared, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"SHARED_A", "SHARED_B"}, sources, "repeated comma-separated flags must override env")
}

func TestWorkerSecretPolicyEmptyFlagOccurrenceFailsStartup(t *testing.T) {
	for _, tc := range []struct {
		flag  string
		valid string
	}{
		{flag: "secret-allowed-namespaces", valid: "sofa"},
		{flag: "secret-shared-sources", valid: "SHARED_291C_SOURCE"},
	} {
		for _, order := range []string{"empty-first", "empty-second"} {
			t.Run(tc.flag+"/"+order, func(t *testing.T) {
				t.Setenv(envWorkerTaints, "")
				t.Setenv(envWorkerSecretAllowedNamespaces, "")
				t.Setenv(envWorkerSecretSharedSources, "")
				args := []string{"worker", "--state-dir", t.TempDir()}
				if order == "empty-first" {
					args = append(args, "--"+tc.flag, "", "--"+tc.flag, tc.valid)
				} else {
					args = append(args, "--"+tc.flag, tc.valid, "--"+tc.flag, "")
				}
				var stdout, stderr bytes.Buffer
				exit := runMainWithSignals(args, &stdout, &stderr, make(chan os.Signal))
				assert.Equal(t, 1, exit)
				assert.Contains(t, stderr.String(), tc.flag)
				assert.Empty(t, stdout.String())
			})
		}
	}
}

func TestWorkerSecretPolicyMalformedArgumentDoesNotLeakToStartupError(t *testing.T) {
	t.Setenv(envWorkerTaints, "")
	t.Setenv(envWorkerSecretAllowedNamespaces, "")
	t.Setenv(envWorkerSecretSharedSources, "")
	const marker = "SYNTHETIC_291C_MARKER"
	rawArg := `"` + marker
	var stdout, stderr bytes.Buffer
	exit := runMainWithSignals(
		[]string{"worker", "--state-dir", t.TempDir(), "--secret-shared-sources", rawArg},
		&stdout,
		&stderr,
		make(chan os.Signal),
	)
	assert.Equal(t, 1, exit)
	assert.Contains(t, stderr.String(), "secret-shared-sources")
	assert.NotContains(t, stderr.String(), marker)
	assert.NotContains(t, stdout.String(), marker)
	assert.NotContains(t, stderr.String(), rawArg)
	assert.NotContains(t, stdout.String(), rawArg)
}

func TestResolveWorkerSecretAllowedNamespaces(t *testing.T) {
	t.Run("flag repeatable comma separated trimmed and deduplicated", func(t *testing.T) {
		t.Setenv(envWorkerSecretAllowedNamespaces, "env-ns")
		got, err := resolveWorkerSecretAllowedNamespaces([]string{" sofa , r42 ", "sofa", "r42"}, true)
		require.NoError(t, err)
		assert.Equal(t, []string{"sofa", "r42"}, got, "explicit flags must take precedence over env")
	})
	t.Run("flag empty fails fast", func(t *testing.T) {
		for _, values := range [][]string{nil, {}, {""}, {"   "}, {"sofa,,r42"}} {
			_, err := resolveWorkerSecretAllowedNamespaces(values, true)
			require.Error(t, err)
		}
	})
	t.Run("env fallback", func(t *testing.T) {
		t.Setenv(envWorkerSecretAllowedNamespaces, "sofa, r42, sofa")
		got, err := resolveWorkerSecretAllowedNamespaces(nil, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"sofa", "r42"}, got)
	})
	t.Run("blank env yields nil", func(t *testing.T) {
		t.Setenv(envWorkerSecretAllowedNamespaces, "  ")
		got, err := resolveWorkerSecretAllowedNamespaces(nil, false)
		require.NoError(t, err)
		assert.Nil(t, got)
	})
}

func TestResolveWorkerSecretSharedSources(t *testing.T) {
	t.Run("flag repeatable comma separated trimmed and deduplicated", func(t *testing.T) {
		t.Setenv(envWorkerSecretSharedSources, "ENV_SOURCE")
		got, err := resolveWorkerSecretSharedSources([]string{" SHARED_A ,SHARED_B", "SHARED_A"}, true)
		require.NoError(t, err)
		assert.Equal(t, []string{"SHARED_A", "SHARED_B"}, got)
	})
	t.Run("flag empty or blank item fails fast", func(t *testing.T) {
		for _, values := range [][]string{nil, {}, {""}, {"   "}, {"SHARED_A,,SHARED_B"}} {
			_, err := resolveWorkerSecretSharedSources(values, true)
			require.Error(t, err)
		}
	})
	t.Run("invalid source names fail without echoing token", func(t *testing.T) {
		badTokens := []string{
			"lowercase_source",
			"SHARED-SOURCE",
			"SHARED/SOURCE",
			"AB",
			"AKIA0123456789ABCD",
			"sk-live-supersecret-token-0123456789",
		}
		for _, token := range badTokens {
			_, err := resolveWorkerSecretSharedSources([]string{token}, true)
			require.Error(t, err, token)
			assert.NotContains(t, err.Error(), token)
			assert.NotContains(t, err.Error(), "supersecret")
		}
	})
	t.Run("env fallback and flag override", func(t *testing.T) {
		t.Setenv(envWorkerSecretSharedSources, "ENV_SHARED_A, ENV_SHARED_B")
		got, err := resolveWorkerSecretSharedSources(nil, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"ENV_SHARED_A", "ENV_SHARED_B"}, got)

		got, err = resolveWorkerSecretSharedSources([]string{"FLAG_SHARED"}, true)
		require.NoError(t, err)
		assert.Equal(t, []string{"FLAG_SHARED"}, got)
	})
	t.Run("blank env yields nil", func(t *testing.T) {
		t.Setenv(envWorkerSecretSharedSources, " ")
		got, err := resolveWorkerSecretSharedSources(nil, false)
		require.NoError(t, err)
		assert.Nil(t, got)
	})
}

func newWorkerSecretPolicyTestCommand(cfg *workerConfig) *cobra.Command {
	cmd := &cobra.Command{Use: "worker-test"}
	cmd.Flags().StringSliceVar(&cfg.taintFlags, "taint", nil, "")
	cmd.Flags().StringArrayVar(&cfg.secretAllowed, "secret-allowed-namespaces", nil, "")
	cmd.Flags().StringArrayVar(&cfg.secretShared, "secret-shared-sources", nil, "")
	return cmd
}

func unsetEnvForTest(t *testing.T, key string) {
	t.Helper()
	previous, hadPrevious := os.LookupEnv(key)
	require.NoError(t, os.Unsetenv(key))
	t.Cleanup(func() {
		if hadPrevious {
			_ = os.Setenv(key, previous)
			return
		}
		_ = os.Unsetenv(key)
	})
}

func TestPrepareWorkerSecretPolicyValidationFailsFast(t *testing.T) {
	t.Run("explicit empty allowed namespaces", func(t *testing.T) {
		cfg := workerConfig{stateDir: t.TempDir()}
		cmd := newWorkerSecretPolicyTestCommand(&cfg)
		require.NoError(t, cmd.Flags().Set("secret-allowed-namespaces", ""))
		_, err := prepareWorker(context.Background(), cmd, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "secret-allowed-namespaces")
	})
	t.Run("invalid shared source from env", func(t *testing.T) {
		t.Setenv(envWorkerSecretSharedSources, "sk-live-supersecret-token-0123456789")
		cfg := workerConfig{stateDir: t.TempDir()}
		cmd := newWorkerSecretPolicyTestCommand(&cfg)
		_, err := prepareWorker(context.Background(), cmd, cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), envWorkerSecretSharedSources)
		assert.NotContains(t, err.Error(), "supersecret")
	})
}

func TestNewWorkerSecretResolverAppliesNamespacePolicy(t *testing.T) {
	const sharedValue = "synthetic-shared-291c-value"
	t.Setenv("NIB_291C_SHARED_SOURCE", sharedValue)
	t.Setenv("OTHER_291C_SOURCE", "synthetic-other-291c-value")
	resolver := newWorkerSecretResolver(&workerPrepared{
		secretAllowedNamespaces: []string{"sofa"},
		secretSharedSources:     []string{"NIB_291C_SHARED_SOURCE"},
	})
	owner := model.OwnerRef{Namespace: "sofa", Kind: "nib.test", ID: "run-1"}

	resolved, err := resolver.Resolve(context.Background(), owner, []model.SecretRef{{
		Name: "shared", Source: "NIB_291C_SHARED_SOURCE", Scope: model.SecretScopeHostHelper,
	}})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"shared": sharedValue}, resolved.ValuesForScope(secrets.ScopeHostHelper))

	_, err = resolver.Resolve(context.Background(), owner, []model.SecretRef{{
		Name: "other", Source: "OTHER_291C_SOURCE", Scope: model.SecretScopeHostHelper,
	}})
	require.ErrorIs(t, err, secrets.ErrOwnerUnauthorized)
}

func TestWorkerHostHelpersDefaultToEmpty(t *testing.T) {
	t.Setenv(envWorkerHostHelperPlugins, "")
	helpers, err := resolveWorkerHostHelpers(nil, false, false)
	require.NoError(t, err)
	assert.Empty(t, helpers)
}

func TestWorkerHostHelperPluginFlagWiresExternalBinaryAndScopes(t *testing.T) {
	t.Setenv(envWorkerHostHelperPlugins, "env-helper=/env/bin")
	helpers, err := resolveWorkerHostHelpers(
		[]string{"git-credential=/opt/sofa/sofa-executor"},
		true,
		false,
	)
	require.NoError(t, err)
	require.Len(t, helpers, 1)
	registration, ok := helpers["git-credential"]
	require.True(t, ok)
	assert.Nil(t, registration.Helper)
	assert.Equal(t, "/opt/sofa/sofa-executor", registration.ExternalBinary)
	assert.Equal(t, []string{model.SecretScopeHostHelper}, registration.Scopes)

	legacy, err := resolveWorkerHostHelpers(
		[]string{"git-credential=/opt/sofa/sofa-executor"},
		true,
		true,
	)
	require.NoError(t, err)
	legacyRegistration, ok := legacy["git-credential"]
	require.True(t, ok)
	assert.ElementsMatch(t, []string{model.SecretScopeHostHelper, model.SecretScopeGitCredHelper}, legacyRegistration.Scopes)
}

func TestWorkerHostHelperPluginsEnvAndParsing(t *testing.T) {
	t.Setenv(envWorkerHostHelperPlugins, "git-credential=/env/bin, helper-two=/env/two")
	helpers, err := resolveWorkerHostHelpers(nil, false, false)
	require.NoError(t, err)
	require.Len(t, helpers, 2)
	assert.Equal(t, "/env/bin", helpers["git-credential"].ExternalBinary)
	assert.Equal(t, "/env/two", helpers["helper-two"].ExternalBinary)

	for _, tc := range []struct {
		name  string
		value string
	}{
		{"missing separator", "git-credential"},
		{"empty name", "=/bin/helper"},
		{"empty binary", "git-credential="},
		{"invalid name", "Git_Credential=/bin/helper"},
		{"empty entry", "git-credential=/bin/helper,"},
		{"conflicting duplicate", "git-credential=/bin/a,git-credential=/bin/b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseHostHelperPlugins([]string{tc.value}, "test")
			require.Error(t, err)
		})
	}
}

func TestWorkerEnvCompatibilityFallback(t *testing.T) {
	t.Run("taints prefer NIB_WORKER_TAINTS", func(t *testing.T) {
		t.Setenv(envWorkerTaints, "gpu")
		t.Setenv(envWorkerTaintsCompat, "legacy")
		got, err := resolveWorkerTaints(nil, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"gpu"}, got)
	})
	t.Run("taints fall back to SOFA_WORKER_TAINTS", func(t *testing.T) {
		unsetEnvForTest(t, envWorkerTaints)
		t.Setenv(envWorkerTaintsCompat, "legacy")
		got, err := resolveWorkerTaints(nil, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"legacy"}, got)
	})
	t.Run("executor plugins prefer NIB_WORKER_EXECUTOR_PLUGINS", func(t *testing.T) {
		t.Setenv(envWorkerExecutorPlugins, "/nib/plugin")
		t.Setenv(envWorkerExecutorPluginsCompat, "/legacy/plugin")
		got, err := resolveWorkerExecutorPlugins(nil, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"/nib/plugin"}, got)
	})
	t.Run("executor plugins fall back to SOFA_WORKER_EXECUTOR_PLUGINS", func(t *testing.T) {
		unsetEnvForTest(t, envWorkerExecutorPlugins)
		t.Setenv(envWorkerExecutorPluginsCompat, "/legacy/plugin")
		got, err := resolveWorkerExecutorPlugins(nil, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"/legacy/plugin"}, got)
	})
}

func postWorkerJSON(t *testing.T, h http.Handler, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func secretPolicyStartRequest(pid string, index int, namespace, source string) worker.StartTaskReq {
	taskID := "task-secret-policy-" + strconv.Itoa(index)
	return worker.StartTaskReq{
		TaskID:     taskID,
		Generation: 1,
		Attempt:    1,
		LeaseID:    "lease-" + taskID,
		LeaseKey:   "claim-" + taskID,
		ProcessID:  pid,
		Spec: model.TaskSpec{
			TaskID:     taskID,
			Owner:      model.OwnerRef{Namespace: namespace, Kind: "nib.test", ID: "run-secret-policy"},
			Executor:   checkpointfailover.DemoExecutorName,
			Generation: 1,
			Payload:    json.RawMessage(`{}`),
			SecretRefs: []model.SecretRef{{Name: "helper", Source: source, Scope: model.SecretScopeHostHelper}},
		},
	}
}

func TestNewTaskWorkerInjectsNamespaceSecretPolicy(t *testing.T) {
	t.Setenv(envWorkerExecutorPlugins, "")
	t.Setenv("OTHER_291C_SOURCE", "synthetic-other-291c-value")
	unsetEnvForTest(t, "NIB_291C_SHARED_SOURCE")
	unsetEnvForTest(t, "SOFA_291C_OWN_SOURCE")
	prep := &workerPrepared{
		processID:               "proc-secret-policy",
		appID:                   "app-secret-policy",
		capacity:                worker.Capacity{MaxConcurrency: 1},
		secretAllowedNamespaces: []string{"sofa"},
		secretSharedSources:     []string{"NIB_291C_SHARED_SOURCE"},
	}
	cmd := newWorkerCommand()
	w, err := newTaskWorker(context.Background(), cmd, workerConfig{}, prep, func() daprclient.Client { return nil })
	require.NoError(t, err)
	defer w.Stop()

	cases := []struct {
		name       string
		namespace  string
		source     string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "disallowed namespace rejected even with shared source",
			namespace:  "other",
			source:     "NIB_291C_SHARED_SOURCE",
			wantStatus: http.StatusForbidden,
			wantCode:   "SECRET_OWNER_UNAUTHORIZED",
		},
		{
			name:       "allowed namespace rejects cross-namespace source",
			namespace:  "sofa",
			source:     "OTHER_291C_SOURCE",
			wantStatus: http.StatusForbidden,
			wantCode:   "SECRET_OWNER_UNAUTHORIZED",
		},
		{
			name:       "allowed namespace accepts explicit shared source",
			namespace:  "sofa",
			source:     "NIB_291C_SHARED_SOURCE",
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "SECRET_SOURCE_MISSING",
		},
		{
			name:       "allowed namespace accepts own prefix source",
			namespace:  "sofa",
			source:     "SOFA_291C_OWN_SOURCE",
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "SECRET_SOURCE_MISSING",
		},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := secretPolicyStartRequest(prep.processID, index, tc.namespace, tc.source)
			rec := postWorkerJSON(t, w.Handler(), "/start_task", req)
			assert.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), tc.wantCode)
		})
	}
}

func TestBuildWorkerExecutorsRegistersContainer(t *testing.T) {
	t.Setenv(envWorkerExecutorPlugins, "")
	registry, err := buildWorkerExecutors(t.Context(), newWorkerCommand(), workerConfig{}, &workerPrepared{})
	require.NoError(t, err)
	require.NotNil(t, registry)
	require.Contains(t, registry.SupportedExecutors(), checkpointfailover.DemoExecutorName)

	require.Contains(t, registry.SupportedExecutors(), "sandbox.container")
}

func TestWorkerVersionedPluginPolicyFlags(t *testing.T) {
	const source = "github.com/example/executor"
	const helperSource = "git-credential=github.com/example/credentials"
	for _, tc := range []struct {
		name                           string
		args                           []string
		cacheDir                       string
		offline                        bool
		executorSources, helperSources []string
		ttl                            time.Duration
		max                            int
	}{
		{name: "empty defaults fail closed", ttl: 10 * time.Minute, max: 16},
		{name: "executor permission grants no helper permission", args: []string{"--allow-executor-source", source}, executorSources: []string{source}, ttl: 10 * time.Minute, max: 16},
		{name: "helper permission grants no executor permission", args: []string{"--allow-host-helper-source", helperSource}, helperSources: []string{helperSource}, ttl: 10 * time.Minute, max: 16},
		{
			name: "repeatable scoped sources and explicit pool settings",
			args: []string{
				"--plugin-cache-dir", "cache with spaces", "--plugin-offline", "--plugin-idle-ttl", "1m30s", "--plugin-max-pooled", "3",
				"--allow-executor-source", source, "--allow-executor-source=github.com/other/executor",
				"--allow-host-helper-source", helperSource, "--allow-host-helper-source=git-credential=github.com/other/credentials",
				"--allow-host-helper-source=artifact-auth=github.com/example/credentials",
			},
			cacheDir: "cache with spaces", offline: true, ttl: 90 * time.Second, max: 3,
			executorSources: []string{source, "github.com/other/executor"},
			helperSources:   []string{helperSource, "git-credential=github.com/other/credentials", "artifact-auth=github.com/example/credentials"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newRootCommand()
			cmd, _, err := root.Find([]string{"worker"})
			require.NoError(t, err)
			require.Equal(t, "worker", cmd.Name())
			// Stop after real Cobra argv parsing, before worker startup requires Dapr.
			ran := false
			cmd.RunE = func(*cobra.Command, []string) error { ran = true; return nil }
			root.SetArgs(append([]string{"worker"}, tc.args...))
			err = root.ExecuteContext(t.Context())
			names := []string{"plugin-cache-dir", "plugin-offline", "allow-executor-source", "allow-host-helper-source", "plugin-idle-ttl", "plugin-max-pooled"}
			var missing []string
			for _, name := range names {
				if cmd.Flags().Lookup(name) == nil {
					missing = append(missing, name)
				}
			}
			require.Empty(t, missing)
			require.NoError(t, err)
			require.True(t, ran)
			cacheDir, err := cmd.Flags().GetString("plugin-cache-dir")
			require.NoError(t, err)
			if tc.cacheDir != "" {
				require.Equal(t, tc.cacheDir, cacheDir)
			}
			offline, err := cmd.Flags().GetBool("plugin-offline")
			require.NoError(t, err)
			require.Equal(t, tc.offline, offline)
			ttl, err := cmd.Flags().GetDuration("plugin-idle-ttl")
			require.NoError(t, err)
			require.Equal(t, tc.ttl, ttl)
			max, err := cmd.Flags().GetInt("plugin-max-pooled")
			require.NoError(t, err)
			require.Equal(t, tc.max, max)
			requireWorkerPluginSourceFlag(t, cmd, "allow-executor-source", tc.executorSources)
			requireWorkerPluginSourceFlag(t, cmd, "allow-host-helper-source", tc.helperSources)
		})
	}
}

func requireWorkerPluginSourceFlag(t *testing.T, cmd *cobra.Command, flag string, want []string) {
	t.Helper()
	value, ok := cmd.Flags().Lookup(flag).Value.(interface{ GetSlice() []string })
	require.True(t, ok, "%s must accept repeated values", flag)
	require.ElementsMatch(t, want, value.GetSlice())
}

// This test enters the production Cobra -> prepareWorker -> newTaskWorker ->
// loopback Dapr callback path. It observes the registry wire payload and the
// pinned task admission response, rather than replacing RunE.
func TestWorkerVersionedPolicyFlagsReachProductionAssembly(t *testing.T) {
	const source = "github.com/example/executor"
	cacheDir := t.TempDir()
	dapr, port := startVersionedPolicyDapr(t)
	callback, err := ensureConcreteAddr("127.0.0.1:0")
	require.NoError(t, err)
	cmd := newWorkerCommand()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	args := []string{
		"--listen", callback, "--id", "worker-policy-fixture", "--state-dir", t.TempDir(),
		"--dapr-grpc-port", port, "--app-api-token=", "--dapr-api-token=", "--heartbeat-interval=1h",
		"--plugin-cache-dir", cacheDir, "--plugin-offline", "--plugin-idle-ttl", "90s", "--plugin-max-pooled", "1",
		"--max-concurrency", "2",
		"--allow-executor-source", source, "--allow-executor-source", "github.com/example/second",
		"--allow-host-helper-source", "fixture-helper=" + source,
		"--allow-host-helper-source", "fixture-helper=github.com/example/helper-only",
	}
	cmd.SetArgs(args)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	select {
	case <-dapr.registered:
	case runErr := <-done:
		t.Fatalf("worker exited before registration: %v", runErr)
	case <-time.After(versionedPolicyWatchdog):
		t.Fatal("worker did not register with loopback Dapr")
	}
	registered := dapr.registration()
	require.NotNil(t, cmd.Flags().Lookup("plugin-cache-dir"))
	require.Equal(t, []string{source, "github.com/example/second"}, registered.AllowedExecutorSources)
	require.Equal(t, 1, registered.MaxConcurrency, "versioned pool bound must cap advertised concurrency")

	ref := model.PluginRef{Source: source, Version: "1.0.0", Assets: map[string]model.PluginAsset{
		runtime.GOOS + "_" + runtime.GOARCH: {SHA256: strings.Repeat("a", 64), BinaryName: "fixture"},
	}}
	req := worker.StartTaskReq{TaskID: "offline-cache-miss", ProcessID: "worker-policy-fixture", Generation: 1, Attempt: 1, LeaseID: "lease-policy", Spec: model.TaskSpec{
		TaskID: "offline-cache-miss", Executor: "test.exec", ExecutorRef: &ref, Owner: model.OwnerRef{Namespace: "tenant-a", Kind: "run", ID: "owner"},
	}}
	response := postWorkerURL(t, callback, "/start_task", req)
	require.Error(t, worker.NewVersionedExecutorResolver(worker.VersionedExecutorOptions{}).CanAdmit(&ref))
	require.Equal(t, http.StatusUnprocessableEntity, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "plugin is not cached and installer is offline",
		"offline cache miss must report the offline policy reason")
	require.Zero(t, dapr.startRequests.Load(), "offline cache miss must not start task actor")
	cancel()
	select {
	case runErr := <-done:
		require.ErrorIs(t, runErr, context.Canceled)
	case <-time.After(versionedPolicyWatchdog):
		t.Fatal("worker command did not stop")
	}
}

func TestBuildWorkerVersionedPluginsFailsClosedByDefault(t *testing.T) {
	cfg := workerConfig{pluginCacheDir: t.TempDir(), pluginIdleTTL: time.Minute, pluginMaxPooled: 4}
	execResolver, helperResolver, err := buildWorkerVersionedPlugins(cfg)
	require.NoError(t, err)
	require.NotNil(t, execResolver)
	require.NotNil(t, helperResolver)
	_, ok := helperResolver.(*worker.VersionedHostHelperResolver)
	require.True(t, ok, "CLI must always install an independent versioned helper resolver")
	ref := model.PluginRef{Source: "github.com/example/executor", Version: "1.0.0", Assets: map[string]model.PluginAsset{
		runtime.GOOS + "_" + runtime.GOARCH: {SHA256: strings.Repeat("a", 64), BinaryName: "fixture"},
	}}
	require.Error(t, execResolver.CanAdmit(&ref), "empty executor allowlist must fail closed")
	task := executor.AssignedTask{Spec: model.TaskSpec{
		HostHelperRefs: map[string]model.PluginRef{"fixture-helper": ref},
	}}
	_, found, err := helperResolver.Resolve(t.Context(), task, "fixture-helper")
	require.False(t, found)
	require.Error(t, err, "empty helper allowlist must fail closed")
}

func TestWorkerVersionedHostHelperLegacyScopePolicy(t *testing.T) {
	const source = "github.com/example/helper-fixture"
	const helperName = "fixture-helper"
	body := []byte("#!/bin/sh\nexit 0\n")
	bodySum := sha256.Sum256(body)
	sha := hex.EncodeToString(bodySum[:])
	canonical, err := model.NormalizePluginSource(source)
	require.NoError(t, err)
	sourceSum := sha256.Sum256([]byte(canonical))
	platform := runtime.GOOS + "_" + runtime.GOARCH
	cacheDir := t.TempDir()
	binaryDir := filepath.Join(
		cacheDir,
		hex.EncodeToString(sourceSum[:]),
		"1.0.0",
		platform,
		sha,
	)
	require.NoError(t, os.MkdirAll(binaryDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(binaryDir, helperName), body, 0o600))
	ref := model.PluginRef{Source: source, Version: "1.0.0", Assets: map[string]model.PluginAsset{
		platform: {SHA256: sha, BinaryName: helperName},
	}}
	task := executor.AssignedTask{TaskID: "helper-scope", Spec: model.TaskSpec{
		HostHelperRefs: map[string]model.PluginRef{helperName: ref},
	}}
	for _, tc := range []struct {
		name       string
		legacy     bool
		wantScopes []string
	}{
		{name: "default host helper only", wantScopes: []string{model.SecretScopeHostHelper}},
		{
			name:       "legacy git scope opt-in",
			legacy:     true,
			wantScopes: []string{model.SecretScopeHostHelper, model.SecretScopeGitCredHelper},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := workerConfig{
				pluginCacheDir:           cacheDir,
				pluginOffline:            true,
				pluginIdleTTL:            time.Minute,
				pluginMaxPooled:          4,
				allowHostHelperSources:   []string{helperName + "=" + source},
				hostHelperLegacyGitScope: tc.legacy,
			}
			_, helperResolver, buildErr := buildWorkerVersionedPlugins(cfg)
			require.NoError(t, buildErr)
			registration, found, resolveErr := helperResolver.Resolve(t.Context(), task, helperName)
			require.NoError(t, resolveErr)
			require.True(t, found)
			require.ElementsMatch(t, tc.wantScopes, registration.Scopes)
			require.NotEmpty(t, registration.ExternalBinary)
		})
	}
}

const versionedPolicyWatchdog = 12 * time.Second

type versionedPolicyDapr struct {
	pb.UnimplementedDaprServer
	registered    chan struct{}
	mu            sync.Mutex
	req           registry.RegisterProcessReq
	startRequests atomic.Int32
}

func startVersionedPolicyDapr(t *testing.T) (*versionedPolicyDapr, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	fixture := &versionedPolicyDapr{registered: make(chan struct{}, 1)}
	server := grpc.NewServer()
	pb.RegisterDaprServer(server, fixture)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return fixture, strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
}

func (d *versionedPolicyDapr) registration() registry.RegisterProcessReq {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.req
}

func (d *versionedPolicyDapr) InvokeActor(_ context.Context, req *pb.InvokeActorRequest) (*pb.InvokeActorResponse, error) {
	var response any
	switch req.GetMethod() {
	case "RegisterProcess":
		if err := json.Unmarshal(req.GetData(), &d.req); err != nil {
			return nil, status.Error(codes.InvalidArgument, "registration decode")
		}
		select {
		case d.registered <- struct{}{}:
		default:
		}
		response = registry.RegisterProcessResp{Registered: true, Status: registry.StatusHealthy}
	case "StartExecution":
		d.startRequests.Add(1)
		response = task.StartExecutionResp{Accepted: true, Status: model.TaskStatusRunning}
	case "CompleteTask":
		response = task.CompleteTaskResp{Accepted: true, Terminal: true}
	default:
		return nil, status.Errorf(codes.Unimplemented, "unexpected worker RPC %s", req.GetMethod())
	}
	data, err := json.Marshal(response)
	if err != nil {
		return nil, err
	}
	return &pb.InvokeActorResponse{Data: data}, nil
}

func (*versionedPolicyDapr) PublishEvent(context.Context, *pb.PublishEventRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

func postWorkerURL(t *testing.T, addr, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+path, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	rec := httptest.NewRecorder()
	rec.Code = response.StatusCode
	_, err = rec.Body.ReadFrom(response.Body)
	require.NoError(t, err)
	return rec
}

func TestWorkerDefaultVersionedAllowlistRemainsEmptyInAssembly(t *testing.T) {
	dapr, port := startVersionedPolicyDapr(t)
	callback, err := ensureConcreteAddr("127.0.0.1:0")
	require.NoError(t, err)
	cmd := newWorkerCommand()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--listen", callback, "--id", "worker-empty-policy", "--state-dir", t.TempDir(),
		"--dapr-grpc-port", port, "--app-api-token=", "--dapr-api-token=", "--heartbeat-interval=1h"})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	select {
	case <-dapr.registered:
	case runErr := <-done:
		t.Fatalf("worker exited before registration: %v", runErr)
	case <-time.After(versionedPolicyWatchdog):
		t.Fatal("default worker did not register with loopback Dapr")
	}
	registered := dapr.registration()
	require.Empty(t, registered.AllowedExecutorSources)
	ref := model.PluginRef{Source: "github.com/default-denied/executor", Version: "1.0.0", Assets: map[string]model.PluginAsset{
		runtime.GOOS + "_" + runtime.GOARCH: {SHA256: strings.Repeat("b", 64), BinaryName: "fixture"},
	}}
	req := worker.StartTaskReq{TaskID: "default-denied", ProcessID: "worker-empty-policy", Generation: 1, Attempt: 1, LeaseID: "empty-policy-lease",
		Spec: model.TaskSpec{TaskID: "default-denied", Executor: "test.exec", ExecutorRef: &ref, Owner: model.OwnerRef{Namespace: "tenant-a", Kind: "run", ID: "owner"}}}
	response := postWorkerURL(t, callback, "/start_task", req)
	require.Equal(t, http.StatusUnprocessableEntity, response.Code, response.Body.String())
	require.Zero(t, dapr.startRequests.Load())
	cancel()
	select {
	case runErr := <-done:
		require.ErrorIs(t, runErr, context.Canceled)
	case <-time.After(versionedPolicyWatchdog):
		t.Fatal("default worker command did not stop")
	}
}

// --- QC round 2 regression tests ---

func TestQCStaticWorkerKeepsConfiguredConcurrency(t *testing.T) {
	dapr, port := startVersionedPolicyDapr(t)
	callback, err := ensureConcreteAddr("127.0.0.1:0")
	require.NoError(t, err)
	cmd := newWorkerCommand()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--listen", callback, "--id", "qc-static-worker", "--state-dir", t.TempDir(),
		"--dapr-grpc-port", port, "--app-api-token=", "--dapr-api-token=", "--heartbeat-interval=1h", "--max-concurrency=20"})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	defer cancel()
	select {
	case <-dapr.registered:
	case err := <-done:
		t.Fatalf("worker exited before registration: %v", err)
	case <-time.After(versionedPolicyWatchdog):
		t.Fatal("worker did not register")
	}
	registered := dapr.registration()
	require.Empty(t, registered.AllowedExecutorSources)
	require.Equal(t, 20, registered.MaxConcurrency, "an unused versioned executor pool must not cap static capacity")
	ref := model.PluginRef{Source: "github.com/denied/executor", Version: "1.0.0", Assets: map[string]model.PluginAsset{
		runtime.GOOS + "_" + runtime.GOARCH: {SHA256: strings.Repeat("c", 64), BinaryName: "fixture"},
	}}
	req := worker.StartTaskReq{TaskID: "qc-static-pinned", ProcessID: "qc-static-worker", Generation: 1, Attempt: 1, LeaseID: "qc-static-pinned-lease",
		Spec: model.TaskSpec{TaskID: "qc-static-pinned", Executor: "test.exec", ExecutorRef: &ref, Owner: model.OwnerRef{Namespace: "tenant-a", Kind: "run", ID: "owner"}}}
	response := postWorkerURL(t, callback, "/start_task", req)
	require.Equal(t, http.StatusUnprocessableEntity, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "UNSUPPORTED_EXECUTOR")
	require.Zero(t, dapr.startRequests.Load(), "empty executor policy must fail closed before dispatch")
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(versionedPolicyWatchdog):
		t.Fatal("worker did not stop")
	}
}
