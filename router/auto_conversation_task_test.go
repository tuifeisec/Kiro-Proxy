package router

import (
	"testing"

	"kiro-proxy/converter"
	"kiro-proxy/store"
)

func target(modelID string) store.AutoDutyTarget {
	return store.AutoDutyTarget{ModelID: modelID, ReasoningEffort: "high"}
}

func TestConversationTaskRouting(t *testing.T) {
	tests := []struct {
		name, text, wantDuty, wantModel string
	}{
		{"review Chinese", "请审查这段 diff", "code_review", "reasoning"},
		{"implement Chinese", "帮我实现这个功能", "implementation", "task"},
		{"design Chinese", "请设计代理架构", "design", "mode"},
		{"plan English", "Please plan the implementation", "implementation_plan", "long"},
		{"investigate English", "Investigate the root cause", "investigation", "fast"},
		{"validate Chinese", "请运行测试并验证结果", "validation", "vision"},
		{"ambiguous", "先审查代码，然后修复问题", "", "default"},
		{"negative", "不要修改代码，请解释这个方案", "", "default"},
		{"quoted", "这个是什么意思？\n```\n请审查代码\n```", "", "default"},
		{"environment", "继续\n<EnvironmentContext>\n请审查代码\n</EnvironmentContext>", "", "default"},
		{"english noun", "the unit test passed", "", "default"},
		{"chinese noun", "我看过测试报告了", "", "default"},
		{"code field", "代码里有个 design 字段", "", "default"},
		{"question", "怎么做代码审查？", "", "default"},
		{"fix failing tests", "请修复测试失败", "implementation", "task"},
		{"fix failing tests English", "fix the failing test", "implementation", "task"},
		{"design test", "设计这个测试方案", "design", "mode"},
		{"positive with negative constraint", "请审查这段 diff，不要改代码", "code_review", "reasoning"},
		{"quoted line", "> 修复代码\n这是日志", "", "default"},
		{"create implementation plan", "请制定一个实施计划", "implementation_plan", "long"},
		{"create plan", "制定实施计划", "implementation_plan", "long"},
		{"run unit tests", "帮我运行单元测试", "validation", "vision"},
		{"investigate why", "帮我查清楚为什么代理没响应", "investigation", "fast"},
		{"perform review", "帮我做一次代码审查", "code_review", "reasoning"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := autoDutyPolicyConfig()
			config.DutyModels["code_review"] = target("reasoning")
			config.DutyModels["implementation_plan"] = target("long")
			config.DutyModels["validation"] = target("vision")
			r := newAutoPolicyTestRouter(t, autoPolicyModels(), config)
			conv := &converter.ParsedConversation{ModelID: "auto", AgentMode: "vibe", ConversationID: "conv", CurrentContent: tt.text}
			route, err := r.ResolveAuto(conv)
			if err != nil || route.Model.ID != tt.wantModel || route.AutoDuty != tt.wantDuty {
				t.Fatalf("route=%+v err=%v, want model=%s duty=%s", route, err, tt.wantModel, tt.wantDuty)
			}
			if tt.wantDuty != "" && route.AutoSelectionSource != "conversation_task" {
				t.Fatalf("source=%q", route.AutoSelectionSource)
			}
		})
	}
}

func TestConversationTaskKeepsFollowupAndRespectsBoundaries(t *testing.T) {
	config := autoDutyPolicyConfig()
	config.DutyModels["code_review"] = target("reasoning")
	r := newAutoPolicyTestRouter(t, autoPolicyModels(), config)
	conv := &converter.ParsedConversation{ModelID: "auto", AgentMode: "vibe", ConversationID: "conv", CurrentContent: "请审查这段代码"}
	for _, text := range []string{"请审查这段代码", "继续"} {
		conv.CurrentContent = text
		route, err := r.ResolveAuto(conv)
		if err != nil || route.Model.ID != "reasoning" {
			t.Fatalf("text=%q route=%+v err=%v", text, route, err)
		}
	}
	conv.CurrentToolResults = []converter.ParsedToolResult{{ToolUseID: "1"}}
	conv.CurrentContent = "修复错误"
	if route, err := r.ResolveAuto(conv); err != nil || route.Model.ID != "reasoning" {
		t.Fatalf("tool continuation switched model: route=%+v err=%v", route, err)
	}
	conv.CurrentToolResults = nil
	if route, err := r.ResolveAuto(conv); err != nil || route.Model.ID != "task" || route.AutoDuty != "implementation" {
		t.Fatalf("new task did not switch: route=%+v err=%v", route, err)
	}
	conv.WorkflowMetadataVersion = 2
	conv.WorkflowTaskType = "investigation"
	conv.CurrentContent = "审查代码"
	if route, err := r.ResolveAuto(conv); err != nil || route.Model.ID != "fast" || route.AutoSelectionSource != "task_type" {
		t.Fatalf("workflow did not take precedence: route=%+v err=%v", route, err)
	}
}

func TestConversationTaskDoesNotOverrideIncompleteWorkflow(t *testing.T) {
	config := autoDutyPolicyConfig()
	config.DutyModels["code_review"] = target("reasoning")
	r := newAutoPolicyTestRouter(t, autoPolicyModels(), config)
	conv := &converter.ParsedConversation{ModelID: "auto", AgentMode: "vibe", ConversationID: "workflow", WorkflowMetadataVersion: 2, CurrentContent: "审查代码"}
	if route, err := r.ResolveAuto(conv); err != nil || route.Model.ID != "default" {
		t.Fatalf("incomplete workflow used ordinary chat classification: route=%+v err=%v", route, err)
	}
}

func TestConversationTaskDoesNotClassifyToolTailOrChild(t *testing.T) {
	config := autoDutyPolicyConfig()
	config.DutyModels["code_review"] = target("reasoning")
	r := newAutoPolicyTestRouter(t, autoPolicyModels(), config)
	tool := true
	for _, conv := range []*converter.ParsedConversation{
		{ModelID: "auto", AgentMode: "vibe", ConversationID: "tool", CurrentContent: "请审查代码", CurrentToolContinuation: &tool},
		{ModelID: "auto", AgentMode: "vibe", ConversationID: "child", CurrentContent: "请审查代码", ExcludeConversationTask: true},
		{ModelID: "auto", AgentMode: "spec", ConversationID: "spec", CurrentContent: "请审查代码"},
	} {
		route, err := r.ResolveAuto(conv)
		if err != nil || route.Model.ID != "default" || route.AutoSelectionSource == "conversation_task" {
			t.Fatalf("conversation was classified despite boundary: conv=%+v route=%+v err=%v", conv, route, err)
		}
	}
}

func TestConversationTaskPreservesPreviousLockOnFailedSwitch(t *testing.T) {
	config := autoDutyPolicyConfig()
	config.DutyModels["code_review"] = target("vision")
	r := newAutoPolicyTestRouter(t, autoPolicyModels(), config)
	conv := &converter.ParsedConversation{ModelID: "auto", AgentMode: "vibe", ConversationID: "conv", CurrentContent: "请审查代码"}
	if route, err := r.ResolveAuto(conv); err != nil || route.Model.ID != "vision" {
		t.Fatalf("first route=%+v err=%v", route, err)
	}
	conv.CurrentContent = "请实现这个功能"
	conv.RawResponsesHasImages = true
	if route, err := r.ResolveAuto(conv); route != nil || err == nil {
		t.Fatalf("unsupported image switch should fail: route=%+v err=%v", route, err)
	}
	conv.CurrentContent = "继续"
	if route, err := r.ResolveAuto(conv); err != nil || route.Model.ID != "vision" {
		t.Fatalf("failed switch lost previous lock: route=%+v err=%v", route, err)
	}
}

func TestConversationTaskNativeContinuationKeepsTarget(t *testing.T) {
	config := autoDutyPolicyConfig()
	config.DutyModels["code_review"] = target("reasoning")
	r := newAutoPolicyTestRouter(t, autoPolicyModels(), config)
	conv := &converter.ParsedConversation{ModelID: "auto", AgentMode: "vibe", ConversationID: "conv", CurrentContent: "请审查代码",
		AgentContinuationProvenance: converter.AgentContinuationProvenanceNativeRaw, AgentContinuationID: "first"}
	if route, err := r.ResolveStageAuto(conv); err != nil || route.Model.ID != "reasoning" || route.AutoLockScope != "native_continuation" {
		t.Fatalf("native first=%+v err=%v", route, err)
	}
	conv.CurrentContent = "请实现功能"
	if route, err := r.ResolveStageAuto(conv); err != nil || route.Model.ID != "reasoning" {
		t.Fatalf("native continuation switched=%+v err=%v", route, err)
	}
	conv.AgentContinuationID = "second"
	if route, err := r.ResolveStageAuto(conv); err != nil || route.Model.ID != "task" {
		t.Fatalf("new native continuation=%+v err=%v", route, err)
	}
}

func TestConversationTaskDoesNotReuseAfterPolicyDisabled(t *testing.T) {
	config := autoDutyPolicyConfig()
	config.DutyModels["code_review"] = target("reasoning")
	r := newAutoPolicyTestRouter(t, autoPolicyModels(), config)
	conv := &converter.ParsedConversation{ModelID: "auto", AgentMode: "vibe", ConversationID: "conv", CurrentContent: "请审查代码"}
	if route, err := r.ResolveAuto(conv); err != nil || route.Model.ID != "reasoning" {
		t.Fatalf("first route=%+v err=%v", route, err)
	}
	config.Enabled = false
	setAutoPolicyConfig(t, r, config)
	conv.CurrentContent = "继续"
	if route, err := r.ResolveAuto(conv); err != nil || route.AutoReason != "policy_disabled" {
		t.Fatalf("disabled policy reused task lock: route=%+v err=%v", route, err)
	}
}
