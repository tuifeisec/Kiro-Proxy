package proxy

import (
	"bytes"
	"crypto/sha256"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	json "github.com/goccy/go-json"
)

func TestIssue5ChatUsageExactFieldSemantics(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		want         int
		zero         bool
	}{
		{"missing", `"choices":[{"delta":{},"finish_reason":"stop"}]`, 0, false},
		{"uppercase ignored", `"choices":[{"delta":{},"finish_reason":"stop"}],"Usage":{"prompt_tokens":9}`, 0, false},
		{"duplicate differing case", `"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7},"Usage":{"prompt_tokens":9}`, 7, false},
		{"escaped exact key", `"choices":[{"delta":{},"finish_reason":"stop"}],"\u0075sage":{"prompt_tokens":11}`, 11, false},
		{"zero", `"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0}`, 0, true},
		{"null usage", `"choices":[{"delta":{},"finish_reason":"stop"}],"usage":null`, 0, false},
		{"malformed usage", `"choices":[{"delta":{},"finish_reason":"stop"}],"usage":"bad"`, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			got, err := copyChatStreamAsResponses(rec, strings.NewReader("data: {"+tc.fields+"}\n\n"))
			if err != nil || got.InputTokens != tc.want || got.ExplicitZero != tc.zero {
				t.Fatalf("usage=%+v err=%v", got, err)
			}
		})
	}
}

func TestIssue5ToolCacheBoundariesAndOwnership(t *testing.T) {
	raw := []byte(`[{"type":"function","name":"lookup"}]`)
	rawResponsesToolCachePut(raw, nil, false, false)
	encoded, changed, ok := rawResponsesToolCacheGet(raw, false)
	if !ok || changed || encoded != nil {
		t.Fatalf("unchanged cache hit = %q %v %v", encoded, changed, ok)
	}
	if _, _, ok := rawResponsesToolCacheGet(raw, true); ok {
		t.Fatal("chat reused Responses cache")
	}
	rawResponsesToolCachePut(raw, []byte("normalized"), false, true)
	rawResponsesToolCache.Lock()
	key := rawResponsesToolCacheKey{digest: sha256.Sum256(raw)}
	entry := rawResponsesToolCache.items[key]
	entry.expires = time.Now().Add(-time.Minute)
	rawResponsesToolCache.items[key] = entry
	rawResponsesToolCache.Unlock()
	rawResponsesToolCachePut(raw, []byte("new"), false, true)
	rawResponsesToolCache.Lock()
	total := 0
	for _, item := range rawResponsesToolCache.items {
		total += len(item.encoded)
	}
	actual := rawResponsesToolCache.bytes
	rawResponsesToolCache.Unlock()
	if actual != total || actual > rawResponsesPrepareCacheMaxBytes {
		t.Fatalf("cache bytes = %d actual = %d", actual, total)
	}
	if _, _, ok := rawResponsesToolCacheGet(raw, false); !ok {
		t.Fatal("replaced entry missing")
	}
	huge := make([]byte, rawResponsesPrepareCacheMaxBytes+1)
	rawResponsesToolCachePut([]byte("oversized"), huge, false, true)
	if _, _, ok := rawResponsesToolCacheGet([]byte("oversized"), false); ok {
		t.Fatal("oversized entry cached")
	}
}

func TestIssue5ToolCacheConcurrentAndImmutable(t *testing.T) {
	raw := json.RawMessage(`[{"type":"function","name":"run_workflow","parameters":{"type":"object","properties":{"label":{"type":"string","pattern":"^[^\\p{Cc}\\p{Zl}\\p{Zp}\"]*$"}}}}]`)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				root := map[string]json.RawMessage{"tools": raw}
				changed, err := normalizeRawResponsesToolParametersRoot(root, false)
				if err != nil || !changed {
					t.Errorf("changed=%v err=%v", changed, err)
					return
				}
				root["tools"][0] = 'x'
			}
		}()
	}
	wg.Wait()
	root := map[string]json.RawMessage{"tools": raw}
	changed, err := normalizeRawResponsesToolParametersRoot(root, false)
	if err != nil || !changed || !bytes.HasPrefix(root["tools"], []byte("[")) {
		t.Fatalf("changed=%v tools=%s err=%v", changed, root["tools"], err)
	}
}

func TestIssue5PromptCacheExpiryAndInvalidInput(t *testing.T) {
	root := map[string]json.RawMessage{"instructions": json.RawMessage(`"private"`), "tools": json.RawMessage(`[{"n":9007199254740993}]`)}
	key, changed, err := ensureResponsesPromptCacheKeyRoot(root, "MODEL")
	if err != nil || !changed || key == "" {
		t.Fatalf("key=%q changed=%v err=%v", key, changed, err)
	}
	digest := promptCacheKeyCacheKeyFor(root, "model")
	promptCacheKeyCache.Lock()
	item := promptCacheKeyCache.items[digest]
	item.expires = time.Now().Add(-time.Minute)
	promptCacheKeyCache.items[digest] = item
	promptCacheKeyCache.Unlock()
	if _, ok := promptCacheKeyCacheGet(digest); ok {
		t.Fatal("expired key returned")
	}
	delete(root, "prompt_cache_key")
	again, _, err := ensureResponsesPromptCacheKeyRoot(root, "model")
	if err != nil || again != key {
		t.Fatalf("expired key changed: %q vs %q, %v", key, again, err)
	}
	for i := 0; i < 2; i++ {
		invalid := map[string]json.RawMessage{"tools": json.RawMessage(`[{`)}
		if _, _, err := ensureResponsesPromptCacheKeyRoot(invalid, "model"); err == nil {
			t.Fatal("invalid JSON accepted")
		}
	}
}

func TestIssue5ChatUsageKeyScanner(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want chatUsageKeyKind
	}{
		{"missing", `{"choices":[]}`, chatUsageKeyMissing},
		{"exact nested", `{"choices":[{"delta":{}}],"usage":{"prompt_tokens":1}}`, chatUsageKeyExact},
		{"exact null", `{"choices":[],"usage":null}`, chatUsageKeyExact},
		{"uppercase", `{"choices":[],"Usage":{"prompt_tokens":1}}`, chatUsageKeyUnsafe},
		{"uppercase all", `{"choices":[],"USAGE":null}`, chatUsageKeyUnsafe},
		{"unicode folding duplicate", `{"usage":{},"uſage":{"prompt_tokens":1}}`, chatUsageKeyUnsafe},
		{"duplicate exact", `{"choices":[],"usage":{},"usage":{"prompt_tokens":1}}`, chatUsageKeyUnsafe},
		{"escaped key", "{\"choices\":[],\"\\u0075sage\":{}}", chatUsageKeyUnsafe},
		{"escaped unrelated key", "{\"choices\":[],\"\\u0061bc\":{}}", chatUsageKeyUnsafe},
		{"usage in value", `{"choices":[{"delta":{"content":"usage:"}}]}`, chatUsageKeyMissing},
		{"malformed string", `{"usage":`, chatUsageKeyUnsafe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := scanChatUsageKey([]byte(tc.body)); got != tc.want {
				t.Fatalf("scanChatUsageKey = %v, want %v", got, tc.want)
			}
		})
	}
}
