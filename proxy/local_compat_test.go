package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"kiro-proxy/store"
)

func TestLocalCompatResponsesGroupDoesNotReplayWrittenTransportFailure(t *testing.T) {
	for _, failure := range []string{"written", "headers written", "SSE read", "invalid terminal before commit", "written custom Responses URL"} {
		t.Run(failure, func(t *testing.T) {
			testLocalCompatResponsesGroupReplayBoundary(t, failure)
		})
	}
}

func TestLocalCompatResponsesGroupRedactsProbeFailure(t *testing.T) {
	testLocalCompatResponsesGroupReplayBoundary(t, "explicit SSE failure")
}

func TestLocalCompatResponsesGroupDoesNotAffinitizeFailedCompletedEnvelope(t *testing.T) {
	for _, failure := range []string{"nested failure after commit", "top-level failure after commit", "in-progress failure after commit", "custom path failure after commit"} {
		t.Run(failure, func(t *testing.T) { testLocalCompatResponsesGroupReplayBoundary(t, failure) })
	}
}

func TestLocalCompatResponsesGroupKeepsUsageOfLastRejectedCompletedEnvelope(t *testing.T) {
	testLocalCompatResponsesGroupReplayBoundary(t, "nested failure before commit")
}

func TestLocalCompatResponsesGroupKeepsProbeUsageAfterLaterTransportFailure(t *testing.T) {
	testLocalCompatResponsesGroupReplayBoundary(t, "transport failure after explicit SSE failure")
}

func TestLocalCompatResponsesSuccessUsesTopLevelUsageWhenNestedIsEmpty(t *testing.T) {
	for _, tc := range []struct {
		nested  string
		in, out int
	}{
		{`null`, 11, 7},
		{`{}`, 11, 7},
		{`{"input_tokens":2,"output_tokens":3}`, 2, 3},
		{`{"input_tokens":0,"output_tokens":0}`, 0, 0},
	} {
		t.Run(tc.nested, func(t *testing.T) {
			env := newAutoStageIntegrationEnv(t)
			env.server.forwarder = env.forward
			configureManualRawModel(t, env, "only", "Only", "gpt-only", "openai", "/responses", "https://only.invalid", "fixture-key")
			wire := "data: " + `{"type":"response.completed","usage":{"input_tokens":11,"output_tokens":7},"response":{"id":"resp_done","usage":` + tc.nested + "}}\n\n"
			env.forward.clients[""] = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return autoGroupMockResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(wire))), nil
			})}
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"Only","stream":true,"input":"hello"}`))
			req.RemoteAddr = "127.0.0.1:12345"
			recorder := httptest.NewRecorder()
			env.server.handleLocalCompat(recorder, req, localCompatResponses)
			rows := rawResponsesUsageItems(t, env.db)
			if recorder.Code != http.StatusOK || recorder.Body.String() != wire || len(rows) != 1 || !rows[0].Success ||
				rows[0].InputTokens != tc.in || rows[0].OutputTokens != tc.out {
				t.Fatalf("status=%d wire=%s usage=%+v", recorder.Code, recorder.Body, rows)
			}
		})
	}
}

func TestLocalCompatResponsesSettlesTerminalUsageAfterProgress(t *testing.T) {
	for _, tc := range []struct {
		name, terminal                         string
		input, output, cacheRead, write, speed int
	}{
		{"missing", `{"status":"completed"}`, 12, 100, 2, 4, 40},
		{"null", `{"status":"completed","usage":null}`, 12, 100, 2, 4, 40},
		{"empty", `{"status":"completed","usage":{}}`, 0, 0, 0, 0, -1},
		{"explicit zero", `{"status":"completed","usage":{"input_tokens":0,"output_tokens":0}}`, 0, 0, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newAutoStageIntegrationEnv(t)
			env.server.forwarder = env.forward
			configureManualRawModel(t, env, "only", "Only", "gpt-only", "openai", "/responses", "https://only.invalid", "fixture-key")
			wire := "data: " + `{"type":"response.in_progress","usage":{"output_tokens":100,"input_tokens_details":{"cached_tokens":2}},"response":{"usage":{"input_tokens":12,"input_tokens_details":{"cache_write_tokens":4},"output_tokens_details":{"reasoning_tokens":60}}}}` + "\n\n" +
				"event: message\ndata: " + tc.terminal + "\n\n"
			env.forward.clients[""] = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return autoGroupMockResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(wire))), nil
			})}
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"Only","stream":true,"input":"hello"}`))
			req.RemoteAddr = "127.0.0.1:12345"
			recorder := httptest.NewRecorder()
			env.server.handleLocalCompat(recorder, req, localCompatResponses)
			rows := rawResponsesUsageItems(t, env.db)
			if len(rows) != 1 || rows[0].SpeedOutputTokens != tc.speed || (tc.input == 0 && rows[0].Credits != 0) {
				t.Errorf("SDK speed or credits mismatch: %+v", rows)
			}
			if recorder.Code != http.StatusOK || recorder.Body.String() != wire || len(rows) != 1 || !rows[0].Success ||
				rows[0].InputTokens != tc.input || rows[0].OutputTokens != tc.output ||
				rows[0].CacheReadTokens != tc.cacheRead || rows[0].CacheWriteTokens != tc.write {
				t.Fatalf("status=%d wire=%s usage=%+v", recorder.Code, recorder.Body, rows)
			}
		})
	}
}

func TestLocalCompatResponsesSingleModelKeepsLatestProbeUsageAcrossRetries(t *testing.T) {
	const firstUsage = `{"input_tokens":19,"output_tokens":3,"input_tokens_details":{"cached_tokens":5,"cache_write_tokens":2}}`
	for _, tc := range []struct {
		name, secondUsage, detail string
		want                      localCompatUsage
	}{
		{"transport failure keeps probe usage", "", "EOF", localCompatUsage{InputTokens: 19, OutputTokens: 3, CacheReadTokens: 5, CacheWriteTokens: 2}},
		{"newer usage replaces the prior snapshot", `{"input_tokens":12,"output_tokens":7,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":1}}`, "code=server_error",
			localCompatUsage{InputTokens: 12, OutputTokens: 7, CacheReadTokens: 2, CacheWriteTokens: 1}},
		{"cache miss replaces the prior snapshot", `{"prompt_cache_hit_tokens":0,"prompt_cache_miss_tokens":11}`, "code=server_error",
			localCompatUsage{InputTokens: 11}},
		{"explicit zero replaces the prior snapshot", `{"input_tokens":0,"output_tokens":0,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0}}`, "code=server_error",
			localCompatUsage{}},
		{"null usage keeps the prior snapshot", `null`, "code=server_error",
			localCompatUsage{InputTokens: 19, OutputTokens: 3, CacheReadTokens: 5, CacheWriteTokens: 2}},
		{"empty usage keeps the prior snapshot", `{}`, "code=server_error",
			localCompatUsage{InputTokens: 19, OutputTokens: 3, CacheReadTokens: 5, CacheWriteTokens: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newAutoStageIntegrationEnv(t)
			env.server.forwarder = env.forward
			model := configureManualRawModel(t, env, "only", "Only", "gpt-only", "openai", "/responses", "https://only.invalid", "fixture-key")
			calls := 0
			env.forward.clients[""] = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				usage := firstUsage
				if calls > 1 {
					usage = tc.secondUsage
					if usage == "" {
						httptrace.ContextClientTrace(req.Context()).WroteRequest(httptrace.WroteRequestInfo{})
						return nil, io.EOF
					}
				}
				wire := "data: " + `{"type":"response.failed","response":{"error":{"code":"server_error"},"usage":` + usage + "}}\n\n"
				return autoGroupMockResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(wire))), nil
			})}
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"Only","stream":true,"input":"hello"}`))
			req.RemoteAddr = "127.0.0.1:12345"
			recorder := httptest.NewRecorder()
			env.server.handleLocalCompat(recorder, req, localCompatResponses)
			rows := rawResponsesUsageItems(t, env.db)
			if calls != 2 || recorder.Code != http.StatusBadGateway || len(rows) != 1 || rows[0].Success ||
				rows[0].SelectedModelConfigID != model.ID || !strings.Contains(rows[0].ErrorMessage, tc.detail) ||
				rows[0].InputTokens != tc.want.InputTokens || rows[0].OutputTokens != tc.want.OutputTokens ||
				rows[0].CacheReadTokens != tc.want.CacheReadTokens || rows[0].CacheWriteTokens != tc.want.CacheWriteTokens {
				t.Fatalf("calls=%d status=%d wire=%s usage=%+v", calls, recorder.Code, recorder.Body, rows)
			}
		})
	}
}

type localCompatCancelOnWrite struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w localCompatCancelOnWrite) Write(p []byte) (int, error) {
	n, _ := w.ResponseRecorder.Write(p)
	w.cancel()
	return n, io.ErrClosedPipe
}

func TestLocalCompatResponsesFailureWinsOverDownstreamCancel(t *testing.T) {
	env := newAutoStageIntegrationEnv(t)
	env.server.forwarder = env.forward
	model := configureManualRawModel(t, env, "first", "First", "gpt-first", "openai", "/v1/responses", "https://first.invalid", "first-key")
	group := &store.ModelGroup{ID: "failure-group", Name: "Failure group", Enabled: true, MaxAttempts: 1,
		Members: []store.ModelGroupMember{{ModelID: model.ID}}}
	if err := env.db.CreateModelGroup(group); err != nil {
		t.Fatal(err)
	}
	env.server.router.Reload()
	const wire = "data: {\"type\":\"response.created\"}\r\r" +
		"data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"message\":\"PRIVATE_CANCEL_FAILURE\"},\"usage\":{\"output_tokens\":7}}}\r"
	env.forward.clients[""] = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return autoGroupMockResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(wire))), nil
	})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const body = `{"model":"Failure group","stream":true,"input":"hello"}`
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:12345"
	key := localCompatAffinityID("", []byte(body), localCompatResponses)
	env.forward.affinity.set(group.ID, key, model.ID, time.Now())
	recorder := httptest.NewRecorder()
	env.server.handleLocalCompat(localCompatCancelOnWrite{recorder, cancel}, req, localCompatResponses)
	rows := rawResponsesUsageItems(t, env.db)
	if recorder.Code != http.StatusOK || recorder.Body.String() != wire || len(rows) != 1 || rows[0].Success ||
		rows[0].OutputTokens != 7 || !strings.Contains(rows[0].ErrorMessage, errLocalCompatStreamProtocol.Error()) ||
		strings.Contains(rows[0].ErrorMessage, "PRIVATE_CANCEL_FAILURE") ||
		env.forward.affinity.get(group.ID, key, time.Now()) != "" {
		t.Fatalf("observed failure lost after cancel: code=%d wire=%q usage=%+v", recorder.Code, recorder.Body, rows)
	}
}

func TestLocalCompatResponsesSettlesFinalSSELineAtReadEnd(t *testing.T) {
	const prefix = "data: {\"type\":\"response.created\"}\n\n"
	const complete = prefix + "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_end\",\"usage\":{\"output_tokens\":4}}}\n"
	recorder := httptest.NewRecorder()
	recorder.Header().Set("Content-Type", "text/event-stream")
	usage, err := copyLocalCompatResponse(t.Context(), recorder, strings.NewReader(complete), localCompatResponses)
	if err != nil || usage.OutputTokens != 4 || recorder.Body.String() != complete {
		t.Errorf("copy completed: usage=%+v err=%v wire=%q", usage, err, recorder.Body)
	}
	body, usage, err := aggregateResponsesSSE(strings.NewReader(complete))
	if err != nil || usage.OutputTokens != 4 || !strings.Contains(string(body), "resp_end") {
		t.Errorf("aggregate completed: usage=%+v err=%v body=%s", usage, err, body)
	}
	const failed = prefix + "data: {\"type\":\"response.failed\",\"response\":{\"usage\":{\"output_tokens\":5}}}"
	interrupted := io.MultiReader(strings.NewReader(failed), iotest.ErrReader(io.ErrUnexpectedEOF))
	_, usage, err = aggregateResponsesSSE(interrupted)
	if !errors.Is(err, errLocalCompatStreamProtocol) || usage.OutputTokens != 5 {
		t.Errorf("aggregate failed: usage=%+v err=%v", usage, err)
	}
}

func testLocalCompatResponsesGroupReplayBoundary(t *testing.T, failure string) {
	t.Helper()
	env := newAutoStageIntegrationEnv(t)
	env.server.forwarder = env.forward
	first := configureManualRawModel(t, env, "first", "First", "gpt-first", "openai", "/v1/responses", "https://first.invalid", "first-key")
	second := configureManualRawModel(t, env, "second", "Second", "gpt-second", "openai", "/v1/responses", "https://second.invalid", "second-key")
	customPath := failure == "written custom Responses URL" || failure == "custom path failure after commit"
	if customPath {
		first.DisableAutoSuffix, first.BaseURL, first.Endpoint = true, "https://first.invalid/custom", "/chat/completions"
		if err := env.db.UpdateModel(first); err != nil {
			t.Fatal(err)
		}
	}
	group := &store.ModelGroup{ID: "test-group", Name: "Test group", Enabled: true, MaxAttempts: 2,
		Members: []store.ModelGroupMember{{ModelID: first.ID}, {ModelID: second.ID, Priority: 1}}}
	if err := env.db.CreateModelGroup(group); err != nil {
		t.Fatal(err)
	}
	env.server.router.Reload()
	var calls []string
	failedEvent := "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":17},\"usage\":{\"output_tokens\":3}}}\r\r"
	if failure == "top-level failure after commit" {
		failedEvent = "data: {\"type\":\"response.completed\",\"status\":17,\"error\":{\"code\":\"server_error\"},\"response\":{\"status\":\"completed\",\"usage\":{\"output_tokens\":3}}}\r\r"
	} else if failure == "in-progress failure after commit" {
		failedEvent = "data: {\"type\":\"response.in_progress\",\"response\":{\"error\":{\"code\":\"server_error\"},\"usage\":{\"output_tokens\":3}}}\r\r" +
			autoGroupCompletedRaw
	}
	failedStream := "data: {\"type\":\"response.created\"}\r\r" + failedEvent
	env.server.forwarder.clients[""] = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.URL.Host)
		if failure == "transport failure after explicit SSE failure" {
			if req.URL.Host == "first.invalid" {
				wire := "data: " + `{"type":"response.failed","response":{"status":"failed","usage":{"input_tokens":19,"output_tokens":3,"input_tokens_details":{"cached_tokens":5,"cache_write_tokens":2}}}}` + "\n\n"
				return autoGroupMockResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(wire))), nil
			}
			httptrace.ContextClientTrace(req.Context()).WroteRequest(httptrace.WroteRequestInfo{})
			return nil, io.EOF
		}
		if failure == "explicit SSE failure" {
			return autoGroupMockResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(
				"data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_error\",\"message\":\"PRIVATE_PROBE_MESSAGE\"}}}\n\n"))), nil
		}
		if failure == "nested failure before commit" {
			return autoGroupMockResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(failedEvent))), nil
		}
		if req.URL.Host == "first.invalid" {
			if customPath {
				body, err := io.ReadAll(req.Body)
				if err != nil || req.URL.Path != "/custom" || !strings.Contains(string(body), `"input":"hello"`) || strings.Contains(string(body), `"messages"`) {
					t.Errorf("issued request path=%q body=%s err=%v", req.URL.Path, body, err)
				}
			}
			trace := httptrace.ContextClientTrace(req.Context())
			switch failure {
			case "SSE read":
				return autoGroupMockResponse(req, http.StatusOK, &fixedErrorBody{err: io.ErrUnexpectedEOF}), nil
			case "invalid terminal before commit":
				stream := "data: {\"type\":\"response.completed\",\"response\":{},\"usage\":{\"output_tokens\":3}}\r\r"
				return autoGroupMockResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(stream))), nil
			case "nested failure after commit", "top-level failure after commit", "in-progress failure after commit", "custom path failure after commit":
				if customPath {
					// Some custom transports return an SSE body without attaching the outbound request.
					return autoGroupMockResponse(nil, http.StatusOK, io.NopCloser(strings.NewReader(failedStream))), nil
				}
				return autoGroupMockResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(failedStream))), nil
			case "headers written":
				if trace.WroteHeaders != nil {
					trace.WroteHeaders()
				}
			default:
				trace.WroteRequest(httptrace.WroteRequestInfo{})
			}
			return nil, io.EOF
		}
		return autoGroupMockResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(autoGroupCompletedRaw))), nil
	})}
	const body = `{"model":"Test group","stream":true,"input":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:12345"
	recorder := httptest.NewRecorder()
	env.server.handleLocalCompat(recorder, req, localCompatResponses)
	wantStatus, wantCalls, wantDetail := http.StatusBadGateway, 1, "EOF"
	if failure == "explicit SSE failure" {
		wantCalls, wantDetail = 2, "code=server_error"
	} else if failure == "transport failure after explicit SSE failure" {
		wantCalls = 2
	} else if failure == "invalid terminal before commit" {
		wantDetail = "invalid response.completed envelope"
	} else if failure == "nested failure before commit" {
		wantCalls, wantDetail = 2, "status=incomplete"
	} else if strings.HasSuffix(failure, "failure after commit") {
		wantStatus, wantDetail = http.StatusOK, failedStream
		affinityID := localCompatAffinityID("", []byte(body), localCompatResponses)
		if modelID := env.forward.affinity.get(group.ID, affinityID, time.Now()); modelID != "" || recorder.Body.String() != failedStream {
			t.Fatalf("failure changed wire bytes or set affinity: model=%q body=%s", modelID, recorder.Body)
		}
	}
	if recorder.Code != wantStatus || len(calls) != wantCalls || calls[0] != "first.invalid" ||
		!strings.Contains(recorder.Body.String(), wantDetail) || strings.Contains(recorder.Body.String(), "PRIVATE_PROBE_MESSAGE") {
		t.Fatalf("status=%d, calls=%v, body=%s", recorder.Code, calls, recorder.Body)
	}
	rows := rawResponsesUsageItems(t, env.db)
	if len(rows) != 1 || rows[0].Success || strings.Contains(rows[0].ErrorMessage, "PRIVATE_PROBE_MESSAGE") {
		t.Fatalf("expected one failed usage record, got %+v", rows)
	}
	if failure == "transport failure after explicit SSE failure" {
		if rows[0].InputTokens != 19 || rows[0].OutputTokens != 3 || rows[0].CacheReadTokens != 5 || rows[0].CacheWriteTokens != 2 ||
			rows[0].SelectedModelConfigID != first.ID || !strings.Contains(rows[0].ErrorMessage, "EOF") {
			t.Fatalf("transport failure lost observed candidate usage: %+v", rows)
		}
	}
	if strings.Contains(failure, "failure after commit") || failure == "nested failure before commit" || failure == "invalid terminal before commit" {
		if rows[0].OutputTokens != 3 {
			t.Fatalf("CR terminal lost output usage: %+v", rows)
		}
	}
	if failure == "explicit SSE failure" {
		env.logger.Close()
		logs, err := os.ReadFile(env.logger.filePath)
		if err != nil || strings.Contains(string(logs), "PRIVATE_PROBE_MESSAGE") || !strings.Contains(string(logs), wantDetail) {
			t.Fatalf("probe log was not redacted: err=%v, logs=%s", err, logs)
		}
	}
}

func TestCopyLocalCompatResponseEmitsResponsesFailureOnMissingTerminal(t *testing.T) {
	rr := httptest.NewRecorder()
	rr.Header().Set("Content-Type", "text/event-stream")
	stream := "event: response.created\ndata: {\"type\":\"response.created\"}\n\n"

	_, err := copyLocalCompatResponse(context.Background(), rr, strings.NewReader(stream), localCompatResponses)
	if err == nil {
		t.Fatal("expected missing terminal error")
	}
	if !errors.Is(err, errLocalCompatStreamMissingTerminal) {
		t.Fatalf("error = %v, want missing-terminal classification", err)
	}
	if !strings.Contains(rr.Body.String(), "event: response.failed") || !strings.Contains(rr.Body.String(), "upstream_stream_interrupted") {
		t.Fatalf("missing controlled Responses failure: %s", rr.Body.String())
	}
}

func TestLocalCompatRejectsCompletedEnvelopeWithFailure(t *testing.T) {
	const privateError = `"error":{"code":"server_error","message":"PRIVATE_PROBE_MESSAGE"}`
	for _, tc := range []struct{ root, nested string }{
		{"", `"status":"incomplete"`},
		{"", `"status":"failed"`},
		{"", privateError},
		{`"status":"incomplete",`, `"status":"completed"`},
		{`"status":"failed",`, `"status":"completed"`},
		{privateError + ",", `"status":"completed"`},
		{"", `"status":{},` + privateError},
		{`"status":[],` + privateError + ",", `"status":"completed"`},
		{`"status":"completed",`, `"id":193`},
		{`"status":"completed","id":null,`, `"id":"resp_done"`},
		{`"status":"completed","usage":[],`, `"id":"resp_done"`},
	} {
		stream := "event: response.created\ndata: {\"type\":\"response.created\"}\n\n" +
			"event: response.completed\ndata: " + `{"type":"response.completed",` + tc.root +
			`"response":{"usage":{"output_tokens":3},` + tc.nested + "}}\n\n"
		rr := httptest.NewRecorder()
		rr.Header().Set("Content-Type", "text/event-stream")
		usage, err := copyLocalCompatResponse(context.Background(), rr, strings.NewReader(stream), localCompatResponses)
		if !errors.Is(err, errLocalCompatStreamProtocol) || usage.OutputTokens != 3 || rr.Body.String() != stream {
			t.Errorf("passthrough failure=%+v, usage=%+v, err=%v, body=%q", tc, usage, err, rr.Body.String())
		}
		body, usage, err := aggregateResponsesSSE(strings.NewReader(stream))
		if !errors.Is(err, errLocalCompatStreamProtocol) || usage.OutputTokens != 3 || body != nil || strings.Contains(err.Error(), "PRIVATE_PROBE_MESSAGE") {
			t.Errorf("aggregated failure=%+v, usage=%+v, err=%v, body=%q", tc, usage, err, body)
		}
	}
}

func TestCopyLocalCompatResponsesJSONRetainsFailureAndUsage(t *testing.T) {
	const body = `{"status":17,"error":{"code":"server_error","message":"PRIVATE_PROBE_MESSAGE"},"usage":{"output_tokens":3}}`
	rr := httptest.NewRecorder()
	rr.Header().Set("Content-Type", "application/json")
	usage, err := copyLocalCompatResponse(t.Context(), rr, strings.NewReader(body), localCompatResponses)
	if !errors.Is(err, errLocalCompatStreamProtocol) || usage.OutputTokens != 3 || rr.Body.String() != body ||
		strings.Contains(err.Error(), "PRIVATE_PROBE_MESSAGE") {
		t.Fatalf("usage=%+v, err=%v, body=%q", usage, err, rr.Body.String())
	}
}

func TestLocalCompatJoinsMultilineResponsesFailureWithoutChangingWire(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n", "\r"} {
		stream := strings.Join([]string{
			"event: response.completed",
			`data: {"type":"response.completed",`,
			`data: "response":{"status":"incomplete","error":{"code":"server_error","message":"PRIVATE_MULTILINE"},`,
			`data: "incomplete_details":{"reason":{"unknown":true}},"usage":{"output_tokens":3}}}`,
			"", "",
		}, newline)
		rr := httptest.NewRecorder()
		rr.Header().Set("Content-Type", "text/event-stream")
		usage, err := copyLocalCompatResponse(t.Context(), rr, iotest.OneByteReader(strings.NewReader(stream)), localCompatResponses)
		if !errors.Is(err, errLocalCompatStreamProtocol) || usage.OutputTokens != 3 || rr.Body.String() != stream {
			t.Errorf("newline=%q: err=%v usage=%+v response=%q", newline, err, usage, rr.Body.String())
		}
		body, usage, err := aggregateResponsesSSE(iotest.OneByteReader(strings.NewReader(stream)))
		if !errors.Is(err, errLocalCompatStreamProtocol) || usage.OutputTokens != 3 || body != nil || strings.Contains(err.Error(), "PRIVATE_MULTILINE") {
			t.Errorf("newline=%q: aggregate err=%v usage=%+v response=%q", newline, err, usage, body)
		}
	}
}

func TestLocalCompatChatFallbackIncompleteDoesNotSaveContinuationOrAffinity(t *testing.T) {
	testLocalCompatChatFallbackIncomplete(t, "length", false)
}

func TestLocalCompatChatFallbackIncompleteWinsOverWriteFailure(t *testing.T) {
	for _, reason := range []string{"length", "content_filter"} {
		t.Run(reason+"/stream", func(t *testing.T) {
			testLocalCompatChatFallbackIncomplete(t, reason, true)
		})
		t.Run(reason+"/json", func(t *testing.T) {
			upstream := `{"id":"chat-incomplete","choices":[{"message":{"content":"partial"},"finish_reason":"` + reason + `"}],"usage":{"completion_tokens":3}}`
			payload, usage, convertErr := readAndConvertChatResponse(strings.NewReader(upstream))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			recorder := httptest.NewRecorder()
			err := writeLocalCompatChatFallbackJSON(localCompatCancelOnWrite{recorder, cancel}, payload, convertErr)
			_, incompleteReason := chatResponsesCompletionStatus(reason)
			if !errors.Is(err, errChatResponsesIncomplete) || !strings.Contains(err.Error(), incompleteReason) ||
				usage.OutputTokens != 3 || recorder.Body.String() != string(payload) || ctx.Err() == nil {
				t.Fatalf("err=%v usage=%+v wire=%q context=%v", err, usage, recorder.Body, ctx.Err())
			}
		})
	}
}

func testLocalCompatChatFallbackIncomplete(t *testing.T, reason string, failWrite bool) {
	t.Helper()
	env := newAutoStageIntegrationEnv(t)
	env.server.forwarder = env.forward
	env.server.responsesFallback = make(map[string]fallbackResponseState)
	model := expiredCodexModelForIntegration()
	model.ID, model.Name, model.BaseURL, model.Endpoint = "chat-incomplete", "Chat fallback", "https://chat.invalid", "/chat/completions"
	model.Enabled, model.AccessTokenExpiresAt = true, time.Now().Add(time.Hour).Unix()
	if err := env.db.CreateModel(&model); err != nil {
		t.Fatal(err)
	}
	group := &store.ModelGroup{ID: "chat-incomplete-group", Name: "Chat group", Enabled: true, MaxAttempts: 1,
		Members: []store.ModelGroupMember{{ModelID: model.ID}}}
	if err := env.db.CreateModelGroup(group); err != nil {
		t.Fatal(err)
	}
	env.server.router.Reload()
	env.forward.clients[""] = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		payload := "data: " + `{"id":"chat-incomplete","choices":[{"delta":{"content":"partial"},"finish_reason":"` + reason + `"}],"usage":{"completion_tokens":3}}` + "\n\n"
		return autoGroupMockResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(payload))), nil
	})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"Chat group","stream":true,"input":"hello"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("X-Session-ID", "incomplete-chat-session")
	rec := httptest.NewRecorder()
	var writer http.ResponseWriter = rec
	if failWrite {
		writer = localCompatCancelOnWrite{rec, cancel}
		env.forward.affinity.set(group.ID, "incomplete-chat-session", model.ID, time.Now())
	}
	env.server.handleLocalCompat(writer, req, localCompatResponses)
	if rec.Code != http.StatusOK || (!failWrite && !strings.Contains(rec.Body.String(), "response.incomplete")) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
	if len(env.server.responsesFallback) != 0 || env.forward.affinity.get(group.ID, "incomplete-chat-session", time.Now()) != "" {
		t.Fatal("incomplete Chat fallback saved continuation or affinity")
	}
	rows := rawResponsesUsageItems(t, env.db)
	_, incompleteReason := chatResponsesCompletionStatus(reason)
	if len(rows) != 1 || rows[0].Success || rows[0].OutputTokens != 3 ||
		!strings.Contains(rows[0].ErrorMessage, chatResponsesIncompleteError(incompleteReason).Error()) {
		t.Fatalf("unexpected usage: %+v", rows)
	}
}

func TestCopyLocalCompatResponseEmitsAnthropicFailureOnMissingTerminal(t *testing.T) {
	rr := httptest.NewRecorder()
	rr.Header().Set("Content-Type", "text/event-stream")
	stream := "event: message_start\ndata: {\"type\":\"message_start\"}\n\n"

	_, err := copyLocalCompatResponse(context.Background(), rr, strings.NewReader(stream), localCompatMessages)
	if err == nil {
		t.Fatal("expected missing terminal error")
	}
	if !errors.Is(err, errLocalCompatStreamMissingTerminal) {
		t.Fatalf("error = %v, want missing-terminal classification", err)
	}
	if !strings.Contains(rr.Body.String(), "event: error") || !strings.Contains(rr.Body.String(), "upstream_stream_interrupted") {
		t.Fatalf("missing controlled Anthropic failure: %s", rr.Body.String())
	}
}

func TestCopyLocalCompatResponseAcceptsChatDone(t *testing.T) {
	rr := httptest.NewRecorder()
	rr.Header().Set("Content-Type", "text/event-stream")
	stream := "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"

	_, err := copyLocalCompatResponse(context.Background(), rr, strings.NewReader(stream), localCompatChat)
	if err != nil {
		t.Fatalf("unexpected terminal error: %v", err)
	}
	if strings.Contains(rr.Body.String(), "upstream_stream_interrupted") {
		t.Fatalf("successful stream received controlled failure: %s", rr.Body.String())
	}
}

func TestCopyLocalCompatResponseDoesNotWriteFailureAfterClientCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rr := httptest.NewRecorder()
	rr.Header().Set("Content-Type", "text/event-stream")

	_, err := copyLocalCompatResponse(ctx, rr, strings.NewReader("data: {\"choices\":[]}\n\n"), localCompatChat)
	if err == nil {
		t.Fatal("expected missing terminal error")
	}
	if strings.Contains(rr.Body.String(), "upstream_stream_interrupted") {
		t.Fatalf("client cancellation must not append a controlled failure: %s", rr.Body.String())
	}
}

func TestLocalCompatConversationIDPrefersExplicitIdentifiers(t *testing.T) {
	request := httptest.NewRequest("POST", "/v1/responses", nil)
	request.Header.Set("X-Session-ID", " session-header ")
	body := []byte(`{"prompt_cache_key":"cache-key","conversation_id":"body-session","instructions":"stable"}`)

	if got := localCompatConversationID(request, body, localCompatResponses); got != "session-header" {
		t.Fatalf("expected session header, got %q", got)
	}

	request.Header.Del("X-Session-ID")
	if got := localCompatConversationID(request, body, localCompatResponses); got != "body-session" {
		t.Fatalf("expected conversation ID before shared prompt cache key, got %q", got)
	}
}

func TestLocalCompatImageStatsRecognizesProviderFormats(t *testing.T) {
	body := []byte(`{
		"messages":[
			{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,YWJj"}}]},
			{"content":[{"type":"image","source":{"type":"base64","data":"YQ=="}}]}
		],
		"input":[{"type":"message","content":[{"type":"input_image","image_url":"https://example.test/image.png"}]}]
	}`)
	count, bytes := localCompatImageStats(body)
	if count != 3 || bytes != 4 {
		t.Fatalf("image stats = (%d, %d), want (3, 4)", count, bytes)
	}
}

func TestLocalCompatConversationIDUsesStableChatPrefix(t *testing.T) {
	first := []byte(`{
		"model":"group",
		"messages":[{"role":"system","content":"be concise"},{"role":"user","content":"first question"}],
		"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]
	}`)
	second := []byte(`{
		"tools":[{"function":{"parameters":{"type":"object"},"name":"lookup"},"type":"function"}],
		"messages":[{"content":"be concise","role":"system"},{"role":"assistant","content":"answer"},{"role":"user","content":"next question"}],
		"model":"group"
	}`)

	firstID := localCompatConversationID(nil, first, localCompatChat)
	secondID := localCompatConversationID(nil, second, localCompatChat)
	if firstID == "" || firstID != secondID {
		t.Fatalf("stable chat prefix must preserve affinity: %q != %q", firstID, secondID)
	}
}

func TestLocalCompatConversationIDUsesStableResponsesPrefix(t *testing.T) {
	first := []byte(`{"model":"group","instructions":"be concise","tools":[{"type":"function","name":"lookup"}],"input":"first","previous_response_id":"resp_1"}`)
	second := []byte(`{"model":"group","instructions":"be concise","tools":[{"name":"lookup","type":"function"}],"input":"second","previous_response_id":"resp_2"}`)

	firstID := localCompatConversationID(nil, first, localCompatResponses)
	secondID := localCompatConversationID(nil, second, localCompatResponses)
	if firstID == "" || firstID != secondID {
		t.Fatalf("stable Responses prefix must preserve affinity: %q != %q", firstID, secondID)
	}
}

func TestLocalCompatConversationIDUsesStableAnthropicPrefix(t *testing.T) {
	first := []byte(`{"model":"group","system":"be concise","tools":[{"name":"lookup","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"first"}]}`)
	second := []byte(`{"model":"group","system":"be concise","tools":[{"input_schema":{"type":"object"},"name":"lookup"}],"messages":[{"role":"user","content":"second"}]}`)

	firstID := localCompatConversationID(nil, first, localCompatMessages)
	secondID := localCompatConversationID(nil, second, localCompatMessages)
	if firstID == "" || firstID != secondID {
		t.Fatalf("stable Messages prefix must preserve affinity: %q != %q", firstID, secondID)
	}
}

func TestLocalCompatConversationIDIgnoresPreviousResponseIDAlone(t *testing.T) {
	first := []byte(`{"model":"group","input":"first","previous_response_id":"resp_1"}`)
	second := []byte(`{"model":"group","input":"second","previous_response_id":"resp_2"}`)

	if got := localCompatConversationID(nil, first, localCompatResponses); got != "" {
		t.Fatalf("previous_response_id alone must not become an affinity key: %q", got)
	}
	if got := localCompatConversationID(nil, second, localCompatResponses); got != "" {
		t.Fatalf("changing previous_response_id must not create a new affinity key: %q", got)
	}
}

func TestLocalCompatConversationIDIgnoresEmptyStableFields(t *testing.T) {
	body := []byte(`{"model":"group","instructions":" ","tools":[],"input":"question","previous_response_id":"resp_1"}`)
	if got := localCompatConversationID(nil, body, localCompatResponses); got != "" {
		t.Fatalf("empty stable fields must not pin unrelated requests: %q", got)
	}
}
