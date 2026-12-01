package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"kiro-proxy/converter"
	"kiro-proxy/store"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

type conversationCapture struct {
	mu     sync.Mutex
	bodies [][]byte
}

func installConversationCaptureUpstream(t *testing.T, env *autoStageIntegrationEnv) *conversationCapture {
	t.Helper()
	capture := &conversationCapture{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			http.Error(w, "read request", http.StatusBadRequest)
			return
		}
		capture.mu.Lock()
		capture.bodies = append(capture.bodies, append([]byte(nil), body...))
		capture.mu.Unlock()
		var metadata struct {
			Model              string `json:"model"`
			PromptCacheKey     string `json:"prompt_cache_key"`
			PreviousResponseID string `json:"previous_response_id"`
		}
		if err := json.Unmarshal(body, &metadata); err != nil {
			http.Error(w, "decode request", http.StatusBadRequest)
			return
		}
		env.requests <- autoStageUpstreamObservation{Path: req.URL.Path, Model: metadata.Model,
			PromptCacheKey: metadata.PromptCacheKey, PreviousResponseID: metadata.PreviousResponseID,
			WorkflowHeaderValues: append([]string(nil), req.Header.Values(converter.WorkflowStageHeader)...)}
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(req.URL.Path, "/responses") {
			_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"capture-response\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)
	for _, model := range env.models {
		model.BaseURL = upstream.URL
		if err := env.db.UpdateModel(model); err != nil {
			t.Fatal(err)
		}
	}
	env.server.router.Reload()
	return capture
}

func capturedBody(t *testing.T, capture *conversationCapture, index int) map[string]json.RawMessage {
	t.Helper()
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if index >= len(capture.bodies) {
		t.Fatalf("captured %d bodies, need index %d", len(capture.bodies), index)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(capture.bodies[index], &root); err != nil {
		t.Fatalf("captured body is invalid JSON: %v", err)
	}
	return root
}

func rawConversationTaskRequest(t *testing.T, conversation, content string, inputBlocks bool, continuation string, toolTail bool) *http.Request {
	t.Helper()
	var user string
	if inputBlocks {
		user = fmt.Sprintf(`{"type":"message","role":"user","content":[{"type":"input_text","text":%q},{"type":"input_image","image_url":"https://example.invalid/a.png"}]}`, content)
	} else {
		user = fmt.Sprintf(`{"type":"message","role":"user","content":%q}`, content)
	}
	input := user
	if toolTail {
		input += `,{"type":"function_call_output","call_id":"call-1","output":"done"}`
	}
	metadata := fmt.Sprintf(`{"kiro:conversation_id":%q,"kiro:agent_mode":"vibe","kiro:agent_continuation_id":%q}`, conversation, continuation)
	body := fmt.Sprintf(`{"model":"auto","stream":true,"instructions":"stable policy","prompt_cache_key":"client-stable","input":[%s],"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],"metadata":%s}`, input, metadata)
	return httptest.NewRequest(http.MethodPost, "http://runtime.us-east-1.kiro.dev/v1/responses", strings.NewReader(body))
}

func setConversationTaskDutyConfig(t *testing.T, env *autoStageIntegrationEnv) {
	t.Helper()
	config := store.AutoRoutingConfig{
		Version: store.AutoRoutingVersion, Mode: store.AutoRoutingModeDutyFixed,
		Layout: store.AutoRoutingLayoutStandard, Enabled: true, DefaultModelID: "default",
		DutyModels: map[string]store.AutoDutyTarget{},
	}
	for _, duty := range store.AutoDutyNames(config.Layout) {
		config.DutyModels[duty] = store.AutoDutyTarget{ModelID: "default"}
	}
	config.DutyModels["code_review"] = store.AutoDutyTarget{ModelID: "manual", ReasoningEffort: "high"}
	config.DutyModels["implementation"] = store.AutoDutyTarget{ModelID: "implement", ReasoningEffort: "high"}
	setAutoStageIntegrationConfig(t, env.db, config)
	env.server.router.Reload()
}

func TestRawAutoConversationTaskSelectsConfiguredDutyWithoutChangingCacheIdentity(t *testing.T) {
	oldMode := GetProxyMode()
	SetProxyMode(ModeForward)
	t.Cleanup(func() { SetProxyMode(oldMode) })
	env := newAutoStageIntegrationEnv(t)
	for _, model := range env.models {
		model.ImageInputMode = store.ImageInputSupported
		if err := env.db.UpdateModel(model); err != nil {
			t.Fatal(err)
		}
	}
	setConversationTaskDutyConfig(t, env)
	rawStageProxy(t, env, nil)

	cases := []struct {
		name, content, wantModel, wantDuty string
		blocks                             bool
	}{
		{name: "review text", content: "请审查这段 diff", wantModel: "upstream-manual", wantDuty: "code_review"},
		{name: "implementation blocks", content: "实现这个功能", wantModel: "upstream-implement", wantDuty: "implementation", blocks: true},
		{name: "unknown defaults", content: "继续", wantModel: "upstream-default", wantDuty: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := serveRawStage(t, env, rawConversationTaskRequest(t, "conv-task-"+tc.name, tc.content, tc.blocks, "", false))
			if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), "response.completed") {
				t.Fatalf("raw response = %d %s", resp.Code, resp.Body.String())
			}
			observation := <-env.requests
			if observation.Model != tc.wantModel || observation.PromptCacheKey != "client-stable" || len(observation.WorkflowHeaderValues) != 0 {
				t.Fatalf("outbound route = %+v, want model=%s cache key preserved", observation, tc.wantModel)
			}
			if tc.wantDuty != "" {
				observations := env.server.router.GetAutoObservations()
				found := false
				for _, item := range observations {
					if item.ConversationID == "conv-task-"+tc.name && item.SelectedDuty == tc.wantDuty && item.SelectionSource == "conversation_task" {
						found = true
					}
				}
				if !found {
					raw, _ := json.Marshal(observations)
					t.Fatalf("missing conversation task observation %s: %s", tc.wantDuty, raw)
				}
			}
		})
	}
}

func TestRawAutoConversationTaskKeepsSelectionForUnbridgedToolTail(t *testing.T) {
	oldMode := GetProxyMode()
	SetProxyMode(ModeForward)
	t.Cleanup(func() { SetProxyMode(oldMode) })
	env := newAutoStageIntegrationEnv(t)
	for _, model := range env.models {
		model.ImageInputMode = store.ImageInputSupported
		if err := env.db.UpdateModel(model); err != nil {
			t.Fatal(err)
		}
	}
	setConversationTaskDutyConfig(t, env)
	rawStageProxy(t, env, nil)

	first := serveRawStage(t, env, rawConversationTaskRequest(t, "conv-tool-lock", "审查这段 diff", false, "", false))
	if first.Code != http.StatusOK {
		t.Fatalf("first response = %d %s", first.Code, first.Body.String())
	}
	if got := <-env.requests; got.Model != "upstream-manual" {
		t.Fatalf("first model = %s, want upstream-manual", got.Model)
	}
	second := serveRawStage(t, env, rawConversationTaskRequest(t, "conv-tool-lock", "", false, "", true))
	if second.Code != http.StatusOK {
		t.Fatalf("tool response = %d %s", second.Code, second.Body.String())
	}
	if got := <-env.requests; got.Model != "upstream-manual" {
		t.Fatalf("tool continuation model = %s, want locked upstream-manual", got.Model)
	}
	third := serveRawStage(t, env, rawConversationTaskRequest(t, "conv-tool-lock", "继续", false, "", false))
	if third.Code != http.StatusOK {
		t.Fatalf("follow-up response = %d %s", third.Code, third.Body.String())
	}
	if got := <-env.requests; got.Model != "upstream-manual" {
		t.Fatalf("follow-up model = %s, want locked upstream-manual", got.Model)
	}
}

func TestRawAutoManualModelRemainsOutsideConversationTaskSelection(t *testing.T) {
	oldMode := GetProxyMode()
	SetProxyMode(ModeForward)
	t.Cleanup(func() { SetProxyMode(oldMode) })
	env := newAutoStageIntegrationEnv(t)
	setConversationTaskDutyConfig(t, env)
	rawStageProxy(t, env, nil)

	request := rawConversationTaskRequest(t, "conv-manual", "审查这段 diff", false, "", false)
	body, err := io.ReadAll(request.Body)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]interface{}
	if err := json.Unmarshal(body, &root); err != nil {
		t.Fatal(err)
	}
	root["model"] = "manual"
	body, err = json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	request.Body = io.NopCloser(bytes.NewReader(body))
	response := serveRawStage(t, env, request)
	if response.Code != http.StatusOK {
		t.Fatalf("manual response = %d %s", response.Code, response.Body.String())
	}
	if got := <-env.requests; got.Model != "upstream-manual" {
		t.Fatalf("manual model was changed by task classifier: %s", got.Model)
	}
}

func TestRawAutoExplicitWorkflowAndNativeContinuationTakePrecedence(t *testing.T) {
	oldMode := GetProxyMode()
	SetProxyMode(ModeForward)
	t.Cleanup(func() { SetProxyMode(oldMode) })
	env := newAutoStageIntegrationEnv(t)
	setConversationTaskDutyConfig(t, env)
	rawStageProxy(t, env, nil)

	request := rawConversationTaskRequest(t, "conv-workflow", "审查这段 diff", false, "workflow-cont", false)
	request.Header.Set(converter.WorkflowStageHeader, `{"version":2,"workflowId":"wf-test","conversationId":"conv-workflow","agentMode":"vibe","agentContinuationId":"workflow-cont","nodeId":"node-1","definitionId":"def-1","definitionRevision":"1","nodePath":"root/node-1","taskType":"implementation","executionId":"exec-1"}`)
	response := serveRawStage(t, env, request)
	if response.Code != http.StatusOK {
		t.Fatalf("workflow response = %d %s", response.Code, response.Body.String())
	}
	if got := <-env.requests; got.Model != "upstream-implement" {
		t.Fatalf("explicit workflow ignored, got %s", got.Model)
	}
	response = serveRawStage(t, env, rawConversationTaskRequest(t, "conv-workflow", "审查这段 diff", false, "workflow-cont", false))
	if response.Code != http.StatusOK {
		t.Fatalf("continuation response = %d %s", response.Code, response.Body.String())
	}
	if got := <-env.requests; got.Model != "upstream-implement" {
		t.Fatalf("native continuation changed model, got %s", got.Model)
	}
}

func TestRawAutoConversationTaskPreservesForwardedCacheFields(t *testing.T) {
	oldMode := GetProxyMode()
	SetProxyMode(ModeForward)
	t.Cleanup(func() { SetProxyMode(oldMode) })
	env := newAutoStageIntegrationEnv(t)
	model := env.models["shared-responses"]
	model.ImageInputMode = store.ImageInputSupported
	if err := env.db.UpdateModel(model); err != nil {
		t.Fatal(err)
	}
	setConversationTaskDutyConfig(t, env)
	configRaw, err := env.db.GetSetting(store.AutoRoutingSetting)
	if err != nil {
		t.Fatal(err)
	}
	config, err := store.ParseAutoRoutingConfig(configRaw)
	if err != nil {
		t.Fatal(err)
	}
	config.DutyModels["code_review"] = store.AutoDutyTarget{ModelID: "shared-responses", ReasoningEffort: "high"}
	setAutoStageIntegrationConfig(t, env.db, config)
	bodies := installConversationCaptureUpstream(t, env)
	rawStageProxy(t, env, nil)

	request := rawConversationTaskRequest(t, "conv-cache", "审查这段 diff", true, "", false)
	requestBody, err := io.ReadAll(request.Body)
	if err != nil {
		t.Fatal(err)
	}
	request.Body = io.NopCloser(bytes.NewReader(requestBody))
	response := serveRawStage(t, env, request)
	if response.Code != http.StatusOK {
		t.Fatalf("auto response = %d %s", response.Code, response.Body.String())
	}
	if got := <-env.requests; got.Model != "upstream-shared-responses" || got.PromptCacheKey != "client-stable" {
		t.Fatalf("unexpected auto outbound route: %+v", got)
	}
	var original map[string]json.RawMessage
	if err := json.Unmarshal(requestBody, &original); err != nil {
		t.Fatal(err)
	}
	autoBody := capturedBody(t, bodies, 0)
	for _, key := range []string{"instructions", "input", "tools", "prompt_cache_key"} {
		var before, after interface{}
		if err := json.Unmarshal(original[key], &before); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(autoBody[key], &after); err != nil {
			t.Fatalf("outbound %s missing or invalid: %v", key, err)
		}
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("outbound %s changed: before=%s after=%s", key, original[key], autoBody[key])
		}
	}
	// A manual request to the same model carries identical provider-visible
	// cache fields; task classification must stay local.
	original["model"] = json.RawMessage(`"shared-responses"`)
	manualBody, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	manual := httptest.NewRequest(http.MethodPost, "http://runtime.us-east-1.kiro.dev/v1/responses", bytes.NewReader(manualBody))
	response = serveRawStage(t, env, manual)
	if response.Code != http.StatusOK {
		t.Fatalf("manual response = %d %s", response.Code, response.Body.String())
	}
	<-env.requests
	manualOutbound := capturedBody(t, bodies, 1)
	for _, key := range []string{"instructions", "input", "tools", "prompt_cache_key"} {
		var autoValue, manualValue interface{}
		if json.Unmarshal(autoBody[key], &autoValue) != nil || json.Unmarshal(manualOutbound[key], &manualValue) != nil || !reflect.DeepEqual(autoValue, manualValue) {
			t.Fatalf("auto and manual outbound %s differ: auto=%s manual=%s", key, autoBody[key], manualOutbound[key])
		}
	}
}

func TestLegacyAutoConversationTaskSelectsConfiguredDuty(t *testing.T) {
	oldMode := GetProxyMode()
	SetProxyMode(ModeForward)
	t.Cleanup(func() { SetProxyMode(oldMode) })
	env := newAutoStageIntegrationEnv(t)
	setConversationTaskDutyConfig(t, env)
	rawStageProxy(t, env, nil)

	request := autoStageIntegrationRequest(t, "auto", "conv-legacy-task", "审查这段代码", nil, false)
	request.URL.Host = "runtime.us-east-1.kiro.dev"
	request.Host = request.URL.Host
	response := serveRawStage(t, env, request)
	if response.Code != http.StatusOK {
		t.Fatalf("legacy response = %d %s", response.Code, response.Body.String())
	}
	if got := <-env.requests; got.Model != "upstream-manual" {
		t.Fatalf("legacy conversation task model = %s, want upstream-manual", got.Model)
	}
}
