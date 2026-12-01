package proxy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestKiroSessionRoutingMatchesActiveWorkflowChild(t *testing.T) {
	root := t.TempDir()
	writeKiroSessionFixture(t, root, "account-a", "sess_child", "in_progress", "wf-1", "code", "wf-coder", []string{"wf-1", "build-loop", "iter-0", "code"}, "running", "running")

	match, reason := newKiroSessionRouting(root).lookup("sess_child")
	if reason != "" {
		t.Fatalf("lookup reason = %q, want empty", reason)
	}
	if match.WorkflowID != "wf-1" || match.NodeID != "code" || match.NodePath != "wf-1/build-loop/iter-0/code" {
		t.Fatalf("unexpected workflow match: %+v", match)
	}
	if match.TaskType != "implementation" || match.AgentMode != "wf-coder" || match.ExecutionID != "sess_child" {
		t.Fatalf("unexpected duty binding: %+v", match)
	}
}

func TestKiroSessionRoutingRejectsEndedChild(t *testing.T) {
	root := t.TempDir()
	writeKiroSessionFixture(t, root, "account-a", "sess_ended", "idle", "wf-1", "code", "wf-coder", []string{"wf-1", "code"}, "completed", "completed")

	if match, reason := newKiroSessionRouting(root).lookup("sess_ended"); match != (kiroSessionMatch{}) || reason != "session_not_active" {
		t.Fatalf("ended session lookup = %+v, %q; want empty session_not_active", match, reason)
	}
}

func TestKiroSessionRoutingFailsClosedForMalformedState(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "account-a", "sess_bad", "session.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if match, reason := newKiroSessionRouting(root).lookup("sess_bad"); match != (kiroSessionMatch{}) || reason != "session_read_failed" {
		t.Fatalf("malformed session lookup = %+v, %q; want empty session_read_failed", match, reason)
	}
}

func TestKiroSessionRoutingRejectsUnknownNode(t *testing.T) {
	root := t.TempDir()
	writeKiroSessionFixture(t, root, "account-a", "sess_unknown", "in_progress", "wf-1", "run", "wf-coder", []string{"wf-1", "run"}, "running", "running")

	if match, reason := newKiroSessionRouting(root).lookup("sess_unknown"); match != (kiroSessionMatch{}) || reason != "unknown_node" {
		t.Fatalf("unknown node lookup = %+v, %q; want empty unknown_node", match, reason)
	}
}

func TestKiroSessionRoutingUsesStandardDutyForFinalize(t *testing.T) {
	root := t.TempDir()
	writeKiroSessionFixture(t, root, "account-a", "sess_finalize", "in_progress", "wf-1", "finalize", "wf-coder", []string{"wf-1", "finalize"}, "running", "running")

	match, reason := newKiroSessionRouting(root).lookup("sess_finalize")
	if reason != "" || match.TaskType != "routine_support" {
		t.Fatalf("finalize lookup = %+v, %q; want routine_support", match, reason)
	}
}

func TestKiroSessionRoutingRecognizesSemanticReviewer(t *testing.T) {
	root := t.TempDir()
	writeKiroSessionFixture(t, root, "account-a", "sess_semantic_review", "in_progress", "wf-1", "review", "semantic_reviewer", []string{"wf-1", "review"}, "running", "running")

	match, reason := newKiroSessionRouting(root).lookup("sess_semantic_review")
	if reason != "" || match.TaskType != "semantic_review" {
		t.Fatalf("semantic review lookup = %+v, %q; want semantic_review", match, reason)
	}
}

func TestKiroSessionRoutingInheritsAutoFromRootMessages(t *testing.T) {
	root := t.TempDir()
	writeKiroSessionFixtureWithModels(t, root, "account-a", "sess_child", "in_progress", "wf-1", "code", "wf-coder", []string{"wf-1", "code"}, "running", "running", "concrete-model", "sess_root", "concrete-model", "qdev::auto")

	match, reason := newKiroSessionRouting(root).lookup("sess_child")
	if reason != "" || !match.AutoRequested || match.AutoSource != "root_session" {
		t.Fatalf("auto inheritance = %+v, %q; want root_session Auto", match, reason)
	}
}

func TestKiroSessionRoutingDoesNotInheritManualRootModel(t *testing.T) {
	root := t.TempDir()
	writeKiroSessionFixtureWithModels(t, root, "account-a", "sess_child", "in_progress", "wf-1", "code", "wf-coder", []string{"wf-1", "code"}, "running", "running", "concrete-model", "sess_root", "concrete-model", "qdev::manual")

	match, reason := newKiroSessionRouting(root).lookup("sess_child")
	if reason != "" || match.AutoRequested || match.AutoSource != "root_session" {
		t.Fatalf("manual root inheritance = %+v, %q; want concrete model", match, reason)
	}
}

func TestKiroReasoningModelMarkerSkipsPromptText(t *testing.T) {
	raw, err := json.Marshal(map[string]interface{}{
		"payload": "prompt mentions \"reasoningModelId\":\"qdev::manual\"",
		"meta":    map[string]string{"reasoningModelId": "qdev::auto"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := findKiroReasoningModelID(raw)
	if !ok || got != "qdev::auto" {
		t.Fatalf("marker = %q, %v; want qdev::auto", got, ok)
	}
}

func TestKiroSessionRoutingCoversKnownWorkflowRoles(t *testing.T) {
	cases := []struct {
		name      string
		sessionID string
		agentMode string
		nodeID    string
		wantDuty  string
	}{
		{name: "planner investigate", sessionID: "sess_investigate", agentMode: "wf-planner", nodeID: "investigate", wantDuty: "investigation"},
		{name: "design requirements", sessionID: "sess_requirements", agentMode: "wf-design", nodeID: "requirements", wantDuty: "requirements"},
		{name: "design review", sessionID: "sess_design_review", agentMode: "wf-design-reviewer", nodeID: "design-review", wantDuty: "design_review"},
		{name: "review verdict", sessionID: "sess_review_verdict", agentMode: "wf-review-aggregator", nodeID: "code-aggregate", wantDuty: "review_verdict"},
		{name: "coder final audit", sessionID: "sess_final_audit", agentMode: "wf-coder", nodeID: "final-audit", wantDuty: "delivery_audit"},
		{name: "coder root cause", sessionID: "sess_root_cause", agentMode: "wf-coder", nodeID: "root-cause-code", wantDuty: "implementation"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeKiroSessionFixture(t, root, "account-a", tc.sessionID, "in_progress", "wf-1", tc.nodeID, tc.agentMode, []string{"wf-1", tc.nodeID}, "running", "running")

			match, reason := newKiroSessionRouting(root).lookup(tc.sessionID)
			if reason != "" || match.TaskType != tc.wantDuty {
				t.Fatalf("lookup = %+v, %q; want %s", match, reason, tc.wantDuty)
			}
		})
	}
}

func TestKiroSessionRoutingRejectsAmbiguousMatches(t *testing.T) {
	root := t.TempDir()
	writeKiroSessionFixture(t, root, "account-a", "sess_duplicate", "in_progress", "wf-1", "code", "wf-coder", []string{"wf-1", "code"}, "running", "running")
	writeKiroSessionFixture(t, root, "account-b", "sess_duplicate", "in_progress", "wf-2", "plan", "wf-planner", []string{"wf-2", "plan"}, "running", "running")

	if match, reason := newKiroSessionRouting(root).lookup("sess_duplicate"); match != (kiroSessionMatch{}) || reason != "ambiguous_session" {
		t.Fatalf("duplicate lookup = %+v, %q; want empty ambiguous_session", match, reason)
	}
}

func TestKiroSessionRoutingRejectsUnsafeWorkflowID(t *testing.T) {
	root := t.TempDir()
	sessionDir := filepath.Join(root, "account-a", "sess_unsafe")
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeJSONFixture(t, filepath.Join(sessionDir, "session.json"), map[string]interface{}{
		"id": "sess_unsafe", "agentMode": "wf-coder", "modelId": "auto", "status": "in_progress",
		"_meta": map[string]interface{}{"kiro": map[string]interface{}{"workflow": map[string]interface{}{
			"workflowId": "..", "nodeId": "code", "nodePath": []string{"..", "code"}, "type": "step",
		}}},
	})

	if match, reason := newKiroSessionRouting(root).lookup("sess_unsafe"); match != (kiroSessionMatch{}) || reason != "workflow_identity_unavailable" {
		t.Fatalf("unsafe workflow lookup = %+v, %q; want empty workflow_identity_unavailable", match, reason)
	}
}

func writeKiroSessionFixture(t *testing.T, root, account, sessionID, sessionStatus, workflowID, nodeID, agentMode string, nodePath []string, workflowStatus, nodeStatus string) {
	writeKiroSessionFixtureWithModels(t, root, account, sessionID, sessionStatus, workflowID, nodeID, agentMode, nodePath, workflowStatus, nodeStatus, "auto", "", "", "")
}

func writeKiroSessionFixtureWithModels(t *testing.T, root, account, sessionID, sessionStatus, workflowID, nodeID, agentMode string, nodePath []string, workflowStatus, nodeStatus, modelID, rootConversationID, rootModelID, rootReasoningModelID string) {
	t.Helper()
	sessionDir := filepath.Join(root, account, sessionID)
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	session := map[string]interface{}{
		"id":        sessionID,
		"agentMode": agentMode,
		"modelId":   modelID,
		"status":    sessionStatus,
		"_meta": map[string]interface{}{
			"kiro": map[string]interface{}{
				"modeId": agentMode,
				"workflow": map[string]interface{}{
					"workflowId": workflowID,
					"nodeId":     nodeID,
					"nodePath":   nodePath,
					"type":       "step",
				},
			},
		},
	}
	if rootConversationID != "" {
		session["rootConversationId"] = rootConversationID
	}
	writeJSONFixture(t, filepath.Join(sessionDir, "session.json"), session)
	if rootConversationID != "" {
		rootSessionDir := filepath.Join(root, account, rootConversationID)
		if err := os.MkdirAll(rootSessionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeJSONFixture(t, filepath.Join(rootSessionDir, "session.json"), map[string]interface{}{
			"id": rootConversationID, "agentMode": "vibe", "modelId": rootModelID, "status": "idle", "autopilot": true,
		})
		message, err := json.Marshal(map[string]interface{}{
			"id": "message-1", "timestamp": "2026-01-01T00:00:00Z",
			"payload": map[string]string{"reasoningModelId": rootReasoningModelID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rootSessionDir, "messages.jsonl"), append(message, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	workflowDir := filepath.Join(root, account, "workflows", workflowID)
	if err := os.MkdirAll(workflowDir, 0o755); err != nil {
		t.Fatal(err)
	}
	state := map[string]interface{}{
		"workflowId": workflowID,
		"status":     workflowStatus,
		"root": map[string]interface{}{
			"nodeId": workflowID,
			"type":   "sequence",
			"status": workflowStatus,
			"children": []interface{}{
				map[string]interface{}{
					"nodeId":    nodeID,
					"type":      "step",
					"status":    nodeStatus,
					"sessionId": sessionID,
					"agentName": agentMode,
				},
			},
		},
	}
	writeJSONFixture(t, filepath.Join(workflowDir, "workflow-state.json"), state)
}

func writeJSONFixture(t *testing.T, path string, value interface{}) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
