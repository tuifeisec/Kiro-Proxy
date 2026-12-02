package converter

import json "github.com/goccy/go-json"

// AnthropicUsage preserves the presence of each reported token count.
type AnthropicUsage struct {
	InputTokens  *int `json:"input_tokens"`
	OutputTokens *int `json:"output_tokens"`
	CacheRead    *int `json:"cache_read_input_tokens"`
	CacheWrite   *int `json:"cache_creation_input_tokens"`
}

// Merge accumulates reported counts. An error can reset a field to zero
// and can carry valid counts alongside invalid ones.
func (dst *AnthropicUsage) Merge(raw json.RawMessage, terminalError bool) {
	var fields map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &fields) != nil {
		return
	}
	merged := *dst
	for _, field := range []struct {
		name        string
		destination **int
	}{
		{"input_tokens", &merged.InputTokens},
		{"output_tokens", &merged.OutputTokens},
		{"cache_read_input_tokens", &merged.CacheRead},
		{"cache_creation_input_tokens", &merged.CacheWrite},
	} {
		value := fields[field.name]
		if len(value) == 0 {
			continue
		}
		var count *int
		if err := json.Unmarshal(value, &count); err != nil {
			if !terminalError {
				return
			}
			continue
		}
		if count != nil && *count >= 0 &&
			(*field.destination == nil || *count > **field.destination || (terminalError && *count == 0)) {
			*field.destination = count
		}
	}
	*dst = merged
}
