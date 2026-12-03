package proxy

import (
	"bufio"
	"bytes"
	"io"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"kiro-proxy/converter"
	"kiro-proxy/store"

	json "github.com/goccy/go-json"
)

const kiroContextUsageKey = "kiro:context_usage_percentage"

type kiroRawContextUsageRequestKey struct{}

func kiroRawContextUsageType(model *store.Model, resp *http.Response) string {
	if model == nil || model.ContextWindow <= 0 || resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return ""
	}
	if provider := strings.ToLower(strings.TrimSpace(model.Provider)); provider != "openai" {
		return ""
	}
	if _, chat, err := rawResponsesUpstreamURL(model); err != nil || chat {
		return ""
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		return ""
	}
	contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if contentType == "text/event-stream" || contentType == "application/json" {
		return contentType
	}
	return ""
}

func newKiroRawContextUsage(resp *http.Response, window int, wireType string, observe func([]byte)) *rawResponsesContextUsageBody {
	body := &rawResponsesContextUsageBody{source: resp.Body, window: window, observe: observe}
	if wireType == "text/event-stream" {
		body.lines = bufio.NewReaderSize(resp.Body, 32*1024)
	}
	resp.ContentLength = -1
	for _, header := range []string{"Content-Length", "Content-MD5", "Digest", "Content-Digest", "Repr-Digest", "ETag"} {
		resp.Header.Del(header)
	}
	return body
}

type rawResponsesContextUsageBody struct {
	source      io.Reader
	observe     func([]byte)
	lines       *bufio.Reader
	window      int
	pending     []byte
	readErr     error
	passthrough bool
	sseLineTail bool
	sseMaybeLF  bool
	sseEvent    string
}

func (b *rawResponsesContextUsageBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(b.pending) == 0 && b.readErr == nil {
		if b.lines != nil {
			b.pending, b.readErr = b.readSSE()
		} else if b.passthrough {
			n, err := b.source.Read(p)
			b.observe(p[:n])
			return n, err
		} else {
			b.pending, b.readErr = io.ReadAll(io.LimitReader(b.source, localCompatBodyLimit+1))
			b.observe(b.pending)
			if b.readErr == nil {
				if len(b.pending) > localCompatBodyLimit {
					b.passthrough = true
				} else {
					b.pending = withKiroContextUsage(b.pending, false, "", b.window)
					b.readErr = io.EOF
				}
			}
		}
	}
	n := copy(p, b.pending)
	b.pending = b.pending[n:]
	if len(b.pending) == 0 {
		return n, b.readErr
	}
	return n, nil
}

func (b *rawResponsesContextUsageBody) readSSE() ([]byte, error) {
	wire, payload, event, err := b.readSSEData()
	b.observe(wire)
	if len(payload) == 0 {
		return wire, err
	}
	if event != "response.completed" && event != "response.incomplete" && !kiroContextUsageNeedsJSON(payload) {
		return wire, err
	}
	updated := withKiroContextUsage(payload, true, event, b.window)
	if bytes.Equal(updated, payload) {
		return wire, err
	}
	return replaceSSEData(wire, updated), err
}

func kiroContextUsageNeedsJSON(payload []byte) bool {
	if bytes.Contains(payload, []byte(`\u`)) {
		return true
	}
	return bytes.Contains(payload, []byte("response.completed")) ||
		bytes.Contains(payload, []byte("response.incomplete")) ||
		bytes.Contains(payload, []byte("response.failed")) ||
		bytes.Contains(payload, []byte(`"completed"`))
}

func (b *rawResponsesContextUsageBody) readSSEData() (wire, payload []byte, event string, err error) {
	wire, skip, err := b.readSSELine(localCompatBodyLimit)
	if skip || (err != nil && err != io.EOF) {
		return wire, nil, "", err
	}
	if len(bytes.TrimRight(wire, "\r\n")) == 0 {
		b.sseEvent = ""
		return wire, nil, "", err
	}
	if value, found := bytes.CutPrefix(wire, []byte("event:")); found {
		b.sseEvent = strings.TrimSpace(string(value))
		return wire, nil, "", err
	}
	event = b.sseEvent
	payload, _ = sseDataValue(wire)
	if len(payload) == 0 || payload[0] != '{' {
		return wire, nil, event, err
	}
	if err == io.EOF || (json.Valid(payload) && !kiroContextUsageSSETerminal(payload, event)) {
		return wire, payload, event, err
	}
	// Only buffer a whole event for a possible rewrite or multiline JSON.
	payload = append([]byte(nil), payload...)
	for len(wire) < localCompatBodyLimit {
		line, fragment, readErr := b.readSSELine(localCompatBodyLimit - len(wire))
		wire = append(wire, line...)
		if (readErr != nil && readErr != io.EOF) || (fragment && !bytes.Equal(line, []byte("\n"))) {
			return wire, nil, event, readErr
		}
		if fragment {
			continue // a CRLF split across source reads
		}
		if len(bytes.TrimRight(line, "\r\n")) == 0 {
			b.sseEvent = ""
			return wire, payload, event, readErr
		}
		if value, start := sseDataValue(line); start >= 0 {
			payload = append(append(payload, '\n'), value...)
		} else if value, found := bytes.CutPrefix(line, []byte("event:")); found {
			event = strings.TrimSpace(string(value))
			b.sseEvent = event
		}
		if readErr == io.EOF {
			return wire, payload, event, readErr
		}
	}
	return wire, nil, event, nil
}

func kiroContextUsageSSETerminal(payload []byte, event string) bool {
	if event == "response.completed" || event == "response.incomplete" {
		return true
	}
	if !kiroContextUsageNeedsJSON(payload) {
		return false
	}
	var fields converter.ResponsesEventFields
	if json.Unmarshal(payload, &fields) != nil {
		return false
	}
	state := fields.Terminal(event)
	return state.Outcome == converter.StreamOutcomeCompleted || state.InvalidCompletion || state.EventType == "response.incomplete"
}

func replaceSSEData(wire, updated []byte) []byte {
	// Replace the first data value and leave any continuation fields empty.
	// Keep comments, event fields, and the original line endings in place.
	var result []byte
	for len(wire) > 0 {
		end := len(wire)
		if newline := bytes.IndexAny(wire, "\r\n"); newline >= 0 {
			end = newline + 1
			if wire[newline] == '\r' && end < len(wire) && wire[end] == '\n' {
				end++
			}
		}
		line := wire[:end]
		wire = wire[end:]
		if value, start := sseDataValue(line); start >= 0 {
			result = append(result, line[:start]...)
			result = append(result, updated...)
			result = append(result, line[start+len(value):]...)
			updated = nil
		} else {
			result = append(result, line...)
		}
	}
	return result
}

func sseDataValue(line []byte) ([]byte, int) {
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return nil, -1
	}
	payload := bytes.TrimSpace(data)
	return payload, len("data:") + bytes.Index(data, payload)
}

func (b *rawResponsesContextUsageBody) readSSELine(limit int) ([]byte, bool, error) {
	if b.sseMaybeLF {
		b.sseMaybeLF = false
		next, err := b.lines.Peek(1)
		if err != nil {
			return nil, false, err
		}
		if next[0] == '\n' {
			_, _ = b.lines.Discard(1)
			return []byte("\n"), true, nil
		}
	}
	var line []byte
	for len(line) < limit {
		if _, err := b.lines.Peek(1); err != nil {
			return line, b.sseLineTail, err
		}
		chunk, _ := b.lines.Peek(min(b.lines.Buffered(), limit-len(line)))
		if newline := bytes.IndexAny(chunk, "\r\n"); newline >= 0 {
			end := newline + 1
			if chunk[newline] == '\r' {
				if end == len(chunk) {
					b.sseMaybeLF = true
				} else if chunk[end] == '\n' {
					end++
				}
			}
			line = append(line, chunk[:end]...)
			_, _ = b.lines.Discard(end)
			fragment := b.sseLineTail
			b.sseLineTail = false
			return line, fragment, nil
		}
		line = append(line, chunk...)
		_, _ = b.lines.Discard(len(chunk))
	}
	b.sseLineTail = true
	return line, true, nil
}

func withKiroContextUsage(payload []byte, streaming bool, headerType string, window int) []byte {
	var root map[string]json.RawMessage
	if json.Unmarshal(payload, &root) != nil {
		return payload
	}
	state := rawResponsesTerminalState(headerType, root)
	incomplete := !streaming && contentMetricString(root, "status") == "incomplete" && state.Status == "incomplete" &&
		(state.EventType == "" || state.EventType == "response.incomplete") && !rawJSONNonEmpty(state.Error)
	if streaming {
		event := contentMetricString(root, "type")
		if event == "" {
			event = headerType
		}
		incomplete = event == "response.incomplete" && state.EventType == event && state.Status != "failed" && !rawJSONNonEmpty(state.Error)
	}
	if state.Outcome != converter.StreamOutcomeCompleted && !incomplete {
		return payload
	}
	response := root
	nested := len(root["response"]) > 0
	if nested {
		response = contentMetricObject(root, "response")
		if response == nil {
			return payload
		}
	} else if streaming && incomplete {
		return payload
	}
	if usage := contentMetricObject(response, "usage"); hasFiniteKiroContextUsage(usage[kiroContextUsageKey]) {
		return payload
	}
	rawUsage := response["usage"]
	if nested {
		rawUsage = converter.ResponsesTerminalUsage(root["usage"], response["usage"])
	}
	var usage map[string]json.RawMessage
	if json.Unmarshal(rawUsage, &usage) != nil || usage == nil || hasFiniteKiroContextUsage(usage[kiroContextUsageKey]) {
		return payload
	}
	input, output, known := converter.ResponsesUsageInputOutput(rawUsage)
	if !known {
		return payload
	}
	percentage := math.Min((float64(input)+float64(output))*100/float64(window), 100)
	usage[kiroContextUsageKey] = strconv.AppendFloat(nil, percentage, 'f', -1, 64)
	encodedUsage, err := json.Marshal(usage)
	if err != nil {
		return payload
	}
	response["usage"] = encodedUsage
	if nested {
		encodedResponse, err := json.Marshal(response)
		if err != nil {
			return payload
		}
		root["response"] = encodedResponse
	}
	updated, err := json.Marshal(root)
	if err != nil {
		return payload
	}
	return updated
}

func hasFiniteKiroContextUsage(raw json.RawMessage) bool {
	value, err := strconv.ParseFloat(string(raw), 64)
	return err == nil && !math.IsNaN(value) && !math.IsInf(value, 0)
}
