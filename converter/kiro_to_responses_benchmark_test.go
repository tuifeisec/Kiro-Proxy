package converter

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	json "github.com/goccy/go-json"
)

func responsesConversionFixture() *ParsedConversation {
	conv := &ParsedConversation{
		SystemText:     "稳定的系统指令\n\nHere is the last user message:\ninspect",
		CurrentContent: "继续检查 <result>\u2028",
	}
	for i := 11; i >= 0; i-- {
		tool := fmt.Sprintf(`{"toolSpecification":{"name":"lookup_%02d","description":"Look up %s","inputSchema":{"json":{"type":"object","properties":{"offset":{"type":"integer","default":9007199254740993}}}}}}`, i, strings.Repeat("synthetic description ", 32))
		conv.RawTools = append(conv.RawTools, json.RawMessage(tool))
	}
	for i := 0; i < 12; i++ {
		callID := fmt.Sprintf("call-%02d", i)
		conv.History = append(conv.History, ParsedHistoryEntry{
			UserContent: "检查历史输入", HasAssistant: true, AssistantContent: "历史助手回复",
			ToolUses: []ParsedToolUse{{ToolUseID: callID, Name: "lookup_00", Input: json.RawMessage(`{"offset":9007199254740993}`)}},
		}, ParsedHistoryEntry{ToolResults: []ParsedToolResult{{
			ToolUseID: callID,
			Blocks:    []ParsedToolResultBlock{{Kind: "fixture", Raw: json.RawMessage(`{"type":"fixture","content":"` + strings.Repeat("synthetic output ", 256) + `"}`)}},
		}}})
	}
	return conv
}

func TestKiroToResponsesConversionBodyBytes(t *testing.T) {
	conv := responsesConversionFixture()
	for _, tc := range []struct {
		name         string
		continuation bool
		prefix       string
		want         string
	}{
		// 冻结改动前完整请求的 SHA-256，覆盖工具顺序、缓存键、指令和全部历史。
		{
			name:   "full",
			prefix: `[{"type":"message","role":"developer","content":"稳定的系统指令"}]`,
			want:   "7404feac4866bb5dcd272aff25f350070d7ccd167624c750986322ea47b3a8a1",
		},
		{
			name:         "continuation",
			continuation: true,
			prefix:       `[{"type":"message","role":"user","content":"检查历史输入"}]`,
			want:         "a50853b1e436b6d07cc3704d5218f9406818195d94825ded018204c6930cf3f4",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := KiroToOpenAIResponsesUpstream(conv, "fixture-model", "low", tc.continuation)
			if err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprintf("%x", sha256.Sum256(body)); got != tc.want {
				t.Errorf("body hash = %s, want %s", got, tc.want)
			}
			var request struct {
				Input json.RawMessage `json:"input"`
			}
			if err := json.Unmarshal(body, &request); err != nil {
				t.Fatal(err)
			}
			result, err := ApplyResponsesContinuation(body, &ResponsesContinuationState{
				ResponseID: "resp_fixture", InputJSON: tc.prefix, ItemCount: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !result.UsedContinuation || bytes.Equal(result.Body, body) || !bytes.Equal(result.FallbackBody, body) || result.FullInputJSON != string(request.Input) {
				t.Fatal("continuation did not keep the full input and original fallback body")
			}
		})
	}
}

func BenchmarkKiroToResponsesConversion(b *testing.B) {
	conv := responsesConversionFixture()
	for _, continuation := range []bool{false, true} {
		for _, temperature := range []string{"cold", "warm"} {
			b.Run(fmt.Sprintf("continuation=%t/%s", continuation, temperature), func(b *testing.B) {
				now := time.Unix(0, 0)
				cache := &ToolCache{now: func() time.Time { return now }}
				original := globalToolCache
				globalToolCache = cache
				defer func() { globalToolCache = original }()
				cold := temperature == "cold"
				if !cold {
					if _, err := KiroToOpenAIResponsesUpstream(conv, "fixture-model", "low", continuation); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportAllocs()
				for b.Loop() {
					if cold {
						now = now.Add(toolCacheTTL)
					}
					if _, err := KiroToOpenAIResponsesUpstream(conv, "fixture-model", "low", continuation); err != nil {
						b.Fatal(err)
					}
				}
				stats := cache.Snapshot()
				if (cold && stats.Misses != uint64(b.N)) || (!cold && stats.Hits != uint64(b.N)) {
					b.Fatalf("unexpected tool cache statistics for %d operations: %+v", b.N, stats)
				}
			})
		}
	}
}
