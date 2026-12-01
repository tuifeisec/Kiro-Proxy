package proxy

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"kiro-proxy/store"
)

var benchmarkRawResponsesPrepareBody []byte

// prepareRawResponsesBeforeFastPath preserves the preparation path being
// measured, including its second full-body unmarshal.
func prepareRawResponsesBeforeFastPath(body []byte, pre *Preflight, model *store.Model) ([]byte, error) {
	prepared, err := prepareRawResponsesBody(body, pre, model)
	if err != nil {
		return nil, err
	}
	_, chat, err := rawResponsesUpstreamURL(model)
	if err != nil {
		return nil, err
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(prepared, &root); err != nil {
		return nil, fmt.Errorf("parse prepared raw Responses JSON: %w", err)
	}
	changed, err := normalizeRawResponsesToolParametersRoot(root, chat)
	if err != nil {
		return nil, err
	}
	if chat {
		return prepareRawResponsesChatRoot(root, model)
	}
	if strings.EqualFold(strings.TrimSpace(model.Provider), "openai") {
		stripped, err := stripProxyReasoningItemsRoot(root, model.ModelID)
		if err != nil {
			return nil, err
		}
		changed = changed || stripped
	}
	if !changed {
		return prepared, nil
	}
	encoded, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("encode normalized raw Responses body: %w", err)
	}
	return encoded, nil
}

func TestRawResponsesPrepareFastPath(t *testing.T) {
	model := &store.Model{ModelID: "synthetic", Provider: "openai", BaseURL: "https://example.invalid/v1", Endpoint: "/responses", ReasoningEffort: "low"}
	for _, body := range []string{
		`{"input":[{"role":"user","content":"first"}],"instructions":"stable","prompt_cache_key":"client","tools":[{"type":"function","name":"lookup","parameters":{}}],"extension":{"n":900719925474099312345,"duplicate":1,"duplicate":2}}`,
		`{"input":[{"role":"user","content":"second"}],"instructions":"stable","prompt_cache_key":"client","tools":[{"type":"function","name":"lookup","parameters":{}}],"extension":"<>&"}`,
		`{"input":"hi","tools":[{"type":"function","name":"\u0072un_workflow","parameters":{"properties":{"name":{"pattern":"^[^\\p{Cc}\\p{Zl}\\p{Zp}\"]*$"}}}}]}`,
		`{"input":[{"type":"reasoning","encrypted_content":"kiro-proxy-chat1:e30="},{"role":"user","content":"hi"}]}`,
		`{"input":[{"encrypted_content":"kiro-proxy-chat1:e30=","type":"reasoning"},{"role":"user","content":"hi"}]}`,
		`{"input":[{"encrypted_content":"kiro-proxy-chat1:e30=","TYPE":"reasoning"},{"role":"user","content":"hi"}]}`,
		`{"input":"hi","extension":1e999}`,
	} {
		got, gotErr := prepareRawResponsesUpstreamBody([]byte(body), nil, model)
		want, wantErr := prepareRawResponsesBeforeFastPath([]byte(body), nil, model)
		if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) || !bytes.Equal(got, want) {
			t.Errorf("input %s\n got %s, %v\nwant %s, %v", body, got, gotErr, want, wantErr)
		}
	}
	body := []byte(`{"input":"` + strings.Repeat("a", 256<<10) + `","tools":[{"type":"function","name":"lookup","parameters":{}}]}`)
	oldAllocs := testing.AllocsPerRun(10, func() { _, _ = prepareRawResponsesBeforeFastPath(body, nil, model) })
	newAllocs := testing.AllocsPerRun(10, func() { _, _ = prepareRawResponsesUpstreamBody(body, nil, model) })
	if newAllocs >= oldAllocs {
		t.Fatalf("native Responses allocations did not decrease: before=%v after=%v", oldAllocs, newAllocs)
	}
}

func BenchmarkRawResponsesPrepareCompatibility(b *testing.B) {
	for _, size := range []int{256 << 10, 1 << 20} {
		for _, endpoint := range []string{"/responses", "/chat/completions"} {
			b.Run(fmt.Sprintf("%s/%dKiB", strings.TrimPrefix(endpoint, "/"), size>>10), func(b *testing.B) {
				body, err := json.Marshal(map[string]any{
					"model": "local-alias", "stream": true, "instructions": "Synthetic benchmark",
					"input":    []map[string]any{{"role": "user", "content": strings.Repeat("a", size)}},
					"metadata": map[string]string{"kiro:conversation_id": "synthetic"},
					"tools": []map[string]any{{"type": "function", "name": "lookup", "parameters": map[string]any{
						"type": "object", "properties": map[string]any{"key": map[string]string{"type": "string"}},
					}}},
				})
				if err != nil {
					b.Fatal(err)
				}
				model := &store.Model{
					ModelID: "synthetic-model", Provider: "openai", BaseURL: "http://127.0.0.1:1/v1",
					Endpoint: endpoint, ReasoningEffort: "low",
				}
				pre := &Preflight{Body: body, Protocol: "kiro-runtime-responses"}
				b.SetBytes(int64(len(body)))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					benchmarkRawResponsesPrepareBody, err = prepareRawResponsesUpstreamBody(body, pre, model)
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
