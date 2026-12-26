package thinkingproxy

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
)

const (
	cacheVersion           = 1
	maxCacheTurns          = 512
	maxCacheBytes          = 32 << 20
	cacheDirName           = "thinkingproxy"
	maxModelReasoningItems = 16
)

type cacheTurn struct {
	Protocol string            `json:"protocol"`
	Model    string            `json:"model,omitempty"`
	CallIDs  []string          `json:"call_ids,omitempty"`
	Blocks   []json.RawMessage `json:"blocks,omitempty"`
	Negative bool              `json:"negative,omitempty"`
	seq      uint64
}

type modelCacheState struct {
	Protocol         string            `json:"protocol"`
	Model            string            `json:"model"`
	ObservedThinking bool              `json:"observed_thinking,omitempty"`
	ReasoningItems   []json.RawMessage `json:"reasoning_items,omitempty"`
	seq              uint64
}

type persistedCache struct {
	Version int                `json:"version"`
	Turns   []*cacheTurn       `json:"turns,omitempty"`
	Models  []*modelCacheState `json:"models,omitempty"`
}

type sessionCache struct {
	mu            sync.RWMutex
	persistMu     sync.Mutex
	afterSnapshot func()
	rootDir       string
	fileName      string
	turns         []*cacheTurn
	models        []*modelCacheState
	seq           uint64
}

func newSessionCache(rootDir, sessionID string) *sessionCache {
	cache := &sessionCache{}
	trimmedDir := strings.TrimSpace(rootDir)
	trimmedID := strings.TrimSpace(sessionID)
	if trimmedDir != "" && trimmedID != "" {
		cache.rootDir = strings.Clone(trimmedDir)
		cache.fileName = cacheFileName(trimmedID)
	}
	cache.load()
	return cache
}

func cacheFileName(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return hex.EncodeToString(sum[:]) + ".json"
}

func (c *sessionCache) rememberTurn(protocol, model string, callIDs []string, blocks []json.RawMessage, negative bool) {
	ids := normalizeCallIDs(callIDs)
	if len(ids) == 0 {
		return
	}
	cloned := cloneRawBlocks(blocks)
	if negative {
		cloned = nil
	}
	protocol = strings.TrimSpace(protocol)
	model = strings.TrimSpace(model)
	turn := &cacheTurn{
		Protocol: strings.Clone(protocol),
		Model:    strings.Clone(model),
		CallIDs:  ids,
		Blocks:   cloned,
		Negative: negative,
	}
	if turnBytes(turn) > maxCacheBytes {
		return
	}
	c.mu.Lock()
	c.seq++
	turn.seq = c.seq
	c.removeConflictingTurnsLocked(turn)
	c.turns = append(c.turns, turn)
	if len(turn.Blocks) > 0 {
		c.setModelObservedLocked(turn.Protocol, turn.Model)
	}
	c.evictLocked()
	c.mu.Unlock()
	c.save()
}

func (c *sessionCache) removeConflictingTurnsLocked(incoming *cacheTurn) {
	conflicts := make(map[string]struct{}, len(incoming.CallIDs))
	for _, id := range incoming.CallIDs {
		conflicts[id] = struct{}{}
	}
	filtered := make([]*cacheTurn, 0, len(c.turns))
	for _, existing := range c.turns {
		if existing.Protocol == incoming.Protocol && existing.Model == incoming.Model && hasAnyCallID(existing.CallIDs, conflicts) {
			continue
		}
		filtered = append(filtered, existing)
	}
	c.turns = filtered
}

func hasAnyCallID(callIDs []string, set map[string]struct{}) bool {
	for _, id := range callIDs {
		if _, ok := set[id]; ok {
			return true
		}
	}
	return false
}

func normalizeCallIDs(callIDs []string) []string {
	seen := make(map[string]struct{}, len(callIDs))
	out := make([]string, 0, len(callIDs))
	for _, raw := range callIDs {
		id := strings.Clone(strings.TrimSpace(raw))
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func cloneRawBlocks(blocks []json.RawMessage) []json.RawMessage {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]json.RawMessage, len(blocks))
	for i, block := range blocks {
		out[i] = cloneRaw(block)
	}
	return out
}

func (c *sessionCache) setModelObserved(protocol, model string) {
	c.mu.Lock()
	c.setModelObservedLocked(protocol, model)
	c.evictLocked()
	c.mu.Unlock()
	c.save()
}

func (c *sessionCache) setModelObservedLocked(protocol, model string) {
	protocol = strings.TrimSpace(protocol)
	model = strings.TrimSpace(model)
	for _, state := range c.models {
		if state.Protocol == protocol && state.Model == model {
			state.ObservedThinking = true
			return
		}
	}
	c.seq++
	c.models = append(c.models, &modelCacheState{
		Protocol:         strings.Clone(protocol),
		Model:            strings.Clone(model),
		ObservedThinking: true,
		seq:              c.seq,
	})
}

func (c *sessionCache) rememberModelReasoning(protocol, model string, items []json.RawMessage) {
	if len(items) == 0 {
		return
	}
	model = strings.TrimSpace(model)
	c.mu.Lock()
	state := c.findOrCreateModelLocked(protocol, model)
	state.ObservedThinking = true
	for _, item := range items {
		appendUniqueModelItem(state, cloneRaw(item))
	}
	c.evictLocked()
	c.mu.Unlock()
	c.save()
}

func (c *sessionCache) findOrCreateModelLocked(protocol, model string) *modelCacheState {
	protocol = strings.TrimSpace(protocol)
	model = strings.TrimSpace(model)
	for _, state := range c.models {
		if state.Protocol == protocol && state.Model == model {
			return state
		}
	}
	c.seq++
	state := &modelCacheState{
		Protocol: strings.Clone(protocol),
		Model:    strings.Clone(model),
		seq:      c.seq,
	}
	c.models = append(c.models, state)
	return state
}

func appendUniqueModelItem(state *modelCacheState, item json.RawMessage) {
	for _, existing := range state.ReasoningItems {
		if string(existing) == string(item) {
			return
		}
	}
	state.ReasoningItems = append(state.ReasoningItems, item)
	if len(state.ReasoningItems) > maxModelReasoningItems {
		start := len(state.ReasoningItems) - maxModelReasoningItems
		state.ReasoningItems = append([]json.RawMessage(nil), state.ReasoningItems[start:]...)
	}
}

func (c *sessionCache) lookupTurn(protocol, callID string) (*cacheTurn, bool) {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return nil, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for i := len(c.turns) - 1; i >= 0; i-- {
		turn := c.turns[i]
		if turn.Protocol != protocol || !containsString(turn.CallIDs, callID) {
			continue
		}
		return cloneTurn(turn), true
	}
	return nil, false
}

func (c *sessionCache) lookupTurnForModel(protocol, model, callID string) (*cacheTurn, bool) {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return nil, false
	}
	model = strings.TrimSpace(model)
	c.mu.RLock()
	defer c.mu.RUnlock()
	for i := len(c.turns) - 1; i >= 0; i-- {
		turn := c.turns[i]
		if turn.Protocol != protocol || turn.Model != model || !containsString(turn.CallIDs, callID) {
			continue
		}
		return cloneTurn(turn), true
	}
	return nil, false
}

func cloneTurn(turn *cacheTurn) *cacheTurn {
	if turn == nil {
		return nil
	}
	clone := *turn
	clone.CallIDs = append([]string(nil), turn.CallIDs...)
	clone.Blocks = cloneRawBlocks(turn.Blocks)
	return &clone
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func (c *sessionCache) hasObservedThinking(protocol, model string) bool {
	model = strings.TrimSpace(model)
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, state := range c.models {
		if state.Protocol == protocol && state.Model == model && state.ObservedThinking {
			return true
		}
	}
	for _, turn := range c.turns {
		if turn.Protocol == protocol && turn.Model == model && len(turn.Blocks) > 0 {
			return true
		}
	}
	return false
}

func (c *sessionCache) modelReasoning(protocol, model string) []json.RawMessage {
	model = strings.TrimSpace(model)
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []json.RawMessage
	for i := len(c.models) - 1; i >= 0; i-- {
		state := c.models[i]
		if state.Protocol != protocol || state.Model != model {
			continue
		}
		for j := len(state.ReasoningItems) - 1; j >= 0; j-- {
			out = append(out, cloneRaw(state.ReasoningItems[j]))
		}
	}
	return out
}

func (c *sessionCache) evictLocked() {
	for len(c.turns) > maxCacheTurns {
		c.dropOldestTurnLocked()
	}
	for c.totalBytesLocked() > maxCacheBytes && len(c.turns) > 0 {
		c.dropOldestTurnLocked()
	}
	for c.totalBytesLocked() > maxCacheBytes && len(c.models) > 0 {
		c.trimOldestModelLocked()
	}
}

func (c *sessionCache) dropOldestTurnLocked() {
	if len(c.turns) == 0 {
		return
	}
	c.turns[0] = nil
	c.turns = c.turns[1:]
	if len(c.turns) == 0 {
		c.turns = nil
	}
}

func (c *sessionCache) trimOldestModelLocked() {
	for _, state := range c.models {
		if len(state.ReasoningItems) == 0 {
			continue
		}
		state.ReasoningItems[0] = nil
		state.ReasoningItems = state.ReasoningItems[1:]
		if len(state.ReasoningItems) == 0 {
			state.ReasoningItems = nil
		}
		return
	}
	if len(c.models) == 0 {
		return
	}
	c.models[0] = nil
	c.models = c.models[1:]
	if len(c.models) == 0 {
		c.models = nil
	}
}

func (c *sessionCache) totalBytesLocked() int64 {
	var total int64
	for _, turn := range c.turns {
		total += turnBytes(turn)
	}
	for _, state := range c.models {
		total += modelBytes(state)
	}
	return total
}

func turnBytes(turn *cacheTurn) int64 {
	total := int64(64 + len(turn.Protocol) + len(turn.Model))
	for _, id := range turn.CallIDs {
		total += int64(len(id)) + 16
	}
	for _, block := range turn.Blocks {
		total += int64(len(block)) + 16
	}
	return total
}

func modelBytes(state *modelCacheState) int64 {
	total := int64(64 + len(state.Protocol) + len(state.Model))
	for _, item := range state.ReasoningItems {
		total += int64(len(item)) + 16
	}
	return total
}

func (c *sessionCache) snapshot() persistedCache {
	c.mu.RLock()
	defer c.mu.RUnlock()
	snapshot := persistedCache{Version: cacheVersion}
	for _, turn := range c.turns {
		cloned := *turn
		cloned.CallIDs = append([]string(nil), turn.CallIDs...)
		cloned.Blocks = append([]json.RawMessage(nil), turn.Blocks...)
		snapshot.Turns = append(snapshot.Turns, &cloned)
	}
	for _, state := range c.models {
		cloned := *state
		cloned.ReasoningItems = append([]json.RawMessage(nil), state.ReasoningItems...)
		snapshot.Models = append(snapshot.Models, &cloned)
	}
	return snapshot
}

func (c *sessionCache) save() {
	if c.rootDir == "" || c.fileName == "" {
		return
	}
	c.persistMu.Lock()
	defer c.persistMu.Unlock()
	snap := c.snapshot()
	if c.afterSnapshot != nil {
		c.afterSnapshot()
	}
	data, err := json.Marshal(snap)
	if err != nil || len(data) > maxCacheBytes {
		return
	}
	_ = writeCacheFile(c.rootDir, c.fileName, data)
}

func (c *sessionCache) load() {
	if c.rootDir == "" || c.fileName == "" {
		return
	}
	data, ok := readCacheFile(c.rootDir, c.fileName)
	if !ok {
		return
	}
	var persisted persistedCache
	if err := json.Unmarshal(data, &persisted); err != nil || persisted.Version != cacheVersion {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, turn := range persisted.Turns {
		if turn == nil {
			continue
		}
		c.seq++
		turn.seq = c.seq
		c.turns = append(c.turns, turn)
	}
	for _, state := range persisted.Models {
		if state == nil {
			continue
		}
		c.seq++
		state.seq = c.seq
		c.models = append(c.models, state)
	}
	c.evictLocked()
}

func openCacheRoot(rootDir string, create bool) (*os.Root, bool) {
	info, err := os.Lstat(rootDir)
	if errors.Is(err, os.ErrNotExist) && create {
		if mkErr := os.MkdirAll(rootDir, 0o700); mkErr != nil {
			return nil, false
		}
		info, err = os.Lstat(rootDir)
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, false
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, false
	}
	return root, true
}

func ensureCacheDir(root *os.Root, create bool) bool {
	info, err := root.Lstat(cacheDirName)
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return false
		}
		if mkErr := root.Mkdir(cacheDirName, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return false
		}
		info, err = root.Lstat(cacheDirName)
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	if info.Mode().Perm() != 0o700 {
		if chmodErr := root.Chmod(cacheDirName, 0o700); chmodErr != nil {
			return false
		}
		info, err = root.Lstat(cacheDirName)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != 0o700 {
			return false
		}
	}
	return true
}

func readCacheFile(rootDir, fileName string) ([]byte, bool) {
	root, ok := openCacheRoot(rootDir, false)
	if !ok {
		return nil, false
	}
	defer func() { _ = root.Close() }()
	if !ensureCacheDir(root, false) {
		return nil, false
	}
	cachePath := cacheDirName + "/" + fileName
	info, err := root.Lstat(cachePath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, false
	}
	file, err := root.Open(cachePath)
	if err != nil {
		return nil, false
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxCacheBytes+1))
	if err != nil || len(data) > maxCacheBytes {
		return nil, false
	}
	return data, true
}

func writeCacheFile(rootDir, fileName string, data []byte) error {
	root, ok := openCacheRoot(rootDir, true)
	if !ok {
		return errors.New("thinkingproxy: cache root unavailable")
	}
	defer func() { _ = root.Close() }()
	if !ensureCacheDir(root, true) {
		return errors.New("thinkingproxy: cache directory unavailable")
	}
	cachePath := cacheDirName + "/" + fileName
	for attempt := 0; attempt < 5; attempt++ {
		tempName := cacheDirName + "/" + fmt.Sprintf(".%s.%s.tmp", fileName, randomHex(6))
		if err := writeTempAndRename(root, tempName, cachePath, data); err == nil {
			return nil
		}
	}
	return errors.New("thinkingproxy: unable to persist cache")
}

func writeTempAndRename(root *os.Root, tempName, fileName string, data []byte) error {
	file, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tempName)
		}
	}()
	if err := writeAll(file, data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := root.Rename(tempName, fileName); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func writeAll(file *os.File, data []byte) error {
	for len(data) > 0 {
		written, err := file.Write(data)
		if err != nil {
			return err
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		data = data[written:]
	}
	return nil
}

func randomHex(byteCount int) string {
	if byteCount <= 0 {
		return ""
	}
	const maxRandomHexBytes = 64
	raw := make([]byte, min(byteCount, maxRandomHexBytes))
	if _, err := rand.Read(raw); err != nil {
		return fmt.Sprintf("%x", os.Getpid())
	}
	return hex.EncodeToString(raw)
}
