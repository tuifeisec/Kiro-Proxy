package proxy

import (
	"crypto/sha256"
	"sync"
	"time"

	json "github.com/goccy/go-json"
)

const (
	rawResponsesPrepareCacheTTL        = 10 * time.Minute
	rawResponsesPrepareCacheMaxEntries = 64
	rawResponsesPrepareCacheMaxBytes   = 8 << 20
)

type rawResponsesToolCacheKey struct {
	digest [sha256.Size]byte
	chat   bool
}
type rawResponsesToolCacheEntry struct {
	encoded []byte
	changed bool
	expires time.Time
}

var rawResponsesToolCache = struct {
	sync.Mutex
	items map[rawResponsesToolCacheKey]rawResponsesToolCacheEntry
	bytes int
}{items: make(map[rawResponsesToolCacheKey]rawResponsesToolCacheEntry)}

func rawResponsesToolCacheGet(raw []byte, chat bool) ([]byte, bool, bool) {
	key := rawResponsesToolCacheKey{digest: sha256.Sum256(raw), chat: chat}
	rawResponsesToolCache.Lock()
	defer rawResponsesToolCache.Unlock()
	entry, ok := rawResponsesToolCache.items[key]
	if !ok {
		return nil, false, false
	}
	if time.Now().After(entry.expires) {
		delete(rawResponsesToolCache.items, key)
		rawResponsesToolCache.bytes -= len(entry.encoded)
		return nil, false, false
	}
	return entry.encoded, entry.changed, true
}

// Only normalized tool arrays are retained; request roots and unchanged raw
// tool bytes stay owned by the current request.
func rawResponsesToolCachePut(raw, encoded []byte, chat, changed bool) {
	if changed && (len(encoded) == 0 || len(encoded) > rawResponsesPrepareCacheMaxBytes) {
		return
	}
	key := rawResponsesToolCacheKey{digest: sha256.Sum256(raw), chat: chat}
	now := time.Now()
	stored := append([]byte(nil), encoded...)
	rawResponsesToolCache.Lock()
	defer rawResponsesToolCache.Unlock()
	if old, exists := rawResponsesToolCache.items[key]; exists {
		delete(rawResponsesToolCache.items, key)
		rawResponsesToolCache.bytes -= len(old.encoded)
	}
	for oldKey, entry := range rawResponsesToolCache.items {
		if now.After(entry.expires) {
			delete(rawResponsesToolCache.items, oldKey)
			rawResponsesToolCache.bytes -= len(entry.encoded)
		}
	}
	for len(rawResponsesToolCache.items) >= rawResponsesPrepareCacheMaxEntries || rawResponsesToolCache.bytes+len(stored) > rawResponsesPrepareCacheMaxBytes {
		removed := false
		for oldKey, entry := range rawResponsesToolCache.items {
			delete(rawResponsesToolCache.items, oldKey)
			rawResponsesToolCache.bytes -= len(entry.encoded)
			removed = true
			break
		}
		if !removed {
			return
		}
	}
	rawResponsesToolCache.items[key] = rawResponsesToolCacheEntry{encoded: stored, changed: changed, expires: now.Add(rawResponsesPrepareCacheTTL)}
	rawResponsesToolCache.bytes += len(stored)
}

type promptCacheKeyCacheKey struct {
	model           [sha256.Size]byte
	instructions    [sha256.Size]byte
	tools           [sha256.Size]byte
	options         [sha256.Size]byte
	instructionsSet bool
	toolsSet        bool
	optionsSet      bool
}
type promptCacheKeyCacheEntry struct {
	key     string
	expires time.Time
}

var promptCacheKeyCache = struct {
	sync.Mutex
	items map[promptCacheKeyCacheKey]promptCacheKeyCacheEntry
}{items: make(map[promptCacheKeyCacheKey]promptCacheKeyCacheEntry)}

func promptCacheKeyCacheKeyFor(root map[string]json.RawMessage, model string) promptCacheKeyCacheKey {
	key := promptCacheKeyCacheKey{model: sha256.Sum256([]byte(model))}
	if raw, ok := root["instructions"]; ok {
		key.instructionsSet = true
		key.instructions = sha256.Sum256(raw)
	}
	if raw, ok := root["tools"]; ok {
		key.toolsSet = true
		key.tools = sha256.Sum256(raw)
	}
	if raw, ok := root["prompt_cache_options"]; ok {
		key.optionsSet = true
		key.options = sha256.Sum256(raw)
	}
	return key
}
func promptCacheKeyCacheGet(key promptCacheKeyCacheKey) (string, bool) {
	promptCacheKeyCache.Lock()
	defer promptCacheKeyCache.Unlock()
	entry, ok := promptCacheKeyCache.items[key]
	if !ok {
		return "", false
	}
	if time.Now().After(entry.expires) {
		delete(promptCacheKeyCache.items, key)
		return "", false
	}
	return entry.key, true
}
func promptCacheKeyCachePut(key promptCacheKeyCacheKey, value string) {
	now := time.Now()
	promptCacheKeyCache.Lock()
	defer promptCacheKeyCache.Unlock()
	for oldKey, entry := range promptCacheKeyCache.items {
		if now.After(entry.expires) {
			delete(promptCacheKeyCache.items, oldKey)
		}
	}
	if _, exists := promptCacheKeyCache.items[key]; !exists && len(promptCacheKeyCache.items) >= 128 {
		for oldKey := range promptCacheKeyCache.items {
			delete(promptCacheKeyCache.items, oldKey)
			break
		}
	}
	promptCacheKeyCache.items[key] = promptCacheKeyCacheEntry{key: value, expires: now.Add(rawResponsesPrepareCacheTTL)}
}
