package converter

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	json "github.com/goccy/go-json"
)

func perfResponseTools() []json.RawMessage {
	var raw []json.RawMessage
	for i := 0; i < 50; i++ {
		raw = append(raw, json.RawMessage(fmt.Sprintf(`{"toolSpecification":{"name":"tool_%d","description":%q,"inputSchema":{"json":{"type":"object","properties":{"n":{"type":"number","default":9007199254740993}}}}}}`, i, strings.Repeat("description ", 80))))
	}
	return raw
}

func TestResponsesToolCacheFastRepeatedRaw(t *testing.T) {
	raw := perfResponseTools()
	c := &ToolCache{}
	c.GetOpenAIResponsesWithHash(raw)
	allocs := testing.AllocsPerRun(10, func() { c.GetOpenAIResponsesWithHash(raw) })
	if allocs > 20 {
		t.Fatalf("warm exact input still allocates %.0f times", allocs)
	}
}

func TestResponsesToolCacheFastKeyEviction(t *testing.T) {
	now := time.Unix(0, 0)
	c := &ToolCache{maxItems: 1, now: func() time.Time { return now }}
	a := []json.RawMessage{json.RawMessage(`{"toolSpecification":{"name":"a"}}`)}
	b := []json.RawMessage{json.RawMessage(`{"toolSpecification":{"name":"b"}}`)}
	c.GetOpenAIResponsesWithHash(a)
	now = now.Add(time.Second)
	c.GetOpenAIResponsesWithHash(b)
	before := c.Snapshot()
	c.GetOpenAIResponsesWithHash(a)
	if after := c.Snapshot(); after.Misses != before.Misses+1 || after.Entries != 1 {
		t.Fatalf("evicted entry reused: before=%+v after=%+v", before, after)
	}
	now = now.Add(toolCacheTTL)
	before = c.Snapshot()
	c.GetOpenAIResponsesWithHash(a)
	if after := c.Snapshot(); after.Misses != before.Misses+1 {
		t.Fatalf("expired entry reused: before=%+v after=%+v", before, after)
	}
}

func BenchmarkResponsesToolCacheWarmExact(b *testing.B) {
	raw := perfResponseTools()
	c := &ToolCache{}
	c.GetOpenAIResponsesWithHash(raw)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.GetOpenAIResponsesWithHash(raw)
	}
}

func TestResponsesToolCacheEquivalentVariantsStayBounded(t *testing.T) {
	c := &ToolCache{maxItems: 1, maxBytes: 8192}
	for i := 0; i < 100; i++ {
		raw := []json.RawMessage{json.RawMessage(strings.Repeat(" ", i) + `{"toolSpecification":{"name":"same"}}`)}
		c.GetOpenAIResponsesWithHash(raw)
	}
	s := c.Snapshot()
	if s.Misses != 1 || s.Hits != 99 || s.Entries != 1 || s.RetainedBytes > s.MaxBytes || len(c.rawKeys) != 1 {
		t.Fatalf("equivalent variants must share one bounded entry: %+v aliases=%d", s, len(c.rawKeys))
	}
}

func TestResponsesToolCacheConcurrentExactAndEquivalent(t *testing.T) {
	c := &ToolCache{maxItems: 3}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				raw := []json.RawMessage{json.RawMessage(strings.Repeat(" ", i%3) + `{"toolSpecification":{"name":"same"}}`)}
				c.GetOpenAIResponsesWithHash(raw)
			}
		}(i)
	}
	wg.Wait()
	if s := c.Snapshot(); s.Misses != 1 || s.Entries != 1 || len(c.rawKeys) != 1 {
		t.Fatalf("cache state: %+v aliases=%d", s, len(c.rawKeys))
	}
}

func TestResponsesToolCacheAliasDoesNotEvictWhenBudgetTight(t *testing.T) {
	c := &ToolCache{maxBytes: 120, convert: func(_ string, _ []json.RawMessage) *toolCacheEntry { return &toolCacheEntry{bytes: 80} }}
	raw := cacheTestTools()
	c.GetOpenAIResponsesWithHash(raw)
	c.GetOpenAIResponsesWithHash(raw)
	if s := c.Snapshot(); s.Entries != 1 || s.Misses != 1 || s.Hits != 1 || s.Evictions != 0 || len(c.rawKeys) != 0 {
		t.Fatalf("tight budget: %+v aliases=%d", s, len(c.rawKeys))
	}
}
