package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRawResponsesChatInterleavedToolsRemainSeparateForKiro(t *testing.T) {
	// The installed Kiro consumer associates all argument deltas with the
	// most recently added call rather than looking up delta.item_id.
	chunks := []string{
		`{"id":"chat-multi","model":"chat-model","choices":[{"delta":{"content":"working","tool_calls":[{"index":0,"id":"call-a","function":{"name":"first","arguments":"{\"a\":"}},{"index":1,"id":"call-b","function":{"name":"second","arguments":"{\"b\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"2}"}},{"index":0,"function":{"arguments":"1}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`,
	}
	var upstream strings.Builder
	for _, chunk := range chunks {
		upstream.WriteString("data: " + chunk + "\n\n")
	}
	upstream.WriteString("data: [DONE]\n\n")
	recorder := httptest.NewRecorder()
	usage, _, assistant, err := copyChatStreamAsResponsesWithState(context.Background(), recorder, strings.NewReader(upstream.String()))
	if err != nil {
		t.Fatal(err)
	}
	current := ""
	arguments := map[string]string{}
	names := map[string]string{}
	done := map[string]bool{}
	completed := false
	scanner := bufio.NewScanner(strings.NewReader(recorder.Body.String()))
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
			Item  struct {
				CallID string `json:"call_id"`
				Name   string `json:"name"`
			} `json:"item"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			t.Fatal(err)
		}
		switch event.Type {
		case "response.output_item.added":
			if current != "" && !done[current] {
				t.Fatalf("second call started before the previous call ended: %s", recorder.Body.String())
			}
			current = event.Item.CallID
			names[current] = event.Item.Name
		case "response.function_call_arguments.delta":
			if current == "" || done[current] {
				t.Fatal("argument delta without an open call")
			}
			arguments[current] += event.Delta
		case "response.output_item.done":
			if current != event.Item.CallID {
				t.Fatal("tool done did not match the current Kiro call")
			}
			done[current] = true
		case "response.completed":
			completed = true
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if arguments["call-a"] != `{"a":1}` || arguments["call-b"] != `{"b":2}` || names["call-a"] != "first" || names["call-b"] != "second" || !done["call-a"] || !done["call-b"] || !completed {
		t.Fatalf("Kiro received mixed or incomplete tool calls: args=%v names=%v done=%v completed=%v", arguments, names, done, completed)
	}
	if usage.InputTokens != 7 || usage.OutputTokens != 3 || len(assistant["tool_calls"].([]interface{})) != 2 {
		t.Fatalf("usage or assistant tool state changed: usage=%+v assistant=%+v", usage, assistant)
	}
}

func TestRawResponsesChatToolsWithSharedOrMissingIndex(t *testing.T) {
	for _, index := range []string{`"index":0,`, ""} {
		stream := "data: " + `{"choices":[{"delta":{"tool_calls":[{` + index + `"id":"a","function":{"name":"one","arguments":"{\"a\":"}},{` + index + `"id":"b","function":{"name":"two","arguments":"{\"b\":"}}]}}]}` + "\n\n" +
			"data: " + `{"choices":[{"delta":{"tool_calls":[{` + index + `"id":"b","function":{"arguments":"2}"}},{` + index + `"id":"a","function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
		recorder := httptest.NewRecorder()
		_, _, assistant, err := copyChatStreamAsResponsesWithState(context.Background(), recorder, strings.NewReader(stream))
		if err != nil {
			t.Fatal(err)
		}
		calls, _ := json.Marshal(assistant["tool_calls"])
		want := `[{"function":{"arguments":"{\"a\":1}","name":"one"},"id":"a","type":"function"},{"function":{"arguments":"{\"b\":2}","name":"two"},"id":"b","type":"function"}]`
		if string(calls) != want || strings.Count(recorder.Body.String(), "event: response.output_item.done") != 2 {
			t.Fatalf("index field %q: tool state=%s, SSE=%s", index, calls, recorder.Body)
		}
	}
}

func TestRawResponsesChatReasoningAndDoneCompletes(t *testing.T) {
	stream := "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking\"}}]}\n\ndata: [DONE]\n\n"
	recorder := httptest.NewRecorder()
	if _, err := copyChatStreamAsResponses(recorder, strings.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(recorder.Body.String(), "event: response.completed") {
		t.Fatalf("completion missing: %s", recorder.Body)
	}
}

func TestRawResponsesChatToolBindsLateID(t *testing.T) {
	stream := "data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"lookup","arguments":"{\"a\":"}}]}}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_actual","function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
	recorder := httptest.NewRecorder()
	_, _, assistant, err := copyChatStreamAsResponsesWithState(context.Background(), recorder, strings.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	calls, _ := json.Marshal(assistant["tool_calls"])
	sse := recorder.Body.String()
	if string(calls) != `[{"function":{"arguments":"{\"a\":1}","name":"lookup"},"id":"call_actual","type":"function"}]` ||
		strings.Count(sse, "event: response.output_item.added") != 1 || strings.Contains(sse, `"call_0"`) {
		t.Fatalf("tool state=%s, SSE=%s", calls, sse)
	}
}

func TestRawResponsesChatKnownToolBindsLaterIndex(t *testing.T) {
	stream := "data: " + `{"choices":[{"delta":{"tool_calls":[{"id":"call_actual","function":{"name":"lookup","arguments":"{\"a\":"}}]}}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_actual","function":{"arguments":"1"}}]}}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
	recorder := httptest.NewRecorder()
	_, _, assistant, err := copyChatStreamAsResponsesWithState(context.Background(), recorder, strings.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	calls, _ := json.Marshal(assistant["tool_calls"])
	if string(calls) != `[{"function":{"arguments":"{\"a\":1}","name":"lookup"},"id":"call_actual","type":"function"}]` ||
		strings.Count(recorder.Body.String(), "event: response.output_item.added") != 1 {
		t.Fatalf("tool state=%s, SSE=%s", calls, recorder.Body)
	}
}

func TestRawResponsesChatToolKeepsIdentityWhenIndexArrivesSeparately(t *testing.T) {
	stream := "data: " + `{"choices":[{"delta":{"tool_calls":[{"id":"call_actual","function":{"name":"lookup","arguments":"{\"a\":"}}]}}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":2,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
	recorder := httptest.NewRecorder()
	_, _, assistant, err := copyChatStreamAsResponsesWithState(t.Context(), recorder, strings.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	calls, _ := json.Marshal(assistant["tool_calls"])
	if string(calls) != `[{"function":{"arguments":"{\"a\":1}","name":"lookup"},"id":"call_actual","type":"function"}]` ||
		strings.Count(recorder.Body.String(), "event: response.output_item.added") != 1 {
		t.Errorf("calls=%s SSE=%s", calls, recorder.Body)
	}
}

func TestRawResponsesChatDoesNotMergeSeparatelyDeclaredTools(t *testing.T) {
	stream := "data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"first","arguments":"{\"a\":"}}]}}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"tool_calls":[{"id":"call_0","function":{"name":"second","arguments":"{\"b\":"}}]}}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"tool_calls":[{"id":"call_0","index":1,"function":{"arguments":"2}"}},{"id":"actual_first","index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
	recorder := httptest.NewRecorder()
	_, _, assistant, err := copyChatStreamAsResponsesWithState(t.Context(), recorder, strings.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	calls, _ := json.Marshal(assistant["tool_calls"])
	want := `[{"function":{"arguments":"{\"a\":1}","name":"first"},"id":"actual_first","type":"function"},{"function":{"arguments":"{\"b\":2}","name":"second"},"id":"call_0","type":"function"}]`
	if string(calls) != want {
		t.Fatalf("separate declarations were merged: calls=%s, SSE=%s", calls, recorder.Body)
	}
}

func TestRawResponsesChatDoesNotMergeNewIDWithoutSharedIndex(t *testing.T) {
	for _, secondIndex := range []string{"", `"index":1,`} {
		stream := "data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"first","arguments":"{\"a\":"}}]}}]}` + "\n\n" +
			"data: " + `{"choices":[{"delta":{"tool_calls":[{` + secondIndex + `"id":"call_0","function":{"arguments":"{\"b\":"}}]}}]}` + "\n\n" +
			"data: " + `{"choices":[{"delta":{"tool_calls":[{"id":"actual_first","index":0,"function":{"arguments":"1}"}},{"id":"call_0","index":1,"function":{"name":"second","arguments":"2}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
		recorder := httptest.NewRecorder()
		_, _, assistant, err := copyChatStreamAsResponsesWithState(t.Context(), recorder, strings.NewReader(stream))
		if err != nil {
			t.Errorf("index=%q: %v", secondIndex, err)
			continue
		}
		calls, _ := json.Marshal(assistant["tool_calls"])
		want := `[{"function":{"arguments":"{\"a\":1}","name":"first"},"id":"actual_first","type":"function"},{"function":{"arguments":"{\"b\":2}","name":"second"},"id":"call_0","type":"function"}]`
		if string(calls) != want || strings.Count(recorder.Body.String(), "event: response.output_item.added") != 2 {
			t.Errorf("index=%q: calls=%s, SSE=%s", secondIndex, calls, recorder.Body)
		}
	}
}

func TestRawResponsesChatDoesNotEmitSyntheticDuplicateCallID(t *testing.T) {
	stream := "data: " + `{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_0","function":{"name":"known","arguments":"{}"}},{"index":0,"function":{"name":"unidentified","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"completion_tokens":3}}` + "\n\n"
	recorder := httptest.NewRecorder()
	_, _, assistant, err := copyChatStreamAsResponsesWithState(t.Context(), recorder, strings.NewReader(stream))
	sse := recorder.Body.String()
	if err == nil || assistant != nil || strings.Contains(sse, `"unidentified"`) || !strings.Contains(sse, "event: response.failed") ||
		!strings.Contains(sse, `"output_tokens":3`) {
		t.Fatalf("unidentified tool escaped as a real call: assistant=%v err=%v SSE=%s", assistant, err, sse)
	}
}

func TestRawResponsesChatIncompleteOmitsToolWithoutRealID(t *testing.T) {
	stream := "data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"unidentified","arguments":"{"}}]},"finish_reason":"length"}],"usage":{"completion_tokens":3}}` + "\n\n"
	recorder := httptest.NewRecorder()
	usage, _, assistant, err := copyChatStreamAsResponsesWithState(t.Context(), recorder, strings.NewReader(stream))
	sse := recorder.Body.String()
	if !errors.Is(err, errChatResponsesIncomplete) || usage.OutputTokens != 3 || assistant != nil ||
		strings.Contains(sse, `"unidentified"`) || !strings.Contains(sse, "event: response.incomplete") {
		t.Fatalf("unidentified tool changed incomplete terminal: usage=%+v err=%v SSE=%s", usage, err, sse)
	}
}

func TestRawResponsesChatRejectsAnonymousDeltaForCollidingIndex(t *testing.T) {
	stream := "data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"one","arguments":"{\"a\":"}},{"index":0,"id":"b","function":{"name":"two","arguments":"{\"b\":"}}]}}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"2}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
	recorder := httptest.NewRecorder()
	_, _, _, err := copyChatStreamAsResponsesWithState(context.Background(), recorder, strings.NewReader(stream))
	if err == nil || !strings.Contains(recorder.Body.String(), "event: response.failed") ||
		strings.Contains(recorder.Body.String(), "event: response.completed") {
		t.Fatalf("ambiguous fragment was accepted: err=%v, SSE=%s", err, recorder.Body)
	}
}

func TestRawResponsesChatGroupFailureDoesNotReplayOrReportSuccess(t *testing.T) {
	for _, upstreamBody := range []string{
		"data: {\"error\":{\"message\":\"PRIVATE_UPSTREAM_MESSAGE\"}}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n",
	} {
		t.Run(upstreamBody, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/chat/completions" {
					http.Error(w, "unexpected endpoint", http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, upstreamBody)
			}))
			defer upstream.Close()
			db := rawResponsesTestDB(t)
			f, stats := rawResponsesTestForwarder(t, db)
			first, second := autoGroupRawModels()
			first.BaseURL, first.Endpoint = upstream.URL, "/chat/completions"
			second.BaseURL = upstream.URL
			route := autoGroupRawRoute(first, second)
			body := `{"model":"auto","stream":true,"input":[{"role":"user","content":"test"}]}`
			req := httptest.NewRequest(http.MethodPost, "http://runtime.local/v1/responses", strings.NewReader(body))
			pre := rawResponsesTestPre(db, nil, req.URL.Path, body)
			resp, err := f.ForwardRawResponses(req, pre, route, autoGroupMockLogger(t))
			if err != nil {
				t.Fatal(err)
			}
			data, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr == nil || !strings.Contains(string(data), "response.failed") || strings.Contains(string(data), "response.completed") {
				t.Fatalf("failed Chat stream became a success: body=%s err=%v", data, readErr)
			}
			rows := rawResponsesUsageItems(t, db)
			if calls.Load() != 1 || len(rows) != 1 || rows[0].Success || rows[0].ErrorMessage == "" || strings.Contains(rows[0].ErrorMessage, "PRIVATE_UPSTREAM_MESSAGE") {
				t.Fatalf("failure replayed or was recorded incorrectly: calls=%d usage=%+v", calls.Load(), rows)
			}
			if f.load.snapshot()[first.ID] != 0 || f.load.snapshot()[second.ID] != 0 || autoGroupHealthFailures(f, first) != 1 || stats.Snapshot().TotalErrors != 1 {
				t.Fatal("failed Chat stream leaked capacity or changed group accounting")
			}
		})
	}
}

func TestRawResponsesChatEmptyTerminalDoesNotReportSuccess(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "bare DONE", body: "data: [DONE]\n\n"},
		{name: "invalid JSON before DONE", body: "data: {invalid}\n\ndata: [DONE]\n\n"},
		{name: "unknown JSON before DONE", body: "data: {\"unknown\":true}\n\ndata: [DONE]\n\n"},
		{name: "role-only choice before DONE", body: "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: [DONE]\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			_, _, _, err := copyChatStreamAsResponsesWithState(context.Background(), recorder, strings.NewReader(tc.body))
			if err == nil || !strings.Contains(recorder.Body.String(), "response.failed") || strings.Contains(recorder.Body.String(), "response.completed") {
				t.Fatalf("empty or invalid Chat stream became a success: body=%s err=%v", recorder.Body.String(), err)
			}
		})
	}
}
