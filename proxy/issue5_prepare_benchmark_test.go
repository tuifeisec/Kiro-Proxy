package proxy

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	json "github.com/goccy/go-json"
	"kiro-proxy/store"
)

func issue5BenchmarkBody(b *testing.B, explicit bool) []byte {
	tools := make([]map[string]any, 50)
	for i := range tools {
		name := fmt.Sprintf("tool_%d", i)
		if i == 0 {
			name = "run_workflow"
		}
		properties := make(map[string]any)
		for j := 0; j < 20; j++ {
			properties[fmt.Sprintf("field_%d", j)] = map[string]any{"type": "string", "description": strings.Repeat("synthetic field description ", 6)}
		}
		tools[i] = map[string]any{"type": "function", "name": name, "parameters": map[string]any{"type": "object", "properties": properties}}
	}
	tools[0]["parameters"].(map[string]any)["properties"].(map[string]any)["workflow"] = map[string]any{"type": "string", "pattern": `^[^\p{Cc}\p{Zl}\p{Zp}"]*$`}
	body := map[string]any{"model": "alias", "instructions": "stable synthetic instructions", "input": []map[string]string{{"role": "user", "content": strings.Repeat("x", 100<<10)}}, "tools": tools}
	if explicit {
		body["prompt_cache_key"] = "client-key"
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		b.Fatal(err)
	}
	return encoded
}

func BenchmarkIssue5RawPrepare(b *testing.B) {
	for _, tc := range []struct {
		name, endpoint string
		explicit       bool
	}{
		{"responses_explicit", "/responses", true}, {"chat_explicit", "/chat/completions", true}, {"chat_generated", "/chat/completions", false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			body := issue5BenchmarkBody(b, tc.explicit)
			model := &store.Model{ModelID: "synthetic", Provider: "openai", BaseURL: "http://127.0.0.1:1/v1", Endpoint: tc.endpoint}
			if _, err := prepareRawResponsesUpstreamBody(body, nil, model); err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var err error
				benchmarkRawResponsesPrepareBody, err = prepareRawResponsesUpstreamBody(body, nil, model)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

type issue5DiscardResponseWriter struct{}

func (issue5DiscardResponseWriter) Header() http.Header         { return nil }
func (issue5DiscardResponseWriter) Write(p []byte) (int, error) { return io.Discard.Write(p) }
func (issue5DiscardResponseWriter) WriteHeader(int)             {}

func BenchmarkIssue5ChatSSE(b *testing.B) {
	for _, includeUsage := range []bool{false, true} {
		b.Run(fmt.Sprintf("usage_null_%t", includeUsage), func(b *testing.B) {
			usage := ""
			if includeUsage {
				usage = ",\"usage\":null"
			}
			stream := strings.Repeat("data: {\"choices\":[{\"delta\":{\"content\":\"hello\\nworld\"}}]"+usage+"}\n\n", 1000) + "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":4}}\n\n"
			b.SetBytes(int64(len(stream)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := copyChatStreamAsResponses(issue5DiscardResponseWriter{}, strings.NewReader(stream)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestIssue5PromptCacheWarmAllocations(t *testing.T) {
	tools := json.RawMessage(`[{"x":[` + strings.Repeat("[1,2,3],", 200) + `null]}]`)
	root := map[string]json.RawMessage{"tools": tools}
	if _, _, err := ensureResponsesPromptCacheKeyRoot(root, "warm"); err != nil {
		t.Fatal(err)
	}
	warm := testing.AllocsPerRun(10, func() { delete(root, "prompt_cache_key"); _, _, _ = ensureResponsesPromptCacheKeyRoot(root, "warm") })
	coldNamespace := t.TempDir()
	n := 0
	cold := testing.AllocsPerRun(10, func() {
		delete(root, "prompt_cache_key")
		n++
		_, _, _ = ensureResponsesPromptCacheKeyRoot(root, fmt.Sprintf("%s-%d", coldNamespace, n))
	})
	if warm >= cold*0.7 {
		t.Fatalf("warm allocations = %v, cold allocations = %v", warm, cold)
	}
}

func BenchmarkIssue5ChatUsageNullMerge(b *testing.B) {
	body := []byte(`{"choices":[{"delta":{"content":"hello\nworld"}}],"usage":null}`)
	usageRaw := json.RawMessage(`null`)
	for _, mode := range []string{"original", "scan_reuse"} {
		b.Run(mode, func(b *testing.B) {
			var usage localCompatUsage
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if mode == "original" {
					mergeLocalCompatUsage(&usage, localCompatChat, body)
				} else {
					switch scanChatUsageKey(body) {
					case chatUsageKeyExact:
						usage.MergeJSON(usageRaw)
					case chatUsageKeyUnsafe:
						mergeLocalCompatUsage(&usage, localCompatChat, body)
					}
				}
			}
		})
	}
}
