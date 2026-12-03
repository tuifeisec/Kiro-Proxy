package converter

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	json "github.com/goccy/go-json"
)

type legacyResponsesContinuationRequest struct {
	Model              string              `json:"model"`
	Instructions       string              `json:"instructions,omitempty"`
	Input              []json.RawMessage   `json:"input"`
	Tools              []ReqTool           `json:"tools,omitempty"`
	Reasoning          *OpenAIReasoning    `json:"reasoning,omitempty"`
	Stream             bool                `json:"stream"`
	Store              bool                `json:"store"`
	PromptCacheKey     string              `json:"prompt_cache_key,omitempty"`
	PromptCacheOpts    *PromptCacheOptions `json:"prompt_cache_options,omitempty"`
	PreviousResponseID string              `json:"previous_response_id,omitempty"`
	User               string              `json:"user,omitempty"`
}

func legacyDecodeResponsesContinuation(body []byte) error {
	var req legacyResponsesContinuationRequest
	return json.Unmarshal(body, &req)
}

func responsesContinuationToolsBody(variant string) []byte {
	var tools strings.Builder
	tools.WriteByte('[')
	for i := 0; i < 50; i++ {
		if i > 0 {
			tools.WriteByte(',')
		}
		fmt.Fprintf(&tools, `{"type":"function","name":"lookup_%02d","description":%q,"parameters":{"type":"object","properties":{"index":{"type":"integer","default":%d}}}}`, i, variant, i)
	}
	tools.WriteByte(']')
	return []byte(`{"model":"m","input":[{"type":"message","role":"user","content":"old"},{"type":"message","role":"user","content":"new"}],"tools":` + tools.String() + `,"reasoning":{"effort":"low"},"stream":true,"store":true}`)
}

func TestResponsesContinuationToolsCacheMatchesLegacyTypedValidation(t *testing.T) {
	state := &ResponsesContinuationState{ResponseID: "resp-tools", InputJSON: `[{"type":"message","role":"user","content":"old"}]`}
	cases := []struct {
		name string
		body []byte
	}{
		{name: "valid", body: responsesContinuationToolsBody("stable")},
		{name: "invalid top-level", body: []byte(`[]`)},
		{name: "malformed", body: []byte(`{"input":[`)},
		{name: "tools object", body: []byte(`{"input":[{"type":"message","role":"user","content":"old"},{"type":"message","role":"user","content":"new"}],"tools":{}}`)},
		{name: "tools uppercase", body: []byte(`{"input":[{"type":"message","role":"user","content":"old"},{"type":"message","role":"user","content":"new"}],"TOOLS":[]}`)},
		{name: "tools duplicate", body: []byte(`{"input":[{"type":"message","role":"user","content":"old"},{"type":"message","role":"user","content":"new"}],"tools":[],"tools":[]}`)},
		{name: "tools large exponent", body: []byte(`{"input":[{"type":"message","role":"user","content":"old"},{"type":"message","role":"user","content":"new"}],"tools":[{"type":"function","name":"large","parameters":{"default":1e309}}]}`)},
		{name: "duplicate invalid after valid", body: []byte(`{"input":[{"type":"message","role":"user","content":"old"},{"type":"message","role":"user","content":"new"}],"tools":[],"tools":{}}`)},
		{name: "duplicate valid after invalid", body: []byte(`{"input":[],"tools":{},"tools":[]}`)},
		{name: "duplicate tool object", body: []byte(`{"input":[],"tools":[{"parameters":{"v":1}}],"TOOLS":[{"parameters":{"v":2}}]}`)},
		{name: "duplicate fields inside tool", body: []byte(`{"input":[],"tools":[{"type":"function","type":7}]}`)},
		{name: "null tools", body: []byte(`{"input":[],"tools":null}`)},
		{name: "tool name wrong type", body: []byte(`{"input":[],"tools":[{"name":true}]}`)},
		{name: "stream wrong type", body: []byte(`{"input":[],"tools":[],"stream":"true"}`)},
		{name: "reasoning effort wrong type", body: []byte(`{"input":[],"tools":[],"reasoning":{"effort":7}}`)},
		{name: "duplicate input and case", body: []byte(`{"input":[{"role":"user","content":"one"}],"INPUT":[{"role":"user","content":"two"}],"tools":[]}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantErr := legacyDecodeResponsesContinuation(tc.body) != nil
			for i := 0; i < 3; i++ {
				got, err := ApplyResponsesContinuation(tc.body, state)
				if err != nil {
					t.Fatal(err)
				}
				gotErr := got.FullInputJSON == ""
				if gotErr != wantErr {
					t.Fatalf("iteration %d: typed validation mismatch: gotErr=%v wantErr=%v result=%+v", i, gotErr, wantErr, got)
				}
			}
		})
	}
}

func TestResponsesContinuationToolsValidationConcurrent(t *testing.T) {
	bodies := [][]byte{responsesContinuationToolsBody("first"), responsesContinuationToolsBody("second")}
	state := &ResponsesContinuationState{ResponseID: "resp-tools", InputJSON: `[{"type":"message","role":"user","content":"old"}]`}
	var wg sync.WaitGroup
	for _, body := range bodies {
		wg.Add(1)
		go func(body []byte) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				result, err := ApplyResponsesContinuation(body, state)
				if err != nil || result == nil || !result.UsedContinuation || string(result.FallbackBody) != string(body) {
					t.Errorf("continuation mismatch: result=%+v err=%v", result, err)
					return
				}
			}
		}(body)
	}
	wg.Wait()
}

func TestResponsesContinuationToolsDuplicateDecodingMatchesLegacy(t *testing.T) {
	values := []string{
		`null`, `[]`, `[null]`, `[{}]`, `[{"type":"function","name":"n","parameters":{"v":1}}]`,
		`[{"parameters":[1,2]}]`, `[{"parameters":null}]`, `[{"parameters":1e309}]`,
		`[{"type":1}]`, `[{"name":true}]`, `[{"description":{}}]`, `[{"parameters":{"v":1e309}}]`,
		`{}`, `true`, `"tools"`, `1`,
	}
	state := &ResponsesContinuationState{ResponseID: "resp-tools", InputJSON: `[]`}
	for _, first := range values {
		for _, second := range values {
			body := []byte(`{"input":[{"role":"user","content":"x"}],"tools":` + first + `,"TOOLS":` + second + `}`)
			wantErr := legacyDecodeResponsesContinuation(body) != nil
			for i := 0; i < 2; i++ {
				result, err := ApplyResponsesContinuation(body, state)
				if err != nil || (result.FullInputJSON == "") != wantErr {
					t.Fatalf("first=%s second=%s iteration=%d wantErr=%v result=%+v err=%v", first, second, i, wantErr, result, err)
				}
			}
		}
	}
}

func TestResponsesContinuationToolsValidationCachesOnlySuccessfulDigest(t *testing.T) {
	responsesContinuationToolsDigest.Store(nil)
	valid := responsesContinuationToolsBody("cache")
	state := &ResponsesContinuationState{ResponseID: "resp-tools", InputJSON: `[{"type":"message","role":"user","content":"old"}]`}
	if result, err := ApplyResponsesContinuation(valid, state); err != nil || !result.UsedContinuation {
		t.Fatalf("valid continuation failed: result=%+v err=%v", result, err)
	}
	if responsesContinuationToolsDigest.Load() == nil {
		t.Fatal("successful tools validation was not cached")
	}
	responsesContinuationToolsDigest.Store(nil)
	invalid := []byte(`{"input":[{"type":"message","role":"user","content":"old"},{"type":"message","role":"user","content":"new"}],"tools":{}}`)
	if result, err := ApplyResponsesContinuation(invalid, state); err != nil || result.FullInputJSON != "" {
		t.Fatalf("invalid tools body changed behavior: result=%+v err=%v", result, err)
	}
	if responsesContinuationToolsDigest.Load() != nil {
		t.Fatal("failed tools validation was cached")
	}
}

func BenchmarkResponsesContinuationToolsValidationCache50(b *testing.B) {
	stable := responsesContinuationToolsBody("stable")
	variants := make([][]byte, 32)
	for i := range variants {
		variants[i] = responsesContinuationToolsBody(fmt.Sprintf("variant-%02d", i))
	}
	state := &ResponsesContinuationState{ResponseID: "resp-tools", InputJSON: `[{"type":"message","role":"user","content":"old"}]`}
	for _, tc := range []struct {
		name   string
		bodies [][]byte
	}{
		{name: "cold-single-slot", bodies: variants},
		{name: "warm-single-slot", bodies: [][]byte{stable}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			responsesContinuationToolsDigest.Store(nil)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				body := tc.bodies[i%len(tc.bodies)]
				result, err := ApplyResponsesContinuation(body, state)
				if err != nil || result == nil || !result.UsedContinuation {
					b.Fatalf("iteration %d: result=%+v err=%v", i, result, err)
				}
			}
		})
	}
}
