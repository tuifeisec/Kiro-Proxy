package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"kiro-proxy/api"
	"kiro-proxy/store"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestTokenSpeedRawResponsesRequestUsage(t *testing.T) {
	const text = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\r\n\r\n"
	const tool = "data: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"{}\"}\r\n\r\n"
	const reasoning = "data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"summary\"}\r\n\r\n"
	const done = "data: {\"type\":\"response.output_text.done\",\"text\":\"hello\"}\r\n\r\n"
	const usage = `"usage":{"input_tokens":17,"output_tokens":268`
	const details = `,"output_tokens_details":{"reasoning_tokens":200,"rejected_prediction_tokens":4}`
	largeTools := `"tools":[{"description":"` + strings.Repeat("x", 70<<10) + `"}],`
	complete := func(fields string) string {
		return `data: {"response":{"status":"completed",` + fields + `},"type":"response.completed"}`
	}
	framed := func(event string) string { return event + "\r\n\r\n" }
	db := rawResponsesTestDB(t)
	f, _ := rawResponsesTestForwarder(t, db)

	cases := []struct {
		name, prefix, terminal, status, basis string
		speedTokens, totalTokens              int
		firstMS                               int64
		nonstream                             bool
	}{
		{"large terminal visible", text, framed(complete(largeTools + usage + details + "}")), "ok", "visible_output", 64, 268, 1000, false},
		{"headerless large created and terminal", framed(`data: {"response":{`+largeTools+`"id":"mock"},"type":"response.created"}`) + tool,
			framed(complete(largeTools + usage + "}")), "ok", "reported_output", 268, 268, 1000, false},
		{"observed reasoning without detail", reasoning + text, framed(complete(largeTools + usage + "}")), "usage_missing", "reported_output", -1, 268, 1000, false},
		{"initial zero reasoning is not a final breakdown",
			framed(`data: {"type":"response.created","response":{"usage":{"output_tokens":0,"output_tokens_details":{"reasoning_tokens":0}}}}`) + reasoning + text,
			framed(complete(largeTools + usage + "}")), "usage_missing", "reported_output", -1, 268, 1000, false},
		{"reasoning only in terminal snapshot", tool, framed(complete(largeTools + `"output":[{"type":"reasoning","summary":[]}],` + usage + "}")),
			"usage_missing", "reported_output", -1, 268, 1000, false},
		{"reasoning summary part snapshot", framed(`data: {"type":"response.reasoning_summary_part.done","part":{"type":"summary_text","text":"summary"}}`) + tool,
			framed(complete(usage + "}")), "usage_missing", "reported_output", -1, 268, 1000, false},
		{"normal visible", text, framed(complete(usage + details + "}")), "ok", "visible_output", 64, 268, 1000, false},
		{"pure CR visible", strings.ReplaceAll(text, "\r\n", "\r"), strings.ReplaceAll(framed(complete(usage+details+"}")), "\r\n", "\r"), "ok", "visible_output", 64, 268, 1000, false},
		{"explicit event name", text, "event: response.completed\r\n" + framed(`data: {"response":{"status":"completed",`+largeTools+usage+details+"}}}"),
			"ok", "visible_output", 64, 268, 1000, false},
		{"invalid bytes inside large snapshot", text, framed(complete(largeTools + `"ignored":[1,],` + usage + details + "}")),
			"incomplete", "reported_output", -1, 268, 1000, false},
		{"malformed terminal usage discarded by billing", text,
			framed(complete(largeTools + `"usage":{"input_tokens":"17","output_tokens":268` + details + "}")),
			"usage_missing", "visible_output", -1, 0, 1000, false},
		{"terminal usage key is case sensitive", text,
			framed(complete(largeTools + `"Usage":{"output_tokens":268}`)),
			"usage_missing", "reported_output", -1, 0, 1000, false},
		{"duplicate response key replaces earlier usage", text,
			framed(`data: {"response":{` + largeTools + usage + `}},"response":{"status":"completed"},"type":"response.completed"}`),
			"usage_missing", "reported_output", -1, 0, 1000, false},
		{"invalid bytes inside explicit large metadata",
			framed("event: response.created\r\n"+`data: {"response":{`+largeTools+`"ignored":[1,]},"type":"response.created"}`) + text,
			framed(complete(usage + details + "}")), "incomplete", "visible_output", 64, 268, 1000, false},
		{"multiline terminal", text, framed("event: response.completed\r\ndata: {\"response\":{\r\ndata: " + largeTools + usage + details + "}}}"),
			"ok", "visible_output", 64, 268, 1000, false},
		{"terminal missing blank line", text, complete(usage+details+"}") + "\r\n", "incomplete", "reported_output", -1, 268, 1000, false},
		{"oversized content remains incomplete", framed(`data: {"type":"response.output_text.delta","delta":"` + strings.Repeat("x", 70<<10) + `"}`),
			framed(complete(usage + details + "}")), "incomplete", "visible_output", 64, 268, 2000, false},
		{"failed terminal", text, framed(`data: {"type":"response.failed","response":{"status":"failed",` + usage + `}}}`),
			"failed", "reported_output", 268, 268, 1000, false},
		{"nonstream", "", `{"status":"completed",` + usage + `}}`, "unmeasured", "unmeasured", -1, 268, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			defer close(release)
			chunks := make(chan string, 8)
			contentType := "text/event-stream"
			first := tc.prefix
			if tc.nonstream {
				contentType = "application/json"
				first = tc.terminal
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/responses" {
					t.Errorf("unexpected upstream path %q", r.URL.Path)
				}
				w.Header().Set("Content-Type", contentType)
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				for {
					select {
					case chunk, ok := <-chunks:
						if !ok {
							return
						}
						_, _ = io.WriteString(w, chunk)
						w.(http.Flusher).Flush()
					case <-release:
						return
					case <-r.Context().Done():
						return
					}
				}
			}))
			t.Cleanup(upstream.Close)
			model := rawResponsesTestModel(upstream.URL, "openai", "/responses")
			model.Name = tc.name
			const body = `{"model":"auto","input":"mock","stream":true}`
			req := httptest.NewRequest(http.MethodPost, "http://runtime.local/v1/responses", strings.NewReader(body))
			pre := rawResponsesTestPre(db, model, req.URL.Path, body)
			pre.Protocol = "kiro-runtime-responses"
			pre.StartTime = time.Now().Add(-8 * time.Second)
			pre.usage = newRequestUsageRecorder(db, pre.StartTime, model, req.URL.Path, pre.Protocol)
			resp, err := f.ForwardRawResponses(req, pre, rawResponsesTestRoute(model), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			now := pre.StartTime.Add(time.Second)
			if !tc.nonstream {
				pre.usage.content.now = func() time.Time { return now }
			}
			readChunk := func(chunk string) {
				t.Helper()
				chunks <- chunk
				got := make([]byte, len(chunk))
				if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != chunk {
					t.Fatalf("stream bytes changed, read error=%v", err)
				}
				now = now.Add(time.Second)
			}
			readChunk(first)
			if !tc.nonstream {
				if tc.name == "pure CR visible" {
					readChunk(strings.ReplaceAll(tool, "\r\n", "\r"))
					readChunk(strings.ReplaceAll(done, "\r\n", "\r"))
				} else {
					readChunk(tool)
					readChunk(done)
				}
				// Split the terminal JSON and the CRLF event delimiter across reads.
				readChunk(tc.terminal[:len(tc.terminal)/2])
				readChunk(tc.terminal[len(tc.terminal)/2 : len(tc.terminal)-1])
				readChunk(tc.terminal[len(tc.terminal)-1:])
			}
			close(chunks)
			if tail, err := io.ReadAll(resp.Body); err != nil || len(tail) != 0 {
				t.Fatalf("unexpected tail: %d bytes, %v", len(tail), err)
			}

			item := tokenSpeedAPIRows(t, db, tc.name)[0]
			if item.TokenRateStatus != tc.status || item.SpeedOutputTokens != tc.speedTokens || item.OutputTokens != tc.totalTokens ||
				item.SpeedBasis != tc.basis || item.FirstContentMS != tc.firstMS {
				t.Fatalf("API speed status=%s basis=%s speedTokens=%d output=%d first=%d last=%d interval=%d complete=%t success=%t",
					item.TokenRateStatus, item.SpeedBasis, item.SpeedOutputTokens, item.OutputTokens, item.FirstContentMS,
					item.LastContentMS, item.SpeedDurationNS, item.ContentMeasurementComplete, item.Success)
			}
			if tc.status == "ok" {
				if item.TokensPerSecond == nil || *item.TokensPerSecond != float64(tc.speedTokens-1) ||
					item.LastContentMS != 2000 || item.SpeedDurationNS != int64(time.Second) {
					t.Fatalf("API rate=%v first=%d last=%d interval=%d", item.TokensPerSecond, item.FirstContentMS, item.LastContentMS, item.SpeedDurationNS)
				}
			} else if item.TokensPerSecond != nil {
				t.Fatalf("unexpected API output speed %v", *item.TokensPerSecond)
			}
		})
	}
	daily, err := db.QueryDailyStats(store.StatsDay(time.Now()), store.StatsDay(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	var samples int64
	var sum float64
	for _, row := range daily {
		samples += row.GenerationSpeedSamples
		sum += row.GenerationSpeedSum
	}
	if samples != 6 || sum != 582 {
		t.Fatalf("daily speed samples=%d sum=%f", samples, sum)
	}
}

func TestTokenSpeedHistoricalRequestUsageAPI(t *testing.T) {
	db := rawResponsesTestDB(t)
	for _, item := range []store.RequestUsage{
		{ModelID: "Screenshot-text", Success: true, OutputTokens: 268, DurationMS: 7281, FirstByteMS: 1300, FirstEventMS: 1300,
			FirstContentMS: 6415, LastContentMS: 6646, FirstContentType: contentMetricText, SpeedOutputTokens: -1,
			SpeedDurationNS: 231332300, SpeedBasis: "reported_output", ContentMeasured: true},
		{ModelID: "Screenshot-tool", Success: true, OutputTokens: 260, DurationMS: 7489, FirstByteMS: 845,
			FirstContentMS: 2459, LastContentMS: 5599, FirstContentType: contentMetricTool, SpeedOutputTokens: -1,
			SpeedDurationNS: 3140455100, SpeedBasis: "reported_output", ContentMeasured: true},
		{ModelID: "Measured-visible", Success: true, OutputTokens: 268, DurationMS: 7281, SpeedBasis: "visible_output",
			SpeedOutputTokens: 64, SpeedDurationNS: int64(time.Second), ContentMeasured: true, ContentMeasurementComplete: true},
		{ModelID: "No-duration", Success: true, OutputTokens: 10, SpeedBasis: "unmeasured"},
		{ModelID: "No-output", Success: true, DurationMS: 4000, SpeedBasis: "unmeasured"},
		{ModelID: "Failed-with-output", OutputTokens: 80, DurationMS: 6000, SpeedBasis: "reported_output"},
		{ModelID: "Nonstream", Success: true, OutputTokens: 50, DurationMS: 2000, SpeedBasis: "unmeasured"},
	} {
		item.Protocol, item.Provider, item.RequestPath, item.Endpoint, item.StatusCode = "kiro-runtime-responses", "openai", "/v1/responses", "/responses", http.StatusOK
		if !item.Success {
			item.StatusCode = http.StatusBadGateway
		}
		if err := db.InsertRequestUsage(&item); err != nil {
			t.Fatal(err)
		}
	}
	items := tokenSpeedAPIRows(t, db, "")
	if len(items) != 7 {
		t.Fatalf("expected seven historical API fixtures, got %d", len(items))
	}
	for _, item := range items {
		if item.ModelID == "Measured-visible" {
			if item.TokensPerSecond == nil || *item.TokensPerSecond != 63 {
				t.Fatal("previous visible output speed changed")
			}
		} else if item.TokensPerSecond != nil {
			t.Fatalf("%s got a decode speed without a measurement", item.ModelID)
		}
	}
}

func tokenSpeedAPIRows(t *testing.T, db *store.DB, model string) []store.RequestUsage {
	t.Helper()
	path := "/api/request-usage"
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if model != "" {
		q := req.URL.Query()
		q.Set("q", model)
		req.URL.RawQuery = q.Encode()
	}
	res := httptest.NewRecorder()
	api.New(db, nil, nil).Handler().ServeHTTP(res, req)
	var page struct {
		Items []store.RequestUsage `json:"items"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &page); res.Code != http.StatusOK || err != nil {
		t.Fatalf("request usage API status=%d JSON error=%v", res.Code, err)
	}
	if model != "" && len(page.Items) != 1 {
		t.Fatalf("%s API results=%d", model, len(page.Items))
	}
	if dir := os.Getenv("KIRO_TOKEN_SPEED_API_FIXTURE_DIR"); dir != "" {
		file := fmt.Sprintf("%s/%s.json", dir, strings.ReplaceAll(t.Name(), "/", "-"))
		if err := os.WriteFile(file, res.Body.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return page.Items
}
