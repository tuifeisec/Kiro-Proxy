package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"kiro-proxy/converter"

	json "github.com/goccy/go-json"
)

const (
	maxSSEPrecommitBuffer          = 1 << 20
	maxResponsesSSEPrecommitBuffer = 4 << 20
)

var (
	errSSEPrecommitTimeout         = errors.New("SSE precommit timeout")
	errSSEPrecommitBufferExceeded  = errors.New("SSE precommit buffer limit exceeded")
	errSSEPrecommitMissingEvent    = errors.New("SSE stream ended before first valid event")
	errSSEPrecommitUpstream        = errors.New("SSE upstream failure before commit")
	errSSEPrecommitInvalidTerminal = errors.New("invalid SSE terminal before commit")
)

type sseProbeProtocol uint8

const (
	sseProbeChat sseProbeProtocol = iota
	sseProbeResponses
	sseProbeAnthropic
	sseProbeGemini
)

type sseProbeResult struct {
	prefix []byte
	err    error
}

type responsesPrecommitError struct {
	cause  error
	detail string
	usage  localCompatUsage
}

func (e *responsesPrecommitError) Error() string {
	if e.detail == "" {
		return e.cause.Error()
	}
	return e.cause.Error() + ": " + e.detail
}

func (e *responsesPrecommitError) Unwrap() error { return e.cause }

func precommitErrorUsage(err error) localCompatUsage {
	var failure *responsesPrecommitError
	if errors.As(err, &failure) {
		return failure.usage
	}
	return localCompatUsage{}
}

// probeSSEPrecommit waits for the first valid protocol event before the
// response is committed downstream. On success, every byte consumed while
// probing is restored to resp.Body.
func probeSSEPrecommit(
	ctx context.Context,
	resp *http.Response,
	provider string,
	endpoint string,
	timeout time.Duration,
	maxBufferedBytes int,
) error {
	if resp == nil || resp.Body == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		_ = resp.Body.Close()
		return err
	}

	body := resp.Body
	protocol := sseProtocol(provider, endpoint)
	dispatchedProtocol := upstreamContentProtocolFromResponse(resp)
	if dispatchedProtocol == "" {
		dispatchedProtocol = upstreamContentProtocolFromContext(ctx)
	}
	switch dispatchedProtocol {
	case contentMetricProtocolChat:
		protocol = sseProbeChat
	case contentMetricProtocolResponses:
		protocol = sseProbeResponses
	case contentMetricProtocolAnthropic:
		protocol = sseProbeAnthropic
	case contentMetricProtocolGemini:
		protocol = sseProbeGemini
	}
	maxLimit := maxSSEPrecommitBuffer
	if protocol == sseProbeResponses {
		maxLimit = maxResponsesSSEPrecommitBuffer
	}
	limit := maxBufferedBytes
	if limit <= 0 || limit > maxLimit {
		limit = maxLimit
	}
	resultCh := make(chan sseProbeResult, 1)
	go func() {
		prefix, err := readUntilValidSSEEvent(body, protocol, limit)
		resultCh <- sseProbeResult{prefix: prefix, err: err}
	}()

	var timer *time.Timer
	var timeoutCh <-chan time.Time
	if timeout > 0 {
		timer = time.NewTimer(timeout)
		timeoutCh = timer.C
		defer timer.Stop()
	}

	select {
	case result := <-resultCh:
		if ctxErr := ctx.Err(); ctxErr != nil {
			_ = body.Close()
			return ctxErr
		}
		if result.err != nil {
			_ = body.Close()
			return result.err
		}
		resp.Body = &prefixedReadCloser{
			reader: io.MultiReader(bytes.NewReader(result.prefix), body),
			closer: body,
		}
		return nil
	case <-ctx.Done():
		_ = body.Close()
		return ctx.Err()
	case <-timeoutCh:
		_ = body.Close()
		return errSSEPrecommitTimeout
	}
}

func readUntilValidSSEEvent(body io.Reader, protocol sseProbeProtocol, limit int) ([]byte, error) {
	prefix := make([]byte, 0, min(limit, 32*1024))
	readBuffer := make([]byte, 4096)
	eventStart, lineStart, cursor := 0, 0, 0
	afterCR := false

	for {
		remaining := limit - len(prefix)
		if remaining <= 0 {
			return prefix, fmt.Errorf("%w: %d bytes", errSSEPrecommitBufferExceeded, limit)
		}
		n, readErr := body.Read(readBuffer[:min(len(readBuffer), remaining)])
		if n > 0 {
			prefix = append(prefix, readBuffer[:n]...)
			for cursor < len(prefix) {
				if afterCR {
					afterCR = false
					if prefix[cursor] == '\n' {
						if eventStart == cursor {
							eventStart++
						}
						cursor++
						lineStart = cursor
						continue
					}
				}
				next := bytes.IndexAny(prefix[cursor:], "\r\n")
				if next < 0 {
					cursor = len(prefix)
					break
				}
				lineEnd := cursor + next
				afterCR = prefix[lineEnd] == '\r'
				cursor = lineEnd + 1
				if lineEnd == lineStart {
					accepted, eventErr := classifySSEEvent(protocol, prefix[eventStart:lineStart])
					if eventErr != nil {
						return prefix, eventErr
					}
					if accepted {
						return prefix, nil
					}
					eventStart = cursor
				}
				lineStart = cursor
			}
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return prefix, errSSEPrecommitMissingEvent
			}
			return prefix, fmt.Errorf("SSE precommit read: %w", readErr)
		}
		if n == 0 {
			return prefix, io.ErrNoProgress
		}
	}
}

func classifySSEEvent(protocol sseProbeProtocol, event []byte) (bool, error) {
	var eventType string
	dataLines := make([]string, 0, 1)
	for len(event) > 0 {
		line := event
		if newline := bytes.IndexAny(event, "\r\n"); newline >= 0 {
			afterCR := event[newline] == '\r'
			line, event = event[:newline], event[newline+1:]
			if afterCR && len(event) > 0 && event[0] == '\n' {
				event = event[1:]
			}
		} else {
			event = nil
		}
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		field, value, found := bytes.Cut(line, []byte{':'})
		if !found {
			value = nil
		}
		value = bytes.TrimPrefix(value, []byte{' '})
		switch string(field) {
		case "event":
			eventType = string(value)
		case "data":
			dataLines = append(dataLines, string(value))
		}
	}

	data := strings.TrimSpace(strings.Join(dataLines, "\n"))
	if data == "" {
		return false, nil
	}
	if data == "[DONE]" {
		return protocol == sseProbeChat, nil
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(data), &payload); err != nil {
		return false, nil
	}
	if payload == nil && (protocol != sseProbeResponses || !isSSEFailureEventType(eventType)) {
		return false, nil
	}
	if rawType, ok := payload["type"]; ok && protocol != sseProbeResponses {
		var payloadType string
		if json.Unmarshal(rawType, &payloadType) == nil && payloadType != "" {
			if eventType == "" || isSSEFailureEventType(payloadType) {
				eventType = payloadType
			}
		}
	}

	switch protocol {
	case sseProbeResponses:
		return classifyResponsesProbeEvent(eventType, payload)
	case sseProbeAnthropic:
		return classifyAnthropicProbeEvent(eventType, data)
	case sseProbeGemini:
		return classifyGeminiProbeEvent(eventType, payload, data)
	default:
		return classifyChatProbeEvent(eventType, payload, data)
	}
}

func isSSEFailureEventType(eventType string) bool {
	switch eventType {
	case "error", "response.error", "response.failed", "response.incomplete":
		return true
	default:
		return false
	}
}

func classifyResponsesProbeEvent(eventType string, payload map[string]json.RawMessage) (bool, error) {
	state := rawResponsesTerminalState(eventType, payload)
	if state.Outcome == converter.StreamOutcomeUpstreamProtocolFailure {
		cause := errSSEPrecommitUpstream
		if state.InvalidCompletion {
			cause = errSSEPrecommitInvalidTerminal
		}
		failure := &responsesPrecommitError{cause: cause, detail: rawResponsesTerminalDiagnostic(state, payload["incomplete_details"])}
		mergeResponsesEventUsage(&failure.usage, payload, state)
		return false, failure
	}
	if state.Outcome == converter.StreamOutcomeCompleted {
		return true, nil
	}
	switch state.EventType {
	case "response.output_text.delta", "response.function_call_arguments.delta",
		"response.reasoning_text.delta", "response.reasoning_summary_text.delta", "response.refusal.delta":
		return hasNonEmptyJSONString(payload, "delta"), nil
	case "response.output_text.done":
		return hasNonEmptyJSONString(payload, "text"), nil
	case "response.function_call_arguments.done":
		return hasNonEmptyJSONString(payload, "arguments"), nil
	case "response.output_item.added", "response.output_item.done":
		var item struct {
			Type string `json:"type"`
		}
		if rawItem := payload["item"]; len(rawItem) > 0 && json.Unmarshal(rawItem, &item) == nil {
			return item.Type == "function_call" || item.Type == "reasoning" || item.Type == "message", nil
		}
		return false, nil
	case "response.created", "response.in_progress", "response.queued":
		return true, nil
	case "response.content_part.added":
		var part struct {
			Type string `json:"type"`
		}
		return json.Unmarshal(payload["part"], &part) == nil && (part.Type == "output_text" || part.Type == "refusal"), nil
	}
	return false, nil
}

func classifyAnthropicProbeEvent(eventType, data string) (bool, error) {
	switch eventType {
	case "error":
		return false, fmt.Errorf("%w: %s", errSSEPrecommitUpstream, compactProbeDetail(data))
	case "message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop":
		return true, nil
	default:
		return false, nil
	}
}

func classifyChatProbeEvent(eventType string, payload map[string]json.RawMessage, data string) (bool, error) {
	if eventType == "error" || hasNonNullJSONField(payload, "error") {
		return false, fmt.Errorf("%w: %s", errSSEPrecommitUpstream, compactProbeDetail(data))
	}
	if rawChoices, ok := payload["choices"]; ok {
		var choices []json.RawMessage
		if json.Unmarshal(rawChoices, &choices) == nil {
			return true, nil
		}
	}
	if rawObject, ok := payload["object"]; ok {
		var object string
		if json.Unmarshal(rawObject, &object) == nil && object == "chat.completion.chunk" {
			return true, nil
		}
	}
	return false, nil
}

func classifyGeminiProbeEvent(eventType string, payload map[string]json.RawMessage, data string) (bool, error) {
	if eventType == "error" || hasNonNullJSONField(payload, "error") {
		return false, fmt.Errorf("%w: %s", errSSEPrecommitUpstream, compactProbeDetail(data))
	}
	if rawCandidates, ok := payload["candidates"]; ok {
		var candidates []json.RawMessage
		if json.Unmarshal(rawCandidates, &candidates) == nil && len(candidates) > 0 {
			return true, nil
		}
	}
	if rawUsage, ok := payload["usageMetadata"]; ok && string(rawUsage) != "null" {
		var usage map[string]json.RawMessage
		if json.Unmarshal(rawUsage, &usage) == nil {
			return true, nil
		}
	}
	return false, nil
}

func hasNonNullJSONField(payload map[string]json.RawMessage, field string) bool {
	raw, ok := payload[field]
	return ok && len(raw) > 0 && string(raw) != "null"
}

func hasNonEmptyJSONString(payload map[string]json.RawMessage, field string) bool {
	var value string
	raw, ok := payload[field]
	return ok && json.Unmarshal(raw, &value) == nil && value != ""
}

func compactProbeDetail(data string) string {
	const maxDetailBytes = 512
	if len(data) <= maxDetailBytes {
		return data
	}
	return data[:maxDetailBytes] + "..."
}

func sseProtocol(provider, endpoint string) sseProbeProtocol {
	provider = strings.ToLower(strings.TrimSpace(provider))
	switch {
	case provider == "anthropic":
		return sseProbeAnthropic
	case provider == "gemini":
		return sseProbeGemini
	case provider == "codex" || upstreamEndpointProtocol(endpoint) == contentMetricProtocolResponses:
		return sseProbeResponses
	default:
		return sseProbeChat
	}
}

func sseProbeEndpointForResponse(resp *http.Response, fallback string) string {
	if resp != nil && resp.Request != nil && resp.Request.URL != nil {
		if path := resp.Request.URL.EscapedPath(); path != "" {
			return path
		}
	}
	return fallback
}
