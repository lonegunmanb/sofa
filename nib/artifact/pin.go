package artifact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lonegunmanb/sofa/nib/blob"
)

const (
	// SystemPinHolderPrefix reserves the nib-owned terminal artifact pin namespace.
	SystemPinHolderPrefix = "nib.terminal:"
	pinFileVersion        = 1
	maxPinHolderLength    = 512
)

// PinScope distinguishes nib-owned terminal pins from upper-layer business pins.
type PinScope string

const (
	// PinScopeSystem marks the nib-owned terminal pin for one task.
	PinScopeSystem PinScope = "system"
	// PinScopeBusiness marks an upper control-plane pin.
	PinScopeBusiness PinScope = "business"
)

// Pin is one active artifact pin holding blob keys against garbage collection.
type Pin struct {
	Holder     string    `json:"holder"`
	Scope      PinScope  `json:"scope"`
	TaskID     string    `json:"task_id,omitempty"`
	Generation uint64    `json:"generation,omitempty"`
	BlobKeys   []string  `json:"blob_keys,omitempty"`
	CreatedAt  time.Time `json:"created_at,omitempty"` //nolint:tmgocheck // preserve the legacy artifact pin JSON contract for this out-of-scope field
}

// SystemPinHolder returns the deterministic holder of one task's terminal pin.
func SystemPinHolder(taskID string) string {
	return SystemPinHolderPrefix + strings.TrimSpace(taskID)
}

// Validate checks the holder namespace, scope and blob keys without mutating p.
func (p Pin) Validate() error {
	_, err := normalizePin(p)
	return err
}

// PinStore is the shared artifact pin registry used by actors and blob GC.
type PinStore interface {
	Pin(ctx context.Context, pin Pin) error
	Unpin(ctx context.Context, holder string) error
	Get(ctx context.Context, holder string) (Pin, bool, error)
	List(ctx context.Context) ([]Pin, error)
	IsProtected(key string) bool
	ProtectedBlobKeys() map[string]struct{}
}

// MemoryPinStore is an in-process concurrency-safe PinStore.
type MemoryPinStore struct {
	mu    sync.RWMutex
	guard blob.KeyGuard
	pins  map[string]Pin
	refs  map[string]int
}

// NewMemoryPinStore returns an empty in-memory pin registry.
func NewMemoryPinStore() *MemoryPinStore {
	return &MemoryPinStore{
		pins: make(map[string]Pin),
		refs: make(map[string]int),
	}
}

// Pin mounts or replaces the pin for pin.Holder and maintains blob-key refcounts.
func (s *MemoryPinStore) Pin(ctx context.Context, pin Pin) error {
	if s == nil {
		return errors.New("artifact pin store is nil")
	}
	if err := checkPinContext(ctx); err != nil {
		return err
	}
	normalized, err := normalizePin(pin)
	if err != nil {
		return err
	}
	return s.guard.Protect(ctx, normalized.BlobKeys, func() error {
		s.storePin(normalized)
		return nil
	})
}

func (s *MemoryPinStore) storePin(normalized Pin) {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, exists := s.pins[normalized.Holder]
	normalized = resolvePinCreatedAt(normalized, existing, exists)
	if exists {
		s.releaseRefsLocked(existing.BlobKeys)
	}
	s.retainRefsLocked(normalized.BlobKeys)
	s.pins[normalized.Holder] = clonePin(normalized)
}

func resolvePinCreatedAt(normalized, existing Pin, exists bool) Pin {
	if !normalized.CreatedAt.IsZero() {
		normalized.CreatedAt = normalized.CreatedAt.UTC()
		return normalized
	}
	if exists && !existing.CreatedAt.IsZero() {
		normalized.CreatedAt = existing.CreatedAt.UTC()
		return normalized
	}
	normalized.CreatedAt = time.Now().UTC()
	return normalized
}

// KeyGuard exposes the per-key guard shared with blob GC.
func (s *MemoryPinStore) KeyGuard() *blob.KeyGuard {
	if s == nil {
		return nil
	}
	return &s.guard
}

// Unpin removes holder and releases its blob-key references. It is idempotent.
func (s *MemoryPinStore) Unpin(ctx context.Context, holder string) error {
	if s == nil {
		return errors.New("artifact pin store is nil")
	}
	if err := checkPinContext(ctx); err != nil {
		return err
	}
	holder = strings.TrimSpace(holder)
	if holder == "" {
		return errors.New("artifact pin holder is required")
	}
	s.unpinHolder(holder)
	return nil
}

func (s *MemoryPinStore) unpinHolder(holder string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.pins[holder]
	if !ok {
		return
	}
	s.releaseRefsLocked(existing.BlobKeys)
	delete(s.pins, holder)
}

// Get returns the active pin for holder.
func (s *MemoryPinStore) Get(ctx context.Context, holder string) (Pin, bool, error) {
	if s == nil {
		return Pin{}, false, errors.New("artifact pin store is nil")
	}
	if err := checkPinContext(ctx); err != nil {
		return Pin{}, false, err
	}
	s.mu.RLock()
	pin, ok := s.pins[strings.TrimSpace(holder)]
	s.mu.RUnlock()
	if !ok {
		return Pin{}, false, nil
	}
	return clonePin(pin), true, nil
}

// List returns every active pin sorted by holder.
func (s *MemoryPinStore) List(ctx context.Context) ([]Pin, error) {
	if s == nil {
		return nil, errors.New("artifact pin store is nil")
	}
	if err := checkPinContext(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	out := make([]Pin, 0, len(s.pins))
	for _, pin := range s.pins {
		out = append(out, clonePin(pin))
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Holder < out[j].Holder })
	return out, nil
}

// IsProtected reports whether any active pin still references key.
func (s *MemoryPinStore) IsProtected(key string) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.refs[key] > 0
}

// ProtectedBlobKeys returns a snapshot of every blob key referenced by any pin.
func (s *MemoryPinStore) ProtectedBlobKeys() map[string]struct{} {
	out := make(map[string]struct{})
	if s == nil {
		return out
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for key, count := range s.refs {
		if count > 0 {
			out[key] = struct{}{}
		}
	}
	return out
}

func (s *MemoryPinStore) retainRefsLocked(keys []string) {
	for _, key := range keys {
		s.refs[key]++
	}
}

func (s *MemoryPinStore) releaseRefsLocked(keys []string) {
	for _, key := range keys {
		count := s.refs[key] - 1
		if count <= 0 {
			delete(s.refs, key)
			continue
		}
		s.refs[key] = count
	}
}

// FilePinStore is a durable PinStore backed by one atomically replaced JSON file.
type FilePinStore struct {
	path string
	mu   sync.Mutex
	mem  *MemoryPinStore
}

type pinFileDocument struct {
	Version int   `json:"version"`
	Pins    []Pin `json:"pins"`
}

// NewFilePinStore opens or creates a durable pin registry at path.
func NewFilePinStore(path string) (*FilePinStore, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, errors.New("artifact pin file path is required")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return nil, fmt.Errorf("resolve artifact pin path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, fmt.Errorf("create artifact pin directory: %w", err)
	}
	store := &FilePinStore{path: abs, mem: NewMemoryPinStore()}
	if err := store.load(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FilePinStore) load() error {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read artifact pin file %q: %w", s.path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var doc pinFileDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("decode artifact pin file %q: %w", s.path, err)
	}
	if doc.Version != 0 && doc.Version != pinFileVersion {
		return fmt.Errorf("artifact pin file %q has unsupported version %d", s.path, doc.Version)
	}
	for _, pin := range doc.Pins {
		if err := s.mem.Pin(context.Background(), pin); err != nil {
			return fmt.Errorf("artifact pin file %q contains invalid pin: %w", s.path, err)
		}
	}
	return nil
}

// Pin persists the pin atomically.
func (s *FilePinStore) Pin(ctx context.Context, pin Pin) error {
	if s == nil {
		return errors.New("artifact pin store is nil")
	}
	if err := checkPinContext(ctx); err != nil {
		return err
	}
	normalized, err := normalizePin(pin)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mem.KeyGuard().Protect(ctx, normalized.BlobKeys, func() error { //nolint:tmgocheck // Pin mutation must hold s.mu across the key-guard critical section to serialize with concurrent pin/unpin
		return s.pinLocked(ctx, normalized)
	})
}

func (s *FilePinStore) pinLocked(ctx context.Context, normalized Pin) error {
	existing, exists, err := s.mem.Get(ctx, normalized.Holder)
	if err != nil {
		return err
	}
	normalized = resolvePinCreatedAt(normalized, existing, exists)
	pins, err := s.mem.List(ctx)
	if err != nil {
		return err
	}
	if err := s.persistPinsLocked(replacePin(pins, normalized)); err != nil {
		return err
	}
	s.mem.storePin(normalized)
	return nil
}

func replacePin(pins []Pin, normalized Pin) []Pin {
	replaced := false
	candidate := make([]Pin, 0, len(pins)+1)
	for _, existing := range pins {
		if existing.Holder == normalized.Holder {
			candidate = append(candidate, normalized)
			replaced = true
			continue
		}
		candidate = append(candidate, existing)
	}
	if !replaced {
		candidate = append(candidate, normalized)
	}
	return candidate
}

// Unpin removes holder and persists the updated registry atomically.
func (s *FilePinStore) Unpin(ctx context.Context, holder string) error {
	if s == nil {
		return errors.New("artifact pin store is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	holder = strings.TrimSpace(holder)
	_, exists, err := s.mem.Get(ctx, holder)
	if err != nil || !exists {
		return err
	}
	pins, err := s.mem.List(ctx)
	if err != nil {
		return err
	}
	candidate := make([]Pin, 0, len(pins))
	for _, pin := range pins {
		if pin.Holder != holder {
			candidate = append(candidate, pin)
		}
	}
	if err := s.persistPinsLocked(candidate); err != nil {
		return err
	}
	s.mem.unpinHolder(holder)
	return nil
}

// Get returns the active pin for holder.
func (s *FilePinStore) Get(ctx context.Context, holder string) (Pin, bool, error) {
	if s == nil {
		return Pin{}, false, errors.New("artifact pin store is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mem.Get(ctx, holder)
}

// List returns every active pin sorted by holder.
func (s *FilePinStore) List(ctx context.Context) ([]Pin, error) {
	if s == nil {
		return nil, errors.New("artifact pin store is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mem.List(ctx)
}

// IsProtected reports whether any active pin references key.
func (s *FilePinStore) IsProtected(key string) bool {
	if s == nil {
		return false
	}
	return s.mem.IsProtected(key)
}

// ProtectedBlobKeys returns a snapshot of every blob key referenced by any pin.
func (s *FilePinStore) ProtectedBlobKeys() map[string]struct{} {
	if s == nil {
		return map[string]struct{}{}
	}
	return s.mem.ProtectedBlobKeys()
}

// KeyGuard exposes the per-key guard shared with blob GC.
func (s *FilePinStore) KeyGuard() *blob.KeyGuard {
	if s == nil || s.mem == nil {
		return nil
	}
	return s.mem.KeyGuard()
}

func (s *FilePinStore) persistPinsLocked(pins []Pin) error {
	raw, err := json.MarshalIndent(pinFileDocument{Version: pinFileVersion, Pins: pins}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode artifact pin file: %w", err)
	}
	raw = append(raw, '\n')

	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".artifact-pins-*.tmp")
	if err != nil {
		return fmt.Errorf("create artifact pin temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := writePinTempFile(tmp, raw); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("commit artifact pin file %q: %w", s.path, err)
	}
	cleanup = false
	return nil
}

func writePinTempFile(tmp *os.File, raw []byte) error {
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("restrict artifact pin temp file: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write artifact pin temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync artifact pin temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close artifact pin temp file: %w", err)
	}
	return nil
}

func normalizePin(pin Pin) (Pin, error) {
	pin.Holder = strings.TrimSpace(pin.Holder)
	if pin.Holder == "" {
		return Pin{}, errors.New("artifact pin holder is required")
	}
	if len(pin.Holder) > maxPinHolderLength {
		return Pin{}, fmt.Errorf("artifact pin holder exceeds %d characters", maxPinHolderLength)
	}
	for _, r := range pin.Holder {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return Pin{}, fmt.Errorf("artifact pin holder %q contains whitespace or control characters", pin.Holder)
		}
	}
	if err := normalizePinScope(&pin); err != nil {
		return Pin{}, err
	}
	keys, err := normalizePinKeys(pin.BlobKeys)
	if err != nil {
		return Pin{}, err
	}
	pin.BlobKeys = keys
	return pin, nil
}

func normalizePinScope(pin *Pin) error {
	lowerHolder := strings.ToLower(pin.Holder)
	if !strings.HasPrefix(lowerHolder, SystemPinHolderPrefix) {
		if pin.Scope == "" {
			pin.Scope = PinScopeBusiness
		}
		if pin.Scope != PinScopeBusiness {
			return fmt.Errorf("artifact pin scope %q requires a %q holder", PinScopeSystem, SystemPinHolderPrefix)
		}
		return nil
	}
	if !strings.HasPrefix(pin.Holder, SystemPinHolderPrefix) {
		return fmt.Errorf("artifact pin holder %q must use the canonical %q prefix", pin.Holder, SystemPinHolderPrefix)
	}
	taskID := strings.TrimPrefix(pin.Holder, SystemPinHolderPrefix)
	if taskID == "" {
		return errors.New("system artifact pin holder requires a task id")
	}
	if pin.Scope != "" && pin.Scope != PinScopeSystem {
		return fmt.Errorf("artifact pin holder %q requires scope %q", pin.Holder, PinScopeSystem)
	}
	if pin.TaskID != "" && pin.TaskID != taskID {
		return fmt.Errorf("system artifact pin task id %q does not match holder %q", pin.TaskID, pin.Holder)
	}
	pin.Scope = PinScopeSystem
	pin.TaskID = taskID
	return nil
}

func normalizePinKeys(keys []string) ([]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(keys))
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		trimmed := strings.TrimSpace(key)
		if trimmed == "" {
			return nil, errors.New("artifact pin blob key must not be empty")
		}
		if err := blob.ValidateKey(trimmed); err != nil {
			return nil, fmt.Errorf("artifact pin blob key %q: %w", key, err)
		}
		if _, duplicate := seen[trimmed]; duplicate {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out, nil
}

func clonePin(pin Pin) Pin {
	out := pin
	out.BlobKeys = append([]string(nil), pin.BlobKeys...)
	return out
}

func checkPinContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

var _ PinStore = (*MemoryPinStore)(nil)
var _ PinStore = (*FilePinStore)(nil)
