package converter

import (
	"io"
	"strings"
	"testing"
	"time"
)

func TestResponsesStreamFailedEmitsControlledFailure(t *testing.T) {
	sse := "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_error\",\"type\":\"api_error\",\"message\":\"PRIVATE_MESSAGE\"}}}\n\n"
	c := NewResponsesStreamConverter(io.NopCloser(strings.NewReader(sse)), "model", 2048, 0, 0, 0, 0, 1)
	stream, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read converted stream: %v", err)
	}
	frames := decodeFrames(t, stream)
	assertControlledFailure(t, frames)
	if got := c.Outcome(); got != StreamOutcomeUpstreamProtocolFailure {
		t.Fatalf("outcome = %q, want %q", got, StreamOutcomeUpstreamProtocolFailure)
	}
	if c.Error() == nil || c.Succeeded() {
		t.Fatal("failed stream should expose an error and report unsuccessful")
	}
	for _, detail := range []string{c.Error().Error(), exceptionMessage(t, frames)} {
		if !strings.Contains(detail, "code=server_error") || !strings.Contains(detail, "type=api_error") || strings.Contains(detail, "PRIVATE_MESSAGE") {
			t.Fatalf("unexpected failure detail: %s", detail)
		}
	}
}

func TestResponsesStreamNullFailedEventStaysFailed(t *testing.T) {
	c, frames := runResponsesFrames(t, "event: response.failed\r\ndata: null\r\n\r\n"+responsesCompletedEvent)
	assertControlledFailure(t, frames)
	if c.Outcome() != StreamOutcomeUpstreamProtocolFailure || c.ResponseID() != "" || !strings.Contains(c.Error().Error(), "response.failed") {
		t.Fatalf("null failure outcome=%s id=%q error=%v", c.Outcome(), c.ResponseID(), c.Error())
	}
}

func TestResponsesStreamFailureRetainsAccumulatedUsage(t *testing.T) {
	for _, tc := range []struct{ name, terminal string }{
		{"failed", `"type":"response.failed"`},
		{"top-level failed", `"type":"response.completed","status":"failed"`},
		{"top-level incomplete", `"type":"response.completed","status":"incomplete"`},
		{"status type and error", `"type":"response.completed","status":{},"error":{"code":"server_error","message":"PRIVATE_MESSAGE"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sse := "data: " + `{"type":"response.created","response":{"usage":{"input_tokens":12,"input_tokens_details":{"cached_tokens":5,"cache_write_tokens":2}}}}` + "\n\n" +
				"data: " + `{"type":"response.in_progress","usage":{"output_tokens":4}}` + "\n\n" +
				"data: {" + tc.terminal + `,"response":{"status":"completed","usage":{"output_tokens":3}}}` + "\n\n"
			c := NewResponsesStreamConverter(io.NopCloser(strings.NewReader(sse)), "model", 2048, 0, 0, 0, 0, 1)
			t.Cleanup(func() { _ = c.Close() })
			stream, err := io.ReadAll(c)
			if err != nil {
				t.Fatal(err)
			}
			in, out := c.Usage()
			cacheR, cacheW := c.CacheTokens()
			if in != 12 || out != 4 || cacheR != 5 || cacheW != 2 || c.Outcome() != StreamOutcomeUpstreamProtocolFailure {
				t.Errorf("usage=(%d,%d,%d,%d), outcome=%s", in, out, cacheR, cacheW, c.Outcome())
			}
			frames := decodeFrames(t, stream)
			assertControlledFailure(t, frames)
			if strings.Contains(exceptionMessage(t, frames), "PRIVATE_MESSAGE") {
				t.Fatal("failure frame exposed upstream message")
			}
		})
	}
}

func TestResponsesStreamSuccessKeepsTerminalUsage(t *testing.T) {
	const earlier = "data: " + `{"type":"response.created","response":{"usage":{"input_tokens":20,"input_tokens_details":{"cached_tokens":10,"cache_write_tokens":5}}}}` + "\n\n" +
		"data: " + `{"type":"response.in_progress","usage":{"output_tokens":8}}` + "\n\n"
	terminalUsage := ResponsesTokenUsage{InputTokens: 12, OutputTokens: 3, CacheReadTokens: 5, CacheWriteTokens: 2}
	for _, tc := range []struct {
		name, nested string
		want         ResponsesTokenUsage
	}{
		{"nested wins", `,"usage":{"input_tokens":11,"output_tokens":2}`, ResponsesTokenUsage{InputTokens: 11, OutputTokens: 2}},
		{"nested zero wins", `,"usage":{"input_tokens":0,"output_tokens":0}`, ResponsesTokenUsage{ExplicitZero: true}},
		{"nested missing", "", terminalUsage},
		{"nested null", `,"usage":null`, terminalUsage},
		{"nested empty", `,"usage":{}`, terminalUsage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sse := earlier + "data: " + `{"type":"response.completed","usage":{"input_tokens":12,"output_tokens":3,"input_tokens_details":{"cached_tokens":5,"cache_write_tokens":2}},"response":{"id":"resp_done","status":"completed"` + tc.nested + "}}\n\n"
			c := NewResponsesStreamConverter(io.NopCloser(strings.NewReader(sse)), "model", 2048, 0, 0, 0, 0, 1)
			t.Cleanup(func() { _ = c.Close() })
			if _, err := io.Copy(io.Discard, c); err != nil {
				t.Fatal(err)
			}
			if usage := c.TokenUsage(); usage != tc.want || !c.Succeeded() || c.ResponseID() != "resp_done" {
				t.Errorf("usage=%+v, want %+v, outcome=%s, id=%q", usage, tc.want, c.Outcome(), c.ResponseID())
			}
		})
	}
}

func TestResponsesStreamSettlesTerminalUsageAfterProgress(t *testing.T) {
	const progress = "data: " + `{"type":"response.in_progress","usage":{"input_tokens":12,"output_tokens":8}}` + "\n\n"
	const text = "data: " + `{"type":"response.output_text.delta","delta":"0123456789abcdef"}` + "\n\n"
	for _, tc := range []struct {
		name, fields string
		want         ResponsesTokenUsage
	}{
		{"missing", "", ResponsesTokenUsage{InputTokens: 12, OutputTokens: 8}},
		{"null", `,"usage":null`, ResponsesTokenUsage{InputTokens: 12, OutputTokens: 8}},
		{"empty", `,"usage":{}`, ResponsesTokenUsage{}},
		{"explicit zero", `,"usage":{"input_tokens":0,"output_tokens":0}`, ResponsesTokenUsage{ExplicitZero: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := progress + text + "event: message\ndata: " + `{"status":"completed"` + tc.fields + "}\n\n"
			c := NewResponsesStreamConverter(io.NopCloser(strings.NewReader(wire)), "model", 2048, 0, 0, 0, 0, 1)
			_, err := io.Copy(io.Discard, c)
			_ = c.Close()
			if usage := c.TokenUsage(); usage != tc.want || err != nil || !c.Succeeded() {
				t.Fatalf("usage=%+v, want %+v, outcome=%s, err=%v", usage, tc.want, c.Outcome(), err)
			}
		})
	}
}

func TestResponsesStreamEstimatesOnlyMissingOutputUsage(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		output       int
	}{
		{"explicit zero", `"output_tokens":0`, 0},
		{"explicit zero alias", `"completion_tokens":0`, 0},
		{"missing", `"input_tokens":2`, 4},
		{"null", `"output_tokens":null`, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := "data: " + `{"type":"response.output_text.delta","delta":"0123456789abcdef"}` + "\n\n" +
				"data: " + `{"type":"response.completed","response":{"id":"resp_done","usage":{` + tc.fields + "}}}\n\n"
			c := NewResponsesStreamConverter(io.NopCloser(strings.NewReader(wire)), "model", 2048, 0, 0, 0, 0, 1)
			_, err := io.Copy(io.Discard, c)
			_ = c.Close()
			if u := c.TokenUsage(); u.OutputTokens != tc.output || err != nil || !c.Succeeded() {
				t.Fatalf("usage=%+v, want output=%d, outcome=%s, err=%v", u, tc.output, c.Outcome(), err)
			}
		})
	}
}

func TestResponsesStreamUsageAliases(t *testing.T) {
	for _, tc := range []struct {
		name, usage          string
		in, out, read, write int
		explicitZero         bool
	}{
		{name: "prompt details", usage: `{"prompt_tokens":11,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":4,"cache_write_tokens":1}}`, in: 11, out: 2, read: 4, write: 1},
		{name: "cache input aliases", usage: `{"input_tokens":11,"output_tokens":2,"cache_read_input_tokens":4,"cache_creation_input_tokens":1}`, in: 11, out: 2, read: 4, write: 1},
		{name: "cache miss with zero hits", usage: `{"prompt_cache_hit_tokens":0,"prompt_cache_miss_tokens":11,"completion_tokens":2}`, in: 11, out: 2},
		{name: "cache miss alone leaves input unknown", usage: `{"prompt_cache_miss_tokens":11}`},
		{name: "cache read in details makes the miss total known", usage: `{"prompt_cache_miss_tokens":11,"input_tokens_details":{"cached_tokens":0}}`, in: 11},
		{name: "canonical fields win conflicts", usage: `{"input_tokens":12,"prompt_tokens":20,"output_tokens":8,"completion_tokens":17,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":1},"prompt_tokens_details":{"cached_tokens":5,"cache_write_tokens":6}}`, in: 12, out: 8, write: 1},
		{name: "null canonical fields use aliases", usage: `{"input_tokens":null,"prompt_tokens":12,"output_tokens":null,"completion_tokens":8}`, in: 12, out: 8},
		{name: "explicit input zero", usage: `{"input_tokens":0,"prompt_cache_miss_tokens":11,"completion_tokens":2}`, out: 2},
		{name: "zero", usage: `{"prompt_tokens":0,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":0}}`, explicitZero: true},
		{name: "zero read alias", usage: `{"prompt_tokens_details":{"cache_read_tokens":0}}`, explicitZero: true},
		{name: "null", usage: `null`},
		{name: "empty", usage: `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sse := "data: " + `{"type":"response.failed","response":{"usage":` + tc.usage + "}}\n\n"
			c := NewResponsesStreamConverter(io.NopCloser(strings.NewReader(sse)), "model", 2048, 0, 0, 0, 0, 1)
			t.Cleanup(func() { _ = c.Close() })
			if _, err := io.Copy(io.Discard, c); err != nil {
				t.Fatal(err)
			}
			want := ResponsesTokenUsage{InputTokens: tc.in, OutputTokens: tc.out, CacheReadTokens: tc.read, CacheWriteTokens: tc.write, ExplicitZero: tc.explicitZero}
			if usage := c.TokenUsage(); usage != want || c.Outcome() != StreamOutcomeUpstreamProtocolFailure {
				t.Fatalf("usage=%+v, want %+v, outcome=%s", usage, want, c.Outcome())
			}
		})
	}
}

func TestResponsesStreamFailureInProgressCannotBecomeCompleted(t *testing.T) {
	for _, event := range []string{
		`{"type":"response.in_progress","error":{"code":"server_error","message":"PRIVATE_FAILURE"}}`,
		`{"type":"response.in_progress","response":{"id":"resp_done","status":"failed","usage":{"output_tokens":7}}}`,
		`{"type":"response.in_progress","status":"incomplete"}`,
		`{"type":"response.in_progress","response":{"error":{"code":"server_error","message":"PRIVATE_FAILURE"}}}`,
	} {
		t.Run(event, func(t *testing.T) {
			wire := "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_done\",\"usage\":{\"input_tokens\":12}}}\r\r" +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\",\"usage\":{\"output_tokens\":7}}\r\r" +
				"event: response.in_progress\rdata: " + event + "\r\r" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_done\",\"status\":\"completed\",\"usage\":{\"output_tokens\":99}}}\r\r"
			c := NewResponsesStreamConverter(io.NopCloser(strings.NewReader(wire)), "model", 2048, 0, 0, 0, 0, 1)
			defer c.Close()
			frames, err := io.ReadAll(c)
			if err != nil {
				t.Fatal(err)
			}
			in, out := c.Usage()
			if c.Outcome() != StreamOutcomeUpstreamProtocolFailure || in != 12 || out != 7 || c.ResponseID() != "" {
				t.Errorf("outcome=%s usage=(%d,%d) responseID=%q", c.Outcome(), in, out, c.ResponseID())
			}
			decoded := decodeFrames(t, frames)
			assertControlledFailure(t, decoded)
			if strings.Contains(exceptionMessage(t, decoded), "PRIVATE_FAILURE") {
				t.Fatal("failure frame exposed upstream error text")
			}
		})
	}
}

func TestResponsesStreamCompletedUsageSelectsValidAliasesIndependently(t *testing.T) {
	for _, usage := range []string{
		`{"input_tokens":12,"prompt_tokens":"bad","output_tokens":8}`,
		`{"input_tokens":12,"output_tokens":"bad","completion_tokens":8}`,
		`{"input_tokens":12,"output_tokens":8,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"prompt_tokens_details":{"cached_tokens":"bad","cache_write_tokens":-1}}`,
	} {
		wire := "data: " + `{"type":"response.completed","response":{"id":"resp_done","usage":` + usage + "}}\n\n"
		c := NewResponsesStreamConverter(io.NopCloser(strings.NewReader(wire)), "model", 2048, 0, 0, 0, 0, 1)
		_, err := io.Copy(io.Discard, c)
		_ = c.Close()
		want := ResponsesTokenUsage{InputTokens: 12, OutputTokens: 8}
		if got := c.TokenUsage(); got != want || !c.Succeeded() || err != nil {
			t.Errorf("wire usage %s: got %+v, want %+v, outcome=%s, err=%v", usage, got, want, c.Outcome(), err)
		}
	}
}

func TestResponsesStreamRejectsInvalidCompletedEnvelope(t *testing.T) {
	for _, fields := range []string{
		`"response":{}`, `"response":[]`, `"response":{"status":{}}`, `"response":{"status":"in_progress"}`,
		`"status":"completed","response":{}`,
		`"status":"completed","response":{"id":"resp_done"},"id":42`,
		`"status":"completed","response":{"id":"resp_done"},"usage":[]`,
		`"response":{"status":"completed","id":null}`,
		`"response":{"status":"completed","usage":{"input_tokens":-1}}`,
		`"response":{"status":"completed","usage":{"prompt_tokens_details":{"cache_read_tokens":-1}}}`,
	} {
		wire := "event: response.completed\ndata: {" + fields + "}\n\n"
		c := NewResponsesStreamConverter(io.NopCloser(strings.NewReader(wire)), "model", 2048, 0, 0, 0, 0, 1)
		_, err := io.Copy(io.Discard, c)
		_ = c.Close()
		if err != nil || c.Outcome() != StreamOutcomeUpstreamProtocolFailure {
			t.Errorf("fields=%s outcome=%s err=%v", fields, c.Outcome(), err)
		}
	}
}

func TestOpenAIStreamMissingTerminalEmitsControlledFailure(t *testing.T) {
	sse := "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"},\"finish_reason\":\"\"}]}\n\n"
	c := NewOpenAIStreamConverter(io.NopCloser(strings.NewReader(sse)), "model", 2048, 0, 0, 0, 0, 1)
	stream, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read converted stream: %v", err)
	}
	assertControlledFailure(t, decodeFrames(t, stream))
	if got := c.Outcome(); got != StreamOutcomeMissingTerminal {
		t.Fatalf("outcome = %q, want %q", got, StreamOutcomeMissingTerminal)
	}
}

func TestAnthropicStreamMessageStopCompletes(t *testing.T) {
	sse := "data: {\"type\":\"message_stop\"}\n\n"
	c := NewAnthropicStreamConverter(io.NopCloser(strings.NewReader(sse)), "model", 2048, 0, 0, 0, 0, 1)
	stream, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read converted stream: %v", err)
	}
	if got := c.Outcome(); got != StreamOutcomeCompleted {
		t.Fatalf("outcome = %q, want %q", got, StreamOutcomeCompleted)
	}
	frames := decodeFrames(t, stream)
	if countEvent(frames, "metadataEvent") != 1 || countEvent(frames, "exceptionEvent") != 0 {
		t.Fatalf("unexpected terminal frames: %+v", frames)
	}
}

func TestGeminiStreamFinishReasonCompletes(t *testing.T) {
	sse := "data: {\"candidates\":[{\"content\":{\"parts\":[]},\"finishReason\":\"STOP\"}]}\n\n"
	c := NewGeminiStreamConverter(io.NopCloser(strings.NewReader(sse)), "model", 2048, 0, 0, 0, 0, 1)
	stream, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read converted stream: %v", err)
	}
	if got := c.Outcome(); got != StreamOutcomeCompleted {
		t.Fatalf("outcome = %q, want %q", got, StreamOutcomeCompleted)
	}
	frames := decodeFrames(t, stream)
	if countEvent(frames, "metadataEvent") != 1 || countEvent(frames, "exceptionEvent") != 0 {
		t.Fatalf("unexpected terminal frames: %+v", frames)
	}
}

func TestOpenAIStreamCloseCancelsSource(t *testing.T) {
	source, upstreamWriter := io.Pipe()
	c := NewOpenAIStreamConverter(source, "model", 2048, 0, 0, 0, 0, 1)
	if err := c.Close(); err != nil {
		t.Fatalf("close converter: %v", err)
	}
	if got := c.Outcome(); got != StreamOutcomeClientCanceled {
		t.Fatalf("outcome = %q, want %q", got, StreamOutcomeClientCanceled)
	}
	if _, err := upstreamWriter.Write([]byte("data: ignored\n\n")); err == nil {
		t.Fatal("upstream writer should observe the closed source")
	}
	_ = upstreamWriter.Close()
}

func TestCompletedStreamClosePreservesOutcome(t *testing.T) {
	tests := []struct {
		name string
		new  func() interface {
			io.ReadCloser
			Outcome() StreamOutcome
		}
	}{
		{name: "responses", new: func() interface {
			io.ReadCloser
			Outcome() StreamOutcome
		} {
			return NewResponsesStreamConverter(io.NopCloser(strings.NewReader(responsesCompletedEvent)), "model", 2048, 0, 0, 0, 0, 1)
		}},
		{name: "anthropic", new: func() interface {
			io.ReadCloser
			Outcome() StreamOutcome
		} {
			return NewAnthropicStreamConverter(io.NopCloser(strings.NewReader("data: {\"type\":\"message_stop\"}\n\n")), "model", 2048, 0, 0, 0, 0, 1)
		}},
		{name: "gemini", new: func() interface {
			io.ReadCloser
			Outcome() StreamOutcome
		} {
			return NewGeminiStreamConverter(io.NopCloser(strings.NewReader("data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n")), "model", 2048, 0, 0, 0, 0, 1)
		}},
		{name: "openai", new: func() interface {
			io.ReadCloser
			Outcome() StreamOutcome
		} {
			return NewOpenAIStreamConverter(io.NopCloser(strings.NewReader("data: [DONE]\n\n")), "model", 2048, 0, 0, 0, 0, 1)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream := tt.new()
			if _, err := io.ReadAll(stream); err != nil {
				t.Fatalf("read stream: %v", err)
			}
			if err := stream.Close(); err != nil {
				t.Fatalf("close stream: %v", err)
			}
			if got := stream.Outcome(); got != StreamOutcomeCompleted {
				t.Fatalf("outcome after close = %q, want %q", got, StreamOutcomeCompleted)
			}
		})
	}
}

func TestOpenAIDoneEndsStreamWithoutUpstreamEOF(t *testing.T) {
	source, upstreamWriter := io.Pipe()
	c := NewOpenAIStreamConverter(source, "model", 2048, 0, 0, 0, 0, 1)
	go func() {
		_, _ = io.WriteString(upstreamWriter, "data: [DONE]\n\n")
	}()

	readDone := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(c)
		readDone <- err
	}()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("converter kept waiting after [DONE]")
	}
	_ = upstreamWriter.Close()
}

func assertControlledFailure(t *testing.T, frames []decodedFrame) {
	t.Helper()
	if countEvent(frames, "exceptionEvent") != 1 {
		t.Fatalf("controlled failure frame missing: %+v", frames)
	}
	if countEvent(frames, "metadataEvent") != 0 || countEvent(frames, "contextUsageEvent") != 0 || countEvent(frames, "meteringEvent") != 0 {
		t.Fatalf("failed stream emitted normal terminal frames: %+v", frames)
	}
}
