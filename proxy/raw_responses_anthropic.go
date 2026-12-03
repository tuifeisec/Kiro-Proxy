package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"kiro-proxy/converter"
	"kiro-proxy/store"

	json "github.com/goccy/go-json"
)

func (f *Forwarder) prepareRawResponsesAnthropicBodyMeasured(body []byte, pre *Preflight, model *store.Model) ([]byte, time.Duration, error) {
	started := time.Now()
	prepared, err := prepareRawResponsesAnthropicBody(body, pre, model)
	return prepared, time.Since(started), err
}

// prepareRawResponsesAnthropicBody converts the Responses envelope to the
// Anthropic Messages schema. Unsupported input item kinds fail here instead of
// being silently dropped.
func prepareRawResponsesAnthropicBody(body []byte, pre *Preflight, model *store.Model) ([]byte, error) {
	if model == nil {
		return nil, fmt.Errorf("raw Responses Anthropic model is missing")
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil || root == nil {
		return nil, fmt.Errorf("parse raw Responses JSON: %w", err)
	}
	var input json.RawMessage
	if raw := root["input"]; len(raw) > 0 {
		input = raw
	} else {
		return nil, fmt.Errorf("raw Responses input is required for Anthropic")
	}
	var messages []map[string]json.RawMessage
	if err := json.Unmarshal(input, &messages); err != nil {
		var text string
		if err := json.Unmarshal(input, &text); err != nil {
			return nil, fmt.Errorf("raw Responses input must be an array or string: %w", err)
		}
		messages = []map[string]json.RawMessage{{"role": json.RawMessage(`"user"`), "content": json.RawMessage(mustJSON(text))}}
	}
	anthropicMessages := make([]map[string]interface{}, 0, len(messages))
	var system string
	if raw := root["instructions"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &system); err != nil {
			return nil, fmt.Errorf("raw Responses instructions must be a string: %w", err)
		}
	}
	// Anthropic 要求同一 assistant 轮里推理块位于 tool_use 之前，并原样回传；
	// 推理 item 先挂起，附着到紧随其后的 assistant 内容最前面。
	var pendingThinking []interface{}
	var skipped reasoningSkipCounts
	messageBlocks := func(content interface{}) []interface{} {
		if text, ok := content.(string); ok {
			if text == "" {
				return nil
			}
			return []interface{}{map[string]interface{}{"type": "text", "text": text}}
		}
		if blocks, ok := content.([]interface{}); ok {
			return blocks
		}
		return []interface{}{map[string]interface{}{"type": "text", "text": content}}
	}
	appendUser := func(content interface{}) {
		skipped.Orphaned += len(pendingThinking)
		pendingThinking = nil
		if last := len(anthropicMessages) - 1; last >= 0 && anthropicMessages[last]["role"] == "user" {
			blocks := messageBlocks(anthropicMessages[last]["content"])
			incoming := messageBlocks(content)
			if len(blocks) == 0 && len(incoming) == 0 {
				return
			}
			anthropicMessages[last]["content"] = append(blocks, incoming...)
			return
		}
		anthropicMessages = append(anthropicMessages, map[string]interface{}{"role": "user", "content": content})
	}
	appendToolResult := func(callID string, content interface{}) {
		block := map[string]interface{}{"type": "tool_result", "tool_use_id": callID, "content": content}
		if last := len(anthropicMessages) - 1; last >= 0 && anthropicMessages[last]["role"] == "user" {
			blocks := messageBlocks(anthropicMessages[last]["content"])
			index := 0
			for index < len(blocks) {
				previous, _ := blocks[index].(map[string]interface{})
				if previous["type"] != "tool_result" {
					break
				}
				index++
			}
			skipped.Orphaned += len(pendingThinking)
			pendingThinking = nil
			blocks = append(blocks, nil)
			copy(blocks[index+1:], blocks[index:])
			blocks[index] = block
			anthropicMessages[last]["content"] = blocks
			return
		}
		appendUser([]interface{}{block})
	}
	appendAssistant := func(blocks []interface{}) {
		blocks = append(pendingThinking, blocks...)
		pendingThinking = nil
		if last := len(anthropicMessages) - 1; last >= 0 && anthropicMessages[last]["role"] == "assistant" {
			if existing, ok := anthropicMessages[last]["content"].([]interface{}); ok {
				anthropicMessages[last]["content"] = append(existing, blocks...)
				return
			}
		}
		anthropicMessages = append(anthropicMessages, map[string]interface{}{"role": "assistant", "content": blocks})
	}
	for _, message := range messages {
		itemType := stringField(message, "type")
		if itemType == "input_text" || itemType == "input_image" {
			convertedContent := anthropicContent([]interface{}{map[string]interface{}{
				"type":      itemType,
				"text":      stringField(message, "text"),
				"image_url": stringField(message, "image_url"),
			}})
			if convertedContent == nil {
				return nil, fmt.Errorf("raw Responses %s cannot be converted to Anthropic", itemType)
			}
			appendUser(convertedContent)
			continue
		}
		if itemType == "reasoning" {
			block, skip := anthropicReasoningFromInput(stringField(message, "encrypted_content"))
			if skip != reasoningKept {
				skipped.add(skip)
				continue
			}
			pendingThinking = append(pendingThinking, block)
			continue
		}
		if itemType == "function_call" {
			id, err := rawStringField(message, "call_id")
			if err != nil {
				return nil, fmt.Errorf("raw Responses function call: %w", err)
			}
			name, err := rawStringField(message, "name")
			if err != nil {
				return nil, fmt.Errorf("raw Responses function call: %w", err)
			}
			appendAssistant([]interface{}{map[string]interface{}{"type": "tool_use", "id": id, "name": name, "input": anthropicToolInput(message["arguments"])}})
			continue
		}
		if itemType == "function_call_output" {
			callID, err := rawStringField(message, "call_id")
			if err != nil {
				return nil, fmt.Errorf("raw Responses function call output: %w", err)
			}
			appendToolResult(callID, decodeRawValue(message["output"]))
			continue
		}
		role, err := rawStringField(message, "role")
		if err != nil {
			role = "user"
		}
		content := decodeRawValue(message["content"])
		switch role {
		case "system", "developer":
			text, ok := anthropicSystemText(content)
			if !ok {
				return nil, fmt.Errorf("raw Responses %s content must be text for Anthropic", role)
			}
			if system != "" {
				system += "\n"
			}
			system += text
		case "assistant":
			converted, err := anthropicAssistantContent(message, content)
			if err != nil {
				return nil, err
			}
			appendAssistant(converted)
		case "function_call_output":
			callID, err := rawStringField(message, "call_id")
			if err != nil {
				return nil, err
			}
			appendToolResult(callID, content)
		default:
			convertedContent := anthropicContent(content)
			if convertedContent == nil {
				return nil, fmt.Errorf("raw Responses message content contains blocks unsupported by Anthropic")
			}
			appendUser(convertedContent)
		}
	}
	skipped.Orphaned += len(pendingThinking)
	skipped.log("Anthropic", model.ModelID)
	if len(anthropicMessages) == 0 {
		return nil, fmt.Errorf("raw Responses request contains no Anthropic messages")
	}
	request := map[string]interface{}{"model": model.ModelID, "messages": anthropicMessages, "max_tokens": converter.AnthropicMaxTokens(0, model.MaxTokens), "stream": rawBoolField(root, "stream", false)}
	if system != "" {
		request["system"] = system
	}
	if raw := root["max_output_tokens"]; len(raw) > 0 {
		var value int
		if json.Unmarshal(raw, &value) != nil || value <= 0 {
			return nil, fmt.Errorf("raw Responses max_output_tokens must be a positive integer")
		}
		request["max_tokens"] = value
	}
	if raw := root["tools"]; len(raw) > 0 {
		tools, err := responsesToolsToAnthropic(raw)
		if err != nil {
			return nil, err
		}
		request["tools"] = tools
	}
	if raw := root["tool_choice"]; len(raw) > 0 {
		choice, err := responsesToolChoiceToAnthropic(raw)
		if err != nil {
			return nil, err
		}
		if choice != nil {
			request["tool_choice"] = choice
		}
	}
	effort, err := rawAnthropicWireEffort(root, pre, model)
	if err != nil {
		return nil, err
	}
	if err := applyRawResponsesAnthropicThinking(request, model, effort); err != nil {
		return nil, err
	}
	return json.Marshal(request)
}
func mustJSON(value string) []byte { encoded, _ := json.Marshal(value); return encoded }
func rawBoolField(root map[string]json.RawMessage, name string, fallback bool) bool {
	var value bool
	if json.Unmarshal(root[name], &value) != nil {
		return fallback
	}
	return value
}
func rawStringField(fields map[string]json.RawMessage, name string) (string, error) {
	var value string
	if json.Unmarshal(fields[name], &value) != nil || strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("%s must be a nonempty string", name)
	}
	return value, nil
}
func anthropicContent(content interface{}) interface{} {
	parts, ok := content.([]interface{})
	if !ok {
		return content
	}
	converted := make([]interface{}, 0, len(parts))
	for _, part := range parts {
		object, ok := part.(map[string]interface{})
		if !ok {
			return nil
		}
		switch object["type"] {
		case "text", "input_text":
			text, ok := object["text"].(string)
			if !ok {
				return nil
			}
			converted = append(converted, map[string]interface{}{"type": "text", "text": text})
		case "image_url", "input_image":
			var url string
			if object["type"] == "input_image" {
				value, ok := object["image_url"].(string)
				if !ok || strings.TrimSpace(value) == "" {
					return nil
				}
				url = value
			} else {
				image, ok := object["image_url"].(map[string]interface{})
				if !ok {
					return nil
				}
				value, ok := image["url"].(string)
				if !ok {
					return nil
				}
				url = value
			}
			url = strings.TrimSpace(url)
			if !strings.HasPrefix(url, "data:") {
				return nil
			}
			media, data, ok := splitDataURL(url)
			if !ok {
				return nil
			}
			converted = append(converted, map[string]interface{}{"type": "image", "source": map[string]interface{}{"type": "base64", "media_type": media, "data": data}})
		default:
			return nil
		}
	}
	return converted
}
func splitDataURL(value string) (string, string, bool) {
	if !strings.HasPrefix(value, "data:") {
		return "", "", false
	}
	parts := strings.SplitN(value[5:], ",", 2)
	if len(parts) != 2 || !strings.HasSuffix(parts[0], ";base64") {
		return "", "", false
	}
	return strings.TrimSuffix(parts[0], ";base64"), parts[1], true
}
func encodeRawArguments(value interface{}) (string, error) {
	if value == nil {
		return "{}", nil
	}
	if text, ok := value.(string); ok {
		var decoded interface{}
		if err := json.Unmarshal([]byte(text), &decoded); err != nil {
			return "", fmt.Errorf("Anthropic tool input must be valid JSON: %w", err)
		}
		value = decoded
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode Anthropic tool input: %w", err)
	}
	return string(encoded), nil
}

func anthropicToolInput(raw json.RawMessage) map[string]interface{} {
	value := decodeRawValue(raw)
	if text, ok := value.(string); ok {
		if err := json.Unmarshal([]byte(text), &value); err != nil {
			return map[string]interface{}{}
		}
	}
	if object, ok := value.(map[string]interface{}); ok && object != nil {
		return object
	}
	return map[string]interface{}{}
}

func anthropicBlockText(part interface{}) (string, bool) {
	block, _ := part.(map[string]interface{})
	switch block["type"] {
	case "input_text", "output_text", "text":
		text, ok := block["text"].(string)
		return text, ok
	}
	return "", false
}

func anthropicSystemText(content interface{}) (string, bool) {
	switch content := content.(type) {
	case string:
		return content, true
	case []interface{}:
		var text strings.Builder
		for _, part := range content {
			value, ok := anthropicBlockText(part)
			if !ok {
				return "", false
			}
			text.WriteString(value)
		}
		return text.String(), true
	}
	return "", false
}

func anthropicAssistantContent(message map[string]json.RawMessage, content interface{}) ([]interface{}, error) {
	blocks := make([]interface{}, 0, 2)
	if text, ok := content.(string); ok && text != "" {
		blocks = append(blocks, map[string]interface{}{"type": "text", "text": text})
	}
	if parts, ok := content.([]interface{}); ok {
		for _, part := range parts {
			if text, ok := anthropicBlockText(part); ok && text != "" {
				blocks = append(blocks, map[string]interface{}{"type": "text", "text": text})
			}
		}
	}
	var calls []map[string]json.RawMessage
	if raw := message["tool_calls"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &calls); err != nil {
			return nil, fmt.Errorf("raw Responses assistant tool calls: %w", err)
		}
	}
	for _, call := range calls {
		id, err := rawStringField(call, "id")
		if err != nil {
			return nil, err
		}
		var function map[string]json.RawMessage
		if err := json.Unmarshal(call["function"], &function); err != nil {
			return nil, fmt.Errorf("assistant tool call function: %w", err)
		}
		name, err := rawStringField(function, "name")
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, map[string]interface{}{"type": "tool_use", "id": id, "name": name, "input": anthropicToolInput(function["arguments"])})
	}
	if len(blocks) == 0 {
		blocks = append(blocks, map[string]interface{}{"type": "text", "text": " "})
	}
	return blocks, nil
}
func responsesToolsToAnthropic(raw json.RawMessage) ([]map[string]interface{}, error) {
	var tools []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &tools); err != nil {
		return nil, fmt.Errorf("raw Responses tools must be an array: %w", err)
	}
	result := make([]map[string]interface{}, 0, len(tools))
	for _, tool := range tools {
		var typ string
		_ = json.Unmarshal(tool["type"], &typ)
		if typ != "function" {
			return nil, fmt.Errorf("raw Responses tool type %q is unsupported by Anthropic", typ)
		}
		definition := tool
		if nested := tool["function"]; len(nested) > 0 {
			if err := json.Unmarshal(nested, &definition); err != nil {
				return nil, err
			}
		}
		name, err := rawStringField(definition, "name")
		if err != nil {
			return nil, err
		}
		inputSchema := decodeRawValue(definition["parameters"])
		if inputSchema == nil {
			inputSchema = map[string]interface{}{"type": "object"}
		}
		description := stringField(definition, "description")
		result = append(result, map[string]interface{}{"name": name, "description": description, "input_schema": inputSchema})
	}
	return result, nil
}
func stringField(fields map[string]json.RawMessage, name string) string {
	var value string
	_ = json.Unmarshal(fields[name], &value)
	return value
}
func responsesToolChoiceToAnthropic(raw json.RawMessage) (interface{}, error) {
	var value string
	if json.Unmarshal(raw, &value) == nil {
		switch value {
		case "auto":
			return map[string]string{"type": "auto"}, nil
		case "required":
			return map[string]string{"type": "any"}, nil
		case "none":
			return nil, nil
		default:
			return nil, fmt.Errorf("raw Responses tool_choice %q is unsupported by Anthropic", value)
		}
	}
	var choice map[string]json.RawMessage
	if err := json.Unmarshal(raw, &choice); err != nil {
		return nil, err
	}
	name, err := rawStringField(choice, "name")
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{"type": "tool", "name": name}, nil
}
func adaptRawAnthropicResponse(ctx context.Context, resp *http.Response) (*http.Response, error) {
	if resp == nil || resp.StatusCode >= http.StatusBadRequest || resp.Body == nil {
		return resp, nil
	}
	if isSSEResponse(resp) {
		if ctx == nil {
			ctx = context.Background()
		}
		resp.Body = newRawChatResponsesLazyBody(ctx, resp.Body, func(_ context.Context, source io.ReadCloser, writer *io.PipeWriter) error {
			return copyAnthropicStreamAsResponses(writer, source)
		})
		resp.Header = adaptedRawChatResponseHeaders(resp.Header, true)
	} else {
		if ctx == nil {
			ctx = context.Background()
		}
		resp.Body = newRawChatResponsesLazyBody(ctx, resp.Body, func(_ context.Context, source io.ReadCloser, writer *io.PipeWriter) error {
			body, err := convertAnthropicJSONResponse(source)
			if err != nil {
				return err
			}
			_, err = writer.Write(body)
			return err
		})
		resp.Header = adaptedRawChatResponseHeaders(resp.Header, false)
	}
	resp.ContentLength = -1
	resp.TransferEncoding = nil
	resp.Trailer = nil
	return resp, nil
}
func anthropicResponsesUsage(usage converter.AnthropicUsage, status string) map[string]interface{} {
	completed := status == "completed"
	if !completed && usage == (converter.AnthropicUsage{}) {
		return nil
	}
	read, write := anthropicUsageCount(usage.CacheRead), anthropicUsageCount(usage.CacheWrite)
	input := anthropicUsageCount(usage.InputTokens) + read + write
	output := anthropicUsageCount(usage.OutputTokens)
	result := make(map[string]interface{}, 5)
	inputKnown, outputKnown := completed || usage.InputTokens != nil, completed || usage.OutputTokens != nil
	if inputKnown {
		result["input_tokens"] = input
	}
	if outputKnown {
		result["output_tokens"] = output
	}
	if inputKnown && outputKnown {
		result["total_tokens"] = input + output
	}
	details := make(map[string]int, 2)
	if completed || usage.CacheRead != nil {
		details["cached_tokens"] = read
	}
	if completed || usage.CacheWrite != nil {
		details["cache_write_tokens"] = write
		result["cache_creation_input_tokens"] = write
	}
	if len(details) > 0 {
		result["input_tokens_details"] = details
	}
	return result
}

func anthropicStreamError(raw json.RawMessage) map[string]string {
	var detail struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &detail)
	message := strings.TrimSpace(detail.Message)
	if len(message) > 800 {
		message = message[:800]
	}
	if message == "" {
		message = "Anthropic upstream returned an error"
	}
	result := map[string]string{"message": message}
	if detail.Type != "" {
		result["type"] = detail.Type
	}
	if detail.Code != "" {
		result["code"] = detail.Code
	}
	return result
}

func writeAnthropicStreamFailure(write func(string, interface{}) error, responseID, model string, raw json.RawMessage, usage converter.AnthropicUsage) error {
	return write("response.failed", map[string]interface{}{
		"type": "response.failed",
		"response": map[string]interface{}{
			"id": responseID, "object": "response", "status": "failed", "model": model,
			"error": anthropicStreamError(raw), "usage": anthropicResponsesUsage(usage, "failed"),
		},
	})
}

func copyAnthropicStreamAsResponses(writer io.Writer, source io.Reader) error {
	scanner := bufio.NewScanner(source)
	scanner.Buffer(make([]byte, 64*1024), localCompatBodyLimit)
	scanner.Split(splitAnthropicSSELines())
	responseID, model := "resp_anthropic", ""
	created, terminal := false, false
	toolIDs := make(map[int]string)
	toolNames := make(map[int]string)
	toolArguments := make(map[int]*strings.Builder)
	closedTools := make(map[int]bool)
	var ignoredBlocks map[int]bool
	var reasoning anthropicStreamReasoning
	var usage converter.AnthropicUsage
	stopReason := "end_turn"
	write := func(event string, payload interface{}) error {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(writer, "event: %s\ndata: %s\n\n", event, encoded)
		return err
	}
	ensure := func() error {
		if created {
			return nil
		}
		created = true
		return write("response.created", map[string]interface{}{"type": "response.created", "response": map[string]interface{}{"id": responseID, "object": "response", "status": "in_progress", "model": model}})
	}
	fail := func(raw json.RawMessage, cause error) error {
		if err := ensure(); err != nil {
			return err
		}
		if err := writeAnthropicStreamFailure(write, responseID, model, raw, usage); err != nil {
			return err
		}
		return cause
	}
	for {
		data, err := readAnthropicSSEData(scanner)
		if err == io.EOF {
			break
		}
		if err != nil {
			if terminal {
				return err
			}
			return fail(nil, err)
		}
		if data == "" || data == "[DONE]" {
			continue
		}
		var event map[string]json.RawMessage
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return fail(nil, fmt.Errorf("parse Anthropic SSE event: %w", err))
		}
		var typ string
		if err := json.Unmarshal(event["type"], &typ); err != nil || typ == "" {
			return fail(nil, fmt.Errorf("Anthropic SSE event type is missing"))
		}
		if typ == "error" {
			usage.Merge(event["usage"], true)
			return fail(event["error"], fmt.Errorf("Anthropic upstream returned an error: %s", anthropicStreamError(event["error"])["message"]))
		}
		switch typ {
		case "message_start":
			var msg struct {
				ID    string          `json:"id"`
				Model string          `json:"model"`
				Usage json.RawMessage `json:"usage"`
			}
			if err := json.Unmarshal(event["message"], &msg); err != nil {
				return fail(nil, fmt.Errorf("parse Anthropic message_start: %w", err))
			}
			if msg.ID != "" {
				responseID = "resp_" + msg.ID
			}
			model = msg.Model
			usage.Merge(msg.Usage, false)
			if err := ensure(); err != nil {
				return err
			}
		case "ping":
			if err := ensure(); err != nil {
				return err
			}
		case "content_block_start":
			var block struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				Name      string `json:"name"`
				Thinking  string `json:"thinking"`
				Signature string `json:"signature"`
				Data      string `json:"data"`
			}
			if err := json.Unmarshal(event["content_block"], &block); err != nil || block.Type == "" {
				return fail(nil, fmt.Errorf("malformed Anthropic content_block_start"))
			}
			if err := ensure(); err != nil {
				return err
			}
			idx := rawIndex(event)
			switch block.Type {
			case "text":
			case anthropicThinkingBlock, anthropicRedactedThinkingBlock:
				if reasoning.has(idx) {
					return fail(nil, fmt.Errorf("Anthropic reasoning block index repeats"))
				}
				if err := reasoning.start(write, responseID, idx, anthropicReasoningBlock{Type: block.Type, Thinking: block.Thinking, Signature: block.Signature, Data: block.Data}); err != nil {
					return err
				}
			case "tool_use":
				if block.ID == "" || block.Name == "" {
					return fail(nil, fmt.Errorf("Anthropic tool_use is missing id or name"))
				}
				toolIDs[idx], toolNames[idx], toolArguments[idx] = block.ID, block.Name, &strings.Builder{}
				if err := write("response.output_item.added", map[string]interface{}{"type": "response.output_item.added", "item": map[string]interface{}{"type": "function_call", "id": block.ID, "call_id": block.ID, "name": block.Name, "arguments": "", "status": "in_progress"}}); err != nil {
					return err
				}
			default:
				if ignoredBlocks == nil {
					ignoredBlocks = make(map[int]bool)
				}
				ignoredBlocks[idx] = true
			}
		case "content_block_delta":
			var delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
			}
			if err := json.Unmarshal(event["delta"], &delta); err != nil || delta.Type == "" {
				return fail(nil, fmt.Errorf("malformed Anthropic content_block_delta"))
			}
			if err := ensure(); err != nil {
				return err
			}
			idx := rawIndex(event)
			if ignoredBlocks[idx] {
				continue
			}
			switch delta.Type {
			case "text_delta":
				if err := write("response.output_text.delta", map[string]interface{}{"type": "response.output_text.delta", "delta": delta.Text}); err != nil {
					return err
				}
			case "thinking_delta":
				if !reasoning.thinkingOpen(idx) {
					return fail(nil, fmt.Errorf("Anthropic thinking delta references an unknown block"))
				}
				if err := reasoning.appendThinking(write, idx, delta.Thinking); err != nil {
					return err
				}
			case "input_json_delta":
				if toolArguments[idx] == nil || toolIDs[idx] == "" {
					return fail(nil, fmt.Errorf("Anthropic tool arguments reference an unknown block"))
				}
				toolArguments[idx].WriteString(delta.PartialJSON)
				if err := write("response.function_call_arguments.delta", map[string]interface{}{"type": "response.function_call_arguments.delta", "item_id": toolIDs[idx], "call_id": toolIDs[idx], "delta": delta.PartialJSON}); err != nil {
					return err
				}
			case "signature_delta":
				if !reasoning.thinkingOpen(idx) {
					return fail(nil, fmt.Errorf("Anthropic signature delta references an unknown block"))
				}
				reasoning.appendSignature(idx, delta.Signature)
			}
		case "content_block_stop":
			if err := ensure(); err != nil {
				return err
			}
			idx := rawIndex(event)
			delete(ignoredBlocks, idx)
			if toolArguments[idx] != nil {
				closedTools[idx] = true
			}
			if err := reasoning.finish(write, idx); err != nil {
				return err
			}
		case "message_delta":
			usage.Merge(event["usage"], false)
			var delta struct {
				StopReason string `json:"stop_reason"`
			}
			if err := json.Unmarshal(event["delta"], &delta); err != nil {
				return fail(nil, fmt.Errorf("malformed Anthropic message_delta: %w", err))
			}
			if delta.StopReason != "" {
				stopReason = delta.StopReason
			}
			if err := ensure(); err != nil {
				return err
			}
		case "message_stop":
			if err := ensure(); err != nil {
				return err
			}
			if err := reasoning.finishAll(write); err != nil {
				return err
			}
			indices := make([]int, 0, len(toolIDs))
			for idx := range toolIDs {
				indices = append(indices, idx)
			}
			sort.Ints(indices)
			for _, idx := range indices {
				arguments := ""
				if builder := toolArguments[idx]; builder != nil {
					arguments = builder.String()
				}
				status := "completed"
				if stopReason == "max_tokens" && (!closedTools[idx] || (arguments != "" && !json.Valid([]byte(arguments)))) {
					status = "incomplete"
				}
				if err := write("response.output_item.done", map[string]interface{}{"type": "response.output_item.done", "item": map[string]interface{}{"type": "function_call", "id": toolIDs[idx], "call_id": toolIDs[idx], "name": toolNames[idx], "arguments": arguments, "status": status}}); err != nil {
					return err
				}
			}
			terminal = true
			eventType := "response.completed"
			status := "completed"
			response := map[string]interface{}{"id": responseID, "object": "response", "model": model}
			if stopReason == "max_tokens" {
				eventType = "response.incomplete"
				status = "incomplete"
				response["incomplete_details"] = map[string]string{"reason": "max_output_tokens"}
			}
			response["status"], response["usage"] = status, anthropicResponsesUsage(usage, status)
			if err := write(eventType, map[string]interface{}{"type": eventType, "response": response}); err != nil {
				return err
			}
		}
	}
	if !terminal {
		return fail(nil, fmt.Errorf("Anthropic stream ended without message_stop"))
	}
	return nil
}

func splitAnthropicSSELines() bufio.SplitFunc {
	afterCR := false
	return func(data []byte, atEOF bool) (int, []byte, error) {
		start := 0
		if afterCR && len(data) > 0 {
			afterCR = false
			if data[0] == '\n' {
				// At EOF the scanner stops on a nil token even if more data is buffered.
				start = 1
			}
		}
		if end := bytes.IndexAny(data[start:], "\r\n"); end >= 0 {
			end += start
			afterCR = data[end] == '\r'
			return end + 1, data[start:end], nil
		}
		if atEOF && len(data) > start {
			return len(data), data[start:], nil
		}
		return start, nil, nil
	}
}

func readAnthropicSSEData(scanner *bufio.Scanner) (string, error) {
	var payload strings.Builder
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			if data := strings.TrimSpace(payload.String()); data != "" {
				return data, nil
			}
			payload.Reset()
			continue
		}
		field, value, hasValue := strings.Cut(line, ":")
		switch field {
		case "", "event", "id", "retry":
			continue
		case "data":
			if hasValue {
				if payload.Len()+len(value)+1 > localCompatBodyLimit {
					return "", fmt.Errorf("Anthropic stream SSE event too large")
				}
				payload.WriteString(strings.TrimPrefix(value, " "))
				payload.WriteByte('\n')
				continue
			}
		default:
			if strings.IndexFunc(field, func(r rune) bool {
				return !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '-' || r == '_' || r == '.')
			}) < 0 {
				continue
			}
		}
		return "", fmt.Errorf("Anthropic stream contains unsupported SSE line")
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	if data := strings.TrimSpace(payload.String()); data != "" {
		return data, nil
	}
	return "", io.EOF
}

func rawIndex(event map[string]json.RawMessage) int {
	var index int
	_ = json.Unmarshal(event["index"], &index)
	return index
}

func anthropicUsageCount(count *int) int {
	if count == nil {
		return 0
	}
	return *count
}

func convertAnthropicJSONResponse(source io.Reader) ([]byte, error) {
	payload, err := io.ReadAll(io.LimitReader(source, localCompatBodyLimit+1))
	if err != nil {
		return nil, err
	}
	if len(payload) > localCompatBodyLimit {
		return nil, fmt.Errorf("Anthropic response body too large")
	}
	var message struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Content []struct {
			Type      string      `json:"type"`
			Text      string      `json:"text"`
			ID        string      `json:"id"`
			Name      string      `json:"name"`
			Input     interface{} `json:"input"`
			Thinking  string      `json:"thinking"`
			Signature string      `json:"signature"`
			Data      string      `json:"data"`
		} `json:"content"`
		StopReason string                   `json:"stop_reason"`
		Usage      converter.AnthropicUsage `json:"usage"`
	}
	if err := json.Unmarshal(payload, &message); err != nil {
		return nil, fmt.Errorf("parse Anthropic response: %w", err)
	}
	output := make([]interface{}, 0)
	var text strings.Builder
	for index, block := range message.Content {
		switch block.Type {
		case anthropicThinkingBlock, anthropicRedactedThinkingBlock:
			item, err := anthropicReasoningOutputItem(anthropicReasoningItemID(message.ID, index), anthropicReasoningBlock{Type: block.Type, Thinking: block.Thinking, Signature: block.Signature, Data: block.Data})
			if err != nil {
				return nil, err
			}
			output = append(output, item)
		case "text":
			text.WriteString(block.Text)
			output = append(output, map[string]interface{}{"type": "message", "id": message.ID + "_msg", "role": "assistant", "status": "completed", "content": []interface{}{map[string]interface{}{"type": "output_text", "text": block.Text, "annotations": []interface{}{}}}})
		case "tool_use":
			arguments, err := encodeRawArguments(block.Input)
			if err != nil {
				return nil, err
			}
			output = append(output, map[string]interface{}{"type": "function_call", "id": block.ID, "call_id": block.ID, "name": block.Name, "arguments": arguments, "status": "completed"})
		}
	}
	status := "completed"
	if message.StopReason == "max_tokens" {
		status = "incomplete"
	}
	result := map[string]interface{}{"id": "resp_" + message.ID, "object": "response", "status": status, "model": message.Model, "output": output, "output_text": text.String(), "usage": anthropicResponsesUsage(message.Usage, status)}
	return json.Marshal(result)
}
