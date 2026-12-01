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
		body.lines = bufio.NewReader(resp.Body)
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
					b.pending = withKiroContextUsage(b.pending, false, b.window)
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
	wire, payload, err := b.readSSEData()
	b.observe(wire)
	if len(payload) == 0 {
		return wire, err
	}
	if !kiroContextUsageNeedsJSON(payload) {
		return wire, err
	}
	updated := withKiroContextUsage(payload, true, b.window)
	if bytes.Equal(updated, payload) {
		return wire, err
	}
	return replaceSSEData(wire, updated), err
}

func kiroContextUsageNeedsJSON(payload []byte) bool {
	if bytes.IndexByte(payload, '\\') >= 0 {
		return true
	}
	return bytes.Contains(payload, []byte("response.completed")) ||
		bytes.Contains(payload, []byte("response.incomplete")) ||
		bytes.Contains(payload, []byte("response.failed"))
}

func (b *rawResponsesContextUsageBody) readSSEData() (wire, payload []byte, err error) {
	wire, skip, err := b.readSSELine(localCompatBodyLimit)
	if skip || (err != nil && err != io.EOF) {
		return wire, nil, err
	}
	payload, _ = sseDataValue(wire)
	if len(payload) == 0 || payload[0] != '{' {
		return wire, nil, err
	}
	if err == io.EOF || json.Valid(payload) {
		return wire, payload, err
	}
	payload = append([]byte(nil), payload...)
	for len(wire) < localCompatBodyLimit {
		line, fragment, readErr := b.readSSELine(localCompatBodyLimit - len(wire))
		wire = append(wire, line...)
		if readErr != nil || (fragment && !bytes.Equal(line, []byte("\n"))) {
			return wire, nil, readErr
		}
		if fragment {
			continue // a CRLF split across source reads
		}
		if len(bytes.TrimRight(line, "\r\n")) == 0 {
			return wire, payload, nil
		}
		if value, start := sseDataValue(line); start >= 0 {
			payload = append(append(payload, '\n'), value...)
		}
	}
	return wire, nil, nil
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

func withKiroContextUsage(payload []byte, streaming bool, window int) []byte {
	var root map[string]json.RawMessage
	if json.Unmarshal(payload, &root) != nil {
		return payload
	}
	response := root
	if streaming {
		var event string
		response = nil
		if json.Unmarshal(root["type"], &event) != nil || (event != "response.completed" && event != "response.incomplete") ||
			json.Unmarshal(root["response"], &response) != nil {
			return payload
		}
	}
	var status string
	_ = json.Unmarshal(response["status"], &status)
	if (!streaming && status != "completed" && status != "incomplete") || status == "failed" ||
		rawJSONNonEmpty(response["error"]) || rawJSONNonEmpty(root["error"]) {
		return payload
	}
	var usage map[string]json.RawMessage
	if json.Unmarshal(response["usage"], &usage) != nil || usage == nil {
		return payload
	}
	if value, err := strconv.ParseFloat(string(usage[kiroContextUsageKey]), 64); err == nil && !math.IsNaN(value) && !math.IsInf(value, 0) {
		return payload
	}
	input, inputErr := strconv.ParseUint(string(usage["input_tokens"]), 10, 64)
	output, outputErr := strconv.ParseUint(string(usage["output_tokens"]), 10, 64)
	if inputErr != nil || outputErr != nil {
		return payload
	}
	percentage := math.Min((float64(input)+float64(output))*100/float64(window), 100)
	usage[kiroContextUsageKey] = strconv.AppendFloat(nil, percentage, 'f', -1, 64)
	encodedUsage, err := json.Marshal(usage)
	if err != nil {
		return payload
	}
	response["usage"] = encodedUsage
	if streaming {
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
