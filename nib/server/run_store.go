package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

const (
	defaultRunStoreMaxRuns         = 1000
	defaultRunStoreMaxPayloadBytes = 3 << 20
	runStoreSnapshotVersion        = 1
	runStoreMaxTasks               = 4096
	runStoreMaxNamespaceBytes      = 64
	runStoreMaxLabels              = 32
	runStoreMaxLabelKeyBytes       = 64
	runStoreMaxLabelsJSONBytes     = 8192
	runStoreMaxPlannedNodes        = 256
	runStoreMaxTaskKindBytes       = 64
	runStoreMaxDisplayNameBytes    = 256
	runStoreMaxTaskLinkItems       = 64
)

// RunStoreConfig controls retention and supplies a clock for timestamps.
type RunStoreConfig struct {
	MaxRuns         int
	MaxPayloadBytes int
	Clock           func() time.Time
}

var (
	ErrRunNamespaceConflict = errors.New("run namespace conflict")
	ErrInvalidRunRecord     = errors.New("invalid run record")
	ErrRunPayloadTooLarge   = errors.New("run payload too large")
)

// RunStore persists run metadata and task membership.
type RunStore interface {
	Upsert(ctx context.Context, req client.UpsertRunRequest, replacePlanned bool) (client.RunRecord, error)
	AttachTasks(ctx context.Context, runRef model.RunRef, namespace string, taskIDs []string) (client.RunRecord, error)
	Get(ctx context.Context, runID string) (client.RunRecord, bool, error)
	List(ctx context.Context) ([]client.RunRecord, error)
	Close() error
}

func normalizeRunStoreConfig(cfg RunStoreConfig) RunStoreConfig {
	if cfg.MaxRuns <= 0 {
		cfg.MaxRuns = defaultRunStoreMaxRuns
	}
	if cfg.MaxPayloadBytes <= 0 {
		cfg.MaxPayloadBytes = defaultRunStoreMaxPayloadBytes
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	return cfg
}

type runStoreSnapshot struct {
	Version int                `json:"version"`
	Runs    []client.RunRecord `json:"runs"`
}

// MemoryRunStore is an in-memory RunStore.
type MemoryRunStore struct {
	cfg    RunStoreConfig
	mu     sync.RWMutex
	items  map[string]client.RunRecord
	closed bool
}

// NewMemoryRunStore constructs an in-memory run store.
func NewMemoryRunStore(cfg RunStoreConfig) RunStore {
	return &MemoryRunStore{
		cfg:   normalizeRunStoreConfig(cfg),
		items: make(map[string]client.RunRecord),
	}
}

// Upsert implements RunStore.
func (s *MemoryRunStore) Upsert(ctx context.Context, req client.UpsertRunRequest, replacePlanned bool) (client.RunRecord, error) {
	if err := validateUpsertRunRequest(req); err != nil {
		return client.RunRecord{}, err
	}
	if err := checkRunStoreContext(ctx); err != nil {
		return client.RunRecord{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return client.RunRecord{}, errors.New("run store is closed")
	}
	record, err := buildUpsertRunRecord(s.items, req, replacePlanned, s.cfg.Clock().UTC())
	if err != nil {
		return client.RunRecord{}, err
	}
	s.items[record.RunID] = record
	return cloneRunRecord(record), nil
}

// AttachTasks implements RunStore.
func (s *MemoryRunStore) AttachTasks(ctx context.Context, runRef model.RunRef, namespace string, taskIDs []string) (client.RunRecord, error) {
	if err := validateRunAttachment(runRef, namespace, taskIDs); err != nil {
		return client.RunRecord{}, err
	}
	if err := checkRunStoreContext(ctx); err != nil {
		return client.RunRecord{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return client.RunRecord{}, errors.New("run store is closed")
	}
	record, changed, err := buildAttachRunRecord(s.items, runRef, namespace, taskIDs, s.cfg.Clock().UTC())
	if err != nil {
		return client.RunRecord{}, err
	}
	if changed {
		s.items[record.RunID] = record
	}
	return cloneRunRecord(record), nil
}

// Get implements RunStore.
func (s *MemoryRunStore) Get(ctx context.Context, runID string) (client.RunRecord, bool, error) {
	if err := checkRunStoreContext(ctx); err != nil {
		return client.RunRecord{}, false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return client.RunRecord{}, false, errors.New("run store is closed")
	}
	record, ok := s.items[runID]
	if !ok {
		return client.RunRecord{}, false, nil
	}
	return cloneRunRecord(record), true, nil
}

// List implements RunStore.
func (s *MemoryRunStore) List(ctx context.Context) ([]client.RunRecord, error) {
	if err := checkRunStoreContext(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, errors.New("run store is closed")
	}
	return sortedRunList(s.items), nil
}

// Close implements RunStore.
func (s *MemoryRunStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func checkRunStoreContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func buildUpsertRunRecord(
	items map[string]client.RunRecord,
	req client.UpsertRunRequest,
	replacePlanned bool,
	now time.Time,
) (client.RunRecord, error) {
	existing, exists := items[req.RunID]
	if !exists {
		return client.RunRecord{
			RunID:        req.RunID,
			Namespace:    req.Namespace,
			Service:      req.Service,
			RunKind:      req.RunKind,
			DisplayName:  req.DisplayName,
			Labels:       cloneRunLabels(req.Labels),
			PlannedNodes: clonePlannedNodes(req.PlannedNodes),
			CreatedAt:    now,
			UpdatedAt:    now,
		}, nil
	}
	if existing.Namespace != req.Namespace {
		return client.RunRecord{}, ErrRunNamespaceConflict
	}
	merged := cloneRunRecord(existing)
	mergeRunMetadata(&merged, req)
	mergeRunLabels(&merged, req.Labels)
	mergeRunPlannedNodes(&merged, req.PlannedNodes, replacePlanned)
	merged.UpdatedAt = now
	return merged, nil
}

func mergeRunMetadata(record *client.RunRecord, req client.UpsertRunRequest) {
	if req.Service != "" {
		record.Service = req.Service
	}
	if req.RunKind != "" {
		record.RunKind = req.RunKind
	}
	if req.DisplayName != "" {
		record.DisplayName = req.DisplayName
	}
}

func mergeRunLabels(record *client.RunRecord, incoming map[string]string) {
	if incoming != nil {
		record.Labels = cloneRunLabels(incoming)
	}
}

func mergeRunPlannedNodes(record *client.RunRecord, incoming []client.PlannedNode, replace bool) {
	if replace {
		if incoming != nil {
			record.PlannedNodes = clonePlannedNodes(incoming)
		}
		return
	}
	if len(record.PlannedNodes) == 0 && len(incoming) > 0 {
		record.PlannedNodes = clonePlannedNodes(incoming)
	}
}

func buildAttachRunRecord(
	items map[string]client.RunRecord,
	ref model.RunRef,
	namespace string,
	taskIDs []string,
	now time.Time,
) (client.RunRecord, bool, error) {
	existing, exists := items[ref.RunID]
	if exists && existing.Namespace != namespace {
		return client.RunRecord{}, false, ErrRunNamespaceConflict
	}
	if !exists {
		mergedIDs, err := mergeRunTaskIDs(nil, taskIDs, ref.RunID)
		if err != nil {
			return client.RunRecord{}, false, err
		}
		return client.RunRecord{
			RunID:       ref.RunID,
			Namespace:   namespace,
			Service:     ref.Service,
			RunKind:     ref.RunKind,
			DisplayName: ref.DisplayName,
			TaskIDs:     mergedIDs,
			CreatedAt:   now,
			UpdatedAt:   now,
		}, true, nil
	}
	merged := cloneRunRecord(existing)
	changed := fillRunMetadata(&merged, ref)
	mergedIDs, err := mergeRunTaskIDs(merged.TaskIDs, taskIDs, ref.RunID)
	if err != nil {
		return client.RunRecord{}, false, err
	}
	if !slices.Equal(merged.TaskIDs, mergedIDs) {
		merged.TaskIDs = mergedIDs
		changed = true
	}
	if !changed {
		return merged, false, nil
	}
	merged.UpdatedAt = now
	return merged, true, nil
}

func fillRunMetadata(record *client.RunRecord, ref model.RunRef) bool {
	changed := false
	if record.Service == "" && ref.Service != "" {
		record.Service = ref.Service
		changed = true
	}
	if record.RunKind == "" && ref.RunKind != "" {
		record.RunKind = ref.RunKind
		changed = true
	}
	if record.DisplayName == "" && ref.DisplayName != "" {
		record.DisplayName = ref.DisplayName
		changed = true
	}
	return changed
}

func mergeRunTaskIDs(existing, incoming []string, runID string) ([]string, error) {
	merged := make([]string, 0, len(existing)+len(incoming))
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	for _, id := range existing {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		merged = append(merged, id)
	}
	for _, id := range incoming {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		merged = append(merged, id)
	}
	if len(merged) > runStoreMaxTasks {
		return nil, fmt.Errorf("%w: run %q exceeds %d tasks", ErrInvalidRunRecord, runID, runStoreMaxTasks)
	}
	return cloneRunStrings(merged), nil
}

func validateUpsertRunRequest(req client.UpsertRunRequest) error {
	if err := validateRunNamespace(req.Namespace); err != nil {
		return err
	}
	ref := model.RunRef{
		RunID:       req.RunID,
		Service:     req.Service,
		RunKind:     req.RunKind,
		DisplayName: req.DisplayName,
	}
	if err := ref.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRunRecord, err)
	}
	if err := validateRunLabels(req.Labels); err != nil {
		return err
	}
	return validatePlannedRunNodes(req.PlannedNodes)
}

func validateRunAttachment(ref model.RunRef, namespace string, taskIDs []string) error {
	if err := validateRunNamespace(namespace); err != nil {
		return err
	}
	if err := ref.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRunRecord, err)
	}
	for index, id := range taskIDs {
		if id == "" || strings.TrimSpace(id) != id {
			return fmt.Errorf("%w: task_ids[%d] must be non-empty without surrounding whitespace", ErrInvalidRunRecord, index)
		}
		if !utf8.ValidString(id) {
			return fmt.Errorf("%w: task_ids[%d] must be valid UTF-8", ErrInvalidRunRecord, index)
		}
	}
	return nil
}

func validateRunNamespace(namespace string) error {
	if namespace == "" {
		return fmt.Errorf("%w: namespace is required", ErrInvalidRunRecord)
	}
	if strings.TrimSpace(namespace) != namespace {
		return fmt.Errorf("%w: namespace must not contain surrounding whitespace", ErrInvalidRunRecord)
	}
	if len(namespace) > runStoreMaxNamespaceBytes {
		return fmt.Errorf("%w: namespace exceeds %d bytes", ErrInvalidRunRecord, runStoreMaxNamespaceBytes)
	}
	if namespace == "." || namespace == ".." || namespace == "*" {
		return fmt.Errorf("%w: namespace %q is not a safe path segment", ErrInvalidRunRecord, namespace)
	}
	for index := 0; index < len(namespace); index++ {
		if !isRunNamespaceByte(namespace[index]) {
			return fmt.Errorf("%w: namespace contains an unsupported character", ErrInvalidRunRecord)
		}
	}
	return nil
}

func isRunNamespaceByte(value byte) bool {
	return isRunStoreASCIIAlphaNumeric(value) || value == '.' || value == '_' || value == '-'
}

func validateRunLabels(labels map[string]string) error {
	if len(labels) > runStoreMaxLabels {
		return fmt.Errorf("%w: labels exceeds %d entries", ErrInvalidRunRecord, runStoreMaxLabels)
	}
	if len(labels) == 0 {
		return nil
	}
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if !validRunLabelKey(key) {
			return fmt.Errorf("%w: label key %q is invalid", ErrInvalidRunRecord, key)
		}
		if !utf8.ValidString(labels[key]) {
			return fmt.Errorf("%w: label %q value is not valid UTF-8", ErrInvalidRunRecord, key)
		}
	}
	raw, err := json.Marshal(labels)
	if err != nil {
		return fmt.Errorf("%w: encode labels: %w", ErrInvalidRunRecord, err)
	}
	if len(raw) > runStoreMaxLabelsJSONBytes {
		return fmt.Errorf("%w: labels exceed %d JSON bytes", ErrInvalidRunRecord, runStoreMaxLabelsJSONBytes)
	}
	return nil
}

func validRunLabelKey(key string) bool {
	if len(key) == 0 || len(key) > runStoreMaxLabelKeyBytes {
		return false
	}
	if !isRunStoreASCIIAlphaNumeric(key[0]) {
		return false
	}
	for index := 1; index < len(key); index++ {
		if !isRunLabelKeyByte(key[index]) {
			return false
		}
	}
	return true
}

func isRunLabelKeyByte(value byte) bool {
	return isRunStoreASCIIAlphaNumeric(value) || value == '.' || value == '_' || value == ':' || value == '/' || value == '-'
}

func isRunStoreASCIIAlphaNumeric(value byte) bool {
	return (value >= 'A' && value <= 'Z') || (value >= 'a' && value <= 'z') || (value >= '0' && value <= '9')
}

func validatePlannedRunNodes(nodes []client.PlannedNode) error {
	if len(nodes) > runStoreMaxPlannedNodes {
		return fmt.Errorf("%w: planned_nodes exceeds %d entries", ErrInvalidRunRecord, runStoreMaxPlannedNodes)
	}
	seen := make(map[string]struct{}, len(nodes))
	for index, node := range nodes {
		if err := validatePlannedRunNode(index, node, seen); err != nil {
			return err
		}
	}
	return nil
}

func validatePlannedRunNode(index int, node client.PlannedNode, seen map[string]struct{}) error {
	if node.TaskID == "" || strings.TrimSpace(node.TaskID) != node.TaskID {
		return fmt.Errorf("%w: planned_nodes[%d].task_id must be non-empty without surrounding whitespace", ErrInvalidRunRecord, index)
	}
	if !utf8.ValidString(node.TaskID) {
		return fmt.Errorf("%w: planned_nodes[%d].task_id must be valid UTF-8", ErrInvalidRunRecord, index)
	}
	if _, exists := seen[node.TaskID]; exists {
		return fmt.Errorf("%w: planned_nodes[%d].task_id %q is duplicated", ErrInvalidRunRecord, index, node.TaskID)
	}
	seen[node.TaskID] = struct{}{}
	if err := validatePlannedTaskKind(index, node.TaskKind); err != nil {
		return err
	}
	if err := validatePlannedDisplayName(index, node.DisplayName); err != nil {
		return err
	}
	if err := validatePlannedTaskLinks(index, "depends_on", node.TaskID, node.DependsOn); err != nil {
		return err
	}
	return validatePlannedTaskLinks(index, "parent_task_ids", node.TaskID, node.ParentTaskIDs)
}

func validatePlannedTaskKind(index int, value string) error {
	if value == "" {
		return nil
	}
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("%w: planned_nodes[%d].task_kind must not contain surrounding whitespace", ErrInvalidRunRecord, index)
	}
	if len(value) > runStoreMaxTaskKindBytes {
		return fmt.Errorf("%w: planned_nodes[%d].task_kind exceeds %d bytes", ErrInvalidRunRecord, index, runStoreMaxTaskKindBytes)
	}
	for i := 0; i < len(value); i++ {
		if !isRunTaskKindByte(value[i]) {
			return fmt.Errorf("%w: planned_nodes[%d].task_kind contains an unsupported character", ErrInvalidRunRecord, index)
		}
	}
	return nil
}

func validatePlannedDisplayName(index int, value string) error {
	if value == "" {
		return nil
	}
	if len(value) > runStoreMaxDisplayNameBytes {
		return fmt.Errorf("%w: planned_nodes[%d].display_name exceeds %d bytes", ErrInvalidRunRecord, index, runStoreMaxDisplayNameBytes)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%w: planned_nodes[%d].display_name must be valid UTF-8", ErrInvalidRunRecord, index)
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] == 0x7f {
			return fmt.Errorf("%w: planned_nodes[%d].display_name must not contain control characters", ErrInvalidRunRecord, index)
		}
	}
	return nil
}

func validatePlannedTaskLinks(index int, field, self string, ids []string) error {
	if len(ids) > runStoreMaxTaskLinkItems {
		return fmt.Errorf("%w: planned_nodes[%d].%s exceeds %d entries", ErrInvalidRunRecord, index, field, runStoreMaxTaskLinkItems)
	}
	seen := make(map[string]struct{}, len(ids))
	for i, id := range ids {
		if id == "" || strings.TrimSpace(id) != id {
			return fmt.Errorf("%w: planned_nodes[%d].%s[%d] must be non-empty without surrounding whitespace", ErrInvalidRunRecord, index, field, i)
		}
		if !utf8.ValidString(id) {
			return fmt.Errorf("%w: planned_nodes[%d].%s[%d] must be valid UTF-8", ErrInvalidRunRecord, index, field, i)
		}
		if id == self {
			return fmt.Errorf("%w: planned_nodes[%d].%s[%d] cannot reference itself", ErrInvalidRunRecord, index, field, i)
		}
		if _, exists := seen[id]; exists {
			return fmt.Errorf("%w: planned_nodes[%d].%s[%d] is duplicated", ErrInvalidRunRecord, index, field, i)
		}
		seen[id] = struct{}{}
	}
	return nil
}

func isRunTaskKindByte(value byte) bool {
	return isRunStoreASCIIAlphaNumeric(value) || value == '.' || value == '_' || value == ':' || value == '/' || value == '-'
}

func cloneRunRecord(in client.RunRecord) client.RunRecord {
	out := in
	out.Labels = cloneRunLabels(in.Labels)
	out.PlannedNodes = clonePlannedNodes(in.PlannedNodes)
	out.TaskIDs = cloneRunStrings(in.TaskIDs)
	return out
}

func cloneRunLabels(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func cloneRunStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func clonePlannedNodes(in []client.PlannedNode) []client.PlannedNode {
	if len(in) == 0 {
		return nil
	}
	out := make([]client.PlannedNode, len(in))
	for i, node := range in {
		out[i] = node
		out[i].DependsOn = cloneRunStrings(node.DependsOn)
		out[i].ParentTaskIDs = cloneRunStrings(node.ParentTaskIDs)
	}
	return out
}

func sortedRunList(items map[string]client.RunRecord) []client.RunRecord {
	out := make([]client.RunRecord, 0, len(items))
	for _, record := range items {
		out = append(out, cloneRunRecord(record))
	}
	sortRunRecords(out)
	return out
}

func sortRunRecords(runs []client.RunRecord) {
	sort.Slice(runs, func(i, j int) bool {
		if !runs[i].UpdatedAt.Equal(runs[j].UpdatedAt) {
			return runs[i].UpdatedAt.After(runs[j].UpdatedAt)
		}
		return runs[i].RunID < runs[j].RunID
	})
}

func encodeRunSnapshot(items map[string]client.RunRecord) ([]byte, error) {
	runs := make([]client.RunRecord, 0, len(items))
	for _, record := range items {
		runs = append(runs, cloneRunRecord(record))
	}
	sortRunRecords(runs)
	return encodeRunRecords(runs)
}

func encodeRunRecords(runs []client.RunRecord) ([]byte, error) {
	raw, err := json.Marshal(runStoreSnapshot{
		Version: runStoreSnapshotVersion,
		Runs:    runs,
	})
	if err != nil {
		return nil, fmt.Errorf("run store: encode snapshot: %w", err)
	}
	return raw, nil
}

func decodeRunSnapshot(raw []byte) (map[string]client.RunRecord, error) {
	var snapshot runStoreSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, fmt.Errorf("run store: decode snapshot: %w", err)
	}
	if snapshot.Version != runStoreSnapshotVersion {
		return nil, fmt.Errorf("run store: unsupported snapshot version %d", snapshot.Version)
	}
	items := make(map[string]client.RunRecord)
	for _, record := range snapshot.Runs {
		if err := validateLoadedRunRecord(record, items); err != nil {
			return nil, err
		}
		items[record.RunID] = cloneRunRecord(record)
	}
	return items, nil
}

func validateLoadedRunRecord(record client.RunRecord, items map[string]client.RunRecord) error {
	if strings.TrimSpace(record.RunID) == "" {
		return errors.New("run store: snapshot run requires run_id")
	}
	if strings.TrimSpace(record.Namespace) == "" {
		return errors.New("run store: snapshot run requires namespace")
	}
	if _, exists := items[record.RunID]; exists {
		return fmt.Errorf("run store: duplicate run_id %q in snapshot", record.RunID)
	}
	return nil
}
