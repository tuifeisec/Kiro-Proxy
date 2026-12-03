package proxy

import (
	"bytes"
	"strings"

	"kiro-proxy/converter"

	json "github.com/goccy/go-json"
)

// observeRawResponsesTerminal observes protocol state without changing the
// response bytes. Diagnostic values are allowlisted; upstream messages may
// contain prompts or credentials and must never enter request_usage.
func observeRawResponsesTerminal(eventType string, data []byte, usage *localCompatUsage, failureSeen bool) (terminal, failure bool, diagnostic string) {
	if eventType != "response.completed" && eventType != "response.incomplete" &&
		eventType != "response.failed" && eventType != "response.error" && eventType != "error" &&
		!bytes.Contains(data, []byte("completed")) &&
		!bytes.Contains(data, []byte("incomplete")) &&
		!bytes.Contains(data, []byte("failed")) &&
		!bytes.Contains(data, []byte("error")) &&
		!bytes.Contains(data, []byte(`"usage"`)) &&
		!bytes.Contains(data, []byte(`\u`)) && !rawResponsesHasFoldedError(data) {
		return false, false, ""
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(data, &payload) != nil {
		return false, false, ""
	}
	return observeRawResponsesTerminalPayload(eventType, payload, usage, failureSeen)
}

func rawResponsesHasFoldedError(data []byte) bool {
	for i, ch := range data {
		if ch == '"' {
			if end := bytes.IndexByte(data[i+1:], '"'); end >= 0 && bytes.EqualFold(data[i+1:i+1+end], []byte("error")) {
				return true
			}
		}
	}
	return false
}

func observeRawResponsesTerminalPayload(eventType string, payload map[string]json.RawMessage, usage *localCompatUsage, failureSeen bool) (terminal, failure bool, diagnostic string) {
	state := rawResponsesTerminalState(eventType, payload)
	if !failureSeen || state.Outcome != converter.StreamOutcomeCompleted {
		mergeResponsesEventUsage(usage, payload, state)
	}
	if state.Outcome != converter.StreamOutcomeUpstreamProtocolFailure {
		return state.Outcome == converter.StreamOutcomeCompleted, false, ""
	}
	return true, true, rawResponsesTerminalDiagnostic(state, payload["incomplete_details"])
}

func rawResponsesTerminalState(eventType string, payload map[string]json.RawMessage) converter.ResponsesTerminal {
	fields := converter.ResponsesEventFields{
		Type: payload["type"], Status: payload["status"], Error: payload["error"], Response: payload["response"],
		ID: payload["id"], Usage: payload["usage"],
	}
	return fields.Terminal(eventType)
}

func rawResponsesTerminalDiagnostic(state converter.ResponsesTerminal, rootIncompleteDetails json.RawMessage) string {
	if state.InvalidCompletion {
		return "invalid response.completed envelope"
	}
	parts := make([]string, 0, 5)
	switch state.EventType {
	case "response.failed", "response.incomplete", "response.error", "error":
		parts = append(parts, "event="+state.EventType)
	default:
		switch state.Status {
		case "failed", "incomplete":
			parts = append(parts, "status="+state.Status)
		default:
			parts = append(parts, "event=error")
		}
	}
	var detail struct {
		Code  string `json:"code"`
		Type  string `json:"type"`
		Param string `json:"param"`
	}
	_ = json.Unmarshal(state.Error, &detail)
	if knownRawResponsesErrorType(detail.Type) {
		parts = append(parts, "type="+detail.Type)
	}
	if knownRawResponsesErrorCode(detail.Code) {
		parts = append(parts, "code="+detail.Code)
	}
	if knownRawResponsesErrorParam(detail.Param) {
		parts = append(parts, "param="+detail.Param)
	}
	reason := ""
	if state.Response != nil {
		reason = rawResponsesIncompleteReason(state.Response.IncompleteDetails)
	}
	if reason == "" {
		reason = rawResponsesIncompleteReason(rootIncompleteDetails)
	}
	if reason == "max_output_tokens" || reason == "content_filter" {
		parts = append(parts, "reason="+reason)
	}
	return "raw Responses stream reported failure (" + strings.Join(parts, ", ") + ")"
}

func rawResponsesIncompleteReason(raw json.RawMessage) string {
	var details struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(raw, &details) != nil {
		return ""
	}
	return details.Reason
}

func knownRawResponsesErrorType(value string) bool {
	switch value {
	case "invalid_request_error", "server_error", "rate_limit_error", "authentication_error", "permission_error", "not_found_error", "overloaded_error", "api_error":
		return true
	}
	return false
}

func knownRawResponsesErrorCode(value string) bool {
	switch value {
	case "unsupported_parameter", "invalid_parameter", "invalid_request", "invalid_request_error", "model_not_found", "context_length_exceeded", "rate_limit_exceeded", "insufficient_quota", "server_error", "internal_error", "invalid_api_key", "unsupported_value", "unsupported_model", "content_policy_violation", "upstream_stream_interrupted":
		return true
	}
	return false
}

func knownRawResponsesErrorParam(value string) bool {
	switch value {
	case "metadata", "model", "input", "instructions", "tools", "tool_choice", "reasoning", "reasoning.effort", "store", "stream", "max_output_tokens", "temperature", "top_p", "text", "text.format", "previous_response_id", "conversation", "prompt_cache_key", "thinking", "output_config", "max_tokens", "system":
		return true
	}
	return false
}
