package converter

import (
	"io"
	"strings"
	"testing"
)

func BenchmarkIssue5ResponsesEscapedSSE(b *testing.B) {
	const delta = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"line\\n\\t\\\"code\\\"\"}\n\n"
	wire := strings.Repeat(delta, 1000) + responsesCompletedEvent
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		stream := NewResponsesStreamConverter(io.NopCloser(strings.NewReader(wire)), "model", 1000, 0, 0, 0, 0, 1)
		_, err := io.Copy(io.Discard, stream)
		if err != nil || stream.Outcome() != StreamOutcomeCompleted {
			b.Fatalf("outcome=%s err=%v", stream.Outcome(), err)
		}
		_ = stream.Close()
	}
}

func TestIssue5ResponsesEscapedDeltaPreservesEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		failure    bool
		output     int
	}{
		{"uppercase usage with escaped delta", `{"type":"response.output_text.delta","delta":"ok\\n","USAGE":{"output_tokens":7}}`, false, 7},
		{"nested uppercase usage with escaped delta", `{"type":"response.output_text.delta","delta":"ok\\n","response":{"USAGE":{"output_tokens":7}}}`, false, 7},
		{"uppercase usage without escape", `{"type":"response.output_text.delta","delta":"ok","USAGE":{"output_tokens":7}}`, false, 1},
		{"escaped usage key", `{"type":"response.output_text.delta","delta":"ok","\u0075sage":{"output_tokens":7}}`, false, 7},
		{"uppercase nested error", `{"type":"response.output_text.delta","delta":"ok\\n","response":{"ERROR":{"code":"server"}}}`, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := "event: response.output_text.delta\ndata: " + tc.data + "\n\n" + responsesCompletedEvent
			stream, _ := runResponsesFrames(t, wire)
			if (stream.Outcome() == StreamOutcomeUpstreamProtocolFailure) != tc.failure || stream.TokenUsage().OutputTokens != tc.output {
				t.Fatalf("outcome=%s usage=%+v", stream.Outcome(), stream.TokenUsage())
			}
		})
	}
}
