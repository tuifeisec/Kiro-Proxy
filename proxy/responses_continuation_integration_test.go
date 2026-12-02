package proxy

import (
	"fmt"
	json "github.com/goccy/go-json"
	"io"
	"kiro-proxy/converter"
	"kiro-proxy/router"
	"kiro-proxy/store"
	"math"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestKiroResponsesFailureLogUsesAllowlistedDetails(t *testing.T) {
	for _, tc := range []struct {
		provider, endpoint, event, want string
	}{
		{"openai", "/responses", `{"type":"response.failed","response":{"error":{"code":"server_error","message":"PRIVATE_KIRO_STREAM"}}}`, "server_error"},
		{"openai", "/responses", `{"type":"response.completed","response":"PRIVATE_KIRO_STREAM"`, "无法解析上游 Responses 流事件"},
		{"openai", "/chat/completions", `{"choices":[{"delta":{"content":{"PRIVATE_KIRO_STREAM":true}}}]}`, ""},
		{"anthropic", "/messages", `{"type":"error","error":{"type":"overloaded_error","message":"PRIVATE_KIRO_STREAM"}}`, ""},
		{"gemini", "/streamGenerateContent", `{"error":{"code":500,"message":"PRIVATE_KIRO_STREAM"}}`, ""},
	} {
		db := rawResponsesTestDB(t)
		f, _ := rawResponsesTestForwarder(t, db)
		model := rawResponsesTestModel("https://example.invalid", tc.provider, tc.endpoint)
		pre := rawResponsesTestPre(db, model, "/v1/responses", "{}")
		pre.Protocol, pre.Conv = "kiro", &converter.ParsedConversation{ModelID: model.ModelID}
		logPath := filepath.Join(t.TempDir(), "kiro.log")
		logger, err := NewTrafficLogger(logPath, nil, LogOptions{DetailMode: "full"})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := f.wrapKiroStream(t.Context(), &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("data: " + tc.event + "\n\n")),
		}, pre, model, logger, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		logger.Close()
		if err != nil {
			t.Fatal(err)
		}
		logs, err := os.ReadFile(logPath)
		if err != nil || strings.Contains(string(logs), "PRIVATE_KIRO_STREAM") || strings.Contains(string(logs), "upstream_stream") ||
			!strings.Contains(string(logs), "流式失败") || (tc.want != "" && !strings.Contains(string(logs), tc.want)) ||
			(tc.want == "" && strings.Contains(string(logs), "failure_detail")) {
			t.Errorf("%s%s failure log was not sanitized: err=%v logs=%s", tc.provider, tc.endpoint, err, logs)
		}
		rows := rawResponsesUsageItems(t, db)
		if len(rows) != 1 || rows[0].Success || (tc.want != "" && strings.Contains(rows[0].ErrorMessage, "PRIVATE_KIRO_STREAM")) {
			t.Errorf("%s%s failure usage was not settled: %+v", tc.provider, tc.endpoint, rows)
		}
	}
}

func TestKiroResponsesCommittedFailureRecordsAccumulatedUsage(t *testing.T) {
	for _, terminal := range []string{
		`{"type":"response.failed","response":{"id":"resp_failed","error":{"code":"server_error","message":"PRIVATE_KIRO_STREAM"}}}`,
		`{"type":"response.completed","status":"failed","response":{"status":"completed","id":"resp_failed"}}`,
		`{"type":"response.in_progress","response":{"id":"resp_failed","error":{"code":"server_error","message":"PRIVATE_KIRO_STREAM"}}}`,
	} {
		db := rawResponsesTestDB(t)
		f, _ := rawResponsesTestForwarder(t, db)
		model := rawResponsesTestModel("https://example.invalid", "openai", "/responses")
		pre := rawResponsesTestPre(db, model, "/v1/responses", "{}")
		pre.Protocol = "kiro"
		pre.Conv = &converter.ParsedConversation{ModelID: model.ModelID, ConversationID: "kiro-failure-session"}
		stateKey := responsesContinuationStateKeyFor(pre, model, resolveReasoningEffort(pre, model))
		_, generation, err := db.BeginResponsesSession(stateKey)
		if err != nil || stateKey == "" {
			t.Fatalf("begin continuation %q: %v", stateKey, err)
		}
		logger, err := NewTrafficLogger(filepath.Join(t.TempDir(), "kiro.log"), nil, LogOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(logger.Close)
		stream := "data: " + `{"type":"response.created","response":{"usage":{"input_tokens":12,"input_tokens_details":{"cached_tokens":5,"cache_write_tokens":2}}}}` + "\n\n" +
			"data: " + `{"type":"response.output_text.delta","delta":"kept","usage":{"output_tokens":4}}` + "\n\n" +
			"data: " + terminal + "\n\n" +
			"data: " + `{"type":"response.completed","response":{"status":"completed","id":"resp_failed","usage":{"output_tokens":99}}}` + "\n\n"
		resp, err := f.wrapKiroStream(t.Context(), &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(stream)),
		}, pre, model, logger, &converter.ResponsesContinuationResult{
			FullInputJSON: `[{"role":"user","content":"hello"}]`, InputItemCount: 1, StateGeneration: generation,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		rows := rawResponsesUsageItems(t, db)
		if len(rows) != 1 || rows[0].Success || rows[0].InputTokens != 12 || rows[0].OutputTokens != 4 ||
			rows[0].CacheReadTokens != 5 || rows[0].CacheWriteTokens != 2 || strings.Contains(rows[0].ErrorMessage, "PRIVATE_KIRO_STREAM") {
			t.Errorf("committed Kiro failure usage = %+v", rows)
		}
		continuation, err := db.GetResponsesSession(stateKey)
		if err != nil || continuation != nil {
			t.Errorf("failure wrote continuation: %+v, err=%v", continuation, err)
		}
	}
}

func TestKiroResponsesSuccessMeteringMatchesStatsWithCacheWrite(t *testing.T) {
	const usage = `"usage":{"prompt_tokens":1000000,"completion_tokens":1000000,"prompt_tokens_details":{"cache_read_tokens":100000,"cache_write_tokens":50000}}`
	const response = `"response":{"id":"resp_meter"`
	want := localCompatUsage{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 100_000, CacheWriteTokens: 50_000}
	for _, tc := range []struct{ name, terminal string }{
		{"nested usage", response + "," + usage + "}"},
		{"top-level usage", usage + "," + response + "}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testKiroResponsesSuccessMetering(t, tc.terminal, want, 865.3125)
		})
	}
}

func TestKiroResponsesSuccessMeteringCountsCacheMiss(t *testing.T) {
	const terminal = `"response":{"id":"resp_meter","usage":{"prompt_cache_hit_tokens":0,"prompt_cache_miss_tokens":1000000,"completion_tokens":1000000}}`
	testKiroResponsesSuccessMetering(t, terminal, localCompatUsage{InputTokens: 1_000_000, OutputTokens: 1_000_000}, 875)
}

func testKiroResponsesSuccessMetering(t *testing.T, terminal string, want localCompatUsage, wantCredits float64) {
	t.Helper()
	db := rawResponsesTestDB(t)
	f, stats := rawResponsesTestForwarder(t, db)
	model := rawResponsesTestModel("https://example.invalid", "openai", "/responses")
	model.InputPrice, model.OutputPrice, model.CacheInputPrice, model.CacheOutputPrice = 0, 0, 0, 0
	pre := rawResponsesTestPre(db, model, "/generateAssistantResponse", "{}")
	pre.Protocol, pre.Conv = "kiro", &converter.ParsedConversation{ModelID: model.ModelID}
	logger, err := NewTrafficLogger("", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(logger.Close)
	wire := "data: " + `{"type":"response.completed",` + terminal + "}\n\n"
	resp, err := f.wrapKiroStream(t.Context(), &http.Response{
		StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(wire)),
	}, pre, model, logger, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	frames, err := readTypesafeKiroFrames(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	meteringEvents := 0
	for _, frame := range frames {
		if frame.event == "meteringEvent" {
			meteringEvents++
			if got, ok := frame.payload["usage"].(float64); !ok || math.Abs(got-wantCredits) > 1e-9 {
				t.Errorf("meteringEvent credits = %v, want %v", frame.payload["usage"], wantCredits)
			}
		}
	}
	if meteringEvents != 1 {
		t.Errorf("meteringEvent count = %d, want 1", meteringEvents)
	}
	rows := rawResponsesUsageItems(t, db)
	if len(rows) != 1 || !rows[0].Success || rows[0].InputTokens != want.InputTokens || rows[0].OutputTokens != want.OutputTokens ||
		rows[0].CacheReadTokens != want.CacheReadTokens || rows[0].CacheWriteTokens != want.CacheWriteTokens || math.Abs(rows[0].Credits-wantCredits) > 1e-9 {
		t.Errorf("Responses usage = %+v, want %+v and credits %v", rows, want, wantCredits)
	}
	got := stats.Snapshot()
	if got.TotalRequests != 1 || got.TotalErrors != 0 || got.InputTokens != int64(want.InputTokens) || got.OutputTokens != int64(want.OutputTokens) ||
		got.CacheRead != int64(want.CacheReadTokens) || got.CacheWrite != int64(want.CacheWriteTokens) || math.Abs(got.Credits-wantCredits) > 1e-9 {
		t.Errorf("Responses stats = %+v, want %+v and credits %v", got, want, wantCredits)
	}
}

func TestKiroResponsesPrecommitFailureRetainsCRTerminalUsage(t *testing.T) {
	testKiroResponsesFailureUsage(t, "")
}

func TestKiroResponsesGroupRetainsProbeUsageAfterLaterTransportFailure(t *testing.T) {
	testKiroResponsesFailureUsage(t, "transport")
}

func TestKiroResponsesGroupUsesExplicitZeroAfterCommit(t *testing.T) {
	testKiroResponsesFailureUsage(t, "committed zero")
}

func TestKiroResponsesGroupUsesLatestUsageAfterCommit(t *testing.T) {
	for _, failure := range []string{"committed aliases", "committed cache miss", "committed missing"} {
		t.Run(failure, func(t *testing.T) { testKiroResponsesFailureUsage(t, failure) })
	}
}

func testKiroResponsesFailureUsage(t *testing.T, laterFailure string) {
	t.Helper()
	env := newAutoStageIntegrationEnv(t)
	if strings.HasPrefix(laterFailure, "committed ") {
		env.logger.SetOptions(LogOptions{DetailMode: "full"})
	}
	originalMode := GetProxyMode()
	SetProxyMode(ModeForward)
	t.Cleanup(func() { SetProxyMode(originalMode) })
	first := env.models["shared-responses"]
	first.EnableContinuation = true
	first.ReasoningEffort = "low"
	if err := env.db.UpdateModel(first); err != nil {
		t.Fatal(err)
	}
	group := &store.ModelGroup{ID: "kiro-failure-group", Name: "Kiro failure group", Enabled: true, MaxAttempts: 1,
		Members: []store.ModelGroupMember{{ModelID: first.ID}}, ReasoningEffort: "high"}
	secondEffort := "low"
	if laterFailure == "committed aliases" {
		secondEffort = "high"
	}
	models := []*store.Model{first}
	if laterFailure != "" {
		second := configureManualRawModel(t, env, "transport", "Transport", "gpt-network", "openai", "/responses", "https://transport.invalid", "fixture-key")
		second.SupportedReasoningEfforts = []string{secondEffort}
		second.EnableContinuation = true
		if err := env.db.UpdateModel(second); err != nil {
			t.Fatal(err)
		}
		models = append(models, second)
		group.Members = append(group.Members, store.ModelGroupMember{ModelID: second.ID, Priority: 1})
		group.MaxAttempts = 2
	}
	if err := env.db.CreateModelGroup(group); err != nil {
		t.Fatal(err)
	}
	env.server.router.Reload()
	var attempts atomic.Int32
	env.forward.clients[""] = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		attempts.Add(1)
		payload, err := io.ReadAll(req.Body)
		wantEffort := "high"
		if req.URL.Host == "transport.invalid" {
			wantEffort = secondEffort
		}
		if err != nil || !strings.Contains(string(payload), `"effort":"`+wantEffort+`"`) {
			t.Errorf("candidate=%s want effort=%s body=%s err=%v", req.URL.Host, wantEffort, payload, err)
		}
		if req.URL.Host == "transport.invalid" {
			if strings.HasPrefix(laterFailure, "committed ") {
				usage := ""
				switch laterFailure {
				case "committed zero":
					usage = `,"usage":{"prompt_tokens":0,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":0}}`
				case "committed aliases":
					usage = `,"usage":{"prompt_tokens":11,"completion_tokens":2,"prompt_tokens_details":{"cache_read_tokens":4,"cache_write_tokens":1}}`
				case "committed cache miss":
					usage = `,"usage":{"prompt_cache_hit_tokens":0,"prompt_cache_miss_tokens":11}`
				}
				stream := "data: {\"type\":\"response.created\"}\n\n" +
					"data: " + `{"type":"response.failed","response":{"id":"resp_second","status":"failed","error":{"code":"server_error","message":"PRIVATE_SECOND_FAILURE"}` + usage + "}}\n\n"
				return autoGroupMockResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(stream))), nil
			}
			httptrace.ContextClientTrace(req.Context()).WroteRequest(httptrace.WroteRequestInfo{})
			return nil, io.EOF
		}
		stream := "data: " + `{"type":"response.completed","response":{"status":"failed","incomplete_details":{"reason":[]},"usage":{"input_tokens":19,"output_tokens":3,"input_tokens_details":{"cached_tokens":5,"cache_write_tokens":2}}}}` + "\r\r"
		return autoGroupMockResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(stream))), nil
	})}
	rawStageProxy(t, env, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unexpected passthrough for the legacy Kiro request")
		w.WriteHeader(http.StatusBadGateway)
	}))
	req := autoStageIntegrationRequest(t, group.Name, "kiro-failure-session", "hello", nil, false)
	req.URL.Host = "runtime.us-east-1.kiro.dev"
	req.Host = req.URL.Host
	result := serveRawStage(t, env, req)
	wantError := "upstream_forward_failed"
	if strings.HasPrefix(laterFailure, "committed ") {
		wantError = "upstream_stream_interrupted"
	}
	if !strings.Contains(result.Body.String(), wantError) {
		t.Fatalf("expected a controlled Kiro exception: %q", result.Body)
	}
	rows := rawResponsesUsageItems(t, env.db)
	wantAttempts := int32(1)
	if laterFailure != "" {
		wantAttempts = 2
	}
	wantModel, wantStatsModel, wantEffort := first.ID, statsModelID(first), "high"
	wantUsage := localCompatUsage{InputTokens: 19, OutputTokens: 3, CacheReadTokens: 5, CacheWriteTokens: 2}
	switch laterFailure {
	case "committed zero":
		wantModel, wantStatsModel, wantEffort = "transport", "Transport", secondEffort
		wantUsage = localCompatUsage{}
	case "committed aliases":
		wantModel, wantStatsModel, wantEffort = "transport", "Transport", secondEffort
		wantUsage = localCompatUsage{InputTokens: 11, OutputTokens: 2, CacheReadTokens: 4, CacheWriteTokens: 1}
	case "committed cache miss":
		wantModel, wantStatsModel, wantEffort = "transport", "Transport", secondEffort
		wantUsage = localCompatUsage{InputTokens: 11}
	}
	if attempts.Load() != wantAttempts || len(rows) != 1 || rows[0].Success ||
		rows[0].ModelID != wantStatsModel || rows[0].SelectedModelConfigID != wantModel ||
		rows[0].InputTokens != wantUsage.InputTokens || rows[0].OutputTokens != wantUsage.OutputTokens ||
		rows[0].CacheReadTokens != wantUsage.CacheReadTokens || rows[0].CacheWriteTokens != wantUsage.CacheWriteTokens ||
		rows[0].ReasoningEffort != wantEffort || rows[0].RequestedReasoningEffort != "high" || rows[0].ReasoningEffortSource != "group" ||
		(laterFailure == "transport" && !strings.Contains(rows[0].ErrorMessage, "EOF")) ||
		env.forward.affinity.get(group.ID, "kiro-failure-session", time.Now()) != "" {
		t.Fatalf("attempts=%d failure lost usage or created affinity: %+v", attempts.Load(), rows)
	}
	if strings.HasPrefix(laterFailure, "committed ") {
		usageModel := first
		if wantModel != first.ID {
			usageModel = models[1]
		}
		wantCredits := store.CalculateCredits(wantUsage.InputTokens, wantUsage.OutputTokens, wantUsage.CacheReadTokens, wantUsage.CacheWriteTokens, usageModel)
		daily := env.server.stats.GetDailyStats(rows[0].RequestDate, rows[0].RequestDate)
		if len(daily) != 1 || daily[0].ModelID != wantStatsModel || daily[0].Requests != 1 || daily[0].Errors != 1 ||
			daily[0].InputTokens != int64(wantUsage.InputTokens) || daily[0].OutputTokens != int64(wantUsage.OutputTokens) ||
			daily[0].CacheRead != int64(wantUsage.CacheReadTokens) || daily[0].CacheWrite != int64(wantUsage.CacheWriteTokens) ||
			math.Abs(daily[0].Credits-wantCredits) > 1e-12 || math.Abs(rows[0].Credits-wantCredits) > 1e-12 {
			t.Errorf("Kiro settlement: stats=%+v usage=%+v, want credits=%v under %s", daily, rows, wantCredits, wantStatsModel)
		}
		env.logger.Close()
		entries, err := queryLogEntriesByDate(env.logger.filePath, rows[0].RequestDate, 100)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, entry := range entries {
			if entry.Category != "forwarder" || !strings.HasPrefix(entry.Message, "流式失败[responses]") {
				continue
			}
			found = true
			logUsage := wantUsage
			logCredits := wantCredits
			if laterFailure == "committed missing" {
				logUsage, logCredits = localCompatUsage{}, 0
			}
			var detail struct {
				Usage map[string]int `json:"usage"`
				Error string         `json:"failure_detail"`
			}
			if err := json.Unmarshal([]byte(entry.Detail), &detail); err != nil {
				t.Fatalf("decode candidate log detail: %v", err)
			}
			if entry.Model != "Transport" || entry.Status != http.StatusOK || !strings.Contains(entry.Message, "upstream_protocol_failure") ||
				entry.InputTokens != int64(logUsage.InputTokens) || entry.OutputTokens != int64(logUsage.OutputTokens) ||
				entry.CacheReadTokens != int64(logUsage.CacheReadTokens) || entry.CacheWriteTokens != int64(logUsage.CacheWriteTokens) ||
				math.Abs(entry.Credits-logCredits) > 1e-12 || !strings.Contains(detail.Error, "server_error") ||
				strings.Contains(entry.Detail, "PRIVATE_SECOND_FAILURE") ||
				(detail.Usage == nil) != (laterFailure == "committed missing") ||
				detail.Usage["input_tokens"] != logUsage.InputTokens || detail.Usage["output_tokens"] != logUsage.OutputTokens ||
				detail.Usage["cache_read_tokens"] != logUsage.CacheReadTokens || detail.Usage["cache_write_tokens"] != logUsage.CacheWriteTokens {
				t.Errorf("unexpected candidate B failure log: %+v, want usage %+v credits=%v", entry, logUsage, logCredits)
			}
		}
		if !found {
			t.Fatal("candidate B failure log was not written")
		}
	}
	pre := &Preflight{Protocol: "kiro", GroupReasoningEffort: "high", Conv: &converter.ParsedConversation{ConversationID: "kiro-failure-session"}}
	for _, model := range models {
		key := responsesContinuationStateKeyFor(pre, model, resolveReasoningEffort(pre, model))
		if session, err := env.db.GetResponsesSession(key); err != nil || session != nil {
			t.Fatalf("failed candidate %s saved continuation: %+v err=%v", model.ID, session, err)
		}
	}
}

func TestForwardResponsesDynamicContinuationPersistsBeforeEOF(t *testing.T) {
	received := make(chan converter.ResponsesRequest, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request converter.ResponsesRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		received <- request
		id := "response-one"
		if request.PreviousResponseID != "" {
			id = "response-two"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":%q}}\n\n", id)
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"answer\"}\n\n")
		fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"status\":\"completed\"}}\n\n", id)
	}))
	defer upstream.Close()
	db, err := store.Open(filepath.Join(t.TempDir(), "integration.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stats := store.NewStats(db)
	defer stats.Close()
	f := NewForwarder(stats, db)
	defer f.CloseIdleConnections()
	logger, err := NewTrafficLogger("", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer logger.Close()
	model := &store.Model{ID: "model", Provider: "openai", ModelID: "upstream", BaseURL: upstream.URL, Endpoint: "/v1/responses", EnableContinuation: true}
	history := []converter.ParsedHistoryEntry{}
	for turn := 1; turn <= 2; turn++ {
		question := fmt.Sprintf("question-%d", turn)
		conv := &converter.ParsedConversation{ConversationID: "thread", SystemText: "stable policy\nHere is the last user message:\n" + question, History: history, CurrentContent: question}
		pre := &Preflight{Protocol: "kiro", Conv: conv, StartTime: time.Now()}
		pre.usage = newRequestUsageRecorder(db, pre.StartTime, model, "/generateAssistantResponse", "kiro")
		req, _ := http.NewRequest(http.MethodPost, "http://local.invalid/generateAssistantResponse", nil)
		resp, err := f.Forward(req, pre, &router.Route{Model: model}, logger)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		got := <-received
		if got.Instructions != conv.SystemText {
			t.Fatalf("lost current instructions: %+v", got)
		}
		if turn == 2 && (got.PreviousResponseID != "response-one" || len(got.Input) != 1 || got.Input[0].Content != question) {
			t.Fatalf("second request not delta: %+v", got)
		}
		// EOF 返回即能看到状态，无需 sleep 等待后台写入。
		state, err := db.GetResponsesSession(responsesContinuationStateKeyFor(pre, model, ""))
		if err != nil || state == nil || state.ResponseID == "" {
			t.Fatalf("state not visible at EOF: %+v %v", state, err)
		}
		history = append(history, converter.ParsedHistoryEntry{UserContent: question, HasAssistant: true, AssistantContent: "answer"})
	}
}
