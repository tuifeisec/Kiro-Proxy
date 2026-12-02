package converter

import (
	"fmt"
	"log"

	json "github.com/goccy/go-json"
)

// 本文件处理 Responses 流中的事件解码失败与正文开头 <think> 拆分的输出。

// decodeEvent 解码已知事件；失败时按流错误终止，避免内容或终态被静默丢弃。
func (c *ResponsesStreamConverter) decodeEvent(data string, v interface{}) bool {
	if err := json.Unmarshal([]byte(data), v); err != nil {
		c.failUnparseable(data)
		return false
	}
	return true
}

// failUnparseable 让容错后仍无法解析的事件终止流，错误经 ExceptionFrame 与 Error() 传给 Kiro 和请求详情。
// process 在任何终态后都会停止读取，因此这里只会在 Pending 时被调用。
func (c *ResponsesStreamConverter) failUnparseable(data string) {
	detail := fmt.Sprintf("无法解析上游 Responses 流事件 (%d 字节)", len(data))
	c.mu.Lock()
	if c.outcome == StreamOutcomePending {
		c.outcome = StreamOutcomeUpstreamProtocolFailure
		c.failureDetail = detail
	}
	c.mu.Unlock()
	log.Printf("[stream_responses] %s", detail)
}

func responsesStreamFailureDetail(eventType, data string) string {
	type upstreamError struct {
		Code string `json:"code"`
		Type string `json:"type"`
	}
	var event struct {
		upstreamError
		Error    *upstreamError `json:"error"`
		Response struct {
			Error *upstreamError `json:"error"`
		} `json:"response"`
	}
	detail := "上游返回 Responses 流错误 (event=" + eventType
	if json.Unmarshal([]byte(data), &event) == nil {
		failure := &event.upstreamError
		if event.Error != nil {
			failure = event.Error
		} else if event.Response.Error != nil {
			failure = event.Response.Error
		}
		// 错误正文和任意厂商诊断值可能包含提示词或凭证。
		switch failure.Type {
		case "invalid_request_error", "server_error", "rate_limit_error", "authentication_error", "permission_error", "not_found_error", "overloaded_error", "api_error":
			detail += ", type=" + failure.Type
		}
		switch failure.Code {
		case "unsupported_parameter", "invalid_parameter", "invalid_request", "invalid_request_error", "model_not_found",
			"context_length_exceeded", "rate_limit_exceeded", "insufficient_quota", "server_error", "internal_error",
			"invalid_api_key", "unsupported_value", "unsupported_model", "content_policy_violation", "upstream_stream_interrupted":
			detail += ", code=" + failure.Code
		}
	}
	return detail + ")"
}

// flushThinkSplit 在消息项结束、工具调用开始或流完成时交还 <think> 拆分的缓冲。
func (c *ResponsesStreamConverter) flushThinkSplit() {
	c.writeThinkSplit(c.thinkSplit.finish())
}

// showReasoning 把推理增量展示给 Kiro。上游可能同时给出推理原文与推理摘要，
// 两者内容重叠：只展示先出现的一种，与 ReasoningTrace 优先原文、其次摘要的取舍一致。
func (c *ResponsesStreamConverter) showReasoning(isText bool, delta string) {
	kind := reasoningShownSummary
	if isText {
		kind = reasoningShownText
	}
	if c.reasoningShownKind == "" {
		c.reasoningShownKind = kind
	}
	if c.reasoningShownKind == kind {
		c.write(ReasoningContentFrame(delta))
	}
}

const (
	reasoningShownText    = "text"
	reasoningShownSummary = "summary"
)

func (c *ResponsesStreamConverter) writeThinkSplit(out thinkSplit) {
	if out.Reasoning != "" {
		c.mu.Lock()
		c.thinkReasoning.WriteString(out.Reasoning)
		c.mu.Unlock()
		c.write(ReasoningContentFrame(out.Reasoning))
	}
	if out.Unclosed {
		c.mu.Lock()
		reasoningBytes := c.thinkReasoning.Len()
		c.mu.Unlock()
		log.Printf("[stream_responses] 正文开头的 <think> 到消息结束仍未闭合，已缓冲的思考作为推理输出保留（共 %d 字节）", reasoningBytes)
	}
	if out.Content != "" {
		c.write(AssistantResponseFrame(out.Content, c.modelID))
	}
}
