package proxy

import (
	"bytes"
	"errors"
	"io"
	"kiro-proxy/converter"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRawResponsesFailureDiagnosticPreservesProtocolAndRedactsMessages(t *testing.T) {
	for _, tc := range []struct {
		name, data, want string
		sse              bool
	}{
		{"null failure wins over completion", "event: response.failed\r\ndata: null\r\n\r\n" + autoGroupCompletedRaw, "event=response.failed", true},
		{"nested metadata refusal", `data: {"type":"response.failed","response":{"status":"failed","error":{"type":"invalid_request_error","code":"unsupported_parameter","param":"metadata","message":"PRIVATE_PROMPT_AND_KEY"}}}` + "\n\n", "event=response.failed, type=invalid_request_error, code=unsupported_parameter, param=metadata", true},
		{"header error event", "event: response.error\ndata: {\"error\":{\"code\":\"server_error\",\"message\":\"PRIVATE_PROMPT_AND_KEY\"}}\n\n", "event=response.error, code=server_error", true},
		{"incomplete", `data: {"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}` + "\n\n", "event=response.incomplete, reason=max_output_tokens", true},
		{"completed envelope with malformed optional reason", "event: response.completed\rdata: " + `{"type":"response.completed","response":{"status":"incomplete","incomplete_details":{"reason":123}}}` + "\r\r", "status=incomplete", true},
		{"completed JSON error with malformed optional details", `{"status":"completed","error":{"code":"server_error"},"incomplete_details":[]}`, "event=error, code=server_error", false},
		{"unknown values omitted", `data: {"type":"error","error":{"code":"PRIVATE_PROMPT_AND_KEY","type":"PRIVATE_PROMPT_AND_KEY","param":"PRIVATE_PROMPT_AND_KEY","message":"PRIVATE_PROMPT_AND_KEY"}}` + "\n\n", "event=error", true},
		{"JSON single model failure", `{"status":"failed","error":{"type":"server_error","message":"PRIVATE_PROMPT_AND_KEY"}}`, "status=failed, type=server_error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := rawResponsesTestDB(t)
			model := rawResponsesTestModel("", "openai", "/responses")
			f, stats := rawResponsesTestForwarder(t, db)
			usage := newRequestUsageRecorder(db, time.Now(), model, "/v1/responses", "kiro-runtime-responses")
			lease, ok := f.load.acquire(model.ID, 1)
			if !ok {
				t.Fatal("acquire lease")
			}
			observed := newRawResponsesUsageBody(io.NopCloser(strings.NewReader(tc.data)), usage, http.StatusOK, tc.sse)
			observed.lease, observed.stats, observed.model = lease, stats, model
			var got bytes.Buffer
			if _, err := io.CopyBuffer(&got, observed, make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			_ = observed.Close()
			if got.String() != tc.data {
				t.Fatalf("upstream response changed: %q", got.String())
			}
			rows := rawResponsesUsageItems(t, db)
			want := "raw Responses stream reported failure (" + tc.want + ")"
			if len(rows) != 1 || rows[0].Success || rows[0].ErrorMessage != want {
				t.Fatalf("usage=%+v want error=%q", rows, want)
			}
			if strings.Contains(rows[0].ErrorMessage, "PRIVATE_PROMPT_AND_KEY") || f.load.snapshot()[model.ID] != 0 || stats.Snapshot().TotalErrors != 1 {
				t.Fatal("diagnostic leaked content or finalized accounting incorrectly")
			}
		})
	}
}

func TestFailedResponsesSSEMergesRootAndNestedUsage(t *testing.T) {
	for _, tc := range []struct {
		name, nested string
		want         localCompatUsage
	}{
		{"missing nested", `null`, localCompatUsage{InputTokens: 11, OutputTokens: 7, CacheReadTokens: 5, CacheWriteTokens: 3}},
		{"partial nested", `{"output_tokens":8,"input_tokens_details":{"cached_tokens":1}}`, localCompatUsage{InputTokens: 11, OutputTokens: 8, CacheReadTokens: 1, CacheWriteTokens: 3}},
		{"lower nested counts", `{"input_tokens":2,"output_tokens":3}`, localCompatUsage{InputTokens: 2, OutputTokens: 3, CacheReadTokens: 5, CacheWriteTokens: 3}},
		{"explicit zeros override per field", `{"input_tokens":0,"output_tokens":0}`, localCompatUsage{CacheReadTokens: 5, CacheWriteTokens: 3}},
		{"all nested counts zero", `{"input_tokens":0,"output_tokens":0,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0}}`, localCompatUsage{ExplicitZero: true}},
		{"invalid field uses root", `{"input_tokens":"invalid","output_tokens":3}`, localCompatUsage{InputTokens: 11, OutputTokens: 3, CacheReadTokens: 5, CacheWriteTokens: 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := "event: response.failed\ndata: " +
				`{"usage":{"input_tokens":11,"output_tokens":7,"input_tokens_details":{"cached_tokens":5,"cache_write_tokens":3}},"response":{"usage":` + tc.nested + "}}\n\n"
			want := tc.want
			_, err := readUntilValidSSEEvent(strings.NewReader(wire), sseProbeResponses, len(wire))
			if got := precommitErrorUsage(err); got != want {
				t.Errorf("probe usage=%+v, want %+v", got, want)
			}
			recorder := httptest.NewRecorder()
			recorder.Header().Set("Content-Type", "text/event-stream")
			if got, err := copyLocalCompatResponse(t.Context(), recorder, strings.NewReader(wire), localCompatResponses); got != want ||
				!errors.Is(err, errLocalCompatStreamProtocol) || recorder.Body.String() != wire {
				t.Errorf("passthrough usage=%+v err=%v wire=%q", got, err, recorder.Body.String())
			}
			if _, got, err := aggregateResponsesSSE(strings.NewReader(wire)); got != want || !errors.Is(err, errLocalCompatStreamProtocol) {
				t.Errorf("aggregator usage=%+v err=%v", got, err)
			}
			observed := newRawResponsesUsageBody(io.NopCloser(strings.NewReader(wire)), nil, http.StatusOK, true)
			payload, err := io.ReadAll(observed)
			_ = observed.Close()
			if observed.localUsage != want || !observed.failure || err != nil || string(payload) != wire {
				t.Errorf("raw observer usage=%+v failure=%t err=%v wire=%q", observed.localUsage, observed.failure, err, payload)
			}
			kiro := converter.NewResponsesStreamConverter(io.NopCloser(strings.NewReader(wire)), "model", 2048, 0, 0, 0, 0, 1)
			_, err = io.Copy(io.Discard, kiro)
			_ = kiro.Close()
			if got := kiro.TokenUsage(); got != want || err != nil || kiro.Outcome() != converter.StreamOutcomeUpstreamProtocolFailure {
				t.Errorf("Kiro usage=%+v, want %+v, outcome=%s, err=%v", got, want, kiro.Outcome(), err)
			}
		})
	}
}

func TestFailedResponsesUsageSurvivesLaterZeroCompletion(t *testing.T) {
	const wire = "data: " + `{"type":"response.failed","response":{"usage":{"input_tokens":12,"output_tokens":8}}}` + "\n\n" +
		"data: " + `{"status":"completed","usage":{"input_tokens":0,"output_tokens":0}}` + "\n\n"
	want := localCompatUsage{InputTokens: 12, OutputTokens: 8}
	recorder := httptest.NewRecorder()
	recorder.Header().Set("Content-Type", "text/event-stream")
	if got, err := copyLocalCompatResponse(t.Context(), recorder, strings.NewReader(wire), localCompatResponses); got != want ||
		!errors.Is(err, errLocalCompatStreamProtocol) || recorder.Body.String() != wire {
		t.Errorf("SDK usage=%+v err=%v wire=%q", got, err, recorder.Body.String())
	}
	observed := newRawResponsesUsageBody(io.NopCloser(strings.NewReader(wire)), nil, http.StatusOK, true)
	got, err := io.ReadAll(observed)
	_ = observed.Close()
	if observed.localUsage != want || !observed.failure || err != nil || string(got) != wire {
		t.Errorf("raw usage=%+v failure=%t err=%v wire=%q", observed.localUsage, observed.failure, err, got)
	}
}

func TestRawResponsesCompletedRequiresValidTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		success      bool
	}{
		{"empty response", `"response":{}`, false},
		{"unrecognized fields only", `"response":{"vendor":true}`, false},
		{"array response", `"response":[]`, false},
		{"invalid status", `"response":{"status":{}}`, false},
		{"top completed and empty response", `"status":"completed","response":{}`, false},
		{"invalid nested id", `"response":{"status":"completed","id":17}`, false},
		{"invalid root id", `"status":"completed","id":[],"response":{"id":"resp_done"}`, false},
		{"conflicting status", `"status":"completed","response":{"status":"in_progress"}`, false},
		{"explicit completed", `"status":"completed"`, true},
		{"normal envelope", `"response":{"id":"resp_done"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := "data: {\"type\":\"response.completed\",\"usage\":{\"output_tokens\":3}," + tc.fields + "}\r\r"
			db := rawResponsesTestDB(t)
			model := rawResponsesTestModel("", "openai", "/responses")
			usage := newRequestUsageRecorder(db, time.Now(), model, "/v1/responses", "kiro-runtime-responses")
			observed := newRawResponsesUsageBody(io.NopCloser(strings.NewReader(wire)), usage, http.StatusOK, true)
			got, err := io.ReadAll(observed)
			_ = observed.Close()
			if err != nil || string(got) != wire {
				t.Fatalf("original SSE = %q, err = %v", got, err)
			}
			rows := rawResponsesUsageItems(t, db)
			if len(rows) != 1 || rows[0].Success != tc.success || rows[0].OutputTokens != 3 {
				t.Fatalf("usage = %+v, want success=%v output=3", rows, tc.success)
			}
		})
	}
}

func TestRawResponsesCloseSettlesFinalLineWithoutDelimiter(t *testing.T) {
	for _, suffix := range []string{"", "\r\n"} {
		for _, terminal := range []string{"response.completed", "response.failed", "response.in_progress"} {
			t.Run(terminal+suffix, func(t *testing.T) {
				wire := "data: {\"type\":\"response.created\"}\r\n\r\n" +
					"data: {\"type\":\"" + terminal + "\",\"response\":{\"id\":\"resp_end\",\"usage\":{\"output_tokens\":7}}}" + suffix
				db := rawResponsesTestDB(t)
				statsModel := rawResponsesTestModel("", "openai", "/responses")
				usage := newRequestUsageRecorder(db, time.Now(), statsModel, "/v1/responses", "kiro-runtime-responses")
				body := newRawResponsesUsageBody(io.NopCloser(strings.NewReader(wire)), usage, http.StatusOK, true)
				buf := make([]byte, len(wire)+1)
				n, err := body.Read(buf)
				if err != nil || string(buf[:n]) != wire {
					t.Fatalf("read=%q err=%v", buf[:n], err)
				}
				_ = body.Close()
				rows := rawResponsesUsageItems(t, db)
				if len(rows) != 1 || rows[0].OutputTokens != 7 || rows[0].Success != (terminal == "response.completed") ||
					(terminal == "response.failed" && !strings.Contains(rows[0].ErrorMessage, "event=response.failed")) {
					t.Errorf("terminal=%q usage=%+v", terminal, rows)
				}
			})
		}
	}
}
