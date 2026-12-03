package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

func TestManualRawResponsesCapacityRetry(t *testing.T) {
	const created = "event: response.created\rdata: {\"type\":\"response.created\"}\r\r"
	const completed = "id: keep\r\nretry: 1700\r\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ok\"}}\r\n\r\n"
	const flat = "event: error\ndata: {\"type\":\"error\",\"code\":\"server_is_overloaded\"}\n\n"
	const top = "event: message\r\ndata: {\"type\":\"error\",\r\ndata: \"error\":{\"code\":\"slow_down\"}}\r\n\r\n"
	const nested = "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_is_overloaded\"}}}\r\r"
	const projected = "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_error\",\"type\":\"service_unavailable_error\",\"message\":\"Our servers are currently overloaded. Please try again later.\"}}}\n\n"
	const generic = "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_error\",\"message\":\"The input describes a model at capacity\"}}}\n\n"
	const image = "data: {\"type\":\"response.image_generation_call.partial_image\",\"partial_image_b64\":\"aGVsbG8=\"}\r\r"
	const partial = "data: {\"type\":\"response.failed\",\"response\":{\"output\":[{\"type\":\"message\"}],\"error\":{\"code\":\"slow_down\"}}}\n\n"
	const quota = "data: {\"type\":\"error\",\"error\":{\"code\":\"insufficient_quota\",\"message\":\"Selected model is at capacity\"}}\n\n"
	const invalid = "data: {\"type\":\"response.incomplete\",\"response\":{\"error\":{\"code\":\"slow_down\"}}}\n\n"
	const formatRefusal = `{"error":{"message":"developer is not one of ['system', 'assistant', 'user', 'tool', 'function']"}}`
	const createdID = "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_accepted\"}}\r\r"
	const accepted = "data: {\"type\":\"response.created\",\"response\":{\"status\":\"in_progress\"}}\n\n"
	const createdObject = "data: {\"type\":\"response.created\",\"response\":{\"object\":\"response\"}}\n\n"
	const running = "data: {\"type\":\"response.in_progress\"}\n\n"
	const rateLimit = "data: {\"type\":\"error\",\"status\":429,\"error\":{\"code\":\"rate_limit_exceeded\",\"type\":\"rate_limit_error\"}}\n\n"
	const rateLimitFlat = "data: {\"type\":\"error\",\"code\":\"rate_limit\"}\n\n"
	const malformedRootStatus = "data: {\"type\":\"error\",\"status\":false,\"code\":\"slow_down\"}\n\n"
	const malformedNestedStatus = "data: {\"type\":\"response.failed\",\"response\":{\"status\":null,\"error\":{\"code\":\"slow_down\"}}}\n\n"
	const paddedRootStatus = "data: {\"type\":\"error\",\"status\":\" failed \",\"code\":\"slow_down\"}\n\n"
	const paddedNestedStatus = "data: {\"type\":\"response.failed\",\"response\":{\"status\":\" failed \",\"error\":{\"code\":\"slow_down\"}}}\r\r"
	const failedRootID = "data: {\"type\":\"error\",\"id\":\"resp_accepted\",\"status\":\"failed\",\"code\":\"slow_down\"}\n\n"
	const failedNestedID = "data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_accepted\",\"status\":\"failed\",\"error\":{\"code\":\"slow_down\"}}}\r\r"
	const duplicateRootStatus = "data: {\"type\":\"error\",\"status\":\"in_progress\",\"status\":\"failed\",\"code\":\"slow_down\"}\n\n"
	const duplicateNestedStatus = "data: {\"type\":\"response.failed\",\"response\":{\"status\":\"in_progress\",\"STATUS\":\"failed\",\"error\":{\"code\":\"slow_down\"}}}\r\r"
	const duplicateType = `data: {"type":"response.created","ty\u0070e":"response.failed","response":{"error":{"code":"slow_down"}}}` + "\r\n\r\n"
	const createdWithoutData = "event: response.created\n\n"
	const comment = ": keepalive\r\n\r\n"
	const conflictingStatus = "data: {\"type\":\"error\",\"status\":429,\"status_code\":503,\"code\":\"slow_down\"}\n\n"
	const projectedStatus = "data: {\"type\":\"error\",\"status\":503,\"error\":{\"code\":\"server_error\",\"message\":\"Our servers are currently overloaded. Please try again later.\"}}\n\n"
	const jsonFailed = `{"id":"resp_json_failed","status":"failed","error":{"code":"server_error"}}`
	const jsonCompleted = `{"id":"resp_json_ok","status":"completed","output":[]}`
	const emptySSE = "fixture: empty SSE"
	oldMode := GetProxyMode()
	SetProxyMode(ModeForward)
	t.Cleanup(func() { SetProxyMode(oldMode) })
	for _, tc := range []struct {
		name string
		wire []string
		want string
	}{
		{"flat LF", []string{flat, completed}, completed},
		{"top level multiline CRLF", []string{top, completed}, completed},
		{"nested after created CR", []string{created + nested}, created + nested},
		{"created event without data commits", []string{createdWithoutData + nested}, createdWithoutData + nested},
		{"explicit capacity after keepalive", []string{comment + nested, completed}, completed},
		{"created with response ID commits", []string{createdID + nested}, createdID + nested},
		{"created with accepted status commits", []string{accepted + nested}, accepted + nested},
		{"created response object commits", []string{createdObject + nested}, createdObject + nested},
		{"response in progress commits", []string{running + nested}, running + nested},
		{"projected capacity", []string{projected, completed}, completed},
		{"projected wrapped HTTP status", []string{projectedStatus, completed}, completed},
		{"explicit rate_limit_exceeded", []string{rateLimit, completed}, completed},
		{"explicit rate_limit", []string{rateLimitFlat, completed}, completed},
		{"malformed root status", []string{malformedRootStatus}, malformedRootStatus},
		{"malformed nested status", []string{malformedNestedStatus}, malformedNestedStatus},
		{"padded root status", []string{paddedRootStatus}, paddedRootStatus},
		{"padded nested status", []string{paddedNestedStatus}, paddedNestedStatus},
		{"failure with root ID", []string{failedRootID}, failedRootID},
		{"failure with response ID", []string{failedNestedID}, failedNestedID},
		{"duplicate root status", []string{duplicateRootStatus}, duplicateRootStatus},
		{"duplicate nested status", []string{duplicateNestedStatus}, duplicateNestedStatus},
		{"duplicate type", []string{duplicateType}, duplicateType},
		{"conflicting wrapped statuses", []string{conflictingStatus}, conflictingStatus},
		{"generic server_error", []string{created + generic}, created + generic},
		{"quota with capacity words", []string{quota}, quota},
		{"incomplete", []string{invalid}, invalid},
		{"after semantic output", []string{image + nested}, image + nested},
		{"partial output in failure", []string{partial}, partial},
		{"exhausted", []string{nested, "id: final\r" + projected}, "id: final\r" + projected},
		{"retry loses connection", []string{nested, ""}, nested},
		{"retry returns empty SSE", []string{nested, emptySSE}, nested},
		{"compat rewrite does not renew capacity retry", []string{nested, formatRefusal, flat}, flat},
		{"completed compat rewrite is learned", []string{formatRefusal, completed}, completed},
		{"failed JSON compat rewrite is not learned", []string{formatRefusal, jsonFailed}, jsonFailed},
		{"completed JSON compat rewrite is learned", []string{formatRefusal, jsonCompleted}, jsonCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type wireRequest struct{ path, body, authorization, session, conversation, opencode string }
			observed := make(chan wireRequest, 8)
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				observed <- wireRequest{r.URL.Path, string(body), r.Header.Get("Authorization"), r.Header.Get("session_id"), r.Header.Get("conversation_id"), r.Header.Get("x-opencode-session")}
				attempt := int(calls.Add(1)) - 1
				wire := completed // first request is the no-retry baseline
				if attempt > 0 && attempt <= len(tc.wire) {
					wire = tc.wire[attempt-1]
				}
				if wire == "" {
					panic(http.ErrAbortHandler)
				}
				switch wire {
				case formatRefusal:
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
				case jsonFailed, jsonCompleted:
					w.Header().Set("Content-Type", "application/json")
				case emptySSE:
					w.Header().Set("Content-Type", "text/event-stream")
					return
				default:
					w.Header().Set("Content-Type", "text/event-stream")
				}
				_, _ = io.WriteString(w, wire)
			}))
			defer upstream.Close()
			env := newAutoStageIntegrationEnv(t)
			model := configureManualRawModel(t, env, "capacity-manual", "Capacity manual", "test-upstream", "openai", "/responses", upstream.URL, "fixture-key")
			model.ServiceTier, model.EnableOpenCodeSession, model.EnableContinuation = "fast", true, true
			if err := env.db.UpdateModel(model); err != nil {
				t.Fatal(err)
			}
			env.server.router.Reload()
			rawStageProxy(t, env, nil)
			const tools = `[{"type":"function","name":"read","parameters":{"type":"object","properties":{}}},{"type":"function","name":"list","parameters":{"type":"object"}}]`
			const history = `[{"role":"developer","content":"policy"},{"role":"user","content":"start"},{"type":"function_call","call_id":"tool-1","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"tool-1","output":"prior result"},{"role":"user","content":"continue"}]`
			body := `{"model":"capacity-manual","stream":true,"prompt_cache_key":"cache-fixture","instructions":"fixed instructions","tools":` + tools + `,"input":` + history + `,"metadata":{"kiro:conversation_id":"capacity-conversation","kiro:agent_mode":"vibe","kiro:proxy_continuation_id":"private-continuation","kiro:proxy_current_tool_results":1}}`
			send := func() *httptest.ResponseRecorder {
				return serveRawStage(t, env, httptest.NewRequest(http.MethodPost, "http://runtime.us-east-1.kiro.dev/v1/responses", strings.NewReader(body)))
			}
			if baseline := send(); baseline.Code != http.StatusOK || baseline.Body.String() != completed || calls.Load() != 1 {
				t.Fatal("ordinary request did not deliver the original stream in one attempt")
			}
			baseline := <-observed
			if res := send(); res.Code != http.StatusOK || res.Body.String() != tc.want || calls.Load() != int32(1+len(tc.wire)) {
				t.Fatalf("got %d attempts after baseline and status %d, wire %q", calls.Load()-1, res.Code, res.Body.String())
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal([]byte(baseline.body), &fields); err != nil {
				t.Fatal(err)
			}
			for key, want := range map[string]string{"model": `"test-upstream"`, "service_tier": `"priority"`, "prompt_cache_key": `"cache-fixture"`, "instructions": `"fixed instructions"`, "tools": tools, "input": history} {
				if string(fields[key]) != want {
					t.Errorf("fixture field %s = %s, want %s", key, fields[key], want)
				}
			}
			if baseline.path != "/responses" || baseline.authorization != "Bearer fixture-key" || baseline.session != "capacity-conversation" ||
				baseline.conversation != baseline.session || baseline.opencode != baseline.session || fields["metadata"] != nil || fields["previous_response_id"] != nil {
				t.Fatal("baseline request violated the model, session or continuation contract")
			}
			var rewritten wireRequest
			for i, wire := range tc.wire {
				actual := <-observed
				want := baseline
				if i > 0 && tc.wire[i-1] == formatRefusal {
					updated, changed, err := compatDeveloperAsSystem(compatProtocolResponses, []byte(want.body))
					if err != nil || !changed {
						t.Fatalf("expected existing developer role rewrite: %v", err)
					}
					want.body = string(updated)
					rewritten = want
				}
				if actual != want {
					t.Fatalf("request %d changed the model, session, headers or upstream bytes (%q)", i+1, wire)
				}
			}
			if res := send(); res.Code != http.StatusOK || res.Body.String() != completed || calls.Load() != int32(2+len(tc.wire)) {
				t.Fatal("ordinary request after the fixture did not pass through in one attempt")
			}
			if rewritten.body != "" && (tc.want == completed || tc.want == jsonCompleted) {
				baseline = rewritten
			}
			if got := <-observed; got != baseline {
				t.Fatal("a failed stream changed later request bytes or a completed format rewrite was not learned")
			}
		})
	}
}

func TestRawResponsesCapacityRetryStreamsBeforeSeparator(t *testing.T) {
	const delta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"second attempt\"}\r"
	var calls atomic.Int32
	upstreamDone := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			_, _ = io.WriteString(w, "data: {\"type\":\"error\",\"code\":\"slow_down\"}\n\n")
			return
		}
		_, _ = io.WriteString(w, delta)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(upstreamDone)
	}))
	defer upstream.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 900*time.Millisecond)
	defer cancel()
	f := NewForwarder(nil, nil)
	model := rawResponsesTestModel(upstream.URL, "openai", "/responses")
	allow := true
	resp, err := f.sendRawResponsesWithRetryBudget(ctx, upstream.URL+"/responses", []byte(`{"stream":true}`), model, nil, "", nil, 2*time.Second, &allow)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := make([]byte, len(delta))
	if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != delta || calls.Load() != 2 {
		t.Fatalf("retry delta did not pass immediately: %q, %v, calls=%d", got, err, calls.Load())
	}
	cancel()
	select {
	case <-upstreamDone:
	case <-time.After(time.Second):
		t.Fatal("cancel did not reach the retry")
	}
}

func TestRawResponsesCapacityRetryFirstRead(t *testing.T) {
	const failure = "id: original\r\nevent: error\r\ndata: {\"code\":\"slow_down\"}\r\n\r\n"
	const partial = "data: partial"
	readFailure := errors.New("scripted first read failure")
	for _, tc := range []struct {
		name string
		data string
	}{
		{"read error without bytes", ""},
		{"read error with bytes", partial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := NewForwarder(nil, nil)
			model, _ := autoGroupRawModels()
			calls := 0
			f.clients[""] = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return autoGroupMockResponse(r, http.StatusOK, io.NopCloser(strings.NewReader(failure))), nil
				}
				body := newRawResponsesScriptBody([]byte(tc.data), readFailure, false)
				return autoGroupMockResponse(r, http.StatusOK, &prefixedReadCloser{reader: iotest.DataErrReader(body), closer: body}), nil
			})}
			allow := true
			resp, err := f.sendRawResponsesWithRetryBudget(t.Context(), "https://first.invalid/v1/responses", []byte(`{"stream":true}`), model, nil, "", nil, time.Second, &allow)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			want, wantErr := tc.data, error(readFailure)
			if tc.data == "" {
				want, wantErr = failure, nil
			}
			if string(got) != want || !errors.Is(err, wantErr) || calls != 2 || allow {
				t.Fatalf("wrong fallback or replay: wire=%q err=%v calls=%d allow=%t", got, err, calls, allow)
			}
		})
	}
}

func TestRawResponsesCapacityRetryBudget(t *testing.T) {
	const failure = "id: preserve\r\nevent: error\r\ndata: {\"code\":\"slow_down\"}\r\n\r\n"
	for _, tc := range []struct {
		name     string
		budget   time.Duration
		attempts int
	}{
		{"insufficient time for replay", 150 * time.Millisecond, 1},
		{"retry times out before headers", 700 * time.Millisecond, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := NewForwarder(nil, nil)
			model, _ := autoGroupRawModels()
			calls := 0
			f.clients[""] = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return autoGroupMockResponse(r, http.StatusOK, io.NopCloser(iotest.OneByteReader(strings.NewReader(failure)))), nil
				}
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}
			allow := true
			resp, err := f.sendRawResponsesWithRetryBudget(t.Context(), "https://first.invalid/v1/responses", []byte(`{"stream":true}`), model, nil, "", nil, tc.budget, &allow)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			wire, err := io.ReadAll(resp.Body)
			if err != nil || string(wire) != failure || calls != tc.attempts || allow != (tc.attempts == 1) {
				t.Fatalf("wanted original capacity wire and %d calls, got %q, calls=%d, err=%v", tc.attempts, wire, calls, err)
			}
		})
	}
}

func TestRawResponsesCapacityGraceHandsOffPendingRead(t *testing.T) {
	const prefix = ": keepalive\r\n\r\n"
	const late = "data: {\"type\":\"error\",\"code\":\"slow_down\"}\n\n"
	for _, name := range []string{"late failure", "close", "cancel while probing"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			upstreamDone := make(chan struct{})
			headersSent := make(chan struct{})
			release := make(chan struct{})
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) != 1 {
					t.Error("late capacity failure was replayed")
					return
				}
				defer close(upstreamDone)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, prefix)
				w.(http.Flusher).Flush()
				close(headersSent)
				select {
				case <-release:
					_, _ = io.WriteString(w, late)
				case <-r.Context().Done():
				}
			}))
			defer upstream.Close()
			defer cancel()
			if name == "cancel while probing" {
				go func() {
					select {
					case <-headersSent:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			f := NewForwarder(nil, nil)
			model := rawResponsesTestModel(upstream.URL, "openai", "/responses")
			allow := true
			resp, err := f.sendRawResponsesWithRetryBudget(ctx, upstream.URL+"/responses", []byte(`{"stream":true}`), model, nil, "", nil, rawResponsesCapacityGrace+time.Second, &allow)
			if name == "cancel while probing" {
				if resp != nil || !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled probe returned a response or wrong error: %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				got := make([]byte, len(prefix))
				if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != prefix {
					t.Fatalf("metadata was changed or lost: %q, %v", got, err)
				}
				if n, err := resp.Body.Read(nil); n != 0 || err != nil {
					t.Fatalf("empty read with an upstream read in flight: %d, %v", n, err)
				}
				if name == "late failure" {
					close(release)
					if got, err := io.ReadAll(resp.Body); err != nil || string(got) != late {
						t.Fatalf("late failure wire changed: %q, %v", got, err)
					}
				}
				_ = resp.Body.Close()
			}
			select {
			case <-upstreamDone:
			case <-time.After(time.Second):
				t.Fatal("upstream did not settle")
			}
		})
	}
}

func TestRawResponsesCapacityAutoKeepsStageRoute(t *testing.T) {
	oldMode := GetProxyMode()
	SetProxyMode(ModeForward)
	t.Cleanup(func() { SetProxyMode(oldMode) })
	const failure = "data: {\"type\":\"error\",\"error\":{\"code\":\"server_is_overloaded\"}}\n\n"
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, failure)
	}))
	defer upstream.Close()
	env := newAutoStageIntegrationEnv(t)
	model := env.models["shared-responses"]
	model.BaseURL = upstream.URL
	if err := env.db.UpdateModel(model); err != nil {
		t.Fatal(err)
	}
	env.server.router.Reload()
	rawStageProxy(t, env, nil)
	res := serveRawStage(t, env, rawStageRequest(t, "auto", "auto-capacity-fixture", "plan", 0))
	if res.Code != http.StatusOK || res.Body.String() != failure || calls.Load() != 1 {
		t.Fatalf("Auto stage changed routing or wire: status=%d attempts=%d stream=%q", res.Code, calls.Load(), res.Body.String())
	}
}

func TestRawResponsesCapacityFirstDeltaAndCancellation(t *testing.T) {
	for _, ending := range []string{"\n", "\r", "\r\n"} {
		t.Run(map[string]string{"\n": "LF", "\r": "CR", "\r\n": "CRLF"}[ending], func(t *testing.T) {
			const payload = `data: {"type":"response.output_text.delta","delta":"live"}`
			line := payload + ending
			upstreamDone := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, line)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				close(upstreamDone)
			}))
			defer upstream.Close()
			db := rawResponsesTestDB(t)
			f, _ := rawResponsesTestForwarder(t, db)
			model := rawResponsesTestModel(upstream.URL, "openai", "/responses")
			model.ContextWindow = 300000
			ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
			defer cancel()
			const request = `{"model":"manual","stream":true,"input":"hello"}`
			req := httptest.NewRequest(http.MethodPost, "http://runtime.us-east-1.kiro.dev/v1/responses", strings.NewReader(request)).WithContext(ctx)
			pre := rawResponsesTestPre(db, model, req.URL.Path, request)
			pre.Protocol = "kiro-runtime-responses"
			route := rawResponsesTestRoute(model)
			route.AutoMode = ""
			resp, err := f.ForwardRawResponses(req, pre, route, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			got := make([]byte, len(line))
			if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != line {
				t.Fatalf("delta held for event separator: %q, %v", got, err)
			}
			cancel()
			if _, err := io.ReadAll(resp.Body); !errors.Is(err, context.Canceled) {
				t.Fatalf("read after cancellation: %v", err)
			}
			_ = resp.Body.Close()
			select {
			case <-upstreamDone:
			case <-time.After(time.Second):
				t.Fatal("cancel did not reach upstream")
			}
			if active := f.load.snapshot()[model.ID]; active != 0 {
				t.Fatalf("lease still active after cancellation: %d", active)
			}
		})
	}
}
