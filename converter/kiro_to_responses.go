// kiro_to_responses.go
// Kiro → OpenAI Responses API (/v1/responses) 格式转换
//
// Responses API 与 Chat Completions 的区别：
//   - 用 "input" 数组代替 "messages"
//   - input 里的 item 类型：message / function_call / function_call_output
//   - 有 "instructions" 字段代替 system message
//   - 流式响应事件类型完全不同（response.output_text.delta 等）

package converter

import (
	json "github.com/goccy/go-json"
	"strings"
)

// ResponsesRequest OpenAI Responses API 请求体
type ResponsesRequest struct {
	Model              string           `json:"model"`
	Instructions       string           `json:"instructions,omitempty"`
	Input              []ReqInput       `json:"input"`
	Tools              []ReqTool        `json:"tools,omitempty"`
	Reasoning          *OpenAIReasoning `json:"reasoning,omitempty"`
	Include            []string         `json:"include,omitempty"`
	Stream             bool             `json:"stream"`
	Store              bool             `json:"store"`
	PromptCacheKey     string           `json:"prompt_cache_key,omitempty"`
	PreviousResponseID string           `json:"previous_response_id,omitempty"`
	User               string           `json:"user,omitempty"`
}

type ReqInput struct {
	Type             string      `json:"type"`                        // "message" / "function_call" / "function_call_output"
	Role             string      `json:"role,omitempty"`              // "user" / "assistant"
	Content          interface{} `json:"content,omitempty"`           // string 或 []ContentPart
	CallID           string      `json:"call_id,omitempty"`           // function_call / function_call_output 用
	Name             string      `json:"name,omitempty"`              // function_call 用
	Arguments        string      `json:"arguments,omitempty"`         // function_call 用
	Output           *string     `json:"output,omitempty"`            // function_call_output 用；空字符串也必须显式发送
	ID               string      `json:"id,omitempty"`                // reasoning item
	Status           string      `json:"status,omitempty"`            // reasoning item
	Summary          interface{} `json:"summary,omitempty"`           // reasoning summary
	EncryptedContent string      `json:"encrypted_content,omitempty"` // 仅无状态回放的 reasoning item

	// encryptedReasoning 是上游签发的 encrypted_content，只在无状态请求中发出。
	encryptedReasoning string
}

// 无状态（store=false）的 OpenAI Responses 不保存输出项，按 id 引用推理会返回
// "Item with id 'rs_…' not found"；推理必须以上游签发的 encrypted_content 回放。
const (
	responsesEncryptedReasoningInclude = "reasoning.encrypted_content"
	responsesReasoningSummaryAuto      = "auto"
)

func buildResponsesReasoning(trace *ReasoningTrace) *ReqInput {
	if trace == nil || strings.TrimSpace(trace.Text) == "" {
		return nil
	}
	item := &ReqInput{
		Type:   "reasoning",
		ID:     trace.ItemID,
		Status: trace.Status,
	}
	if trace.Protocol == "responses" {
		// Responses 协议的 trace 用 Signature 保存上游签发的 encrypted_content。
		item.encryptedReasoning = trace.Signature
	}
	if trace.WireField == "reasoning_summary_text" {
		item.Summary = []map[string]string{{"type": "summary_text", "text": trace.Text}}
	} else {
		item.Content = []map[string]string{{"type": "reasoning_text", "text": trace.Text}}
	}
	return item
}

func buildResponsesToolOutput(callID, output string) ReqInput {
	return ReqInput{
		Type:   "function_call_output",
		CallID: callID,
		Output: &output,
	}
}

// statelessResponsesInput 只保留带 encrypted_content 的推理，并去掉上游不再
// 保存的 id/status 以及输入侧不接受的 content。
func statelessResponsesInput(input []ReqInput) []ReqInput {
	result := make([]ReqInput, 0, len(input))
	for _, item := range input {
		if item.Type == "reasoning" {
			if item.encryptedReasoning == "" {
				continue
			}
			item.EncryptedContent = item.encryptedReasoning
			item.ID, item.Status, item.Content = "", "", nil
			if item.Summary == nil {
				item.Summary = []map[string]string{}
			}
		}
		result = append(result, item)
	}
	return result
}

type ReqTool struct {
	Type        string      `json:"type"` // "function"
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Parameters  interface{} `json:"parameters"`
}

// KiroToResponses 将解析好的会话转换为 OpenAI Responses API 请求体
//
// 缓存优化策略（针对 OpenAI Prompt Caching）：
//   - 普通路径保留 developer input 布局；显式续接路径使用每轮 instructions
//   - 将 system prompt 作为 input 数组的第一条 developer 消息
//   - 分离 system prompt 中的动态尾部（"Here is the last user message"），移到末尾
//   - 保持前缀稳定：[developer(静态system)] + [历史对话] + [动态内容(末尾)]
//   - 工具定义放在 tools 字段（OpenAI 自动缓存 tools schema）
func KiroToResponses(conv *ParsedConversation, targetModel string, reasoningEffort string) ([]byte, error) {
	return kiroToResponses(conv, targetModel, reasoningEffort, false, false, false)
}

// KiroToResponsesForContinuation 使用每轮替换的 instructions，避免代理拆出的
// 动态 developer 尾部滞留在 previous_response_id 的历史输入中。
// 仅用于明确启用续接的 Kiro 单一 SystemText；普通缓存路径保持原有布局。
func KiroToResponsesForContinuation(conv *ParsedConversation, targetModel string, reasoningEffort string) ([]byte, error) {
	return kiroToResponses(conv, targetModel, reasoningEffort, true, false, false)
}

// KiroToOpenAIResponsesUpstream 仅用于已确认实际出站 URL 为 OpenAI Responses
// 的请求，在现有转换流程中应用工具 schema 兼容修复。
func KiroToOpenAIResponsesUpstream(conv *ParsedConversation, targetModel string, reasoningEffort string, continuation bool) ([]byte, error) {
	return kiroToResponses(conv, targetModel, reasoningEffort, continuation, true, false)
}

// KiroToOpenAIResponsesStateless 用于 store=false 的 OpenAI 官方 Responses：请求
// 推理摘要与 encrypted_content，并只以 encrypted_content 回放推理。自定义中转不
// 使用它，避免未知字段被拒。
func KiroToOpenAIResponsesStateless(conv *ParsedConversation, targetModel string, reasoningEffort string) ([]byte, error) {
	return kiroToResponses(conv, targetModel, reasoningEffort, false, true, true)
}

// KiroToCodexResponses 用于固定 store=false 的 Codex 后端，推理回放规则同上。
func KiroToCodexResponses(conv *ParsedConversation, targetModel string, reasoningEffort string) ([]byte, error) {
	return kiroToResponses(conv, targetModel, reasoningEffort, false, false, true)
}

func kiroToResponses(conv *ParsedConversation, targetModel string, reasoningEffort string, continuation, normalizeSchema, stateless bool) ([]byte, error) {
	model := targetModel
	if model == "" {
		model = conv.ModelID
	}

	req := ResponsesRequest{
		Model:  model,
		Stream: true,
		Store:  true, // previous_response_id 续传依赖已存储的响应；Prompt Caching 与该字段独立。
	}
	if reasoningEffort = strings.TrimSpace(reasoningEffort); reasoningEffort != "" {
		req.Reasoning = &OpenAIReasoning{Effort: reasoningEffort}
		if stateless && !strings.EqualFold(reasoningEffort, "none") {
			req.Reasoning.Summary = responsesReasoningSummaryAuto
			req.Include = []string{responsesEncryptedReasoningInclude}
		}
	}

	// 相同模型、静态 system 和 tools 复用同一个 key，提高跨会话的缓存路由命中率。
	// 构建 input 数组（带缓存优化）
	var input []ReqInput
	if continuation {
		withoutSystem := *conv
		withoutSystem.SystemText = ""
		input = buildResponsesInputCacheOptimized(&withoutSystem)
		req.Instructions = conv.SystemText
	} else {
		input = buildResponsesInputCacheOptimized(conv)
	}
	if stateless {
		input = statelessResponsesInput(input)
	}
	req.Input = input
	// 工具定义
	var openaiTools []OpenAITool
	providerToolsHash := conv.ToolsHash
	if len(conv.RawTools) > 0 {
		if normalizeSchema {
			openaiTools, providerToolsHash = globalToolCache.GetOpenAIResponsesWithHash(conv.RawTools)
		} else {
			openaiTools, providerToolsHash = globalToolCache.GetOpenAIWithHash(conv.ToolsHash, conv.RawTools)
		}
		tools := make([]ReqTool, 0, len(openaiTools))
		for _, t := range openaiTools {
			tools = append(tools, ReqTool{
				Type:        "function",
				Name:        t.Function.Name,
				Description: t.Function.Description,
				Parameters:  t.Function.Parameters,
			})
		}
		req.Tools = tools
	}

	if !conv.IsClassifier {
		if cacheKey := promptCacheKeyWithToolsHash(conv, model, "responses", providerToolsHash); cacheKey != "" {
			req.PromptCacheKey = cacheKey
		}
	}

	return json.Marshal(req)
}

// buildResponsesInput 构建基础 input（不含缓存优化，用于测试对比）
func buildResponsesInput(conv *ParsedConversation) []ReqInput {
	input := make([]ReqInput, 0, len(conv.History)*2+4)

	// system → developer
	if conv.SystemText != "" {
		input = append(input, ReqInput{
			Type:    "message",
			Role:    "developer",
			Content: conv.SystemText,
		})
	}

	for _, entry := range conv.History {
		if entry.IsSystem {
			continue
		}

		for _, tr := range entry.ToolResults {
			input = append(input, buildResponsesToolOutput(tr.ToolUseID, serializeToolResultForProvider(tr)))
		}

		if entry.UserContent != "" || len(entry.Images) > 0 {
			input = append(input, buildResponsesUserMsg(entry.UserContent, entry.Images))
		}

		if entry.HasAssistant {
			if reasoning := buildResponsesReasoning(entry.Reasoning); reasoning != nil && len(entry.ToolUses) > 0 {
				input = append(input, *reasoning)
			}
			if entry.AssistantContent != "" {
				input = append(input, ReqInput{
					Type:    "message",
					Role:    "assistant",
					Content: entry.AssistantContent,
				})
			}
			for _, tu := range entry.ToolUses {
				input = append(input, ReqInput{
					Type:      "function_call",
					CallID:    tu.ToolUseID,
					Name:      tu.Name,
					Arguments: string(tu.Input),
				})
			}
		}
	}

	for _, tr := range conv.CurrentToolResults {
		input = append(input, buildResponsesToolOutput(tr.ToolUseID, serializeToolResultForProvider(tr)))
	}

	if conv.CurrentContent != "" || len(conv.CurrentImages) > 0 {
		input = append(input, buildResponsesUserMsg(conv.CurrentContent, conv.CurrentImages))
	}

	return input
}

func buildResponsesUserMsg(content string, images []KiroImage) ReqInput {
	if len(images) == 0 {
		return ReqInput{Type: "message", Role: "user", Content: content}
	}

	parts := make([]map[string]string, 0, len(images)+1)
	for _, img := range images {
		parts = append(parts, map[string]string{
			"type":      "input_image",
			"image_url": ImageDataURI(img),
		})
	}
	if content != "" {
		parts = append(parts, map[string]string{
			"type": "input_text",
			"text": content,
		})
	}

	return ReqInput{Type: "message", Role: "user", Content: parts}
}

// buildResponsesInputCacheOptimized 构建带缓存优化的 input 数组
//
// OpenAI Prompt Caching 核心规则：
//
//	按上游模型支持的缓存规则复用稳定前缀；本地 JSON 结构一致是诊断信号，
//	不能据此承诺实际命中率、计费 token 数或首内容延迟。
//
// 优化策略：
//   - system prompt 中的静态部分作为 developer 消息放在最前面（稳定前缀）
//   - system prompt 中的动态尾部（"Here is the last user message:\n..."）分离到末尾
//   - 历史对话保持原序（老消息不变，天然可缓存）
//   - 当前用户消息保持原始结构，确保下一轮进入 history 后仍可作为严格前缀
func buildResponsesInputCacheOptimized(conv *ParsedConversation) []ReqInput {
	input := make([]ReqInput, 0, len(conv.History)*2+6)

	// ── 第一部分：静态 system prompt（developer 消息） ──
	var dynamicSystemTail string
	if conv.SystemText != "" {
		staticSystem, dynamicTail := optimizeSystemForCache(conv.SystemText)
		dynamicSystemTail = dynamicTail

		if staticSystem != "" {
			input = append(input, ReqInput{
				Type:    "message",
				Role:    "developer",
				Content: staticSystem,
			})
		}
	}

	// ── 第二部分：历史对话（稳定，可缓存） ──
	for _, entry := range conv.History {
		if entry.IsSystem {
			continue
		}

		// 工具结果 → function_call_output
		for _, tr := range entry.ToolResults {
			input = append(input, buildResponsesToolOutput(
				tr.ToolUseID,
				serializeToolResultForProvider(tr),
			))
		}

		// 用户消息
		if entry.UserContent != "" || len(entry.Images) > 0 {
			input = append(input, buildResponsesUserMsg(entry.UserContent, entry.Images))
		}

		// 助手消息
		if entry.HasAssistant {
			if reasoning := buildResponsesReasoning(entry.Reasoning); reasoning != nil && len(entry.ToolUses) > 0 {
				input = append(input, *reasoning)
			}
			if entry.AssistantContent != "" {
				input = append(input, ReqInput{
					Type:    "message",
					Role:    "assistant",
					Content: entry.AssistantContent,
				})
			}
			// 工具调用 → function_call
			for _, tu := range entry.ToolUses {
				input = append(input, ReqInput{
					Type:      "function_call",
					CallID:    tu.ToolUseID,
					Name:      tu.Name,
					Arguments: string(tu.Input),
				})
			}
		}
	}

	// ── 第三部分：动态内容（每次都变，放在最后，不影响前缀缓存） ──

	// 当前工具结果
	for _, tr := range conv.CurrentToolResults {
		input = append(input, buildResponsesToolOutput(
			tr.ToolUseID,
			serializeToolResultForProvider(tr),
		))
	}

	// system prompt 的动态尾部
	if dynamicSystemTail != "" {
		input = append(input, ReqInput{
			Type:    "message",
			Role:    "developer",
			Content: dynamicSystemTail,
		})
	}

	// 当前用户消息保持原始结构；只拆 current 会破坏下一轮 history 的严格前缀。
	if conv.CurrentContent != "" || len(conv.CurrentImages) > 0 {
		input = append(input, buildResponsesUserMsg(conv.CurrentContent, conv.CurrentImages))
	}

	return input
}
