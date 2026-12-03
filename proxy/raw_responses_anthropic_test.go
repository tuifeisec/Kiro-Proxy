package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"kiro-proxy/store"

	json "github.com/goccy/go-json"
)

func TestPrepareRawResponsesAnthropicBodySupportsResponsesInputBlocks(t *testing.T) {
	body := []byte(`{"model":"local","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"},{"type":"input_image","image_url":"data:image/png;base64,abc"}]}]}`)
	prepared, err := prepareRawResponsesAnthropicBody(body, nil, rawResponsesTestModel("https://example.test", "anthropic", "/messages"))
	if err != nil {
		t.Fatalf("prepare Anthropic request: %v", err)
	}
	if !bytes.Contains(prepared, []byte(`"type":"text"`)) || !bytes.Contains(prepared, []byte(`"type":"image"`)) {
		t.Fatalf("converted input blocks missing: %s", prepared)
	}
}

func TestPrepareRawResponsesAnthropicBodyMapsHistory(t *testing.T) {
	tests := []struct {
		name, input, expected string
	}{
		{"assistant blocks", `[{"role":"assistant","content":[{"type":"output_text","text":"kept"},{"type":"text","text":"also kept"}]}]`, `"messages":[{"content":[{"text":"kept","type":"text"},{"text":"also kept","type":"text"}],"role":"assistant"}]`},
		{"system and developer blocks", `[{"role":"system","content":[{"type":"input_text","text":"one"},{"type":"text","text":"two"}]},{"role":"developer","content":[{"type":"input_text","text":"three"}]},{"role":"user","content":"hello"}]`, `"system":"onetwo\nthree"`},
		{"parallel results", `[{"type":"function_call","call_id":"a","name":"one","arguments":"{}"},{"type":"function_call","call_id":"b","name":"two","arguments":"{}"},{"type":"function_call_output","call_id":"b","output":"second"},{"type":"function_call_output","call_id":"a","output":"first"}]`, `{"content":[{"content":"second","tool_use_id":"b","type":"tool_result"},{"content":"first","tool_use_id":"a","type":"tool_result"}],"role":"user"}`},
		{"empty function arguments", `[{"type":"function_call","call_id":"a","name":"one","arguments":""}]`, `"id":"a","input":{},"name":"one"`},
		{"nested nonobject arguments", `[{"role":"assistant","tool_calls":[{"id":"b","function":{"name":"two","arguments":"[]"}}]}]`, `"id":"b","input":{},"name":"two"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := prepareRawResponsesAnthropicBody([]byte(`{"input":`+tc.input+`}`), nil, rawResponsesTestModel("https://example.test", "anthropic", "/messages"))
			if err != nil || !strings.Contains(string(prepared), tc.expected) {
				t.Fatalf("expected %s in %s, err=%v", tc.expected, prepared, err)
			}
		})
	}
}

func TestPrepareRawResponsesAnthropicBodyMergesUserAfterToolResult(t *testing.T) {
	body := []byte(`{"input":[{"role":"user","content":"start"},{"type":"function_call","call_id":"tool-1","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"tool-1","output":"prior result"},{"role":"user","content":"continue"}]}`)
	prepared, err := prepareRawResponsesAnthropicBody(body, nil, rawResponsesTestModel("https://example.test", "anthropic", "/messages"))
	if err != nil {
		t.Fatalf("prepare Anthropic request: %v", err)
	}
	var request struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(prepared, &request); err != nil {
		t.Fatalf("decode prepared request: %v", err)
	}
	if len(request.Messages) != 3 || request.Messages[0].Role != "user" || request.Messages[1].Role != "assistant" || request.Messages[2].Role != "user" {
		t.Fatalf("expected alternating roles, got %#v", request.Messages)
	}
	var content []interface{}
	if err := json.Unmarshal(request.Messages[2].Content, &content); err != nil || len(content) != 2 {
		t.Fatalf("expected tool result and follow-up text in one user message, got %s: %v", request.Messages[2].Content, err)
	}
	toolResult, _ := content[0].(map[string]interface{})
	textBlock, _ := content[1].(map[string]interface{})
	if toolResult["type"] != "tool_result" || textBlock["type"] != "text" || textBlock["text"] != "continue" {
		t.Fatalf("unexpected merged user content: %#v", content)
	}
}

func TestPrepareRawResponsesAnthropicBodyMergesAdjacentUsers(t *testing.T) {
	tests := []struct{ name, input, want string }{
		{"strings", `[{"role":"user","content":"one"},{"role":"user","content":"two"}]`, `"messages":[{"content":[{"text":"one","type":"text"},{"text":"two","type":"text"}],"role":"user"}]`},
		{"empty follow-up", `[{"type":"function_call","call_id":"a","name":"one","arguments":"{}"},{"type":"function_call_output","call_id":"a","output":"result"},{"role":"user","content":""},{"role":"user","content":"continue"}]`, `{"content":[{"content":"result","tool_use_id":"a","type":"tool_result"},{"text":"continue","type":"text"}],"role":"user"}`},
		{"empty first user", `[{"role":"user","content":""},{"role":"user","content":"continue"}]`, `"messages":[{"content":[{"text":"continue","type":"text"}],"role":"user"}]`},
		{"two empty users", `[{"role":"user","content":""},{"role":"user","content":""}]`, `"messages":[{"content":"","role":"user"}]`},
		{"single empty user unchanged", `[{"role":"user","content":""}]`, `"messages":[{"content":"","role":"user"}]`},
		{"image and result order", `[{"type":"function_call","call_id":"a","name":"one","arguments":"{}"},{"type":"function_call","call_id":"b","name":"two","arguments":"{}"},{"type":"function_call_output","call_id":"b","output":"second"},{"type":"function_call_output","call_id":"a","output":"first"},{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,abc"},{"type":"input_text","text":"next"}]}]`, `{"content":[{"content":"second","tool_use_id":"b","type":"tool_result"},{"content":"first","tool_use_id":"a","type":"tool_result"},{"source":{"data":"abc","media_type":"image/png","type":"base64"},"type":"image"},{"text":"next","type":"text"}],"role":"user"}`},
		{"late results before text", `[{"type":"function_call","call_id":"a","name":"one","arguments":"{}"},{"type":"function_call","call_id":"b","name":"two","arguments":"{}"},{"role":"user","content":"next"},{"type":"function_call_output","call_id":"b","output":"second"},{"type":"function_call_output","call_id":"a","output":"first"}]`, `{"content":[{"content":"second","tool_use_id":"b","type":"tool_result"},{"content":"first","tool_use_id":"a","type":"tool_result"},{"text":"next","type":"text"}],"role":"user"}`},
		{"single user unchanged", `[{"role":"user","content":"hello"}]`, `"messages":[{"content":"hello","role":"user"}]`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := prepareRawResponsesAnthropicBody([]byte(`{"input":`+tc.input+`}`), nil, rawResponsesTestModel("https://example.test", "anthropic", "/messages"))
			if err != nil || !strings.Contains(string(prepared), tc.want) {
				t.Fatalf("expected %s in %s, err=%v", tc.want, prepared, err)
			}
		})
	}
}

func TestCopyAnthropicStreamAsResponsesAcceptsExtensions(t *testing.T) {
	stream := "id: 1\nretry: 1000\nx-vendor: opaque\nx-empty\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-1\"}}\n\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"server_tool_use\"}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"citations_delta\"}}\n\n" +
		"data: {\"type\":\"vendor_event\"}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"kept\"}}\n\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
	var out bytes.Buffer
	if err := copyAnthropicStreamAsResponses(&out, strings.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, `"delta":"kept"`) || !strings.Contains(got, "event: response.completed") || strings.Contains(got, "function_call") {
		t.Fatalf("unexpected response: %s", got)
	}
}

func TestCopyAnthropicStreamAsResponsesFramesMultilineEvents(t *testing.T) {
	for _, newline := range []string{"\r", "\n", "\r\n"} {
		wire := strings.Join([]string{
			"id: fixture", "retry: 1000", "x-vendor: opaque", "event: message_start",
			`data: {"type":"message_start",`,
			`data: "message":{"id":"msg-framed","usage":{"input_tokens":10,"cache_read_input_tokens":2}}}`, "",
			`data: {"type":"content_block_delta","index":0,`,
			`data: "delta":{"type":"text_delta","text":"kept"}}`, "",
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":`,
			`data: {"output_tokens":4}}`, "",
			`data: {"type":`, `data: "message_stop"}`, "", "",
		}, newline)
		for _, source := range []struct {
			name string
			wrap func(io.Reader) io.Reader
		}{
			{"split reads", iotest.OneByteReader},
			{"data and EOF", iotest.DataErrReader},
		} {
			var out, original bytes.Buffer
			err := copyAnthropicStreamAsResponses(&out, io.TeeReader(source.wrap(strings.NewReader(wire)), &original))
			if err != nil || original.String() != wire || !strings.Contains(out.String(), `"delta":"kept"`) ||
				!strings.Contains(out.String(), "event: response.completed") || strings.Contains(out.String(), "event: response.failed") ||
				!strings.Contains(out.String(), `"input_tokens":12`) || !strings.Contains(out.String(), `"output_tokens":4`) {
				t.Errorf("%s newline=%q observed=%d/%d err=%v output=%s", source.name, newline, original.Len(), len(wire), err, out.String())
			}
		}
	}
}

func TestCopyAnthropicStreamAsResponsesRejectsMalformedSSELine(t *testing.T) {
	for _, invalid := range []string{`{"type":"message_stop"}`, "this is not an SSE field", "data"} {
		var out bytes.Buffer
		err := copyAnthropicStreamAsResponses(&out, strings.NewReader(invalid+"\n"))
		if err == nil || !strings.Contains(out.String(), "event: response.failed") {
			t.Errorf("malformed line %q: err=%v output=%s", invalid, err, out.String())
		}
	}
}

func TestCopyAnthropicStreamAsResponsesMaxTokensIsIncomplete(t *testing.T) {
	stream := "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"finished\",\"name\":\"lookup\"}}\n\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"cut\",\"name\":\"lookup\"}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"q\\\":\"}}\n\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":4}}\n\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
	var out bytes.Buffer
	if err := copyAnthropicStreamAsResponses(&out, strings.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "event: response.incomplete") || strings.Contains(got, "response.completed") ||
		!strings.Contains(got, `"id":"finished","name":"lookup","status":"completed"`) ||
		!strings.Contains(got, `"id":"cut","name":"lookup","status":"incomplete"`) ||
		!strings.Contains(got, `"incomplete_details":{"reason":"max_output_tokens"}`) || !strings.Contains(got, `"output_tokens":4`) {
		t.Fatalf("wrong terminal event: %s", got)
	}
	db := rawResponsesTestDB(t)
	model := rawResponsesTestModel("https://anthropic.invalid", "anthropic", "/messages")
	usage := newRequestUsageRecorder(db, time.Now(), model, "/v1/responses", "kiro-runtime-responses")
	observed := newRawResponsesUsageBody(io.NopCloser(strings.NewReader(got)), usage, http.StatusOK, true)
	if _, err := io.Copy(io.Discard, observed); err != nil {
		t.Fatal(err)
	}
	_ = observed.Close()
	if rows := rawResponsesUsageItems(t, db); len(rows) != 1 || rows[0].Success || rows[0].OutputTokens != 4 {
		t.Fatalf("wrong parent usage: %+v", rows)
	}
}

func TestConvertAnthropicJSONResponseToolArgumentsAndCacheWrite(t *testing.T) {
	body := `{"id":"msg_1","model":"claude","content":[{"type":"tool_use","id":"call-1","name":"lookup","input":{"q":"x"}}],"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":4,"cache_read_input_tokens":2,"cache_creation_input_tokens":3}}`
	converted, err := convertAnthropicJSONResponse(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	var response map[string]json.RawMessage
	if err := json.Unmarshal(converted, &response); err != nil {
		t.Fatal(err)
	}
	var output []map[string]interface{}
	if err := json.Unmarshal(response["output"], &output); err != nil {
		t.Fatal(err)
	}
	if got, ok := output[0]["arguments"].(string); !ok || got != `{"q":"x"}` {
		t.Fatalf("tool arguments = %#v", output[0]["arguments"])
	}
	if !bytes.Contains(response["usage"], []byte(`"cache_write_tokens":3`)) || !bytes.Contains(response["usage"], []byte(`"cache_creation_input_tokens":3`)) {
		t.Fatalf("cache write usage missing: %s", response["usage"])
	}
	var totals struct {
		Input int `json:"input_tokens"`
		Total int `json:"total_tokens"`
	}
	if err := json.Unmarshal(response["usage"], &totals); err != nil || totals.Input != 15 || totals.Total != 19 {
		t.Fatalf("Anthropic cache tokens outside Responses totals: usage=%s err=%v", response["usage"], err)
	}
	db := rawResponsesTestDB(t)
	model := rawResponsesTestModel("https://anthropic.invalid", "anthropic", "/messages")
	model.InputPrice, model.CacheInputPrice, model.CacheOutputPrice = 1_000_000, 1_000_000, 1_000_000
	record := newRequestUsageRecorder(db, time.Now(), model, "/v1/responses", "kiro-runtime-responses")
	observed := newRawResponsesUsageBody(io.NopCloser(bytes.NewReader(converted)), record, http.StatusOK, false)
	if _, err := io.Copy(io.Discard, observed); err != nil {
		t.Fatal(err)
	}
	_ = observed.Close()
	rows := rawResponsesUsageItems(t, db)
	if len(rows) != 1 || !rows[0].Success || rows[0].InputCost != 10 || rows[0].CacheReadCost != 2 || rows[0].CacheWriteCost != 3 {
		t.Fatalf("ordinary and cached input were not billed separately: %+v", rows)
	}
}

func TestCopyAnthropicStreamAsResponsesPreservesFailureUsage(t *testing.T) {
	for _, tail := range []string{
		"data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\n\n",
		"data: {broken}\n\n",
		"",
	} {
		stream := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":8,\"cache_read_input_tokens\":2}}}\n\n" +
			"data: {\"type\":\"message_delta\",\"delta\":{},\"usage\":{\"output_tokens\":3}}\n\n" + tail
		db := rawResponsesTestDB(t)
		model := rawResponsesTestModel("https://anthropic.invalid", "anthropic", "/messages")
		usage := newRequestUsageRecorder(db, time.Now(), model, "/v1/responses", "kiro-runtime-responses")
		resp, err := adaptRawAnthropicResponse(context.Background(), &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream)),
		})
		if err != nil {
			t.Fatal(err)
		}
		observed := newRawResponsesUsageBody(resp.Body, usage, http.StatusOK, true)
		data, readErr := io.ReadAll(observed)
		_ = observed.Close()
		if readErr == nil || !strings.Contains(string(data), "event: response.failed") {
			t.Errorf("expected Anthropic failure and read error for %q, data=%q err=%v", tail, data, readErr)
		}
		rows := rawResponsesUsageItems(t, db)
		if len(rows) != 1 || rows[0].Success || rows[0].InputTokens != 10 || rows[0].OutputTokens != 3 || rows[0].CacheReadTokens != 2 {
			t.Errorf("failure %q lost usage: %+v", tail, rows)
		}
	}
}

func TestRawAnthropicFailureDistinguishesMissingFromExplicitZeroUsage(t *testing.T) {
	const maxTokens = `"type":"message_delta","delta":{"stop_reason":"max_tokens"}`
	const stop = "data: {\"type\":\"message_stop\"}\n\n"
	const upstreamError = `"type":"error","error":{"type":"overloaded_error"}`
	const zero = `,"usage":{"input_tokens":0,"output_tokens":0}`
	event := func(fields string) string { return "data: {" + fields + "}\n\n" }
	for _, tc := range []struct {
		name, wire, status string
		stream, explicit   bool
	}{
		{"SSE error missing", event(upstreamError), "failed", true, false},
		{"SSE error zero", event(upstreamError + zero), "failed", true, true},
		{"SSE error after reported zero", event(`"type":"message_start","message":{"id":"msg_1"`+zero+"}") + event(upstreamError), "failed", true, true},
		{"SSE max tokens missing", event(maxTokens) + stop, "incomplete", true, false},
		{"SSE max tokens null", event(maxTokens+`,"usage":null`) + stop, "incomplete", true, false},
		{"SSE max tokens zero", event(maxTokens+zero) + stop, "incomplete", true, true},
		{"JSON max tokens missing", `{"id":"msg_1","stop_reason":"max_tokens"}`, "incomplete", false, false},
		{"JSON max tokens empty", `{"id":"msg_1","stop_reason":"max_tokens","usage":{}}`, "incomplete", false, false},
		{"JSON max tokens zero", `{"id":"msg_1","stop_reason":"max_tokens"` + zero + "}", "incomplete", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := rawResponsesTestDB(t)
			f, stats := rawResponsesTestForwarder(t, db)
			model := rawResponsesTestModel("https://anthropic.invalid", "anthropic", "/messages")
			model.ContextWindow = 1000
			record := newRequestUsageRecorder(db, time.Now(), model, "/v1/responses", "kiro-runtime-responses")
			contentType := "application/json"
			if tc.stream {
				contentType = "text/event-stream"
			}
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}},
				Body: io.NopCloser(strings.NewReader(tc.wire))}
			record.observeUpstreamContent(resp, model, model.Endpoint)
			resp, err := f.finalizeRawResponses(t.Context(), resp, record, model, model.Endpoint, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			observed := resp.Body.(*rawResponsesUsageBody)
			body, readErr := io.ReadAll(observed)
			_ = observed.Close()
			if (readErr != nil) != (tc.status == "failed") || !observed.failure ||
				observed.localUsage != (localCompatUsage{ExplicitZero: tc.explicit}) {
				t.Errorf("body=%s err=%v failure=%t usage=%+v, want explicitZero=%t", body, readErr, observed.failure, observed.localUsage, tc.explicit)
			}
			wantSpeed := -1
			if tc.stream && tc.explicit {
				wantSpeed = 0
			}
			rows := rawResponsesUsageItems(t, db)
			snapshot := stats.Snapshot()
			if len(rows) != 1 || rows[0].Success || rows[0].InputTokens != 0 || rows[0].OutputTokens != 0 ||
				rows[0].Credits != 0 || rows[0].SpeedOutputTokens != wantSpeed || snapshot.TotalErrors != 1 || snapshot.Credits != 0 {
				t.Errorf("usage rows=%+v stats=%+v want speed=%d", rows, snapshot, wantSpeed)
			}
			var terminal []byte
			header := ""
			if tc.stream {
				header = "response." + tc.status
				var sse localCompatSSE
				sse.feed(body, func(kind string, data []byte) {
					if kind == header {
						terminal = bytes.Clone(data)
					}
				})
			} else {
				terminal = body
			}
			if len(terminal) == 0 {
				t.Fatalf("missing %s terminal: %s", tc.status, body)
			}
			if !tc.explicit && !bytes.Contains(terminal, []byte(`"usage":null`)) {
				t.Errorf("missing usage was rendered as counters: %s", terminal)
			}
			annotated := withKiroContextUsage(terminal, tc.stream, header, model.ContextWindow)
			if tc.explicit && tc.status == "incomplete" {
				if !bytes.Contains(annotated, []byte(`"kiro:context_usage_percentage":0`)) {
					t.Errorf("explicit zero context usage was lost: %s", annotated)
				}
			} else if !bytes.Equal(annotated, terminal) {
				t.Errorf("failure or missing usage gained a context percentage: %s", annotated)
			}
		})
	}
}

func TestRawAnthropicFailureKeepsReportedUsageFields(t *testing.T) {
	const prior = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12}}}\n\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{},\"usage\":{\"output_tokens\":3}}\n\n"
	const failure = "data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"},\"usage\":"
	const incompleteStream = "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":"
	const stop = "}\n\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, tc := range []struct {
		name, wire, output, percentage string
		stream, streamError            bool
		input, speed, cacheWrite       int
	}{
		{"error without output keeps progress", prior + failure + `{"input_tokens":12}` + "}\n\n", "3", "", true, true, 12, 3, 0},
		{"error with zero output clears only output", prior + failure + `{"output_tokens":0}` + "}\n\n", "0", "", true, true, 12, 0, 0},
		{"error with two explicit zeros", prior + failure + `{"input_tokens":0,"output_tokens":0}` + "}\n\n", "0", "", true, true, 0, 0, 0},
		{"invalid input with zero output", prior + failure + `{"input_tokens":"bad","output_tokens":0}` + "}\n\n", "0", "", true, true, 12, 0, 0},
		{"invalid output with cache write", prior + failure + `{"output_tokens":{},"cache_creation_input_tokens":5}` + "}\n\n", "3", "", true, true, 12, 3, 5},
		{"invalid cache read with valid output", prior + failure + `{"cache_read_input_tokens":true,"output_tokens":7}` + "}\n\n", "7", "", true, true, 12, 7, 0},
		{"default message event with error body", prior + "event: message\n" + failure + `{"output_tokens":0,"cache_creation_input_tokens":5}` + "}\n\n", "0", "", true, true, 12, 0, 5},
		{"complete error without final delimiter", prior + strings.ReplaceAll(failure+"\n"+"data: "+`{"output_tokens":0,"cache_creation_input_tokens":5}}`, "\n", "\r\n"), "0", "", true, true, 12, 0, 5},
		{"max tokens stream missing output", incompleteStream + `{"input_tokens":12}` + stop, "", "", true, false, 12, -1, 0},
		{"max tokens stream zero output", incompleteStream + `{"input_tokens":12,"output_tokens":0}` + stop, "0", "1.2", true, false, 12, 0, 0},
		{"max tokens JSON missing output", `{"id":"msg_1","stop_reason":"max_tokens","usage":{"input_tokens":12}}`, "", "", false, false, 12, -1, 0},
		{"max tokens JSON zero output", `{"id":"msg_1","stop_reason":"max_tokens","usage":{"input_tokens":12,"output_tokens":0}}`, "0", "1.2", false, false, 12, -1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := rawResponsesTestDB(t)
			f, stats := rawResponsesTestForwarder(t, db)
			model := rawResponsesTestModel("https://anthropic.invalid", "anthropic", "/messages")
			model.ContextWindow = 1000
			record := newRequestUsageRecorder(db, time.Now(), model, "/v1/responses", "kiro-runtime-responses")
			media := "application/json"
			if tc.stream {
				media = "text/event-stream"
			}
			var wire bytes.Buffer
			source := io.TeeReader(iotest.DataErrReader(strings.NewReader(tc.wire)), &wire)
			response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(source)}
			record.observeUpstreamContent(response, model, model.Endpoint)
			response, err := f.finalizeRawResponses(t.Context(), response, record, model, model.Endpoint, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if (readErr != nil) != tc.streamError {
				t.Fatalf("read error = %v, body=%s", readErr, body)
			}
			if wire.String() != tc.wire {
				t.Errorf("read %q, want original upstream bytes %q", wire.String(), tc.wire)
			}
			header := ""
			terminal := body
			if tc.stream {
				header = "response.incomplete"
				if tc.streamError {
					header = "response.failed"
				}
				terminal = nil
				var sse localCompatSSE
				sse.feed(body, func(kind string, data []byte) {
					if kind == header {
						terminal = bytes.Clone(data)
					}
				})
			}
			readUsage := func(payload []byte) map[string]json.RawMessage {
				t.Helper()
				var root map[string]json.RawMessage
				if err := json.Unmarshal(payload, &root); err != nil {
					t.Fatalf("missing terminal in %s: %v", body, err)
				}
				if tc.stream {
					root = contentMetricObject(root, "response")
				}
				return contentMetricObject(root, "usage")
			}
			usage := readUsage(terminal)
			if got := string(usage["output_tokens"]); got != tc.output {
				t.Errorf("terminal output_tokens=%q, want %q in %s", got, tc.output, terminal)
			}
			if tc.cacheWrite > 0 && string(usage["cache_creation_input_tokens"]) != strconv.Itoa(tc.cacheWrite) {
				t.Errorf("terminal cache write missing from %s", terminal)
			}
			if _, present := contentMetricObject(usage, "input_tokens_details")["cached_tokens"]; present {
				t.Errorf("terminal reports cache read without a valid upstream count: %s", terminal)
			}
			annotated := withKiroContextUsage(terminal, tc.stream, header, model.ContextWindow)
			if got := string(readUsage(annotated)[kiroContextUsageKey]); got != tc.percentage {
				t.Errorf("context percentage=%q, want %q in %s", got, tc.percentage, annotated)
			}
			output, _ := strconv.Atoi(tc.output)
			rows := rawResponsesUsageItems(t, db)
			totalInput := tc.input + tc.cacheWrite
			wantCredits := store.CalculateCredits(totalInput, output, 0, tc.cacheWrite, model)
			if len(rows) != 1 || rows[0].Success || rows[0].InputTokens != totalInput || rows[0].OutputTokens != output ||
				rows[0].CacheReadTokens != 0 || rows[0].CacheWriteTokens != tc.cacheWrite ||
				rows[0].SpeedOutputTokens != tc.speed || rows[0].Credits != wantCredits || stats.Snapshot().Credits != wantCredits {
				t.Errorf("usage=%+v stats=%+v, want speed=%d credits=%g", rows, stats.Snapshot(), tc.speed, wantCredits)
			}
		})
	}
}

func TestKiroAnthropicFailureSettlesReportedUsage(t *testing.T) {
	db := rawResponsesTestDB(t)
	f, stats := rawResponsesTestForwarder(t, db)
	model := rawResponsesTestModel("https://anthropic.invalid", "anthropic", "/messages")
	pre := rawResponsesTestPre(db, model, "/generateAssistantResponse", "{}")
	logger, err := NewTrafficLogger(filepath.Join(t.TempDir(), "kiro.log"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(logger.Close)
	const wire = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12}}}\n\n" +
		"data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":3}}\n\n" +
		"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"},\n" +
		"data: \"usage\":{\"input_tokens\":\"invalid\",\"output_tokens\":0,\"cache_creation_input_tokens\":5}}\n\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
	response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(wire))}
	pre.usage.observeUpstreamContent(response, model, model.Endpoint)
	response, err = f.wrapKiroStream(t.Context(), response, pre, model, logger, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || !bytes.Contains(body, []byte("upstream_stream_interrupted")) || bytes.Contains(body, []byte("meteringEvent")) {
		t.Fatalf("unexpected Kiro failure frames: body=%q err=%v", body, err)
	}
	rows := rawResponsesUsageItems(t, db)
	wantCredits := store.CalculateCredits(17, 0, 0, 5, model)
	if len(rows) != 1 || rows[0].Success || rows[0].SpeedOutputTokens != 0 || rows[0].InputTokens != 17 ||
		rows[0].OutputTokens != 0 || rows[0].CacheWriteTokens != 5 || rows[0].Credits != wantCredits ||
		stats.Snapshot().Credits != wantCredits || stats.Snapshot().TotalErrors != 1 {
		t.Fatalf("Kiro failure settlement rows=%+v stats=%+v, want 17/0/0/5, speed=0, credits=%g", rows, stats.Snapshot(), wantCredits)
	}
}

func TestCopyAnthropicStreamAsResponsesOrdersToolsAndPreservesError(t *testing.T) {
	stream := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-1\",\"model\":\"claude\",\"usage\":{\"input_tokens\":1}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call-2\",\"name\":\"second\"}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call-1\",\"name\":\"first\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"x\\\":1}\"}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":2,\"cache_creation_input_tokens\":3}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	var out bytes.Buffer
	if err := copyAnthropicStreamAsResponses(&out, strings.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	doneStart := strings.Index(text, "event: response.output_item.done")
	if doneStart < 0 {
		t.Fatalf("tool done events are missing: %s", text)
	}
	firstDone := text[doneStart:]
	secondDoneStart := strings.Index(firstDone[1:], "event: response.output_item.done")
	if secondDoneStart < 0 {
		t.Fatalf("second tool done event is missing: %s", text)
	}
	secondDoneStart++
	if !strings.Contains(firstDone[:secondDoneStart], `"call_id":"call-1"`) || !strings.Contains(firstDone[secondDoneStart:], `"call_id":"call-2"`) {
		t.Fatalf("tool done events are not ordered: %s", text)
	}
	if !strings.Contains(text, `"name":"first"`) || !strings.Contains(text, `"cache_write_tokens":3`) {
		t.Fatalf("converted stream missing tool or usage fields: %s", text)
	}
	var failed bytes.Buffer
	err := copyAnthropicStreamAsResponses(&failed, strings.NewReader("data: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"slow down\"}}\n\n"))
	if err == nil || !strings.Contains(failed.String(), `"message":"slow down"`) || !strings.Contains(failed.String(), `"type":"rate_limit_error"`) {
		t.Fatalf("error event was not preserved: err=%v body=%s", err, failed.String())
	}
}
