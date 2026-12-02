package proxy

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"kiro-proxy/store"

	json "github.com/goccy/go-json"
)

func TestLocalCompatEndpointRewritesOnlyPath(t *testing.T) {
	const prefix = "https://upstream.example/v1"
	for _, tc := range []struct {
		api                localCompatAPI
		endpoint, wantPath string
	}{
		{localCompatResponses, "/tenant?route=/chat/completions&value=%2f", "/tenant?route=/chat/completions&value=%2f"},
		{localCompatChat, "/tenant?route=/responses&value=%2f", "/tenant?route=/responses&value=%2f"},
		{localCompatResponses, prefix + "/chat/completions?route=/chat/completions&value=%2f", "/responses?route=/chat/completions&value=%2f"},
		{localCompatChat, "/tenant%2f%72esponses/chat/completions?route=/responses", "/tenant%2f%72esponses/chat/completions?route=/responses"},
		{localCompatChat, "/tenant%2fkeep/%72esponses?route=/responses&opaque=%2f", "/tenant%2fkeep/chat/completions?route=/responses&opaque=%2f"},
		{localCompatResponses, "/tenant%2f%72esponses/%63hat/completions?route=/chat/completions", "/tenant%2f%72esponses/responses?route=/chat/completions"},
		{localCompatChat, "/relay/responses/v1/responses?route=/responses", "/relay/responses/v1/chat/completions?route=/responses"},
		{localCompatResponses, "/tenant%2fchat/completions?route=/chat/completions", "/tenant%2fchat/completions?route=/chat/completions"},
	} {
		model := &store.Model{Provider: "openai", BaseURL: prefix, Endpoint: tc.endpoint}
		target, err := localCompatUpstreamURL(tc.api, model)
		if err != nil || target != prefix+tc.wantPath {
			t.Errorf("endpoint=%q target=%q err=%v", tc.endpoint, target, err)
		}
	}
	model := &store.Model{Provider: "codex", BaseURL: prefix, Endpoint: "/responses?route=/chat/completions"}
	if responsesNeedsChatFallback(model) {
		t.Error("Responses route selected Chat conversion based on query")
	}
}

func TestRawChatReadErrorAfterIncompleteKeepsTerminalAndUsage(t *testing.T) {
	for _, reason := range []string{"length", "content_filter"} {
		t.Run(reason, func(t *testing.T) {
			wire := "data: " + `{"id":"chat_part","choices":[{"delta":{"content":"partial"},"finish_reason":"` + reason +
				`"}],"usage":{"prompt_tokens":13,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":3,"cache_write_tokens":4}}}` + "\n\n"
			resp, err := adaptRawChatResponse(t.Context(), &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
				Body: newRawResponsesScriptBody([]byte(wire), io.ErrUnexpectedEOF, false),
			})
			if err != nil {
				t.Fatal(err)
			}
			observed := newRawResponsesUsageBody(resp.Body, nil, http.StatusOK, true)
			payload, readErr := io.ReadAll(observed)
			_ = observed.Close()
			sse := string(payload)
			_, incomplete := chatResponsesCompletionStatus(reason)
			if readErr != nil || strings.Count(sse, "event: response.incomplete") != 1 || strings.Contains(sse, "event: response.failed") ||
				!strings.Contains(sse, `"reason":"`+incomplete+`"`) || !strings.Contains(sse, `"input_tokens":13`) ||
				!strings.Contains(sse, `"output_tokens":2`) || !strings.Contains(sse, `"cached_tokens":3`) ||
				!strings.Contains(sse, `"cache_write_tokens":4`) {
				t.Fatalf("adapted terminal=%s err=%v", sse, readErr)
			}
			want := localCompatUsage{InputTokens: 13, OutputTokens: 2, CacheReadTokens: 3, CacheWriteTokens: 4}
			if !observed.failure || observed.localUsage != want {
				t.Errorf("raw adapter settlement failure=%t usage=%+v, want %+v", observed.failure, observed.localUsage, want)
			}
		})
	}
}

func TestRawChatFailureDoesNotInventUsage(t *testing.T) {
	for _, tc := range []struct {
		name, wire string
		stream     bool
		want       localCompatUsage
	}{
		{"incomplete stream missing", "data: " + `{"choices":[{"finish_reason":"length"}]}` + "\n\n", true, localCompatUsage{}},
		{"incomplete stream keeps earlier usage",
			"data: " + `{"choices":[],"usage":{"prompt_tokens":13,"completion_tokens":2,"prompt_tokens_details":{"cache_write_tokens":4}}}` + "\n\n" +
				"data: " + `{"choices":[{"finish_reason":"length"}]}` + "\n\n", true,
			localCompatUsage{InputTokens: 13, OutputTokens: 2, CacheWriteTokens: 4}},
		{"incomplete stream zero", "data: " + `{"choices":[{"finish_reason":"length"}],"usage":{"prompt_tokens":0,"completion_tokens":0}}` + "\n\n", true, localCompatUsage{ExplicitZero: true}},
		{"failed stream missing", "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n", true, localCompatUsage{}},
		{"incomplete JSON missing", `{"choices":[{"message":{"role":"assistant","content":"partial"},"finish_reason":"length"}]}`, false, localCompatUsage{}},
		{"incomplete JSON cache write", `{"choices":[{"message":{"role":"assistant","content":"partial"},"finish_reason":"length"}],"usage":{"prompt_tokens":13,"completion_tokens":2,"prompt_tokens_details":{"cache_write_tokens":4}}}`, false,
			localCompatUsage{InputTokens: 13, OutputTokens: 2, CacheWriteTokens: 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contentType := "application/json"
			if tc.stream {
				contentType = "text/event-stream"
			}
			resp, err := adaptRawChatResponse(t.Context(), &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}},
				Body: io.NopCloser(strings.NewReader(tc.wire)),
			})
			if err != nil {
				t.Fatal(err)
			}
			observed := newRawResponsesUsageBody(resp.Body, nil, http.StatusOK, tc.stream)
			payload, readErr := io.ReadAll(observed)
			_ = observed.Close()
			if !observed.failure || observed.localUsage != tc.want || (tc.name != "failed stream missing" && readErr != nil) {
				t.Errorf("adapted=%s failure=%t usage=%+v, want %+v, err=%v", payload, observed.failure, observed.localUsage, tc.want, readErr)
			}
		})
	}
}

func TestOpenAICompatDerivesBothNativeEndpoints(t *testing.T) {
	model := &store.Model{Provider: "openai", BaseURL: "https://upstream.example/v1", Endpoint: "/chat/completions"}
	chatURL, err := localCompatUpstreamURL(localCompatChat, model)
	if err != nil || chatURL != "https://upstream.example/v1/chat/completions" {
		t.Fatalf("chat URL: %q, %v", chatURL, err)
	}
	responsesURL, err := localCompatUpstreamURL(localCompatResponses, model)
	if err != nil || responsesURL != "https://upstream.example/v1/responses" {
		t.Fatalf("responses URL: %q, %v", responsesURL, err)
	}
	if responsesNeedsChatFallback(model) {
		t.Fatal("native OpenAI Responses should not use the Chat fallback")
	}
}

func TestResponsesToChatFallbackPreservesInputAndTools(t *testing.T) {
	body := []byte(`{"model":"gpt-5.6-sol","instructions":"be concise","input":[{"type":"message","role":"user","content":"first"},{"type":"message","role":"assistant","content":"ok"},{"type":"message","role":"user","content":[{"type":"input_text","text":"second"}]}],"tools":[{"type":"function","name":"lookup","description":"find","parameters":{"type":"object"}}],"stream":true}`)
	converted, state, err := responsesToChatFallback(body, "gpt-5.6-sol")
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if state == nil || len(state.Messages) != 4 {
		t.Fatalf("unexpected state: %+v", state)
	}
	var got map[string]interface{}
	if err := json.Unmarshal(converted, &got); err != nil {
		t.Fatalf("decode converted body: %v", err)
	}
	if got["prompt_cache_key"] == nil {
		t.Fatal("fallback request must carry a stable prompt cache key")
	}
	messages := got["messages"].([]interface{})
	if messages[0].(map[string]interface{})["role"] != "system" || messages[1].(map[string]interface{})["content"] != "first" {
		t.Fatalf("input order changed: %#v", messages)
	}
	tools := got["tools"].([]interface{})
	fn := tools[0].(map[string]interface{})["function"].(map[string]interface{})
	if fn["name"] != "lookup" {
		t.Fatalf("tool not converted: %#v", tools)
	}
}

func TestConvertChatCompletionToResponses(t *testing.T) {
	body := []byte(`{"id":"chatcmpl_1","model":"gpt-5.6-sol","created":123,"choices":[{"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":4,"total_tokens":104,"prompt_tokens_details":{"cached_tokens":80}}}`)
	converted, usage, err := convertChatCompletionToResponses(body)
	if err != nil {
		t.Fatalf("convert response: %v", err)
	}
	if usage.InputTokens != 100 || usage.OutputTokens != 4 || usage.CacheReadTokens != 80 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
	var response map[string]interface{}
	if err := json.Unmarshal(converted, &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response["id"] != "resp_chatcmpl_1" || response["output_text"] != "hello" {
		t.Fatalf("unexpected Responses response: %#v", response)
	}
}

func TestCopyChatStreamAsResponses(t *testing.T) {
	stream := "data: {\"id\":\"chatcmpl_2\",\"model\":\"gpt-5.6-sol\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"id\":\"chatcmpl_2\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":1,\"prompt_tokens_details\":{\"cached_tokens\":8}}}\n\n" +
		"data: [DONE]\n\n"
	rr := httptest.NewRecorder()
	usage, err := copyChatStreamAsResponses(rr, strings.NewReader(stream))
	if err != nil {
		t.Fatalf("convert stream: %v", err)
	}
	if usage.InputTokens != 10 || usage.CacheReadTokens != 8 {
		t.Fatalf("unexpected stream usage: %+v", usage)
	}
	if !strings.Contains(rr.Body.String(), "response.output_text.delta") || !strings.Contains(rr.Body.String(), "response.completed") {
		t.Fatalf("missing Responses events: %s", rr.Body.String())
	}
}

func TestCopyChatStreamAsResponsesRejectsMissingTerminal(t *testing.T) {
	stream := "data: {\"id\":\"chatcmpl_2\",\"model\":\"gpt-5.6-sol\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
	rr := httptest.NewRecorder()

	_, err := copyChatStreamAsResponses(rr, strings.NewReader(stream))
	if err == nil {
		t.Fatal("expected missing terminal error")
	}
	if !strings.Contains(rr.Body.String(), "response.failed") {
		t.Fatalf("missing controlled failure event: %s", rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "response.completed") {
		t.Fatalf("truncated Chat stream must not be completed: %s", rr.Body.String())
	}
}

func TestChatFallbackIncompleteReportsErrorAndPreservesPayload(t *testing.T) {
	for _, tc := range []struct{ finish, reason string }{{"length", "max_output_tokens"}, {"content_filter", "content_filter"}} {
		stream := "data: " + `{"choices":[{"delta":{"content":"partial"},"finish_reason":"` + tc.finish + `"}],"usage":{"completion_tokens":3}}` + "\n\n"
		rr := httptest.NewRecorder()
		usage, _, assistant, err := copyChatStreamAsResponsesWithState(t.Context(), rr, strings.NewReader(stream))
		if !errors.Is(err, errLocalCompatStreamProtocol) || assistant != nil || usage.OutputTokens != 3 ||
			!strings.Contains(rr.Body.String(), "response.incomplete") || !strings.Contains(rr.Body.String(), tc.reason) {
			t.Errorf("SSE %s: err=%v assistant=%v usage=%+v response=%s", tc.finish, err, assistant, usage, rr.Body)
		}
		body := `{"choices":[{"message":{"content":"partial"},"finish_reason":"` + tc.finish + `"}],"usage":{"completion_tokens":3}}`
		payload, usage, err := convertChatCompletionToResponses([]byte(body))
		if !errors.Is(err, errLocalCompatStreamProtocol) || usage.OutputTokens != 3 ||
			!strings.Contains(string(payload), `"status":"incomplete"`) || !strings.Contains(string(payload), tc.reason) {
			t.Errorf("JSON %s: err=%v usage=%+v response=%s", tc.finish, err, usage, payload)
		}
	}
}

func TestAggregateResponsesSSERejectsFailureTerminal(t *testing.T) {
	stream := "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"status\":\"failed\"}}\n\n"

	body, _, err := aggregateResponsesSSE(strings.NewReader(stream))
	if err == nil {
		t.Fatal("expected failed terminal error")
	}
	if !errors.Is(err, errLocalCompatStreamProtocol) {
		t.Fatalf("error = %v, want protocol classification", err)
	}
	if body != nil {
		t.Fatalf("failed stream returned a response body: %s", body)
	}
}

func TestAggregateResponsesSSERequiresCompletedTerminal(t *testing.T) {
	stream := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n"

	_, _, err := aggregateResponsesSSE(strings.NewReader(stream))
	if err == nil || !strings.Contains(err.Error(), "response.completed") {
		t.Fatalf("expected missing response.completed error, got %v", err)
	}
}

func TestFallbackMessagesRequiresExplicitSession(t *testing.T) {
	s := &Server{responsesFallback: map[string]fallbackResponseState{}}
	s.saveFallbackResponse("resp_1", &fallbackResponseState{
		Model:         "gpt-4o",
		Provider:      "openai",
		ModelConfigID: "model-1",
		SessionIDHash: sessionIDHash("session-1"),
		Messages:      []map[string]interface{}{{"role": "user", "content": "hello"}},
	}, nil)

	if _, err := s.fallbackMessages("resp_1", "", "model-1", "openai"); err == nil {
		t.Fatal("expected previous_response_id without explicit session to be rejected")
	}
	messages, err := s.fallbackMessages("resp_1", "session-1", "model-1", "openai")
	if err != nil {
		t.Fatalf("explicit session lookup failed: %v", err)
	}
	if len(messages) != 1 || messages[0]["content"] != "hello" {
		t.Fatalf("unexpected fallback messages: %#v", messages)
	}
}
