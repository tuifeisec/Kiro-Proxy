package converter

import (
	"io"
	"strings"
	"testing"
)

func runResponsesFrames(t *testing.T, sse string) (*ResponsesStreamConverter, []decodedFrame) {
	t.Helper()
	sc := NewResponsesStreamConverter(io.NopCloser(strings.NewReader(sse)), "model", 200000, 0, 0, 0, 0, 1)
	out, err := io.ReadAll(sc)
	if err != nil {
		t.Fatalf("read converted stream: %v", err)
	}
	return sc, decodeFrames(t, out)
}

const (
	responsesFunctionCallEvents = "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"read_file\",\"arguments\":\"{}\"}}\n\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"read_file\",\"arguments\":\"{}\"}}\n\n"
	responsesCompletedEvent = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\"}}\n\n"
)

func responsesTextDelta(delta string) string {
	return "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"delta\":" + delta + "}\n\n"
}

func TestResponsesStreamUnparseableEventFailsFast(t *testing.T) {
	tests := []struct {
		name  string
		event string
	}{
		{name: "known event invalid JSON", event: "event: response.output_text.delta\ndata: {\"delta\":\"cut\n\n"},
		{name: "known event wrong delta type", event: responsesTextDelta(`{"text":"x"}`)},
		{name: "completed with wrong usage type", event: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":\"many\"}}}\n\n"},
		{name: "unknown event not JSON", event: "event: response.vendor_ping\ndata: not json\n\n"},
		{name: "untyped event not JSON", event: "data: <html>bad gateway</html>\n\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc, frames := runResponsesFrames(t, responsesTextDelta(`"partial"`)+tt.event+responsesCompletedEvent)
			assertControlledFailure(t, frames)
			if sc.Outcome() != StreamOutcomeUpstreamProtocolFailure {
				t.Fatalf("outcome = %s", sc.Outcome())
			}
			if message := exceptionMessage(t, frames); !strings.Contains(message, "无法解析上游 Responses 流事件") {
				t.Fatalf("exception message = %q", message)
			}
			if err := sc.Error(); err == nil || !strings.Contains(err.Error(), "无法解析上游 Responses 流事件") {
				t.Fatalf("Error() = %v", err)
			}
		})
	}
}

func TestResponsesStreamIgnoresUnknownJSONEvents(t *testing.T) {
	sse := "event: response.vendor_ping\ndata: {\"type\":\"response.vendor_ping\"}\n\n" + responsesTextDelta(`"ok"`) + responsesCompletedEvent
	sc, frames := runResponsesFrames(t, sse)
	if sc.Outcome() != StreamOutcomeCompleted || concatText(frames) != "ok" {
		t.Fatalf("outcome=%s content=%q", sc.Outcome(), concatText(frames))
	}
}

func TestResponsesStreamMessageEnvelope(t *testing.T) {
	sse := responsesTextDelta(`"ok"`) + responsesFunctionCallEvents + responsesCompletedEvent
	sse = strings.NewReplacer("event: response.output_text.delta", "event: message", "event: response.output_item.added", "event: message",
		"event: response.output_item.done", "event: message", "event: response.completed", "event: message").Replace(sse)
	sc, frames := runResponsesFrames(t, sse)
	if sc.Outcome() != StreamOutcomeCompleted || concatText(frames) != "ok" || countEvent(frames, "toolUseEvent") != 3 {
		t.Fatalf("outcome=%s frames=%+v", sc.Outcome(), frames)
	}
}

func TestResponsesStreamUsesTextDoneOnlyForPartsWithoutDeltas(t *testing.T) {
	sse := responsesTextDelta(`"first"`) +
		"data: {\"type\":\"response.output_text.done\",\"item_id\":\"msg_1\",\"content_index\":0,\"text\":\"first\"}\n\n" +
		"data: {\"type\":\"response.output_text.done\",\"item_id\":\"msg_1\",\"content_index\":1,\"text\":\" second\"}\n\n" +
		"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_2\",\"output_index\":1,\"delta\":\" third\"}\n\n" +
		"data: {\"type\":\"response.output_text.done\",\"output_index\":1,\"text\":\" third\"}\n\n" + responsesCompletedEvent
	sc, frames := runResponsesFrames(t, sse)
	if sc.Outcome() != StreamOutcomeCompleted || concatText(frames) != "first second third" {
		t.Fatalf("outcome=%s content=%q", sc.Outcome(), concatText(frames))
	}
}

func TestResponsesStreamToolWithOnlyItemDone(t *testing.T) {
	sse := "data: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"read_file\",\"arguments\":\"{}\"}}\n\n" +
		responsesCompletedEvent
	_, frames := runResponsesFrames(t, sse)
	if countEvent(frames, "toolUseEvent") != 3 || frames[1].payload != `{"toolUseId":"call_1","name":"read_file"}` {
		t.Fatalf("expected start, input and stop frames: %+v", frames)
	}
	if !strings.Contains(frames[4].payload, `"stopReason":"TOOL_USE"`) {
		t.Fatalf("expected TOOL_USE terminal: %+v", frames)
	}
}

func TestResponsesStreamNamesTextPartsByItemBeforeIndex(t *testing.T) {
	sse := "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"A\",\"output_index\":0,\"delta\":\"first\"}\n\n" +
		"data: {\"type\":\"response.output_text.done\",\"item_id\":\"B\",\"text\":\" second\"}\n\n" +
		"data: {\"type\":\"response.output_text.done\",\"item_id\":\"C\",\"output_index\":0,\"text\":\" third\"}\n\n" + responsesCompletedEvent
	_, frames := runResponsesFrames(t, sse)
	if got := concatText(frames); got != "first second third" {
		t.Fatalf("content=%q", got)
	}
}

func TestResponsesStreamUnknownToolDeltaDoesNotUseDifferentActiveTool(t *testing.T) {
	sse := "data: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"item_a\",\"type\":\"function_call\",\"call_id\":\"call_a\",\"name\":\"one\"}}\n\n" +
		"data: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"item_b\",\"delta\":\"{\\\"b\\\":2}\"}\n\n" +
		"data: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"item_c\",\"type\":\"function_call\",\"call_id\":\"call_c\",\"name\":\"three\"}}\n\n" +
		"data: {\"type\":\"response.function_call_arguments.delta\",\"call_id\":\"call_c\",\"delta\":\"{\\\"c\\\":3}\"}\n\n" +
		"data: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"item_b\",\"type\":\"function_call\",\"call_id\":\"call_b\",\"name\":\"two\"}}\n\n" +
		"data: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"item_a\",\"type\":\"function_call\",\"call_id\":\"call_a\",\"name\":\"one\",\"arguments\":\"{\\\"a\\\":1}\"}}\n\n" + responsesCompletedEvent
	sc, frames := runResponsesFrames(t, sse)
	if sc.Outcome() != StreamOutcomeCompleted || countEvent(frames, "toolUseEvent") != 9 ||
		!strings.Contains(frames[7].payload, `"input":"{\"a\":1}"`) ||
		frames[4].payload != `{"toolUseId":"call_b","name":"two"}` || !strings.Contains(frames[5].payload, `"input":"{\"b\":2}"`) {
		t.Fatalf("outcome=%s frames=%+v", sc.Outcome(), frames)
	}
}

func TestResponsesStreamToolWithOnlyArgumentsDoneClosesAtCompletion(t *testing.T) {
	sse := "data: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"read_file\"}}\n\n" +
		"data: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"arguments\":\"{\\\"x\\\":1}\"}\n\n" + responsesCompletedEvent
	_, frames := runResponsesFrames(t, sse)
	if countEvent(frames, "toolUseEvent") != 3 || !strings.Contains(frames[2].payload, `"input":"{\"x\":1}"`) ||
		!strings.Contains(frames[3].payload, `"stop":true`) || !strings.Contains(frames[4].payload, `"stopReason":"TOOL_USE"`) {
		t.Fatalf("expected full tool with arguments and stop: %+v", frames)
	}
}

func TestResponsesStreamArgumentsDoneBeforeItemDone(t *testing.T) {
	sse := "data: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"arguments\":\"{\\\"x\\\":1}\"}\n\n" +
		"data: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"read_file\"}}\n\n" + responsesCompletedEvent
	_, frames := runResponsesFrames(t, sse)
	if countEvent(frames, "toolUseEvent") != 3 || !strings.Contains(frames[2].payload, `"input":"{\"x\":1}"`) {
		t.Fatalf("missing arguments before tool stop: %+v", frames)
	}
}

func TestResponsesStreamPlaceholderPreservesEarlyArguments(t *testing.T) {
	for _, suffix := range []string{"added", "done"} {
		sse := "data: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"arguments\":\"{\\\"x\\\":1}\"}\n\n" +
			"data: " + `{"type":"response.output_item.` + suffix + `","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read_file","arguments":"{ }"}}` + "\n\n" + responsesCompletedEvent
		_, frames := runResponsesFrames(t, sse)
		if countEvent(frames, "toolUseEvent") != 3 || !strings.Contains(frames[2].payload, `"input":"{\"x\":1}"`) {
			t.Errorf("item.%s overwrote early arguments: %+v", suffix, frames)
		}
	}
}

func TestResponsesStreamAddedPlaceholderDoesNotConsumeArgumentsDone(t *testing.T) {
	sse := "data: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"lookup\",\"arguments\":\"{}\"}}\n\n" +
		"data: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"arguments\":\"{\\\"x\\\":1}\"}\n\n" + responsesCompletedEvent
	_, frames := runResponsesFrames(t, sse)
	if countEvent(frames, "toolUseEvent") != 3 || !strings.Contains(frames[2].payload, `"input":"{\"x\":1}"`) {
		t.Fatalf("added placeholder consumed real arguments: %+v", frames)
	}
}

func TestResponsesStreamRejectsCompletedEnvelopeWithFailure(t *testing.T) {
	for _, fields := range []string{`"status":"incomplete"`, `"status":"failed"`, `"error":{"code":"server_error","message":"PRIVATE_PROBE_MESSAGE"}`} {
		sse := "data: " + `{"type":"response.completed","response":{"usage":{"output_tokens":3},` + fields + "}}\n\n"
		sc, frames := runResponsesFrames(t, sse)
		outcome := sc.Outcome()
		_, tokens := sc.Usage()
		err := sc.Error()
		if outcome != StreamOutcomeUpstreamProtocolFailure || countEvent(frames, "metadataEvent") != 0 ||
			countEvent(frames, "exceptionEvent") != 1 || tokens != 3 || strings.Contains(err.Error(), "PRIVATE_PROBE_MESSAGE") {
			t.Errorf("failure=%q outcome=%s tokens=%d err=%v frames=%+v", fields, outcome, tokens, err, frames)
		}
	}
}

func TestResponsesStreamSplitsLeadingThinkTag(t *testing.T) {
	sse := responsesTextDelta(`"\n<thi"`) + responsesTextDelta(`"nk>look first</th"`) + responsesTextDelta(`"ink>\nLooking."`) +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"msg_1\",\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"ignored\"}]}}\n\n" +
		responsesFunctionCallEvents + responsesCompletedEvent
	sc, frames := runResponsesFrames(t, sse)
	if got := concatText(frames); got != "Looking." {
		t.Fatalf("visible content = %q", got)
	}
	trace := sc.ReasoningTrace()
	if trace.Text != "look first" || trace.WireField != ThinkTagWireField {
		t.Fatalf("trace = %+v", trace)
	}
}

func TestResponsesStreamUnclosedThinkFlushedAtToolCall(t *testing.T) {
	sse := responsesTextDelta(`"<think>never closed"`) + responsesFunctionCallEvents + responsesCompletedEvent
	sc, frames := runResponsesFrames(t, sse)
	if got := concatText(frames); got != "" {
		t.Fatalf("unclosed think leaked into content: %q", got)
	}
	if trace := sc.ReasoningTrace(); trace.Text != "never closed" {
		t.Fatalf("trace = %+v", trace)
	}
}

func TestResponsesStreamIndependentReasoningKeepsThinkTag(t *testing.T) {
	sse := "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"rs_1\",\"type\":\"reasoning\"}}\n\n" +
		"event: response.reasoning_text.delta\ndata: {\"type\":\"response.reasoning_text.delta\",\"item_id\":\"rs_1\",\"delta\":\"native\"}\n\n" +
		responsesTextDelta(`"<think>quoted</think>"`) + responsesFunctionCallEvents + responsesCompletedEvent
	sc, frames := runResponsesFrames(t, sse)
	if got := concatText(frames); got != "<think>quoted</think>" {
		t.Fatalf("content = %q", got)
	}
	if trace := sc.ReasoningTrace(); trace.Text != "native" || trace.WireField != "reasoning_text" {
		t.Fatalf("trace = %+v", trace)
	}
}
