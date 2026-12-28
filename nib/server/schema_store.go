package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/client"
)

// StageDefinition is the wire definition of a task stage.
type StageDefinition = client.StageDefinition

// TaskCapabilities describes the features supported by a task kind.
type TaskCapabilities = client.TaskCapabilities

// TaskKindSchema is the wire schema for one task kind.
type TaskKindSchema = client.TaskKindSchema

// ExecutorSchema is the wire schema for an executor and its task kinds.
type ExecutorSchema = client.ExecutorSchema

// CatalogResponse is the wire response for GET /api/v1/catalog.
type CatalogResponse = client.CatalogResponse

var (
	// ErrInvalidSchema identifies a schema that fails validation.
	ErrInvalidSchema = errors.New("invalid executor schema")
	// ErrSchemaPayloadTooLarge identifies a schema that cannot fit in Dapr state.
	ErrSchemaPayloadTooLarge = errors.New("schema store payload too large")
)

const (
	defaultSchemaStoreMaxSchemas      = 256
	defaultSchemaStoreMaxPayloadBytes = 3 << 20
	schemaStoreSnapshotVersion        = 1
	schemaStoreMaxRawPayloadBytes     = 128 << 10
	schemaStoreMaxTaskKinds           = 64
	schemaStoreMaxStages              = 32
	schemaStoreMaxIdentifierBytes     = 64
	schemaStoreMaxDisplayNameBytes    = 128
	schemaStoreMaxVersionBytes        = 64
	schemaStoreMaxDescriptionBytes    = 2048
	schemaStoreMaxIconBytes           = 64
	schemaStoreMaxColorBytes          = 32
)

// SchemaStoreConfig configures retention and the server clock.
type SchemaStoreConfig struct {
	MaxSchemas      int // Defaults to 256.
	MaxPayloadBytes int // Defaults to 3 MiB for Dapr.
	Clock           func() time.Time
}

// SchemaStore stores executor schemas keyed by (service, executor).
type SchemaStore interface {
	Put(ctx context.Context, schema client.ExecutorSchema) (client.ExecutorSchema, error)
	Get(ctx context.Context, service, executor string) (client.ExecutorSchema, bool, error)
	List(ctx context.Context) ([]client.ExecutorSchema, error)
	Close() error
}

// NewMemorySchemaStore constructs an in-memory schema store.
func NewMemorySchemaStore(cfg SchemaStoreConfig) SchemaStore {
	return &MemorySchemaStore{
		cfg:   normalizeSchemaStoreConfig(cfg),
		items: make(map[string]client.ExecutorSchema),
	}
}

// NewFileSchemaStore opens a local schema store.
// It is implemented in schema_store_file.go.

// NewDaprSchemaStore constructs a Dapr-backed schema store.
// It is implemented in schema_store_dapr.go.

func normalizeSchemaStoreConfig(cfg SchemaStoreConfig) SchemaStoreConfig {
	if cfg.MaxSchemas <= 0 {
		cfg.MaxSchemas = defaultSchemaStoreMaxSchemas
	}
	if cfg.MaxPayloadBytes <= 0 {
		cfg.MaxPayloadBytes = defaultSchemaStoreMaxPayloadBytes
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	return cfg
}

func checkSchemaStoreContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func prepareSchemaForPut(schema client.ExecutorSchema, now time.Time) (client.ExecutorSchema, error) {
	normalized, err := validateAndNormalizeSchema(schema)
	if err != nil {
		return client.ExecutorSchema{}, err
	}
	normalized.UpdatedAt = now.UTC()
	return cloneExecutorSchema(normalized), nil
}

func validateAndNormalizeSchema(schema client.ExecutorSchema) (client.ExecutorSchema, error) {
	if err := validateSchemaIdentifier("service", schema.Service); err != nil {
		return client.ExecutorSchema{}, err
	}
	if err := validateSchemaIdentifier("executor", schema.Executor); err != nil {
		return client.ExecutorSchema{}, err
	}
	if err := validateSchemaRequiredText("display_name", schema.DisplayName, schemaStoreMaxDisplayNameBytes); err != nil {
		return client.ExecutorSchema{}, err
	}
	if err := validateSchemaOptionalText("version", schema.Version, schemaStoreMaxVersionBytes, false); err != nil {
		return client.ExecutorSchema{}, err
	}
	if len(schema.TaskKinds) < 1 || len(schema.TaskKinds) > schemaStoreMaxTaskKinds {
		return client.ExecutorSchema{}, fmt.Errorf("%w: task_kinds must contain 1..%d items", ErrInvalidSchema, schemaStoreMaxTaskKinds)
	}
	out := schema
	out.TaskKinds = make([]client.TaskKindSchema, len(schema.TaskKinds))
	seenKinds := make(map[string]struct{}, len(schema.TaskKinds))
	for index, kind := range schema.TaskKinds {
		normalized, err := validateAndNormalizeTaskKind(index, kind, seenKinds)
		if err != nil {
			return client.ExecutorSchema{}, err
		}
		out.TaskKinds[index] = normalized
	}
	return out, nil
}

func validateAndNormalizeTaskKind(index int, kind client.TaskKindSchema, seen map[string]struct{}) (client.TaskKindSchema, error) {
	prefix := fmt.Sprintf("task_kinds[%d]", index)
	if err := validateSchemaTaskKindIdentifier(prefix+".kind", kind.Kind); err != nil {
		return client.TaskKindSchema{}, err
	}
	if _, exists := seen[kind.Kind]; exists {
		return client.TaskKindSchema{}, fmt.Errorf("%w: %s.kind %q is duplicated", ErrInvalidSchema, prefix, kind.Kind)
	}
	seen[kind.Kind] = struct{}{}
	if err := validateSchemaRequiredText(prefix+".display_name", kind.DisplayName, schemaStoreMaxDisplayNameBytes); err != nil {
		return client.TaskKindSchema{}, err
	}
	if err := validateSchemaOptionalText(prefix+".description", kind.Description, schemaStoreMaxDescriptionBytes, true); err != nil {
		return client.TaskKindSchema{}, err
	}
	if err := validateSchemaIcon(prefix+".icon", kind.Icon); err != nil {
		return client.TaskKindSchema{}, err
	}
	payload, err := normalizeSchemaPayload(kind.PayloadSchema)
	if err != nil {
		return client.TaskKindSchema{}, err
	}
	stages, err := validateAndCloneStages(prefix+".stages", kind.Stages)
	if err != nil {
		return client.TaskKindSchema{}, err
	}
	out := kind
	out.PayloadSchema = payload
	out.Stages = stages
	return out, nil
}

func validateAndCloneStages(prefix string, stages []client.StageDefinition) ([]client.StageDefinition, error) {
	if len(stages) > schemaStoreMaxStages {
		return nil, fmt.Errorf("%w: %s exceeds %d items", ErrInvalidSchema, prefix, schemaStoreMaxStages)
	}
	if stages == nil {
		return nil, nil
	}
	out := make([]client.StageDefinition, len(stages))
	seen := make(map[string]struct{}, len(stages))
	for index, stage := range stages {
		stagePrefix := fmt.Sprintf("%s[%d]", prefix, index)
		if err := validateSchemaStageIdentifier(stagePrefix+".id", stage.ID); err != nil {
			return nil, err
		}
		if _, exists := seen[stage.ID]; exists {
			return nil, fmt.Errorf("%w: %s.id %q is duplicated", ErrInvalidSchema, stagePrefix, stage.ID)
		}
		seen[stage.ID] = struct{}{}
		if err := validateSchemaRequiredText(stagePrefix+".label", stage.Label, schemaStoreMaxDisplayNameBytes); err != nil {
			return nil, err
		}
		if err := validateSchemaColor(stagePrefix+".color", stage.Color); err != nil {
			return nil, err
		}
		out[index] = stage
	}
	return out, nil
}

func validateSchemaIdentifier(field, value string) error {
	if len(value) < 1 || len(value) > schemaStoreMaxIdentifierBytes {
		return fmt.Errorf("%w: %s must be 1..%d bytes", ErrInvalidSchema, field, schemaStoreMaxIdentifierBytes)
	}
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("%w: %s must not have surrounding whitespace", ErrInvalidSchema, field)
	}
	if value == "." || value == ".." || value == "*" {
		return fmt.Errorf("%w: %s must not be %q", ErrInvalidSchema, field, value)
	}
	for i := 0; i < len(value); i++ {
		if !isSchemaIdentifierByte(value[i]) {
			return fmt.Errorf("%w: %s contains an unsupported character", ErrInvalidSchema, field)
		}
	}
	return nil
}

func validateSchemaTaskKindIdentifier(field, value string) error {
	if len(value) < 1 || len(value) > schemaStoreMaxIdentifierBytes {
		return fmt.Errorf("%w: %s must be 1..%d bytes", ErrInvalidSchema, field, schemaStoreMaxIdentifierBytes)
	}
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("%w: %s must not have surrounding whitespace", ErrInvalidSchema, field)
	}
	for i := 0; i < len(value); i++ {
		if !isSchemaTaskKindByte(value[i]) {
			return fmt.Errorf("%w: %s contains an unsupported character", ErrInvalidSchema, field)
		}
	}
	return nil
}

func validateSchemaStageIdentifier(field, value string) error {
	if len(value) < 1 || len(value) > schemaStoreMaxIdentifierBytes {
		return fmt.Errorf("%w: %s must be 1..%d bytes", ErrInvalidSchema, field, schemaStoreMaxIdentifierBytes)
	}
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("%w: %s must not have surrounding whitespace", ErrInvalidSchema, field)
	}
	for i := 0; i < len(value); i++ {
		if !isSchemaStageIdentifierByte(value[i]) {
			return fmt.Errorf("%w: %s contains an unsupported character", ErrInvalidSchema, field)
		}
	}
	return nil
}

func validateSchemaRequiredText(field, value string, maxBytes int) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%w: %s must not be blank", ErrInvalidSchema, field)
	}
	return validateSchemaText(field, value, maxBytes, false)
}

func validateSchemaOptionalText(field, value string, maxBytes int, allowLayout bool) error {
	if value == "" {
		return nil
	}
	return validateSchemaText(field, value, maxBytes, allowLayout)
}

func validateSchemaText(field, value string, maxBytes int, allowLayout bool) error {
	if len(value) > maxBytes {
		return fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalidSchema, field, maxBytes)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%w: %s must be valid UTF-8", ErrInvalidSchema, field)
	}
	for _, r := range value {
		if r == '\n' || r == '\t' {
			if allowLayout {
				continue
			}
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidSchema, field)
		}
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidSchema, field)
		}
	}
	return nil
}

func validateSchemaIcon(field, value string) error {
	if value == "" {
		return nil
	}
	if len(value) > schemaStoreMaxIconBytes {
		return fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalidSchema, field, schemaStoreMaxIconBytes)
	}
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("%w: %s must not have surrounding whitespace", ErrInvalidSchema, field)
	}
	for i := 0; i < len(value); i++ {
		if !isSchemaIdentifierByte(value[i]) {
			return fmt.Errorf("%w: %s contains an unsupported character", ErrInvalidSchema, field)
		}
	}
	return nil
}

func validateSchemaColor(field, value string) error {
	if value == "" {
		return nil
	}
	if len(value) > schemaStoreMaxColorBytes {
		return fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalidSchema, field, schemaStoreMaxColorBytes)
	}
	for i := 0; i < len(value); i++ {
		if !isSchemaColorByte(value[i]) {
			return fmt.Errorf("%w: %s contains an unsupported character", ErrInvalidSchema, field)
		}
	}
	return nil
}

func normalizeSchemaPayload(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) > schemaStoreMaxRawPayloadBytes {
		return nil, fmt.Errorf("%w: payload_schema exceeds %d bytes", ErrInvalidSchema, schemaStoreMaxRawPayloadBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if !utf8.Valid(trimmed) {
		return nil, fmt.Errorf("%w: payload_schema must be valid UTF-8", ErrInvalidSchema)
	}
	if trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, fmt.Errorf("%w: payload_schema must be a valid JSON object", ErrInvalidSchema)
	}
	return bytes.Clone(trimmed), nil
}

func isSchemaIdentifierByte(value byte) bool {
	return isSchemaASCIIAlphaNumeric(value) || value == '.' || value == '_' || value == '-'
}

func isSchemaTaskKindByte(value byte) bool {
	return isSchemaIdentifierByte(value) || value == ':' || value == '/'
}

func isSchemaStageIdentifierByte(value byte) bool {
	return isSchemaIdentifierByte(value) || value == ':'
}

func isSchemaColorByte(value byte) bool {
	return isSchemaASCIIAlphaNumeric(value) || value == '#' || value == '-'
}

func isSchemaASCIIAlphaNumeric(value byte) bool {
	return (value >= 'a' && value <= 'z') || (value >= 'A' && value <= 'Z') || (value >= '0' && value <= '9')
}

type schemaStoreSnapshot struct {
	Version int                     `json:"version"`
	Schemas []client.ExecutorSchema `json:"schemas"`
}

func schemaStoreKey(schema client.ExecutorSchema) string {
	return schema.Service + "/" + schema.Executor
}

func cloneExecutorSchema(in client.ExecutorSchema) client.ExecutorSchema {
	out := in
	if in.TaskKinds == nil {
		return out
	}
	out.TaskKinds = make([]client.TaskKindSchema, len(in.TaskKinds))
	for index, kind := range in.TaskKinds {
		out.TaskKinds[index] = kind
		if kind.PayloadSchema != nil {
			out.TaskKinds[index].PayloadSchema = bytes.Clone(kind.PayloadSchema)
		}
		if kind.Stages != nil {
			out.TaskKinds[index].Stages = make([]client.StageDefinition, len(kind.Stages))
			copy(out.TaskKinds[index].Stages, kind.Stages)
		}
	}
	return out
}

func sortedSchemaList(items map[string]client.ExecutorSchema) []client.ExecutorSchema {
	out := make([]client.ExecutorSchema, 0, len(items))
	for _, schema := range items {
		out = append(out, cloneExecutorSchema(schema))
	}
	sortSchemaSlice(out)
	return out
}

func sortSchemaSlice(schemas []client.ExecutorSchema) {
	sort.Slice(schemas, func(i, j int) bool {
		if schemas[i].Service != schemas[j].Service {
			return schemas[i].Service < schemas[j].Service
		}
		return schemas[i].Executor < schemas[j].Executor
	})
}

func schemaMapToSlice(items map[string]client.ExecutorSchema) []client.ExecutorSchema {
	out := make([]client.ExecutorSchema, 0, len(items))
	for _, schema := range items {
		out = append(out, schema)
	}
	return out
}

func schemaSliceToMap(items []client.ExecutorSchema) map[string]client.ExecutorSchema {
	out := make(map[string]client.ExecutorSchema, len(items))
	for _, schema := range items {
		out[schemaStoreKey(schema)] = schema
	}
	return out
}

func evictSchemaMap(items map[string]client.ExecutorSchema, keepKey string, maxSchemas int) map[string]client.ExecutorSchema {
	kept := evictOverflowSchemas(schemaMapToSlice(items), keepKey, maxSchemas)
	return schemaSliceToMap(kept)
}

func evictOverflowSchemas(items []client.ExecutorSchema, keepKey string, maxSchemas int) []client.ExecutorSchema {
	for len(items) > maxSchemas && len(items) > 1 {
		next, ok := evictOneSchema(items, keepKey)
		if !ok {
			break
		}
		items = next
	}
	return items
}

func evictOneSchema(items []client.ExecutorSchema, keepKey string) ([]client.ExecutorSchema, bool) {
	if len(items) <= 1 {
		return items, false
	}
	victim := -1
	for index, item := range items {
		if schemaStoreKey(item) == keepKey {
			continue
		}
		if victim == -1 || schemaEvictionBefore(item, items[victim]) {
			victim = index
		}
	}
	if victim == -1 {
		return items, false
	}
	copy(items[victim:], items[victim+1:])
	items[len(items)-1] = client.ExecutorSchema{}
	return items[:len(items)-1], true
}

func schemaEvictionBefore(left, right client.ExecutorSchema) bool {
	leftBuiltin := left.Service == client.BuiltinSchemaService
	rightBuiltin := right.Service == client.BuiltinSchemaService
	if leftBuiltin != rightBuiltin {
		return !leftBuiltin
	}
	if !left.UpdatedAt.Equal(right.UpdatedAt) {
		return left.UpdatedAt.Before(right.UpdatedAt)
	}
	if left.Service != right.Service {
		return left.Service < right.Service
	}
	return left.Executor < right.Executor
}

func encodeSchemaSnapshot(items map[string]client.ExecutorSchema) ([]byte, error) {
	return encodeSchemaSliceSnapshot(schemaMapToSlice(items))
}

func encodeSchemaSliceSnapshot(schemas []client.ExecutorSchema) ([]byte, error) {
	sorted := make([]client.ExecutorSchema, len(schemas))
	for index, schema := range schemas {
		sorted[index] = cloneExecutorSchema(schema)
	}
	sortSchemaSlice(sorted)
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(schemaStoreSnapshot{
		Version: schemaStoreSnapshotVersion,
		Schemas: sorted,
	}); err != nil {
		return nil, fmt.Errorf("schema store: encode snapshot: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func decodeSchemaSnapshot(raw []byte) (map[string]client.ExecutorSchema, error) {
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("%w: snapshot must be valid UTF-8", ErrInvalidSchema)
	}
	var snapshot schemaStoreSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, fmt.Errorf("%w: decode snapshot: %w", ErrInvalidSchema, err)
	}
	if snapshot.Version != schemaStoreSnapshotVersion {
		return nil, fmt.Errorf("%w: unsupported snapshot version %d", ErrInvalidSchema, snapshot.Version)
	}
	items := make(map[string]client.ExecutorSchema, len(snapshot.Schemas))
	for _, schema := range snapshot.Schemas {
		normalized, err := validateAndNormalizeSchema(schema)
		if err != nil {
			return nil, err
		}
		key := schemaStoreKey(normalized)
		if _, exists := items[key]; exists {
			return nil, fmt.Errorf("%w: duplicate schema %q in snapshot", ErrInvalidSchema, key)
		}
		items[key] = cloneExecutorSchema(normalized)
	}
	return items, nil
}

// MemorySchemaStore is an in-memory SchemaStore.
type MemorySchemaStore struct {
	cfg    SchemaStoreConfig
	mu     sync.RWMutex
	items  map[string]client.ExecutorSchema
	closed bool
}

// Put implements SchemaStore.
func (s *MemorySchemaStore) Put(ctx context.Context, schema client.ExecutorSchema) (client.ExecutorSchema, error) {
	if err := checkSchemaStoreContext(ctx); err != nil {
		return client.ExecutorSchema{}, err
	}
	prepared, err := prepareSchemaForPut(schema, s.cfg.Clock())
	if err != nil {
		return client.ExecutorSchema{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return client.ExecutorSchema{}, errors.New("schema store is closed")
	}
	candidate := make(map[string]client.ExecutorSchema, len(s.items)+1)
	for key, existing := range s.items {
		candidate[key] = existing
	}
	key := schemaStoreKey(prepared)
	candidate[key] = prepared
	candidate = evictSchemaMap(candidate, key, s.cfg.MaxSchemas)
	s.items = candidate
	return cloneExecutorSchema(prepared), nil
}

// Get implements SchemaStore.
func (s *MemorySchemaStore) Get(ctx context.Context, service, executor string) (client.ExecutorSchema, bool, error) {
	if err := checkSchemaStoreContext(ctx); err != nil {
		return client.ExecutorSchema{}, false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return client.ExecutorSchema{}, false, errors.New("schema store is closed")
	}
	schema, ok := s.items[service+"/"+executor]
	if !ok {
		return client.ExecutorSchema{}, false, nil
	}
	return cloneExecutorSchema(schema), true, nil
}

// List implements SchemaStore.
func (s *MemorySchemaStore) List(ctx context.Context) ([]client.ExecutorSchema, error) {
	if err := checkSchemaStoreContext(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, errors.New("schema store is closed")
	}
	return sortedSchemaList(s.items), nil
}

// Close implements SchemaStore.
func (s *MemorySchemaStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}
