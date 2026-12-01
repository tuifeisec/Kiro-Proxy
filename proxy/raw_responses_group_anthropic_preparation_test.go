package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGroupRawAnthropicSkipsOpenAIPreparation(t *testing.T) {
	db := rawResponsesTestDB(t)
	f, _ := rawResponsesTestForwarder(t, db)
	model := rawResponsesTestModel("https://anthropic.invalid", "anthropic", "/messages")
	clock := &rawPreparationTestClock{now: time.Unix(100, 0)}
	f.rawPreparationNow = clock.Now
	f.clients[""] = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), `"messages"`) || !strings.Contains(string(body), `"hello"`) {
			t.Errorf("Anthropic messages missing: %s", body)
		}
		return autoGroupMockResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(compatAnthropicSuccessSSE))), nil
	})}
	const body = `{"model":"auto","input":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "http://runtime.local/v1/responses", strings.NewReader(body))
	pre := rawResponsesTestPre(db, nil, req.URL.Path, body)
	resp, err := f.ForwardRawResponses(req, pre, autoGroupRawRoute(model), autoGroupMockLogger(t))
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := clock.networkDelay(); got != 0 {
		t.Fatalf("OpenAI preparation clock called %d times for Anthropic candidate", got)
	}
}
