package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const maxKiroSessionStateBytes = 4 << 20

// shortcut: inspect only the last 8 MiB; raise this if Kiro moves the model marker farther from EOF.
const maxKiroMessagesBytes = 8 << 20

// kiroSessionRouting reads Kiro's local session metadata without changing any
// Kiro files. It is deliberately fail-closed: a request is routable only when
// one active child session has one active workflow node with a known duty.
type kiroSessionRouting struct {
	root string

	mu       sync.RWMutex
	rootAuto map[string]struct{}
}

type kiroSessionMatch struct {
	WorkflowID    string
	NodeID        string
	NodePath      string
	TaskType      string
	AgentMode     string
	ExecutionID   string
	AgentName     string
	Source        string
	AutoRequested bool
	AutoSource    string
	AutoReason    string
}

type kiroSessionFile struct {
	ID                 string `json:"id"`
	AgentMode          string `json:"agentMode"`
	ModelID            string `json:"modelId"`
	RootConversationID string `json:"rootConversationId"`
	Status             string `json:"status"`
	Meta               struct {
		Kiro struct {
			ModeID   string `json:"modeId"`
			Workflow struct {
				WorkflowID string          `json:"workflowId"`
				NodeID     string          `json:"nodeId"`
				NodePath   json.RawMessage `json:"nodePath"`
				Type       string          `json:"type"`
			} `json:"workflow"`
		} `json:"kiro"`
	} `json:"_meta"`
}

type kiroWorkflowState struct {
	WorkflowID string           `json:"workflowId"`
	Status     string           `json:"status"`
	Root       kiroWorkflowNode `json:"root"`
}

type kiroWorkflowNode struct {
	NodeID    string             `json:"nodeId"`
	Type      string             `json:"type"`
	Status    string             `json:"status"`
	SessionID string             `json:"sessionId"`
	AgentName string             `json:"agentName"`
	Children  []kiroWorkflowNode `json:"children"`
}

func newKiroSessionRouting(root string) *kiroSessionRouting {
	return &kiroSessionRouting{root: strings.TrimSpace(root), rootAuto: make(map[string]struct{})}
}

// observeRequest remembers the model identity that the proxy actually saw at
// the legacy root. Kiro may write the resolved concrete model back into the
// session after an Auto response, so that write-back cannot by itself revoke
// an Auto request observed at the root.
func (r *kiroSessionRouting) observeRequest(conversationID, modelID string) {
	if r == nil {
		return
	}
	conversationID = strings.TrimSpace(conversationID)
	if !safeKiroSessionID(conversationID) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rootAuto == nil {
		r.rootAuto = make(map[string]struct{})
	}
	if strings.EqualFold(strings.TrimSpace(modelID), "auto") {
		r.rootAuto[conversationID] = struct{}{}
		return
	}
	// A concrete request for the same conversation is the only request that
	// can explicitly replace a previously observed root Auto selection. A
	// concrete child has a different conversation ID and leaves the root mark.
	delete(r.rootAuto, conversationID)
}

func (r *kiroSessionRouting) autoObserved(conversationID string) bool {
	if r == nil {
		return false
	}
	conversationID = strings.TrimSpace(conversationID)
	if !safeKiroSessionID(conversationID) {
		return false
	}
	r.mu.RLock()
	_, ok := r.rootAuto[conversationID]
	r.mu.RUnlock()
	return ok
}

func defaultKiroSessionRoot() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".kiro", "sessions")
}

// lookup returns one duty-bearing, currently executing child session. The
// second result is a stable diagnostic category and never contains file data.
func (r *kiroSessionRouting) lookup(conversationID string) (kiroSessionMatch, string) {
	conversationID = strings.TrimSpace(conversationID)
	if !safeKiroSessionID(conversationID) {
		return kiroSessionMatch{}, "conversation_id_unavailable"
	}
	if r == nil || r.root == "" {
		return kiroSessionMatch{}, "session_root_unavailable"
	}

	accounts, err := os.ReadDir(r.root)
	if err != nil {
		return kiroSessionMatch{}, "session_root_unavailable"
	}

	var matches []kiroSessionMatch
	ended := false
	for _, account := range accounts {
		if !account.IsDir() {
			continue
		}
		sessionPath := filepath.Join(r.root, account.Name(), conversationID, "session.json")
		raw, err := readKiroJSONFile(sessionPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return kiroSessionMatch{}, "session_read_failed"
		}
		var session kiroSessionFile
		if err := json.Unmarshal(raw, &session); err != nil {
			return kiroSessionMatch{}, "session_read_failed"
		}
		if strings.TrimSpace(session.ID) != conversationID {
			continue
		}
		if !isKiroActiveStatus(session.Status) {
			ended = true
			continue
		}

		workflow := session.Meta.Kiro.Workflow
		workflowID := strings.TrimSpace(workflow.WorkflowID)
		nodeID := strings.TrimSpace(workflow.NodeID)
		nodePath, err := decodeKiroNodePath(workflow.NodePath)
		if err != nil || !safeKiroPathID(workflowID) || nodeID == "" || len(nodePath) == 0 {
			return kiroSessionMatch{}, "workflow_identity_unavailable"
		}
		if nodePath[0] != workflowID {
			return kiroSessionMatch{}, "workflow_identity_invalid"
		}

		statePath := filepath.Join(r.root, account.Name(), "workflows", workflowID, "workflow-state.json")
		stateRaw, err := readKiroJSONFile(statePath)
		if err != nil {
			return kiroSessionMatch{}, "workflow_state_unavailable"
		}
		var state kiroWorkflowState
		if err := json.Unmarshal(stateRaw, &state); err != nil {
			return kiroSessionMatch{}, "workflow_state_read_failed"
		}
		if strings.TrimSpace(state.WorkflowID) != workflowID || !isKiroActiveStatus(state.Status) {
			ended = true
			continue
		}
		if !workflowNodeIsActive(state.Root, conversationID, nodeID) {
			ended = true
			continue
		}
		autoRequested, autoSource, autoReason := r.autoEvidence(account.Name(), session)

		agentMode := strings.TrimSpace(session.AgentMode)
		if agentMode == "" {
			agentMode = strings.TrimSpace(session.Meta.Kiro.ModeID)
		}
		if taskType, ok := kiroSessionDuty(agentMode, nodeID); ok {
			matches = append(matches, kiroSessionMatch{
				WorkflowID:    workflowID,
				NodeID:        nodeID,
				NodePath:      strings.Join(nodePath, "/"),
				TaskType:      taskType,
				AgentMode:     agentMode,
				ExecutionID:   conversationID,
				AgentName:     strings.TrimSpace(findWorkflowAgent(state.Root, conversationID, nodeID)),
				Source:        "session_state",
				AutoRequested: autoRequested,
				AutoSource:    autoSource,
				AutoReason:    autoReason,
			})
			continue
		}
		return kiroSessionMatch{}, "unknown_node"
	}

	switch len(matches) {
	case 1:
		return matches[0], ""
	case 2, 3:
		return kiroSessionMatch{}, "ambiguous_session"
	case 0:
		if ended {
			return kiroSessionMatch{}, "session_not_active"
		}
		return kiroSessionMatch{}, "session_not_found"
	default:
		return kiroSessionMatch{}, "ambiguous_session"
	}
}

func (r *kiroSessionRouting) autoEvidence(account string, session kiroSessionFile) (bool, string, string) {
	if strings.EqualFold(strings.TrimSpace(session.ModelID), "auto") {
		return true, "child_session", ""
	}
	rootID := strings.TrimSpace(session.RootConversationID)
	if !safeKiroSessionID(rootID) {
		return false, "", "root_conversation_unavailable"
	}
	if r.autoObserved(rootID) || r.autoObserved(session.ID) {
		return true, "request_observed", ""
	}
	rootDir := filepath.Join(r.root, account, rootID)
	rootRaw, err := readKiroJSONFile(filepath.Join(rootDir, "session.json"))
	if err != nil {
		return false, "", "root_session_unavailable"
	}
	var rootSession kiroSessionFile
	if err := json.Unmarshal(rootRaw, &rootSession); err != nil || strings.TrimSpace(rootSession.ID) != rootID {
		return false, "", "root_session_read_failed"
	}
	latest, err := latestKiroReasoningModelID(filepath.Join(rootDir, "messages.jsonl"))
	if err == nil && latest != "" {
		if isKiroAutoModelID(latest) {
			return true, "root_session", ""
		}
		return false, "root_session", "root_model_manual"
	}
	if strings.EqualFold(strings.TrimSpace(rootSession.ModelID), "auto") {
		return true, "root_session", ""
	}
	if err != nil {
		return false, "root_session", "root_messages_unavailable"
	}
	return false, "root_session", "root_auto_unproven"
}

func isKiroAutoModelID(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return value == "auto" || value == "qdev::auto"
}

func latestKiroReasoningModelID(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	offset := int64(0)
	if info.Size() > maxKiroMessagesBytes {
		offset = info.Size() - maxKiroMessagesBytes
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxKiroMessagesBytes+1))
	if err != nil {
		return "", err
	}
	if len(raw) > maxKiroMessagesBytes {
		return "", fmt.Errorf("kiro messages exceed %d bytes", maxKiroMessagesBytes)
	}
	lines := bytes.Split(raw, []byte{'\n'})
	if offset > 0 && len(lines) > 0 {
		lines = lines[1:]
	}
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 {
			continue
		}
		if modelID, ok := findKiroReasoningModelID(line); ok {
			return strings.TrimSpace(modelID), nil
		}
	}
	return "", nil
}

func findKiroReasoningModelID(raw []byte) (string, bool) {
	const key = "reasoningModelId"
	for offset := 0; offset < len(raw); {
		index := bytes.IndexByte(raw[offset:], '"')
		if index < 0 {
			return "", false
		}
		start := offset + index
		end, ok := kiroJSONStringEnd(raw, start)
		if !ok {
			return "", false
		}
		if bytes.Equal(raw[start+1:end], []byte(key)) {
			valueStart := end + 1
			for valueStart < len(raw) && (raw[valueStart] == ' ' || raw[valueStart] == '\t' || raw[valueStart] == '\r' || raw[valueStart] == '\n') {
				valueStart++
			}
			if valueStart < len(raw) && raw[valueStart] == ':' {
				valueStart++
				for valueStart < len(raw) && (raw[valueStart] == ' ' || raw[valueStart] == '\t' || raw[valueStart] == '\r' || raw[valueStart] == '\n') {
					valueStart++
				}
				if valueStart < len(raw) && raw[valueStart] == '"' {
					valueEnd, ok := kiroJSONStringEnd(raw, valueStart)
					if !ok {
						return "", false
					}
					var value string
					if err := json.Unmarshal(raw[valueStart:valueEnd+1], &value); err == nil {
						return value, true
					}
				}
			}
		}
		offset = end + 1
	}
	return "", false
}

func kiroJSONStringEnd(raw []byte, start int) (int, bool) {
	for i := start + 1; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			i++
		case '"':
			return i, true
		}
	}
	return 0, false
}

func readKiroJSONFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	limited := io.LimitReader(file, maxKiroSessionStateBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxKiroSessionStateBytes {
		return nil, fmt.Errorf("kiro session state exceeds %d bytes", maxKiroSessionStateBytes)
	}
	return raw, nil
}

func safeKiroSessionID(value string) bool {
	if !strings.HasPrefix(value, "sess_") || len(value) > 128 {
		return false
	}
	return safeKiroPathID(value)
}

func safeKiroPathID(value string) bool {
	if strings.TrimSpace(value) == "" || len(value) > 128 {
		return false
	}
	if value == "." || value == ".." {
		return false
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func decodeKiroNodePath(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, errors.New("missing node path")
	}
	var path []string
	if err := json.Unmarshal(raw, &path); err != nil {
		return nil, err
	}
	for i := range path {
		path[i] = strings.TrimSpace(path[i])
		if path[i] == "" || strings.ContainsAny(path[i], "\x00\r\n") {
			return nil, errors.New("invalid node path")
		}
	}
	return path, nil
}

func isKiroActiveStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "running", "in_progress":
		return true
	default:
		return false
	}
}

func workflowNodeIsActive(node kiroWorkflowNode, sessionID, nodeID string) bool {
	if strings.TrimSpace(node.SessionID) == sessionID && strings.TrimSpace(node.NodeID) == nodeID {
		return isKiroActiveStatus(node.Status)
	}
	for _, child := range node.Children {
		if workflowNodeIsActive(child, sessionID, nodeID) {
			return true
		}
	}
	return false
}

func findWorkflowAgent(node kiroWorkflowNode, sessionID, nodeID string) string {
	if strings.TrimSpace(node.SessionID) == sessionID && strings.TrimSpace(node.NodeID) == nodeID {
		return node.AgentName
	}
	for _, child := range node.Children {
		if agent := findWorkflowAgent(child, sessionID, nodeID); agent != "" {
			return agent
		}
	}
	return ""
}

// kiroSessionDuty is intentionally an allow-list of stable Kiro workflow
// nodes. Generic nodes such as "run" are ambiguous and stay on default.
func kiroSessionDuty(agentMode, nodeID string) (string, bool) {
	mode := strings.ToLower(strings.TrimSpace(agentMode))
	node := strings.ToLower(strings.TrimSpace(nodeID))
	switch {
	case mode == "wf-workflow-creator" && node == "create-workflow":
		return "orchestration", true
	case mode == "wf-planner" && node == "investigate":
		return "investigation", true
	case mode == "wf-planner" && node == "plan":
		return "implementation_plan", true
	case mode == "wf-design" && node == "requirements":
		return "requirements", true
	case mode == "wf-design" && (node == "design" || node == "startup-design" || node == "native-design" || node == "design-fix"):
		return "design", true
	case mode == "wf-design-reviewer" && (node == "design-review" || node == "design-recheck"):
		return "design_review", true
	case mode == "wf-code-reviewer" && node == "review":
		return "code_review", true
	case (mode == "semantic_reviewer" || mode == "semantic-reviewer") && (node == "review" || node == "independent-review" || node == "fidelity-review" || node == "logic-review" || node == "native-review" || node == "native-semantic-review"):
		return "semantic_review", true
	case mode == "wf-review-aggregator" && node == "aggregate":
		return "review_synthesis", true
	case mode == "wf-review-aggregator" && (node == "code-aggregate" || node == "joint-gate"):
		return "review_verdict", true
	case mode == "wf-pr-submitter" && node == "submit":
		return "pr_lifecycle", true
	case mode == "wf-pr-responder" && node == "respond":
		return "pr_lifecycle", true
	case mode == "wf-coder":
		switch node {
		case "setup", "prepare", "protect-baseline", "design-file-gate", "cleanup", "restore", "finalize":
			return "routine_support", true
		case "code", "implement", "native-code", "native-implementation", "repair", "investigate-fix", "root-cause-code":
			return "implementation", true
		case "verify", "validate", "native-code-verify", "test-and-checks", "controlled-acceptance", "quiet-runtime-acceptance", "local-runtime-acceptance", "stop-and-verify", "start-and-verify", "verify-finalize":
			return "validation", true
		case "restart-and-verify":
			return "operations", true
		case "final-audit", "delivery-audit":
			return "delivery_audit", true
		}
	}
	return "", false
}
