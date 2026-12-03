package proxy

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	json "github.com/goccy/go-json"
)

const (
	rawResponsesCapacityLimit = 64 << 10
	rawResponsesCapacityGrace = 1200 * time.Millisecond
)

// The relay takes ownership of the original bytes and any pending Read when the probe ends.
func probeRawResponsesCapacity(ctx context.Context, resp *http.Response, grace time.Duration) bool {
	if grace <= 0 {
		return false
	}
	source := resp.Body
	tail := &rawResponsesProbeTail{source: source}
	read := make(chan struct{}, 1)
	results := make(chan rawResponsesProbeRead, 1)
	go func() {
		buffer := make([]byte, 4096)
		for range read {
			n, err := source.Read(buffer)
			results <- rawResponsesProbeRead{buffer[:n], err}
		}
	}()
	defer close(read)

	var prefix []byte
	defer func() {
		resp.Body = &prefixedReadCloser{reader: io.MultiReader(bytes.NewReader(prefix), tail), closer: source}
	}()
	deadline := time.Now().Add(grace)
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()

	var frame rawResponsesProbeFrame
	lineStart := 0
	afterCR := false
	for len(prefix) < rawResponsesCapacityLimit {
		read <- struct{}{}
		tail.inFlight = results
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case chunk := <-results:
			tail.inFlight = nil
			tail.pending.err = chunk.err
			start := len(prefix)
			prefix = append(prefix, chunk.data...)
			if len(prefix) > rawResponsesCapacityLimit {
				return false
			}
			for i := start; i < len(prefix); i++ {
				ch := prefix[i]
				if afterCR {
					afterCR = false
					if ch == '\n' {
						lineStart = i + 1
						continue
					}
				}
				if ch != '\r' && ch != '\n' {
					continue
				}
				line := prefix[lineStart:i]
				if lineStart == 0 {
					line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf"))
				}
				lineStart, afterCR = i+1, ch == '\r'
				switch frame.consume(line) {
				case rawResponsesProbeReplay:
					return time.Now().Before(deadline)
				case rawResponsesProbeCommit:
					return false
				}
			}
			if chunk.err != nil || len(chunk.data) == 0 {
				return false
			}
		}
	}
	return false
}

type rawResponsesProbeRead struct {
	data []byte
	err  error
}

type rawResponsesProbeTail struct {
	source   io.Reader
	inFlight <-chan rawResponsesProbeRead
	pending  rawResponsesProbeRead
}

func (r *rawResponsesProbeTail) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.inFlight != nil {
		r.pending = <-r.inFlight
		r.inFlight = nil
	}
	if len(r.pending.data) > 0 {
		n := copy(p, r.pending.data)
		r.pending.data = r.pending.data[n:]
		if len(r.pending.data) > 0 {
			return n, nil
		}
		return n, r.pending.err
	}
	if r.pending.err != nil {
		return 0, r.pending.err
	}
	return r.source.Read(p)
}

type rawResponsesProbeDecision uint8

const (
	rawResponsesProbeHold rawResponsesProbeDecision = iota
	rawResponsesProbeCommit
	rawResponsesProbeReplay
)

type rawResponsesProbeFrame struct {
	event string
	data  []byte
}

func (f *rawResponsesProbeFrame) consume(line []byte) rawResponsesProbeDecision {
	if len(line) == 0 {
		decision := f.classify(true)
		*f = rawResponsesProbeFrame{}
		return decision
	}
	field, value, _ := bytes.Cut(line, []byte{':'})
	value = bytes.TrimPrefix(value, []byte{' '})
	switch string(field) {
	case "event":
		f.event = string(value)
	case "data":
		if f.data != nil {
			f.data = append(append(f.data, '\n'), value...)
		} else {
			f.data = append([]byte{}, value...)
			// Kiro can consume a delta data line before the blank event separator.
			if f.classify(false) == rawResponsesProbeCommit {
				return rawResponsesProbeCommit
			}
		}
	}
	return rawResponsesProbeHold
}

type rawResponsesCapacityError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Param   string `json:"param"`
}

func (f *rawResponsesProbeFrame) classify(complete bool) rawResponsesProbeDecision {
	if f.data == nil {
		if f.event != "" && f.event != "message" {
			return rawResponsesProbeCommit
		}
		return rawResponsesProbeHold
	}
	var payload struct {
		rawResponsesCapacityError
		Error      *rawResponsesCapacityError `json:"error"`
		ID         json.RawMessage            `json:"id"`
		Status     json.RawMessage            `json:"status"`
		StatusCode json.RawMessage            `json:"status_code"`
		Output     []json.RawMessage          `json:"output"`
		Item       json.RawMessage            `json:"item"`
		Part       json.RawMessage            `json:"part"`
		Delta      json.RawMessage            `json:"delta"`
		Response   struct {
			ID     json.RawMessage            `json:"id"`
			Status json.RawMessage            `json:"status"`
			Error  *rawResponsesCapacityError `json:"error"`
			Output []json.RawMessage          `json:"output"`
		} `json:"response"`
	}
	if json.Unmarshal(f.data, &payload) != nil {
		if complete || bytes.Equal(bytes.TrimSpace(f.data), []byte("[DONE]")) {
			return rawResponsesProbeCommit
		}
		return rawResponsesProbeHold
	}
	event := f.event
	if event == "" || event == "message" {
		event = payload.Type
	} else if payload.Type != "" && payload.Type != event {
		return rawResponsesProbeCommit
	}
	if len(payload.Output)+len(payload.Response.Output) > 0 || rawJSONNonEmpty(payload.Item) ||
		rawJSONNonEmpty(payload.Part) || rawJSONNonEmpty(payload.Delta) {
		return rawResponsesProbeCommit
	}
	switch event {
	case "", "response.failed", "error", "response.error":
		if len(payload.ID)+len(payload.Response.ID) != 0 {
			return rawResponsesProbeCommit
		}
		var rootStatus, nestedStatus string
		_ = json.Unmarshal(payload.Status, &rootStatus)
		_ = json.Unmarshal(payload.Response.Status, &nestedStatus)
		if event == "" && payload.Error == nil && rootStatus != "failed" && nestedStatus != "failed" {
			return rawResponsesProbeCommit
		}
		if len(payload.Response.Status) != 0 && nestedStatus != "failed" {
			return rawResponsesProbeCommit
		}
		// A gateway error envelope can carry the numeric HTTP status alongside the Responses event.
		status := string(bytes.TrimSpace(payload.Status))
		if status != "" && status != "429" && status != "503" && rootStatus != "failed" {
			return rawResponsesProbeCommit
		}
		statusCode := string(bytes.TrimSpace(payload.StatusCode))
		switch statusCode {
		case "", "429", "503":
		default:
			return rawResponsesProbeCommit
		}
		if statusCode != "" && (status == "429" || status == "503") && statusCode != status {
			return rawResponsesProbeCommit
		}
		hasCapacity := false
		for _, detail := range []*rawResponsesCapacityError{payload.Error, payload.Response.Error} {
			if detail != nil {
				if !detail.isCapacity() {
					return rawResponsesProbeCommit
				}
				hasCapacity = true
			}
		}
		if (event == "error" || event == "response.error") && (payload.Code != "" || payload.Message != "" || payload.Param != "") {
			detail := payload.rawResponsesCapacityError
			detail.Type = "" // type describes the SSE frame in the flat form.
			if !detail.isCapacity() {
				return rawResponsesProbeCommit
			}
			hasCapacity = true
		}
		if hasCapacity {
			if !complete {
				return rawResponsesProbeHold
			}
			if rawResponsesUniqueJSONFields(f.data) {
				return rawResponsesProbeReplay
			}
		}
	}
	return rawResponsesProbeCommit
}

// Inspect the original JSON before replay because struct decoding can hide earlier fields.
func rawResponsesUniqueJSONFields(data []byte) bool {
	decoder := stdjson.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if !readRawResponsesUniqueJSONValue(decoder) {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}

func readRawResponsesUniqueJSONValue(decoder *stdjson.Decoder) bool {
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	switch token {
	case stdjson.Delim('{'):
		seen := make(map[string]struct{})
		for decoder.More() {
			key, err := decoder.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return false
			}
			name = strings.ToLower(name) // Match the struct decoder's case-insensitive lookup.
			if _, exists := seen[name]; exists || !readRawResponsesUniqueJSONValue(decoder) {
				return false
			}
			seen[name] = struct{}{}
		}
	case stdjson.Delim('['):
		for decoder.More() {
			if !readRawResponsesUniqueJSONValue(decoder) {
				return false
			}
		}
	default:
		return true
	}
	_, err = decoder.Token()
	return err == nil
}

func (e rawResponsesCapacityError) isCapacity() bool {
	if e.Param != "" {
		return false
	}
	typ := strings.ToLower(strings.TrimSpace(e.Type))
	switch typ {
	case "", "server_error", "service_unavailable_error", "invalid_request_error", "rate_limit_error",
		"rate_limit", "rate_limit_exceeded", "server_is_overloaded", "slow_down":
	default:
		return false
	}
	switch strings.ToLower(strings.TrimSpace(e.Code)) {
	case "server_is_overloaded", "slow_down", "rate_limit", "rate_limit_exceeded":
		return true
	case "", "server_error", "service_unavailable_error":
	default:
		return false
	}
	if typ == "server_is_overloaded" || typ == "slow_down" || typ == "rate_limit" || typ == "rate_limit_exceeded" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(e.Message)) {
	case "server_is_overloaded", "slow_down", "server_overloaded", "server is overloaded",
		"our servers are currently overloaded. please try again later.",
		"selected model is at capacity", "selected model is at capacity. please try a different model.":
		return true
	}
	return false
}
