package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"

	json "github.com/goccy/go-json"
)

func BenchmarkIssue5RawResponsesEscapedSSE(b *testing.B) {
	const delta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"line\\n\\t\\\"code\\\"\"}\n\n"
	wire := strings.Repeat(delta, 1000) + "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"done\",\"usage\":{\"input_tokens\":12,\"output_tokens\":3}}}\n\n"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		source := io.NopCloser(strings.NewReader(wire))
		observed := newRawResponsesUsageBody(source, nil, http.StatusOK, true)
		observed.rewrite = newKiroRawContextUsage(&http.Response{Body: source, Header: make(http.Header)}, 1000, "text/event-stream", func(raw []byte) { observed.observeRaw(raw, true) })
		_, err := io.Copy(io.Discard, observed)
		if err != nil || !observed.terminal || observed.localUsage.OutputTokens != 3 {
			b.Fatalf("terminal=%t usage=%+v err=%v", observed.terminal, observed.localUsage, err)
		}
		_ = observed.Close()
	}
}

func TestIssue5RawResponsesTerminalPreservesNestedFields(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		failure    bool
		output     int
	}{
		{"nonterminal usage", `{"type":"response.in_progress","usage":{"output_tokens":7},"delta":"\\n"}`, false, 7},
		{"escaped usage key", `{"type":"response.in_progress","\u0075sage":{"output_tokens":7}}`, false, 7},
		{"nested uppercase error", `{"type":"response.in_progress","response":{"ERROR":{"code":"server"}},"delta":"\\n"}`, true, 0},
		{"nested uppercase usage", `{"type":"response.in_progress","response":{"USAGE":{"output_tokens":7}}}`, false, 0},
		{"root uppercase usage", `{"type":"response.in_progress","USAGE":{"output_tokens":7}}`, false, 0},
		{"nested canonical usage", `{"type":"response.in_progress","response":{"usage":{"output_tokens":7}}}`, false, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var usage localCompatUsage
			_, failure, _ := observeRawResponsesTerminal("response.output_text.delta", []byte(tc.data), &usage, false)
			if failure != tc.failure || usage.OutputTokens != tc.output {
				t.Fatalf("failure=%t usage=%+v", failure, usage)
			}
			var payload map[string]json.RawMessage
			if err := json.Unmarshal([]byte(tc.data), &payload); err != nil {
				t.Fatal(err)
			}
			var baseline localCompatUsage
			_, baselineFailure, _ := observeRawResponsesTerminalPayload("response.output_text.delta", payload, &baseline, false)
			if baselineFailure != failure || baseline != usage {
				t.Fatalf("optimized failure=%t usage=%+v; full decode failure=%t usage=%+v", failure, usage, baselineFailure, baseline)
			}
		})
	}
}
