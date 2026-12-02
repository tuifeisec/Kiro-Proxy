package converter

import (
	"bytes"
	"strings"

	json "github.com/goccy/go-json"
)

type ResponsesEventFields struct {
	Type              json.RawMessage `json:"type"`
	Status            json.RawMessage `json:"status"`
	Error             json.RawMessage `json:"error"`
	Response          json.RawMessage `json:"response"`
	Usage             json.RawMessage `json:"usage"`
	ID                json.RawMessage `json:"id"`
	Object            json.RawMessage `json:"object"`
	Output            json.RawMessage `json:"output"`
	IncompleteDetails json.RawMessage `json:"incomplete_details"`
}

type ResponsesTerminal struct {
	Outcome           StreamOutcome
	EventType         string
	Status            string
	Error             json.RawMessage
	Response          *ResponsesEventFields
	InvalidCompletion bool
}

// Terminal shares terminal evidence between the probe, the wire observer, and
// the converter. Failure evidence wins over completion.
func (payload ResponsesEventFields) Terminal(eventType string) ResponsesTerminal {
	payloadType := responsesTerminalString(payload.Type)
	if eventType == "" || eventType == "message" ||
		(responsesFailureEvent(payloadType) && (!responsesFailureEvent(eventType) || eventType == "response.incomplete")) {
		eventType = payloadType
	}
	state := ResponsesTerminal{Outcome: StreamOutcomePending, EventType: eventType, Error: payload.Error}
	rawResponse := bytes.TrimSpace(payload.Response)
	var nested json.RawMessage
	if len(rawResponse) > 0 && json.Unmarshal(rawResponse, &state.Response) == nil && state.Response != nil {
		nested = state.Response.Status
		if !responsesHasError(state.Error) {
			state.Error = state.Response.Error
		}
	} else {
		state.Response = nil
	}
	root := payload.Status
	rootStatus := responsesTerminalString(root)
	nestedStatus := responsesTerminalString(nested)
	switch {
	case rootStatus == "failed" || nestedStatus == "failed":
		state.Status = "failed"
	case rootStatus == "incomplete" || nestedStatus == "incomplete":
		state.Status = "incomplete"
	}
	if responsesFailureEvent(eventType) || state.Status == "failed" || state.Status == "incomplete" || responsesHasError(state.Error) {
		state.Outcome = StreamOutcomeUpstreamProtocolFailure
		return state
	}

	explicit := rootStatus == "completed" || nestedStatus == "completed"
	if explicit || eventType == "response.completed" || payloadType == "response.completed" {
		if (len(root) > 0 && rootStatus != "completed") || (len(nested) > 0 && nestedStatus != "completed") ||
			(len(rawResponse) > 0 && nestedStatus != "completed" && !state.Response.hasResponseFields()) ||
			(!explicit && state.Response == nil) || !payload.validCompletionFields() ||
			(state.Response != nil && !state.Response.validCompletionFields()) {
			state.Outcome = StreamOutcomeUpstreamProtocolFailure
			state.InvalidCompletion = true
		} else {
			state.Outcome = StreamOutcomeCompleted
		}
	}
	return state
}

func (payload ResponsesEventFields) validCompletionFields() bool {
	if len(payload.ID) > 0 && strings.TrimSpace(responsesTerminalString(payload.ID)) == "" {
		return false
	}
	return validResponsesUsage(payload.Usage)
}

func validResponsesUsage(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return true
	}
	var usage map[string]json.RawMessage
	if json.Unmarshal(raw, &usage) != nil || usage == nil {
		return false
	}
	var outputDetails, completionDetails map[string]json.RawMessage
	for _, name := range []string{"input_tokens_details", "output_tokens_details", "prompt_tokens_details", "completion_tokens_details", "cache_creation"} {
		if details := usage[name]; len(details) > 0 {
			var counts map[string]json.RawMessage
			if json.Unmarshal(details, &counts) != nil {
				return false
			}
			switch name {
			case "output_tokens_details":
				outputDetails = counts
			case "completion_tokens_details":
				completionDetails = counts
			}
		}
	}
	fields := decodeResponsesUsageFields(usage)
	_, _, reasoningValid := ResponsesUsageReasoning(outputDetails, completionDetails)
	audio := firstReportedUsageCount(usageCount(outputDetails, "audio_tokens"), usageCount(completionDetails, "audio_tokens"))
	return fields.input != invalidUsageCount && fields.output != invalidUsageCount &&
		fields.cacheRead != invalidUsageCount && fields.cacheWrite != invalidUsageCount &&
		usageCount(usage, "total_tokens") != invalidUsageCount && reasoningValid && audio != invalidUsageCount
}

func (response *ResponsesEventFields) hasResponseFields() bool {
	if response == nil {
		return false
	}
	return responsesTerminalString(response.ID) != "" || responsesTerminalString(response.Object) == "response" ||
		bytes.HasPrefix(bytes.TrimSpace(response.Output), []byte("[")) || bytes.HasPrefix(bytes.TrimSpace(response.Usage), []byte("{"))
}

func responsesTerminalString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	value, _ := decodeRawString(raw)
	return value
}

func responsesFailureEvent(eventType string) bool {
	switch eventType {
	case "response.failed", "response.incomplete", "response.error", "error":
		return true
	}
	return false
}

func responsesHasError(raw json.RawMessage) bool {
	switch strings.TrimSpace(string(raw)) {
	case "", "null", `""`:
		return false
	}
	return true
}
