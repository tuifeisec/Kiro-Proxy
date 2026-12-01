package converter

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func rawResponsesRoutingBody(model, currentToolResults, input string, extras string) []byte {
	metadata := `{"kiro:conversation_id":"conv-raw","kiro:agent_mode":" vibe ","kiro:proxy_continuation_id":" branch-1 ","kiro:proxy_current_tool_results":` + currentToolResults + `}`
	return rawResponsesRoutingBodyWithMetadata(model, input, metadata, extras)
}

func rawResponsesRoutingBodyWithMetadata(model, input, metadata, extras string) []byte {
	modelJSON, _ := json.Marshal(model)
	return []byte(`{"model":` + string(modelJSON) + `,"input":` + input + `,"metadata":` + metadata + extras + `}`)
}

func TestParseKiroRawResponsesRoutingExtractsBoundMetadata(t *testing.T) {
	body := rawResponsesRoutingBody("auto", "1", `[{"type":"function_call_output","call_id":"call-1","output":"ok"}]`, `,"reasoning":{"effort":" HIGH "}`)
	before := append([]byte(nil), body...)
	conv, err := ParseKiroRawResponsesRouting(body)
	if err != nil {
		t.Fatalf("ParseKiroRawResponsesRouting: %v", err)
	}
	if conv.ModelID != "auto" || conv.ConversationID != "conv-raw" || conv.AgentMode != "vibe" || conv.AgentContinuationID != "branch-1" {
		t.Fatalf("routing metadata = %+v", conv)
	}
	if conv.ContinuationStateKey != buildContinuationStateKey("conv-raw", "vibe", "branch-1") || conv.PromptAffinityKey != "conv-raw" {
		t.Fatalf("conversation identity was not derived using existing rules: %+v", conv)
	}
	if conv.CurrentToolContinuation == nil || !*conv.CurrentToolContinuation || len(conv.CurrentToolResults) != 0 {
		t.Fatalf("raw current-tool marker/results = %v/%+v", conv.CurrentToolContinuation, conv.CurrentToolResults)
	}
	if conv.ReasoningEffort != "high" || conv.RawResponsesHasImages {
		t.Fatalf("effort/image metadata = %q/%t", conv.ReasoningEffort, conv.RawResponsesHasImages)
	}
	if !bytes.Equal(body, before) {
		t.Fatal("routing parser modified the raw request body")
	}
}

// 桥接未安装时客户端原始 body 不携带 kiro:proxy_* 键，缺失按无续轮状态解析。
func TestParseKiroRawResponsesRoutingWithoutBridgeMetadata(t *testing.T) {
	body := []byte(`{"model":"auto","input":[],"metadata":{"kiro:conversation_id":"conv-plain","kiro:agent_mode":"vibe"}}`)
	conv, err := ParseKiroRawResponsesRouting(body)
	if err != nil {
		t.Fatalf("ParseKiroRawResponsesRouting: %v", err)
	}
	if conv.ConversationID != "conv-plain" || conv.AgentMode != "vibe" || conv.AgentContinuationID != "" {
		t.Fatalf("routing metadata = %+v", conv)
	}
	if conv.CurrentToolContinuation != nil {
		t.Fatalf("tool continuation marker = %v, want unknown", *conv.CurrentToolContinuation)
	}
}

func TestParseKiroRawResponsesRoutingExtractsOnlyCurrentUserText(t *testing.T) {
	metadata := `{"kiro:conversation_id":"conv-task","kiro:agent_mode":"vibe"}`
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "plain user message", input: `[{"type":"message","role":"user","content":"implement this feature"}]`, want: "implement this feature"},
		{name: "input text block", input: `[{"type":"message","role":"user","content":[{"type":"input_text","text":"review this diff"},{"type":"input_image","image_url":"https://example.invalid/a.png"},{"type":"input_text","text":"attached document"}]}]`, want: "review this diff"},
		{name: "non-text first block", input: `[{"role":"user","content":[{"type":"input_file","file_id":"a"},{"type":"input_text","text":"implement this feature"}]}]`, want: ""},
		{name: "system message", input: `[{"role":"user","content":"review this diff"},{"role":"system","content":"implement this feature"}]`},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			body := rawResponsesRoutingBodyWithMetadata("auto", test.input, metadata, "")
			before := append([]byte(nil), body...)
			conv, err := ParseKiroRawResponsesRouting(body)
			if err != nil {
				t.Fatal(err)
			}
			if conv.CurrentContent != test.want {
				t.Fatalf("current content=%q, want %q", conv.CurrentContent, test.want)
			}
			if !bytes.Equal(body, before) {
				t.Fatal("routing parser modified the raw request body")
			}
		})
	}
}

func TestParseKiroRawResponsesRoutingDoesNotClassifyToolTail(t *testing.T) {
	input := `[{"type":"message","role":"user","content":"implement this feature"},{"type":"function_call_output","call_id":"call-1","output":"done"}]`
	conv, err := ParseKiroRawResponsesRouting(rawResponsesRoutingBodyWithMetadata("auto", input, `{"kiro:conversation_id":"conv-tool","kiro:agent_mode":"vibe"}`, ""))
	if err != nil {
		t.Fatal(err)
	}
	if conv.CurrentContent != "" || conv.CurrentToolContinuation != nil {
		t.Fatalf("tool tail was not isolated from prior user text: content=%q continuation=%v", conv.CurrentContent, conv.CurrentToolContinuation)
	}
}

func TestParseOrdinaryVsChildConversation(t *testing.T) {
	for _, test := range []struct {
		root, task string
		child      bool
	}{
		{"", "", false}, {"conv", "vibe", false}, {"parent", "spectask", true},
	} {
		metadata, _ := json.Marshal(map[string]string{"kiro:conversation_id": "conv", "kiro:agent_mode": "vibe", "kiro:root_conversation_id": test.root, "kiro:agent_task_type": test.task})
		raw, err := ParseKiroRawResponsesRouting(rawResponsesRoutingBodyWithMetadata("auto", "[]", string(metadata), ""))
		if err != nil {
			t.Fatal(err)
		}
		rootRaw, _ := json.Marshal(test.root)
		body, _ := json.Marshal(KiroRequest{ConversationState: KiroConversationState{ConversationID: "conv", RootConversationID: rootRaw, AgentTaskType: test.task}})
		legacy, err := ParseKiroRequest(body)
		if err != nil {
			t.Fatal(err)
		}
		for _, conv := range []*ParsedConversation{raw, legacy} {
			if conv.ExcludeConversationTask != test.child || conv.AgentTaskType != test.task {
				t.Fatalf("root %q task %q: excluded=%t, type=%q", test.root, test.task, conv.ExcludeConversationTask, conv.AgentTaskType)
			}
		}
	}
}

func TestMalformedOptionalRoutingHintsStayParseable(t *testing.T) {
	for _, hint := range []string{
		`"kiro:root_conversation_id":42`,
		`"kiro:root_conversation_id":null`,
		`"kiro:agent_task_type":{"future":true}`,
		`"kiro:agent_task_type":null`,
	} {
		metadata := `{"kiro:conversation_id":"conv","kiro:agent_mode":"vibe",` + hint + `}`
		conv, err := ParseKiroRawResponsesRouting(rawResponsesRoutingBodyWithMetadata("auto", `[{"role":"user","content":"review this diff"}]`, metadata, ""))
		if err != nil || !conv.ExcludeConversationTask {
			t.Fatalf("hint %s: conv=%+v err=%v", hint, conv, err)
		}
	}
	legacy := []byte(`{"conversationState":{"conversationId":"conv","rootConversationId":42,"currentMessage":{"userInputMessage":{"modelId":"manual","content":"hello"}}}}`)
	conv, err := ParseKiroRequest(legacy)
	if err != nil || conv.ModelID != "manual" || !conv.ExcludeConversationTask {
		t.Fatalf("legacy manual route lost: conv=%+v err=%v", conv, err)
	}
}

func TestParseKiroRawResponsesRoutingUsesNativeContinuationProvenance(t *testing.T) {
	tests := []struct {
		name           string
		metadata       string
		wantID         string
		wantProvenance string
		wantErr        bool
	}{
		{name: "native only", metadata: `{"kiro:conversation_id":"conv","kiro:agent_mode":"vibe","kiro:agent_continuation_id":"native-1"}`, wantID: "native-1", wantProvenance: AgentContinuationProvenanceNativeRaw},
		{name: "native and same proxy", metadata: `{"kiro:conversation_id":"conv","kiro:agent_mode":"vibe","kiro:agent_continuation_id":" native-1 ","kiro:proxy_continuation_id":"native-1"}`, wantID: "native-1", wantProvenance: AgentContinuationProvenanceNativeRaw},
		{name: "proxy compatibility", metadata: `{"kiro:conversation_id":"conv","kiro:agent_mode":"vibe","kiro:proxy_continuation_id":"proxy-1"}`, wantID: "proxy-1", wantProvenance: AgentContinuationProvenanceProxyBridge},
		{name: "legacy tool marker only", metadata: `{"kiro:conversation_id":"conv","kiro:agent_mode":"vibe","kiro:proxy_current_tool_results":0}`, wantProvenance: AgentContinuationProvenanceProxyBridge},
		{name: "empty native falls back to proxy", metadata: `{"kiro:conversation_id":"conv","kiro:agent_mode":"vibe","kiro:agent_continuation_id":" ","kiro:proxy_continuation_id":"proxy-1"}`, wantID: "proxy-1", wantProvenance: AgentContinuationProvenanceProxyBridge},
		{name: "raw without continuation is native source", metadata: `{"kiro:conversation_id":"conv","kiro:agent_mode":"vibe"}`, wantProvenance: AgentContinuationProvenanceNativeRaw},
		{name: "conflicting identities", metadata: `{"kiro:conversation_id":"conv","kiro:agent_mode":"vibe","kiro:agent_continuation_id":"native-1","kiro:proxy_continuation_id":"proxy-1"}`, wantErr: true},
		{name: "native identity type", metadata: `{"kiro:conversation_id":"conv","kiro:agent_mode":"vibe","kiro:agent_continuation_id":null}`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			conv, err := ParseKiroRawResponsesRouting(rawResponsesRoutingBodyWithMetadata("auto", `[]`, test.metadata, ""))
			if test.wantErr {
				if err == nil || conv != nil {
					t.Fatalf("expected rejection, got conv=%+v err=%v", conv, err)
				}
				return
			}
			if err != nil || conv.AgentContinuationID != test.wantID || conv.AgentContinuationProvenance != test.wantProvenance {
				t.Fatalf("continuation identity = (%q, %q), want (%q, %q), err=%v", conv.AgentContinuationID, conv.AgentContinuationProvenance, test.wantID, test.wantProvenance, err)
			}
		})
	}
}

func TestParseKiroRawResponsesRoutingRequiresCompleteMetadataAndSingleObject(t *testing.T) {
	valid := rawResponsesRoutingBody("auto", "0", `[]`, "")
	tests := []struct {
		name string
		body []byte
	}{
		{name: "missing model", body: []byte(`{"input":[],"metadata":{}}`)},
		{name: "wrong model type", body: []byte(`{"model":1,"input":[],"metadata":{}}`)},
		{name: "metadata missing", body: []byte(`{"model":"auto","input":[]}`)},
		{name: "metadata non object", body: []byte(`{"model":"auto","input":[],"metadata":[]}`)},
		{name: "missing conversation", body: rawResponsesRoutingBodyWithMetadata("auto", `[]`, `{"kiro:agent_mode":"vibe","kiro:proxy_continuation_id":"","kiro:proxy_current_tool_results":0}`, "")},
		{name: "empty conversation", body: rawResponsesRoutingBodyWithMetadata("auto", `[]`, `{"kiro:conversation_id":"","kiro:agent_mode":"","kiro:proxy_continuation_id":"","kiro:proxy_current_tool_results":0}`, "")},
		{name: "whitespace conversation", body: rawResponsesRoutingBodyWithMetadata("auto", `[]`, `{"kiro:conversation_id":" \t ","kiro:agent_mode":"","kiro:proxy_continuation_id":"","kiro:proxy_current_tool_results":0}`, "")},
		{name: "wrong conversation type", body: rawResponsesRoutingBodyWithMetadata("auto", `[]`, `{"kiro:conversation_id":7,"kiro:agent_mode":"","kiro:proxy_continuation_id":"","kiro:proxy_current_tool_results":0}`, "")},
		{name: "missing agent mode", body: rawResponsesRoutingBodyWithMetadata("auto", `[]`, `{"kiro:conversation_id":"conv-raw","kiro:proxy_continuation_id":"","kiro:proxy_current_tool_results":0}`, "")},
		{name: "wrong agent mode type", body: rawResponsesRoutingBodyWithMetadata("auto", `[]`, `{"kiro:conversation_id":"conv-raw","kiro:agent_mode":false,"kiro:proxy_continuation_id":"","kiro:proxy_current_tool_results":0}`, "")},
		{name: "wrong continuation type", body: rawResponsesRoutingBodyWithMetadata("auto", `[]`, `{"kiro:conversation_id":"conv-raw","kiro:agent_mode":"vibe","kiro:proxy_continuation_id":7,"kiro:proxy_current_tool_results":0}`, "")},
		{name: "wrong count type", body: rawResponsesRoutingBody("auto", `1.0`, `[]`, "")},
		{name: "negative count", body: rawResponsesRoutingBody("auto", `-1`, `[]`, "")},
		{name: "input not array", body: rawResponsesRoutingBody("auto", "0", `"text"`, "")},
		{name: "duplicate top-level key", body: append([]byte(nil), `{"model":"auto","model":"auto","input":[],"metadata":{}}`...)},
		{name: "trailing JSON", body: append(append([]byte(nil), valid...), []byte(` {}`)...)},
		{name: "malformed JSON", body: []byte(`{"model":"auto","input":[],"metadata":`)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if conv, err := ParseKiroRawResponsesRouting(test.body); err == nil || conv != nil {
				t.Fatalf("expected parse failure, got conversation=%+v err=%v", conv, err)
			}
		})
	}
}

func TestParseKiroRequestLeavesRawResponsesMarkersUnset(t *testing.T) {
	body, err := json.Marshal(KiroRequest{
		AgentMode: "vibe",
		ConversationState: KiroConversationState{
			ConversationID: "kiro-conv",
			CurrentMessage: KiroCurrentMsg{UserInputMessage: KiroUserInputMsg{ModelID: "auto", Content: "hello"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	conv, err := ParseKiroRequest(body)
	if err != nil {
		t.Fatalf("ParseKiroRequest: %v", err)
	}
	if conv.CurrentToolContinuation != nil || conv.RawResponsesHasImages {
		t.Fatalf("Kiro protocol populated raw-only fields: %+v", conv)
	}
}

func TestParseKiroRawResponsesRoutingCountsOnlyCurrentToolResults(t *testing.T) {
	input := `[{"type":"function_call_output","call_id":"old","output":"history"},{"type":"function_call_output","call_id":"new","output":"current"}]`
	conv, err := ParseKiroRawResponsesRouting(rawResponsesRoutingBody("auto", "0", input, ""))
	if err != nil {
		t.Fatalf("ParseKiroRawResponsesRouting historical outputs: %v", err)
	}
	if conv.CurrentToolContinuation == nil || *conv.CurrentToolContinuation || len(conv.CurrentToolResults) != 0 {
		t.Fatalf("historical outputs incorrectly created a current-tool continuation: %v/%+v", conv.CurrentToolContinuation, conv.CurrentToolResults)
	}
	if _, err := ParseKiroRawResponsesRouting(rawResponsesRoutingBody("auto", "3", input, "")); err == nil {
		t.Fatal("count greater than actual input function_call_output items was accepted")
	}
	if _, err := ParseKiroRawResponsesRouting(rawResponsesRoutingBody("auto", "9007199254740993", input, "")); err == nil {
		t.Fatal("large exact current-tool count was rounded or accepted despite exceeding input count")
	}
}

func TestParseKiroRawResponsesRoutingDetectsStructuredInputImages(t *testing.T) {
	input := `[
		{"type":"input_image","image_url":"https://example.invalid/image.png"},
		{"type":"message","content":[{"type":"input_text","text":"plain"},{"type":"input_image","image_url":" data:image/png;base64,abc "}]},
		{"type":"function_call","arguments":"{\"type\":\"input_image\",\"image_url\":\"not-a-structured-image\"}"},
		{"type":"message","content":"the words input_image and image_url in this text are not structure"}
	]`
	conv, err := ParseKiroRawResponsesRouting(rawResponsesRoutingBody("auto", "0", input, ""))
	if err != nil {
		t.Fatalf("ParseKiroRawResponsesRouting images: %v", err)
	}
	if !conv.RawResponsesHasImages {
		t.Fatal("structured input_image was not detected")
	}
	textOnly := `[{"type":"message","content":"input_image image_url"},{"type":"function_call","arguments":"input_image"}]`
	conv, err = ParseKiroRawResponsesRouting(rawResponsesRoutingBody("auto", "0", textOnly, ""))
	if err != nil || conv.RawResponsesHasImages {
		t.Fatalf("plain text/tool arguments were treated as structured images: conv=%+v err=%v", conv, err)
	}
	badImageURL := `[{"type":"input_image","image_url":{}}]`
	if _, err := ParseKiroRawResponsesRouting(rawResponsesRoutingBody("auto", "0", badImageURL, "")); err == nil {
		t.Fatal("malformed structured image URL was silently ignored")
	}
}

func TestParseKiroRawResponsesRoutingDetectsRoleOnlyMessagesAndFileImages(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected bool
	}{
		{
			name:     "role-only user message with input_image",
			input:    `[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,abc"}]}]`,
			expected: true,
		},
		{
			name:     "role-only assistant message with file image",
			input:    `[{"role":"assistant","content":[{"type":"input_image","file_id":"file-1"}]}]`,
			expected: true,
		},
		{
			name:     "explicit empty image_url suppresses file_id fallback",
			input:    `[{"role":"user","content":[{"type":"input_image","image_url":"","file_id":"file-1"}]}]`,
			expected: false,
		},
		{
			name:     "other role is not a message",
			input:    `[{"role":"tool","content":[{"type":"input_image","file_id":"file-1"}]}]`,
			expected: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			conv, err := ParseKiroRawResponsesRouting(rawResponsesRoutingBody("auto", "0", test.input, ""))
			if err != nil {
				t.Fatalf("ParseKiroRawResponsesRouting: %v", err)
			}
			if conv.RawResponsesHasImages != test.expected {
				t.Fatalf("RawResponsesHasImages = %t, want %t", conv.RawResponsesHasImages, test.expected)
			}
		})
	}
}

func TestParseKiroRawResponsesRoutingNormalizesEffortAndPreservesRawNumbers(t *testing.T) {
	body := []byte(`{"model":"auto","input":[],"metadata":{"kiro:conversation_id":"conv-raw","kiro:agent_mode":"","kiro:proxy_continuation_id":"","kiro:proxy_current_tool_results":0,"extension":{"precise":900719925474099312345678901234567890}},"reasoning":{"effort":"xhigh","extension":0.123456789012345678901234567890},"extension":{"integer":900719925474099312345678901234567890}}`)
	before := append([]byte(nil), body...)
	conv, err := ParseKiroRawResponsesRouting(body)
	if err != nil {
		t.Fatalf("ParseKiroRawResponsesRouting: %v", err)
	}
	if conv.ReasoningEffort != "xhigh" || conv.AgentMode != "" || conv.AgentContinuationID != "" {
		t.Fatalf("normalized metadata = %+v", conv)
	}
	if !bytes.Equal(body, before) {
		t.Fatal("raw number precision or unknown extensions were changed")
	}
	if _, err := ParseKiroRawResponsesRouting(rawResponsesRoutingBody("auto", "0", `[]`, `,"reasoning":{"effort":"ultra"}`)); err == nil {
		t.Fatal("unsupported effort was silently downgraded")
	}
}

func TestParseKiroRawResponsesRoutingRejectsServerSideReferences(t *testing.T) {
	base := rawResponsesRoutingBody("auto", "0", `[]`, "")
	previousResponse := strings.TrimSuffix(string(base), "}") + `,"previous_response_id":"resp-1"}`
	if _, err := ParseKiroRawResponsesRouting([]byte(previousResponse)); err == nil {
		t.Fatal("nonempty previous_response_id was accepted")
	}
	conversation := strings.TrimSuffix(string(base), "}") + `,"conversation":null}`
	if _, err := ParseKiroRawResponsesRouting([]byte(conversation)); err == nil {
		t.Fatal("explicit top-level conversation reference was accepted")
	}
	emptyPreviousResponse := strings.TrimSuffix(string(base), "}") + `,"previous_response_id":" "}`
	if _, err := ParseKiroRawResponsesRouting([]byte(emptyPreviousResponse)); err != nil {
		t.Fatalf("empty previous_response_id should be allowed: %v", err)
	}
}
