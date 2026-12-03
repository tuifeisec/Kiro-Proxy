package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"kiro-proxy/converter"
	"kiro-proxy/router"
	"kiro-proxy/store"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	json "github.com/goccy/go-json"
)

// ForwardRawResponses forwards a native OpenAI Responses request for a fixed
// Auto target or an explicitly selected local model/group. Native Responses
// keeps its protocol; explicitly configured Chat Completions is adapted at the
// upstream boundary.
func (f *Forwarder) ForwardRawResponses(req *http.Request, pre *Preflight, route *router.Route, logger *TrafficLogger) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("raw Responses request is nil")
	}
	if pre == nil {
		return nil, fmt.Errorf("raw Responses preflight is nil")
	}
	if route == nil || route.Model == nil && route.Group == nil {
		return nil, fmt.Errorf("raw Responses route has no selected model")
	}
	if (strings.EqualFold(pre.SourceModel, "auto") || route.AutoMode != "") && route.AutoMode != store.AutoRoutingModeStageFixed && route.AutoMode != store.AutoRoutingModeDutyFixed {
		return nil, fmt.Errorf("raw Responses requires a fixed Auto route")
	}
	bindAutoReasoningEffort(pre, route, nil)
	if req.Method != http.MethodPost {
		return nil, fmt.Errorf("raw Responses requires POST")
	}
	if pre.Protocol == "kiro-runtime-responses" {
		req = req.WithContext(context.WithValue(req.Context(), kiroRawContextUsageRequestKey{}, true))
	}
	if route.Group != nil {
		// Keep the caller's protocol intact, including direct callers using openai.
		rawPre := *pre
		rawPre.Protocol = "kiro-runtime-responses"
		if rawPre.Body == nil && req.Body != nil {
			var err error
			rawPre.Body, err = io.ReadAll(req.Body)
			if err != nil {
				return nil, fmt.Errorf("read raw Responses request body: %w", err)
			}
		}
		if rawPre.usage == nil {
			requestPath := ""
			if req.URL != nil {
				requestPath = req.URL.Path
			}
			rawPre.usage = newRequestUsageRecorder(f.db, pre.StartTime, nil, requestPath, pre.Protocol)
			rawPre.usage.setRoute(route)
		}
		return f.forwardModelGroup(req, &rawPre, route, logger)
	}
	model := route.Model
	provider := strings.ToLower(strings.TrimSpace(model.Provider))
	if provider != "openai" && provider != "anthropic" {
		return nil, fmt.Errorf("raw Responses only supports provider openai or anthropic; got %q", model.Provider)
	}

	upstreamURL, err := rawResponsesCandidateURL(model)
	if err != nil {
		return nil, fmt.Errorf("resolve raw Responses upstream URL: %w", err)
	}

	body := pre.Body
	if body == nil && req.Body != nil {
		body, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, fmt.Errorf("read raw Responses request body: %w", err)
		}
	}
	var upstreamBody []byte
	var conversionDuration time.Duration
	if strings.EqualFold(strings.TrimSpace(model.Provider), "anthropic") {
		upstreamBody, conversionDuration, err = f.prepareRawResponsesAnthropicBodyMeasured(body, pre, model)
	} else {
		upstreamBody, conversionDuration, err = f.prepareRawResponsesUpstreamBodyMeasured(body, pre, model)
	}
	if err != nil {
		if pre.usage != nil {
			pre.usage.addConversionDuration(conversionDuration)
		}
		return nil, err
	}
	logCandidateReasoningEffort(logger, pre, model)

	usage := pre.usage
	if usage == nil {
		requestPath := ""
		if req.URL != nil {
			requestPath = req.URL.Path
		}
		usage = newRequestUsageRecorder(f.db, pre.StartTime, model, requestPath, pre.Protocol)
	}
	usage.addConversionDuration(conversionDuration)
	if pre.usage != nil {
		bindUsageModel(pre, model)
	} else {
		usage.setModel(model)
		bindUsageReasoningEffort(usage, pre, model)
	}
	usage.setRoute(route)
	compatProtocol, err := rawResponsesCompatProtocol(model)
	if err != nil {
		return nil, fmt.Errorf("resolve raw Responses upstream protocol: %w", err)
	}
	compat := newCompatSession(f.caps, model, compatProtocol, upstreamURL, logger, usage)
	upstreamBody, err = compat.applyLearned(upstreamBody)
	if err != nil {
		return nil, err
	}
	limit := 0
	if route.CandidateLimits != nil {
		limit = route.CandidateLimits[model.ID]
	}
	lease, acquired := f.load.acquire(model.ID, limit)
	if !acquired {
		return nil, fmt.Errorf("model %s has reached its concurrency limit", statsModelID(model))
	}

	sessionID := ""
	if pre.Conv != nil {
		sessionID = pre.Conv.ConversationID
	} else if pre.ConversationID != "" {
		sessionID = pre.ConversationID
	}
	sendStarted := time.Now()
	manualNative := pre.Protocol == "kiro-runtime-responses" && route.AutoMode == "" && compatProtocol == compatProtocolResponses
	allowCapacityRetry := manualNative
	resp, err := f.sendRawResponsesWithRetryBudget(req.Context(), upstreamURL, upstreamBody, model, logger, sessionID, usage, singleModelFirstByteTimeout, &allowCapacityRetry)
	if err == nil {
		resp, err = compat.retry(resp, upstreamBody, compatSender{
			deferLearning: manualNative,
			send: func(updated []byte) (*http.Response, error) {
				budget, _ := remainingProtocolRetryBudget(singleModelFirstByteTimeout, sendStarted)
				return f.sendRawResponsesWithRetryBudget(req.Context(), upstreamURL, updated, model, logger, sessionID, usage, budget, &allowCapacityRetry)
			},
			budget: func() bool {
				_, available := remainingProtocolRetryBudget(singleModelFirstByteTimeout, sendStarted)
				return available
			},
		})
	}
	if err != nil {
		lease.release()
		safeErr := redactRawResponsesEndpointError(err, upstreamURL)
		usage.finish(http.StatusBadGateway, localCompatUsage{}, safeErr.Error())
		return nil, safeErr
	}
	if resp == nil {
		lease.release()
		usage.finish(http.StatusBadGateway, localCompatUsage{}, "raw Responses upstream returned no response")
		return nil, fmt.Errorf("raw Responses upstream returned no response")
	}
	var onOutcome func(converter.StreamOutcome)
	if manualNative && len(compat.pending) > 0 {
		onOutcome = func(outcome converter.StreamOutcome) {
			if outcome == converter.StreamOutcomeCompleted {
				compat.commit()
			}
		}
	}
	return f.finalizeRawResponses(req.Context(), resp, usage, model, upstreamURL, lease, onOutcome, f.contentLatencyHook(usage, model, singleModelFirstByteTimeout))
}

func rawResponsesCandidateURL(model *store.Model) (string, error) {
	endpoint, _, err := rawResponsesUpstreamURL(model)
	return endpoint, err
}

func prepareRawResponsesUpstreamBody(body []byte, pre *Preflight, model *store.Model) ([]byte, error) {
	root, err := prepareRawResponsesRoot(body, pre, model)
	if err != nil {
		return nil, err
	}
	prepared, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("encode raw Responses body: %w", err)
	}
	_, chat, err := rawResponsesUpstreamURL(model)
	if err != nil {
		return nil, err
	}
	if !chat && strings.EqualFold(strings.TrimSpace(model.Provider), "openai") && !rawResponsesCompatibilityCandidate(root) {
		return prepared, nil
	}
	// Preserve the prepared body's encoding validation and canonical raw values
	// before sharing its root with normalization and the optional Chat mapping.
	root = nil
	if err := json.Unmarshal(prepared, &root); err != nil {
		return nil, fmt.Errorf("parse prepared raw Responses JSON: %w", err)
	}
	changed, err := normalizeRawResponsesToolParametersRoot(root, chat)
	if err != nil {
		return nil, err
	}
	if chat {
		return prepareRawResponsesChatRoot(root, model)
	}
	if strings.EqualFold(strings.TrimSpace(model.Provider), "openai") {
		stripped, err := stripProxyReasoningItemsRoot(root, model.ModelID)
		if err != nil {
			return nil, err
		}
		changed = changed || stripped
	}
	if !changed {
		return prepared, nil
	}
	encoded, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("encode normalized raw Responses body: %w", err)
	}
	return encoded, nil
}

func rawResponsesCompatibilityCandidate(root map[string]json.RawMessage) bool {
	tools, input := root["tools"], root["input"]
	// shortcut: Unicode escapes in these fields use the full parse, until a
	// field-level canonical scan can prove they have no rewrite candidates.
	return bytes.Contains(tools, []byte(`\u`)) || bytes.Contains(tools, []byte(`"run_workflow"`)) ||
		bytes.Contains(input, []byte(`\u`)) || bytes.Contains(input, reasoningItemMarker)
}

// The clock is an instance dependency fixed before forwarding starts. Both raw
// entry points stop timing before usage setup or any upstream request.
func (f *Forwarder) prepareRawResponsesUpstreamBodyMeasured(body []byte, pre *Preflight, model *store.Model) ([]byte, time.Duration, error) {
	now := time.Now
	if f != nil && f.rawPreparationNow != nil {
		now = f.rawPreparationNow
	}
	started := now()
	prepared, err := prepareRawResponsesUpstreamBody(body, pre, model)
	return prepared, now().Sub(started), err
}

// normalizeRawResponsesToolParameters applies the selected endpoint's schema
// compatibility rule while keeping every untouched tool and field raw.
func normalizeRawResponsesToolParameters(body []byte, chat bool) ([]byte, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, fmt.Errorf("parse prepared raw Responses JSON: %w", err)
	}
	if root == nil {
		return body, nil
	}
	changed, err := normalizeRawResponsesToolParametersRoot(root, chat)
	if err != nil {
		return nil, err
	}
	if !changed {
		return body, nil
	}
	encodedBody, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("encode normalized raw Responses body: %w", err)
	}
	return encodedBody, nil
}

func normalizeRawResponsesToolParametersRoot(root map[string]json.RawMessage, chat bool) (bool, error) {
	rawTools, exists := root["tools"]
	if !exists || len(rawTools) == 0 {
		return false, nil
	}
	if encoded, changed, ok := rawResponsesToolCacheGet(rawTools, chat); ok {
		if changed {
			root["tools"] = append(json.RawMessage(nil), encoded...)
		}
		return changed, nil
	}
	var tools []json.RawMessage
	if err := json.Unmarshal(rawTools, &tools); err != nil || tools == nil {
		return false, nil
	}
	normalized := make([]json.RawMessage, len(tools))
	changed := false
	for i, rawTool := range tools {
		if !chat && !bytes.Contains(rawTool, []byte(`run_workflow`)) && !bytes.Contains(rawTool, []byte(`\u`)) {
			normalized[i] = rawTool
			continue
		}
		var tool map[string]json.RawMessage
		if err := json.Unmarshal(rawTool, &tool); err != nil || tool == nil {
			normalized[i] = rawTool
			continue
		}
		var typ string
		if json.Unmarshal(tool["type"], &typ) != nil || typ != "function" {
			normalized[i] = rawTool
			continue
		}
		definition := tool
		nestedFunctionRaw, nestedFunction := tool["function"]
		if nestedFunction {
			var function map[string]json.RawMessage
			if err := json.Unmarshal(nestedFunctionRaw, &function); err != nil || function == nil {
				normalized[i] = rawTool
				continue
			}
			definition = function
		}
		var name string
		if json.Unmarshal(definition["name"], &name) != nil {
			normalized[i] = rawTool
			continue
		}
		parameters, exists := definition["parameters"]
		if !exists {
			normalized[i] = rawTool
			continue
		}
		var updated json.RawMessage
		var modified bool
		if chat {
			updated, modified = converter.NormalizeOpenAIChatToolParameters(name, parameters)
		} else {
			updated, modified = converter.NormalizeOpenAIResponsesToolParameters(name, parameters)
		}
		if !modified {
			normalized[i] = rawTool
			continue
		}
		if nestedFunction {
			definition["parameters"] = updated
			encodedFunction, err := json.Marshal(definition)
			if err != nil {
				return false, fmt.Errorf("encode normalized raw Responses function: %w", err)
			}
			tool["function"] = encodedFunction
		} else {
			tool["parameters"] = updated
		}
		encodedTool, err := json.Marshal(tool)
		if err != nil {
			return false, fmt.Errorf("encode normalized raw Responses tool: %w", err)
		}
		normalized[i] = encodedTool
		changed = true
	}
	if !changed {
		rawResponsesToolCachePut(rawTools, nil, chat, false)
		return false, nil
	}
	encodedTools, err := json.Marshal(normalized)
	if err != nil {
		return false, fmt.Errorf("encode normalized raw Responses tools: %w", err)
	}
	rawResponsesToolCachePut(rawTools, encodedTools, chat, true)
	root["tools"] = encodedTools
	return true, nil
}

// A group candidate sends once, plus at most one format-compat retry per kind;
// the shared scheduler owns member/status failover and its outer header deadline.
func (f *Forwarder) sendRawGroupCandidate(ctx context.Context, endpoint string, body []byte, model *store.Model, logger *TrafficLogger, sessionID string, usage *requestUsageRecorder) (*http.Response, error) {
	protocol, err := rawResponsesCompatProtocol(model)
	if err != nil {
		return nil, err
	}
	compat := newCompatSession(f.caps, model, protocol, endpoint, logger, usage)
	body, err = compat.applyLearned(body)
	if err != nil {
		return nil, err
	}
	resp, err := f.sendRawGroupCandidateOnce(ctx, endpoint, body, model, logger, sessionID, usage)
	if err != nil {
		return nil, err
	}
	return compat.retry(resp, body, compatSender{send: func(updated []byte) (*http.Response, error) {
		return f.sendRawGroupCandidateOnce(ctx, endpoint, updated, model, logger, sessionID, usage)
	}})
}

func (f *Forwarder) sendRawGroupCandidateOnce(ctx context.Context, endpoint string, body []byte, model *store.Model, logger *TrafficLogger, sessionID string, usage *requestUsageRecorder) (*http.Response, error) {
	operation := newUpstreamRequestOperation()
	attempt := &upstreamAttemptState{}
	var identity *upstreamUserAgentTrace
	if logger != nil {
		ctx, identity = withUpstreamUserAgentTrace(ctx)
	}
	resp, err := f.doRequestWithOperation(ctx, endpoint, body, model, sessionID, operation, attempt, usage)
	safeErr := redactRawResponsesEndpointError(err, endpoint)
	if identity != nil {
		identity.log(logger, model, endpoint, operationRequestID(operation), 1, resp, safeErr)
	}
	return resp, safeErr
}

func (f *Forwarder) finalizeRawResponses(ctx context.Context, resp *http.Response, usage *requestUsageRecorder, model *store.Model, endpoint string, lease *modelLease, onOutcome func(converter.StreamOutcome), contentHook func(time.Time, string)) (*http.Response, error) {
	_, chat, err := rawResponsesUpstreamURL(model)
	if err == nil {
		if strings.EqualFold(strings.TrimSpace(model.Provider), "anthropic") {
			if resp.Body != nil && resp.StatusCode < http.StatusBadRequest && isSSEResponse(resp) {
				usage.acceptRawAnthropicEventAtEOF(resp)
			}
			resp, err = adaptRawAnthropicResponse(ctx, resp)
		} else if chat {
			var adapted *http.Response
			adapted, err = adaptRawChatResponse(ctx, resp)
			if err == nil {
				resp = adapted
			}
		}
	}
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		usage.finish(http.StatusBadGateway, localCompatUsage{}, err.Error())
		f.recordRawResponsesStats(model, localCompatUsage{}, http.StatusBadGateway, err.Error(), ctx)
		if lease != nil {
			lease.release()
		}
		if onOutcome != nil {
			onOutcome(converter.StreamOutcomeUpstreamProtocolFailure)
		}
		return nil, err
	}
	if resp.Body == nil {
		usage.finish(resp.StatusCode, localCompatUsage{}, "upstream response has no body")
		f.recordRawResponsesStats(model, localCompatUsage{}, resp.StatusCode, "upstream response has no body", ctx)
		if lease != nil {
			lease.release()
		}
		if onOutcome != nil && resp.StatusCode < http.StatusBadRequest {
			onOutcome(converter.StreamOutcomeMissingTerminal)
		}
		return resp, nil
	}
	wireType := ""
	if ctx != nil && ctx.Value(kiroRawContextUsageRequestKey{}) == true {
		wireType = kiroRawContextUsageType(model, resp)
	}
	if groupBody, ok := resp.Body.(*leasedUpstreamBody); ok && wireType != "" {
		// Buffered rewrites can exhaust the upstream before the client reads the body.
		resp.Body, lease = groupBody.ReadCloser, groupBody.lease
	}
	usage.wrapResponseForModel(resp, model, endpoint, contentHook)
	observed := newRawResponsesUsageBody(resp.Body, usage, resp.StatusCode, isSSEResponse(resp))
	if wireType != "" {
		observed.rewrite = newKiroRawContextUsage(resp, model.ContextWindow, wireType, func(raw []byte) { observed.observeRaw(raw, true) })
	}
	observed.lease = lease
	observed.stats = f.stats
	observed.model = model
	observed.ctx = ctx
	if resp.StatusCode < http.StatusBadRequest {
		observed.onOutcome = onOutcome
	}
	resp.Body = observed
	observed.watchContext(ctx)
	return resp, nil
}

func (f *Forwarder) recordRawResponsesStats(model *store.Model, usage localCompatUsage, status int, errorMessage string, ctx context.Context) {
	if f == nil || f.stats == nil {
		return
	}
	clientCanceled := ctx != nil && ctx.Err() != nil && (errorMessage == "raw Responses body closed before EOF" || errorMessage == context.Canceled.Error() || errorMessage == context.DeadlineExceeded.Error())
	isError := status >= http.StatusBadRequest || errorMessage != "" && !clientCanceled
	credits := store.CalculateCredits(usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheWriteTokens, model)
	modelID := ""
	if model != nil {
		modelID = statsModelID(model)
	}
	f.stats.RecordRequestFullWithCredits(usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheWriteTokens, credits, modelID, isError)
}

type rawResponsesEndpointError struct {
	cause   error
	message string
}

func (e *rawResponsesEndpointError) Error() string { return e.message }
func (e *rawResponsesEndpointError) Unwrap() error { return e.cause }

func redactRawResponsesEndpointError(err error, upstreamURL string) error {
	if err == nil {
		return nil
	}
	parsed, parseErr := url.Parse(upstreamURL)
	if parseErr != nil {
		return err
	}
	original := parsed.String()
	redacted := parsed.Redacted()
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	safeURL := parsed.String()
	message := strings.ReplaceAll(err.Error(), upstreamURL, safeURL)
	message = strings.ReplaceAll(message, original, safeURL)
	message = strings.ReplaceAll(message, redacted, safeURL)
	return &rawResponsesEndpointError{cause: err, message: message}
}

// stripRawWorkflowMetadata removes only fields owned by the local workflow
// bridge. RawMessage keeps every other JSON value, including large numbers,
// byte-for-byte intact when the containing object needs to be re-encoded.
func stripRawWorkflowMetadata(body []byte) ([]byte, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, fmt.Errorf("parse raw Responses JSON: %w", err)
	}
	if root == nil {
		return nil, fmt.Errorf("raw Responses body must be a JSON object")
	}
	metadataRaw, ok := root["metadata"]
	if !ok || bytes.Equal(bytes.TrimSpace(metadataRaw), []byte("null")) {
		return body, nil
	}
	var metadata map[string]json.RawMessage
	if err := json.Unmarshal(metadataRaw, &metadata); err != nil || metadata == nil {
		if err == nil {
			err = fmt.Errorf("metadata must be an object or null")
		}
		return nil, fmt.Errorf("parse raw Responses metadata: %w", err)
	}
	_, hasContinuation := metadata["kiro:proxy_continuation_id"]
	_, hasToolResults := metadata["kiro:proxy_current_tool_results"]
	if !hasContinuation && !hasToolResults {
		return body, nil
	}
	delete(metadata, "kiro:proxy_continuation_id")
	delete(metadata, "kiro:proxy_current_tool_results")
	if len(metadata) == 0 {
		delete(root, "metadata")
	} else {
		encodedMetadata, err := json.Marshal(metadata)
		if err != nil {
			return nil, fmt.Errorf("encode raw Responses metadata: %w", err)
		}
		root["metadata"] = encodedMetadata
	}
	encoded, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("encode raw Responses body: %w", err)
	}
	return encoded, nil
}

func prepareRawResponsesBody(body []byte, pre *Preflight, model *store.Model) ([]byte, error) {
	root, err := prepareRawResponsesRoot(body, pre, model)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("encode raw Responses body: %w", err)
	}
	return encoded, nil
}

func prepareRawResponsesRoot(body []byte, pre *Preflight, model *store.Model) (map[string]json.RawMessage, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, fmt.Errorf("parse raw Responses JSON: %w", err)
	}
	if root == nil {
		return nil, fmt.Errorf("raw Responses body must be a JSON object")
	}
	for _, key := range []string{"previous_response_id", "conversation"} {
		if value, ok := root[key]; ok && rawJSONNonEmpty(value) {
			return nil, fmt.Errorf("raw Responses %s is not supported", key)
		}
	}

	changed, err := stripRawUpstreamKiroContextRoot(root)
	if err != nil {
		return nil, err
	}
	if changed {
		// The legacy cleanup encoded the whole root before model/effort
		// overrides. Keep that validation boundary, including fields that an
		// override or the Chat mapper will later replace or omit.
		if _, err := json.Marshal(root); err != nil {
			return nil, fmt.Errorf("encode raw Responses body: %w", err)
		}
	}
	modelRaw, err := json.Marshal(model.ModelID)
	if err != nil {
		return nil, fmt.Errorf("encode upstream model: %w", err)
	}
	root["model"] = modelRaw

	if err := applyRawResponsesReasoning(root, pre, model); err != nil {
		return nil, err
	}
	// The raw entry point can adapt a Responses-shaped request to Chat
	// Completions.  FAST policy is a Responses capability; do not synthesize
	// priority for the Chat fallback path. Explicit client fields continue to
	// follow the existing Chat mapping rules.
	applyTier := true
	if model != nil {
		if _, chat, routeErr := rawResponsesUpstreamURL(model); routeErr == nil && chat {
			applyTier = false
		}
	}
	if applyTier {
		applyConfiguredResponsesServiceTierRoot(root, model)
	}
	return root, nil
}

func rawJSONNonEmpty(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte(`""`)) {
		return false
	}
	return true
}

type rawResponsesUsageBody struct {
	io.ReadCloser
	rewrite            *rawResponsesContextUsageBody
	rewritePending     bool
	terminalDelivered  bool
	usage              *requestUsageRecorder
	status             int
	isSSE              bool
	stats              *store.Stats
	model              *store.Model
	ctx                context.Context
	localUsage         localCompatUsage
	pending            []byte
	jsonBody           []byte
	eventType          string
	eventData          []byte
	eventDataTooLarge  bool
	terminal           bool
	failure            bool
	failureInfo        string
	dropping           bool
	sseAfterCR         bool
	lease              *modelLease
	finalized          bool
	closeBeforeEOF     bool
	closeAfterTerminal bool
	mu                 sync.Mutex
	finishOnce         sync.Once
	closeOnce          sync.Once
	closeErr           error
	stopContext        func() bool
	onOutcome          func(converter.StreamOutcome)
}

func newRawResponsesUsageBody(body io.ReadCloser, usage *requestUsageRecorder, status int, isSSE bool) *rawResponsesUsageBody {
	return &rawResponsesUsageBody{ReadCloser: body, usage: usage, status: status, isSSE: isSSE}
}

func (b *rawResponsesUsageBody) watchContext(ctx context.Context) {
	if ctx == nil {
		return
	}
	stop := context.AfterFunc(ctx, func() { _ = b.Close() })
	b.mu.Lock()
	if b.finalized {
		b.mu.Unlock()
		stop()
		return
	}
	b.stopContext = stop
	b.mu.Unlock()
}

func (b *rawResponsesUsageBody) Read(p []byte) (int, error) {
	var n int
	var err error
	if b.rewrite != nil {
		n, err = b.rewrite.Read(p)
		if n > 0 && len(b.rewrite.pending) == 0 {
			b.mu.Lock()
			b.rewritePending = false
			b.terminalDelivered = b.terminal
			b.mu.Unlock()
		}
	} else {
		n, err = b.ReadCloser.Read(p)
		b.observeRaw(p[:n], false)
	}
	if err != nil {
		b.finish(err)
	}
	return n, err
}

func (b *rawResponsesUsageBody) observeRaw(raw []byte, pendingDelivery bool) {
	if len(raw) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finalized {
		return
	}
	b.rewritePending = pendingDelivery
	if b.isSSE {
		b.feedSSELocked(raw)
	} else {
		remaining := min(len(raw), localCompatBodyLimit-len(b.jsonBody))
		b.jsonBody = append(b.jsonBody, raw[:remaining]...)
	}
}

func (b *rawResponsesUsageBody) Close() error {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		if !b.finalized {
			if b.isSSE {
				b.finishSSELocked()
			}
			if b.terminal && !b.failure && (!b.rewritePending || b.terminalDelivered) {
				b.closeAfterTerminal = true
			} else {
				b.closeBeforeEOF = true
			}
		}
		b.mu.Unlock()
		b.closeErr = b.ReadCloser.Close()
		// goproxy can close a response body after a downstream write failure and
		// before it cancels the request context. Treat that close as a client
		// cancellation unless a terminal event was already observed.
		b.finish(nil)
	})
	return b.closeErr
}

func (b *rawResponsesUsageBody) feedSSELocked(data []byte) {
	for len(data) > 0 {
		if b.sseAfterCR {
			b.sseAfterCR = false
			if data[0] == '\n' {
				data = data[1:]
				continue
			}
		}
		newline := bytes.IndexAny(data, "\r\n")
		if newline >= 0 {
			if !b.dropping && len(b.pending)+newline <= localCompatBodyLimit {
				b.pending = append(b.pending, data[:newline]...)
				b.consumeSSELineLocked(b.pending)
			} else {
				b.eventDataTooLarge = true
			}
			b.dropping = false
			b.pending = nil
			b.sseAfterCR = data[newline] == '\r'
			data = data[newline+1:]
			continue
		}
		if b.dropping {
			return
		}
		if len(b.pending)+len(data) > localCompatBodyLimit {
			b.pending = nil
			b.dropping = true
			b.eventDataTooLarge = true
			return
		}
		b.pending = append(b.pending, data...)
		return
	}
}

func (b *rawResponsesUsageBody) consumeSSELineLocked(line []byte) {
	if len(line) == 0 {
		b.consumeSSEEventLocked()
		return
	}
	line = bytes.TrimSpace(line)
	if bytes.HasPrefix(line, []byte("event:")) {
		b.eventType = strings.TrimSpace(string(bytes.TrimPrefix(line, []byte("event:"))))
		return
	}
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok || b.eventDataTooLarge {
		return
	}
	data = bytes.TrimSpace(data)
	if len(b.eventData) == 0 {
		b.eventData = data
		return
	}
	if len(b.eventData)+len(data)+1 > localCompatBodyLimit {
		b.eventData = nil
		b.eventDataTooLarge = true
		return
	}
	b.eventData = append(b.eventData, '\n')
	b.eventData = append(b.eventData, data...)
}

func (b *rawResponsesUsageBody) consumeSSEEventLocked() {
	data, eventType, tooLarge := b.eventData, b.eventType, b.eventDataTooLarge
	b.eventData, b.eventType, b.eventDataTooLarge = nil, "", false
	if tooLarge {
		return
	}
	if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		return
	}
	terminal, failure, detail := observeRawResponsesTerminal(eventType, data, &b.localUsage, b.failure)
	b.terminal = b.terminal || terminal
	if failure {
		b.failure = true
		if b.failureInfo == "" {
			b.failureInfo = detail
		}
	}
}

func (b *rawResponsesUsageBody) finishSSELocked() {
	if len(b.pending) > 0 && !b.dropping {
		b.consumeSSELineLocked(b.pending)
		b.pending = nil
	}
	b.consumeSSEEventLocked()
}

func (b *rawResponsesUsageBody) finishJSONLocked() {
	b.terminal, b.failure, b.failureInfo = observeRawResponsesTerminal("", b.jsonBody, &b.localUsage, false)
}

func (b *rawResponsesUsageBody) finish(readErr error) {
	b.finishOnce.Do(func() {
		b.mu.Lock()
		b.finalized = true
		if b.isSSE {
			b.finishSSELocked()
		} else {
			b.finishJSONLocked()
		}
		errorMessage := ""
		if readErr == io.EOF {
			if !b.terminal && (b.isSSE || b.onOutcome != nil && b.status < http.StatusBadRequest) {
				errorMessage = "raw Responses stream ended without a terminal event"
			}
		} else if readErr != nil {
			errorMessage = readErr.Error()
		}
		usage := b.localUsage
		observedFailure := b.failure
		closeBeforeEOF := b.closeBeforeEOF
		closeAfterTerminal := b.closeAfterTerminal
		ctxErr := error(nil)
		if b.ctx != nil {
			ctxErr = b.ctx.Err()
		}
		clientCanceled := false
		switch {
		case observedFailure:
			errorMessage = b.failureInfo
		case closeAfterTerminal && errorMessage == "":
			// A downstream close after response.completed is a complete response;
			// do not turn it into a transport error when the proxy has not seen EOF.
			errorMessage = ""
		case ctxErr != nil:
			errorMessage = ctxErr.Error()
			clientCanceled = true
		case errorMessage == "" && closeBeforeEOF:
			errorMessage = context.Canceled.Error()
			clientCanceled = true
		}
		stopContext := b.stopContext
		b.stopContext = nil
		b.mu.Unlock()
		if stopContext != nil {
			stopContext()
		}
		if b.onOutcome != nil {
			outcome := converter.StreamOutcomeCompleted
			switch {
			case observedFailure || b.status >= http.StatusBadRequest:
				outcome = converter.StreamOutcomeUpstreamProtocolFailure
			case clientCanceled:
				outcome = converter.StreamOutcomeClientCanceled
			case errorMessage == "raw Responses stream ended without a terminal event":
				outcome = converter.StreamOutcomeMissingTerminal
			case errorMessage != "":
				outcome = converter.StreamOutcomeReadFailure
			}
			b.onOutcome(outcome)
		}
		if b.usage != nil {
			b.usage.finish(b.status, usage, errorMessage)
		}
		if b.stats != nil {
			isError := b.status >= http.StatusBadRequest || errorMessage != "" && !clientCanceled
			credits := store.CalculateCredits(usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheWriteTokens, b.model)
			modelID := ""
			if b.model != nil {
				modelID = statsModelID(b.model)
			}
			b.stats.RecordRequestFullWithCredits(usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheWriteTokens, credits, modelID, isError)
		}
		if b.lease != nil {
			b.lease.release()
		}
	})
}
