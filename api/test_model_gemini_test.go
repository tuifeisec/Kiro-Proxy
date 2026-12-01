package api

import (
	"encoding/json"
	"io"
	"kiro-proxy/store"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const geminiProbeTestResponse = "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Hello there!\"}]},\"finishReason\":\"STOP\"}]}\n\n"

func TestModelProbeGeminiNative(t *testing.T) {
	const endpoint = "/v1beta/models/{model}:streamGenerateContent"
	const apiKey = "test-gemini+key&value"
	const upstreamError = `{"error":{"code":403,"message":"permission denied","status":"PERMISSION_DENIED"}}`
	const streamError = `{"error":{"code":503,"message":"temporarily unavailable","status":"UNAVAILABLE"}}`
	for _, tc := range []struct {
		name, model, wantPath, wantError string
		absolute, disableSuffix          bool
		status                           int
		response                         string
	}{
		{name: "relative template with override", model: "gemini-override", wantPath: "/v1beta/models/gemini-override:streamGenerateContent", response: strings.Replace(geminiProbeTestResponse, "[{", "[\ndata: {", 1)},
		{name: "absolute template with configured model", absolute: true, wantPath: "/v1beta/models/gemini-configured:streamGenerateContent", response: geminiProbeTestResponse},
		{name: "complete base URL", disableSuffix: true, wantPath: "/native:streamGenerateContent", response: geminiProbeTestResponse},
		{name: "HTTP error", wantPath: "/v1beta/models/gemini-configured:streamGenerateContent", status: http.StatusForbidden, response: upstreamError, wantError: "HTTP 403: " + upstreamError},
		{name: "SSE error", wantPath: "/v1beta/models/gemini-configured:streamGenerateContent", response: "data: " + streamError + "\n\n", wantError: streamError},
		{name: "SSE without text", wantPath: "/v1beta/models/gemini-configured:streamGenerateContent", response: ": heartbeat\n\ndata: {\"usageMetadata\":{\"promptTokenCount\":1}}\n\n", wantError: "未返回文本"},
		{name: "oversized multiline SSE", wantPath: "/v1beta/models/gemini-configured:streamGenerateContent", response: strings.Repeat("data: "+strings.Repeat("x", 40000)+"\n", 2) + "\n", wantError: "流式事件过大"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if r.Method != http.MethodPost || r.URL.Path != tc.wantPath || query.Get("tenant") != "test" || query.Get("alt") != "sse" || len(query["alt"]) != 1 {
					t.Errorf("unexpected Gemini target: %s %s", r.Method, r.URL.RequestURI())
					http.Error(w, "wrong target", http.StatusNotFound)
					return
				}
				if query.Get("key") != apiKey || r.Header.Get("Authorization") != "" || r.Header.Get("Content-Type") != "application/json" {
					t.Error("unexpected Gemini authentication or content type")
					http.Error(w, "wrong authentication", http.StatusUnauthorized)
					return
				}
				var request struct {
					Contents []struct {
						Role  string `json:"role"`
						Parts []struct {
							Text string `json:"text"`
						} `json:"parts"`
					} `json:"contents"`
				}
				decoder := json.NewDecoder(r.Body)
				decoder.DisallowUnknownFields()
				if err := decoder.Decode(&request); err != nil || len(request.Contents) != 1 || request.Contents[0].Role != "user" || len(request.Contents[0].Parts) != 1 || request.Contents[0].Parts[0].Text != "Hi" {
					t.Errorf("unexpected native Gemini body: %+v, %v", request, err)
					http.Error(w, "wrong contents", http.StatusBadRequest)
					return
				}
				if tc.status != 0 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
				} else {
					w.Header().Set("Content-Type", "text/event-stream")
					if tc.wantError == "" {
						io.WriteString(w, ": heartbeat\r\n\r\ndata: {\"usageMetadata\":{\"promptTokenCount\":1}}\r\n\r\n")
						w.(http.Flusher).Flush()
						time.Sleep(20 * time.Millisecond)
					}
				}
				io.WriteString(w, tc.response)
			}))
			defer upstream.Close()

			m := &store.Model{Provider: "gemini", BaseURL: upstream.URL + "/", Endpoint: endpoint + "?tenant=test", ModelID: "gemini-configured", APIKey: apiKey}
			if tc.absolute {
				m.Endpoint = upstream.URL + endpoint + "?tenant=test&alt=sse"
				m.BaseURL = "https://unused.invalid"
			}
			if tc.disableSuffix {
				m.DisableAutoSuffix = true
				m.BaseURL = upstream.URL + "/native:streamGenerateContent?tenant=test&alt=sse"
			}
			result := runModelTest(m, tc.model)
			if tc.wantError != "" {
				if result.OK || !strings.Contains(result.Error, tc.wantError) {
					t.Fatalf("probe result = %+v, want error containing %q", result, tc.wantError)
				}
				return
			}
			if !result.OK || result.TTFB < 20 || result.TokensPerSec <= 0 {
				t.Fatalf("probe result = %+v, want success with first-text delay and throughput", result)
			}
		})
	}
}
