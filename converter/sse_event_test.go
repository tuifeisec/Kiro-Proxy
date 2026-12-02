package converter

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestSSEEventFramingPreservesMultilineDataAndIgnoresHeartbeat(t *testing.T) {
	wire := ": keepalive\r\n\r\nid: 2\r\nevent: response.output_text.delta\r\ndata: {\"type\":\"response.output_text.delta\",\r\ndata: \"delta\":\"x\"}\r\n\r\n"
	event, data, err := readSSEEvent(bufio.NewReader(strings.NewReader(wire)))
	if err != nil || event != "response.output_text.delta" || data != "{\"type\":\"response.output_text.delta\",\n\"delta\":\"x\"}" {
		t.Fatalf("event=%q data=%q err=%v", event, data, err)
	}
}

func TestSSEEventEOFDoesNotCompletePendingData(t *testing.T) {
	for _, wire := range []string{"data: [DONE]", "data: [DONE]\n", "data: [DONE]\r", "data: [DONE]\r\n"} {
		event, data, err := readSSEEvent(bufio.NewReader(strings.NewReader(wire)))
		if err != io.EOF || event != "" || data != "" {
			t.Fatalf("incomplete event %q yielded event=%q data=%q err=%v", wire, event, data, err)
		}
	}
}

func TestSSEEventFramingAcrossReadBoundaries(t *testing.T) {
	for _, newline := range []string{"\r", "\r\n", "\n"} {
		t.Run(fmt.Sprintf("%q", newline), func(t *testing.T) {
			var wire strings.Builder
			wire.WriteString(strings.Join([]string{"event: message", `data: {"type":"response.created",`, `data: "response":{"id":"r"}}`, "", ""}, newline))
			wire.WriteString(strings.Join([]string{"event: response.completed", `data: {"response":{"usage":{"output_tokens":3}}}`, "", ""}, newline))
			// The final CR already ends the event, even when there is no following LF.
			payload := wire.String()
			if newline == "\r\n" {
				payload = strings.TrimSuffix(payload, "\n")
			}
			source := io.MultiReader(iotest.OneByteReader(strings.NewReader(payload)), iotest.ErrReader(io.ErrUnexpectedEOF))
			r := bufio.NewReader(source)
			event, data, err := readSSEEvent(r)
			if err != nil || event != "message" || data != "{\"type\":\"response.created\",\n\"response\":{\"id\":\"r\"}}" {
				t.Fatalf("first event=%q data=%q err=%v", event, data, err)
			}
			event, data, err = readSSEEvent(r)
			if err != nil || event != "response.completed" || !strings.Contains(data, `"output_tokens":3`) {
				t.Fatalf("terminal event=%q data=%q err=%v", event, data, err)
			}
		})
	}
}

func TestSSEEventPreservesReadErrorBeforeDelimiter(t *testing.T) {
	want := errors.New("mock upstream disconnected")
	reader := io.MultiReader(strings.NewReader("data: [DONE]\n"), iotest.ErrReader(want))
	_, data, err := readSSEEvent(bufio.NewReader(reader))
	if !errors.Is(err, want) || data != "" {
		t.Fatalf("data=%q err=%v, want original error", data, err)
	}
}
