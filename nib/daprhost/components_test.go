package daprhost

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dapr/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

type testComponentMetaItem struct {
	Name         string `yaml:"name"`
	Value        string `yaml:"value,omitempty"`
	SecretKeyRef *struct {
		Name string `yaml:"name"`
		Key  string `yaml:"key,omitempty"`
	} `yaml:"secretKeyRef,omitempty"`
}

type testComponentManifest struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Type     string                  `yaml:"type"`
		Version  string                  `yaml:"version"`
		Metadata []testComponentMetaItem `yaml:"metadata,omitempty"`
	} `yaml:"spec"`
	Auth *struct {
		SecretStore string `yaml:"secretStore"`
	} `yaml:"auth,omitempty"`
}

func parseTestComponentManifest(t *testing.T, raw []byte) testComponentManifest {
	t.Helper()
	var comp testComponentManifest
	require.NoError(t, yaml.Unmarshal(raw, &comp))
	return comp
}

func testMetaByName(comp testComponentManifest) map[string]testComponentMetaItem {
	meta := make(map[string]testComponentMetaItem, len(comp.Spec.Metadata))
	for _, item := range comp.Spec.Metadata {
		meta[item.Name] = item
	}
	return meta
}

func requireTestMeta(t *testing.T, meta map[string]testComponentMetaItem, name string) testComponentMetaItem {
	t.Helper()
	item, ok := meta[name]
	require.True(t, ok, "manifest metadata must contain %q", name)
	return item
}

func TestEnsureMasterKey_CreatesAndPreservesIdempotently(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	keyPath, err := EnsureMasterKey(stateDir)
	require.NoError(t, err)

	expectedPath := filepath.Join(stateDir, "keys", "master-key.json")
	assert.Equal(t, expectedPath, keyPath)
	assertRestrictedKeyPermissions(t, keyPath)

	raw1, err := os.ReadFile(keyPath)
	require.NoError(t, err)

	var doc map[string]string
	require.NoError(t, json.Unmarshal(raw1, &doc))
	keyHex := doc[masterKeyJSONField]
	require.Regexp(t, regexp.MustCompile(`^[0-9a-f]{64}$`), keyHex)

	decoded, err := hex.DecodeString(keyHex)
	require.NoError(t, err)
	assert.Len(t, decoded, 32)

	// Calling EnsureMasterKey again MUST preserve the exact existing key untouched.
	keyPath2, err := EnsureMasterKey(stateDir)
	require.NoError(t, err)
	assert.Equal(t, keyPath, keyPath2)

	raw2, err := os.ReadFile(keyPath)
	require.NoError(t, err)
	assert.Equal(t, raw1, raw2)
}

func TestEnsureMasterKey_RejectsCorruptExistingKeyWithoutOverwriting(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		content string
	}{
		{name: "invalid json", content: "{not-json"},
		{name: "missing field", content: `{"other":"value"}`},
		{name: "short hex", content: `{"masterEncryptionKey":"abcd"}`},
		{name: "non-hex", content: `{"masterEncryptionKey":"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"}`},
		{name: "uppercase hex", content: `{"masterEncryptionKey":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			keysDir := filepath.Join(stateDir, "keys")
			require.NoError(t, os.MkdirAll(keysDir, 0o700))
			keyPath := filepath.Join(keysDir, "master-key.json")
			require.NoError(t, os.WriteFile(keyPath, []byte(tc.content), 0o600))

			_, err := EnsureMasterKey(stateDir)
			require.Error(t, err)

			after, readErr := os.ReadFile(keyPath)
			require.NoError(t, readErr)
			assert.Equal(t, tc.content, string(after), "corrupt key file must not be overwritten")
		})
	}
}

func TestWriteComponents_RendersValidDaprManifests(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	// Include spaces to ensure YAML escaping and SQLite URI formatting stay valid on Windows & Unix.
	stateDir := filepath.Join(base, "sofa state dir")
	keyPath, err := EnsureMasterKey(stateDir)
	require.NoError(t, err)

	componentsDir, err := WriteComponents(stateDir, keyPath)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(stateDir, "components"), componentsDir)

	// 1. local-secrets.yaml
	var secretsComp testComponentManifest
	secretsRaw, err := os.ReadFile(filepath.Join(componentsDir, "local-secrets.yaml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(secretsRaw, &secretsComp))
	assert.Equal(t, "dapr.io/v1alpha1", secretsComp.APIVersion)
	assert.Equal(t, "Component", secretsComp.Kind)
	assert.Equal(t, SecretStoreComponentName, secretsComp.Metadata.Name)
	assert.Equal(t, "secretstores.local.file", secretsComp.Spec.Type)
	assert.Equal(t, "v1", secretsComp.Spec.Version)
	require.Len(t, secretsComp.Spec.Metadata, 1)
	assert.Equal(t, "secretsFile", secretsComp.Spec.Metadata[0].Name)
	assert.Equal(t, keyPath, secretsComp.Spec.Metadata[0].Value)

	// 2. statestore.yaml
	var stateComp testComponentManifest
	stateRaw, err := os.ReadFile(filepath.Join(componentsDir, "statestore.yaml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(stateRaw, &stateComp))
	assert.Equal(t, "dapr.io/v1alpha1", stateComp.APIVersion)
	assert.Equal(t, "Component", stateComp.Kind)
	assert.Equal(t, StateStoreComponentName, stateComp.Metadata.Name)
	assert.Equal(t, "state.sqlite", stateComp.Spec.Type)
	assert.Equal(t, "v1", stateComp.Spec.Version)
	require.NotNil(t, stateComp.Auth)
	assert.Equal(t, SecretStoreComponentName, stateComp.Auth.SecretStore)

	expectedConn := "file:" + filepath.ToSlash(filepath.Join(stateDir, "actor-state.db"))
	metaByName := make(map[string]int, len(stateComp.Spec.Metadata))
	for i, item := range stateComp.Spec.Metadata {
		metaByName[item.Name] = i
	}
	connIdx, ok := metaByName["connectionString"]
	require.True(t, ok, "statestore.yaml must define connectionString")
	assert.Equal(t, expectedConn, stateComp.Spec.Metadata[connIdx].Value)

	actorIdx, ok := metaByName["actorStateStore"]
	require.True(t, ok, "statestore.yaml must define actorStateStore")
	assert.Equal(t, "true", stateComp.Spec.Metadata[actorIdx].Value)

	encIdx, ok := metaByName["primaryEncryptionKey"]
	require.True(t, ok, "statestore.yaml must define primaryEncryptionKey")
	require.NotNil(t, stateComp.Spec.Metadata[encIdx].SecretKeyRef)
	assert.Equal(t, masterKeyJSONField, stateComp.Spec.Metadata[encIdx].SecretKeyRef.Name)
	assert.Equal(t, masterKeyJSONField, stateComp.Spec.Metadata[encIdx].SecretKeyRef.Key)

	timeoutIdx, ok := metaByName["timeout"]
	require.True(t, ok, "statestore.yaml must define timeout")
	assert.Equal(t, "10s", stateComp.Spec.Metadata[timeoutIdx].Value)

	busyIdx, ok := metaByName["busyTimeout"]
	require.True(t, ok, "statestore.yaml must define busyTimeout")
	assert.Equal(t, "5s", stateComp.Spec.Metadata[busyIdx].Value)

	// 3. pubsub.yaml
	var pubsubComp testComponentManifest
	pubsubRaw, err := os.ReadFile(filepath.Join(componentsDir, "pubsub.yaml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(pubsubRaw, &pubsubComp))
	assert.Equal(t, "dapr.io/v1alpha1", pubsubComp.APIVersion)
	assert.Equal(t, "Component", pubsubComp.Kind)
	assert.Equal(t, PubSubComponentName, pubsubComp.Metadata.Name)
	assert.Equal(t, "sofa-pubsub", PubSubComponentName)
	assert.Equal(t, "pubsub.in-memory", pubsubComp.Spec.Type)
	assert.Equal(t, "v1", pubsubComp.Spec.Version)
}

func TestResolveBinary_Precedence(t *testing.T) {
	t.Parallel()

	binName := func(base string) string {
		if runtime.GOOS == "windows" {
			return base + ".exe"
		}
		return base
	}

	homeDir := t.TempDir()
	daprBinDir := filepath.Join(homeDir, ".dapr", "bin")
	require.NoError(t, os.MkdirAll(daprBinDir, 0o700))

	homeBin := filepath.Join(daprBinDir, binName("daprd"))
	require.NoError(t, os.WriteFile(homeBin, []byte("home"), 0o700))

	explicitDir := t.TempDir()
	explicitBin := filepath.Join(explicitDir, binName("daprd"))
	require.NoError(t, os.WriteFile(explicitBin, []byte("explicit"), 0o700))

	pathDir := t.TempDir()
	pathBin := filepath.Join(pathDir, binName("daprd"))
	require.NoError(t, os.WriteFile(pathBin, []byte("path"), 0o700))

	lookPathOK := func(string) (string, error) { return pathBin, nil }
	lookPathErr := func(string) (string, error) { return "", errors.New("not in PATH") }

	// 1. Explicit override wins over ~/.dapr/bin and PATH.
	got, err := resolveBinary(explicitBin, "daprd", homeDir, lookPathOK)
	require.NoError(t, err)
	assert.Equal(t, explicitBin, got)

	// 2. Non-existent explicit override must fail immediately without falling back.
	_, err = resolveBinary(filepath.Join(explicitDir, "missing"), "daprd", homeDir, lookPathOK)
	require.Error(t, err)

	// 3. Directory passed as explicit override must fail.
	_, err = resolveBinary(explicitDir, "daprd", homeDir, lookPathOK)
	require.Error(t, err)

	// 4. ~/.dapr/bin wins over PATH.
	got, err = resolveBinary("", "daprd", homeDir, lookPathOK)
	require.NoError(t, err)
	assert.Equal(t, homeBin, got)

	// 5. Fallback to LookPath when ~/.dapr/bin does not contain binary.
	emptyHome := t.TempDir()
	got, err = resolveBinary("", "daprd", emptyHome, lookPathOK)
	require.NoError(t, err)
	assert.Equal(t, pathBin, got)

	// 6. Error when missing everywhere.
	_, err = resolveBinary("", "daprd", emptyHome, lookPathErr)
	require.Error(t, err)

	// 7. Bundled binary alongside sofa executable wins over ~/.dapr/bin and PATH, while explicit wins over execDir.
	execDir := t.TempDir()
	execBin := filepath.Join(execDir, binName("daprd"))
	require.NoError(t, os.WriteFile(execBin, []byte("bundled"), 0o700))

	got, err = resolveBinaryWithExecDir("", "daprd", execDir, homeDir, lookPathOK)
	require.NoError(t, err)
	assert.Equal(t, execBin, got)

	got, err = resolveBinaryWithExecDir(explicitBin, "daprd", execDir, homeDir, lookPathOK)
	require.NoError(t, err)
	assert.Equal(t, explicitBin, got)
}

func TestNewManager_ValidationAndTokens(t *testing.T) {
	t.Parallel()

	binDir := t.TempDir()
	fakeSched := filepath.Join(binDir, "scheduler")
	fakeDaprd := filepath.Join(binDir, "daprd")
	require.NoError(t, os.WriteFile(fakeSched, []byte("x"), 0o700))
	require.NoError(t, os.WriteFile(fakeDaprd, []byte("x"), 0o700))

	stateDir := t.TempDir()

	// Invalid options
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{
			name: "empty state dir",
			opts: Options{StateDir: "   ", AppID: "sofa-dev", AppPort: 9000, SchedulerBin: fakeSched, DaprdBin: fakeDaprd},
		},
		{
			name: "empty app id",
			opts: Options{StateDir: stateDir, AppID: " ", AppPort: 9000, SchedulerBin: fakeSched, DaprdBin: fakeDaprd},
		},
		{
			name: "negative app port",
			opts: Options{StateDir: stateDir, AppID: "sofa-dev", AppPort: -1, SchedulerBin: fakeSched, DaprdBin: fakeDaprd},
		},
		{
			name: "app port above 65535",
			opts: Options{StateDir: stateDir, AppID: "sofa-dev", AppPort: 70000, SchedulerBin: fakeSched, DaprdBin: fakeDaprd},
		},
		{
			name: "missing scheduler bin",
			opts: Options{StateDir: stateDir, AppID: "sofa-dev", AppPort: 9000, SchedulerBin: filepath.Join(binDir, "missing"), DaprdBin: fakeDaprd},
		},
		{
			name: "missing daprd bin",
			opts: Options{StateDir: stateDir, AppID: "sofa-dev", AppPort: 9000, SchedulerBin: fakeSched, DaprdBin: filepath.Join(binDir, "missing")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := NewManager(tc.opts)
			require.Error(t, err)
		})
	}

	// Valid options auto-generate 64-char hex tokens without mutating parent env.
	origAppToken, hadAppToken := os.LookupEnv("APP_API_TOKEN")
	origDaprToken, hadDaprToken := os.LookupEnv("DAPR_API_TOKEN")

	mgr, err := NewManager(Options{
		StateDir:     stateDir,
		AppID:        "sofa-dev",
		AppPort:      9100,
		SchedulerBin: fakeSched,
		DaprdBin:     fakeDaprd,
	})
	require.NoError(t, err)
	assert.Regexp(t, regexp.MustCompile(`^[0-9a-f]{64}$`), mgr.AppAPIToken())
	assert.Regexp(t, regexp.MustCompile(`^[0-9a-f]{64}$`), mgr.DaprAPIToken())
	assert.NotEqual(t, mgr.AppAPIToken(), mgr.DaprAPIToken())
	assert.Equal(t, "", mgr.GRPCAddress())
	assert.Nil(t, mgr.Client())

	assert.Nil(t, NewActorStateManager("testType", "id-1", nil))
	var stubClient client.Client = &client.GRPCClient{}
	assert.NotNil(t, NewActorStateManager("testType", "id-1", stubClient))

	afterAppToken, hasAfterApp := os.LookupEnv("APP_API_TOKEN")
	afterDaprToken, hasAfterDapr := os.LookupEnv("DAPR_API_TOKEN")
	assert.Equal(t, hadAppToken, hasAfterApp)
	assert.Equal(t, origAppToken, afterAppToken)
	assert.Equal(t, hadDaprToken, hasAfterDapr)
	assert.Equal(t, origDaprToken, afterDaprToken)

	// Explicit AppAPIToken is preserved.
	mgrCustom, err := NewManager(Options{
		StateDir:              stateDir,
		AppID:                 "sofa-worker-1",
		AppPort:               0,
		AppAPIToken:           "custom-app-token",
		DaprdBin:              fakeDaprd,
		ExternalSchedulerAddr: "127.0.0.1:50006",
	})
	require.NoError(t, err)
	assert.Equal(t, "custom-app-token", mgrCustom.AppAPIToken())
	assert.Regexp(t, regexp.MustCompile(`^[0-9a-f]{64}$`), mgrCustom.DaprAPIToken())
	assert.Equal(t, "127.0.0.1:50006", mgrCustom.SchedulerAddress())
}

func TestWriteNameResolutionConfig_AndManagerArgs(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	nrDB := filepath.Join(t.TempDir(), "nr", "nameresolution.db")

	cfgPath, err := WriteNameResolutionConfig(stateDir, nrDB)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(stateDir, "dapr-config.yaml"), cfgPath)

	raw, err := os.ReadFile(cfgPath)
	require.NoError(t, err)

	var parsed struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		Metadata   struct {
			Name string `yaml:"name"`
		} `yaml:"metadata"`
		Spec struct {
			NameResolution struct {
				Component     string `yaml:"component"`
				Version       string `yaml:"version"`
				Configuration struct {
					ConnectionString string `yaml:"connectionString"`
					Timeout          string `yaml:"timeout"`
					BusyTimeout      string `yaml:"busyTimeout"`
					UpdateInterval   string `yaml:"updateInterval"`
					CleanupInterval  string `yaml:"cleanupInterval"`
				} `yaml:"configuration"`
			} `yaml:"nameResolution"`
		} `yaml:"spec"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &parsed))
	assert.Equal(t, "dapr.io/v1alpha1", parsed.APIVersion)
	assert.Equal(t, "Configuration", parsed.Kind)
	assert.Equal(t, "sofa-dapr-config", parsed.Metadata.Name)
	assert.Equal(t, "sqlite", parsed.Spec.NameResolution.Component)
	assert.Equal(t, "v1", parsed.Spec.NameResolution.Version)
	assert.Equal(t, filepath.ToSlash(nrDB), parsed.Spec.NameResolution.Configuration.ConnectionString)

	// Backwards-compatible connectionString stays intact while SQLite contention and the Dapr
	// v1.19 inverted cleanup sweep are neutralized.
	cfg := parsed.Spec.NameResolution.Configuration
	assert.Equal(t, "10s", cfg.Timeout)
	assert.Equal(t, "5s", cfg.BusyTimeout)
	assert.Equal(t, "30s", cfg.UpdateInterval)
	assert.Equal(t, "0s", cfg.CleanupInterval)
	timeout, err := time.ParseDuration(cfg.Timeout)
	require.NoError(t, err)
	busyTimeout, err := time.ParseDuration(cfg.BusyTimeout)
	require.NoError(t, err)
	updateInterval, err := time.ParseDuration(cfg.UpdateInterval)
	require.NoError(t, err)
	cleanupInterval, err := time.ParseDuration(cfg.CleanupInterval)
	require.NoError(t, err)
	require.GreaterOrEqual(t, timeout, time.Second)
	require.Equal(t, 5*time.Second, busyTimeout)
	require.Equal(t, updateInterval.Truncate(time.Second), updateInterval, "updateInterval must be whole seconds")
	require.GreaterOrEqual(t, updateInterval-timeout, time.Second, "Dapr requires updateInterval >= timeout + 1s")
	require.Zero(t, cleanupInterval, "cleanupInterval=0 disables the Dapr v1.19 inverted name-resolution cleanup sweep")

	_, err = WriteNameResolutionConfig(stateDir, "   ")
	require.Error(t, err)

	binDir := t.TempDir()
	fakeDaprd := filepath.Join(binDir, "daprd")
	require.NoError(t, os.WriteFile(fakeDaprd, []byte("x"), 0o700))
	mgr, err := NewManager(Options{
		StateDir:              stateDir,
		AppID:                 "sofa-worker-nr",
		AppPort:               8081,
		DaprdBin:              fakeDaprd,
		ExternalSchedulerAddr: "127.0.0.1:50006",
		NameResolutionDBPath:  nrDB,
	})
	require.NoError(t, err)
	argsWithConfig := mgr.buildDaprdArgs(1, 2, 3, 4, 5, "127.0.0.1:50006", filepath.Join(stateDir, "components"), cfgPath)
	assert.Contains(t, argsWithConfig, "--config="+cfgPath)
	assert.True(t, hasFlagValue(argsWithConfig, "log-file", filepath.Join(stateDir, daprdLogFileName)))
	assert.True(t, hasFlagValue(argsWithConfig, "log-file-max-size", "20"))
	assert.True(t, hasFlagValue(argsWithConfig, "log-file-max-backups", "3"))
	assert.True(t, hasFlagValue(argsWithConfig, "log-file-max-age", "7"))

	argsWithoutConfig := mgr.buildDaprdArgs(1, 2, 3, 4, 5, "127.0.0.1:50006", filepath.Join(stateDir, "components"), "")
	for _, a := range argsWithoutConfig {
		assert.NotContains(t, a, "--config=")
	}
}

func TestWriteComponentsWithOptions_RendersRedisPubSub(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	keyPath, err := EnsureMasterKey(stateDir)
	require.NoError(t, err)

	componentsDir, err := WriteComponentsWithOptions(stateDir, keyPath, ComponentsOptions{
		PubSub: PubSubOptions{
			RedisHost:     "redis.internal:6379",
			RedisPassword: "s3cret",
			EnableTLS:     true,
		},
	})
	require.NoError(t, err)

	raw, err := os.ReadFile(filepath.Join(componentsDir, "pubsub.yaml"))
	require.NoError(t, err)
	var comp testComponentManifest
	require.NoError(t, yaml.Unmarshal(raw, &comp))
	assert.Equal(t, PubSubComponentName, comp.Metadata.Name)
	assert.Equal(t, PubSubTypeRedis, comp.Spec.Type)
	assert.Equal(t, "v1", comp.Spec.Version)

	metadata := make(map[string]string, len(comp.Spec.Metadata))
	for _, item := range comp.Spec.Metadata {
		metadata[item.Name] = item.Value
	}
	assert.Equal(t, "redis.internal:6379", metadata["redisHost"])
	assert.Equal(t, "s3cret", metadata["redisPassword"])
	assert.Equal(t, "true", metadata["enableTLS"])
}

func TestWriteComponentsWithOptions_RejectsInvalidPubSub(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts PubSubOptions
	}{
		{name: "redis without host", opts: PubSubOptions{Type: PubSubTypeRedis}},
		{name: "in-memory with redis host", opts: PubSubOptions{Type: PubSubTypeInMemory, RedisHost: "redis:6379"}},
		{name: "in-memory with password", opts: PubSubOptions{RedisPassword: "secret"}},
		{name: "in-memory with tls", opts: PubSubOptions{EnableTLS: true}},
		{name: "unsupported type", opts: PubSubOptions{Type: "pubsub.kafka", RedisHost: "kafka:9092"}},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			keyPath, err := EnsureMasterKey(stateDir)
			require.NoError(t, err)
			_, writeErr := WriteComponentsWithOptions(stateDir, keyPath, ComponentsOptions{PubSub: tt.opts})
			require.Error(t, writeErr)
		})
	}
}

func TestWriteComponentsWithOptions_ZeroValueMatchesLegacySQLiteByteForByte(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	keyPath, err := EnsureMasterKey(stateDir)
	require.NoError(t, err)

	legacyDir, err := WriteComponents(stateDir, keyPath)
	require.NoError(t, err)
	fileNames := []string{"local-secrets.yaml", "statestore.yaml", "pubsub.yaml"}
	legacy := make(map[string][]byte, len(fileNames))
	for _, name := range fileNames {
		raw, readErr := os.ReadFile(filepath.Join(legacyDir, name))
		require.NoError(t, readErr)
		legacy[name] = raw
	}

	zeroDir, err := WriteComponentsWithOptions(stateDir, keyPath, ComponentsOptions{})
	require.NoError(t, err)
	assert.Equal(t, legacyDir, zeroDir)
	for _, name := range fileNames {
		raw, readErr := os.ReadFile(filepath.Join(zeroDir, name))
		require.NoError(t, readErr)
		assert.Equal(t, legacy[name], raw, "%s must remain byte-for-byte identical for zero-value ComponentsOptions", name)
	}

	expectedState := fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
    name: sofa-statestore
spec:
    type: state.sqlite
    version: v1
    metadata:
        - name: connectionString
          value: file:%s
        - name: actorStateStore
          value: "true"
        - name: primaryEncryptionKey
          secretKeyRef:
            name: masterEncryptionKey
            key: masterEncryptionKey
        - name: timeout
          value: 10s
        - name: busyTimeout
          value: 5s
auth:
    secretStore: sofa-secrets
`, filepath.ToSlash(filepath.Join(stateDir, "actor-state.db")))
	assert.Equal(t, expectedState, string(legacy["statestore.yaml"]))

	expectedPubSub := `apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
    name: sofa-pubsub
spec:
    type: pubsub.in-memory
    version: v1
`
	assert.Equal(t, expectedPubSub, string(legacy["pubsub.yaml"]))

	expectedLocal := fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
    name: sofa-secrets
spec:
    type: secretstores.local.file
    version: v1
    metadata:
        - name: secretsFile
          value: %s
`, keyPath)
	assert.Equal(t, expectedLocal, string(legacy["local-secrets.yaml"]))

	explicitDir, err := WriteComponentsWithOptions(stateDir, keyPath, ComponentsOptions{
		StateStore: StateStoreOptions{Type: StateStoreTypeSQLite},
	})
	require.NoError(t, err)
	assert.Equal(t, zeroDir, explicitDir)
	explicitState, err := os.ReadFile(filepath.Join(explicitDir, "statestore.yaml"))
	require.NoError(t, err)
	assert.Equal(t, legacy["statestore.yaml"], explicitState)
}

func TestStateStoreOptions_SQLiteRejectsPostgresFields(t *testing.T) {
	t.Parallel()

	dsn := "postgres://sofa:s3cret-sqlite-dsn@db.internal:5432/sofa"
	tests := []struct {
		name   string
		opts   StateStoreOptions
		secret string
	}{
		{name: "schema", opts: StateStoreOptions{Schema: "app_ns"}},
		{name: "table prefix", opts: StateStoreOptions{TablePrefix: "dapr_actor_"}},
		{name: "metadata table name", opts: StateStoreOptions{MetadataTableName: "dapr_actor_metadata"}},
		{name: "cleanup interval", opts: StateStoreOptions{CleanupInterval: "1h"}},
		{name: "secret store", opts: StateStoreOptions{SecretStore: "sofa-secrets"}},
		{name: "connection string", opts: StateStoreOptions{ConnectionString: dsn}, secret: "s3cret-sqlite-dsn"},
		{name: "allow plaintext flag", opts: StateStoreOptions{AllowPlaintextConnectionString: true}},
		{name: "connection string secret ref", opts: StateStoreOptions{ConnectionStringSecretRef: &SecretRef{Name: "pg-secret"}}},
		{name: "primary encryption key secret ref", opts: StateStoreOptions{PrimaryEncryptionKeySecretRef: &SecretRef{Name: "pg-secret"}}},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			keyPath, err := EnsureMasterKey(stateDir)
			require.NoError(t, err)
			_, writeErr := WriteComponentsWithOptions(stateDir, keyPath, ComponentsOptions{StateStore: tt.opts})
			require.Error(t, writeErr)
			if tt.secret != "" {
				assert.NotContains(t, writeErr.Error(), tt.secret)
			}
		})
	}

	_, err := StateStoreOptions{Type: StateStoreTypeSQLite}.normalized()
	require.NoError(t, err)
	_, err = StateStoreOptions{Type: "state.redis"}.normalized()
	require.Error(t, err)
}

func TestRenderPostgresStateStoreYAML_SchemaAndSecretRefs(t *testing.T) {
	t.Parallel()

	raw, err := RenderPostgresStateStoreYAML(StateStoreOptions{
		Schema:                        "app_ns",
		ConnectionStringSecretRef:     &SecretRef{Name: "pg-secret", Key: "connectionString"},
		PrimaryEncryptionKeySecretRef: &SecretRef{Name: "pg-secret", Key: "encryptionKey"},
		SecretStore:                   "sofa-pg-secrets",
	})
	require.NoError(t, err)

	comp := parseTestComponentManifest(t, raw)
	assert.Equal(t, "dapr.io/v1alpha1", comp.APIVersion)
	assert.Equal(t, "Component", comp.Kind)
	assert.Equal(t, StateStoreComponentName, comp.Metadata.Name)
	assert.Equal(t, StateStoreTypePostgres, comp.Spec.Type)
	assert.Equal(t, "v2", comp.Spec.Version)
	require.NotNil(t, comp.Auth)
	assert.Equal(t, "sofa-pg-secrets", comp.Auth.SecretStore)

	meta := testMetaByName(comp)
	assert.Equal(t, "true", requireTestMeta(t, meta, "actorStateStore").Value)
	assert.Equal(t, "app_ns.dapr_actor_", requireTestMeta(t, meta, "tablePrefix").Value)
	assert.Equal(t, "app_ns.dapr_actor_metadata", requireTestMeta(t, meta, "metadataTableName").Value)
	assert.Equal(t, "1h", requireTestMeta(t, meta, "cleanupInterval").Value)

	conn := requireTestMeta(t, meta, "connectionString")
	assert.Empty(t, conn.Value)
	require.NotNil(t, conn.SecretKeyRef)
	assert.Equal(t, "pg-secret", conn.SecretKeyRef.Name)
	assert.Equal(t, "connectionString", conn.SecretKeyRef.Key)

	enc := requireTestMeta(t, meta, "primaryEncryptionKey")
	assert.Empty(t, enc.Value)
	require.NotNil(t, enc.SecretKeyRef)
	assert.Equal(t, "pg-secret", enc.SecretKeyRef.Name)
	assert.Equal(t, "encryptionKey", enc.SecretKeyRef.Key)
}

func TestRenderPostgresStateStoreYAML_DefaultsAndPlaintextOptIn(t *testing.T) {
	t.Parallel()

	dsn := "postgres://sofa:p%40ss@db.internal:5432/sofa?sslmode=require"
	raw, err := RenderPostgresStateStoreYAML(StateStoreOptions{
		Type:                           StateStoreTypePostgres,
		ConnectionString:               dsn,
		AllowPlaintextConnectionString: true,
	})
	require.NoError(t, err)

	comp := parseTestComponentManifest(t, raw)
	assert.Equal(t, StateStoreComponentName, comp.Metadata.Name)
	assert.Equal(t, StateStoreTypePostgres, comp.Spec.Type)
	assert.Equal(t, "v2", comp.Spec.Version)
	assert.Nil(t, comp.Auth)

	meta := testMetaByName(comp)
	assert.Equal(t, "true", requireTestMeta(t, meta, "actorStateStore").Value)
	assert.Equal(t, "dapr_actor_", requireTestMeta(t, meta, "tablePrefix").Value)
	assert.Equal(t, "dapr_actor_metadata", requireTestMeta(t, meta, "metadataTableName").Value)
	assert.Equal(t, "1h", requireTestMeta(t, meta, "cleanupInterval").Value)
	conn := requireTestMeta(t, meta, "connectionString")
	assert.Equal(t, dsn, conn.Value)
	assert.Nil(t, conn.SecretKeyRef)
	_, hasEncryption := meta["primaryEncryptionKey"]
	assert.False(t, hasEncryption)
}

func TestRenderPostgresStateStoreYAML_RejectsPlaintextByDefaultWithoutLeakingDSN(t *testing.T) {
	t.Parallel()

	const password = "s3cret-password-value"
	dsn := "postgres://sofa:" + password + "@db.internal:5432/sofa?sslmode=require"

	_, err := RenderPostgresStateStoreYAML(StateStoreOptions{ConnectionString: dsn})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), password)
	assert.NotContains(t, err.Error(), dsn)

	stateDir := t.TempDir()
	_, err = WriteComponentsWithOptions(stateDir, "", ComponentsOptions{
		StateStore: StateStoreOptions{
			Type:             StateStoreTypePostgres,
			ConnectionString: dsn,
		},
	})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), password)
	assert.NotContains(t, err.Error(), dsn)

	_, statErr := os.Stat(filepath.Join(stateDir, "components"))
	assert.True(t, os.IsNotExist(statErr), "failed validation must not create component files")
}

func TestRenderPostgresStateStoreYAML_RejectsInvalidConnectionAndSecretStoreOptions(t *testing.T) {
	t.Parallel()

	const password = "s3cret-invalid-options"
	dsn := "postgres://sofa:" + password + "@db.internal:5432/sofa"
	tests := []struct {
		name   string
		opts   StateStoreOptions
		secret string
	}{
		{name: "missing connection", opts: StateStoreOptions{}},
		{name: "missing connection with allow flag", opts: StateStoreOptions{AllowPlaintextConnectionString: true}},
		{name: "plaintext without opt in", opts: StateStoreOptions{ConnectionString: dsn}, secret: password},
		{
			name: "plaintext and secret ref",
			opts: StateStoreOptions{
				ConnectionString:               dsn,
				AllowPlaintextConnectionString: true,
				ConnectionStringSecretRef:      &SecretRef{Name: "pg-secret", Key: "connectionString"},
				SecretStore:                    "pg-secrets",
			},
			secret: password,
		},
		{
			name: "connection secret ref without secret store",
			opts: StateStoreOptions{ConnectionStringSecretRef: &SecretRef{Name: "pg-secret", Key: "connectionString"}},
		},
		{
			name: "primary encryption ref without secret store",
			opts: StateStoreOptions{
				ConnectionString:               dsn,
				AllowPlaintextConnectionString: true,
				PrimaryEncryptionKeySecretRef:  &SecretRef{Name: "pg-secret", Key: "encryptionKey"},
			},
			secret: password,
		},
		{
			name:   "secret store without secret ref",
			opts:   StateStoreOptions{ConnectionString: dsn, AllowPlaintextConnectionString: true, SecretStore: "pg-secrets"},
			secret: password,
		},
		{
			name: "connection secret ref missing name",
			opts: StateStoreOptions{ConnectionStringSecretRef: &SecretRef{Key: "connectionString"}, SecretStore: "pg-secrets"},
		},
		{
			name: "connection secret ref whitespace name",
			opts: StateStoreOptions{ConnectionStringSecretRef: &SecretRef{Name: "   ", Key: "connectionString"}, SecretStore: "pg-secrets"},
		},
		{
			name: "whitespace plaintext without connection",
			opts: StateStoreOptions{ConnectionString: "   ", AllowPlaintextConnectionString: true},
		},
		{
			name: "primary encryption ref missing name",
			opts: StateStoreOptions{
				ConnectionStringSecretRef:     &SecretRef{Name: "pg-secret", Key: "connectionString"},
				PrimaryEncryptionKeySecretRef: &SecretRef{Key: "encryptionKey"},
				SecretStore:                   "pg-secrets",
			},
		},
		{name: "sqlite type rejected", opts: StateStoreOptions{Type: StateStoreTypeSQLite}},
		{
			name: "unsupported type rejected",
			opts: StateStoreOptions{
				Type:                      "state.redis",
				ConnectionStringSecretRef: &SecretRef{Name: "pg-secret", Key: "connectionString"},
				SecretStore:               "pg-secrets",
			},
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := RenderPostgresStateStoreYAML(tt.opts)
			require.Error(t, err)
			if tt.secret != "" {
				assert.NotContains(t, err.Error(), tt.secret)
			}
		})
	}
}

func TestRenderPostgresStateStoreYAML_TableNameAndSchemaValidation(t *testing.T) {
	t.Parallel()

	maxSchema := "a" + strings.Repeat("b", 62)
	maxPrefix := "a" + strings.Repeat("b", 57)
	maxMeta := "a" + strings.Repeat("b", 62)
	withSecret := func(opts StateStoreOptions) StateStoreOptions {
		opts.ConnectionStringSecretRef = &SecretRef{Name: "pg-secret", Key: "connectionString"}
		opts.SecretStore = "pg-secrets"
		return opts
	}

	tests := []struct {
		name              string
		opts              StateStoreOptions
		wantErr           bool
		wantTablePrefix   string
		wantMetadataTable string
	}{
		{
			name:              "custom schema and tables",
			opts:              withSecret(StateStoreOptions{Schema: "app_ns", TablePrefix: "sofa_actor_", MetadataTableName: "sofa_metadata"}),
			wantTablePrefix:   "app_ns.sofa_actor_",
			wantMetadataTable: "app_ns.sofa_metadata",
		},
		{
			name:              "maximum identifier lengths",
			opts:              withSecret(StateStoreOptions{Schema: maxSchema, TablePrefix: maxPrefix, MetadataTableName: maxMeta}),
			wantTablePrefix:   maxSchema + "." + maxPrefix,
			wantMetadataTable: maxSchema + "." + maxMeta,
		},
		{
			name:              "defaults without schema",
			opts:              withSecret(StateStoreOptions{}),
			wantTablePrefix:   "dapr_actor_",
			wantMetadataTable: "dapr_actor_metadata",
		},
		{name: "schema uppercase", opts: withSecret(StateStoreOptions{Schema: "App_NS"}), wantErr: true},
		{name: "schema leading digit", opts: withSecret(StateStoreOptions{Schema: "1app"}), wantErr: true},
		{name: "schema hyphen", opts: withSecret(StateStoreOptions{Schema: "app-ns"}), wantErr: true},
		{name: "schema whitespace", opts: withSecret(StateStoreOptions{Schema: " app_ns"}), wantErr: true},
		{name: "schema too long", opts: withSecret(StateStoreOptions{Schema: "a" + strings.Repeat("b", 63)}), wantErr: true},
		{name: "table prefix uppercase", opts: withSecret(StateStoreOptions{TablePrefix: "Dapr_actor_"}), wantErr: true},
		{name: "table prefix leading digit", opts: withSecret(StateStoreOptions{TablePrefix: "1dapr_"}), wantErr: true},
		{name: "table prefix hyphen", opts: withSecret(StateStoreOptions{TablePrefix: "dapr-actor_"}), wantErr: true},
		{name: "table prefix whitespace", opts: withSecret(StateStoreOptions{TablePrefix: " dapr_actor_"}), wantErr: true},
		{name: "table prefix too long", opts: withSecret(StateStoreOptions{TablePrefix: "a" + strings.Repeat("b", 58)}), wantErr: true},
		{name: "table prefix nib", opts: withSecret(StateStoreOptions{TablePrefix: "nib_"}), wantErr: true},
		{name: "table prefix nib actor", opts: withSecret(StateStoreOptions{TablePrefix: "nib_actor_"}), wantErr: true},
		{name: "metadata table nib", opts: withSecret(StateStoreOptions{MetadataTableName: "nib_actor_metadata"}), wantErr: true},
		{name: "metadata table uppercase", opts: withSecret(StateStoreOptions{MetadataTableName: "Dapr_metadata"}), wantErr: true},
		{name: "metadata table leading digit", opts: withSecret(StateStoreOptions{MetadataTableName: "1metadata"}), wantErr: true},
		{name: "metadata table too long", opts: withSecret(StateStoreOptions{MetadataTableName: "a" + strings.Repeat("b", 63)}), wantErr: true},
		{
			name:    "effective state table and metadata collide",
			opts:    withSecret(StateStoreOptions{TablePrefix: "dapr_", MetadataTableName: "dapr_state"}),
			wantErr: true,
		},
		{
			name:    "effective state table and metadata collide with schema",
			opts:    withSecret(StateStoreOptions{Schema: "app_ns", TablePrefix: "dapr_", MetadataTableName: "dapr_state"}),
			wantErr: true,
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			raw, err := RenderPostgresStateStoreYAML(tt.opts)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			comp := parseTestComponentManifest(t, raw)
			meta := testMetaByName(comp)
			assert.Equal(t, tt.wantTablePrefix, requireTestMeta(t, meta, "tablePrefix").Value)
			assert.Equal(t, tt.wantMetadataTable, requireTestMeta(t, meta, "metadataTableName").Value)
		})
	}
}

func TestRenderPostgresStateStoreYAML_CleanupIntervalValidation(t *testing.T) {
	t.Parallel()

	withSecret := func(opts StateStoreOptions) StateStoreOptions {
		opts.ConnectionStringSecretRef = &SecretRef{Name: "pg-secret", Key: "connectionString"}
		opts.SecretStore = "pg-secrets"
		return opts
	}

	valid := []struct {
		input string
		want  string
	}{
		{input: "", want: "1h"},
		{input: "1h", want: "1h"},
		{input: "30m", want: "30m"},
		{input: "-1s", want: "-1s"},
		{input: "-1h", want: "-1h"},
		{input: "0s", want: "0s"},
		{input: "3600", want: "3600"},
		{input: "0", want: "0"},
		{input: "1h30m", want: "1h30m"},
		{input: "0.5s", want: "0.5s"},
		{input: "999999", want: "999999"},
		{input: "9223372036", want: "9223372036"},
	}
	for _, tc := range valid {
		tc := tc
		t.Run("valid_"+tc.input, func(t *testing.T) {
			t.Parallel()
			raw, err := RenderPostgresStateStoreYAML(withSecret(StateStoreOptions{CleanupInterval: tc.input}))
			require.NoError(t, err)
			comp := parseTestComponentManifest(t, raw)
			assert.Equal(t, tc.want, requireTestMeta(t, testMetaByName(comp), "cleanupInterval").Value)
		})
	}

	invalid := []string{
		"-1", "-5", "abc", "1.5", "+5", "1d", " ", " 1h", "1h ", "0x10", "1e3",
		"9223372037", "9223372036854775808",
	}
	for _, input := range invalid {
		input := input
		t.Run("invalid_"+strings.TrimSpace(input), func(t *testing.T) {
			t.Parallel()
			_, err := RenderPostgresStateStoreYAML(withSecret(StateStoreOptions{CleanupInterval: input}))
			require.Error(t, err)
		})
	}

	for _, input := range []string{"9223372037", "9223372036854775808"} {
		input := input
		t.Run("overflow_before_manifest_"+input, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			_, err := WriteComponentsWithOptions(stateDir, "", ComponentsOptions{
				StateStore: withSecret(StateStoreOptions{Type: StateStoreTypePostgres, CleanupInterval: input}),
			})
			require.Error(t, err)
			_, statErr := os.Stat(filepath.Join(stateDir, "components"))
			assert.True(t, os.IsNotExist(statErr), "overflow cleanup interval must fail before emitting a manifest")
		})
	}
}

func TestRenderPostgresStateStoreYAML_PreservesOpaqueCredentialInputs(t *testing.T) {
	t.Parallel()

	raw, err := RenderPostgresStateStoreYAML(StateStoreOptions{
		ConnectionStringSecretRef:     &SecretRef{Name: "pg-secret", Key: "DSN "},
		PrimaryEncryptionKeySecretRef: &SecretRef{Name: "active key ", Key: "encryptionKey"},
		SecretStore:                   "vault-secrets",
	})
	require.NoError(t, err)

	comp := parseTestComponentManifest(t, raw)
	require.NotNil(t, comp.Auth)
	assert.Equal(t, "vault-secrets", comp.Auth.SecretStore)
	meta := testMetaByName(comp)
	conn := requireTestMeta(t, meta, "connectionString")
	require.NotNil(t, conn.SecretKeyRef)
	assert.Equal(t, "pg-secret", conn.SecretKeyRef.Name)
	assert.Equal(t, "DSN ", conn.SecretKeyRef.Key)
	const (
		dsnKeyWithSpace    = "DSN "
		dsnKeyWithoutSpace = "DSN"
	)
	secretEntries := make(map[string]string, 2)
	secretEntries[dsnKeyWithSpace] = "postgres://intended.internal:5432/sofa"
	secretEntries[dsnKeyWithoutSpace] = "postgres://wrong.internal:5432/sofa"
	assert.Equal(t, "postgres://intended.internal:5432/sofa", secretEntries[conn.SecretKeyRef.Key])

	enc := requireTestMeta(t, meta, "primaryEncryptionKey")
	require.NotNil(t, enc.SecretKeyRef)
	assert.Equal(t, "active key ", enc.SecretKeyRef.Name)
	assert.Equal(t, "encryptionKey", enc.SecretKeyRef.Key)

	const dsnWithTrailingSpace = "postgres://sofa@db.internal:5432/sofa?password=sample "
	raw, err = RenderPostgresStateStoreYAML(StateStoreOptions{
		ConnectionString:               dsnWithTrailingSpace,
		AllowPlaintextConnectionString: true,
	})
	require.NoError(t, err)
	comp = parseTestComponentManifest(t, raw)
	conn = requireTestMeta(t, testMetaByName(comp), "connectionString")
	assert.Equal(t, dsnWithTrailingSpace, conn.Value)
	assert.True(t, strings.HasSuffix(conn.Value, "?password=sample "))

	_, err = RenderPostgresStateStoreYAML(StateStoreOptions{ConnectionString: dsnWithTrailingSpace})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "sample")
	assert.NotContains(t, err.Error(), dsnWithTrailingSpace)
}

func TestRenderPostgresStateStoreYAML_QuotesReservedIdentifiers(t *testing.T) {
	t.Parallel()

	withSecret := func(opts StateStoreOptions) StateStoreOptions {
		opts.ConnectionStringSecretRef = &SecretRef{Name: "pg-secret", Key: "connectionString"}
		opts.SecretStore = "pg-secrets"
		return opts
	}

	tests := []struct {
		name              string
		opts              StateStoreOptions
		wantTablePrefix   string
		wantMetadataTable string
	}{
		{
			name:              "reserved schema",
			opts:              withSecret(StateStoreOptions{Schema: "user"}),
			wantTablePrefix:   `"user".dapr_actor_`,
			wantMetadataTable: `"user".dapr_actor_metadata`,
		},
		{
			name:              "reserved metadata table",
			opts:              withSecret(StateStoreOptions{MetadataTableName: "order"}),
			wantTablePrefix:   "dapr_actor_",
			wantMetadataTable: `"order"`,
		},
		{
			name:              "reserved schema and metadata table",
			opts:              withSecret(StateStoreOptions{Schema: "user", MetadataTableName: "order"}),
			wantTablePrefix:   `"user".dapr_actor_`,
			wantMetadataTable: `"user"."order"`,
		},
		{
			name:              "type function keyword metadata table",
			opts:              withSecret(StateStoreOptions{MetadataTableName: "join"}),
			wantTablePrefix:   "dapr_actor_",
			wantMetadataTable: `"join"`,
		},
		{
			name:              "ordinary schema unchanged",
			opts:              withSecret(StateStoreOptions{Schema: "app_ns"}),
			wantTablePrefix:   "app_ns.dapr_actor_",
			wantMetadataTable: "app_ns.dapr_actor_metadata",
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			raw, err := RenderPostgresStateStoreYAML(tt.opts)
			require.NoError(t, err)
			meta := testMetaByName(parseTestComponentManifest(t, raw))
			assert.Equal(t, tt.wantTablePrefix, requireTestMeta(t, meta, "tablePrefix").Value)
			assert.Equal(t, tt.wantMetadataTable, requireTestMeta(t, meta, "metadataTableName").Value)
		})
	}

	_, err := RenderPostgresStateStoreYAML(withSecret(StateStoreOptions{Schema: "user", TablePrefix: "nib_"}))
	require.Error(t, err)
	_, err = RenderPostgresStateStoreYAML(withSecret(StateStoreOptions{MetadataTableName: "nib_order"}))
	require.Error(t, err)
}

func TestRenderPostgresStateStoreYAML_SecretRefOmitsEmptyKey(t *testing.T) {
	t.Parallel()

	raw, err := RenderPostgresStateStoreYAML(StateStoreOptions{
		ConnectionStringSecretRef: &SecretRef{Name: "pg-secret"},
		SecretStore:               "pg-secrets",
	})
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "key:")

	comp := parseTestComponentManifest(t, raw)
	conn := requireTestMeta(t, testMetaByName(comp), "connectionString")
	require.NotNil(t, conn.SecretKeyRef)
	assert.Equal(t, "pg-secret", conn.SecretKeyRef.Name)
	assert.Empty(t, conn.SecretKeyRef.Key)
}

func TestWriteComponentsWithOptions_PostgresSkipsLocalSecretsWithoutKeyFile(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	componentsDir, err := WriteComponentsWithOptions(stateDir, "", ComponentsOptions{
		StateStore: StateStoreOptions{
			Type:                          StateStoreTypePostgres,
			ConnectionStringSecretRef:     &SecretRef{Name: "pg-secret", Key: "connectionString"},
			PrimaryEncryptionKeySecretRef: &SecretRef{Name: "pg-secret", Key: "encryptionKey"},
			SecretStore:                   "pg-secrets",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(stateDir, "components"), componentsDir)

	_, statErr := os.Stat(filepath.Join(componentsDir, "local-secrets.yaml"))
	assert.True(t, os.IsNotExist(statErr), "postgres mode must skip local-secrets.yaml when keyFilePath is empty")

	stateRaw, err := os.ReadFile(filepath.Join(componentsDir, "statestore.yaml"))
	require.NoError(t, err)
	stateComp := parseTestComponentManifest(t, stateRaw)
	assert.Equal(t, StateStoreTypePostgres, stateComp.Spec.Type)
	assert.Equal(t, "v2", stateComp.Spec.Version)
	require.NotNil(t, stateComp.Auth)
	assert.Equal(t, "pg-secrets", stateComp.Auth.SecretStore)
	meta := testMetaByName(stateComp)
	conn := requireTestMeta(t, meta, "connectionString")
	require.NotNil(t, conn.SecretKeyRef)
	assert.Equal(t, "pg-secret", conn.SecretKeyRef.Name)
	assert.Equal(t, "connectionString", conn.SecretKeyRef.Key)
	enc := requireTestMeta(t, meta, "primaryEncryptionKey")
	require.NotNil(t, enc.SecretKeyRef)
	assert.Equal(t, "pg-secret", enc.SecretKeyRef.Name)
	assert.Equal(t, "encryptionKey", enc.SecretKeyRef.Key)

	pubSubRaw, err := os.ReadFile(filepath.Join(componentsDir, "pubsub.yaml"))
	require.NoError(t, err)
	pubSubComp := parseTestComponentManifest(t, pubSubRaw)
	assert.Equal(t, PubSubTypeInMemory, pubSubComp.Spec.Type)
}

func TestWriteComponentsWithOptions_PostgresPlaintextOptInSkipsLocalSecrets(t *testing.T) {
	t.Parallel()

	dsn := "postgres://sofa:p%40ss@db.internal:5432/sofa?sslmode=require"
	stateDir := t.TempDir()
	componentsDir, err := WriteComponentsWithOptions(stateDir, "", ComponentsOptions{
		StateStore: StateStoreOptions{
			Type:                           StateStoreTypePostgres,
			ConnectionString:               dsn,
			AllowPlaintextConnectionString: true,
		},
	})
	require.NoError(t, err)

	_, statErr := os.Stat(filepath.Join(componentsDir, "local-secrets.yaml"))
	assert.True(t, os.IsNotExist(statErr))

	stateRaw, err := os.ReadFile(filepath.Join(componentsDir, "statestore.yaml"))
	require.NoError(t, err)
	stateComp := parseTestComponentManifest(t, stateRaw)
	assert.Equal(t, StateStoreTypePostgres, stateComp.Spec.Type)
	assert.Nil(t, stateComp.Auth)
	conn := requireTestMeta(t, testMetaByName(stateComp), "connectionString")
	assert.Equal(t, dsn, conn.Value)
	assert.Nil(t, conn.SecretKeyRef)
}

func TestWriteComponentsWithOptions_PostgresSecretStoreNameRequiresKeyFile(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	opts := ComponentsOptions{
		StateStore: StateStoreOptions{
			Type:                      StateStoreTypePostgres,
			ConnectionStringSecretRef: &SecretRef{Name: "pg-secret", Key: "connectionString"},
			SecretStore:               SecretStoreComponentName,
		},
	}

	_, err := WriteComponentsWithOptions(stateDir, "", opts)
	require.Error(t, err)
	_, statErr := os.Stat(filepath.Join(stateDir, "components"))
	assert.True(t, os.IsNotExist(statErr), "invalid keyFilePath combination must not create component files")

	keyPath, err := EnsureMasterKey(stateDir)
	require.NoError(t, err)
	componentsDir, err := WriteComponentsWithOptions(stateDir, keyPath, opts)
	require.NoError(t, err)

	secretsRaw, err := os.ReadFile(filepath.Join(componentsDir, "local-secrets.yaml"))
	require.NoError(t, err)
	secretsComp := parseTestComponentManifest(t, secretsRaw)
	assert.Equal(t, "secretstores.local.file", secretsComp.Spec.Type)
	require.Len(t, secretsComp.Spec.Metadata, 1)
	assert.Equal(t, "secretsFile", secretsComp.Spec.Metadata[0].Name)
	assert.Equal(t, keyPath, secretsComp.Spec.Metadata[0].Value)

	stateRaw, err := os.ReadFile(filepath.Join(componentsDir, "statestore.yaml"))
	require.NoError(t, err)
	stateComp := parseTestComponentManifest(t, stateRaw)
	require.NotNil(t, stateComp.Auth)
	assert.Equal(t, SecretStoreComponentName, stateComp.Auth.SecretStore)
}

func TestWriteComponentsWithOptions_PostgresRemovesStaleLocalSecretsWithoutKeyFile(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	keyPath, err := EnsureMasterKey(stateDir)
	require.NoError(t, err)

	componentsDir, err := WriteComponentsWithOptions(stateDir, keyPath, ComponentsOptions{
		StateStore: StateStoreOptions{
			Type:                      StateStoreTypePostgres,
			ConnectionStringSecretRef: &SecretRef{Name: "pg-secret", Key: "connectionString"},
			SecretStore:               SecretStoreComponentName,
		},
	})
	require.NoError(t, err)
	firstStateRaw, err := os.ReadFile(filepath.Join(componentsDir, "statestore.yaml"))
	require.NoError(t, err)
	firstStateComp := parseTestComponentManifest(t, firstStateRaw)
	require.NotNil(t, firstStateComp.Auth)
	assert.Equal(t, SecretStoreComponentName, firstStateComp.Auth.SecretStore)
	_, statErr := os.Stat(filepath.Join(componentsDir, "local-secrets.yaml"))
	require.NoError(t, statErr, "setup must generate the owned local secrets manifest")

	unrelatedPath := filepath.Join(componentsDir, "unrelated.yaml")
	unrelatedContent := []byte("apiVersion: dapr.io/v1alpha1\nkind: Component\n")
	require.NoError(t, os.WriteFile(unrelatedPath, unrelatedContent, 0o600))

	require.NoError(t, os.Remove(keyPath))
	componentsDir, err = WriteComponentsWithOptions(stateDir, "", ComponentsOptions{
		StateStore: StateStoreOptions{
			Type:                      StateStoreTypePostgres,
			ConnectionStringSecretRef: &SecretRef{Name: "pg-secret", Key: "connectionString"},
			SecretStore:               "vault-secrets",
		},
	})
	require.NoError(t, err)

	_, statErr = os.Stat(filepath.Join(componentsDir, "local-secrets.yaml"))
	assert.True(t, os.IsNotExist(statErr), "regeneration without a key file must remove obsolete local-secrets.yaml")

	stateRaw, err := os.ReadFile(filepath.Join(componentsDir, "statestore.yaml"))
	require.NoError(t, err)
	stateComp := parseTestComponentManifest(t, stateRaw)
	require.NotNil(t, stateComp.Auth)
	assert.Equal(t, "vault-secrets", stateComp.Auth.SecretStore)

	gotUnrelated, err := os.ReadFile(unrelatedPath)
	require.NoError(t, err)
	assert.Equal(t, unrelatedContent, gotUnrelated, "unrelated manifests must be preserved")
}

func TestWriteComponentsWithOptions_PostgresPreservesCallerLocalSecretsManifest(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	componentsDir := filepath.Join(stateDir, "components")
	require.NoError(t, os.MkdirAll(componentsDir, 0o700))

	jsonPath := filepath.Join(stateDir, "app-secrets.json")
	jsonContent := []byte(`{"dsn":"postgres://app@db.internal/actors"}`)
	require.NoError(t, os.WriteFile(jsonPath, jsonContent, 0o600))

	manifestPath := filepath.Join(componentsDir, "local-secrets.yaml")
	original := []byte(fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: app-secrets
spec:
  type: secretstores.local.file
  version: v1
  metadata:
  - name: secretsFile
    value: %q
`, filepath.ToSlash(jsonPath)))
	require.NoError(t, os.WriteFile(manifestPath, original, 0o600))

	out, err := WriteComponentsWithOptions(stateDir, "", ComponentsOptions{
		StateStore: StateStoreOptions{
			Type:                      StateStoreTypePostgres,
			ConnectionStringSecretRef: &SecretRef{Name: "dsn", Key: "dsn"},
			SecretStore:               "app-secrets",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, componentsDir, out)

	gotManifest, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	assert.Equal(t, original, gotManifest, "caller-managed local-secrets.yaml must be preserved byte for byte")

	gotJSON, err := os.ReadFile(jsonPath)
	require.NoError(t, err)
	assert.Equal(t, jsonContent, gotJSON, "caller-managed secret store JSON must be preserved")

	stateRaw, err := os.ReadFile(filepath.Join(out, "statestore.yaml"))
	require.NoError(t, err)
	stateComp := parseTestComponentManifest(t, stateRaw)
	require.NotNil(t, stateComp.Auth)
	assert.Equal(t, "app-secrets", stateComp.Auth.SecretStore)
	conn := requireTestMeta(t, testMetaByName(stateComp), "connectionString")
	require.NotNil(t, conn.SecretKeyRef)
	assert.Equal(t, "dsn", conn.SecretKeyRef.Name)
	assert.Equal(t, "dsn", conn.SecretKeyRef.Key)
}

func TestWriteComponentsWithOptions_PostgresPreservesNonOwnedLocalSecretsShapes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		manifest string
	}{
		{
			name: "custom store name",
			manifest: `apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: sofa-other
spec:
  type: secretstores.local.file
  version: v1
  metadata:
  - name: secretsFile
    value: /tmp/other.json
`,
		},
		{
			name: "custom store type",
			manifest: `apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: sofa-secrets
spec:
  type: secretstores.kubernetes
  version: v1
`,
		},
		{
			name: "extra top-level field",
			manifest: `apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: sofa-secrets
scopes:
- sofa
spec:
  type: secretstores.local.file
  version: v1
  metadata:
  - name: secretsFile
    value: /tmp/custom.json
`,
		},
		{
			name:     "malformed manifest",
			manifest: "apiVersion: [unterminated",
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			componentsDir := filepath.Join(stateDir, "components")
			require.NoError(t, os.MkdirAll(componentsDir, 0o700))
			manifestPath := filepath.Join(componentsDir, "local-secrets.yaml")
			original := []byte(tt.manifest)
			require.NoError(t, os.WriteFile(manifestPath, original, 0o600))

			_, err := WriteComponentsWithOptions(stateDir, "", ComponentsOptions{
				StateStore: StateStoreOptions{
					Type:                      StateStoreTypePostgres,
					ConnectionStringSecretRef: &SecretRef{Name: "dsn", Key: "dsn"},
					SecretStore:               "vault-secrets",
				},
			})
			require.NoError(t, err)

			got, err := os.ReadFile(manifestPath)
			require.NoError(t, err)
			assert.Equal(t, original, got, "non-owned local-secrets.yaml must be preserved byte for byte")
		})
	}
}

func TestWriteComponentsWithOptions_PostgresReportsStaleLocalSecretsRemovalError(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	componentsDir := filepath.Join(stateDir, "components")
	staleDir := filepath.Join(componentsDir, "local-secrets.yaml")
	require.NoError(t, os.MkdirAll(staleDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(staleDir, "keep"), []byte("keep"), 0o600))

	_, err := WriteComponentsWithOptions(stateDir, "", ComponentsOptions{
		StateStore: StateStoreOptions{
			Type:                      StateStoreTypePostgres,
			ConnectionStringSecretRef: &SecretRef{Name: "pg-secret", Key: "connectionString"},
			SecretStore:               "vault-secrets",
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "local-secrets.yaml")
}
