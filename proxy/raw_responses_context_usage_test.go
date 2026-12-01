package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"kiro-proxy/converter"
)

func TestKiroRawResponsesContextUsageDecodeGuard(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
		want    bool
	}{
		{name: "plain delta", payload: `{"type":"response.output_text.delta","delta":"ok"}`, want: false},
		{name: "escaped delta falls back", payload: `{"type":"response.output_text.delta","delta":"ok\\n"}`, want: true},
		{name: "completed terminal", payload: `{"type":"response.completed","response":{}}`, want: true},
		{name: "escaped terminal falls back", payload: `{"type":"response\u002ecompleted","response":{}}`, want: true},
		{name: "incomplete terminal with whitespace", payload: `{"type": "response.incomplete","response":{}}`, want: true},
		{name: "failed terminal", payload: `{"type":"response.failed","response":{}}`, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := kiroContextUsageNeedsJSON([]byte(tc.payload)); got != tc.want {
				t.Fatalf("kiroContextUsageNeedsJSON() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestKiroRawResponsesContextUsageEscapedDeltaPreservesWire(t *testing.T) {
	const wire = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\\\\n\"}\n\n"
	var observed []byte
	body := newKiroRawContextUsage(&http.Response{
		Body:   io.NopCloser(strings.NewReader(wire)),
		Header: make(http.Header),
	}, 300000, "text/event-stream", func(raw []byte) {
		observed = append(observed, raw...)
	})
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != wire || string(observed) != wire {
		t.Fatalf("escaped delta changed: got=%q observed=%q want=%q", got, observed, wire)
	}
}

func TestKiroRawResponsesContextUsageEscapedTerminalStillAugments(t *testing.T) {
	const wire = "data: {\"type\":\"response\\u002ecompleted\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":285000,\"output_tokens\":0}}}\n\n"
	body := newKiroRawContextUsage(&http.Response{
		Body:   io.NopCloser(strings.NewReader(wire)),
		Header: make(http.Header),
	}, 300000, "text/event-stream", func([]byte) {})
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), `"kiro:context_usage_percentage":95`) {
		t.Fatalf("escaped terminal was not augmented: %s", got)
	}
}

func TestKiroRawResponsesContextUsage(t *testing.T) {
	oldMode := GetProxyMode()
	SetProxyMode(ModeForward)
	t.Cleanup(func() { SetProxyMode(oldMode) })
	env := newAutoStageIntegrationEnv(t)
	rawStageProxy(t, env, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unexpected official runtime", http.StatusBadGateway)
	}))

	const knownUsage = `{"input_tokens":534572,"output_tokens":72,"input_tokens_details":{"cached_tokens":150000},"vendor_count":90071992547409931234}`
	for _, tc := range []struct {
		name, usage, event, want string
		window, code             int
	}{
		{"below compaction", `{"input_tokens":239969,"output_tokens":1}`, "response.completed", "79.99", 300000, 200},
		{"at compaction", `{"input_tokens":239999,"output_tokens":1}`, "response.completed", "80", 300000, 200},
		{"do not round across threshold", `{"input_tokens":239998,"output_tokens":1}`, "", "79.99966666666667", 300000, 200},
		{"critical", `{"input_tokens":285000,"output_tokens":0}`, "response.completed", "95", 300000, 200},
		{"incident above window", knownUsage, "response.completed", "100", 300000, 200},
		{"incomplete SSE", `{"input_tokens":254900,"output_tokens":100}`, "response.incomplete", "85", 300000, 200},
		{"retain provider number", `{"kiro:context_usage_percentage":85.125}`, "response.completed", "85.125", 0, 200},
		{"replace nonfinite provider number", `{"input_tokens":254900,"output_tokens":100,"kiro:context_usage_percentage":1e400}`, "response.completed", "85", 300000, 200},
		{"replace nonnumeric provider value", `{"input_tokens":254900,"output_tokens":100,"kiro:context_usage_percentage":"not a number"}`, "", "85", 300000, 200},
		{"no usage", "null", "response.completed", "", 300000, 200},
		{"no input", `{"output_tokens":72}`, "", "", 300000, 200},
		{"no output", `{"input_tokens":534572}`, "", "", 300000, 200},
		{"unknown window", knownUsage, "", "", 0, 200},
		{"failed event", knownUsage, "response.failed", "", 300000, 200},
		{"http error", knownUsage, "", "", 300000, 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := "completed"
			if tc.event == "response.incomplete" || tc.event == "response.failed" {
				status = strings.TrimPrefix(tc.event, "response.")
			}
			response := fmt.Sprintf(`{"object":"response","id":"local-response","status":%q,"output":[],"usage":%s,"vendor_field":90071992547409931234}`, status, tc.usage)
			upstreamBody := response
			contentType := "application/json"
			const prefix = ": keepalive\r\nid: 42\r\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\r\n\r\n"
			const suffix = "\r\n\r\ndata: [DONE]\r\n\r\n"
			if tc.event != "" {
				contentType = "text/event-stream"
				upstreamBody = prefix + "event: " + tc.event + "\r\ndata: " + fmt.Sprintf(`{"type":%q,"response":%s,"sequence_number":3}`, tc.event, response) + suffix
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/responses" {
					http.Error(w, "wrong upstream path", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", contentType)
				w.Header().Set("Content-Length", strconv.Itoa(len(upstreamBody)))
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, upstreamBody)
			}))
			defer upstream.Close()
			model := configureManualRawModel(t, env, tc.name, tc.name, "gpt-6-astra1", "openai", "/responses", upstream.URL, "fixture-key")
			model.ContextWindow = tc.window
			if err := env.db.UpdateModel(model); err != nil {
				t.Fatal(err)
			}
			env.server.router.Reload()
			req := manualRawRequest(model.ID, "context-usage-fixture")
			if tc.event == "" {
				req = httptest.NewRequest(http.MethodPost, req.URL.String(), strings.NewReader(strings.Replace(manualRawBody(model.ID, "context-usage-fixture"), `"stream":true`, `"stream":false`, 1)))
			}
			got := serveRawStage(t, env, req)
			wire := got.Body.String()
			if got.Code != tc.code {
				t.Fatalf("status = %d, want %d, body = %s", got.Code, tc.code, wire)
			}
			if length := got.Header().Get("Content-Length"); length != "" && length != strconv.Itoa(len(wire)) {
				t.Errorf("stale Content-Length %s for %d bytes", length, len(wire))
			}
			if tc.want == "" && wire != upstreamBody {
				t.Errorf("unmodified response changed: %s", wire)
			}
			payload := wire
			if tc.event != "" {
				before := prefix + "event: " + tc.event + "\r\ndata: "
				if !strings.HasPrefix(wire, before) || !strings.HasSuffix(wire, suffix) {
					t.Fatalf("SSE framing, order or delta changed: %s", wire)
				}
				payload = strings.TrimSuffix(strings.TrimPrefix(wire, before), suffix)
				var event struct {
					Response json.RawMessage `json:"response"`
					Sequence int             `json:"sequence_number"`
				}
				if err := json.Unmarshal([]byte(payload), &event); err != nil || event.Sequence != 3 {
					t.Fatalf("event fields changed: %s, err=%v", payload, err)
				}
				payload = string(event.Response)
			}
			var decoded struct {
				Usage  map[string]json.RawMessage `json:"usage"`
				Vendor json.RawMessage            `json:"vendor_field"`
			}
			if err := json.Unmarshal([]byte(payload), &decoded); err != nil || string(decoded.Vendor) != "90071992547409931234" {
				t.Fatalf("response fields changed: %s, err=%v", payload, err)
			}
			if value := string(decoded.Usage["kiro:context_usage_percentage"]); value != tc.want {
				t.Errorf("context usage = %q, want %q, response = %s", value, tc.want, payload)
			}
			if tc.usage == knownUsage && (string(decoded.Usage["input_tokens"]) != "534572" || string(decoded.Usage["vendor_count"]) != "90071992547409931234") {
				t.Errorf("token usage fields changed: %s", payload)
			}
			if tc.name == "incident above window" {
				assertContextUsageMatchesModelListAndBilling(t, env, model.ID)
				public := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":true,"input":"hello"}`, model.ID)))
				public.RemoteAddr = "127.0.0.1:12345"
				publicResult := httptest.NewRecorder()
				env.server.handleLocalCompat(publicResult, public, localCompatResponses)
				if publicResult.Code != http.StatusOK || publicResult.Body.String() != upstreamBody {
					t.Errorf("public Responses changed: status=%d, body=%s", publicResult.Code, publicResult.Body.String())
				}
			}
		})
	}
}

func assertContextUsageMatchesModelListAndBilling(t *testing.T, env *autoStageIntegrationEnv, modelID string) {
	t.Helper()
	list := env.server.buildModelsResponse(httptest.NewRequest(http.MethodPost, "/ListAvailableModels", nil))
	defer list.Body.Close()
	var payload struct {
		Models []struct {
			ID          string `json:"modelId"`
			TokenLimits struct {
				Input int `json:"maxInputTokens"`
			} `json:"tokenLimits"`
		} `json:"models"`
	}
	if err := json.NewDecoder(list.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	var window int
	for _, entry := range payload.Models {
		if entry.ID == modelID {
			window = entry.TokenLimits.Input
		}
	}
	if window != 300000 {
		t.Errorf("model list maxInputTokens = %d, want 300000", window)
	}
	rows := rawResponsesUsageItems(t, env.db)
	for _, row := range rows {
		if row.SelectedModelConfigID == modelID {
			if !row.Success || row.InputTokens != 534572 || row.OutputTokens != 72 || row.CacheReadTokens != 150000 {
				t.Errorf("request usage changed: %+v", row)
			}
			return
		}
	}
	t.Error("no request usage for the incident fixture")
}

func TestKiroRawResponsesContextUsageDoesNotDelayDeltas(t *testing.T) {
	oldMode := GetProxyMode()
	SetProxyMode(ModeForward)
	t.Cleanup(func() { SetProxyMode(oldMode) })
	env := newAutoStageIntegrationEnv(t)
	rawStageProxy(t, env, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unexpected official runtime", http.StatusBadGateway)
	}))
	t.Run("LF and multiline terminal", func(t *testing.T) { assertContextUsageStreamsDelta(t, env, '\n') })
	t.Run("CR and multiline terminal", func(t *testing.T) { assertContextUsageStreamsDelta(t, env, '\r') })
}

func assertContextUsageStreamsDelta(t *testing.T, env *autoStageIntegrationEnv, lineEnd byte) {
	t.Helper()
	allowTerminal := make(chan struct{})
	end := string(lineEnd)
	delta := `data: {"type":"response.output_text.delta","delta":"ok"}` + end
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, delta+end)
		w.(http.Flusher).Flush()
		select {
		case <-allowTerminal:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, strings.Join([]string{
			"event: response.completed", `data: {"type":"response.completed",`, ": comment in the middle",
			`data: "response":{"status":"completed","usage":{"input_tokens":254999,"output_tokens":1,"input_tokens_details":{"cached_tokens":150000}}}}`, "", "",
		}, end))
	}))
	defer upstream.Close()
	modelID := fmt.Sprintf("lazy-sse-%d", lineEnd)
	model := configureManualRawModel(t, env, modelID, modelID, "gpt-6-astra1", "openai", "/responses", upstream.URL, "fixture-key")
	model.ContextWindow = 300000
	if err := env.db.UpdateModel(model); err != nil {
		t.Fatal(err)
	}
	env.server.router.Reload()
	server := httptest.NewServer(env.server.proxy)
	defer server.Close()
	proxyURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Post("http://runtime.us-east-1.kiro.dev/v1/responses", "application/json", strings.NewReader(manualRawBody(model.ID, "delta-fixture")))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	if first, err := reader.ReadString(lineEnd); err != nil || first != delta {
		t.Fatalf("delta before upstream terminal = %q, %v", first, err)
	}
	close(allowTerminal)
	rest, err := io.ReadAll(reader)
	if err != nil || !strings.Contains(string(rest), `"kiro:context_usage_percentage":85`) {
		t.Fatalf("terminal after delta = %s, %v", rest, err)
	}
	if !strings.Contains(string(rest), end+": comment in the middle"+end) || !strings.HasSuffix(string(rest), end+end) {
		t.Errorf("multiline SSE framing changed: %q", rest)
	}
}

func TestKiroRawResponsesContextUsageCancellationReleasesUpstream(t *testing.T) {
	upstreamDone := make(chan struct{})
	const delta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, delta)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(upstreamDone)
	}))
	defer upstream.Close()
	db := rawResponsesTestDB(t)
	forward, _ := rawResponsesTestForwarder(t, db)
	model := rawResponsesTestModel(upstream.URL, "openai", "/responses")
	model.ContextWindow = 300000
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	const request = `{"model":"auto","stream":true,"input":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "http://runtime.us-east-1.kiro.dev/v1/responses", strings.NewReader(request)).WithContext(ctx)
	pre := rawResponsesTestPre(db, model, req.URL.Path, request)
	pre.Protocol = "kiro-runtime-responses"
	resp, err := forward.ForwardRawResponses(req, pre, rawResponsesTestRoute(model), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadFull(resp.Body, make([]byte, len(delta))); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Error("cancellation after the delta did not reach the downstream reader")
	}
	_ = resp.Body.Close()
	if active := forward.load.snapshot()[model.ID]; active != 0 {
		t.Errorf("lease still held after cancellation: %d", active)
	}
	select {
	case <-upstreamDone:
	case <-time.After(time.Second):
		t.Error("cancellation did not reach upstream")
	}
}

func TestKiroRawResponsesContextUsageHoldsLeaseWhileJSONIsRead(t *testing.T) {
	t.Run("single model", func(t *testing.T) { assertContextUsageHoldsLeaseWhileJSONIsRead(t, false) })
	t.Run("model group", func(t *testing.T) { assertContextUsageHoldsLeaseWhileJSONIsRead(t, true) })
}

func assertContextUsageHoldsLeaseWhileJSONIsRead(t *testing.T, grouped bool) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"completed","usage":{"input_tokens":285000,"output_tokens":0}}`)
	}))
	defer upstream.Close()
	db := rawResponsesTestDB(t)
	forward, _ := rawResponsesTestForwarder(t, db)
	model := rawResponsesTestModel(upstream.URL, "openai", "/responses")
	model.ContextWindow = 300000
	const request = `{"model":"auto","stream":false,"input":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "http://runtime.us-east-1.kiro.dev/v1/responses", strings.NewReader(request))
	pre := rawResponsesTestPre(db, model, req.URL.Path, request)
	pre.Protocol = "kiro-runtime-responses"
	route := rawResponsesTestRoute(model)
	if grouped {
		route = autoGroupRawRoute(model)
	}
	resp, err := forward.ForwardRawResponses(req, pre, route, autoGroupMockLogger(t))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadFull(resp.Body, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if active := forward.load.snapshot()[model.ID]; active != 1 {
		t.Errorf("lease already released with JSON still pending: %d", active)
	}
	if rest, err := io.ReadAll(resp.Body); err != nil || !strings.Contains(string(rest), `"kiro:context_usage_percentage":95`) {
		t.Fatalf("terminal JSON was not delivered: %s, %v", rest, err)
	}
	if active := forward.load.snapshot()[model.ID]; active != 0 {
		t.Errorf("lease still active after JSON EOF: %d", active)
	}
}

func TestKiroRawResponsesContextUsageObservesOriginalAtLimit(t *testing.T) {
	for _, mediaType := range []string{"application/json", "text/event-stream"} {
		t.Run(mediaType, func(t *testing.T) {
			prefix := `{"status":"completed","usage":{"input_tokens":285000,"output_tokens":72},"vendor_field":"`
			suffix := `"}`
			if mediaType == "text/event-stream" {
				prefix = `data: {"type":"response.completed","response":` + prefix
				suffix += "}\n\n"
			}
			wire := prefix + strings.Repeat("x", localCompatBodyLimit-1-len(prefix)-len(suffix)) + suffix
			db := rawResponsesTestDB(t)
			forward, stats := rawResponsesTestForwarder(t, db)
			model := rawResponsesTestModel("https://fixture.invalid", "openai", "/responses")
			model.ContextWindow = 300000
			lease, ok := forward.load.acquire(model.ID, 1)
			if !ok {
				t.Fatal("cannot acquire test lease")
			}
			ctx := context.WithValue(context.Background(), kiroRawContextUsageRequestKey{}, true)
			usage := newRequestUsageRecorder(db, time.Now(), model, "/v1/responses", "kiro-runtime-responses")
			var outcome converter.StreamOutcome
			resp, err := forward.finalizeRawResponses(ctx, &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {mediaType}}, Body: io.NopCloser(strings.NewReader(wire)),
			}, usage, model, model.Endpoint, lease, func(got converter.StreamOutcome) { outcome = got }, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || len(body) <= localCompatBodyLimit || !strings.Contains(string(body), `"kiro:context_usage_percentage":95.024`) {
				t.Fatalf("percentage did not cross the observation limit: bytes=%d, err=%v", len(body), err)
			}
			if got := stats.Snapshot(); got.TotalRequests != 1 || got.TotalErrors != 0 || got.InputTokens != 285000 || got.OutputTokens != 72 || outcome != converter.StreamOutcomeCompleted {
				t.Errorf("original response did not settle successfully: tokens=%d/%d, errors=%d, outcome=%v", got.InputTokens, got.OutputTokens, got.TotalErrors, outcome)
			}
			if active := forward.load.snapshot()[model.ID]; active != 0 {
				t.Errorf("lease still held after terminal EOF: %d", active)
			}
		})
	}
}

func TestKiroRawResponsesContextUsageBufferedTerminalDoesNotWinClientClose(t *testing.T) {
	const wire = "data: {\"type\":\"response.completed\",\ndata: \"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":285000,\"output_tokens\":72}}}\n\n"
	db := rawResponsesTestDB(t)
	forward, stats := rawResponsesTestForwarder(t, db)
	model := rawResponsesTestModel("https://fixture.invalid", "openai", "/responses")
	model.ContextWindow = 300000
	lease, ok := forward.load.acquire(model.ID, 1)
	if !ok {
		t.Fatal("cannot acquire test lease")
	}
	ctx := context.WithValue(context.Background(), kiroRawContextUsageRequestKey{}, true)
	usage := newRequestUsageRecorder(db, time.Now(), model, "/v1/responses", "kiro-runtime-responses")
	var outcome converter.StreamOutcome
	resp, err := forward.finalizeRawResponses(ctx, &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire)),
	}, usage, model, model.Endpoint, lease, func(got converter.StreamOutcome) { outcome = got }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadFull(resp.Body, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if stats.Snapshot().TotalErrors != 0 || outcome != converter.StreamOutcomeClientCanceled || forward.load.snapshot()[model.ID] != 0 {
		t.Errorf("buffered upstream terminal overruled downstream close: outcome=%v, stats=%+v", outcome, stats.Snapshot())
	}
}
