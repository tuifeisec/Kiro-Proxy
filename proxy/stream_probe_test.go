package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestReadUntilValidSSEEventAcceptsResponsesMetadata(t *testing.T) {
	stream := "event: response.created\r\ndata: {\"type\":\"response.created\"}\r\n\r\n" +
		": heartbeat\r\n\r\n" +
		"event: response.output_text.delta\r\ndata: {\"type\":\"response.output_text.delta\",\r\ndata: \"delta\":\"ok\"}\r\n\r\n"

	prefix, err := readUntilValidSSEEvent(strings.NewReader(stream), sseProbeResponses, len(stream)+1)
	if err != nil {
		t.Fatalf("probe stream: %v", err)
	}
	if string(prefix) != stream {
		t.Fatalf("buffered prefix changed:\n%s", prefix)
	}
}

func TestProbeSSEPrecommitReplaysSplitCRLFAndLFBytes(t *testing.T) {
	for _, newline := range []string{"\r", "\r\n", "\n"} {
		stream := strings.Join([]string{
			": keepalive", "", "event: message", `data: {"type":"response.created",`,
			`data: "response":{"id":"r"}}`, "", "event: response.completed", `data: {"type":"response.completed"}`, "", "",
		}, newline)
		resp := &http.Response{Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(stream)))}
		err := probeSSEPrecommit(t.Context(), resp, "openai", "/responses", time.Second, len(stream))
		if err != nil {
			t.Errorf("newline=%q: probe failed: %v", newline, err)
			continue
		}
		replayed, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || string(replayed) != stream {
			t.Errorf("newline=%q: replay=%q err=%v", newline, replayed, err)
		}
	}
}

func TestReadUntilValidSSEEventCommitsBeforeFailureAfterMetadata(t *testing.T) {
	stream := "event: response.created\ndata: {\"type\":\"response.created\"}\n\n" +
		"event: response.failed\ndata: {\"type\":\"response.failed\"}\n\n"

	_, err := readUntilValidSSEEvent(strings.NewReader(stream), sseProbeResponses, len(stream)+1)
	if err != nil {
		t.Fatalf("metadata should commit the response before the later failure: %v", err)
	}
}

func TestProbeSSEPrecommitAcceptsAndReplaysLargeQueuedResponses(t *testing.T) {
	queued := "event: response.queued\r\ndata: " + `{"type":"response.queued","response":{"status":"queued","vendor":"` +
		strings.Repeat("x", 70<<10) + "\"}}\r\n\r\n"
	wire := queued + "event: response.failed\r\ndata: {\"type\":\"response.failed\"}\r\n\r\n"
	resp := &http.Response{Body: io.NopCloser(strings.NewReader(wire))}
	if err := probeSSEPrecommit(t.Context(), resp, "openai", "/responses", time.Second, len(wire)); err != nil {
		t.Fatalf("queued event did not commit before the later failure: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(got) != wire {
		t.Fatalf("queued stream bytes changed: length=%d err=%v", len(got), err)
	}
}

func TestResponsesProbeRedactsFailureAndPreservesReadBytes(t *testing.T) {
	stream := "event: response.failed\ndata: " +
		`{"type":"response.failed","response":{"error":{"code":"server_error","message":"PRIVATE_PROBE_MESSAGE"}}}` + "\n\n"
	prefix, err := readUntilValidSSEEvent(strings.NewReader(stream), sseProbeResponses, len(stream))
	if !errors.Is(err, errSSEPrecommitUpstream) || strings.Contains(err.Error(), "PRIVATE_PROBE_MESSAGE") ||
		!strings.Contains(err.Error(), "code=server_error") || string(prefix) != stream {
		t.Fatalf("failure classification or wire bytes changed: error=%v, prefix=%q", err, prefix)
	}
}

func TestResponsesProbeRejectsCompletedEnvelopeWithFailure(t *testing.T) {
	for _, fields := range []string{
		`"status":"incomplete"`,
		`"status":"failed","incomplete_details":{"reason":12}`,
		`"error":{"code":"server_error","message":"PRIVATE_PROBE_MESSAGE"},"incomplete_details":[]`,
	} {
		stream := "event: response.completed\ndata: " + `{"type":"response.completed","response":{` + fields + "}}\n\n"
		prefix, err := readUntilValidSSEEvent(strings.NewReader(stream), sseProbeResponses, len(stream))
		if !errors.Is(err, errSSEPrecommitUpstream) || string(prefix) != stream || strings.Contains(err.Error(), "PRIVATE_PROBE_MESSAGE") {
			t.Fatalf("failure=%q err=%v prefix=%q", fields, err, prefix)
		}
	}
}

func TestResponsesProbeRejectsTopLevelTerminalFailure(t *testing.T) {
	for _, fields := range []string{
		`"status":"failed"`,
		`"status":"incomplete"`,
		`"status":{},"error":{"code":"server_error","message":"PRIVATE_PROBE_MESSAGE"}`,
	} {
		stream := "event: response.completed\rdata: {" + fields +
			`,"response":{"status":"completed","usage":{"input_tokens":12,"output_tokens":3}}}` + "\r\r"
		prefix, err := readUntilValidSSEEvent(strings.NewReader(stream), sseProbeResponses, len(stream))
		var failure *responsesPrecommitError
		if !errors.As(err, &failure) || failure.usage.InputTokens != 12 || failure.usage.OutputTokens != 3 ||
			strings.Contains(err.Error(), "PRIVATE_PROBE_MESSAGE") || string(prefix) != stream {
			t.Errorf("failure=%q err=%v prefix=%q", fields, err, prefix)
		}
	}
}

func TestResponsesProbeRecognizesBareFailureStatus(t *testing.T) {
	for _, newline := range []string{"\r", "\r\n"} {
		wire := `data: {"status":"failed","usage":{"output_tokens":7}}` + newline + newline
		reader := iotest.OneByteReader(strings.NewReader(wire))
		prefix, err := readUntilValidSSEEvent(reader, sseProbeResponses, len(wire)+1)
		original, readErr := io.ReadAll(io.MultiReader(strings.NewReader(string(prefix)), reader))
		if !errors.Is(err, errSSEPrecommitUpstream) || precommitErrorUsage(err).OutputTokens != 7 ||
			!strings.Contains(err.Error(), "status=failed") || readErr != nil || string(original) != wire {
			t.Errorf("newline=%q err=%v usage=%+v wire=%q readErr=%v", newline, err, precommitErrorUsage(err), original, readErr)
		}
	}
}

func TestResponsesProbeRejectsInvalidCompletedFields(t *testing.T) {
	for _, fields := range []string{
		`"status":"completed","response":{}`,
		`"status":"completed","response":[]`,
		`"status":"completed","response":{"status":{}}`,
		`"status":"completed","response":{"id":19,"usage":{"output_tokens":4}}`,
		`"status":"completed","id":null,"response":{"id":"resp_end","usage":{"output_tokens":4}}`,
		`"status":"completed","usage":[],"response":{"id":"resp_end","usage":{"output_tokens":4}}`,
	} {
		wire := "event: response.completed\ndata: {" + fields + "}\n\n"
		prefix, err := readUntilValidSSEEvent(strings.NewReader(wire), sseProbeResponses, len(wire))
		if !errors.Is(err, errSSEPrecommitInvalidTerminal) || errors.Is(err, errSSEPrecommitUpstream) || string(prefix) != wire {
			t.Errorf("terminal=%s err=%v prefix=%q", fields, err, prefix)
		}
	}
}

func TestResponsesProbeAcceptsCompletedUsageWithValidAliasFallback(t *testing.T) {
	for _, usage := range []string{
		`{"input_tokens":12,"prompt_tokens":"bad","output_tokens":8}`,
		`{"input_tokens":12,"output_tokens":"bad","completion_tokens":8}`,
	} {
		wire := "event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"resp_done","usage":` + usage + "}}\n\n"
		prefix, err := readUntilValidSSEEvent(strings.NewReader(wire), sseProbeResponses, len(wire))
		if err != nil || string(prefix) != wire {
			t.Errorf("usage=%s err=%v prefix=%q", usage, err, prefix)
		}
	}
}

func TestResponsesProbeRejectsNullFailedEvent(t *testing.T) {
	failed := "event: response.failed\r\ndata: null\r\n\r\n"
	wire := failed + autoGroupCompletedRaw
	prefix, err := readUntilValidSSEEvent(strings.NewReader(wire), sseProbeResponses, len(wire))
	if !errors.Is(err, errSSEPrecommitUpstream) || !strings.Contains(err.Error(), "event=response.failed") || string(prefix) != wire {
		t.Fatalf("probe skipped explicit null failure: prefix=%q err=%v", prefix, err)
	}
}

func TestReadUntilValidSSEEventEnforcesBufferLimit(t *testing.T) {
	stream := ": " + strings.Repeat("x", 64) + "\n\n"

	_, err := readUntilValidSSEEvent(strings.NewReader(stream), sseProbeResponses, 16)
	if !errors.Is(err, errSSEPrecommitBufferExceeded) {
		t.Fatalf("error = %v, want buffer limit error", err)
	}
}

func TestClassifyResponsesProbeEventAcceptsFunctionCall(t *testing.T) {
	event := []byte("event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\",\"name\":\"lookup\"}}\n")

	accepted, err := classifySSEEvent(sseProbeResponses, event)
	if err != nil || !accepted {
		t.Fatalf("accepted = %v, error = %v", accepted, err)
	}
}

func TestReadUntilValidSSEEventAcceptsResponsesWithoutCreated(t *testing.T) {
	for _, payload := range []string{
		`{"type":"response.reasoning_text.delta","delta":"thinking"}`,
		`{"type":"response.reasoning_summary_text.delta","delta":"summary"}`,
		`{"type":"response.refusal.delta","delta":"refusal"}`,
		`{"type":"response.output_text.done","text":"text"}`,
		`{"type":"response.function_call_arguments.done","arguments":"{}"}`,
		`{"type":"response.output_item.added","item":{"type":"reasoning"}}`,
		`{"type":"response.output_item.added","item":{"type":"message"}}`,
		`{"type":"response.content_part.added","part":{"type":"output_text","text":""}}`,
	} {
		t.Run(payload, func(t *testing.T) {
			stream := "event: message\r\ndata: " + payload + "\r\n\r\n"
			prefix, err := readUntilValidSSEEvent(strings.NewReader(stream), sseProbeResponses, len(stream))
			if err != nil || string(prefix) != stream {
				t.Fatalf("prefix=%q err=%v", prefix, err)
			}
		})
	}
}

func TestProbeSSEPrecommitPreservesLargeResponsesMetadata(t *testing.T) {
	stream := "event: response.created\r\ndata: " + `{"type":"response.created","response":{"instructions":"` +
		strings.Repeat("x", (1<<20)+30) + `"}}` + "\r\n\r\n" +
		"data: {\"type\":\"response.completed\"}\n\n" + strings.Repeat(" ", 5000)
	response := &http.Response{Body: io.NopCloser(strings.NewReader(stream))}
	if err := probeSSEPrecommit(context.Background(), response, "openai", "/responses", 5*time.Second, 0); err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil || string(data) != stream {
		t.Fatalf("replayed bytes=%d, want=%d, err=%v", len(data), len(stream), err)
	}
}
