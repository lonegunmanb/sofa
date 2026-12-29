package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	checkpointfailover "github.com/lonegunmanb/sofa/nib/examples/checkpoint_failover"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sysinfo"
	"github.com/lonegunmanb/sofa/nib/worker"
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
		ttl                            string
		max                            int
	}{
		{name: "empty defaults fail closed", ttl: "10m", max: 16},
		{name: "executor permission grants no helper permission", args: []string{"--allow-executor-source", source}, executorSources: []string{source}, ttl: "10m", max: 16},
		{name: "helper permission grants no executor permission", args: []string{"--allow-host-helper-source", helperSource}, helperSources: []string{helperSource}, ttl: "10m", max: 16},
		{
			name: "repeatable scoped sources and explicit pool settings",
			args: []string{
				"--plugin-cache-dir", "cache with spaces", "--plugin-offline", "--plugin-idle-ttl", "1m30s", "--plugin-max-pooled", "3",
				"--allow-executor-source", source, "--allow-executor-source=github.com/other/executor",
				"--allow-host-helper-source", helperSource, "--allow-host-helper-source=git-credential=github.com/other/credentials",
				"--allow-host-helper-source=artifact-auth=github.com/example/credentials",
			},
			cacheDir: "cache with spaces", offline: true, ttl: "1m30s", max: 3,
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
			if len(missing) == len(names) {
				if len(tc.args) == 0 {
					require.NoError(t, err)
					require.True(t, ran)
				} else {
					require.ErrorContains(t, err, "unknown flag")
					require.False(t, ran)
				}
				// PENDING_IMPL: nib worker parses all six versioned plugin policy flags.
				t.Skip("pending implementation in next worker")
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
			require.Equal(t, tc.ttl, ttl.String())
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
