package daprhost

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// SecretStoreComponentName is the Dapr secret store component name for the local master key file.
	SecretStoreComponentName = "sofa-secrets"
	// StateStoreComponentName is the Dapr actor/state store component name.
	StateStoreComponentName = "sofa-statestore"
	// PubSubComponentName is the Dapr in-memory pubsub component name.
	PubSubComponentName = "sofa-pubsub"

	// PubSubTypeInMemory is the local single-process Dapr Pub/Sub component.
	PubSubTypeInMemory = "pubsub.in-memory"
	// PubSubTypeRedis is the cluster-mode Dapr Pub/Sub component backed by Redis Streams.
	PubSubTypeRedis = "pubsub.redis"

	// StateStoreTypeSQLite is the embedded SQLite Dapr state store component type.
	StateStoreTypeSQLite = "state.sqlite"
	// StateStoreTypePostgres is the external PostgreSQL Dapr state store v2 component type.
	StateStoreTypePostgres = "state.postgresql"

	masterKeyJSONField = "masterEncryptionKey"

	defaultStateStoreTablePrefix       = "dapr_actor_"
	defaultStateStoreMetadataTableName = "dapr_actor_metadata"
	defaultStateStoreCleanupInterval   = "1h"
	maxStateStoreCleanupSeconds        = uint64((1<<63 - 1) / int64(time.Second))

	// SQLite tuning for embedded daprd components. Dapr v1.19's nameresolution.sqlite cleanup
	// predicate is inverted (it deletes fresh hosts and keeps expired rows); disabling the sweep
	// with cleanupInterval=0s prevents the 60-minute self-eviction while ResolveID still filters
	// stale rows by updateInterval. Generous timeout/busyTimeout absorb transient SQLite contention.
	sqliteTimeout                 = "10s"
	sqliteBusyTimeout             = "5s"
	nameResolutionUpdateInterval  = "30s"
	nameResolutionCleanupInterval = "0s"
)

var (
	postgresIdentifierPattern  = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
	postgresTablePrefixPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,57}$`)
	nonNegativeIntegerPattern  = regexp.MustCompile(`^[0-9]+$`)

	// PostgreSQL identifiers accepted by StateStoreOptions may be RESERVED_KEYWORD
	// or TYPE_FUNC_NAME_KEYWORD tokens, which PostgreSQL rejects as ColId unless quoted.
	postgresQuotedIdentifiers = map[string]struct{}{
		"all":               {},
		"analyse":           {},
		"analyze":           {},
		"and":               {},
		"any":               {},
		"array":             {},
		"as":                {},
		"asc":               {},
		"asymmetric":        {},
		"authorization":     {},
		"binary":            {},
		"both":              {},
		"case":              {},
		"cast":              {},
		"check":             {},
		"collate":           {},
		"collation":         {},
		"column":            {},
		"concurrently":      {},
		"constraint":        {},
		"create":            {},
		"cross":             {},
		"current_catalog":   {},
		"current_date":      {},
		"current_role":      {},
		"current_schema":    {},
		"current_time":      {},
		"current_timestamp": {},
		"current_user":      {},
		"default":           {},
		"deferrable":        {},
		"desc":              {},
		"distinct":          {},
		"do":                {},
		"else":              {},
		"end":               {},
		"except":            {},
		"false":             {},
		"fetch":             {},
		"for":               {},
		"foreign":           {},
		"freeze":            {},
		"from":              {},
		"full":              {},
		"grant":             {},
		"group":             {},
		"having":            {},
		"ilike":             {},
		"in":                {},
		"initially":         {},
		"inner":             {},
		"intersect":         {},
		"into":              {},
		"is":                {},
		"isnull":            {},
		"join":              {},
		"lateral":           {},
		"leading":           {},
		"left":              {},
		"like":              {},
		"limit":             {},
		"localtime":         {},
		"localtimestamp":    {},
		"natural":           {},
		"not":               {},
		"notnull":           {},
		"null":              {},
		"offset":            {},
		"on":                {},
		"only":              {},
		"or":                {},
		"order":             {},
		"outer":             {},
		"overlaps":          {},
		"placing":           {},
		"primary":           {},
		"references":        {},
		"returning":         {},
		"right":             {},
		"select":            {},
		"session_user":      {},
		"similar":           {},
		"some":              {},
		"symmetric":         {},
		"system_user":       {},
		"table":             {},
		"tablesample":       {},
		"then":              {},
		"to":                {},
		"trailing":          {},
		"true":              {},
		"union":             {},
		"unique":            {},
		"user":              {},
		"using":             {},
		"variadic":          {},
		"verbose":           {},
		"when":              {},
		"where":             {},
		"window":            {},
		"with":              {},
	}
)

// SecretRef references a Dapr secret store key for a component metadata option.
type SecretRef struct {
	Name string `yaml:"name"`
	Key  string `yaml:"key,omitempty"`
}

// StateStoreOptions configures the Dapr state store component rendered into
// components/statestore.yaml. The zero value keeps the embedded state.sqlite v1 store.
type StateStoreOptions struct {
	Type                           string
	Schema                         string
	TablePrefix                    string
	MetadataTableName              string
	CleanupInterval                string
	SecretStore                    string
	ConnectionString               string
	AllowPlaintextConnectionString bool
	ConnectionStringSecretRef      *SecretRef
	PrimaryEncryptionKeySecretRef  *SecretRef
}

func (o StateStoreOptions) normalized() (StateStoreOptions, error) {
	o.Type = strings.TrimSpace(o.Type)
	if o.Type == "" {
		o.Type = StateStoreTypeSQLite
	}
	switch o.Type {
	case StateStoreTypeSQLite:
		if err := validateSQLiteStateStoreOptions(o); err != nil {
			return o, err
		}
		return o, nil
	case StateStoreTypePostgres:
		return o.normalizedPostgres()
	default:
		return o, fmt.Errorf("daprhost: unsupported state store type %q", o.Type)
	}
}

func validateSQLiteStateStoreOptions(o StateStoreOptions) error {
	if o.hasPostgresOnlyFields() {
		return errors.New("daprhost: state.sqlite does not support PostgreSQL-specific state store options")
	}
	return nil
}

func (o StateStoreOptions) hasPostgresOnlyFields() bool {
	return o.Schema != "" ||
		o.TablePrefix != "" ||
		o.MetadataTableName != "" ||
		o.CleanupInterval != "" ||
		o.SecretStore != "" ||
		o.ConnectionString != "" ||
		o.AllowPlaintextConnectionString ||
		o.ConnectionStringSecretRef != nil ||
		o.PrimaryEncryptionKeySecretRef != nil
}

func (o StateStoreOptions) normalizedPostgres() (StateStoreOptions, error) {
	o.SecretStore = strings.TrimSpace(o.SecretStore)

	connRef, err := normalizeSecretRef("ConnectionStringSecretRef", o.ConnectionStringSecretRef)
	if err != nil {
		return o, err
	}
	encKeyRef, err := normalizeSecretRef("PrimaryEncryptionKeySecretRef", o.PrimaryEncryptionKeySecretRef)
	if err != nil {
		return o, err
	}
	o.ConnectionStringSecretRef = connRef
	o.PrimaryEncryptionKeySecretRef = encKeyRef

	if err := o.validateConnectionSettings(); err != nil {
		return o, err
	}
	if err := o.applyDefaultsAndValidateIdentifiers(); err != nil {
		return o, err
	}
	return o, nil
}

func normalizeSecretRef(field string, ref *SecretRef) (*SecretRef, error) {
	if ref == nil {
		return nil, nil
	}
	if strings.TrimSpace(ref.Name) == "" {
		return nil, fmt.Errorf("daprhost: %s.Name is required", field)
	}
	return &SecretRef{Name: ref.Name, Key: ref.Key}, nil
}

func (o StateStoreOptions) validateConnectionSettings() error {
	hasPlaintextDSN := strings.TrimSpace(o.ConnectionString) != ""
	hasConnectionRef := o.ConnectionStringSecretRef != nil
	if hasPlaintextDSN && hasConnectionRef {
		return errors.New("daprhost: ConnectionString and ConnectionStringSecretRef are mutually exclusive")
	}
	if !hasPlaintextDSN && !hasConnectionRef {
		return errors.New("daprhost: state.postgresql requires ConnectionString or ConnectionStringSecretRef")
	}
	if hasPlaintextDSN && !o.AllowPlaintextConnectionString {
		return errors.New("daprhost: plaintext ConnectionString requires AllowPlaintextConnectionString=true")
	}
	hasSecretRef := hasConnectionRef || o.PrimaryEncryptionKeySecretRef != nil
	if hasSecretRef && o.SecretStore == "" {
		return errors.New("daprhost: SecretStore is required when any secretKeyRef is configured")
	}
	if !hasSecretRef && o.SecretStore != "" {
		return errors.New("daprhost: SecretStore must be empty when no secretKeyRef is configured")
	}
	return nil
}

func (o *StateStoreOptions) applyDefaultsAndValidateIdentifiers() error {
	if o.TablePrefix == "" {
		o.TablePrefix = defaultStateStoreTablePrefix
	}
	if o.MetadataTableName == "" {
		o.MetadataTableName = defaultStateStoreMetadataTableName
	}
	if o.CleanupInterval == "" {
		o.CleanupInterval = defaultStateStoreCleanupInterval
	}
	if o.Schema != "" && !postgresIdentifierPattern.MatchString(o.Schema) {
		return errors.New("daprhost: Schema must match ^[a-z_][a-z0-9_]{0,62}$")
	}
	if !validTablePrefix(o.TablePrefix) {
		return errors.New("daprhost: TablePrefix must be empty or match ^[a-z_][a-z0-9_]{0,57}$")
	}
	if !postgresIdentifierPattern.MatchString(o.MetadataTableName) {
		return errors.New("daprhost: MetadataTableName must match ^[a-z_][a-z0-9_]{0,62}$")
	}
	if !validCleanupInterval(o.CleanupInterval) {
		return errors.New("daprhost: CleanupInterval must be a valid duration or non-negative integer seconds")
	}
	effectiveStateTable := o.TablePrefix + "state"
	if strings.HasPrefix(effectiveStateTable, "nib_") || strings.HasPrefix(o.MetadataTableName, "nib_") {
		return errors.New("daprhost: state.postgresql tables must not use the nib_ prefix")
	}
	if effectiveStateTable == o.MetadataTableName {
		return errors.New("daprhost: state.postgresql state and metadata table names must differ")
	}
	return nil
}

func validTablePrefix(prefix string) bool {
	if prefix == "" {
		return true
	}
	return postgresTablePrefixPattern.MatchString(prefix)
}

func validCleanupInterval(raw string) bool {
	if raw == "" {
		return false
	}
	if _, err := time.ParseDuration(raw); err == nil {
		return true
	}
	if !nonNegativeIntegerPattern.MatchString(raw) {
		return false
	}
	seconds, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return false
	}
	return seconds <= maxStateStoreCleanupSeconds
}

// PubSubOptions configures the Dapr Pub/Sub component rendered into components/pubsub.yaml.
// The zero value keeps the local pubsub.in-memory default.
type PubSubOptions struct {
	Type          string
	RedisHost     string
	RedisPassword string
	EnableTLS     bool
}

func (o PubSubOptions) normalized() (PubSubOptions, error) {
	o.Type = strings.TrimSpace(o.Type)
	o.RedisHost = strings.TrimSpace(o.RedisHost)
	o.RedisPassword = strings.TrimSpace(o.RedisPassword)
	if o.Type == "" {
		if o.RedisHost != "" {
			o.Type = PubSubTypeRedis
		} else {
			o.Type = PubSubTypeInMemory
		}
	}
	switch o.Type {
	case PubSubTypeInMemory:
		if o.RedisHost != "" || o.RedisPassword != "" || o.EnableTLS {
			return o, errors.New("daprhost: Redis options require PubSubTypeRedis")
		}
	case PubSubTypeRedis:
		if o.RedisHost == "" {
			return o, errors.New("daprhost: RedisHost is required for pubsub.redis")
		}
	default:
		return o, fmt.Errorf("daprhost: unsupported pubsub type %q", o.Type)
	}
	return o, nil
}

// ComponentsOptions configures the Dapr component manifests rendered under <stateDir>/components.
type ComponentsOptions struct {
	PubSub     PubSubOptions
	StateStore StateStoreOptions
}

type componentManifest struct {
	APIVersion string             `yaml:"apiVersion"`
	Kind       string             `yaml:"kind"`
	Metadata   componentMeta      `yaml:"metadata"`
	Spec       componentSpec      `yaml:"spec"`
	Auth       *componentAuthSpec `yaml:"auth,omitempty"`
}

type componentMeta struct {
	Name string `yaml:"name"`
}

type componentSpec struct {
	Type     string              `yaml:"type"`
	Version  string              `yaml:"version"`
	Metadata []componentMetaItem `yaml:"metadata,omitempty"`
}

type componentMetaItem struct {
	Name         string     `yaml:"name"`
	Value        string     `yaml:"value,omitempty"`
	SecretKeyRef *SecretRef `yaml:"secretKeyRef,omitempty"`
}

type componentAuthSpec struct {
	SecretStore string `yaml:"secretStore"`
}

// EnsureMasterKey ensures <stateDir>/keys/master-key.json exists with a valid
// 32-byte (64 lowercase hex character) AES-256 encryption key and restricted
// current-user file permissions. Existing valid keys are preserved untouched so
// encrypted SQLite state remains decryptable across restarts.
func EnsureMasterKey(stateDir string) (string, error) {
	absStateDir, err := filepath.Abs(stateDir)
	if err != nil {
		return "", fmt.Errorf("resolve state dir: %w", err)
	}

	keysDir := filepath.Join(absStateDir, "keys")
	if err := os.MkdirAll(keysDir, 0o700); err != nil {
		return "", fmt.Errorf("create keys directory: %w", err)
	}

	keyPath := filepath.Join(keysDir, "master-key.json")
	info, statErr := os.Stat(keyPath)
	if statErr == nil {
		if info.IsDir() {
			return "", fmt.Errorf("master key path %s is a directory", keyPath)
		}
		//nolint:gosec // G304: keyPath is the fixed master-key filename under the resolved state dir
		raw, err := os.ReadFile(keyPath)
		if err != nil {
			return "", fmt.Errorf("read existing master key: %w", err)
		}
		var doc map[string]string
		if err := json.Unmarshal(raw, &doc); err != nil {
			return "", fmt.Errorf("parse existing master key %s: %w", keyPath, err)
		}
		if !isLowerHex64(doc[masterKeyJSONField]) {
			return "", fmt.Errorf("invalid %s in existing master key %s", masterKeyJSONField, keyPath)
		}
		if err := restrictKeyFile(keyPath, nil); err != nil {
			return "", fmt.Errorf("restrict existing master key permissions: %w", err)
		}
		return keyPath, nil
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return "", fmt.Errorf("stat master key %s: %w", keyPath, statErr)
	}

	keyHex, err := randomHex32()
	if err != nil {
		return "", fmt.Errorf("generate master key: %w", err)
	}
	payload, err := json.MarshalIndent(map[string]string{
		masterKeyJSONField: keyHex,
	}, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal master key json: %w", err)
	}
	payload = append(payload, '\n')

	if err := writeRestrictedFileAtomic(keysDir, keyPath, payload, true); err != nil {
		return "", err
	}
	return keyPath, nil
}

// WriteComponents renders local-secrets.yaml, statestore.yaml, and pubsub.yaml
// into <stateDir>/components and returns that directory path.
func WriteComponents(stateDir, keyFilePath string) (string, error) {
	return WriteComponentsWithOptions(stateDir, keyFilePath, ComponentsOptions{})
}

// WriteComponentsWithOptions renders the configured secret, state-store and
// Pub/Sub component manifests into <stateDir>/components.
func WriteComponentsWithOptions(stateDir, keyFilePath string, opts ComponentsOptions) (string, error) {
	pubSub, err := opts.PubSub.normalized()
	if err != nil {
		return "", err
	}
	stateStore, err := opts.StateStore.normalized()
	if err != nil {
		return "", err
	}
	absStateDir, err := filepath.Abs(stateDir)
	if err != nil {
		return "", fmt.Errorf("resolve state dir: %w", err)
	}

	var manifests []componentFile
	if stateStore.Type == StateStoreTypePostgres {
		manifests, err = postgresComponentManifests(stateStore, pubSub, keyFilePath)
		if err != nil {
			return "", err
		}
	} else {
		absKeyFile, err := filepath.Abs(keyFilePath)
		if err != nil {
			return "", fmt.Errorf("resolve master key path: %w", err)
		}
		dbURI := "file:" + filepath.ToSlash(filepath.Join(absStateDir, "actor-state.db"))
		manifests = componentManifests(absKeyFile, dbURI, pubSub)
	}

	componentsDir := filepath.Join(absStateDir, "components")
	if err := os.MkdirAll(componentsDir, 0o700); err != nil {
		return "", fmt.Errorf("create components directory: %w", err)
	}
	if err := writeComponentManifests(componentsDir, manifests); err != nil {
		return "", err
	}
	if stateStore.Type == StateStoreTypePostgres && strings.TrimSpace(keyFilePath) == "" {
		if err := removeStaleLocalSecretsManifest(componentsDir); err != nil {
			return "", err
		}
	}
	return componentsDir, nil
}

func removeStaleLocalSecretsManifest(componentsDir string) error {
	targetPath := filepath.Join(componentsDir, "local-secrets.yaml")
	info, err := os.Lstat(targetPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("daprhost: inspect obsolete local-secrets.yaml: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("daprhost: local-secrets.yaml is not a regular file")
	}
	//nolint:gosec // G304: targetPath is the fixed local-secrets.yaml filename under the resolved components dir
	raw, err := os.ReadFile(targetPath)
	if err != nil {
		return fmt.Errorf("daprhost: read obsolete local-secrets.yaml: %w", err)
	}
	if !isGeneratedLocalSecretsManifest(raw) {
		return nil
	}
	if err := os.Remove(targetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("daprhost: remove obsolete local-secrets.yaml: %w", err)
	}
	return nil
}

// isGeneratedLocalSecretsManifest reports whether raw is the package-owned
// sofa-secrets local-file component. Caller-managed manifests are preserved
// even when they use the same filename.
func isGeneratedLocalSecretsManifest(raw []byte) bool {
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	var doc componentManifest
	if err := decoder.Decode(&doc); err != nil {
		return false
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return false
	}
	if doc.APIVersion != "dapr.io/v1alpha1" || doc.Kind != "Component" || doc.Auth != nil {
		return false
	}
	if doc.Metadata.Name != SecretStoreComponentName {
		return false
	}
	if doc.Spec.Type != "secretstores.local.file" || doc.Spec.Version != "v1" {
		return false
	}
	if len(doc.Spec.Metadata) != 1 {
		return false
	}
	item := doc.Spec.Metadata[0]
	return item.Name == "secretsFile" && item.Value != "" && item.SecretKeyRef == nil
}

type componentFile struct {
	fileName string
	doc      componentManifest
	encoded  []byte
}

func componentManifests(keyFilePath, dbURI string, pubSub PubSubOptions) []componentFile {
	return []componentFile{
		{fileName: "local-secrets.yaml", doc: localSecretsManifest(keyFilePath)},
		{fileName: "statestore.yaml", doc: stateStoreManifest(dbURI)},
		{fileName: "pubsub.yaml", doc: pubSubManifest(pubSub)},
	}
}

func postgresComponentManifests(stateStore StateStoreOptions, pubSub PubSubOptions, keyFilePath string) ([]componentFile, error) {
	stateStoreYAML, err := RenderPostgresStateStoreYAML(stateStore)
	if err != nil {
		return nil, err
	}
	var manifests []componentFile
	if strings.TrimSpace(keyFilePath) == "" {
		if stateStore.SecretStore == SecretStoreComponentName {
			return nil, errors.New("daprhost: keyFilePath is required when state.postgresql references the local secret store")
		}
	} else {
		absKeyFile, err := filepath.Abs(keyFilePath)
		if err != nil {
			return nil, fmt.Errorf("resolve master key path: %w", err)
		}
		manifests = append(manifests, componentFile{fileName: "local-secrets.yaml", doc: localSecretsManifest(absKeyFile)})
	}
	manifests = append(manifests,
		componentFile{fileName: "statestore.yaml", encoded: stateStoreYAML},
		componentFile{fileName: "pubsub.yaml", doc: pubSubManifest(pubSub)},
	)
	return manifests, nil
}

// RenderPostgresStateStoreYAML validates opts and renders a Dapr state.postgresql
// v2 Component manifest. An empty opts.Type defaults to StateStoreTypePostgres.
func RenderPostgresStateStoreYAML(opts StateStoreOptions) ([]byte, error) {
	opts.Type = strings.TrimSpace(opts.Type)
	if opts.Type == "" {
		opts.Type = StateStoreTypePostgres
	}
	if opts.Type != StateStoreTypePostgres {
		return nil, fmt.Errorf("daprhost: RenderPostgresStateStoreYAML requires %q, got %q", StateStoreTypePostgres, opts.Type)
	}
	normalized, err := opts.normalized()
	if err != nil {
		return nil, err
	}
	doc := postgresStateStoreManifest(normalized)
	encoded, err := yaml.Marshal(&doc)
	if err != nil {
		return nil, fmt.Errorf("daprhost: marshal postgres state store manifest: %w", err)
	}
	return encoded, nil
}

func postgresStateStoreManifest(opts StateStoreOptions) componentManifest {
	tablePrefix := opts.TablePrefix
	metadataTableName := renderPostgresIdentifier(opts.MetadataTableName)
	if opts.Schema != "" {
		schema := renderPostgresIdentifier(opts.Schema)
		tablePrefix = schema + "." + tablePrefix
		metadataTableName = schema + "." + metadataTableName
	}
	metadata := []componentMetaItem{
		postgresConnectionMetaItem(opts),
		{Name: "actorStateStore", Value: "true"},
	}
	if opts.PrimaryEncryptionKeySecretRef != nil {
		metadata = append(metadata, secretRefMetaItem("primaryEncryptionKey", opts.PrimaryEncryptionKeySecretRef))
	}
	metadata = append(metadata,
		componentMetaItem{Name: "tablePrefix", Value: tablePrefix},
		componentMetaItem{Name: "metadataTableName", Value: metadataTableName},
		componentMetaItem{Name: "cleanupInterval", Value: opts.CleanupInterval},
	)
	doc := componentManifest{
		APIVersion: "dapr.io/v1alpha1",
		Kind:       "Component",
		Metadata:   componentMeta{Name: StateStoreComponentName},
		Spec: componentSpec{
			Type:     StateStoreTypePostgres,
			Version:  "v2",
			Metadata: metadata,
		},
	}
	if opts.ConnectionStringSecretRef != nil || opts.PrimaryEncryptionKeySecretRef != nil {
		doc.Auth = &componentAuthSpec{SecretStore: opts.SecretStore}
	}
	return doc
}

func renderPostgresIdentifier(identifier string) string {
	if _, needsQuoting := postgresQuotedIdentifiers[identifier]; needsQuoting {
		return `"` + identifier + `"`
	}
	return identifier
}

func postgresConnectionMetaItem(opts StateStoreOptions) componentMetaItem {
	if opts.ConnectionStringSecretRef != nil {
		return secretRefMetaItem("connectionString", opts.ConnectionStringSecretRef)
	}
	return componentMetaItem{Name: "connectionString", Value: opts.ConnectionString}
}

func secretRefMetaItem(name string, ref *SecretRef) componentMetaItem {
	return componentMetaItem{
		Name:         name,
		SecretKeyRef: &SecretRef{Name: ref.Name, Key: ref.Key},
	}
}

func localSecretsManifest(keyFilePath string) componentManifest {
	return componentManifest{
		APIVersion: "dapr.io/v1alpha1",
		Kind:       "Component",
		Metadata:   componentMeta{Name: SecretStoreComponentName},
		Spec: componentSpec{
			Type:    "secretstores.local.file",
			Version: "v1",
			Metadata: []componentMetaItem{
				{Name: "secretsFile", Value: keyFilePath},
			},
		},
	}
}

func stateStoreManifest(dbURI string) componentManifest {
	return componentManifest{
		APIVersion: "dapr.io/v1alpha1",
		Kind:       "Component",
		Metadata:   componentMeta{Name: StateStoreComponentName},
		Spec: componentSpec{
			Type:    StateStoreTypeSQLite,
			Version: "v1",
			Metadata: []componentMetaItem{
				{Name: "connectionString", Value: dbURI},
				{Name: "actorStateStore", Value: "true"},
				{
					Name: "primaryEncryptionKey",
					SecretKeyRef: &SecretRef{
						Name: masterKeyJSONField,
						Key:  masterKeyJSONField,
					},
				},
				{Name: "timeout", Value: sqliteTimeout},
				{Name: "busyTimeout", Value: sqliteBusyTimeout},
			},
		},
		Auth: &componentAuthSpec{
			SecretStore: SecretStoreComponentName,
		},
	}
}

func pubSubManifest(opts PubSubOptions) componentManifest {
	doc := componentManifest{
		APIVersion: "dapr.io/v1alpha1",
		Kind:       "Component",
		Metadata:   componentMeta{Name: PubSubComponentName},
		Spec: componentSpec{
			Type:    "pubsub.in-memory",
			Version: "v1",
		},
	}
	if opts.Type == PubSubTypeRedis {
		doc.Spec.Type = PubSubTypeRedis
		doc.Spec.Metadata = append(doc.Spec.Metadata, componentMetaItem{Name: "redisHost", Value: opts.RedisHost})
		if opts.RedisPassword != "" {
			doc.Spec.Metadata = append(doc.Spec.Metadata, componentMetaItem{Name: "redisPassword", Value: opts.RedisPassword})
		}
		if opts.EnableTLS {
			doc.Spec.Metadata = append(doc.Spec.Metadata, componentMetaItem{Name: "enableTLS", Value: "true"})
		}
	}
	return doc
}

func writeComponentManifests(componentsDir string, manifests []componentFile) error {
	for _, m := range manifests {
		encoded := m.encoded
		if encoded == nil {
			var err error
			encoded, err = yaml.Marshal(&m.doc)
			if err != nil {
				return fmt.Errorf("marshal %s: %w", m.fileName, err)
			}
		}
		targetPath := filepath.Join(componentsDir, m.fileName)
		if err := writeRestrictedFileAtomic(componentsDir, targetPath, encoded, false); err != nil {
			return fmt.Errorf("write %s: %w", m.fileName, err)
		}
	}
	return nil
}

type daprConfigManifest struct {
	APIVersion string         `yaml:"apiVersion"`
	Kind       string         `yaml:"kind"`
	Metadata   componentMeta  `yaml:"metadata"`
	Spec       daprConfigSpec `yaml:"spec"`
}

type daprConfigSpec struct {
	NameResolution *nameResolutionConfig `yaml:"nameResolution,omitempty"`
}

type nameResolutionConfig struct {
	Component     string            `yaml:"component"`
	Version       string            `yaml:"version"`
	Configuration map[string]string `yaml:"configuration,omitempty"`
}

// WriteNameResolutionConfig renders <stateDir>/dapr-config.yaml configuring Dapr's
// SQLite name resolution component against dbPath so multiple local daprd instances
// resolve each other reliably without multicast mDNS.
func WriteNameResolutionConfig(stateDir, dbPath string) (string, error) {
	if strings.TrimSpace(stateDir) == "" {
		return "", errors.New("daprhost: stateDir is required")
	}
	if strings.TrimSpace(dbPath) == "" {
		return "", errors.New("daprhost: NameResolutionDBPath is required")
	}
	absStateDir, err := filepath.Abs(stateDir)
	if err != nil {
		return "", fmt.Errorf("resolve state dir: %w", err)
	}
	absDBPath, err := filepath.Abs(dbPath)
	if err != nil {
		return "", fmt.Errorf("resolve name resolution db path: %w", err)
	}
	if err := os.MkdirAll(absStateDir, 0o700); err != nil {
		return "", fmt.Errorf("create state directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absDBPath), 0o700); err != nil {
		return "", fmt.Errorf("create name resolution db directory: %w", err)
	}

	doc := daprConfigManifest{
		APIVersion: "dapr.io/v1alpha1",
		Kind:       "Configuration",
		Metadata:   componentMeta{Name: "sofa-dapr-config"},
		Spec: daprConfigSpec{
			NameResolution: &nameResolutionConfig{
				Component: "sqlite",
				Version:   "v1",
				Configuration: map[string]string{
					"connectionString": filepath.ToSlash(absDBPath),
					"timeout":          sqliteTimeout,
					"busyTimeout":      sqliteBusyTimeout,
					"updateInterval":   nameResolutionUpdateInterval,
					"cleanupInterval":  nameResolutionCleanupInterval,
				},
			},
		},
	}
	encoded, err := yaml.Marshal(&doc)
	if err != nil {
		return "", fmt.Errorf("marshal dapr-config.yaml: %w", err)
	}
	targetPath := filepath.Join(absStateDir, "dapr-config.yaml")
	if err := writeRestrictedFileAtomic(absStateDir, targetPath, encoded, false); err != nil {
		return "", fmt.Errorf("write dapr-config.yaml: %w", err)
	}
	return targetPath, nil
}

func writeRestrictedFileAtomic(dir, targetPath string, data []byte, applyDACL bool) error {
	tmpFile, err := os.CreateTemp(dir, ".sofa-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", targetPath, err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if applyDACL {
		if err := restrictKeyFile(tmpPath, tmpFile); err != nil {
			_ = tmpFile.Close()
			return fmt.Errorf("restrict temp key file: %w", err)
		}
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpPath, targetPath, err)
	}
	cleanup = false
	if applyDACL {
		if err := restrictKeyFile(targetPath, nil); err != nil {
			return fmt.Errorf("restrict %s permissions: %w", targetPath, err)
		}
	}
	return nil
}

func randomHex32() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
