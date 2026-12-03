// stream_responses.go
// OpenAI Responses API SSE 流 → Kiro AWS Event Stream 二进制帧（一段式直转）
//
// Responses API SSE 事件类型（与 Chat Completions 完全不同）：
//   - response.output_text.delta              → assistantResponseEvent（文本增量）
//   - response.output_item.added(function_call) → toolUseEvent（工具调用开始）
//   - response.function_call_arguments.delta  → toolUseEvent（工具参数增量）
//   - response.output_item.done(function_call)  → toolUseEvent（工具调用结束）
//   - response.completed                       → usage 提取，流结束
//
// 设计要点：
//   - 直接复用 event_frame.go 的高性能帧构建器，避免中间 chat SSE 的解析/再序列化
//   - 单 goroutine 按完整 SSE 事件读取并写 pipe
//   - 工具调用同时按 item_id / call_id 建立索引，兼容不同上游的事件字段差异
//   - 结尾补 metadata + contextUsage + metering 三帧（Kiro IDE 判定响应完成所需）

package converter

import (
	"bufio"
	"cmp"
	"io"
	"log"
	"strconv"
	"strings"
	"sync"

	json "github.com/goccy/go-json"
)

// ResponsesStreamConverter 将 Responses API SSE 流转换为 Kiro AWS Event Stream
type ResponsesStreamConverter struct {
	pr        *io.PipeReader
	pw        *io.PipeWriter
	source    io.ReadCloser
	closeOnce sync.Once

	mu             sync.Mutex
	usage          ResponsesTokenUsage
	outputReported bool
	outputChars    int
	toolUsed       bool
	responseID     string // 上游返回的 response ID（用于续传）
	outcome        StreamOutcome
	writeFailed    bool
	done           chan struct{}

	// 活跃工具调用：按 item_id 与 call_id 双索引，保证不同上游事件都能回填
	toolsByItem            map[string]*respToolState
	toolsByCall            map[string]*respToolState
	toolOrder              []*respToolState
	toolCallIDs            []string
	pendingToolDeltas      []responsesToolDelta
	outputTextSeen         map[responsesTextPart]bool
	outputTextByIndex      map[responsesTextPart]string
	reasoningText          strings.Builder
	reasoningSummary       strings.Builder
	reasoningTextDeltas    map[string]bool
	reasoningSummaryDeltas map[string]bool
	reasoningID            string
	reasoningStatus        string
	reasoningEncrypted     string
	thinkReasoning         strings.Builder  // 正文开头 <think> 块拆出的思考
	thinkSplit             thinkTagSplitter // 只在 process goroutine 内访问
	reasoningShownKind     string           // 展示给 Kiro 的推理来源（text / summary），只在 process goroutine 内访问
	// failureDetail 是具体失败原因（受 mu 保护）；空时使用终态的通用说明
	failureDetail string

	modelID                                                    string
	maxTokens                                                  int
	inputPrice, outputPrice, cacheInputPrice, cacheOutputPrice float64
	rateMultiplier                                             float64
}

type respToolState struct {
	itemID      string
	callID      string
	name        string
	gotArgs     bool
	placeholder string
}

type responsesTextPart struct {
	itemID       string
	outputIndex  int
	contentIndex int
}

type responsesToolDelta struct {
	ItemID    string `json:"item_id"`
	CallID    string `json:"call_id"`
	Delta     string `json:"delta"`
	Arguments string `json:"arguments"`
}

var responsesStreamReaderPool = sync.Pool{New: func() any {
	return bufio.NewReaderSize(nil, 64*1024)
}}

func NewResponsesStreamConverter(source io.ReadCloser, modelID string, maxTokens int, inputPrice, outputPrice, cacheInputPrice, cacheOutputPrice, rateMultiplier float64) *ResponsesStreamConverter {
	pr, pw := io.Pipe()
	c := &ResponsesStreamConverter{
		pr:                     pr,
		pw:                     pw,
		source:                 source,
		outcome:                StreamOutcomePending,
		done:                   make(chan struct{}),
		toolsByItem:            make(map[string]*respToolState, 4),
		toolsByCall:            make(map[string]*respToolState, 4),
		reasoningTextDeltas:    make(map[string]bool),
		reasoningSummaryDeltas: make(map[string]bool),
		modelID:                modelID,
		maxTokens:              maxTokens,
		inputPrice:             inputPrice,
		outputPrice:            outputPrice,
		cacheInputPrice:        cacheInputPrice,
		cacheOutputPrice:       cacheOutputPrice,
		rateMultiplier:         normalizeRateMultiplier(rateMultiplier),
	}
	go c.process(source)
	return c
}

func (c *ResponsesStreamConverter) Read(p []byte) (int, error) {
	return c.pr.Read(p)
}

func (c *ResponsesStreamConverter) Close() error {
	c.closeOnce.Do(func() {
		select {
		case <-c.done:
		default:
			c.mu.Lock()
			if c.outcome == StreamOutcomePending {
				c.outcome = StreamOutcomeClientCanceled
			}
			c.mu.Unlock()
		}
		_ = c.pr.Close()
		_ = c.source.Close()
	})
	return nil
}

// Usage 等待流结束后返回 token 用量（阻塞直到 done）
func (c *ResponsesStreamConverter) Usage() (inputTokens, outputTokens int) {
	usage := c.TokenUsage()
	return usage.InputTokens, usage.OutputTokens
}

// CacheTokens 返回缓存命中/写入 token 数
func (c *ResponsesStreamConverter) CacheTokens() (cacheRead, cacheWrite int) {
	usage := c.TokenUsage()
	return usage.CacheReadTokens, usage.CacheWriteTokens
}

// TokenUsage returns the final counters, including whether zero usage was reported.
func (c *ResponsesStreamConverter) TokenUsage() ResponsesTokenUsage {
	<-c.done
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.usage
}

// ResponseID 返回上游的 response ID（用于 previous_response_id 续传）
func (c *ResponsesStreamConverter) ResponseID() string {
	<-c.done
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.responseID
}

func (c *ResponsesStreamConverter) ReasoningTrace() ReasoningTrace {
	<-c.done
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.outcome != StreamOutcomeCompleted || len(c.toolCallIDs) == 0 {
		return ReasoningTrace{}
	}
	text := c.reasoningText.String()
	wireField := "reasoning_text"
	if text == "" {
		text = c.reasoningSummary.String()
		wireField = "reasoning_summary_text"
	}
	if text == "" {
		text = c.thinkReasoning.String()
		wireField = ThinkTagWireField
	}
	if strings.TrimSpace(text) == "" {
		return ReasoningTrace{}
	}
	return ReasoningTrace{
		Present: true,
		Text:    text, ItemID: c.reasoningID, Status: c.reasoningStatus,
		// Responses 协议的 Signature 保存上游签发的 encrypted_content，供无状态回放。
		Signature: c.reasoningEncrypted,
		WireField: wireField, Protocol: "responses",
		ToolCallIDs: append([]string(nil), c.toolCallIDs...),
	}
}

// Succeeded 表示 Responses 流明确完成且未收到错误/失败事件。
func (c *ResponsesStreamConverter) Succeeded() bool {
	return c.Outcome() == StreamOutcomeCompleted
}

func (c *ResponsesStreamConverter) Outcome() StreamOutcome {
	<-c.done
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.outcome
}

func (c *ResponsesStreamConverter) Error() error {
	outcome := c.Outcome()
	c.mu.Lock()
	defer c.mu.Unlock()
	return streamOutcomeErrorWithDetail(outcome, c.failureDetail)
}

func (c *ResponsesStreamConverter) process(source io.ReadCloser) {
	defer close(c.done)
	defer source.Close()
	defer c.pw.Close()
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[stream_responses] panic recovered: %v", r)
			c.mu.Lock()
			if c.outcome == StreamOutcomePending || c.outcome == StreamOutcomeCompleted {
				c.outcome = StreamOutcomeReadFailure
			}
			outcome := c.outcome
			c.mu.Unlock()
			if outcome != StreamOutcomeClientCanceled {
				c.write(ExceptionFrame("upstream_stream_interrupted", streamFailureMessage(outcome)))
			}
		}
	}()

	reader := responsesStreamReaderPool.Get().(*bufio.Reader)
	reader.Reset(source)
	defer func() {
		reader.Reset(nil)
		responsesStreamReaderPool.Put(reader)
	}()
	if !c.write(InitialResponseFrame("")) {
		return
	}
	var readErr error
	observedUsage := decodeResponsesTokenUsage(nil)

	for {
		eventType, data, err := readSSEEvent(reader)
		if err != nil {
			readErr = err
			if err != io.EOF {
				log.Printf("[stream_responses] 读取错误: %v", err)
			}
			break
		}
		data = strings.TrimSpace(data)
		if data != "" && data != "[DONE]" {
			c.handleEvent(eventType, data, &observedUsage)
		}
		c.mu.Lock()
		writeFailed := c.writeFailed
		terminal := c.outcome != StreamOutcomePending
		c.mu.Unlock()
		if writeFailed || terminal {
			break
		}
	}

	c.mu.Lock()
	if c.outcome == StreamOutcomePending {
		c.outcome = streamOutcomeFromReadError(readErr)
	}
	outcome := c.outcome
	if outcome != StreamOutcomeCompleted {
		c.usage = observedUsage.totals()
	}
	failureDetail := c.failureDetail
	c.mu.Unlock()
	if outcome != StreamOutcomeCompleted {
		if outcome != StreamOutcomeClientCanceled {
			c.write(ExceptionFrame("upstream_stream_interrupted", streamFailureText(outcome, failureDetail)))
		}
		return
	}
	// 消息项没有 done 事件就完成的流在这里交还 <think> 拆分的缓冲
	c.flushThinkSplit()
	for _, tool := range c.toolOrder {
		if !tool.gotArgs && tool.placeholder != "" && !c.write(ToolUseInputFrame(tool.callID, tool.name, tool.placeholder)) {
			return
		}
		if !c.write(ToolUseStopFrame(tool.callID, tool.name)) {
			return
		}
	}

	// 结尾帧：与 OpenAI chat 路径保持一致（Kiro IDE 依赖这些帧判定完成）
	c.mu.Lock()
	stopReason := "END_TURN"
	if c.toolUsed {
		stopReason = "TOOL_USE"
	}
	if !c.outputReported && c.outputChars > 0 {
		c.usage.OutputTokens = max(1, c.outputChars/4)
		c.usage.ExplicitZero = false
	}
	usage := c.usage
	c.mu.Unlock()

	if !c.write(MetadataStopFrame(stopReason)) {
		return
	}
	if !c.write(ContextUsageFrame(usage.InputTokens+usage.OutputTokens, c.maxTokens)) {
		return
	}
	c.write(MeteringFrame(calcCredits(usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheWriteTokens,
		c.inputPrice, c.outputPrice, c.cacheInputPrice, c.cacheOutputPrice, c.rateMultiplier)))
}

func (c *ResponsesStreamConverter) setUsage(usage ResponsesTokenUsage) {
	if usage.InputTokens > 0 && usage.CacheReadTokens+usage.CacheWriteTokens > usage.InputTokens {
		log.Printf("[stream_responses] cache_read(%d) + cache_write(%d) > input_tokens(%d)，已按 input_tokens 限制", usage.CacheReadTokens, usage.CacheWriteTokens, usage.InputTokens)
		usage.CacheReadTokens = min(usage.CacheReadTokens, usage.InputTokens)
		usage.CacheWriteTokens = min(usage.CacheWriteTokens, usage.InputTokens-usage.CacheReadTokens)
	}
	c.usage = usage
}

func (c *ResponsesStreamConverter) observeEnvelope(eventType, data string, observed *responsesUsageFields) (string, bool) {
	var payload ResponsesEventFields
	if !c.decodeEvent(data, &payload) {
		return "", false
	}
	state := payload.Terminal(eventType)

	var nestedUsage json.RawMessage
	if state.Response != nil {
		nestedUsage = state.Response.Usage
	}
	if state.Outcome != StreamOutcomeCompleted {
		observed.accumulate(decodeResponsesEventUsage(payload.Usage, nestedUsage, state))
	}
	switch state.Outcome {
	case StreamOutcomeUpstreamProtocolFailure:
		if state.InvalidCompletion {
			c.failUnparseable(data)
			return "", false
		}
		event := state.EventType
		if !responsesFailureEvent(event) && event != "response.completed" {
			event = "error"
		}
		detail := responsesStreamFailureDetail(event, data)
		c.mu.Lock()
		if c.outcome == StreamOutcomePending {
			c.outcome = StreamOutcomeUpstreamProtocolFailure
			c.failureDetail = detail
		}
		c.mu.Unlock()
		log.Printf("[stream_responses] %s", detail)
		return "", false
	case StreamOutcomeCompleted:
		raw, usage := terminalResponsesUsage(payload.Usage, nestedUsage)
		if len(raw) == 0 {
			usage = *observed
		}
		response := state.Response
		if response == nil {
			response = &payload
		}
		var responseID string
		if len(response.ID) > 0 && json.Unmarshal(response.ID, &responseID) != nil {
			c.failUnparseable(data)
			return "", false
		}
		c.mu.Lock()
		if c.outcome == StreamOutcomePending {
			c.outcome = StreamOutcomeCompleted
			c.setUsage(usage.totals())
			c.outputReported = usage.output >= 0 || (len(raw) > 0 && !usage.reported())
			c.responseID = responseID
		}
		c.mu.Unlock()
		return "", false
	}
	return state.EventType, true
}

func (c *ResponsesStreamConverter) handleEvent(eventType, data string, observed *responsesUsageFields) {
	// Typed deltas without terminal or usage fields can use their existing decoder.
	if eventType == "" || eventType == "message" || eventType == "response.completed" || responsesFailureEvent(eventType) ||
		(strings.HasPrefix(data, "{") && (strings.Contains(data, "error") || strings.Contains(data, "failed") ||
			strings.Contains(data, "complete") || strings.Contains(data, `"usage"`) || strings.Contains(data, `\u`) ||
			(strings.Contains(data, `\`) && responsesHasFoldedEnvelopeField(data)))) {
		var pending bool
		eventType, pending = c.observeEnvelope(eventType, data, observed)
		if !pending {
			return
		}
	}

	switch eventType {
	case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		var ev struct {
			Delta        string `json:"delta"`
			ItemID       string `json:"item_id"`
			ContentIndex int    `json:"content_index"`
			SummaryIndex int    `json:"summary_index"`
		}
		if !c.decodeEvent(data, &ev) {
			return
		}
		c.writeThinkSplit(c.thinkSplit.markIndependentReasoning())
		if ev.Delta == "" {
			return
		}
		c.mu.Lock()
		if eventType == "response.reasoning_text.delta" {
			c.reasoningTextDeltas[ev.ItemID+":"+strconv.Itoa(ev.ContentIndex)] = true
			c.reasoningText.WriteString(ev.Delta)
		} else {
			c.reasoningSummaryDeltas[ev.ItemID+":"+strconv.Itoa(ev.SummaryIndex)] = true
			c.reasoningSummary.WriteString(ev.Delta)
		}
		c.mu.Unlock()
		c.showReasoning(eventType == "response.reasoning_text.delta", ev.Delta)

	case "response.reasoning_text.done", "response.reasoning_summary_text.done":
		var ev struct {
			Text         string `json:"text"`
			ItemID       string `json:"item_id"`
			ContentIndex int    `json:"content_index"`
			SummaryIndex int    `json:"summary_index"`
		}
		if !c.decodeEvent(data, &ev) || ev.Text == "" {
			return
		}
		isText := eventType == "response.reasoning_text.done"
		show := false
		c.mu.Lock()
		if isText {
			if !c.reasoningTextDeltas[ev.ItemID+":"+strconv.Itoa(ev.ContentIndex)] {
				c.reasoningText.WriteString(ev.Text)
				show = true
			}
		} else if !c.reasoningSummaryDeltas[ev.ItemID+":"+strconv.Itoa(ev.SummaryIndex)] {
			c.reasoningSummary.WriteString(ev.Text)
			show = true
		}
		c.mu.Unlock()
		if show {
			c.showReasoning(isText, ev.Text)
		}

	case "response.output_text.delta", "response.output_text.done":
		var ev struct {
			Delta        string `json:"delta"`
			Text         string `json:"text"`
			ItemID       string `json:"item_id"`
			OutputIndex  *int   `json:"output_index"`
			ContentIndex int    `json:"content_index"`
		}
		if !c.decodeEvent(data, &ev) {
			return
		}
		part := responsesTextPart{itemID: ev.ItemID, contentIndex: ev.ContentIndex}
		indexPart := responsesTextPart{contentIndex: ev.ContentIndex}
		if ev.OutputIndex != nil {
			indexPart.outputIndex = *ev.OutputIndex
		}
		if ev.ItemID == "" {
			part = indexPart
		}
		text := ev.Delta
		if eventType == "response.output_text.done" {
			indexOwner, seenIndex := c.outputTextByIndex[indexPart]
			if c.outputTextSeen[part] || (seenIndex && (ev.ItemID == "" || (ev.OutputIndex != nil && indexOwner == ""))) {
				return
			}
			text = ev.Text
		}
		if text == "" {
			return
		}
		if c.outputTextSeen == nil {
			c.outputTextSeen = make(map[responsesTextPart]bool)
		}
		c.outputTextSeen[part] = true
		if ev.OutputIndex != nil {
			if c.outputTextByIndex == nil {
				c.outputTextByIndex = make(map[responsesTextPart]string)
			}
			c.outputTextByIndex[indexPart] = ev.ItemID
		}
		c.mu.Lock()
		c.outputChars += len(text)
		c.mu.Unlock()
		c.writeThinkSplit(c.thinkSplit.feed(text))

	case "response.output_item.added":
		var ev struct {
			Item struct {
				ID        string `json:"id"`
				Type      string `json:"type"`
				Status    string `json:"status"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"item"`
		}
		if !c.decodeEvent(data, &ev) {
			return
		}
		if ev.Item.Type == "reasoning" {
			c.writeThinkSplit(c.thinkSplit.markIndependentReasoning())
			c.mu.Lock()
			if ev.Item.ID != "" {
				c.reasoningID = ev.Item.ID
			}
			if ev.Item.Status != "" {
				c.reasoningStatus = ev.Item.Status
			}
			c.mu.Unlock()
			return
		}
		if ev.Item.Type != "function_call" {
			return
		}
		// 工具调用开始意味着正文结束，先交还 <think> 拆分的缓冲以保持帧顺序
		c.flushThinkSplit()
		st := &respToolState{itemID: ev.Item.ID, callID: ev.Item.CallID, name: ev.Item.Name}
		if ev.Item.ID != "" {
			c.toolsByItem[ev.Item.ID] = st
		}
		if ev.Item.CallID != "" {
			c.toolsByCall[ev.Item.CallID] = st
		}
		c.mu.Lock()
		c.toolUsed = true
		c.toolCallIDs = appendUniqueToolCallID(c.toolCallIDs, ev.Item.CallID)
		c.mu.Unlock()
		c.toolOrder = append(c.toolOrder, st)
		c.write(ToolUseStartFrame(ev.Item.CallID, ev.Item.Name))
		pending := c.takeToolDeltas(ev.Item.ID, ev.Item.CallID)
		// 个别上游在 added 时即给出完整 arguments（非增量），直接透传
		if args := responsesItemArguments(ev.Item.Arguments, pending); isResponsesArgumentsPlaceholder(args) && pending == "" {
			st.placeholder = args
		} else if args != "" {
			st.gotArgs = true
			c.write(ToolUseInputFrame(ev.Item.CallID, ev.Item.Name, args))
		}

	case "response.function_call_arguments.delta":
		var ev responsesToolDelta
		if !c.decodeEvent(data, &ev) || ev.Delta == "" {
			return
		}
		st := c.findTool(ev.ItemID, ev.CallID)
		if st != nil {
			st.gotArgs = true
			c.write(ToolUseInputFrame(st.callID, st.name, ev.Delta))
		} else if ev.ItemID != "" || ev.CallID != "" {
			c.pendingToolDeltas = append(c.pendingToolDeltas, ev)
		}

	case "response.function_call_arguments.done":
		var ev responsesToolDelta
		if c.decodeEvent(data, &ev) && ev.Arguments != "" {
			if st := c.findTool(ev.ItemID, ev.CallID); st == nil {
				if ev.ItemID != "" || ev.CallID != "" {
					c.pendingToolDeltas = append(c.pendingToolDeltas, ev)
				}
			} else if !st.gotArgs {
				st.gotArgs = true
				c.write(ToolUseInputFrame(st.callID, st.name, ev.Arguments))
			}
		}

	case "response.output_item.done":
		var ev struct {
			Item struct {
				ID        string `json:"id"`
				Type      string `json:"type"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
				Status    string `json:"status"`
				// 仅在请求 include reasoning.encrypted_content 时出现。
				EncryptedContent string `json:"encrypted_content"`
				Content          []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				Summary []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"summary"`
			} `json:"item"`
		}
		if !c.decodeEvent(data, &ev) {
			return
		}
		if ev.Item.Type == "message" {
			// 一个消息项结束：开头的 <think> 若仍未闭合，到此为止
			c.flushThinkSplit()
			return
		}
		if ev.Item.Type == "reasoning" {
			c.mu.Lock()
			if ev.Item.ID != "" {
				c.reasoningID = ev.Item.ID
			}
			if ev.Item.Status != "" {
				c.reasoningStatus = ev.Item.Status
			}
			if ev.Item.EncryptedContent != "" {
				c.reasoningEncrypted = ev.Item.EncryptedContent
			}
			if c.reasoningText.Len() == 0 {
				for _, part := range ev.Item.Content {
					if part.Text != "" {
						c.reasoningText.WriteString(part.Text)
					}
				}
			}
			if c.reasoningSummary.Len() == 0 {
				for _, part := range ev.Item.Summary {
					if part.Text != "" {
						c.reasoningSummary.WriteString(part.Text)
					}
				}
			}
			c.mu.Unlock()
			return
		}
		if ev.Item.Type != "function_call" {
			return
		}
		st := c.findTool(ev.Item.ID, ev.Item.CallID)
		name := ev.Item.Name
		callID := ev.Item.CallID
		if st != nil {
			if name == "" {
				name = st.name
			}
			if callID == "" {
				callID = st.callID
			}
		}
		c.mu.Lock()
		c.toolUsed = true
		c.toolCallIDs = appendUniqueToolCallID(c.toolCallIDs, callID)
		c.mu.Unlock()
		if st == nil {
			c.flushThinkSplit()
			c.write(ToolUseStartFrame(callID, name))
		}
		// 若全程没有 arguments 增量，但 done 带了完整 arguments，则补一帧 input
		pending := c.takeToolDeltas(ev.Item.ID, callID)
		if st == nil || !st.gotArgs {
			args := responsesItemArguments(ev.Item.Arguments, pending)
			if st != nil {
				args = cmp.Or(args, st.placeholder)
			}
			if args != "" {
				c.write(ToolUseInputFrame(callID, name, args))
			}
		}
		c.write(ToolUseStopFrame(callID, name))
		c.removeTool(st)

	default:
		if !json.Valid([]byte(data)) {
			c.failUnparseable(data)
		}

	}
}

func responsesHasFoldedEnvelopeField(data string) bool {
	for i := 0; i < len(data); i++ {
		if data[i] == '"' {
			if end := strings.IndexByte(data[i+1:], '"'); end >= 0 {
				field := data[i+1 : i+1+end]
				if strings.EqualFold(field, "usage") || strings.EqualFold(field, "error") {
					return true
				}
			}
		}
	}
	return false
}

// findTool 仅在事件没有标识时使用唯一活跃工具。
func (c *ResponsesStreamConverter) findTool(itemID, callID string) *respToolState {
	if itemID != "" {
		if st := c.toolsByItem[itemID]; st != nil {
			return st
		}
	}
	if callID != "" {
		if st := c.toolsByCall[callID]; st != nil {
			return st
		}
	}
	if itemID == "" && callID == "" && len(c.toolOrder) == 1 {
		return c.toolOrder[0]
	}
	return nil
}

func (c *ResponsesStreamConverter) takeToolDeltas(itemID, callID string) string {
	var args strings.Builder
	var completed string
	remaining := c.pendingToolDeltas[:0]
	for _, delta := range c.pendingToolDeltas {
		if (delta.ItemID != "" && delta.ItemID == itemID) || (delta.CallID != "" && delta.CallID == callID) {
			args.WriteString(delta.Delta)
			completed = cmp.Or(delta.Arguments, completed)
		} else {
			remaining = append(remaining, delta)
		}
	}
	clear(c.pendingToolDeltas[len(remaining):])
	c.pendingToolDeltas = remaining
	return cmp.Or(completed, args.String())
}

func responsesItemArguments(itemArguments, pending string) string {
	if pending != "" && isResponsesArgumentsPlaceholder(itemArguments) {
		return pending
	}
	return cmp.Or(itemArguments, pending)
}

func isResponsesArgumentsPlaceholder(args string) bool {
	args = strings.TrimSpace(args)
	return len(args) >= 2 && args[0] == '{' && args[len(args)-1] == '}' && strings.TrimSpace(args[1:len(args)-1]) == ""
}

func (c *ResponsesStreamConverter) removeTool(target *respToolState) {
	if target == nil {
		return
	}
	if c.toolsByItem[target.itemID] == target {
		delete(c.toolsByItem, target.itemID)
	}
	if c.toolsByCall[target.callID] == target {
		delete(c.toolsByCall, target.callID)
	}
	for i, st := range c.toolOrder {
		if st == target {
			c.toolOrder = append(c.toolOrder[:i], c.toolOrder[i+1:]...)
			break
		}
	}
}

func (c *ResponsesStreamConverter) write(frame []byte) bool {
	if len(frame) == 0 {
		return true
	}
	if _, err := c.pw.Write(frame); err != nil {
		c.mu.Lock()
		firstFailure := !c.writeFailed
		c.writeFailed = true
		if c.outcome == StreamOutcomePending || c.outcome == StreamOutcomeCompleted {
			c.outcome = StreamOutcomeClientCanceled
		}
		c.mu.Unlock()
		if firstFailure {
			log.Printf("[stream_responses] downstream closed: %v", err)
		}
		_ = c.source.Close()
		return false
	}
	return true
}
