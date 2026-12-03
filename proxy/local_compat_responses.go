package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"kiro-proxy/converter"
	"kiro-proxy/store"
	"net/http"
	"sort"
	"strings"
	"time"

	json "github.com/goccy/go-json"
)

// responsesNeedsChatFallback reports whether the configured OpenAI upstream
// only exposes Chat Completions. The local Responses endpoint still accepts
// the modern SDK shape, then adapts it at the boundary.
func responsesNeedsChatFallback(m *store.Model) bool {
	// OpenAI exposes both native endpoints. The configured endpoint is used as
	// the base route and localCompatUpstreamURL derives the sibling path, so
	// native OpenAI Responses requests should stay in the Responses protocol.
	return m != nil && m.Provider != "openai" && modelUpstreamProtocol(m) == contentMetricProtocolChat
}

type fallbackResponseState struct {
	Model         string
	Provider      string
	ModelConfigID string
	SessionIDHash string
	Messages      []map[string]interface{}
	ExpiresAt     time.Time
}

func (s *Server) fallbackMessages(previousID, sessionID, modelConfigID, provider string) ([]map[string]interface{}, error) {
	previousID = strings.TrimSpace(previousID)
	if previousID == "" {
		return nil, nil
	}
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("previous_response_id is unavailable without an explicit local session; resend the full input")
	}
	s.responsesFallbackMu.Lock()
	defer s.responsesFallbackMu.Unlock()
	state, ok := s.responsesFallback[previousID]
	if !ok || time.Now().After(state.ExpiresAt) {
		delete(s.responsesFallback, previousID)
		return nil, fmt.Errorf("previous_response_id %q is not available on the local chat fallback; resend the full input", opaqueIDForLog(previousID))
	}
	if state.SessionIDHash != sessionIDHash(sessionID) || state.ModelConfigID != strings.TrimSpace(modelConfigID) || state.Provider != strings.TrimSpace(provider) {
		return nil, fmt.Errorf("previous_response_id %q is not available for this local session; resend the full input", opaqueIDForLog(previousID))
	}
	return cloneFallbackMessages(state.Messages), nil
}

func (s *Server) saveFallbackResponse(responseID string, state *fallbackResponseState, assistant map[string]interface{}) {
	if state == nil || strings.TrimSpace(responseID) == "" {
		return
	}
	messages := cloneFallbackMessages(state.Messages)
	if assistant != nil {
		messages = append(messages, assistant)
	}
	s.responsesFallbackMu.Lock()
	defer s.responsesFallbackMu.Unlock()
	now := time.Now()
	for id, item := range s.responsesFallback {
		if now.After(item.ExpiresAt) {
			delete(s.responsesFallback, id)
		}
	}
	if len(s.responsesFallback) >= 256 {
		for id := range s.responsesFallback {
			delete(s.responsesFallback, id)
			break
		}
	}
	state.Messages = messages
	state.ExpiresAt = now.Add(24 * time.Hour)
	s.responsesFallback[responseID] = *state
}

func sessionIDHash(sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(sessionID))
	return hex.EncodeToString(sum[:16])
}
func cloneFallbackMessages(messages []map[string]interface{}) []map[string]interface{} {
	cloned := make([]map[string]interface{}, 0, len(messages))
	for _, message := range messages {
		copyMessage := make(map[string]interface{}, len(message))
		for key, value := range message {
			copyMessage[key] = value
		}
		cloned = append(cloned, copyMessage)
	}
	return cloned
}

func ensureResponsesPromptCacheKey(body []byte, model string) ([]byte, string, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, "", fmt.Errorf("invalid Responses request: %w", err)
	}
	key, changed, err := ensureResponsesPromptCacheKeyRoot(root, model)
	if err != nil {
		return nil, "", err
	}
	if !changed {
		return body, key, nil
	}
	result, err := json.Marshal(root)
	if err != nil {
		return nil, "", err
	}
	return result, key, nil
}

func ensureResponsesPromptCacheKeyRoot(root map[string]json.RawMessage, model string) (string, bool, error) {
	if raw := root["prompt_cache_key"]; len(raw) > 0 {
		var key string
		if json.Unmarshal(raw, &key) == nil && strings.TrimSpace(key) != "" {
			return key, false, nil
		}
	}
	cacheKey := promptCacheKeyCacheKeyFor(root, strings.ToLower(strings.TrimSpace(model)))
	if key, ok := promptCacheKeyCacheGet(cacheKey); ok {
		encoded, err := json.Marshal(key)
		if err != nil {
			return "", false, err
		}
		root["prompt_cache_key"] = encoded
		return key, true, nil
	}

	// Only stable request parts participate in the generated namespace. The
	// current user input must stay outside this key so later turns can reuse
	// the same cached prefix.
	stable := map[string]interface{}{"model": strings.ToLower(strings.TrimSpace(model))}
	for _, name := range []string{"instructions", "tools", "prompt_cache_options"} {
		if raw := root[name]; len(raw) > 0 {
			// UseNumber 保留大整数与小数的原始精度；对象排序不改变数组顺序。
			decoder := stdjson.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			var value interface{}
			if err := decoder.Decode(&value); err != nil {
				return "", false, fmt.Errorf("invalid Responses %s: %w", name, err)
			}
			stable[name] = value
		}
	}
	canonical, err := stdjson.Marshal(stable)
	if err != nil {
		return "", false, fmt.Errorf("encode Responses cache namespace: %w", err)
	}
	sum := sha256.Sum256(canonical)
	key := "kiro-local-v2-" + hex.EncodeToString(sum[:16])
	promptCacheKeyCachePut(cacheKey, key)
	encoded, err := json.Marshal(key)
	if err != nil {
		return "", false, err
	}
	root["prompt_cache_key"] = encoded
	return key, true, nil
}

func responsesToChatFallback(body []byte, model string) ([]byte, *fallbackResponseState, error) {
	return responsesToChatFallbackWithPrevious(body, model, nil, "")
}

func responsesToChatFallbackWithPrevious(body []byte, model string, previous []map[string]interface{}, upstreamHost string) ([]byte, *fallbackResponseState, error) {
	var cacheErr error
	body, _, cacheErr = ensureResponsesPromptCacheKey(body, model)
	if cacheErr != nil {
		return nil, nil, cacheErr
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, nil, fmt.Errorf("invalid Responses request: %w", err)
	}
	chat, state, err := responsesToChatFallbackRootWithPrevious(root, model, previous, upstreamHost)
	if err != nil {
		return nil, nil, err
	}
	result, err := json.Marshal(chat)
	if err != nil {
		return nil, nil, err
	}
	return result, state, nil
}

// upstreamHost 决定 max_output_tokens 映射到哪个 Chat 字段（见 converter.ChatTokenLimitField）。
func responsesToChatFallbackRootWithPrevious(root map[string]json.RawMessage, model string, previous []map[string]interface{}, upstreamHost string) (map[string]json.RawMessage, *fallbackResponseState, error) {
	chat := make(map[string]json.RawMessage, len(root)+2)
	for _, name := range []string{
		"model", "stream", "temperature", "top_p", "user", "frequency_penalty",
		"presence_penalty", "seed", "stop", "logprobs", "top_logprobs", "tool_choice",
		"parallel_tool_calls", "metadata", "service_tier", "response_format",
		"reasoning_effort", "prompt_cache_key",
	} {
		if raw := root[name]; len(raw) > 0 {
			chat[name] = raw
		}
	}
	if _, ok := chat["model"]; !ok {
		encoded, _ := json.Marshal(model)
		chat["model"] = encoded
	}

	messages := make([]map[string]interface{}, 0, 8)
	if raw := root["instructions"]; len(raw) > 0 {
		var instructions string
		if err := json.Unmarshal(raw, &instructions); err != nil {
			return nil, nil, fmt.Errorf("responses instructions must be a string: %w", err)
		}
		if instructions != "" {
			messages = append(messages, map[string]interface{}{"role": "system", "content": instructions})
		}
	}
	if raw := root["input"]; len(raw) > 0 {
		converted, err := responsesInputToChatMessages(raw)
		if err != nil {
			return nil, nil, err
		}
		messages = append(messages, converted...)
	}
	if len(messages) == 0 {
		return nil, nil, fmt.Errorf("Responses request requires input or instructions")
	}
	if len(previous) > 0 && !fallbackMessagesPrefix(messages, previous) {
		messages = append(cloneFallbackMessages(previous), messages...)
	}
	messageBytes, err := json.Marshal(messages)
	if err != nil {
		return nil, nil, err
	}
	chat["messages"] = messageBytes

	if raw := root["max_output_tokens"]; len(raw) > 0 {
		chat[converter.ChatTokenLimitField(upstreamHost)] = raw
	}
	if raw := root["text"]; len(raw) > 0 {
		if responseFormat := responsesTextToChatFormat(raw); len(responseFormat) > 0 {
			chat["response_format"] = responseFormat
		}
	}
	if raw := root["tools"]; len(raw) > 0 {
		convertedTools, err := responsesToolsToChat(raw)
		if err != nil {
			return nil, nil, err
		}
		chat["tools"] = convertedTools
	}
	if stream, ok := boolField(root, "stream"); ok && stream {
		if _, exists := chat["stream_options"]; !exists {
			chat["stream_options"], _ = json.Marshal(map[string]bool{"include_usage": true})
		}
	}

	return chat, &fallbackResponseState{Model: model, Messages: messages}, nil
}

func fallbackMessagesPrefix(messages, prefix []map[string]interface{}) bool {
	if len(messages) < len(prefix) {
		return false
	}
	for i, expected := range prefix {
		actualJSON, _ := json.Marshal(messages[i])
		expectedJSON, _ := json.Marshal(expected)
		if !bytes.Equal(actualJSON, expectedJSON) {
			return false
		}
	}
	return true
}

func responsesPreviousResponseID(body []byte) string {
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil {
		return ""
	}
	var id string
	_ = json.Unmarshal(root["previous_response_id"], &id)
	return strings.TrimSpace(id)
}

func responsesInputToChatMessages(raw json.RawMessage) ([]map[string]interface{}, error) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return []map[string]interface{}{{"role": "user", "content": text}}, nil
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("Responses input must be a string or array: %w", err)
	}
	messages := make([]map[string]interface{}, 0, len(items))
	// 本项目封装的 Chat 推理写回紧随其后的 assistant 消息原字段。
	var pendingReasoning []chatReasoningSealPayload
	var skipped reasoningSkipCounts
	dropPendingReasoning := func() {
		skipped.Orphaned += len(pendingReasoning)
		pendingReasoning = nil
	}
	takePendingReasoning := func(message map[string]interface{}) {
		attachChatReasoning(message, pendingReasoning)
		pendingReasoning = nil
	}
	for _, item := range items {
		var typ, role string
		_ = json.Unmarshal(item["type"], &typ)
		_ = json.Unmarshal(item["role"], &role)
		switch typ {
		case "", "message":
			if role == "" {
				role = "user"
			}
			content := interface{}(nil)
			if rawContent := item["content"]; len(rawContent) > 0 {
				content = decodeResponsesContent(rawContent)
			}
			message := map[string]interface{}{"role": role, "content": content}
			if role == "assistant" {
				takePendingReasoning(message)
			} else if role != "system" && role != "developer" {
				dropPendingReasoning()
			}
			messages = append(messages, message)
		case "function_call":
			var callID, name, arguments string
			_ = json.Unmarshal(item["call_id"], &callID)
			_ = json.Unmarshal(item["name"], &name)
			_ = json.Unmarshal(item["arguments"], &arguments)
			call := map[string]interface{}{
				"id": callID, "type": "function", "function": map[string]string{"name": name, "arguments": arguments},
			}
			if len(messages) > 0 {
				last := messages[len(messages)-1]
				if last["role"] == "assistant" {
					calls, _ := last["tool_calls"].([]interface{})
					last["tool_calls"] = append(calls, call)
					takePendingReasoning(last)
					continue
				}
			}
			message := map[string]interface{}{"role": "assistant", "tool_calls": []interface{}{call}}
			takePendingReasoning(message)
			messages = append(messages, message)
		case "function_call_output":
			dropPendingReasoning()
			var callID string
			_ = json.Unmarshal(item["call_id"], &callID)
			content := decodeRawValue(item["output"])
			messages = append(messages, map[string]interface{}{"role": "tool", "tool_call_id": callID, "content": content})
		case "reasoning":
			// Chat Completions 没有 reasoning item；只有本项目封装的 Chat 推理能还原，
			// 其他上游的推理无法交给 Chat 上游。
			var encrypted string
			_ = json.Unmarshal(item["encrypted_content"], &encrypted)
			restored, skip := chatReasoningFromInput(encrypted)
			if skip != reasoningKept {
				skipped.add(skip)
				continue
			}
			pendingReasoning = append(pendingReasoning, restored)
		default:
			return nil, fmt.Errorf("Responses input item type %q is not supported by Chat Completions fallback", typ)
		}
	}
	dropPendingReasoning()
	skipped.log("Chat Completions", "")
	return messages, nil
}

func decodeResponsesContent(raw json.RawMessage) interface{} {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return decodeRawValue(raw)
	}
	converted := make([]map[string]interface{}, 0, len(parts))
	for _, part := range parts {
		var typ string
		_ = json.Unmarshal(part["type"], &typ)
		switch typ {
		case "input_text", "output_text", "text":
			var value string
			_ = json.Unmarshal(part["text"], &value)
			converted = append(converted, map[string]interface{}{"type": "text", "text": value})
		case "input_image":
			var url string
			_ = json.Unmarshal(part["image_url"], &url)
			converted = append(converted, map[string]interface{}{"type": "image_url", "image_url": map[string]string{"url": url}})
		default:
			converted = append(converted, map[string]interface{}{"type": typ, "text": decodeRawValue(part["text"])})
		}
	}
	return converted
}

func responsesToolsToChat(raw json.RawMessage) (json.RawMessage, error) {
	var tools []json.RawMessage
	if err := json.Unmarshal(raw, &tools); err != nil {
		return nil, fmt.Errorf("invalid Responses tools: %w", err)
	}
	converted := make([]json.RawMessage, 0, len(tools))
	for _, rawTool := range tools {
		var tool map[string]json.RawMessage
		if err := json.Unmarshal(rawTool, &tool); err != nil {
			return nil, err
		}
		var typ string
		_ = json.Unmarshal(tool["type"], &typ)
		if typ != "function" {
			return nil, fmt.Errorf("Responses tool type %q requires a native Responses upstream", typ)
		}
		var fn map[string]json.RawMessage
		functionRaw, nested := tool["function"]
		if nested && len(functionRaw) > 0 {
			if err := json.Unmarshal(functionRaw, &fn); err != nil {
				return nil, err
			}
			converted = append(converted, rawTool)
			continue
		}
		fn = make(map[string]json.RawMessage, len(tool)-1)
		for key, value := range tool {
			if key != "type" {
				fn[key] = value
			}
		}
		functionRaw, err := json.Marshal(fn)
		if err != nil {
			return nil, err
		}
		encodedTool, err := json.Marshal(map[string]json.RawMessage{
			"type":     tool["type"],
			"function": functionRaw,
		})
		if err != nil {
			return nil, err
		}
		converted = append(converted, encodedTool)
	}
	return json.Marshal(converted)
}

func responsesTextToChatFormat(raw json.RawMessage) json.RawMessage {
	var text map[string]json.RawMessage
	if json.Unmarshal(raw, &text) != nil {
		return nil
	}
	format := text["format"]
	if len(format) == 0 {
		return nil
	}
	var parsed map[string]interface{}
	if json.Unmarshal(format, &parsed) != nil {
		return nil
	}
	if typ, ok := parsed["type"].(string); ok && typ == "json_schema" {
		if name, ok := parsed["name"]; ok {
			parsed["json_schema"] = map[string]interface{}{"name": name, "strict": parsed["strict"], "schema": parsed["schema"]}
			delete(parsed, "name")
			delete(parsed, "strict")
			delete(parsed, "schema")
		}
	}
	result, _ := json.Marshal(parsed)
	return result
}

func decodeRawValue(raw json.RawMessage) interface{} {
	if len(raw) == 0 {
		return ""
	}
	var value interface{}
	if json.Unmarshal(raw, &value) != nil {
		return string(raw)
	}
	return value
}

func boolField(root map[string]json.RawMessage, name string) (bool, bool) {
	raw := root[name]
	if len(raw) == 0 {
		return false, false
	}
	var value bool
	if json.Unmarshal(raw, &value) != nil {
		return false, false
	}
	return value, true
}

func convertChatCompletionToResponses(body []byte) ([]byte, localCompatUsage, error) {
	var chat struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Created int64  `json:"created"`
		Choices []struct {
			Message struct {
				Role      string      `json:"role"`
				Content   interface{} `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal(body, &chat); err != nil {
		return nil, localCompatUsage{}, fmt.Errorf("invalid Chat Completions response: %w", err)
	}
	usage := localCompatUsage{}
	usage.MergeJSON(chat.Usage)
	responseID := chat.ID
	if responseID == "" {
		responseID = "chat-fallback"
	}
	if !strings.HasPrefix(responseID, "resp_") {
		responseID = "resp_" + responseID
	}
	output := make([]interface{}, 0, 1)
	status, incompleteReason := "completed", ""
	if len(chat.Choices) > 0 {
		status, incompleteReason = chatResponsesCompletionStatus(chat.Choices[0].FinishReason)
		message := chat.Choices[0].Message
		if message.Content != nil && message.Content != "" {
			output = append(output, map[string]interface{}{
				"type": "message", "id": responseID + "_msg", "role": "assistant",
				"status": status, "content": []interface{}{map[string]interface{}{
					"type": "output_text", "text": message.Content, "annotations": []interface{}{},
				}},
			})
		}
		for _, call := range message.ToolCalls {
			output = append(output, map[string]interface{}{
				"type": "function_call", "id": call.ID, "call_id": call.ID,
				"name": call.Function.Name, "arguments": call.Function.Arguments,
				"status": status,
			})
		}
	}
	response := map[string]interface{}{
		"id": responseID, "object": "response", "created_at": chat.Created,
		"status": status, "model": chat.Model, "output": output,
		"output_text": responseOutputText(output), "usage": responsesUsage(usage, status),
	}
	if incompleteReason != "" {
		response["incomplete_details"] = map[string]string{"reason": incompleteReason}
	}
	result, err := json.Marshal(response)
	if err == nil && incompleteReason != "" {
		err = chatResponsesIncompleteError(incompleteReason)
	}
	return result, usage, err
}

var errChatResponsesIncomplete = errors.New("Chat fallback response incomplete")

func chatResponsesIncompleteError(reason string) error {
	return fmt.Errorf("%w: %w (%s)", errLocalCompatStreamProtocol, errChatResponsesIncomplete, reason)
}

func chatResponsesCompletionStatus(finishReason string) (status, incompleteReason string) {
	switch finishReason {
	case "length":
		return "incomplete", "max_output_tokens"
	case "content_filter":
		return "incomplete", "content_filter"
	default:
		return "completed", ""
	}
}

func readAndConvertChatResponse(body io.Reader) ([]byte, localCompatUsage, error) {
	payload, err := io.ReadAll(io.LimitReader(body, localCompatBodyLimit+1))
	if err != nil {
		return nil, localCompatUsage{}, err
	}
	if len(payload) > localCompatBodyLimit {
		return nil, localCompatUsage{}, fmt.Errorf("upstream response body too large")
	}
	return convertChatCompletionToResponses(payload)
}

func responseOutputText(output []interface{}) string {
	for _, item := range output {
		obj, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		content, ok := obj["content"].([]interface{})
		if !ok {
			continue
		}
		for _, part := range content {
			p, ok := part.(map[string]interface{})
			if ok {
				if text, ok := p["text"].(string); ok {
					return text
				}
			}
		}
	}
	return ""
}

func responsesUsage(usage localCompatUsage, status string) map[string]interface{} {
	if status != "completed" && usage == (localCompatUsage{}) {
		return nil
	}
	details := map[string]int{"cached_tokens": usage.CacheReadTokens}
	if usage.CacheWriteTokens > 0 {
		details["cache_write_tokens"] = usage.CacheWriteTokens
	}
	return map[string]interface{}{
		"input_tokens": usage.InputTokens, "output_tokens": usage.OutputTokens,
		"total_tokens":         usage.InputTokens + usage.OutputTokens,
		"input_tokens_details": details,
	}
}

type chatUsageKeyKind uint8

const (
	chatUsageKeyMissing chatUsageKeyKind = iota
	chatUsageKeyExact
	chatUsageKeyUnsafe
)

// The chunk has already been decoded. Ambiguous keys must retain the map
// decoder's exact-key semantics, which differ from struct field matching.
func scanChatUsageKey(data []byte) chatUsageKeyKind {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return chatUsageKeyUnsafe
	}
	kind := chatUsageKeyMissing
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != '"' {
			continue
		}
		start := i + 1
		escaped := false
		for i++; i < len(trimmed) && trimmed[i] != '"'; i++ {
			if trimmed[i] == '\\' {
				escaped = true
				i++
			}
		}
		if i >= len(trimmed) {
			return chatUsageKeyUnsafe
		}
		end := i
		j := i + 1
		for j < len(trimmed) && (trimmed[j] == ' ' || trimmed[j] == '\n' || trimmed[j] == '\r' || trimmed[j] == '\t') {
			j++
		}
		if j >= len(trimmed) || trimmed[j] != ':' {
			continue
		}
		if escaped {
			return chatUsageKeyUnsafe
		}
		key := trimmed[start:end]
		if bytes.EqualFold(key, []byte("usage")) {
			if !bytes.Equal(key, []byte("usage")) || kind != chatUsageKeyMissing {
				return chatUsageKeyUnsafe
			}
			kind = chatUsageKeyExact
		}
	}
	return kind
}

func copyChatStreamAsResponses(w http.ResponseWriter, body io.Reader) (localCompatUsage, error) {
	usage, _, _, err := copyChatStreamAsResponsesWithState(context.Background(), w, body)
	return usage, err
}

func copyChatStreamAsResponsesWithState(ctx context.Context, w http.ResponseWriter, body io.Reader) (usage localCompatUsage, responseID string, assistant map[string]interface{}, resultErr error) {
	flusher, _ := w.(http.Flusher)
	writer := bufio.NewWriter(w)
	responseID = "resp_chat_fallback"
	model := ""
	var text strings.Builder
	createdSent := false
	terminalSeen := false
	choiceSeen := false
	finishReason := ""
	var incompleteErr error
	defer func() {
		if incompleteErr != nil {
			resultErr = incompleteErr
		}
	}()
	type streamTool struct {
		Index     int
		IndexSeen bool
		ID        string
		Name      string
		Arguments strings.Builder
		Started   bool
	}
	var tools []*streamTool
	toolsByIndex := make(map[int]*streamTool)
	toolsByID := make(map[string]*streamTool)
	reasoning := chatStreamReasoning{responseID: func() string { return responseID }}
	writeEvent := func(event string, value interface{}) error {
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(writer, "event: %s\ndata: %s\n\n", event, payload); err != nil {
			return wrapLocalCompatDownstreamWriteError(err)
		}
		if err := writer.Flush(); err != nil {
			return wrapLocalCompatDownstreamWriteError(err)
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	writeToolStart := func(tool *streamTool) error {
		tool.Started = true
		return writeEvent("response.output_item.added", map[string]interface{}{
			"type": "response.output_item.added", "item": map[string]interface{}{
				"type": "function_call", "id": tool.ID, "call_id": tool.ID,
				"name": tool.Name, "arguments": "", "status": "in_progress",
			},
		})
	}
	writeToolDelta := func(tool *streamTool, delta string) error {
		if delta == "" {
			return nil
		}
		return writeEvent("response.function_call_arguments.delta", map[string]interface{}{
			"type": "response.function_call_arguments.delta", "item_id": tool.ID,
			"call_id": tool.ID, "delta": delta,
		})
	}
	ensureCreated := func() error {
		if createdSent {
			return nil
		}
		createdSent = true
		return writeEvent("response.created", map[string]interface{}{"type": "response.created", "response": map[string]interface{}{"id": responseID, "object": "response", "status": "in_progress", "model": model}})
	}
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), localCompatBodyLimit)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			terminalSeen = terminalSeen || choiceSeen
			continue
		}
		var chunk struct {
			ID      string `json:"id"`
			Model   string `json:"model"`
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					chatReasoningDelta
					Content   json.RawMessage `json:"content"`
					ToolCalls []struct {
						Index    *int   `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Error json.RawMessage `json:"error"`
			Usage json.RawMessage `json:"usage"`
		}
		// 无法解析的 chunk 会连同其中的工具调用与 finish_reason 一起丢失，按协议错误终止
		decodeErr := json.Unmarshal([]byte(data), &chunk)
		content := ""
		if decodeErr == nil && len(chunk.Choices) > 0 {
			content, decodeErr = converter.DecodeOpenAIDeltaContent(chunk.Choices[0].Delta.Content)
		}
		if decodeErr != nil {
			if err := ensureCreated(); err != nil {
				return usage, responseID, nil, err
			}
			err := fmt.Errorf("%w: 无法解析上游 Chat 流事件: %v", errLocalCompatStreamProtocol, decodeErr)
			if writeErr := writeEvent("response.failed", responsesStreamFailure(responseID, model, err, usage)); writeErr != nil {
				return usage, responseID, nil, writeErr
			}
			return usage, responseID, nil, err
		}
		switch scanChatUsageKey([]byte(data)) {
		case chatUsageKeyExact:
			usage.MergeJSON(chunk.Usage)
		case chatUsageKeyUnsafe:
			mergeLocalCompatUsage(&usage, localCompatChat, []byte(data))
		}
		if len(chunk.Choices) > 0 && chunk.Choices[0].FinishReason != "" && incompleteErr == nil {
			terminalSeen = true
			finishReason = chunk.Choices[0].FinishReason
			if _, reason := chatResponsesCompletionStatus(finishReason); reason != "" {
				incompleteErr = chatResponsesIncompleteError(reason)
			}
		}
		if chunk.ID != "" {
			responseID = "resp_" + strings.TrimPrefix(chunk.ID, "resp_")
		}
		if chunk.Model != "" {
			model = chunk.Model
		}
		if err := ensureCreated(); err != nil {
			return usage, responseID, nil, err
		}
		if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			err := fmt.Errorf("%w: chat stream reported failure", errLocalCompatStreamProtocol)
			if writeErr := writeEvent("response.failed", responsesStreamFailure(responseID, model, err, usage)); writeErr != nil {
				return usage, responseID, nil, writeErr
			}
			return usage, responseID, nil, err
		}
		if len(chunk.Choices) > 0 {
			if field, delta := chunk.Choices[0].Delta.reasoning(); delta != "" {
				choiceSeen = true
				if err := reasoning.append(writeEvent, field, delta); err != nil {
					return usage, responseID, nil, err
				}
			}
		}
		if content != "" {
			if err := reasoning.close(writeEvent); err != nil {
				return usage, responseID, nil, err
			}
			delta := content
			text.WriteString(delta)
			if err := writeEvent("response.output_text.delta", map[string]interface{}{"type": "response.output_text.delta", "delta": delta}); err != nil {
				return usage, responseID, nil, err
			}
		}
		if len(chunk.Choices) > 0 {
			choiceSeen = choiceSeen || chunk.Choices[0].FinishReason != "" || content != "" || len(chunk.Choices[0].Delta.ToolCalls) > 0
			if len(chunk.Choices[0].Delta.ToolCalls) > 0 {
				if err := reasoning.close(writeEvent); err != nil {
					return usage, responseID, nil, err
				}
			}
			for _, call := range chunk.Choices[0].Delta.ToolCalls {
				index := 0
				if call.Index != nil {
					index = *call.Index
				}
				indexed, indexKnown := toolsByIndex[index]
				if call.Index == nil {
					indexed, indexKnown = nil, false
				}
				tool := indexed
				ambiguous := false
				if call.ID != "" {
					tool = toolsByID[call.ID]
					if tool == nil && indexed != nil && indexed.ID == "" &&
						(call.Function.Name == "" || indexed.Name == "" || call.Function.Name == indexed.Name) {
						tool = indexed
					}
				} else if call.Function.Name == "" && call.Index == nil && len(tools) == 1 {
					tool = tools[0]
				} else if (indexKnown && indexed == nil) || (call.Function.Name == "" && call.Index == nil && len(tools) > 1) {
					ambiguous = true
				} else if indexed != nil && call.Function.Name != "" && indexed.Name != "" && call.Function.Name != indexed.Name {
					ambiguous = true
				}
				if tool == nil && !indexKnown && !ambiguous && call.ID == "" && call.Function.Name == "" {
					// An index-only continuation can fill a unique slot that has no index yet.
					for _, existing := range tools {
						if existing.IndexSeen {
							continue
						}
						if tool != nil {
							ambiguous = true
							break
						}
						tool = existing
					}
				}
				if ambiguous {
					err := fmt.Errorf("%w: ambiguous Chat tool identity at index %d", errLocalCompatStreamProtocol, index)
					if writeErr := writeEvent("response.failed", responsesStreamFailure(responseID, model, err, usage)); writeErr != nil {
						return usage, responseID, nil, writeErr
					}
					return usage, responseID, nil, err
				}
				if tool == nil {
					tool = &streamTool{Index: index, Name: call.Function.Name}
					tools = append(tools, tool)
				}
				if call.Index != nil {
					if indexKnown && indexed != tool {
						toolsByIndex[index] = nil
					} else {
						toolsByIndex[index] = tool
					}
				}
				if call.Index != nil && !tool.IndexSeen {
					tool.Index = index
					tool.IndexSeen = true
				}
				if call.ID != "" && tool.ID == "" {
					tool.ID = call.ID
					toolsByID[call.ID] = tool
				}
				if tool.Name == "" && call.Function.Name != "" {
					tool.Name = call.Function.Name
				}
				// Kiro 只将增量关联到最近的 added。首个调用待 ID 确定后实时输出。
				if tool == tools[0] && tool.ID != "" && tool.Name != "" && !tool.Started {
					if err := writeToolStart(tool); err != nil {
						return usage, responseID, nil, err
					}
					if err := writeToolDelta(tool, tool.Arguments.String()); err != nil {
						return usage, responseID, nil, err
					}
				}
				if call.Function.Arguments != "" {
					tool.Arguments.WriteString(call.Function.Arguments)
					if tool.Started {
						if err := writeToolDelta(tool, call.Function.Arguments); err != nil {
							return usage, responseID, nil, err
						}
					}
				}
			}
		}
	}
	if err := scanner.Err(); err != nil && incompleteErr == nil {
		if ctx == nil || ctx.Err() == nil {
			_ = ensureCreated()
			_ = writeEvent("response.failed", responsesStreamFailure(responseID, model, err, usage))
		}
		return usage, responseID, nil, err
	}
	if err := ensureCreated(); err != nil {
		return usage, responseID, nil, err
	}
	if !terminalSeen {
		err := errLocalCompatStreamMissingTerminal
		if ctx == nil || ctx.Err() == nil {
			if writeErr := writeEvent("response.failed", responsesStreamFailure(responseID, model, err, usage)); writeErr != nil {
				return usage, responseID, nil, writeErr
			}
		}
		return usage, responseID, nil, err
	}
	if err := reasoning.close(writeEvent); err != nil {
		return usage, responseID, nil, err
	}
	status, incompleteReason := chatResponsesCompletionStatus(finishReason)
	if incompleteReason == "" {
		for _, tool := range tools {
			if tool.ID == "" {
				err := fmt.Errorf("%w: Chat tool call at index %d ended before its call ID was known", errLocalCompatStreamProtocol, tool.Index)
				if writeErr := writeEvent("response.failed", responsesStreamFailure(responseID, model, err, usage)); writeErr != nil {
					return usage, responseID, nil, writeErr
				}
				return usage, responseID, nil, err
			}
		}
	}
	if len(tools) > 1 {
		rest := tools[1:]
		sort.SliceStable(rest, func(i, j int) bool { return rest[i].Index < rest[j].Index })
	}
	for _, tool := range tools {
		if tool.ID == "" {
			continue
		}
		if !tool.Started {
			if err := writeToolStart(tool); err != nil {
				return usage, responseID, nil, err
			}
			if err := writeToolDelta(tool, tool.Arguments.String()); err != nil {
				return usage, responseID, nil, err
			}
		}
		if err := writeEvent("response.output_item.done", map[string]interface{}{
			"type": "response.output_item.done", "item": map[string]interface{}{
				"type": "function_call", "id": tool.ID, "call_id": tool.ID,
				"name": tool.Name, "arguments": tool.Arguments.String(), "status": status,
			},
		}); err != nil {
			return usage, responseID, nil, err
		}
	}
	assistant = map[string]interface{}{"role": "assistant", "content": text.String()}
	toolCalls := make([]interface{}, 0, len(tools))
	for _, tool := range tools {
		if tool.ID == "" {
			continue
		}
		toolCalls = append(toolCalls, map[string]interface{}{
			"id": tool.ID, "type": "function", "function": map[string]string{
				"name": tool.Name, "arguments": tool.Arguments.String(),
			},
		})
	}
	if len(toolCalls) > 0 {
		assistant["tool_calls"] = toolCalls
	}
	response := map[string]interface{}{
		"id": responseID, "object": "response", "status": status, "model": model,
		"output_text": text.String(), "usage": responsesUsage(usage, status),
	}
	if incompleteReason != "" {
		response["incomplete_details"] = map[string]string{"reason": incompleteReason}
	}
	eventType := "response." + status
	if err := writeEvent(eventType, map[string]interface{}{
		"type": eventType, "response": response,
	}); err != nil {
		return usage, responseID, nil, err
	}
	if incompleteErr != nil {
		return usage, responseID, nil, incompleteErr
	}
	return usage, responseID, assistant, nil
}

func responsesStreamFailure(responseID, model string, cause error, usage localCompatUsage) map[string]interface{} {
	return map[string]interface{}{
		"type": "response.failed",
		"response": map[string]interface{}{
			"id": responseID, "object": "response", "status": "failed", "model": model,
			"error": map[string]string{"code": "upstream_stream_interrupted", "message": cause.Error()},
			"usage": responsesUsage(usage, "failed"),
		},
	}
}

func fallbackAssistantFromResponses(body []byte) (string, map[string]interface{}) {
	var response struct {
		ID         string `json:"id"`
		OutputText string `json:"output_text"`
		Output     []struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"output"`
	}
	if json.Unmarshal(body, &response) != nil {
		return "", nil
	}
	if response.ID == "" {
		return "", nil
	}
	assistant := map[string]interface{}{"role": "assistant", "content": response.OutputText}
	toolCalls := make([]interface{}, 0)
	for _, item := range response.Output {
		if item.Type != "function_call" {
			continue
		}
		toolCalls = append(toolCalls, map[string]interface{}{
			"id": item.CallID, "type": "function", "function": map[string]string{
				"name": item.Name, "arguments": item.Arguments,
			},
		})
	}
	if len(toolCalls) > 0 {
		assistant["tool_calls"] = toolCalls
	}
	return response.ID, assistant
}
