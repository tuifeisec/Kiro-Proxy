package converter

import (
	"bytes"

	json "github.com/goccy/go-json"
)

// ResponsesTokenUsage is the normalized billable usage from a Responses event.
// ExplicitZero distinguishes a reported zero snapshot from missing usage.
type ResponsesTokenUsage struct {
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	ExplicitZero     bool
}

// MergeJSON combines cumulative token counters without adding repeated snapshots.
func (dst *ResponsesTokenUsage) MergeJSON(raw json.RawMessage) {
	if len(raw) > 0 && validResponsesUsage(raw) {
		dst.merge(decodeResponsesTokenUsage(raw).totals())
	}
}

// MergeEvent selects the usage of one event before accumulating it with earlier events.
func (dst *ResponsesTokenUsage) MergeEvent(root, nested json.RawMessage, terminal ResponsesTerminal) {
	if terminal.Outcome == StreamOutcomeCompleted {
		raw, usage := terminalResponsesUsage(root, nested)
		if len(raw) > 0 {
			*dst = usage.totals()
		}
		return
	}
	dst.merge(decodeResponsesEventUsage(root, nested, terminal).totals())
}

func (dst *ResponsesTokenUsage) merge(usage ResponsesTokenUsage) {
	dst.InputTokens = max(dst.InputTokens, usage.InputTokens)
	dst.OutputTokens = max(dst.OutputTokens, usage.OutputTokens)
	dst.CacheReadTokens = max(dst.CacheReadTokens, usage.CacheReadTokens)
	dst.CacheWriteTokens = max(dst.CacheWriteTokens, usage.CacheWriteTokens)
	dst.ExplicitZero = !dst.hasNonzeroCount() && (dst.ExplicitZero || usage.ExplicitZero)
}

func (u ResponsesTokenUsage) hasNonzeroCount() bool {
	return u.InputTokens != 0 || u.OutputTokens != 0 || u.CacheReadTokens != 0 || u.CacheWriteTokens != 0
}

const (
	missingUsageCount = -1
	invalidUsageCount = -2
)

type responsesUsageFields struct {
	input, output, cacheRead, cacheWrite int
	totalZero                            bool
}

func (u responsesUsageFields) reported() bool {
	return max(u.input, u.output, u.cacheRead, u.cacheWrite) >= 0 || u.totalZero
}

func (u *responsesUsageFields) accumulate(snapshot responsesUsageFields) {
	u.input = max(u.input, snapshot.input)
	u.output = max(u.output, snapshot.output)
	u.cacheRead = max(u.cacheRead, snapshot.cacheRead)
	u.cacheWrite = max(u.cacheWrite, snapshot.cacheWrite)
	u.totalZero = u.totalZero || snapshot.totalZero
}

func (u responsesUsageFields) totals() ResponsesTokenUsage {
	usage := ResponsesTokenUsage{
		InputTokens:      max(0, u.input),
		OutputTokens:     max(0, u.output),
		CacheReadTokens:  max(0, u.cacheRead),
		CacheWriteTokens: max(0, u.cacheWrite),
	}
	usage.ExplicitZero = !usage.hasNonzeroCount() && u.reported()
	return usage
}

// ResponsesTerminalUsage selects the original usage object for a validated terminal.
func ResponsesTerminalUsage(root, nested json.RawMessage) json.RawMessage {
	selected, _ := terminalResponsesUsage(root, nested)
	return selected
}

func terminalResponsesUsage(root, nested json.RawMessage) (json.RawMessage, responsesUsageFields) {
	if usage := decodeResponsesTokenUsage(nested); usage.reported() {
		return nested, usage
	}
	if bytes.Equal(bytes.TrimSpace(root), []byte("null")) {
		root = nil
	}
	return root, decodeResponsesTokenUsage(root)
}

// ResponsesUsageInputOutput returns input and output counts for a valid usage object.
func ResponsesUsageInputOutput(raw json.RawMessage) (input, output int, known bool) {
	usage := decodeResponsesTokenUsage(raw)
	return usage.input, usage.output, usage.input >= 0 && usage.output >= 0
}

// ResponsesUsageOutput selects the canonical output count with compatibility fallback.
func ResponsesUsageOutput(fields map[string]json.RawMessage) (output int, known bool) {
	output = usageCount(fields, "output_tokens", "completion_tokens")
	return output, output >= 0
}

// ResponsesUsageReasoning selects the native detail before the compatible alias.
func ResponsesUsageReasoning(output, completion map[string]json.RawMessage) (tokens int64, present, valid bool) {
	count := firstReportedUsageCount(usageCount(output, "reasoning_tokens"), usageCount(completion, "reasoning_tokens"))
	return int64(count), count != missingUsageCount, count != invalidUsageCount
}

func decodeResponsesEventUsage(root, nested json.RawMessage, terminal ResponsesTerminal) responsesUsageFields {
	if terminal.InvalidCompletion {
		if !validResponsesUsage(root) {
			root = nil
		}
		if !validResponsesUsage(nested) {
			nested = nil
		}
	}
	usage := decodeResponsesTokenUsage(nested)
	fallback := decodeResponsesTokenUsage(root)
	useReported := func(nested, root int) int {
		if nested >= 0 {
			return nested
		}
		return root
	}
	return responsesUsageFields{
		input:      useReported(usage.input, fallback.input),
		output:     useReported(usage.output, fallback.output),
		cacheRead:  useReported(usage.cacheRead, fallback.cacheRead),
		cacheWrite: useReported(usage.cacheWrite, fallback.cacheWrite),
		totalZero:  usage.totalZero || fallback.totalZero,
	}
}

func decodeResponsesTokenUsage(raw json.RawMessage) responsesUsageFields {
	return decodeResponsesUsageFields(usageObject(raw))
}

func decodeResponsesUsageFields(wire map[string]json.RawMessage) responsesUsageFields {
	promptDetails := usageObject(wire["prompt_tokens_details"])
	inputDetails := usageObject(wire["input_tokens_details"])
	cacheCreation := usageObject(wire["cache_creation"])
	input := usageCount(wire, "input_tokens", "prompt_tokens")
	cacheRead := firstReportedUsageCount(
		usageCount(inputDetails, "cached_tokens", "cache_read_tokens"),
		usageCount(wire, "cache_read_input_tokens"),
		usageCount(promptDetails, "cached_tokens", "cache_read_tokens"),
		usageCount(wire, "prompt_cache_hit_tokens"),
	)
	miss := usageCount(wire, "prompt_cache_miss_tokens")
	if input < 0 {
		if cacheRead >= 0 && miss >= 0 {
			input = cacheRead + miss
			if input < 0 {
				input = invalidUsageCount
			}
		} else if miss == invalidUsageCount {
			input = invalidUsageCount
		}
	}
	cache5m := usageCount(cacheCreation, "ephemeral_5m_input_tokens")
	cache1h := usageCount(cacheCreation, "ephemeral_1h_input_tokens")
	cacheCreationSum := missingUsageCount
	if cache5m == invalidUsageCount || cache1h == invalidUsageCount {
		cacheCreationSum = invalidUsageCount
	} else if cache5m >= 0 || cache1h >= 0 {
		cacheCreationSum = max(0, cache5m) + max(0, cache1h)
		if cacheCreationSum < 0 {
			cacheCreationSum = invalidUsageCount
		}
	}
	output, _ := ResponsesUsageOutput(wire)
	return responsesUsageFields{
		input:     input,
		output:    output,
		cacheRead: cacheRead,
		cacheWrite: firstReportedUsageCount(usageCount(inputDetails, "cache_write_tokens"),
			usageCount(wire, "cache_creation_input_tokens"), usageCount(promptDetails, "cache_write_tokens"), cacheCreationSum),
		totalZero: usageCount(wire, "total_tokens") == 0,
	}
}

func usageObject(raw json.RawMessage) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if len(raw) > 0 && json.Unmarshal(raw, &fields) == nil {
		return fields
	}
	return nil
}

func usageCount(fields map[string]json.RawMessage, names ...string) int {
	count := missingUsageCount
	for _, name := range names {
		raw := bytes.TrimSpace(fields[name])
		if len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
			if n, err := decodeNonNegativeInteger(raw); err == nil && int64(int(n)) == n {
				return int(n)
			}
			count = invalidUsageCount
		}
	}
	return count
}

func firstReportedUsageCount(counts ...int) int {
	result := missingUsageCount
	for _, count := range counts {
		if count >= 0 {
			return count
		}
		if count == invalidUsageCount {
			result = invalidUsageCount
		}
	}
	return result
}
