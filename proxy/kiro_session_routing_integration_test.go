package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"kiro-proxy/converter"
)

func TestLegacyAutoUsesActiveKiroSessionDuty(t *testing.T) {
	env := newAutoStageIntegrationEnv(t)
	installDutyIntegrationConfig(t, env, "default")
	root := t.TempDir()
	writeKiroSessionFixture(t, root, "account-a", "sess_child", "in_progress", "wf-1", "code", "wf-coder", []string{"wf-1", "code"}, "running", "running")
	env.server.kiroSessionRouting = newKiroSessionRouting(root)

	request := legacySessionAutoRequest(t, "sess_child", "vibe")
	pre, err := env.server.parseRequest(request, "kiro", nil)
	if err != nil {
		t.Fatalf("parseRequest: %v", err)
	}
	route, err := env.server.resolveMainRoute(pre)
	if err != nil {
		t.Fatalf("resolveMainRoute: %v", err)
	}
	if route.Model.ID != "implement" || route.AutoDuty != "implementation" || route.AutoSelectionSource != "session_state" {
		t.Fatalf("session route = %+v, want implementation from session_state", route)
	}
	if pre.Conv.WorkflowMetadataVersion != 2 || pre.Conv.WorkflowStageSource != "session_state" || pre.Conv.WorkflowTaskType != "implementation" {
		t.Fatalf("session metadata = %+v", pre.Conv)
	}
}

func TestLegacyConcreteChildInheritsRootAuto(t *testing.T) {
	env := newAutoStageIntegrationEnv(t)
	installDutyIntegrationConfig(t, env, "default")
	root := t.TempDir()
	writeKiroSessionFixtureWithModels(t, root, "account-a", "sess_child", "in_progress", "wf-1", "code", "wf-coder", []string{"wf-1", "code"}, "running", "running", "concrete-model", "sess_root", "concrete-model", "qdev::auto")
	env.server.kiroSessionRouting = newKiroSessionRouting(root)

	pre, err := env.server.parseRequest(legacySessionRequest(t, "sess_child", "wf-coder", "concrete-model"), "kiro", nil)
	if err != nil {
		t.Fatalf("parseRequest: %v", err)
	}
	if pre.SourceModel != "auto" || pre.Conv.ModelID != "auto" {
		t.Fatalf("concrete child was not rebound to auto: source=%q conv=%q", pre.SourceModel, pre.Conv.ModelID)
	}
	route, err := env.server.resolveMainRoute(pre)
	if err != nil {
		t.Fatalf("resolveMainRoute: %v", err)
	}
	if route.Model.ID != "implement" || route.AutoDuty != "implementation" || route.AutoSelectionSource != "session_state" {
		t.Fatalf("inherited Auto route = %+v, want implementation from session_state", route)
	}
}

func TestLegacyConcreteChildInheritsRootAutoObservedByProxy(t *testing.T) {
	env := newAutoStageIntegrationEnv(t)
	installDutyIntegrationConfig(t, env, "default")
	root := t.TempDir()
	writeKiroSessionFixtureWithModels(t, root, "account-a", "sess_child", "in_progress", "wf-1", "code", "wf-coder", []string{"wf-1", "code"}, "running", "running", "concrete-model", "sess_root", "concrete-model", "qdev::manual")
	env.server.kiroSessionRouting = newKiroSessionRouting(root)

	// Kiro writes the concrete response model into the session, but the root
	// request still arrives at the proxy as modelId=auto.
	if _, err := env.server.parseRequest(legacySessionAutoRequest(t, "sess_root", "vibe"), "kiro", nil); err != nil {
		t.Fatalf("root parseRequest: %v", err)
	}
	pre, err := env.server.parseRequest(legacySessionRequest(t, "sess_child", "wf-coder", "concrete-model"), "kiro", nil)
	if err != nil {
		t.Fatalf("child parseRequest: %v", err)
	}
	if pre.SourceModel != "auto" || pre.Conv.ModelID != "auto" {
		t.Fatalf("observed Auto child was not rebound: source=%q conv=%q", pre.SourceModel, pre.Conv.ModelID)
	}
	route, err := env.server.resolveMainRoute(pre)
	if err != nil {
		t.Fatalf("resolveMainRoute: %v", err)
	}
	if route.Model.ID != "implement" || route.AutoDuty != "implementation" || route.AutoSelectionSource != "session_state" {
		t.Fatalf("observed Auto route = %+v, want implementation from session_state", route)
	}

	// A later concrete request at the root explicitly opts out; a child with
	// the same old root must then remain a concrete manual route.
	if _, err := env.server.parseRequest(legacySessionRequest(t, "sess_root", "vibe", "concrete-model"), "kiro", nil); err != nil {
		t.Fatalf("root manual parseRequest: %v", err)
	}
	manualChild, err := env.server.parseRequest(legacySessionRequest(t, "sess_child", "wf-coder", "concrete-model"), "kiro", nil)
	if err != nil {
		t.Fatalf("manual child parseRequest: %v", err)
	}
	if manualChild.SourceModel != "concrete-model" || manualChild.Conv.ModelID != "concrete-model" {
		t.Fatalf("manual override rebound unexpectedly: source=%q conv=%q", manualChild.SourceModel, manualChild.Conv.ModelID)
	}
}

func TestLegacyConcreteChildKeepsManualRootModel(t *testing.T) {
	env := newAutoStageIntegrationEnv(t)
	installDutyIntegrationConfig(t, env, "default")
	root := t.TempDir()
	writeKiroSessionFixtureWithModels(t, root, "account-a", "sess_child", "in_progress", "wf-1", "code", "wf-coder", []string{"wf-1", "code"}, "running", "running", "manual", "sess_root", "manual", "qdev::manual")
	env.server.kiroSessionRouting = newKiroSessionRouting(root)

	pre, err := env.server.parseRequest(legacySessionRequest(t, "sess_child", "wf-coder", "manual"), "kiro", nil)
	if err != nil {
		t.Fatalf("parseRequest: %v", err)
	}
	if pre.SourceModel != "manual" || pre.Conv.ModelID != "manual" {
		t.Fatalf("manual child was rebound unexpectedly: source=%q conv=%q", pre.SourceModel, pre.Conv.ModelID)
	}
	route, err := env.server.resolveMainRoute(pre)
	if err != nil {
		t.Fatalf("resolveMainRoute: %v", err)
	}
	if route.Model.ID != "manual" || route.AutoDuty != "" {
		t.Fatalf("manual route = %+v, want manual model", route)
	}
}

func TestLegacyAutoWithoutKiroSessionStaysDefault(t *testing.T) {
	env := newAutoStageIntegrationEnv(t)
	installDutyIntegrationConfig(t, env, "default")
	env.server.kiroSessionRouting = newKiroSessionRouting(t.TempDir())

	request := legacySessionAutoRequest(t, "sess_missing", "wf-coder")
	pre, err := env.server.parseRequest(request, "kiro", nil)
	if err != nil {
		t.Fatalf("parseRequest: %v", err)
	}
	route, err := env.server.resolveMainRoute(pre)
	if err != nil {
		t.Fatalf("resolveMainRoute: %v", err)
	}
	if route.Model.ID != "default" || route.AutoSelectionSource != "default" || route.AutoUnknownReason != "stable_identity_unavailable" {
		t.Fatalf("unmatched legacy route = %+v, want stable default", route)
	}
}

func TestLegacyAutoContinuationKeepsFirstSessionTarget(t *testing.T) {
	env := newAutoStageIntegrationEnv(t)
	installDutyIntegrationConfig(t, env, "default")
	root := t.TempDir()
	writeKiroSessionFixture(t, root, "account-a", "sess_child", "in_progress", "wf-1", "code", "wf-coder", []string{"wf-1", "code"}, "running", "running")
	env.server.kiroSessionRouting = newKiroSessionRouting(root)

	first, err := env.server.parseRequest(legacySessionAutoRequest(t, "sess_child", "vibe"), "kiro", nil)
	if err != nil {
		t.Fatalf("first parseRequest: %v", err)
	}
	firstRoute, err := env.server.resolveMainRoute(first)
	if err != nil {
		t.Fatalf("first resolveMainRoute: %v", err)
	}
	if firstRoute.Model.ID != "implement" || firstRoute.AutoDuty != "implementation" {
		t.Fatalf("first route = %+v", firstRoute)
	}

	writeKiroSessionFixture(t, root, "account-a", "sess_child", "in_progress", "wf-1", "verify", "wf-coder", []string{"wf-1", "verify"}, "running", "running")
	continued, err := env.server.parseRequest(legacySessionAutoRequest(t, "sess_child", "vibe"), "kiro", nil)
	if err != nil {
		t.Fatalf("continued parseRequest: %v", err)
	}
	continuedRoute, err := env.server.resolveMainRoute(continued)
	if err != nil {
		t.Fatalf("continued resolveMainRoute: %v", err)
	}
	if continuedRoute.Model.ID != firstRoute.Model.ID || continuedRoute.AutoDuty != firstRoute.AutoDuty || continuedRoute.AutoSelectionSource != firstRoute.AutoSelectionSource {
		t.Fatalf("continuation changed target: first=%+v continued=%+v", firstRoute, continuedRoute)
	}
}

func legacySessionAutoRequest(t *testing.T, conversationID, agentMode string) *http.Request {
	return legacySessionRequest(t, conversationID, agentMode, "auto")
}

func legacySessionRequest(t *testing.T, conversationID, agentMode, modelID string) *http.Request {
	t.Helper()
	body, err := json.Marshal(converter.KiroRequest{
		AgentMode: agentMode,
		ConversationState: converter.KiroConversationState{
			ConversationID: conversationID,
			CurrentMessage: converter.KiroCurrentMsg{UserInputMessage: converter.KiroUserInputMsg{ModelID: modelID, Content: "work"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return httptest.NewRequest(http.MethodPost, "http://runtime.test/generateAssistantResponse", bytes.NewReader(body))
}
