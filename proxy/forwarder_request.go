package proxy

import (
	"bytes"
	"fmt"
	"io"
	"kiro-proxy/codex"
	"kiro-proxy/converter"
	"kiro-proxy/store"
	"net/url"
	"strings"

	json "github.com/goccy/go-json"
)

// useResponsesAPI 是请求/响应两侧唯一的"是否走 Responses API"判定口径。
// classifier（simple-task）请求必须走 chat/completions（上游返回可被分类器解析的纯文本），
// 绝不能走 responses。请求侧与响应侧必须使用同一判定，否则会出现请求按 chat 发、
// 响应却按 responses 解析（或反之）导致内容整段丢失。
func useResponsesAPI(pre *Preflight, m *store.Model) bool {
	if pre.Protocol != "kiro" || pre.Conv == nil {
		return false
	}
	if m.Provider == "anthropic" || m.Provider == "gemini" || m.Provider == "codex" {
		return false
	}
	if pre.Conv.IsClassifier {
		return false
	}
	return modelUsesResponsesPath(m)
}

// 与请求转换共用同一协议判定，避免自定义 URL 或 classifier 改写误导响应观测。
func upstreamContentProtocolForCandidate(pre *Preflight, model *store.Model, forceChat bool) contentMetricProtocol {
	switch model.Provider {
	case "anthropic":
		return contentMetricProtocolAnthropic
	case "gemini":
		return contentMetricProtocolGemini
	case "codex":
		return contentMetricProtocolResponses
	}
	if forceChat && model.Provider == "openai" {
		return contentMetricProtocolChat
	}
	if pre.Protocol == "kiro" && pre.Conv != nil {
		if useResponsesAPI(pre, model) {
			return contentMetricProtocolResponses
		}
		return contentMetricProtocolChat
	}
	if modelUsesResponsesPath(model) {
		return contentMetricProtocolResponses
	}
	return contentMetricProtocolChat
}

func buildUpstreamURL(baseURL, endpoint string) string {
	if strings.HasPrefix(endpoint, "http://") || strings.HasPrefix(endpoint, "https://") {
		return endpoint
	}
	if !strings.ContainsAny(baseURL, "?#") {
		return strings.TrimRight(baseURL, "/") + endpoint
	}
	base, baseFragment, hasBaseFragment := strings.Cut(baseURL, "#")
	base, baseQuery, hasBaseQuery := strings.Cut(base, "?")
	path, fragment, hasFragment := strings.Cut(endpoint, "#")
	path, query, hasQuery := strings.Cut(path, "?")
	target := strings.TrimRight(base, "/") + path
	if hasBaseQuery || hasQuery {
		if baseQuery != "" && query != "" {
			baseQuery += "&"
		}
		target += "?" + baseQuery + query
	}
	if hasFragment {
		return target + "#" + fragment
	}
	if hasBaseFragment {
		return target + "#" + baseFragment
	}
	return target
}

func configuredModelUpstreamURL(model *store.Model) string {
	base := strings.TrimSpace(model.BaseURL)
	if model.DisableAutoSuffix {
		return base
	}
	return buildUpstreamURL(base, strings.TrimSpace(model.Endpoint))
}

func modelUpstreamProtocol(model *store.Model) contentMetricProtocol {
	if protocol := upstreamEndpointProtocol(configuredModelUpstreamURL(model)); protocol != "" {
		return protocol
	}
	// An opaque custom URL still uses the protocol declared by the configured path.
	return upstreamEndpointProtocol(model.Endpoint)
}

func modelUsesResponsesPath(model *store.Model) bool {
	return modelUpstreamProtocol(model) == contentMetricProtocolResponses
}

// Only literal slashes delimit segments. The escaped offset keeps unrelated
// segments byte-for-byte intact even if the endpoint itself was escaped.
func openAIEndpointSuffix(escapedPath string) (contentMetricProtocol, int) {
	path := strings.TrimRight(escapedPath, "/")
	last := strings.LastIndexByte(path, '/')
	if last < 0 {
		return "", 0
	}
	segment, _ := url.PathUnescape(path[last+1:])
	if strings.EqualFold(segment, "responses") {
		return contentMetricProtocolResponses, last
	}
	if strings.EqualFold(segment, "completions") {
		prefix := path[:last]
		if prev := strings.LastIndexByte(prefix, '/'); prev >= 0 {
			parent, _ := url.PathUnescape(prefix[prev+1:])
			if strings.EqualFold(parent, "chat") {
				return contentMetricProtocolChat, prev
			}
		}
	}
	return "", 0
}

func replaceUpstreamPath(upstreamURL string, from contentMetricProtocol, to string) string {
	parsed, err := url.Parse(upstreamURL)
	if err != nil {
		return upstreamURL
	}
	escaped := parsed.EscapedPath()
	protocol, start := openAIEndpointSuffix(escaped)
	if protocol != from {
		return upstreamURL
	}
	end := len(strings.TrimRight(escaped, "/"))
	setUpstreamEscapedPath(parsed, escaped[:start]+to+escaped[end:])
	return parsed.String()
}

func setUpstreamEscapedPath(parsed *url.URL, escaped string) {
	parsed.Path, _ = url.PathUnescape(escaped)
	parsed.RawPath = escaped
}

// resolveReasoningEffort 返回实际下发给上游的档位，供状态键、诊断日志等只需要
// 结果值的调用方使用。解析失败时返回空：这些调用方都位于请求转换之后或之前的
// 辅助位置，同一错误由 convertRequestWithProtocol 显式返回，不会被当作成功发送。
func resolveReasoningEffort(pre *Preflight, model *store.Model) string {
	decision, err := resolveReasoningEffortDecision(pre, model)
	if err != nil {
		return ""
	}
	return decision.Wire
}

// preIsAutoReasoningRequest keeps Auto's duty-fixed effort scoped to requests
// that actually entered the Auto domain.  A manual/parent-model workflow can
// still carry a route object or stale metadata from an Auto-capable path, but
// its node-level request effort must remain authoritative.
func preIsAutoReasoningRequest(pre *Preflight) bool {
	if pre == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(pre.SourceModel), "auto") {
		return true
	}
	return pre.Conv != nil && strings.EqualFold(strings.TrimSpace(pre.Conv.ModelID), "auto")
}

// convertRequest 将请求体转换为上游格式
func convertRequest(pre *Preflight, m *store.Model) ([]byte, string, error) {
	return convertRequestWithProtocol(pre, m, nil, false)
}

func convertRequestWithProtocol(pre *Preflight, m *store.Model, reasoningHistory map[string]converter.ReasoningTrace, forceChat bool) ([]byte, string, error) {
	if strings.TrimSpace(m.Endpoint) == "" {
		return nil, "", fmt.Errorf("接口端点不能为空，请在模型配置中完整填写端点路径")
	}
	upstreamURL := configuredModelUpstreamURL(m)

	if pre.Protocol != "kiro" || pre.Conv == nil {
		return replaceModelInBody(pre.Body, m.ModelID), upstreamURL, nil
	}
	conv := pre.Conv
	if len(reasoningHistory) > 0 {
		conv = converter.WithReasoningHistory(conv, reasoningHistory)
	}

	decision, err := resolveReasoningEffortDecision(pre, m)
	if err != nil {
		return nil, upstreamURL, err
	}
	reasoningEffort := decision.Wire
	upstreamHost := converter.UpstreamHostOf(upstreamURL)
	convertChat := func() ([]byte, error) {
		if isOpenAIChatUpstream(m, upstreamURL) {
			return converter.KiroToOpenAIChatUpstream(conv, m.ModelID, reasoningEffort, converter.OpenAIRequestOptions{UpstreamHost: upstreamHost})
		}
		return converter.KiroToOpenAI(conv, m.ModelID, reasoningEffort, converter.OpenAIRequestOptions{UpstreamHost: upstreamHost})
	}

	// Kiro 协议：根据 provider + endpoint 选择转换器
	var body []byte
	switch {
	case forceChat && m.Provider == "openai":
		upstreamURL = responsesToChatURL(upstreamURL)
		body, err = convertChat()
	case m.Provider == "anthropic":
		body, err = converter.KiroToAnthropic(conv, m.ModelID, reasoningEffort, converter.AnthropicRequestOptions{UpstreamHost: upstreamHost, ThinkingStyle: m.ThinkingStyle, MaxTokens: m.MaxTokens})
	case m.Provider == "gemini":
		body, err = converter.KiroToGemini(conv, m.ModelID, reasoningEffort, converter.GeminiRequestOptions{ThinkingStyle: m.ThinkingStyle})
		if !m.DisableAutoSuffix {
			// Gemini URL: 替换 {model} 占位符，追加 ?alt=sse
			upstreamURL = strings.Replace(upstreamURL, "{model}", m.ModelID, 1)
			if !strings.Contains(upstreamURL, "alt=sse") {
				if strings.Contains(upstreamURL, "?") {
					upstreamURL += "&alt=sse"
				} else {
					upstreamURL += "?alt=sse"
				}
			}
		}
	case m.Provider == "codex":
		body, err = converter.KiroToCodexResponses(conv, m.ModelID, reasoningEffort)
		if err == nil {
			body = codex.NewRequestBodyFromResponses(body, m.ServiceTier)
		}
	case useResponsesAPI(pre, m):
		if isOfficialOpenAIStatelessResponses(m, upstreamURL) {
			body, err = converter.KiroToOpenAIResponsesStateless(conv, m.ModelID, reasoningEffort)
		} else if isOpenAIResponsesUpstream(m, upstreamURL) {
			body, err = converter.KiroToOpenAIResponsesUpstream(conv, m.ModelID, reasoningEffort, m.EnableContinuation)
		} else if m.EnableContinuation {
			body, err = converter.KiroToResponsesForContinuation(conv, m.ModelID, reasoningEffort)
		} else {
			body, err = converter.KiroToResponses(conv, m.ModelID, reasoningEffort)
		}
		if err == nil {
			body = setResponsesStoreAndServiceTier(body, m.EnableContinuation, isOpenAIResponsesUpstream(m, upstreamURL), m)
		}
	default: // chat/completions，或 classifier 请求
		if !m.DisableAutoSuffix && modelUsesResponsesPath(m) {
			// 配置成 responses，但本次走 chat（classifier）：替换端点路径
			upstreamURL = replaceUpstreamPath(upstreamURL, contentMetricProtocolResponses, "/chat/completions")
		}
		body, err = convertChat()
	}
	return body, upstreamURL, err
}

func isOpenAIResponsesUpstream(model *store.Model, upstreamURL string) bool {
	if model == nil || model.Provider != "openai" {
		return false
	}
	parsed, err := url.Parse(upstreamURL)
	if err != nil {
		return false
	}
	protocol, _ := openAIEndpointSuffix(parsed.EscapedPath())
	return protocol == contentMetricProtocolResponses && strings.HasSuffix(strings.TrimRight(parsed.Path, "/"), "/responses")
}

func responsesToChatURL(upstreamURL string) string {
	parsed, err := url.Parse(upstreamURL)
	if err == nil && parsed.Scheme != "" && parsed.Host != "" {
		path := strings.TrimRight(parsed.EscapedPath(), "/")
		if protocol, start := openAIEndpointSuffix(path); protocol == contentMetricProtocolResponses {
			path = path[:start]
		}
		setUpstreamEscapedPath(parsed, path+"/chat/completions")
		return parsed.String()
	}
	return strings.TrimRight(upstreamURL, "/") + "/chat/completions"
}

func replaceModelInBody(body []byte, newModel string) []byte {
	if newModel == "" || len(body) == 0 {
		return body
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return body
	}
	parsed["model"] = newModel
	result, _ := json.Marshal(parsed)
	return result
}

func setResponsesStore(body []byte, store, preserveNumbers bool) []byte {
	var parsed map[string]interface{}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if preserveNumbers {
		decoder.UseNumber()
	}
	if err := decoder.Decode(&parsed); err != nil {
		return body
	}
	// 与原 Unmarshal 一致，只接受一个完整的 JSON 文档。
	var trailing interface{}
	if decoder.Decode(&trailing) != io.EOF {
		return body
	}
	parsed["store"] = store
	result, err := json.Marshal(parsed)
	if err != nil {
		return body
	}
	return result
}

// applyConfiguredResponsesServiceTier applies the model's explicit FAST
// setting to a native OpenAI Responses request.  The setting is deliberately
// scoped to the top-level service_tier field: provider-specific Codex request
// normalization belongs to codex.NewRequestBodyFromResponses and must not be
// reused for ordinary OpenAI Responses routes.
//
// A configured fast tier only supplies the upstream priority tier when the
// client left the tier unset (or selected the neutral default).  Explicit
// tiers such as flex or priority are preserved verbatim.
func applyConfiguredResponsesServiceTier(body []byte, model *store.Model) []byte {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil || root == nil {
		return body
	}
	if !applyConfiguredResponsesServiceTierRoot(root, model) {
		return body
	}
	encoded, err := json.Marshal(root)
	if err != nil {
		return body
	}
	return encoded
}

func applyConfiguredResponsesServiceTierRoot(root map[string]json.RawMessage, model *store.Model) bool {
	if root == nil || model == nil || !strings.EqualFold(strings.TrimSpace(model.Provider), "openai") || strings.ToLower(strings.TrimSpace(model.ServiceTier)) != "fast" {
		return false
	}
	if raw, ok := root["service_tier"]; ok {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			var tier string
			if json.Unmarshal(trimmed, &tier) != nil || !strings.EqualFold(strings.TrimSpace(tier), "default") {
				return false
			}
		}
	}
	root["service_tier"] = json.RawMessage(`"priority"`)
	return true
}
