package thinkingproxy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
)

const (
	apiResponses = "responses"
	apiAnthropic = "anthropic"

	maxCacheEntries   = 512
	maxCacheBytes     = 32 << 20
	maxCacheDiskBytes = maxCacheBytes + (4 << 20)
)

type cacheEntry struct {
	API       string            `json:"api"`
	Model     string            `json:"model"`
	CallIDs   []string          `json:"call_ids,omitempty"`
	Reasoning []json.RawMessage `json:"reasoning,omitempty"`
	Thinking  []json.RawMessage `json:"thinking,omitempty"`
	Negative  bool              `json:"negative,omitempty"`

	size int
}

type persistedSessionCache struct {
	Version int          `json:"version"`
	Entries []cacheEntry `json:"entries"`
}

type sessionCache struct {
	mu        sync.RWMutex
	storeDir  string
	sessionID string
	entries   []cacheEntry
	total     int
}

func newSessionCache(storeDir, sessionID string) *sessionCache {
	cache := &sessionCache{
		storeDir:  strings.TrimSpace(storeDir),
		sessionID: sessionID,
	}
	if cache.storeDir != "" {
		cache.load()
	}
	return cache
}

func cacheEntrySize(entry cacheEntry) int {
	size := 80 + len(entry.API) + len(entry.Model)
	for _, id := range entry.CallIDs {
		size += len(id) + 8
	}
	for _, raw := range entry.Reasoning {
		size += len(raw) + 2
	}
	for _, raw := range entry.Thinking {
		size += len(raw) + 2
	}
	return size
}

func (c *sessionCache) addEntry(entry cacheEntry) {
	entry.CallIDs = dedupStrings(entry.CallIDs)
	entry.size = cacheEntrySize(entry)
	if entry.size <= 0 || entry.size > maxCacheBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeOverlapsLocked(entry)
	c.entries = append(c.entries, entry)
	c.total += entry.size
	c.evictLocked()
}

func (c *sessionCache) removeOverlapsLocked(entry cacheEntry) {
	if len(entry.CallIDs) == 0 {
		return
	}
	kept := c.entries[:0]
	for _, existing := range c.entries {
		if existing.API == entry.API && existing.Model == entry.Model && sharesCallID(existing.CallIDs, entry.CallIDs) {
			c.total -= existing.size
			continue
		}
		kept = append(kept, existing)
	}
	c.entries = kept
}

func (c *sessionCache) evictLocked() {
	for len(c.entries) > maxCacheEntries || c.total > maxCacheBytes {
		if len(c.entries) == 0 {
			c.total = 0
			return
		}
		c.total -= c.entries[0].size
		c.entries = append(c.entries[:0], c.entries[1:]...)
	}
	if c.total < 0 {
		c.total = 0
	}
}

func (c *sessionCache) addResponses(model string, callIDs []string, reasoning []json.RawMessage) {
	callIDs = dedupStrings(callIDs)
	if len(reasoning) == 0 && len(callIDs) == 0 {
		return
	}
	entry := cacheEntry{API: apiResponses, Model: model, CallIDs: callIDs}
	if len(reasoning) == 0 {
		entry.Negative = true
	} else {
		entry.Reasoning = dedupRawMessages(reasoning)
	}
	c.addEntry(entry)
}

func (c *sessionCache) addAnthropic(model string, callIDs []string, thinking []json.RawMessage) {
	callIDs = dedupStrings(callIDs)
	if len(thinking) == 0 && len(callIDs) == 0 {
		return
	}
	entry := cacheEntry{API: apiAnthropic, Model: model, CallIDs: callIDs}
	if len(thinking) == 0 {
		entry.Negative = true
	} else {
		entry.Thinking = dedupRawMessages(thinking)
	}
	c.addEntry(entry)
}

func (c *sessionCache) lookupResponses(model, callID string) ([]json.RawMessage, bool, bool) {
	if callID == "" {
		return nil, false, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for i := len(c.entries) - 1; i >= 0; i-- {
		entry := c.entries[i]
		if entry.API != apiResponses || entry.Model != model || !containsString(entry.CallIDs, callID) {
			continue
		}
		if entry.Negative {
			return nil, true, true
		}
		if len(entry.Reasoning) > 0 {
			return cloneRawMessages(entry.Reasoning), false, true
		}
		return nil, true, true
	}
	return nil, false, false
}

func (c *sessionCache) lookupAnthropic(model, callID string) ([]json.RawMessage, bool, bool) {
	if callID == "" {
		return nil, false, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for i := len(c.entries) - 1; i >= 0; i-- {
		entry := c.entries[i]
		if entry.API != apiAnthropic || entry.Model != model || !containsString(entry.CallIDs, callID) {
			continue
		}
		if entry.Negative {
			return nil, true, true
		}
		if len(entry.Thinking) > 0 {
			return cloneRawMessages(entry.Thinking), false, true
		}
		return nil, true, true
	}
	return nil, false, false
}

func (c *sessionCache) hasNegative(api, model string, callIDs []string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for i := len(c.entries) - 1; i >= 0; i-- {
		entry := c.entries[i]
		if entry.API != api || entry.Model != model || !entry.Negative {
			continue
		}
		if sharesCallID(entry.CallIDs, callIDs) {
			return true
		}
	}
	return false
}

func (c *sessionCache) hasEntry(api, model string, callIDs []string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for i := len(c.entries) - 1; i >= 0; i-- {
		entry := c.entries[i]
		if entry.API != api || entry.Model != model {
			continue
		}
		if sharesCallID(entry.CallIDs, callIDs) {
			return true
		}
	}
	return false
}

func (c *sessionCache) hasObserved(api, model string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for i := len(c.entries) - 1; i >= 0; i-- {
		entry := c.entries[i]
		if entry.API != api || entry.Model != model || entry.Negative {
			continue
		}
		if len(entry.Reasoning) > 0 || len(entry.Thinking) > 0 {
			return true
		}
	}
	return false
}

func (c *sessionCache) fallbackResponsesReasoning(model string) (json.RawMessage, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for i := len(c.entries) - 1; i >= 0; i-- {
		entry := c.entries[i]
		if entry.API != apiResponses || entry.Model != model || entry.Negative {
			continue
		}
		for j := len(entry.Reasoning) - 1; j >= 0; j-- {
			if reasoningHasPlainText(entry.Reasoning[j]) {
				return append(json.RawMessage(nil), entry.Reasoning[j]...), true
			}
		}
	}
	return nil, false
}

func (c *sessionCache) snapshot() []cacheEntry {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]cacheEntry, len(c.entries))
	copy(out, c.entries)
	return out
}

func (c *sessionCache) cacheFilePath() (string, bool) {
	if c.storeDir == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(c.sessionID))
	return hex.EncodeToString(sum[:]) + ".json", true
}

func (c *sessionCache) persist() {
	entries := c.snapshot()
	if len(entries) == 0 {
		return
	}
	name, ok := c.cacheFilePath()
	if !ok {
		return
	}
	data, err := json.Marshal(persistedSessionCache{Version: 1, Entries: entries})
	if err != nil || len(data) > maxCacheDiskBytes {
		return
	}
	_ = writeCacheFile(c.storeDir, name, data)
}

func (c *sessionCache) load() {
	name, ok := c.cacheFilePath()
	if !ok {
		return
	}
	data, err := readCacheFile(c.storeDir, name)
	if err != nil || len(data) == 0 || len(data) > maxCacheDiskBytes {
		return
	}
	var persisted persistedSessionCache
	if err := json.Unmarshal(data, &persisted); err != nil {
		return
	}
	for _, entry := range persisted.Entries {
		if entry.API != apiResponses && entry.API != apiAnthropic {
			continue
		}
		entry.size = cacheEntrySize(entry)
		if entry.size > maxCacheBytes {
			continue
		}
		c.mu.Lock()
		c.removeOverlapsLocked(entry)
		c.entries = append(c.entries, entry)
		c.total += entry.size
		c.evictLocked()
		c.mu.Unlock()
	}
}

func openCacheRoot(storeDir string, create bool) (*os.Root, *os.Root, error) {
	if create {
		if err := os.MkdirAll(storeDir, 0o700); err != nil {
			return nil, nil, err
		}
	}
	root, err := os.OpenRoot(storeDir)
	if err != nil {
		return nil, nil, err
	}
	info, lstatErr := root.Lstat("thinkingproxy")
	switch {
	case lstatErr == nil:
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			_ = root.Close()
			return nil, nil, errors.New("thinkingproxy cache path is not a real directory")
		}
		if create {
			if err := root.Chmod("thinkingproxy", 0o700); err != nil {
				_ = root.Close()
				return nil, nil, err
			}
		}
	case errors.Is(lstatErr, os.ErrNotExist):
		if !create {
			_ = root.Close()
			return nil, nil, os.ErrNotExist
		}
		if err := root.Mkdir("thinkingproxy", 0o700); err != nil {
			_ = root.Close()
			return nil, nil, err
		}
	default:
		_ = root.Close()
		return nil, nil, lstatErr
	}
	sub, err := root.OpenRoot("thinkingproxy")
	if err != nil {
		_ = root.Close()
		return nil, nil, err
	}
	return root, sub, nil
}

func readCacheFile(storeDir, name string) ([]byte, error) {
	root, sub, err := openCacheRoot(storeDir, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	defer func() { _ = sub.Close() }()
	info, err := sub.Lstat(name)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errors.New("cache file is not regular")
	}
	file, err := sub.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxCacheDiskBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCacheDiskBytes {
		return nil, errors.New("cache file exceeds limit")
	}
	return data, nil
}

func writeCacheFile(storeDir, name string, data []byte) error {
	root, sub, err := openCacheRoot(storeDir, true)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	defer func() { _ = sub.Close() }()
	if info, err := sub.Lstat(name); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("cache target is not a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	token, err := randomToken()
	if err != nil {
		return err
	}
	tmpName := name + ".tmp-" + token
	file, err := sub.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		_ = sub.Remove(tmpName)
		return err
	}
	if err := file.Close(); err != nil {
		_ = sub.Remove(tmpName)
		return err
	}
	if err := sub.Chmod(tmpName, 0o600); err != nil {
		_ = sub.Remove(tmpName)
		return err
	}
	if err := sub.Rename(tmpName, name); err != nil {
		_ = sub.Remove(tmpName)
		return err
	}
	return nil
}

func dedupStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func dedupRawMessages(items []json.RawMessage) []json.RawMessage {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		key := string(item)
		if len(item) == 0 {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, item)
	}
	return out
}

func cloneRawMessages(items []json.RawMessage) []json.RawMessage {
	if len(items) == 0 {
		return nil
	}
	out := make([]json.RawMessage, len(items))
	for i, item := range items {
		out[i] = append(json.RawMessage(nil), item...)
	}
	return out
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func sharesCallID(a, b []string) bool {
	for _, left := range a {
		for _, right := range b {
			if left != "" && left == right {
				return true
			}
		}
	}
	return false
}
