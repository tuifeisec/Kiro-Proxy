package proxy

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestAutoHistoryInterceptorDetailSources(t *testing.T) {
	logger := &TrafficLogger{}
	logger.SetOptions(LogOptions{})
	request := `{"input":"` + strings.Repeat("x", defaultMaxLogDetailBytes) + `"}`
	clipped := logger.prepareDetailBytes([]byte(request))
	const activityMessage = "[kiro-passthrough] 请求体: POST runtime.us-east-1.kiro.dev/agents/activity"
	const activity = `{"payload":[{"sessionId":"sess-1"}]}`
	for _, tc := range []struct {
		name, message, detail string
		activities            uint64
		warning               string
	}{
		{"truncated model request", "解析完成: model=model-id, classifier=false, convId=sess-1", clipped, 0, ""},
		{"model response", "[kiro-models] 伪造响应体", clipped, 0, ""},
		{"limits response", "[kiro-usage-limits] 伪造响应体", clipped, 0, ""},
		{"other endpoint", activityMessage + "-metrics", activity, 0, ""},
		{"legacy activity", activityMessage, activity, 1, ""},
		{"runtime activity with port", "[kiro-passthrough] 请求体: POST runtime.us-east-1.kiro.dev:443/agents/activity", activity, 1, ""},
		{"runtime activity uppercase", "[kiro-passthrough] 请求体: POST RUNTIME.US-EAST-1.KIRO.DEV/agents/activity", activity, 1, ""},
		{"aws same path", "[kiro-passthrough] 请求体: POST codewhisperer.us-east-1.amazonaws.com/agents/activity", activity, 0, ""},
		{"management same path", "[kiro-passthrough] 请求体: POST management.us-east-1.kiro.dev/agents/activity", clipped, 0, ""},
		{"wrong method", "[kiro-passthrough] 请求体: GET runtime.us-east-1.kiro.dev/agents/activity", activity, 0, ""},
		{"missing host", "[kiro-passthrough] 请求体: POST /agents/activity", activity, 0, ""},
		{"unlabelled activity", "", activity, 1, ""},
		{"malformed activity", activityMessage, `{"payload":[`, 0, "activity_json_invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line, err := json.Marshal(LogEntry{Category: "interceptor", Message: tc.message, Detail: tc.detail})
			if err != nil {
				t.Fatal(err)
			}
			c := newAutoHistoryCollector()
			file := autoHistoryFile{Name: "kiro_traffic.log.1"}
			c.parseLine(context.Background(), line, autoHistorySource{file: file.Name, line: 10}, &file)
			if c.response.ActivityCount != tc.activities || file.ActivityCount != tc.activities {
				t.Fatalf("activity counts = %d, %d; want %d", c.response.ActivityCount, file.ActivityCount, tc.activities)
			}
			if tc.warning == "" && c.response.WarningCount != 0 {
				t.Fatalf("unexpected warnings: %+v", c.response.Warnings)
			}
			if tc.warning != "" && (c.response.WarningCount != 1 || c.response.Warnings[0].Code != tc.warning || c.response.Warnings[0].Line != 10) {
				t.Fatalf("warnings = %+v; want %s on line 10", c.response.Warnings, tc.warning)
			}
		})
	}
}

func TestAutoHistorySupportsUnrecognisedMessageType(t *testing.T) {
	for _, tc := range []struct {
		line               string
		routes, activities uint64
	}{
		{`{"category":"auto-routing","full_time":"2026-12-02T00:00:00Z","message":{},"metadata":{"selected_duty":"plan"}}`, 1, 0},
		{`{"category":"interceptor","message":{},"detail":"{\"payload\":[{}]}"}`, 0, 1},
	} {
		c := newAutoHistoryCollector()
		c.parseLine(context.Background(), []byte(tc.line), autoHistorySource{}, &autoHistoryFile{})
		if c.response.WarningCount != 0 || c.response.RouteCount != tc.routes || c.response.ActivityCount != tc.activities {
			t.Errorf("routes=%d activities=%d warnings=%+v", c.response.RouteCount, c.response.ActivityCount, c.response.Warnings)
		}
	}
}
